-- Agent-managed machines (docs/agent-access.md): box-level web exposure and
-- the scopes that let tokens provision, approve and manage services.
-- Idempotent: safe to re-apply; the ledger runner applies each file once.

-- Explicit HTTP exposure for stacks the panel does not manage (for example a
-- runner-managed Compose stack). One label under the panel base domain,
-- proxied by the edge Traefik to the box IPv4 and port. Both null = off.
ALTER TABLE server_requests ADD COLUMN IF NOT EXISTS web_hostname TEXT;
ALTER TABLE server_requests ADD COLUMN IF NOT EXISTS web_port INTEGER;

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint
    WHERE conname = 'server_requests_web_pair_check'
  ) THEN
    ALTER TABLE server_requests ADD CONSTRAINT server_requests_web_pair_check
      CHECK ((web_hostname IS NULL) = (web_port IS NULL));
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint
    WHERE conname = 'server_requests_web_port_check'
  ) THEN
    ALTER TABLE server_requests ADD CONSTRAINT server_requests_web_port_check
      CHECK (web_port IS NULL OR web_port BETWEEN 1 AND 65535);
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint
    WHERE conname = 'server_requests_web_hostname_check'
  ) THEN
    ALTER TABLE server_requests ADD CONSTRAINT server_requests_web_hostname_check
      CHECK (
        web_hostname IS NULL OR (
          length(web_hostname) <= 253 AND
          web_hostname ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$'
        )
      );
  END IF;
END $$;

CREATE UNIQUE INDEX IF NOT EXISTS server_requests_web_hostname_unique
  ON server_requests (web_hostname) WHERE web_hostname IS NOT NULL;

-- Extend token scopes with provisioning, operator approval and managed
-- services. Existing tokens keep their scopes; new tokens may request any of
-- the six.
DO $$
BEGIN
  IF EXISTS (
    SELECT 1 FROM pg_constraint WHERE conname = 'access_tokens_scopes_check'
  ) THEN
    ALTER TABLE access_tokens DROP CONSTRAINT access_tokens_scopes_check;
  END IF;
  ALTER TABLE access_tokens ADD CONSTRAINT access_tokens_scopes_check CHECK (
    cardinality(scopes) > 0
    AND scopes <@ ARRAY[
      'machines:read',
      'machines:exec',
      'machines:power',
      'machines:provision',
      'machines:approve',
      'machines:services'
    ]::text[]
  );
END $$;
