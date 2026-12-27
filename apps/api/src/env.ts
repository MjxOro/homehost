import { randomBytes } from "node:crypto";
import type { Quota } from "@homehost/shared";

const devDesktopTicketSecret = randomBytes(32).toString("base64");

export interface OAuthProviderConfig {
  clientId: string;
  clientSecret: string;
}

/** Paired client id/secret, or null when the provider is not configured. */
function readProvider(prefix: string): OAuthProviderConfig | null {
  const clientId = process.env[`${prefix}_CLIENT_ID`];
  const clientSecret = process.env[`${prefix}_CLIENT_SECRET`];
  if (clientId && !clientSecret) {
    throw new Error(
      `${prefix}_CLIENT_SECRET is required with ${prefix}_CLIENT_ID`,
    );
  }
  if (!clientId && clientSecret) {
    throw new Error(
      `${prefix}_CLIENT_ID is required with ${prefix}_CLIENT_SECRET`,
    );
  }
  return clientId && clientSecret ? { clientId, clientSecret } : null;
}

export interface ApiEnv {
  databaseUrl: string;
  baseDomain: string;
  port: number;
  host: string;
  /**
   * Exact browser origin permitted to issue mutations, e.g. the Vite loopback
   * proxy (default http://127.0.0.1:5173). Origins are compared exactly as
   * full `scheme://host:port` strings; localhost subdomains/ports are NOT
   * wildcards, and no X-Forwarded-* proxy headers are trusted.
   */
  appOrigin: string;
  /**
   * Extra browser origins permitted to issue mutations (e.g. LAN IP when
   * opening dev to 0.0.0.0). Canonical OAuth redirects still use appOrigin.
   */
  appExtraOrigins: string[];
  /**
   * Exact origin of this API itself, derived as http://HOST:PORT, so
   * same-origin API calls are allowed alongside APP_ORIGIN.
   */
  apiOrigin: string;
  /** Google OAuth client, or null when unconfigured. Redirects use appOrigin. */
  google: OAuthProviderConfig | null;
  /** GitHub OAuth client, or null when unconfigured. Redirects use appOrigin. */
  github: OAuthProviderConfig | null;
  /** Lowercased operator allowlist; required when any OAuth provider is configured. */
  operatorEmails: string[];
  /**
   * False only when SHOWCASE_MODE=false is set explicitly. Live mode hides
   * demo personas and disables demo logins; it requires real auth (an OAuth
   * provider plus the operator allowlist) so the panel can never boot into a
   * state with no possible admin.
   */
  showcase: boolean;
  /** OpenRouter key for the concierge (Jev + translation); null disables it. */
  openrouterApiKey: string | null;
  /** Concierge suggestions per user per UTC day. */
  conciergeDailyCap: number;
  /** Agent chat turns per user per UTC day. */
  agentChatDailyTurns: number;
  /** Persistent HMAC signing key; ephemeral only in showcase development. */
  desktopTicketSecret: string;
  /** Commit this build came from (prod images); null in dev. */
  buildSha: string | null;
  /**
   * How long a SIGTERM'd server keeps serving while /api/health reports
   * draining, so the edge stops routing here first. 0 (dev) closes at once.
   */
  shutdownDrainMs: number;
  /**
   * Public hostname of the homehost SSH gateway (prod:
   * ssh.homehost.risktozero.sh). Null hides the gateway command, e.g. in dev
   * where no gateway serves this database.
   */
  sshGatewayHost: string | null;
  /** Optional operator-only quota overrides; unset fields fall back to tier defaults. */
  operatorQuota: Partial<Quota> | null;
  /** Optional operator-only bearer exec concurrency override; null uses the default cap. */
  operatorExecConcurrency: number | null;
}

// Lowercase DNS name with at least two labels; it is shown verbatim in an
// `ssh user@host` command, so nothing else may pass.
const HOSTNAME =
  /^(?=.{1,253}$)[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$/;

function httpOrigin(raw: string, name: string): string {
  let url: URL;
  try {
    url = new URL(raw);
  } catch {
    throw new Error(`${name} must be a valid http(s) origin, got ${raw}`);
  }
  if (url.protocol !== "http:" && url.protocol !== "https:") {
    throw new Error(`${name} must be a valid http(s) origin, got ${raw}`);
  }
  return url.origin;
}

const CONCIERGE_DAILY_CAP_MAX = 1000;

function parseOptionalInt(
  name: string,
  min: number,
  max: number,
): number | null {
  const raw = process.env[name]?.trim();
  if (!raw) return null;
  const n = Number(raw);
  if (!Number.isInteger(n) || n < min || n > max) {
    throw new Error(
      `${name} must be an integer from ${min} to ${max}, got ${raw}`,
    );
  }
  return n;
}

function parseOperatorQuota(): Partial<Quota> | null {
  const servers = parseOptionalInt("OPERATOR_QUOTA_SERVERS", 1, 1000);
  const cpu = parseOptionalInt("OPERATOR_QUOTA_CPU", 1, 4096);
  const memoryMb = parseOptionalInt("OPERATOR_QUOTA_MEMORY_MB", 1, 16_777_216);
  const diskGb = parseOptionalInt("OPERATOR_QUOTA_DISK_GB", 1, 1_048_576);
  if (
    servers === null &&
    cpu === null &&
    memoryMb === null &&
    diskGb === null
  ) {
    return null;
  }
  return {
    ...(servers !== null ? { servers } : {}),
    ...(cpu !== null ? { cpu } : {}),
    ...(memoryMb !== null ? { memoryMb } : {}),
    ...(diskGb !== null ? { diskGb } : {}),
  };
}

/** Showcase boot gates. Throws instead of booting when unsafe. */
export function getEnv(): ApiEnv {
  const showcase = process.env.SHOWCASE_MODE !== "false";
  if (process.env.NODE_ENV === "production" && showcase) {
    throw new Error("refusing showcase boot when NODE_ENV=production");
  }
  const databaseUrl = process.env.DATABASE_URL;
  if (!databaseUrl) throw new Error("DATABASE_URL is required");
  const host = process.env.HOST ?? "127.0.0.1";
  const port = Number(process.env.PORT ?? 3000);
  if (!Number.isInteger(port) || port < 1 || port > 65_535) {
    throw new Error(
      `PORT must be an integer from 1 to 65535, got ${process.env.PORT ?? ""}`,
    );
  }
  const google = readProvider("GOOGLE");
  const github = readProvider("GITHUB");
  const operatorEmails = (process.env.OPERATOR_EMAILS ?? "")
    .split(",")
    .map((s) => s.trim().toLowerCase())
    .filter((s) => s.length > 0);
  if ((google || github) && operatorEmails.length === 0) {
    throw new Error("OPERATOR_EMAILS is required when OAuth is configured");
  }
  if (!showcase && !(google || github)) {
    throw new Error(
      "SHOWCASE_MODE=false requires an OAuth provider (GITHUB_ or GOOGLE_ client pair)",
    );
  }
  if (!showcase && operatorEmails.length === 0) {
    throw new Error("SHOWCASE_MODE=false requires OPERATOR_EMAILS");
  }
  const conciergeDailyCap = Number(process.env.CONCIERGE_DAILY_CAP || 30);
  if (
    !Number.isInteger(conciergeDailyCap) ||
    conciergeDailyCap < 0 ||
    conciergeDailyCap > CONCIERGE_DAILY_CAP_MAX
  ) {
    throw new Error(
      `CONCIERGE_DAILY_CAP must be an integer from 0 to ${CONCIERGE_DAILY_CAP_MAX}, got ${process.env.CONCIERGE_DAILY_CAP ?? ""}`,
    );
  }
  const agentChatDailyTurns = Number(process.env.AGENT_CHAT_DAILY_TURNS ?? 40);
  if (
    !Number.isInteger(agentChatDailyTurns) ||
    agentChatDailyTurns < 0 ||
    agentChatDailyTurns > 1000
  )
    throw new Error("AGENT_CHAT_DAILY_TURNS must be an integer from 0 to 1000");
  const desktopTicketSecret = process.env.DESKTOP_TICKET_SECRET;
  if (desktopTicketSecret !== undefined && desktopTicketSecret.length < 32)
    throw new Error("DESKTOP_TICKET_SECRET must be at least 32 characters");
  if (!showcase && !desktopTicketSecret)
    throw new Error("DESKTOP_TICKET_SECRET is required in live mode");
  const shutdownDrainMs = Number(process.env.SHUTDOWN_DRAIN_MS ?? 0);
  if (
    !Number.isInteger(shutdownDrainMs) ||
    shutdownDrainMs < 0 ||
    shutdownDrainMs > 60_000
  )
    throw new Error("SHUTDOWN_DRAIN_MS must be an integer from 0 to 60000");
  const sshGatewayHost = process.env.SSH_GATEWAY_HOST || null;
  if (sshGatewayHost !== null && !HOSTNAME.test(sshGatewayHost))
    throw new Error(
      `SSH_GATEWAY_HOST must be a lowercase DNS name, got ${sshGatewayHost}`,
    );
  const operatorQuota = parseOperatorQuota();
  const operatorExecConcurrency = parseOptionalInt(
    "OPERATOR_EXEC_CONCURRENCY",
    1,
    64,
  );
  return {
    operatorQuota,
    operatorExecConcurrency,
    sshGatewayHost,
    buildSha: process.env.BUILD_SHA || null,
    shutdownDrainMs,
    desktopTicketSecret: desktopTicketSecret ?? devDesktopTicketSecret,
    databaseUrl,
    baseDomain: process.env.BASE_DOMAIN ?? "lab.example.test",
    port,
    host,
    appOrigin: httpOrigin(
      process.env.APP_ORIGIN ?? "http://127.0.0.1:5173",
      "APP_ORIGIN",
    ),
    appExtraOrigins: (process.env.APP_EXTRA_ORIGINS ?? "")
      .split(",")
      .map((s) => s.trim())
      .filter((s) => s.length > 0)
      .map((s) => httpOrigin(s, "APP_EXTRA_ORIGINS")),
    apiOrigin: httpOrigin(`http://${host}:${port}`, "API_ORIGIN"),
    google,
    github,
    operatorEmails,
    showcase,
    openrouterApiKey: process.env.OPENROUTER_API_KEY || null,
    conciergeDailyCap,
    agentChatDailyTurns,
  };
}
