-- Web addresses for managed services (docs/services.md, "Web addresses").
-- A service with a port is routed by the edge Traefik at its own hostname
-- and at every active custom domain; the host worker renders the routes
-- from these rows (apps/worker/internal/worker/approutes.go).
-- Idempotent: safe to re-apply; the ledger runner applies each file once.

ALTER TABLE services ADD COLUMN IF NOT EXISTS port INTEGER
  CHECK (port IS NULL OR port BETWEEN 1 AND 65535);
ALTER TABLE services ADD COLUMN IF NOT EXISTS hostname TEXT;

-- `<service name>-<first 8 hex of the service id>` under the box's base
-- domain: one flat label, so the `*.<base>` DNS wildcard sends it to the
-- edge and the edge's wildcard certificate covers it. The last dash
-- segment is 8 hex, so it never equals a box label (32 hex) or a desktop
-- label (`-vnc`). Set here, not by the API, so every insert gets one.
CREATE OR REPLACE FUNCTION services_set_hostname() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.hostname IS NULL THEN
    SELECT NEW.name || '-' || left(replace(NEW.id::text, '-', ''), 8)
        || substring(r.subdomain FROM position('.' IN r.subdomain))
      INTO NEW.hostname
      FROM server_requests r WHERE r.id = NEW.request_id;
  END IF;
  RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS services_set_hostname ON services;
CREATE TRIGGER services_set_hostname
  BEFORE INSERT ON services
  FOR EACH ROW EXECUTE FUNCTION services_set_hostname();

UPDATE services s
  SET hostname = s.name || '-' || left(replace(s.id::text, '-', ''), 8)
    || substring(r.subdomain FROM position('.' IN r.subdomain))
  FROM server_requests r
  WHERE r.id = s.request_id AND s.hostname IS NULL;
ALTER TABLE services ALTER COLUMN hostname SET NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS services_hostname_unique ON services (hostname);

-- Custom domains. A claim becomes active once `_homehost.<hostname>` has
-- its token and the hostname resolves to the edge. Many users may hold a
-- pending claim; one active claim per hostname. Proving control again
-- moves the active claim to the newest prover.
CREATE TABLE IF NOT EXISTS service_domains (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  service_id UUID NOT NULL REFERENCES services(id) ON DELETE CASCADE,
  user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  hostname TEXT NOT NULL CHECK (
    length(hostname) <= 253 AND
    hostname ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$'
  ),
  verify_token TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','active')),
  verified_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (user_id, hostname)
);
CREATE INDEX IF NOT EXISTS service_domains_service_idx ON service_domains (service_id);
CREATE UNIQUE INDEX IF NOT EXISTS service_domains_active_unique
  ON service_domains (hostname) WHERE status = 'active';
