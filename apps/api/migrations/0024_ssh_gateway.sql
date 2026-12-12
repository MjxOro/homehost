-- SSH gateway (docs/ssh-gateway.md): one public SSH endpoint that routes by
-- username to each box's private IPv4, so IPv4-only clients reach every box
-- with plain `ssh <box>@ssh.<base>`. The gateway authenticates the client
-- (owner key or the box's SSH password), then logs in to the box with its
-- own key. Boxes accept keys only; the password exists only at the gateway.
-- Tracking stores connection metadata, never session content.
-- Idempotent: safe to re-apply; the ledger runner applies each file once.

-- sha256 hex of the box's generated SSH password (high-entropy, so a fast
-- hash is enough, like access_tokens.token_hash). Checked by the gateway.
ALTER TABLE server_requests ADD COLUMN IF NOT EXISTS ssh_password_hash TEXT;
DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint WHERE conname = 'server_requests_ssh_password_hash_check'
  ) THEN
    ALTER TABLE server_requests ADD CONSTRAINT server_requests_ssh_password_hash_check
      CHECK (ssh_password_hash IS NULL OR ssh_password_hash ~ '^[0-9a-f]{64}$');
  END IF;
END $$;
-- Unread one-time passwords keep working through the gateway.
UPDATE server_requests
  SET ssh_password_hash = encode(sha256(convert_to(instance_password, 'UTF8')), 'hex')
  WHERE instance_password IS NOT NULL AND ssh_password_hash IS NULL;

-- Resetting the SSH password is owner-visible activity.
ALTER TABLE activity_events DROP CONSTRAINT IF EXISTS activity_events_action_check;
ALTER TABLE activity_events ADD CONSTRAINT activity_events_action_check
  CHECK (action IN ('requested','approved','rejected','deleted','provisioning','running','stopped','provision_failed','setup_started','setup_done','setup_failed','ssh_password_reset'));

-- The box's own host keys (`/etc/ssh/ssh_host_*_key.pub` lines), captured by
-- the worker. The gateway pins them; a box without them is not routed.
ALTER TABLE server_requests ADD COLUMN IF NOT EXISTS ssh_host_keys TEXT;
-- SHA256 fingerprint of the gateway key the worker installed on the box;
-- differs from the current key after a rotation, which re-installs it.
ALTER TABLE server_requests ADD COLUMN IF NOT EXISTS ssh_gateway_key TEXT;

-- One row per gateway connection that named a real target (box or static
-- route). Scanner noise against unknown names is only counted in
-- ssh_gateway_stats. id is a UUIDv7 minted by the gateway, so rows are
-- time-ordered and the close update needs no round trip.
CREATE TABLE IF NOT EXISTS ssh_gateway_sessions (
  id UUID PRIMARY KEY,
  started_at TIMESTAMPTZ NOT NULL,
  authed_at TIMESTAMPTZ,
  ended_at TIMESTAMPTZ,
  client_ip INET NOT NULL,
  client_port INTEGER NOT NULL CHECK (client_port BETWEEN 0 AND 65535),
  -- The matched gateway username (box handle or static route name).
  target TEXT NOT NULL CHECK (length(target) BETWEEN 1 AND 64),
  -- NULL for static routes. No FKs: rows outlive deleted boxes/users and the
  -- write path stays a plain COPY.
  request_id UUID,
  user_id TEXT,
  auth_method TEXT CHECK (auth_method IS NULL OR auth_method IN ('publickey','password')),
  key_fingerprint TEXT CHECK (key_fingerprint IS NULL OR length(key_fingerprint) <= 128),
  outcome TEXT NOT NULL CHECK (outcome IN (
    'open','closed','interrupted','auth_failed','rate_limited',
    'policy_denied','upstream_failed'
  )),
  auth_failures SMALLINT NOT NULL DEFAULT 0 CHECK (auth_failures >= 0),
  bytes_in BIGINT NOT NULL DEFAULT 0 CHECK (bytes_in >= 0),
  bytes_out BIGINT NOT NULL DEFAULT 0 CHECK (bytes_out >= 0),
  client_version TEXT CHECK (client_version IS NULL OR length(client_version) <= 128)
);
CREATE INDEX IF NOT EXISTS ssh_gateway_sessions_started_brin
  ON ssh_gateway_sessions USING brin (started_at);
CREATE INDEX IF NOT EXISTS ssh_gateway_sessions_request_idx
  ON ssh_gateway_sessions (request_id, started_at DESC) WHERE request_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS ssh_gateway_sessions_user_idx
  ON ssh_gateway_sessions (user_id, started_at DESC) WHERE user_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS ssh_gateway_sessions_ip_idx
  ON ssh_gateway_sessions (client_ip, started_at DESC);
CREATE INDEX IF NOT EXISTS ssh_gateway_sessions_open_idx
  ON ssh_gateway_sessions (started_at) WHERE outcome = 'open';

-- Bans. scope 'ip': every connection from cidr (IPv4 /32, IPv6 /64) is
-- closed before the handshake. scope 'password': password sign-in to one
-- box is locked (keys still work) after spread-out guessing. Written by the
-- gateway (created_by 'gateway') or an operator (created_by = users.id).
CREATE TABLE IF NOT EXISTS ssh_gateway_bans (
  id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  scope TEXT NOT NULL CHECK (scope IN ('ip','password')),
  cidr CIDR,
  request_id UUID,
  reason TEXT NOT NULL CHECK (length(reason) BETWEEN 1 AND 200),
  failures INTEGER NOT NULL DEFAULT 0 CHECK (failures >= 0),
  strike SMALLINT NOT NULL DEFAULT 1 CHECK (strike >= 1),
  created_by TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  expires_at TIMESTAMPTZ NOT NULL,
  lifted_at TIMESTAMPTZ,
  lifted_by TEXT,
  CHECK ((scope = 'ip') = (cidr IS NOT NULL)),
  CHECK ((scope = 'password') = (request_id IS NOT NULL)),
  CHECK (expires_at > created_at)
);
CREATE INDEX IF NOT EXISTS ssh_gateway_bans_active_idx
  ON ssh_gateway_bans (expires_at) WHERE lifted_at IS NULL;
CREATE INDEX IF NOT EXISTS ssh_gateway_bans_cidr_idx
  ON ssh_gateway_bans USING gist (cidr inet_ops) WHERE cidr IS NOT NULL;

-- Per-minute counters, including traffic that never names a real target.
-- The gateway adds to the current minute with one upsert per flush.
CREATE TABLE IF NOT EXISTS ssh_gateway_stats (
  minute TIMESTAMPTZ PRIMARY KEY CHECK (date_trunc('minute', minute) = minute),
  connections INTEGER NOT NULL DEFAULT 0,
  rejected_banned INTEGER NOT NULL DEFAULT 0,
  rejected_busy INTEGER NOT NULL DEFAULT 0,
  handshake_failed INTEGER NOT NULL DEFAULT 0,
  unknown_target INTEGER NOT NULL DEFAULT 0,
  auth_failed INTEGER NOT NULL DEFAULT 0,
  rate_limited INTEGER NOT NULL DEFAULT 0,
  policy_denied INTEGER NOT NULL DEFAULT 0,
  upstream_failed INTEGER NOT NULL DEFAULT 0,
  sessions_opened INTEGER NOT NULL DEFAULT 0,
  bans_created INTEGER NOT NULL DEFAULT 0,
  dropped_events INTEGER NOT NULL DEFAULT 0
);
