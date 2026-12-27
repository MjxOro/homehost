import { desktopHtml, desktopJavascript } from "./desktop-bridge.js";
import {
  createDesktopTickets,
  redactDesktopUrl,
} from "./auth/desktop-tickets.js";
import Fastify, {
  type FastifyInstance,
  type FastifyReply,
  type FastifyRequest,
} from "fastify";
import { createHash, randomBytes } from "node:crypto";
import * as tls from "node:tls";
import { and, count, desc, eq, inArray, lt, ne, or } from "drizzle-orm";
import { z } from "zod";
import {
  DESKTOP_CSP,
  GPU_SERVER_LIMIT,
  PLANS,
  QUOTA_HOLDING_STATUSES,
  RECIPES,
  SuggestBody,
  TECHNICAL_LEVELS,
  gameAddressOf,
  containsSecret,
  SECRET_GUARD_COPY,
} from "@homehost/shared";
import type {
  ActivityEvent,
  ApprovalResponse,
  CredentialsResponse,
  DashboardResponse,
  DemoPersona,
  DesktopSessionResponse,
  AdminSshSessionsResponse,
  PortalUser,
  Quota,
  ServerRequest,
  SessionResponse,
  SshGatewayBan,
  SshGatewayBansResponse,
  SshGatewaySession,
  SshGatewaySessionsResponse,
  SshGatewayStatsResponse,
  SshPasswordResponse,
  StoredRecipeId,
  TechnicalLevel,
} from "@homehost/shared";
import { createDb, type Database } from "./db/client.js";
import * as schema from "./db/schema.js";
import { getEnv } from "./env.js";
import { Effect, Either, ManagedRuntime } from "effect";
import { DatabaseLive } from "./domain/Database.js";
import type { DomainError } from "./domain/errors.js";
import {
  cancelRequest,
  createRequest,
  decideRequest,
  GPU_HOLDING,
  quotaForUser,
  readDesktopSession,
  readInstancePassword,
  retryProvision,
  retrySetup,
  startInstance,
  stopInstance,
} from "./domain/requests.js";
import { ensureOperatorBootstrap } from "./domain/bootstrap.js";
import {
  approveUser,
  listUsers,
  rejectUser,
  setClassification,
  type UserNotFound,
  type UserRow,
} from "./domain/users.js";
import { listActions, type AuditCursor } from "./domain/audit.js";
import {
  ConciergeConfigTag,
  suggest,
  type ConciergeConfig,
  type ConciergeError,
} from "./domain/concierge.js";
import {
  AgentProblem,
  AgentTextBody,
  AgentTurnBody,
  agentTurn,
  createConversation,
  getConversation,
  listConversations,
  type AgentChatConfig,
} from "./domain/agent-chat.js";
import {
  CreateRequestBody,
  validateServerSetup,
} from "./domain/request-validation.js";
import { lookupAddress } from "./domain/ipAssignments.js";
import {
  createSshBan,
  isBannableCidr,
  liftSshBan,
  listRequestSshSessions,
  listSshBans,
  listSshSessions,
  resetSshPassword,
  sshGatewayOf,
  sshStatsByHour,
  type BanNotFound,
  type SessionCursor,
  type SshBanRow,
  type SshSessionRow,
} from "./domain/ssh-gateway.js";

import { createCookiePolicy, SESSION_MAX_AGE_S } from "./auth/cookies.js";
import { createExecWaiter, registerAgentAccess } from "./agent-access.js";
import type { BoxError } from "./domain/box.js";
import { createDohResolver, type DnsResolver } from "./domain/dns.js";
import type { DatabaseTag } from "./domain/Database.js";
import {
  addServiceDomain,
  createService,
  deleteService,
  deleteServiceDomain,
  listServices,
  readServiceLogs,
  runServiceAction,
  setServiceEnv,
  setServicePort,
  verifyServiceDomain,
} from "./domain/services.js";
import { getGameConfig, putGameConfig } from "./domain/game-config.js";
import { setBoxWeb } from "./domain/box-web.js";
import {
  AddServiceDomainBody,
  CreateServiceBody,
  GameConfigBody,
  ServiceActionBody,
  SetBoxWebBody,
  SetServiceEnvBody,
  SetServicePortBody,
} from "@homehost/shared";
import { registerOAuth } from "./auth/oauth.js";

const DEMO_PERSONAS: DemoPersona[] = [
  {
    id: "alice",
    name: "Alice Chen",
    tier: "nontechnical",
    role: "member",
    email: null,
  },
  {
    id: "bob",
    name: "Bob Martin",
    tier: "technical",
    role: "member",
    email: null,
  },
  {
    id: "operator",
    name: "Lab Operator",
    tier: "technical",
    role: "operator",
    email: null,
  },
];

const DemoSessionBody = z
  .object({ personaId: z.enum(["alice", "bob", "operator"]) })
  .strict();
const DecisionBody = z
  .object({
    decision: z.enum(["approve", "reject"]),
    reason: z.string().max(500).optional(),
  })
  .strict();
const IdParams = z.object({ id: z.string().uuid() }).strict();
const ServiceDomainParams = z
  .object({ id: z.string().uuid(), domainId: z.string().uuid() })
  .strict();
const IdWildcardParams = z
  .object({ id: z.string().uuid(), "*": z.string() })
  .passthrough();
const InviteBody = z
  .object({
    email: z.string().trim().toLowerCase().email().max(254),
    tier: z.enum(["technical", "nontechnical"]).default("nontechnical"),
  })
  .strict();

const ADMIN_USERS_PAGE_DEFAULT = 20;
const ADMIN_USERS_PAGE_MAX = 100;

const AdminUsersQuery = z
  .object({
    status: z.enum(["pending", "approved", "rejected", "suspended"]).optional(),
    limit: z.coerce
      .number()
      .int()
      .min(1)
      .max(ADMIN_USERS_PAGE_MAX)
      .default(ADMIN_USERS_PAGE_DEFAULT),
    cursor: z.string().min(1).max(1000).optional(),
  })
  .strict();
const TechnicalLevelBody = z
  .object({
    technicalLevel: z.enum(
      TECHNICAL_LEVELS as [TechnicalLevel, ...TechnicalLevel[]],
    ),
  })
  .strict();
const RejectUserBody = z
  .object({ reason: z.string().max(500).optional() })
  .strict();

const AdminActionsQuery = z
  .object({
    limit: z.coerce
      .number()
      .int()
      .min(1)
      .max(ADMIN_USERS_PAGE_MAX)
      .default(ADMIN_USERS_PAGE_DEFAULT),
    cursor: z.string().min(1).max(1000).optional(),
    targetUserId: z.string().min(1).max(128).optional(),
  })
  .strict();

const IpLookupQuery = z
  .object({
    address: z.string().trim().min(1).max(128),
    at: z.string().datetime({ offset: true }).optional(),
  })
  .strict();

// User ids are opaque text (demo literals like "alice", OAuth "u-<hex>",
// UUID fixtures) — not necessarily UUID-shaped, so IdParams must not apply here.
const UserIdParams = z.object({ id: z.string().min(1).max(128) }).strict();

const SSH_SESSIONS_PAGE_DEFAULT = 50;
const SSH_SESSIONS_PAGE_MAX = 200;

const AdminSshSessionsQuery = z
  .object({
    requestId: z.string().uuid().optional(),
    userId: z.string().min(1).max(128).optional(),
    ip: z
      .string()
      .trim()
      .max(64)
      .refine(isBannableCidr, "must be an IP address or CIDR")
      .optional(),
    before: z.string().min(1).max(200).optional(),
    limit: z.coerce
      .number()
      .int()
      .min(1)
      .max(SSH_SESSIONS_PAGE_MAX)
      .default(SSH_SESSIONS_PAGE_DEFAULT),
  })
  .strict();
const AdminSshBansQuery = z
  .object({ state: z.enum(["active", "all"]).default("active") })
  .strict();
const SshBanReason = z.string().trim().min(1).max(200);
const SshBanMinutes = z.number().int().min(1).max(43_200);
const CreateSshBanBody = z.discriminatedUnion("scope", [
  z
    .object({
      scope: z.literal("ip"),
      cidr: z
        .string()
        .trim()
        .max(64)
        .refine(isBannableCidr, "must be an IP address or CIDR"),
      minutes: SshBanMinutes,
      reason: SshBanReason,
    })
    .strict(),
  z
    .object({
      scope: z.literal("password"),
      requestId: z.string().uuid(),
      minutes: SshBanMinutes,
      reason: SshBanReason,
    })
    .strict(),
]);
// Ban ids are identity bigints handled as JS numbers; anything past
// MAX_SAFE_INTEGER would be rounded to a different id, so it is refused.
const SshBanIdParams = z
  .object({
    id: z
      .string()
      .regex(/^[1-9][0-9]{0,15}$/, "invalid ban id")
      .transform(Number)
      .refine(Number.isSafeInteger, "invalid ban id"),
  })
  .strict();
const AdminSshStatsQuery = z
  .object({ hours: z.coerce.number().int().min(1).max(168).default(24) })
  .strict();

// Opaque keyset cursor for gateway sessions: base64url("<iso µs>|<uuid>").
// The timestamp keeps microseconds; a millisecond cursor would skip rows.
const SESSION_CURSOR_AT = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{6}Z$/;
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

function decodeSessionCursor(raw: string): SessionCursor | null {
  const decoded = Buffer.from(raw, "base64url").toString("utf8");
  const sep = decoded.indexOf("|");
  if (sep < 0) return null;
  const startedAt = decoded.slice(0, sep);
  const id = decoded.slice(sep + 1);
  if (!SESSION_CURSOR_AT.test(startedAt) || !UUID.test(id)) return null;
  // Date rolls impossible dates over (02-31 -> 03-03) where Postgres rejects
  // them, and Postgres has no year 0: only a calendar-exact round trip passes.
  const parsed = new Date(startedAt);
  if (
    startedAt.startsWith("0000") ||
    Number.isNaN(parsed.getTime()) ||
    parsed.toISOString() !== `${startedAt.slice(0, 23)}Z`
  )
    return null;
  return { startedAt, id };
}

function toSshGatewaySession(r: SshSessionRow): SshGatewaySession {
  return {
    id: r.id,
    startedAt: r.startedAt.toISOString(),
    authedAt: r.authedAt ? r.authedAt.toISOString() : null,
    endedAt: r.endedAt ? r.endedAt.toISOString() : null,
    clientIp: r.clientIp,
    clientPort: r.clientPort,
    target: r.target,
    requestId: r.requestId,
    userId: r.userId,
    authMethod: r.authMethod as SshGatewaySession["authMethod"],
    keyFingerprint: r.keyFingerprint,
    outcome: r.outcome as SshGatewaySession["outcome"],
    authFailures: r.authFailures,
    bytesIn: r.bytesIn,
    bytesOut: r.bytesOut,
  };
}

function toSshGatewayBan(r: SshBanRow): SshGatewayBan {
  return {
    id: String(r.id),
    scope: r.scope as SshGatewayBan["scope"],
    cidr: r.cidr,
    requestId: r.requestId,
    reason: r.reason,
    failures: r.failures,
    strike: r.strike,
    createdBy: r.createdBy,
    createdAt: r.createdAt.toISOString(),
    expiresAt: r.expiresAt.toISOString(),
    liftedAt: r.liftedAt ? r.liftedAt.toISOString() : null,
    liftedBy: r.liftedBy,
    active: r.active,
  };
}

// Opaque keyset cursor for the audit feed: base64url("<iso>|<id>"), the same
// shape as /api/activity cursors.
function decodeAuditCursor(cursor: string): AuditCursor | null {
  try {
    const raw = Buffer.from(cursor, "base64url").toString("utf8");
    const sep = raw.lastIndexOf("|");
    if (sep < 0) return null;
    const createdAt = new Date(raw.slice(0, sep));
    const id = raw.slice(sep + 1);
    if (Number.isNaN(createdAt.getTime()) || id.length === 0) return null;
    return { createdAt: createdAt.toISOString(), id };
  } catch {
    return null;
  }
}

export interface BuildAppOptions {
  db?: Database;
  databaseUrl?: string;
  baseDomain?: string;
  appOrigin?: string;
  appExtraOrigins?: string[];
  /** Concierge transport/config; null disables it. Defaults from env. */
  concierge?: ConciergeConfig | null;
  agentChat?: AgentChatConfig | null;
  desktopTickets?: ReturnType<typeof createDesktopTickets>;
  desktopFetch?: typeof globalThis.fetch;
  /** True once shutdown began: /api/health answers 503 so the edge drains this replica. */
  draining?: () => boolean;
  /** Public DNS for custom-domain checks; defaults to Cloudflare DoH. */
  dnsResolver?: DnsResolver;
  /** SSH gateway hostname shown in ServerRequest.sshGateway; defaults from env. */
  sshGatewayHost?: string | null;
  /** Optional operator-only quota overrides; defaults from env. */
  operatorQuota?: Partial<Quota> | null;
  /** Optional operator-only bearer exec concurrency override; defaults from env. */
  operatorExecConcurrency?: number | null;
}

interface Session {
  user: PortalUser;
  tokenHash: string;
}

function sendErr(
  reply: FastifyReply,
  status: number,
  error: string,
  code: string,
) {
  return reply.code(status).send({ error, code });
}

function zodMessage(
  issues: { path: readonly PropertyKey[]; message: string }[],
): string {
  return issues
    .map((i) =>
      i.path.length > 0
        ? `${i.path.map(String).join(".")}: ${i.message}`
        : i.message,
    )
    .join("; ");
}

function sendDomainError(reply: FastifyReply, e: DomainError) {
  switch (e._tag) {
    case "QuotaExceeded":
      return sendErr(reply, 429, "quota exceeded", "quota");
    case "GpuCapacityExhausted":
      return sendErr(reply, 429, "gpu capacity exhausted", "gpu_capacity");
    case "SubdomainTaken":
      return sendErr(reply, 409, "subdomain already taken", "conflict");
    case "RequestNotFound":
      return sendErr(reply, 404, "request not found", "not_found");
    case "TransitionConflict":
      return sendErr(reply, 409, "request is no longer pending", "conflict");
    case "InvalidTransition":
      return sendErr(reply, 409, e.message, "conflict");
    case "DbFailure":
      throw e.cause;
    default: {
      const _exhaustive: never = e;
      throw _exhaustive;
    }
  }
}

type RequestRow = typeof schema.serverRequests.$inferSelect;
type EventRow = typeof schema.activityEvents.$inferSelect;
function toServerRequest(
  r: RequestRow,
  sshGatewayHost: string | null,
): ServerRequest {
  const plan = PLANS.find((p) => p.id === r.planId);
  return {
    id: r.id,
    ownerId: r.ownerId,
    ownerName: r.ownerName,
    name: r.name,
    planId: r.planId,
    status: r.status as ServerRequest["status"],
    hasSshKey: r.sshPubkey !== null,
    ipv6: r.ipv6,
    subdomain: r.subdomain,
    instanceName: r.instanceName,
    ipv4: r.ipv4,
    cpu: r.cpu,
    memoryMb: r.memoryMb,
    diskGb: r.diskGb,
    createdAt: r.createdAt.toISOString(),
    updatedAt: r.updatedAt.toISOString(),
    decisionReason: r.decisionReason,
    desktopEnv: r.desktopEnv as ServerRequest["desktopEnv"],
    desktopHostname: r.desktopHostname,
    desktopUrl: r.desktopHostname ? `https://${r.desktopHostname}` : null,
    desktopUser: plan?.desktop?.user ?? null,
    recipeId: r.recipeId as ServerRequest["recipeId"],
    setupStatus: r.setupStatus as ServerRequest["setupStatus"],
    setupStep: r.setupStep as ServerRequest["setupStep"],
    setupError: r.setupError,
    gameAddress: gameAddressOf(r),
    buildMs: r.buildMs,
    sshGateway: sshGatewayOf(r, sshGatewayHost),
    web:
      r.webHostname !== null && r.webPort !== null
        ? {
            hostname: r.webHostname,
            port: r.webPort,
            url: `https://${r.webHostname}`,
          }
        : null,
  };
}

function toActivityEvent(e: EventRow): ActivityEvent {
  return {
    id: e.id,
    requestId: e.requestId,
    actorName: e.actorName,
    action: e.action as ActivityEvent["action"],
    serverName: e.serverName,
    createdAt: e.createdAt.toISOString(),
    detail: e.detail,
    buildMs: e.buildMs,
  };
}

function sendConciergeError(
  reply: FastifyReply,
  e: ConciergeError | DomainError,
) {
  if (e._tag === "ConciergeCapReached")
    return sendErr(
      reply,
      429,
      "daily suggestion limit reached",
      "concierge_cap",
    );
  if (e._tag === "ConciergeUpstream")
    return sendErr(
      reply,
      502,
      "suggestion service failed",
      "concierge_upstream",
    );
  return sendDomainError(reply, e);
}

function sendSshBanError(reply: FastifyReply, e: BanNotFound | DomainError) {
  if (e._tag === "BanNotFound")
    return sendErr(reply, 404, "ban not found", "not_found");
  return sendDomainError(reply, e);
}

function sendAdminError(reply: FastifyReply, e: UserNotFound | DomainError) {
  if (e._tag === "UserNotFound")
    return sendErr(reply, 404, "user not found", "not_found");
  if (e._tag === "InvalidTransition" && e.message === "invalid cursor")
    return sendErr(reply, 400, "invalid cursor", "invalid");
  return sendDomainError(reply, e);
}

type ServiceHttpError = BoxError;

function sendServiceError(reply: FastifyReply, e: ServiceHttpError) {
  switch (e._tag) {
    case "BoxNotFound":
      return sendErr(reply, 404, "not found", "not_found");
    case "NoGameConfig":
      return sendErr(
        reply,
        404,
        "this server has no editable settings",
        "no_config",
      );
    case "BoxConflict": {
      const copy: Record<typeof e.code, string> = {
        service_exists:
          "a service with that name already exists on this server",
        service_limit: "this server already has 5 services",
        runtime_mismatch: "this server was not set up for that runtime",
        setup_not_done: "this server's setup has not finished",
        machine_not_running: "the server is not running",
        env_missing: "required variables are not set",
        busy: "a deploy is still in progress",
        not_deployed: "deploy the service first",
        no_port: "set a port for the service first",
        domain_exists: "you already added that domain",
        domain_limit: "you have reached the limit of custom domains",
        web_hostname_taken: "that web address is already in use",
      };
      return sendErr(reply, 409, copy[e.code], e.code);
    }
    case "BoxInvalid":
      return sendErr(reply, 400, e.message, e.code);
    case "GuestFailed":
      return sendErr(
        reply,
        502,
        "the server could not complete that",
        "exec_failed",
      );
    case "DnsUnavailable":
      return sendErr(
        reply,
        503,
        "could not look up DNS right now, try again shortly",
        "dns_unavailable",
      );
    case "ExecBusy":
      return sendErr(
        reply,
        429,
        "too many operations in flight, try again shortly",
        "ops_busy",
      );
    case "ExecFailed":
      return e.row.error === "machine_not_running"
        ? sendErr(
            reply,
            409,
            "the server is not running",
            "machine_not_running",
          )
        : sendErr(
            reply,
            502,
            "the server could not complete that",
            "exec_failed",
          );
    case "ExecTimeout":
      return sendErr(
        reply,
        504,
        "the server did not answer in time",
        "exec_timeout",
      );
    case "DbFailure":
      throw e.cause;
    default: {
      const _exhaustive: never = e;
      throw _exhaustive;
    }
  }
}

function toAdminUser(r: UserRow) {
  return {
    id: r.id,
    name: r.name,
    email: r.email,
    role: r.role,
    tier: r.tier,
    accountStatus: r.accountStatus,
    technicalLevel: r.technicalLevel,
    reviewedBy: r.reviewedBy,
    reviewedAt: r.reviewedAt ? r.reviewedAt.toISOString() : null,
  };
}

const ACTIVITY_PAGE_DEFAULT = 20;
const ACTIVITY_PAGE_MAX = 100;

function decodeActivityCursor(
  cursor: string,
): { createdAt: Date; id: string } | null {
  try {
    const raw = Buffer.from(cursor, "base64url").toString("utf8");
    const sep = raw.lastIndexOf("|");
    if (sep < 0) return null;
    const createdAt = new Date(raw.slice(0, sep));
    const id = raw.slice(sep + 1);
    if (Number.isNaN(createdAt.getTime()) || id.length === 0) return null;
    return { createdAt, id };
  } catch {
    return null;
  }
}

const ActivityQuery = z
  .object({
    limit: z.coerce
      .number()
      .int()
      .min(1)
      .max(ACTIVITY_PAGE_MAX)
      .default(ACTIVITY_PAGE_DEFAULT),
    cursor: z.string().min(1).max(1000).optional(),
  })
  .strict();
export function buildApp(opts?: BuildAppOptions): FastifyInstance {
  // Showcase safety gates always apply, including smoke-injected instances.
  const env = getEnv();
  const baseDomain = opts?.baseDomain ?? env.baseDomain;
  const sshGatewayHost =
    opts?.sshGatewayHost !== undefined
      ? opts.sshGatewayHost
      : env.sshGatewayHost;
  const operatorQuota =
    opts?.operatorQuota !== undefined ? opts.operatorQuota : env.operatorQuota;
  const operatorExecConcurrency =
    opts?.operatorExecConcurrency !== undefined
      ? opts.operatorExecConcurrency
      : env.operatorExecConcurrency;
  const serializeRequest = (r: RequestRow) =>
    toServerRequest(r, sshGatewayHost);
  const dns = opts?.dnsResolver ?? createDohResolver();
  const cookies = createCookiePolicy(opts?.appOrigin ?? env.appOrigin);
  const allowedOrigins = new Set([
    new URL(opts?.appOrigin ?? env.appOrigin).origin,
    ...(opts?.appExtraOrigins ?? env.appExtraOrigins).map(
      (o) => new URL(o).origin,
    ),
    new URL(env.apiOrigin).origin,
  ]);
  const handle = opts?.db
    ? null
    : createDb(opts?.databaseUrl ?? env.databaseUrl);
  const db: Database = opts?.db ?? (handle as { db: Database }).db;
  const runtime = ManagedRuntime.make(DatabaseLive(db));
  const concierge: ConciergeConfig | null =
    opts?.concierge !== undefined
      ? opts.concierge
      : env.openrouterApiKey
        ? {
            apiKey: env.openrouterApiKey,
            dailyCap: env.conciergeDailyCap,
            fetch: globalThis.fetch,
            now: () => new Date(),
          }
        : null;

  const agentChat =
    opts?.agentChat !== undefined
      ? opts.agentChat
      : env.openrouterApiKey
        ? {
            apiKey: env.openrouterApiKey,
            dailyCap: env.agentChatDailyTurns,
            fetch: globalThis.fetch,
            now: () => new Date(),
          }
        : null;

  const tickets =
    opts?.desktopTickets ?? createDesktopTickets(env.desktopTicketSecret);
  const desktopFetch = opts?.desktopFetch ?? globalThis.fetch;
  const desktopProxyRoute = "/api/desktop/t/:ticket/*";
  const app = Fastify({
    routerOptions: { maxParamLength: 700 },
    logger: {
      serializers: {
        req(req) {
          return {
            method: req.method,
            url:
              req.routeOptions.url === desktopProxyRoute
                ? "/api/desktop/t/[redacted]"
                : redactDesktopUrl(req.url),
            hostname: req.hostname,
            remoteAddress: req.ip,
          };
        },
      },
    },
  });
  app.addHook("onRequest", async (req, reply) => {
    if (
      req.routeOptions.url === desktopProxyRoute ||
      req.raw.url?.startsWith("/api/desktop/t/")
    ) {
      reply.header("Content-Security-Policy", DESKTOP_CSP);
      reply.header("Referrer-Policy", "no-referrer");
      reply.header("Cache-Control", "no-store");
      reply.header("X-Content-Type-Options", "nosniff");
      // Module/asset loads from the opaque client are credential-free CORS.
      reply.header("Access-Control-Allow-Origin", "null");
    }
  });
  async function resolveDesktopTicket(ticket: string) {
    const claims = tickets.verify(ticket);
    if (!claims) return null;
    const [u] = await db
      .select()
      .from(schema.users)
      .where(eq(schema.users.id, claims.userId));
    if (!u || (u.role !== "operator" && u.accountStatus !== "approved"))
      return null;
    return {
      requestId: claims.requestId,
      user: {
        id: u.id,
        name: u.name,
        role: u.role as PortalUser["role"],
        tier: u.tier as PortalUser["tier"],
        email: u.email,
      },
    };
  }

  async function sessionFromToken(
    token: string | null | undefined,
  ): Promise<Session | null> {
    if (!token || !/^[0-9a-f]{64}$/.test(token)) return null;
    const tokenHash = createHash("sha256").update(token).digest("hex");
    const rows = await db
      .select()
      .from(schema.sessions)
      .innerJoin(schema.users, eq(schema.sessions.userId, schema.users.id))
      .where(eq(schema.sessions.tokenHash, tokenHash))
      .limit(1);
    if (rows.length === 0) return null;
    const s = rows[0].sessions;
    const u = rows[0].users;
    if (s.expiresAt.getTime() <= Date.now()) {
      await db
        .delete(schema.sessions)
        .where(eq(schema.sessions.tokenHash, tokenHash));
      return null;
    }
    return {
      user: {
        id: u.id,
        name: u.name,
        role: u.role as PortalUser["role"],
        tier: u.tier as PortalUser["tier"],
        email: u.email,
      },
      tokenHash,
    };
  }

  async function resolveSessionCookie(
    header: string | null | undefined,
  ): Promise<Session | null> {
    return sessionFromToken(cookies.getSession(header ?? undefined));
  }

  async function resolveSession(req: FastifyRequest): Promise<Session | null> {
    return resolveSessionCookie(req.headers.cookie);
  }

  async function sha1Base64(input: string): Promise<string> {
    const digest = createHash("sha1").update(input).digest();
    return digest.toString("base64");
  }

  // Deny cross-site mutations. The configured browser origin(s) plus the
  // API's own origin pass; localhost ports are not wildcards, proxy headers untrusted.
  app.addHook("preHandler", async (req, reply) => {
    if (
      req.method === "GET" ||
      req.method === "HEAD" ||
      req.method === "OPTIONS"
    )
      return;
    const site = req.headers["sec-fetch-site"];
    if (typeof site === "string" && site === "cross-site") {
      return sendErr(
        reply,
        403,
        "cross-site mutations are forbidden",
        "forbidden",
      );
    }
    const origin = req.headers.origin;
    if (typeof origin === "string" && origin.length > 0) {
      let normalized: string | null = null;
      try {
        const parsed = new URL(origin);
        if (parsed.protocol === "http:" || parsed.protocol === "https:")
          normalized = parsed.origin;
      } catch {
        normalized = null;
      }
      if (!normalized || !allowedOrigins.has(normalized)) {
        return sendErr(
          reply,
          403,
          "cross-origin mutations are forbidden",
          "forbidden",
        );
      }
    }
  });

  function requireJsonBody(req: FastifyRequest, reply: FastifyReply): boolean {
    const contentType = req.headers["content-type"] ?? "";
    if (!contentType.includes("application/json")) {
      sendErr(
        reply,
        400,
        "content-type application/json is required",
        "invalid",
      );
      return false;
    }
    return true;
  }

  async function requireOperator(
    req: FastifyRequest,
    reply: FastifyReply,
  ): Promise<Session | null> {
    const session = await resolveSession(req);
    if (!session) {
      sendErr(reply, 401, "session required", "unauthorized");
      return null;
    }
    if (session.user.role !== "operator") {
      sendErr(reply, 403, "operator role required", "forbidden");
      return null;
    }
    return session;
  }

  // Provisioning write paths require an approved account. Operators are
  // exempt; everyone else gets 403 AccountPending until an operator approves.
  async function requireApprovedUser(
    req: FastifyRequest,
    reply: FastifyReply,
  ): Promise<Session | null> {
    const session = await resolveSession(req);
    if (!session) {
      sendErr(reply, 401, "session required", "unauthorized");
      return null;
    }
    if (session.user.role === "operator") return session;
    const rows = await db
      .select({ accountStatus: schema.users.accountStatus })
      .from(schema.users)
      .where(eq(schema.users.id, session.user.id))
      .limit(1);
    if (rows.length === 0 || rows[0].accountStatus !== "approved") {
      sendErr(reply, 403, "account pending approval", "AccountPending");
      return null;
    }
    return session;
  }

  app.setNotFoundHandler((_req, reply) =>
    sendErr(reply, 404, "not found", "not_found"),
  );
  app.setErrorHandler((err, _req, reply) => {
    if (reply.sent) return;
    let status = 500;
    if (
      typeof err === "object" &&
      err !== null &&
      "statusCode" in err &&
      typeof err.statusCode === "number"
    ) {
      status = err.statusCode;
    }
    if (status >= 500) app.log.error(err);
    if (status >= 500) return sendErr(reply, 500, "internal error", "internal");
    const message =
      err instanceof Error && err.message ? err.message : "bad request";
    return sendErr(reply, status, message, "invalid");
  });

  // Polled every few seconds by Traefik and Docker; request logs stay quiet.
  app.get("/api/health", { logLevel: "warn" }, async (_req, reply) => {
    const draining = opts?.draining?.() ?? false;
    return reply.code(draining ? 503 : 200).send({
      ok: !draining,
      mode: env.showcase ? "showcase" : "live",
      version: env.buildSha,
      draining,
    });
  });

  app.get("/api/session", async (req): Promise<SessionResponse> => {
    const session = await resolveSession(req);
    return {
      mode: env.showcase ? "showcase" : "live",
      user: session?.user ?? null,
      personas: env.showcase ? DEMO_PERSONAS : [],
      providers: { google: env.google !== null, github: env.github !== null },
    };
  });

  app.post("/api/demo/session", async (req, reply) => {
    if (!env.showcase)
      return sendErr(reply, 404, "demo logins are disabled", "not_found");
    const parsed = DemoSessionBody.safeParse(req.body);
    if (!parsed.success)
      return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
    const userRows = await db
      .select()
      .from(schema.users)
      .where(eq(schema.users.id, parsed.data.personaId))
      .limit(1);
    if (userRows.length === 0)
      return sendErr(reply, 404, "unknown persona", "not_found");
    const u = userRows[0];
    const old = await resolveSession(req);
    if (old)
      await db
        .delete(schema.sessions)
        .where(eq(schema.sessions.tokenHash, old.tokenHash));
    const now = new Date();
    await db.delete(schema.sessions).where(lt(schema.sessions.expiresAt, now));
    const token = randomBytes(32).toString("hex");
    await db.insert(schema.sessions).values({
      tokenHash: createHash("sha256").update(token).digest("hex"),
      userId: u.id,
      expiresAt: new Date(now.getTime() + SESSION_MAX_AGE_S * 1000),
    });
    reply.header("Set-Cookie", cookies.session(token));
    return {
      mode: env.showcase ? "showcase" : "live",
      user: {
        id: u.id,
        name: u.name,
        role: u.role as PortalUser["role"],
        tier: u.tier as PortalUser["tier"],
        email: u.email,
      },
      personas: DEMO_PERSONAS,
      providers: { google: env.google !== null, github: env.github !== null },
    };
  });

  app.delete("/api/session", async (req, reply) => {
    const session = await resolveSession(req);
    if (session) {
      await db
        .delete(schema.sessions)
        .where(eq(schema.sessions.tokenHash, session.tokenHash));
    }
    // Clearing lives in the successful handler, never in a global hook that also
    // fires for denied cross-site logout attempts.
    reply.header("Set-Cookie", cookies.clearSession());
    return { ok: true };
  });

  registerOAuth(app, db, env, cookies);

  const execWaiter = createExecWaiter(
    opts?.databaseUrl ?? env.databaseUrl,
    (err) => app.log.error({ err }, "machine_exec_done listener failed"),
  );
  registerAgentAccess(app, {
    runtime,
    resolveUser: async (req) => (await resolveSession(req))?.user ?? null,
    requireApprovedUser,
    requireJsonBody,
    waiter: execWaiter,
    version: env.buildSha ?? "dev",
    baseDomain,
    sshGatewayHost,
    operatorQuota,
    operatorExecConcurrency,
  });

  // Managed services and game settings: owner-only panel operations that run
  // on the box through the shared machine_execs queue.
  async function panel<A>(
    reply: FastifyReply,
    effect: Effect.Effect<A, ServiceHttpError, DatabaseTag>,
    send: (value: A) => unknown,
  ) {
    const result = await runtime.runPromise(Effect.either(effect));
    return Either.isRight(result)
      ? send(result.right)
      : sendServiceError(reply, result.left);
  }
  app.get<{ Params: { id: string } }>(
    "/api/requests/:id/services",
    async (req, reply) => {
      const session = await resolveSession(req);
      if (!session)
        return sendErr(reply, 401, "session required", "unauthorized");
      const params = IdParams.safeParse(req.params);
      if (!params.success) return sendErr(reply, 404, "not found", "not_found");
      return panel(
        reply,
        listServices({ user: session.user, requestId: params.data.id }),
        (services) => ({ services }),
      );
    },
  );
  app.post<{ Params: { id: string } }>(
    "/api/requests/:id/services",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      if (!requireJsonBody(req, reply)) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success) return sendErr(reply, 404, "not found", "not_found");
      const parsed = CreateServiceBody.safeParse(req.body);
      if (!parsed.success)
        return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
      return panel(
        reply,
        createService({
          user: session.user,
          requestId: params.data.id,
          body: parsed.data,
        }),
        (service) => reply.code(201).send(service),
      );
    },
  );
  app.put<{ Params: { id: string } }>(
    "/api/services/:id/env",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      if (!requireJsonBody(req, reply)) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success) return sendErr(reply, 404, "not found", "not_found");
      const parsed = SetServiceEnvBody.safeParse(req.body);
      if (!parsed.success)
        return sendErr(reply, 400, "invalid variables", "invalid");
      return panel(
        reply,
        setServiceEnv(execWaiter, {
          user: session.user,
          id: params.data.id,
          body: parsed.data,
        }),
        (service) => service,
      );
    },
  );
  app.put<{ Params: { id: string } }>(
    "/api/services/:id/port",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      if (!requireJsonBody(req, reply)) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success) return sendErr(reply, 404, "not found", "not_found");
      const parsed = SetServicePortBody.safeParse(req.body);
      if (!parsed.success)
        return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
      return panel(
        reply,
        setServicePort(execWaiter, {
          user: session.user,
          id: params.data.id,
          body: parsed.data,
        }),
        (service) => service,
      );
    },
  );
  app.post<{ Params: { id: string } }>(
    "/api/services/:id/domains",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      if (!requireJsonBody(req, reply)) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success) return sendErr(reply, 404, "not found", "not_found");
      const parsed = AddServiceDomainBody.safeParse(req.body);
      if (!parsed.success)
        return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
      return panel(
        reply,
        addServiceDomain({
          user: session.user,
          id: params.data.id,
          body: parsed.data,
          baseDomain,
        }),
        (domain) => reply.code(201).send(domain),
      );
    },
  );
  app.post<{ Params: { id: string; domainId: string } }>(
    "/api/services/:id/domains/:domainId/verify",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      const params = ServiceDomainParams.safeParse(req.params);
      if (!params.success) return sendErr(reply, 404, "not found", "not_found");
      return panel(
        reply,
        verifyServiceDomain(dns, {
          user: session.user,
          id: params.data.id,
          domainId: params.data.domainId,
        }),
        (result) => result,
      );
    },
  );
  app.delete<{ Params: { id: string; domainId: string } }>(
    "/api/services/:id/domains/:domainId",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      const params = ServiceDomainParams.safeParse(req.params);
      if (!params.success) return sendErr(reply, 404, "not found", "not_found");
      return panel(
        reply,
        deleteServiceDomain({
          user: session.user,
          id: params.data.id,
          domainId: params.data.domainId,
        }),
        () => reply.code(204).send(),
      );
    },
  );
  app.post<{ Params: { id: string } }>(
    "/api/services/:id/actions",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      if (!requireJsonBody(req, reply)) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success) return sendErr(reply, 404, "not found", "not_found");
      const parsed = ServiceActionBody.safeParse(req.body);
      if (!parsed.success)
        return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
      return panel(
        reply,
        runServiceAction(execWaiter, {
          user: session.user,
          id: params.data.id,
          action: parsed.data.action,
        }),
        (service) => service,
      );
    },
  );
  app.get<{ Params: { id: string } }>(
    "/api/services/:id/logs",
    async (req, reply) => {
      const session = await resolveSession(req);
      if (!session)
        return sendErr(reply, 401, "session required", "unauthorized");
      const params = IdParams.safeParse(req.params);
      if (!params.success) return sendErr(reply, 404, "not found", "not_found");
      return panel(
        reply,
        readServiceLogs(execWaiter, {
          user: session.user,
          id: params.data.id,
        }),
        (logs) => logs,
      );
    },
  );
  app.delete<{ Params: { id: string } }>(
    "/api/services/:id",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success) return sendErr(reply, 404, "not found", "not_found");
      return panel(
        reply,
        deleteService(execWaiter, { user: session.user, id: params.data.id }),
        () => reply.code(204).send(),
      );
    },
  );
  app.get<{ Params: { id: string } }>(
    "/api/requests/:id/config",
    async (req, reply) => {
      const session = await resolveSession(req);
      if (!session)
        return sendErr(reply, 401, "session required", "unauthorized");
      const params = IdParams.safeParse(req.params);
      if (!params.success) return sendErr(reply, 404, "not found", "not_found");
      return panel(
        reply,
        getGameConfig(execWaiter, {
          user: session.user,
          requestId: params.data.id,
        }),
        (config) => config,
      );
    },
  );
  app.put<{ Params: { id: string } }>(
    "/api/requests/:id/config",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      if (!requireJsonBody(req, reply)) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success) return sendErr(reply, 404, "not found", "not_found");
      const parsed = GameConfigBody.safeParse(req.body);
      if (!parsed.success)
        return sendErr(reply, 400, "invalid settings", "invalid");
      return panel(
        reply,
        putGameConfig(execWaiter, {
          user: session.user,
          requestId: params.data.id,
          body: parsed.data,
        }),
        (config) => config,
      );
    },
  );

  app.post("/api/invites", async (req, reply) => {
    const session = await resolveSession(req);
    if (!session)
      return sendErr(reply, 401, "session required", "unauthorized");
    if (session.user.role !== "operator") {
      return sendErr(reply, 403, "operator role required", "forbidden");
    }
    if (!requireJsonBody(req, reply)) return;
    const parsed = InviteBody.safeParse(req.body);
    if (!parsed.success)
      return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
    try {
      const inserted = await db
        .insert(schema.invites)
        .values({
          email: parsed.data.email,
          tier: parsed.data.tier,
          createdBy: session.user.id,
        })
        .returning();
      const row = inserted[0];
      return reply.code(201).send({
        id: row.id,
        email: row.email,
        tier: row.tier,
        usedAt: row.usedAt ? row.usedAt.toISOString() : null,
        createdAt: row.createdAt.toISOString(),
      });
    } catch (e) {
      if (
        typeof e === "object" &&
        e !== null &&
        "code" in e &&
        e.code === "23505"
      ) {
        return sendErr(reply, 409, "invite already exists", "conflict");
      }
      throw e;
    }
  });

  app.get("/api/invites", async (req, reply) => {
    const session = await resolveSession(req);
    if (!session)
      return sendErr(reply, 401, "session required", "unauthorized");
    if (session.user.role !== "operator") {
      return sendErr(reply, 403, "operator role required", "forbidden");
    }
    const rows = await db
      .select()
      .from(schema.invites)
      .orderBy(desc(schema.invites.createdAt), desc(schema.invites.id));
    return {
      invites: rows.map((r) => ({
        id: r.id,
        email: r.email,
        tier: r.tier,
        usedAt: r.usedAt ? r.usedAt.toISOString() : null,
        createdAt: r.createdAt.toISOString(),
      })),
    };
  });

  // Chat tools have no creation capability. Only POST /api/requests above
  // can create, and only a user's click supplies agentProposalId.
  async function agentResponse(
    reply: FastifyReply,
    action: () => Promise<unknown>,
  ) {
    try {
      return reply.send(await action());
    } catch (error) {
      if (error instanceof AgentProblem)
        return sendErr(reply, error.status, error.message, error.code);
      // SQL/provider error causes may contain message text. Never log or echo them.
      return sendErr(
        reply,
        500,
        "Chat couldn't respond just now. Please try again.",
        "agent_failed",
      );
    }
  }
  app.get("/api/agent/conversations", async (req, reply) => {
    const session = await requireApprovedUser(req, reply);
    if (!session) return;
    return agentResponse(reply, () => listConversations(db, session.user));
  });
  app.post("/api/agent/conversations", async (req, reply) => {
    const session = await requireApprovedUser(req, reply);
    if (!session) return;
    if (!agentChat)
      return sendErr(
        reply,
        503,
        "Chat isn't available right now.",
        "agent_unavailable",
      );
    if (!requireJsonBody(req, reply)) return;
    const parsed = AgentTextBody.safeParse(req.body);
    if (!parsed.success)
      return sendErr(reply, 400, "Please send a short message.", "invalid");
    reply.code(201);
    return agentResponse(reply, () =>
      createConversation(db, session.user, parsed.data.text),
    );
  });
  app.get<{ Params: { id: string } }>(
    "/api/agent/conversations/:id",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, "Invalid conversation.", "invalid");
      return agentResponse(reply, () =>
        getConversation(db, session.user, params.data.id),
      );
    },
  );
  app.post<{ Params: { id: string } }>(
    "/api/agent/conversations/:id/turns",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      if (!agentChat)
        return sendErr(
          reply,
          503,
          "Chat isn't available right now.",
          "agent_unavailable",
        );
      if (!requireJsonBody(req, reply)) return;
      const params = IdParams.safeParse(req.params);
      const parsed = AgentTurnBody.safeParse(req.body);
      if (!params.success || !parsed.success)
        return sendErr(reply, 400, "Please send a short message.", "invalid");
      return agentResponse(reply, () =>
        agentTurn(db, session.user, params.data.id, parsed.data.text, {
          ...agentChat,
          waiter: execWaiter,
          sshGatewayHost,
          operatorQuota,
        }),
      );
    },
  );

  app.delete<{ Params: { id: string } }>(
    "/api/invites/:id",
    async (req, reply) => {
      const session = await resolveSession(req);
      if (!session)
        return sendErr(reply, 401, "session required", "unauthorized");
      if (session.user.role !== "operator") {
        return sendErr(reply, 403, "operator role required", "forbidden");
      }
      const params = IdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const deleted = await db
        .delete(schema.invites)
        .where(eq(schema.invites.id, params.data.id))
        .returning({ id: schema.invites.id });
      if (deleted.length === 0)
        return sendErr(reply, 404, "invite not found", "not_found");
      return { ok: true };
    },
  );

  app.get("/api/admin/ip-lookup", async (req, reply) => {
    const operator = await requireOperator(req, reply);
    if (!operator) return;
    const parsed = IpLookupQuery.safeParse(req.query);
    if (!parsed.success)
      return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
    const result = await runtime.runPromise(
      Effect.either(lookupAddress(parsed.data.address, parsed.data.at)),
    );
    return Either.match(result, {
      onLeft: (error) =>
        error._tag === "InvalidAddress" || error._tag === "InvalidLookupTime"
          ? sendErr(
              reply,
              400,
              error._tag === "InvalidAddress"
                ? "invalid IP address"
                : "invalid lookup time",
              "invalid",
            )
          : sendDomainError(reply, error),
      onRight: (assignments) => ({
        assignments: assignments.map((row) => ({
          ...row,
          assignedAt: row.assignedAt.toISOString(),
          releasedAt: row.releasedAt?.toISOString() ?? null,
        })),
      }),
    });
  });

  app.get("/api/admin/users", async (req, reply) => {
    const operator = await requireOperator(req, reply);
    if (!operator) return;
    const parsed = AdminUsersQuery.safeParse(req.query);
    if (!parsed.success)
      return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
    const page = await runtime.runPromise(
      Effect.either(
        listUsers({
          status: parsed.data.status,
          limit: parsed.data.limit,
          cursor: parsed.data.cursor,
        }),
      ),
    );
    return Either.match(page, {
      onLeft: (e) => sendAdminError(reply, e),
      onRight: (p) => ({
        users: p.users.map(toAdminUser),
        hasMore: p.hasMore,
        nextCursor: p.nextCursor,
      }),
    });
  });

  app.post<{ Params: { id: string } }>(
    "/api/admin/users/:id/approve",
    async (req, reply) => {
      const operator = await requireOperator(req, reply);
      if (!operator) return;
      if (!requireJsonBody(req, reply)) return;
      const params = UserIdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const parsed = TechnicalLevelBody.safeParse(req.body);
      if (!parsed.success)
        return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
      const result = await runtime.runPromise(
        Effect.either(
          approveUser(
            params.data.id,
            operator.user.id,
            parsed.data.technicalLevel,
          ),
        ),
      );
      return Either.match(result, {
        onLeft: (e) => sendAdminError(reply, e),
        onRight: (row) => toAdminUser(row),
      });
    },
  );

  app.post<{ Params: { id: string } }>(
    "/api/admin/users/:id/reject",
    async (req, reply) => {
      const operator = await requireOperator(req, reply);
      if (!operator) return;
      if (!requireJsonBody(req, reply)) return;
      const params = UserIdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const parsed = RejectUserBody.safeParse(req.body);
      if (!parsed.success)
        return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
      const trimmedReason = parsed.data.reason?.trim() ?? "";
      const result = await runtime.runPromise(
        Effect.either(
          rejectUser(
            params.data.id,
            operator.user.id,
            trimmedReason ? trimmedReason : undefined,
          ),
        ),
      );
      return Either.match(result, {
        onLeft: (e) => sendAdminError(reply, e),
        onRight: (row) => toAdminUser(row),
      });
    },
  );

  app.patch<{ Params: { id: string } }>(
    "/api/admin/users/:id/classification",
    async (req, reply) => {
      const operator = await requireOperator(req, reply);
      if (!operator) return;
      if (!requireJsonBody(req, reply)) return;
      const params = UserIdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const parsed = TechnicalLevelBody.safeParse(req.body);
      if (!parsed.success)
        return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
      const result = await runtime.runPromise(
        Effect.either(
          setClassification(
            params.data.id,
            operator.user.id,
            parsed.data.technicalLevel,
          ),
        ),
      );
      return Either.match(result, {
        onLeft: (e) => sendAdminError(reply, e),
        onRight: (row) => toAdminUser(row),
      });
    },
  );

  app.get("/api/admin/actions", async (req, reply) => {
    const operator = await requireOperator(req, reply);
    if (!operator) return;
    const parsed = AdminActionsQuery.safeParse(req.query);
    if (!parsed.success)
      return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
    let cursor: AuditCursor | undefined;
    if (parsed.data.cursor !== undefined) {
      const decoded = decodeAuditCursor(parsed.data.cursor);
      if (!decoded) return sendErr(reply, 400, "invalid cursor", "invalid");
      cursor = decoded;
    }
    const page = await runtime.runPromise(
      Effect.either(
        listActions({
          targetUserId: parsed.data.targetUserId,
          limit: parsed.data.limit,
          cursor,
        }),
      ),
    );
    return Either.match(page, {
      onLeft: (e) => sendDomainError(reply, e),
      onRight: (p) => ({
        actions: p.actions.map((a) => ({
          id: a.id,
          targetUserId: a.targetUserId,
          actorId: a.actorId,
          action: a.action,
          detail: a.detail,
          createdAt: a.createdAt.toISOString(),
        })),
        hasMore: p.hasMore,
        nextCursor:
          p.hasMore && p.nextCursor
            ? Buffer.from(
                `${p.nextCursor.createdAt}|${p.nextCursor.id}`,
                "utf8",
              ).toString("base64url")
            : null,
      }),
    });
  });

  app.get("/api/plans", async () => PLANS);

  app.get("/api/dashboard", async (req, reply) => {
    const session = await resolveSession(req);
    if (!session)
      return sendErr(reply, 401, "session required", "unauthorized");
    const requests = await db
      .select()
      .from(schema.serverRequests)
      .where(
        and(
          eq(schema.serverRequests.ownerId, session.user.id),
          ne(schema.serverRequests.status, "deleted"),
        ),
      )
      .orderBy(
        desc(schema.serverRequests.createdAt),
        desc(schema.serverRequests.id),
      );
    const eventRows = await db
      .select({ event: schema.activityEvents })
      .from(schema.activityEvents)
      .innerJoin(
        schema.serverRequests,
        eq(schema.activityEvents.requestId, schema.serverRequests.id),
      )
      .where(eq(schema.serverRequests.ownerId, session.user.id))
      .orderBy(
        desc(schema.activityEvents.createdAt),
        desc(schema.activityEvents.id),
      )
      .limit(ACTIVITY_PAGE_DEFAULT);
    const events = eventRows.map((r) => r.event);
    const usage = { servers: 0, cpu: 0, memoryMb: 0, diskGb: 0 };
    for (const r of requests) {
      if (QUOTA_HOLDING_STATUSES.some((s) => s === r.status)) {
        usage.servers += 1;
        usage.cpu += r.cpu;
        usage.memoryMb += r.memoryMb;
        usage.diskGb += r.diskGb;
      }
    }
    const [gpuHeld] = await db
      .select({ n: count() })
      .from(schema.serverRequests)
      .where(GPU_HOLDING);
    return {
      user: session.user,
      quota: quotaForUser(session.user, operatorQuota),
      usage,
      gpu: { used: gpuHeld?.n ?? 0, limit: GPU_SERVER_LIMIT },
      requests: requests.map(serializeRequest),
      activity: events.map(toActivityEvent),
    } satisfies DashboardResponse;
  });
  app.get("/api/activity", async (req, reply) => {
    const session = await resolveSession(req);
    if (!session)
      return sendErr(reply, 401, "session required", "unauthorized");
    const parsed = ActivityQuery.safeParse(req.query);
    if (!parsed.success)
      return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
    const conditions = [eq(schema.serverRequests.ownerId, session.user.id)];
    if (parsed.data.cursor !== undefined) {
      const decoded = decodeActivityCursor(parsed.data.cursor);
      if (!decoded) return sendErr(reply, 400, "invalid cursor", "invalid");
      conditions.push(
        or(
          lt(schema.activityEvents.createdAt, decoded.createdAt),
          and(
            eq(schema.activityEvents.createdAt, decoded.createdAt),
            lt(schema.activityEvents.id, decoded.id),
          ),
        )!,
      );
    }
    const rows = await db
      .select({ event: schema.activityEvents })
      .from(schema.activityEvents)
      .innerJoin(
        schema.serverRequests,
        eq(schema.activityEvents.requestId, schema.serverRequests.id),
      )
      .where(and(...conditions))
      .orderBy(
        desc(schema.activityEvents.createdAt),
        desc(schema.activityEvents.id),
      )
      .limit(parsed.data.limit + 1);
    const hasMore = rows.length > parsed.data.limit;
    const items = rows.slice(0, parsed.data.limit).map((r) => r.event);
    const last = items[items.length - 1];
    return {
      activity: items.map(toActivityEvent),
      hasMore,
      nextCursor:
        hasMore && last
          ? Buffer.from(
              `${last.createdAt.toISOString()}|${last.id}`,
              "utf8",
            ).toString("base64url")
          : null,
    };
  });

  app.post("/api/requests", async (req, reply) => {
    const session = await requireApprovedUser(req, reply);
    if (!session) return;
    if (!requireJsonBody(req, reply)) return;
    const parsed = CreateRequestBody.safeParse(req.body);
    if (!parsed.success)
      return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
    const validation = validateServerSetup(parsed.data, session.user.tier);
    if (!validation.ok)
      return sendErr(
        reply,
        validation.status,
        validation.message,
        validation.code,
      );
    const plan = validation.plan;
    const recipeId: StoredRecipeId | null =
      parsed.data.recipeId === undefined || parsed.data.recipeId === "none"
        ? null
        : parsed.data.recipeId;
    // The worker installs sshd on containers too, so all plans accept ssh keys.
    const created = await runtime.runPromise(
      Effect.either(
        createRequest({
          user: session.user,
          agentProposalId: parsed.data.agentProposalId,
          name: parsed.data.name,
          plan,
          baseDomain,
          sshPubkey: parsed.data.sshPubkey,
          recipeId,
          // Recorded only for a recipe that has a license to accept.
          eulaAccepted:
            recipeId !== null &&
            RECIPES[recipeId].eula !== null &&
            parsed.data.eulaAccepted === true,
          operatorQuota,
        }),
      ),
    );
    return Either.match(created, {
      onLeft: (e) => sendDomainError(reply, e),
      onRight: (row) => reply.code(201).send(serializeRequest(row)),
    });
  });

  // Suggests a use case, plan and recipe from free text. Creates nothing; the
  // client confirms and then calls POST /api/requests.
  app.post("/api/concierge/suggest", async (req, reply) => {
    const session = await requireApprovedUser(req, reply);
    if (!session) return;
    if (!concierge) {
      return sendErr(
        reply,
        503,
        "suggestions are not configured",
        "concierge_unavailable",
      );
    }
    if (!requireJsonBody(req, reply)) return;
    const parsed = SuggestBody.safeParse(req.body);
    if (!parsed.success)
      return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
    if (containsSecret(parsed.data.text))
      return sendErr(reply, 400, SECRET_GUARD_COPY, "secret_detected");
    const result = await runtime.runPromise(
      Effect.either(
        suggest({
          user: session.user,
          text: parsed.data.text,
        }),
      ).pipe(Effect.provideService(ConciergeConfigTag, concierge)),
    );
    return Either.match(result, {
      onLeft: (e) => {
        if (e._tag === "ConciergeUpstream")
          req.log.warn({ code: e.code }, "concierge upstream failure");
        return sendConciergeError(reply, e);
      },
      onRight: (suggestion) => reply.send(suggestion),
    });
  });

  app.delete<{ Params: { id: string } }>(
    "/api/requests/:id",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      // Existence, ownership and non-deleted are rechecked under row lock inside the
      // transaction, so a losing concurrent cancellation gets 404, never a duplicate event.
      const cancelled = await runtime.runPromise(
        Effect.either(
          cancelRequest({ id: params.data.id, user: session.user }),
        ),
      );
      return Either.match(cancelled, {
        onLeft: (e) => sendDomainError(reply, e),
        onRight: () => ({ ok: true as const }),
      });
    },
  );

  app.get("/api/approvals", async (req, reply) => {
    const session = await resolveSession(req);
    if (!session)
      return sendErr(reply, 401, "session required", "unauthorized");
    if (session.user.role !== "operator") {
      return sendErr(reply, 403, "operator role required", "forbidden");
    }
    const rows = await db
      .select()
      .from(schema.serverRequests)
      .where(eq(schema.serverRequests.status, "pending_approval"))
      .orderBy(
        desc(schema.serverRequests.createdAt),
        desc(schema.serverRequests.id),
      );
    return { requests: rows.map(serializeRequest) };
  });

  app.get("/api/instances", async (req, reply) => {
    const session = await resolveSession(req);
    if (!session)
      return sendErr(reply, 401, "session required", "unauthorized");
    if (session.user.role !== "operator") {
      return sendErr(reply, 403, "operator role required", "forbidden");
    }
    const rows = await db
      .select()
      .from(schema.serverRequests)
      .where(
        inArray(schema.serverRequests.status, [
          "approved",
          "provisioning",
          "running",
          "stopped",
        ]),
      )
      .orderBy(
        desc(schema.serverRequests.createdAt),
        desc(schema.serverRequests.id),
      );
    return { requests: rows.map(serializeRequest) };
  });

  app.post<{ Params: { id: string } }>(
    "/api/requests/:id/decision",
    async (req, reply) => {
      const session = await resolveSession(req);
      if (!session)
        return sendErr(reply, 401, "session required", "unauthorized");
      if (session.user.role !== "operator") {
        return sendErr(reply, 403, "operator role required", "forbidden");
      }
      if (!requireJsonBody(req, reply)) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const parsed = DecisionBody.safeParse(req.body);
      if (!parsed.success)
        return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
      const trimmedReason = parsed.data.reason?.trim() ?? "";
      const reason = trimmedReason ? trimmedReason : null;
      const decided = await runtime.runPromise(
        Effect.either(
          decideRequest({
            id: params.data.id,
            actorName: session.user.name,
            decision: parsed.data.decision,
            reason,
          }),
        ),
      );
      return Either.match(decided, {
        onLeft: (e) => sendDomainError(reply, e),
        onRight: (row) => serializeRequest(row),
      });
    },
  );

  app.post<{ Params: { id: string } }>(
    "/api/requests/:id/stop",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const stopped = await runtime.runPromise(
        Effect.either(stopInstance({ id: params.data.id, user: session.user })),
      );
      return Either.match(stopped, {
        onLeft: (e) => sendDomainError(reply, e),
        onRight: (row) => serializeRequest(row),
      });
    },
  );

  app.post<{ Params: { id: string } }>(
    "/api/requests/:id/start",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const started = await runtime.runPromise(
        Effect.either(
          startInstance({ id: params.data.id, user: session.user }),
        ),
      );
      return Either.match(started, {
        onLeft: (e) => sendDomainError(reply, e),
        onRight: (row) => serializeRequest(row),
      });
    },
  );

  app.post<{ Params: { id: string } }>(
    "/api/requests/:id/retry",
    async (req, reply) => {
      const session = await resolveSession(req);
      if (!session)
        return sendErr(reply, 401, "session required", "unauthorized");
      if (session.user.role !== "operator") {
        return sendErr(reply, 403, "operator role required", "forbidden");
      }
      const params = IdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const retried = await runtime.runPromise(
        Effect.either(retryProvision({ id: params.data.id })),
      );
      return Either.match(retried, {
        onLeft: (e) => sendDomainError(reply, e),
        onRight: (row) => serializeRequest(row),
      });
    },
  );

  // Owner re-runs a failed setup recipe on the running box (idempotent steps).
  app.post<{ Params: { id: string } }>(
    "/api/requests/:id/setup/retry",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const retried = await runtime.runPromise(
        Effect.either(retrySetup({ id: params.data.id, user: session.user })),
      );
      return Either.match(retried, {
        onLeft: (e) => sendDomainError(reply, e),
        onRight: (row) => serializeRequest(row),
      });
    },
  );

  app.put<{ Params: { id: string } }>(
    "/api/requests/:id/web",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      if (!requireJsonBody(req, reply)) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const parsed = SetBoxWebBody.safeParse(req.body);
      if (!parsed.success)
        return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
      return panel(
        reply,
        setBoxWeb({
          user: session.user,
          requestId: params.data.id,
          baseDomain,
          body: parsed.data,
        }),
        (row) => serializeRequest(row),
      );
    },
  );

  // Credentials flow: the box's SSH password, minted by the worker and shown
  // once (then cleared). It signs in through the SSH gateway, which holds its
  // hash; the box itself accepts keys only. Desktop VNC uses its own
  // persistent desktop_password via the DesktopSession gate + sandboxed proxy
  // below — never this endpoint.
  app.get<{ Params: { id: string } }>(
    "/api/requests/:id/credentials",
    async (req, reply) => {
      const session = await resolveSession(req);
      if (!session)
        return sendErr(reply, 401, "session required", "unauthorized");
      const params = IdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const credentials = await runtime.runPromise(
        Effect.either(
          readInstancePassword({ id: params.data.id, user: session.user }),
        ),
      );
      return Either.match(credentials, {
        onLeft: (e) => sendDomainError(reply, e),
        onRight: ({ password }) => ({ password }) satisfies CredentialsResponse,
      });
    },
  );

  // Owner mints a new SSH password for the gateway, shown once; only its
  // hash is kept. Operators get no cross-tenant credential.
  app.post<{ Params: { id: string } }>(
    "/api/requests/:id/ssh-password",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const reset = await runtime.runPromise(
        Effect.either(
          resetSshPassword({ id: params.data.id, user: session.user }),
        ),
      );
      return Either.match(reset, {
        onLeft: (e) => sendDomainError(reply, e),
        onRight: ({ password }) => {
          reply.header("Cache-Control", "no-store");
          return { password } satisfies SshPasswordResponse;
        },
      });
    },
  );

  app.get<{ Params: { id: string } }>(
    "/api/requests/:id/ssh-sessions",
    async (req, reply) => {
      const session = await resolveSession(req);
      if (!session)
        return sendErr(reply, 401, "session required", "unauthorized");
      const params = IdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const sessions = await runtime.runPromise(
        Effect.either(
          listRequestSshSessions({ id: params.data.id, user: session.user }),
        ),
      );
      return Either.match(sessions, {
        onLeft: (e) => sendDomainError(reply, e),
        onRight: (rows) =>
          ({
            sessions: rows.map(toSshGatewaySession),
          }) satisfies SshGatewaySessionsResponse,
      });
    },
  );

  app.get("/api/admin/ssh/sessions", async (req, reply) => {
    const operator = await requireOperator(req, reply);
    if (!operator) return;
    const parsed = AdminSshSessionsQuery.safeParse(req.query);
    if (!parsed.success)
      return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
    let before: SessionCursor | undefined;
    if (parsed.data.before !== undefined) {
      const decoded = decodeSessionCursor(parsed.data.before);
      if (!decoded) return sendErr(reply, 400, "invalid cursor", "invalid");
      before = decoded;
    }
    const page = await runtime.runPromise(
      Effect.either(
        listSshSessions({
          requestId: parsed.data.requestId,
          userId: parsed.data.userId,
          ip: parsed.data.ip,
          before,
          limit: parsed.data.limit,
        }),
      ),
    );
    return Either.match(page, {
      onLeft: (e) => sendDomainError(reply, e),
      onRight: (p) =>
        ({
          sessions: p.sessions.map(toSshGatewaySession),
          nextBefore: p.nextBefore
            ? Buffer.from(
                `${p.nextBefore.startedAt}|${p.nextBefore.id}`,
                "utf8",
              ).toString("base64url")
            : null,
        }) satisfies AdminSshSessionsResponse,
    });
  });

  app.get("/api/admin/ssh/bans", async (req, reply) => {
    const operator = await requireOperator(req, reply);
    if (!operator) return;
    const parsed = AdminSshBansQuery.safeParse(req.query);
    if (!parsed.success)
      return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
    const bans = await runtime.runPromise(
      Effect.either(listSshBans(parsed.data.state)),
    );
    return Either.match(bans, {
      onLeft: (e) => sendDomainError(reply, e),
      onRight: (rows) =>
        ({ bans: rows.map(toSshGatewayBan) }) satisfies SshGatewayBansResponse,
    });
  });

  app.post("/api/admin/ssh/bans", async (req, reply) => {
    const operator = await requireOperator(req, reply);
    if (!operator) return;
    if (!requireJsonBody(req, reply)) return;
    const parsed = CreateSshBanBody.safeParse(req.body);
    if (!parsed.success)
      return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
    const body = parsed.data;
    const created = await runtime.runPromise(
      Effect.either(
        createSshBan({
          target:
            body.scope === "ip"
              ? { scope: "ip", cidr: body.cidr }
              : { scope: "password", requestId: body.requestId },
          minutes: body.minutes,
          reason: body.reason,
          operatorId: operator.user.id,
        }),
      ),
    );
    return Either.match(created, {
      onLeft: (e) => sendDomainError(reply, e),
      onRight: (row) => reply.code(201).send(toSshGatewayBan(row)),
    });
  });

  app.post<{ Params: { id: string } }>(
    "/api/admin/ssh/bans/:id/lift",
    async (req, reply) => {
      const operator = await requireOperator(req, reply);
      if (!operator) return;
      const params = SshBanIdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const lifted = await runtime.runPromise(
        Effect.either(
          liftSshBan({
            id: params.data.id,
            operatorId: operator.user.id,
          }),
        ),
      );
      return Either.match(lifted, {
        onLeft: (e) => sendSshBanError(reply, e),
        onRight: (row) => toSshGatewayBan(row),
      });
    },
  );

  app.get("/api/admin/ssh/stats", async (req, reply) => {
    const operator = await requireOperator(req, reply);
    if (!operator) return;
    const parsed = AdminSshStatsQuery.safeParse(req.query);
    if (!parsed.success)
      return sendErr(reply, 400, zodMessage(parsed.error.issues), "invalid");
    const stats = await runtime.runPromise(
      Effect.either(sshStatsByHour(parsed.data.hours)),
    );
    return Either.match(stats, {
      onLeft: (e) => sendDomainError(reply, e),
      onRight: (rows) =>
        ({
          stats: rows.map((r) => ({ ...r, hour: r.hour.toISOString() })),
        }) satisfies SshGatewayStatsResponse,
    });
  });

  // The authenticated panel mints a bounded bearer capability. Guest content
  // is sandboxed to an opaque origin; panel cookies never authorize its proxy.
  app.get<{ Params: { id: string } }>(
    "/api/requests/:id/desktop",
    async (req, reply) => {
      const session = await requireApprovedUser(req, reply);
      if (!session) return;
      const params = IdParams.safeParse(req.params);
      if (!params.success)
        return sendErr(reply, 400, zodMessage(params.error.issues), "invalid");
      const gated = await runtime.runPromise(
        Effect.either(
          readDesktopSession({ id: params.data.id, user: session.user }),
        ),
      );
      return Either.match(gated, {
        onLeft: (e) => sendDomainError(reply, e),
        onRight: ({ desktopUser, desktopPassword }) => {
          reply.header("Cache-Control", "no-store");
          const ticket = tickets.mint(params.data.id, session.user.id);
          const base = `/api/desktop/t/${ticket}/`;
          const wsPath = `api/desktop/t/${ticket}/websockify`;
          return {
            url:
              `${base}#password=${encodeURIComponent(desktopPassword)}` +
              `&autoconnect=true&resize=scale&path=${encodeURIComponent(wsPath)}`,
            desktopUser,
          } satisfies DesktopSessionResponse;
        },
      });
    },
  );

  // Capability HTTP proxy. Every asset/error has a response sandbox too,
  // including direct top-level navigation. No incoming cookies are forwarded.
  app.get<{ Params: { ticket: string; "*": string } }>(
    desktopProxyRoute,
    async (req, reply) => {
      const viewer = await resolveDesktopTicket(req.params.ticket);
      if (!viewer)
        return sendErr(reply, 401, "desktop ticket required", "unauthorized");
      const gated = await runtime.runPromise(
        Effect.either(
          readDesktopSession({ id: viewer.requestId, user: viewer.user }),
        ),
      );
      if (Either.isLeft(gated)) return sendDomainError(reply, gated.left);
      const { desktopUser, backendHost, backendPort, desktopPassword } =
        gated.right;
      const rawUrl = req.raw.url ?? "/";
      const prefix = `/api/desktop/t/${req.params.ticket}/`;
      // Keep the raw asset path/query, regardless of encoded static segments.
      const after = rawUrl.split("/").slice(5).join("/");
      const target = `https://${backendHost}:${backendPort}/${after}`;
      let upstream: Response;
      try {
        upstream = await desktopFetch(target, {
          redirect: "manual",
          signal: AbortSignal.timeout(15000),
          headers: {
            Authorization:
              "Basic " +
              Buffer.from(`${desktopUser}:${desktopPassword}`).toString(
                "base64",
              ),
          },
          // Kasm serves a self-signed snakeoil cert; Traefik already uses
          // insecureSkipVerify for the same backend.
          // @ts-expect-error Bun-only TLS option (node types lack it).
          tls: { rejectUnauthorized: false },
        });
      } catch {
        return sendErr(reply, 502, "desktop unreachable", "internal");
      }
      const contentType = upstream.headers.get("content-type");
      if (contentType) reply.header("content-type", contentType);

      // COOP/COEP stripped by omission: Kasm's require-corp + same-origin
      // would blank the sandboxed iframe. No framing headers upstream.
      const rawBody = Buffer.from(await upstream.arrayBuffer());
      // Anchor relative Kasm asset URLs (dist/, vendor/, app/) to this
      // prefix: without this the page resolves them against /desktop/ and
      // every bundle 404s. Only for HTML; binaries pass through.
      if (
        upstream.status === 200 &&
        (contentType ?? "").includes("text/html")
      ) {
        const html = desktopHtml(rawBody.toString("utf8"), prefix, [
          ...allowedOrigins,
        ]);
        return reply.code(upstream.status).send(html);
      }
      if (upstream.status === 200 && (contentType ?? "").includes("javascript"))
        return reply
          .code(upstream.status)
          .send(desktopJavascript(rawBody.toString("utf8"), after));
      return reply.code(upstream.status).send(rawBody);
    },
  );
  // WebSocket upgrades use the same capability and current ownership gate.
  // The guest gets Basic auth and Origin: null, never the panel cookie.
  // Node http server 'upgrade' args are (req, socket, head) — req first.
  app.server.on("upgrade", (...rawArgs: unknown[]) => {
    const upgradeReq = rawArgs[0] as {
      url?: unknown;
      headers: Record<string, unknown>;
    };
    const socket = rawArgs[1] as import("node:net").Socket;
    const getHeader = (name: string): string | undefined => {
      const value = upgradeReq?.headers?.[name];
      return typeof value === "string" ? value : undefined;
    };
    if (!upgradeReq || typeof upgradeReq !== "object") {
      socket.destroy();
      return;
    }
    void (async () => {
      try {
        const rawUrl = typeof upgradeReq.url === "string" ? upgradeReq.url : "";
        const match = rawUrl.match(
          /^\/api\/desktop\/t\/([A-Za-z0-9_.-]+)\/(.*)$/,
        );
        if (!match?.[1]) {
          socket.write("HTTP/1.1 404 Not Found\r\n\r\n");
          socket.destroy();
          return;
        }
        const ticket = match[1];
        const after = match[2] ?? "";
        const viewer = await resolveDesktopTicket(ticket);
        if (!viewer) {
          socket.write("HTTP/1.1 401 Unauthorized\r\n\r\n");
          socket.destroy();
          return;
        }
        const gated = await runtime.runPromise(
          Effect.either(
            readDesktopSession({ id: viewer.requestId, user: viewer.user }),
          ),
        );
        if (Either.isLeft(gated)) {
          socket.write("HTTP/1.1 404 Not Found\r\n\r\n");
          socket.destroy();
          return;
        }
        const { desktopUser, backendHost, backendPort, desktopPassword } =
          gated.right;
        const { connect } = tls;
        const basic = Buffer.from(`${desktopUser}:${desktopPassword}`).toString(
          "base64",
        );
        const guest = connect({
          host: backendHost,
          port: backendPort,
          rejectUnauthorized: false,
        });
        await new Promise<void>((resolve, reject) => {
          guest.once("secureConnect", () => resolve());
          guest.once("error", reject);
        });
        const incoming = getHeader("sec-websocket-protocol");
        const protocols =
          typeof incoming === "string" && incoming.length > 0
            ? incoming
            : "binary";
        // The browser client is opaque; guest credentials are capability-scoped.
        const origin = "null";
        // The client dials the capability subpath;
        // the guest serves the channel at its root — strip the prefix.
        const proxyPrefix = `api/desktop/t/${ticket}/`;
        const guestWsPath = after.startsWith(proxyPrefix)
          ? `/${after.slice(proxyPrefix.length)}`
          : "/websockify";
        guest.write(
          `GET ${guestWsPath} HTTP/1.1\r\n` +
            `Host: ${backendHost}:${backendPort}\r\n` +
            "Upgrade: websocket\r\n" +
            "Connection: Upgrade\r\n" +
            `Sec-WebSocket-Key: ${getHeader("sec-websocket-key") ?? ""}\r\n` +
            `Sec-WebSocket-Protocol: ${protocols}\r\n` +
            `Sec-WebSocket-Version: ${getHeader("sec-websocket-version") ?? "13"}\r\n` +
            (origin.length > 0 ? `Origin: ${origin}\r\n` : "") +
            `Authorization: Basic ${basic}\r\n\r\n`,
        );
        let head2 = await new Promise<string>((resolve, reject) => {
          let acc = "";
          const onData = (chunk: Buffer) => {
            acc += chunk.toString("latin1");
            if (acc.includes("\r\n\r\n")) {
              guest.off("data", onData);
              resolve(acc);
            }
          };
          guest.on("data", onData);
          guest.once("error", reject);
        });
        if (!head2.startsWith("HTTP/1.1 101")) {
          socket.write("HTTP/1.1 502 Bad Gateway\r\n\r\n");
          socket.destroy();
          guest.destroy();
          return;
        }
        const extraHeaderEnd = head2.indexOf("\r\n\r\n") + 4;
        const extraLatin1 = head2.slice(extraHeaderEnd);
        const acceptKey = await sha1Base64(
          `${getHeader("sec-websocket-key") ?? ""}258EAFA5-E914-47DA-95CA-C5AB0DC85B11`,
        );
        socket.write(
          "HTTP/1.1 101 Switching Protocols\r\n" +
            "Upgrade: websocket\r\n" +
            "Connection: Upgrade\r\n" +
            `Sec-WebSocket-Accept: ${acceptKey}\r\n` +
            `Sec-WebSocket-Protocol: ${protocols.split(",")[0]?.trim() ?? "binary"}\r\n\r\n`,
        );
        // The guest's 101 and its first RFB frame arrive in one TLS packet:
        // the header reader above already consumed those bytes into a JS
        // string. Re-emit them as binary (latin1, not utf8) so the 0x82
        // WS frame + "RFB 003.008" version survive the relay.
        if (extraLatin1.length > 0) {
          socket.write(Buffer.from(extraLatin1, "latin1"));
        }
        socket.pipe(guest);
        guest.pipe(socket);
        socket.once("close", () => guest.destroy());
        guest.once("close", () => socket.destroy());
      } catch {
        try {
          socket.write("HTTP/1.1 502 Bad Gateway\r\n\r\n");
        } catch {
          // Socket already gone; nothing to report.
        }
        socket.destroy();
      }
    })();
  });

  app.addHook("onClose", async () => {
    await execWaiter.close();
    await runtime.dispose();
    if (handle) await handle.sql.end();
  });

  return app;
}
