-- Managed services (docs/services.md): bots and apps that run as systemd
-- units on a user's box. The row holds the spec only. Env values (tokens,
-- API keys) are delivered straight to the box and are never stored here;
-- env_set lists which keys have a value on the box, never the values.
-- Idempotent: safe to re-apply; the ledger runner applies each file once.

CREATE TABLE IF NOT EXISTS services (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  request_id UUID NOT NULL REFERENCES server_requests(id) ON DELETE CASCADE,
  user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name TEXT NOT NULL CHECK (name ~ '^[a-z][a-z0-9-]{0,30}[a-z0-9]$'),
  kind TEXT NOT NULL CHECK (kind IN ('template','git','paste')),
  template_id TEXT,
  runtime TEXT NOT NULL CHECK (runtime IN ('node','python','docker')),
  repo_url TEXT,
  repo_ref TEXT,
  -- Pasted files only: [{path, content}]. Template files live in the shared
  -- catalog; git services have none.
  files JSONB,
  install TEXT,
  start_command TEXT NOT NULL,
  env_keys JSONB NOT NULL DEFAULT '[]'::jsonb,
  env_set TEXT[] NOT NULL DEFAULT '{}',
  status TEXT NOT NULL DEFAULT 'draft'
    CHECK (status IN ('draft','deploying','running','stopped','failed')),
  error TEXT CHECK (
    error IS NULL OR error IN (
      'runtime_missing','clone_failed','install_failed','start_failed',
      'timeout','machine_not_running','unknown'
    )
  ),
  -- The machine_execs row of the deploy in flight; reconciled on every read.
  op_exec_id UUID,
  deployed_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (request_id, name),
  CHECK ((kind = 'template') = (template_id IS NOT NULL)),
  CHECK ((kind = 'git') = (repo_url IS NOT NULL)),
  CHECK ((kind = 'paste') = (files IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS services_user_idx ON services (user_id);

-- Panel operations share machine_execs with agent tokens (token_id NULL);
-- their per-user concurrency cap counts these rows.
CREATE INDEX IF NOT EXISTS machine_execs_panel_active_idx
  ON machine_execs (user_id)
  WHERE token_id IS NULL AND status IN ('queued','running');
