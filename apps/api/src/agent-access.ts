import postgres from "postgres";
import type { FastifyInstance, FastifyReply, FastifyRequest } from "fastify";
import { Effect, Either, type ManagedRuntime } from "effect";
import { z } from "zod";
import {
  ACCESS_SCOPES,
  ACCESS_TOKEN_PATTERN,
  CreateAccessTokenBody,
  CreateServiceBody,
  DecisionBody,
  EXEC_OUTPUT_MAX_BYTES,
  EXEC_TIMEOUT_DEFAULT_S,
  ExecBody,
  FILE_MAX_BYTES,
  FILE_READ_DEFAULT_BYTES,
  PLANS,
  PowerBody,
  RECIPES,
  ReadFileBody,
  ServiceActionBody,
  SetBoxWebBody,
  SetServicePortBody,
  WriteFileBody,
  gameAddressOf,
  type AccessScope,
  type AccessToken,
  type AgentMachine,
  type CreatedAccessToken,
  type ExecInput,
  type ExecResult,
  type FileReadResult,
  type FileWriteResult,
  type MachineCapability,
  type ManagedService,
  type PortalUser,
  type PowerInput,
  type Quota,
  type ReadFileInput,
  type RequestStatus,
  type ServiceListResponse,
  type ServiceLogs,
  type StoredRecipeId,
  type TokenInfoResponse,
} from "@homehost/shared";
import type { DatabaseTag } from "./domain/Database.js";
import type {
  DbFailure,
  GpuCapacityExhausted,
  InvalidTransition,
  QuotaExceeded,
  RequestNotFound,
  SubdomainTaken,
  TransitionConflict,
} from "./domain/errors.js";
import {
  AccessTokenLimit,
  AccessTokenNotFound,
  AmbiguousMachine,
  ExecBusy,
  MachineNotVisible,
  authenticateAccessToken,
  createAccessToken,
  executeExec,
  ExecFailed,
  ExecTimeout,
  listAccessTokens,
  listVisibleMachines,
  resolveMachine,
  revokeAccessToken,
  type AccessTokenRow,
  type AuthenticatedToken,
  type ExecOperation,
  type ExecRow,
  type MachineRow,
} from "./domain/agent-access.js";
import {
  createService,
  deleteService,
  listServices,
  readServiceLogs,
  runServiceAction,
  setServicePort,
} from "./domain/services.js";
import {
  cancelRequest,
  createRequest,
  decideRequest,
  retryProvision,
  retrySetup,
  startInstance,
  stopInstance,
} from "./domain/requests.js";
import {
  CreateRequestBody,
  validateServerSetup,
} from "./domain/request-validation.js";
import { sshGatewayOf } from "./domain/ssh-gateway.js";
import { setBoxWeb } from "./domain/box-web.js";
import type {
  BoxConflict,
  BoxError,
  BoxInvalid,
  BoxNotFound,
} from "./domain/box.js";

type Runtime = ManagedRuntime.ManagedRuntime<DatabaseTag, never>;

export interface AgentAccessDeps {
  runtime: Runtime;
  resolveUser(req: FastifyRequest): Promise<PortalUser | null>;
  requireApprovedUser(
    req: FastifyRequest,
    reply: FastifyReply,
  ): Promise<{ user: PortalUser } | null>;
  requireJsonBody(req: FastifyRequest, reply: FastifyReply): boolean;
  waiter: ExecWaiter;
  version: string;
  baseDomain: string;
  sshGatewayHost: string | null;
  operatorQuota?: Partial<Quota> | null;
  operatorExecConcurrency?: number | null;
}

interface AgentFailure {
  status: number;
  code: string;
  error: string;
}
type Outcome<T> =
  | { ok: true; value: T; status?: number }
  | { ok: false; failure: AgentFailure };

type AgentError =
  | AccessTokenNotFound
  | AccessTokenLimit
  | MachineNotVisible
  | AmbiguousMachine
  | ExecBusy
  | ExecFailed
  | ExecTimeout
  | RequestNotFound
  | InvalidTransition
  | QuotaExceeded
  | GpuCapacityExhausted
  | SubdomainTaken
  | TransitionConflict
  | DbFailure;

const failure = (status: number, code: string, error: string) => ({
  ok: false as const,
  failure: { status, code, error },
});

function agentFailure(e: AgentError): AgentFailure {
  switch (e._tag) {
    case "AccessTokenNotFound":
      return { status: 404, code: "not_found", error: "token not found" };
    case "AccessTokenLimit":
      return {
        status: 429,
        code: "token_limit",
        error: "too many active tokens; revoke one first",
      };
    case "MachineNotVisible":
    case "RequestNotFound":
      return { status: 404, code: "not_found", error: "machine not found" };
    case "AmbiguousMachine":
      return {
        status: 409,
        code: "ambiguous_machine",
        error: "several machines share that name; use its id",
      };
    case "ExecBusy":
      return {
        status: 429,
        code: "exec_busy",
        error: "this token already has 4 operations in flight",
      };
    case "ExecFailed":
      return execFailure(e.row);
    case "ExecTimeout":
      return {
        status: 504,
        code: "exec_timeout",
        error: "no worker finished the operation in time",
      };
    case "InvalidTransition":
      return { status: 409, code: "conflict", error: e.message };
    case "QuotaExceeded":
      return { status: 429, code: "quota", error: "quota exceeded" };
    case "GpuCapacityExhausted":
      return {
        status: 429,
        code: "gpu_capacity",
        error: "gpu capacity exhausted",
      };
    case "SubdomainTaken":
      return {
        status: 409,
        code: "conflict",
        error: "subdomain already taken",
      };
    case "TransitionConflict":
      return {
        status: 409,
        code: "conflict",
        error: "request is no longer pending",
      };
    case "DbFailure":
      throw e.cause;
    default: {
      const _exhaustive: never = e;
      throw _exhaustive;
    }
  }
}

function sendFailure(reply: FastifyReply, f: AgentFailure) {
  return reply.code(f.status).send({ error: f.error, code: f.code });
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

function toAccessToken(row: AccessTokenRow): AccessToken {
  return {
    id: row.id,
    name: row.name,
    hint: row.tokenHint,
    scopes: row.scopes.filter((s): s is AccessScope =>
      (ACCESS_SCOPES as readonly string[]).includes(s),
    ),
    machineIds: row.machineIds,
    expiresAt: row.expiresAt.toISOString(),
    lastUsedAt: row.lastUsedAt?.toISOString() ?? null,
    revokedAt: row.revokedAt?.toISOString() ?? null,
    createdAt: row.createdAt.toISOString(),
  };
}

function serviceFailure(e: BoxError): AgentFailure {
  switch (e._tag) {
    case "BoxNotFound":
      return { status: 404, code: "not_found", error: "not found" };
    case "NoGameConfig":
      return {
        status: 404,
        code: "no_config",
        error: "this server has no editable settings",
      };
    case "BoxConflict": {
      const copy: Record<BoxConflict["code"], string> = {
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
      return { status: 409, code: e.code, error: copy[e.code] };
    }
    case "BoxInvalid":
      return { status: 400, code: e.code, error: e.message };
    case "GuestFailed":
      return {
        status: 502,
        code: "exec_failed",
        error: "the server could not complete that",
      };
    case "DnsUnavailable":
      return {
        status: 503,
        code: "dns_unavailable",
        error: "could not look up DNS right now, try again shortly",
      };
    case "ExecBusy":
      return {
        status: 429,
        code: "ops_busy",
        error: "too many operations in flight, try again shortly",
      };
    case "ExecFailed":
      return e.row.error === "machine_not_running"
        ? {
            status: 409,
            code: "machine_not_running",
            error: "the server is not running",
          }
        : {
            status: 502,
            code: "exec_failed",
            error: "the server could not complete that",
          };
    case "ExecTimeout":
      return {
        status: 504,
        code: "exec_timeout",
        error: "the server did not answer in time",
      };
    case "DbFailure":
      throw e.cause;
    default: {
      const _exhaustive: never = e;
      throw _exhaustive;
    }
  }
}

function toAgentMachine(
  row: MachineRow,
  sshGatewayHost: string | null,
): AgentMachine {
  const plan = PLANS.find((p) => p.id === row.planId);
  const capabilities: MachineCapability[] = ["exec", "files", "power"];
  if (row.desktopHostname) capabilities.push("desktop");
  return {
    id: row.id,
    name: row.name,
    kind: plan?.kind ?? "container",
    planId: row.planId,
    status: row.status as RequestStatus,
    hostname: row.subdomain,
    capabilities,
    recipeId: row.recipeId as AgentMachine["recipeId"],
    setupStatus: row.setupStatus as AgentMachine["setupStatus"],
    setupStep: row.setupStep as AgentMachine["setupStep"],
    setupError: row.setupError,
    gameAddress: gameAddressOf(row),
    buildMs: row.buildMs,
    sshGateway: sshGatewayOf(row, sshGatewayHost),
    desktopHostname: row.desktopHostname,
    desktopUrl: row.desktopHostname ? `https://${row.desktopHostname}` : null,
    desktopUser: plan?.desktop?.user ?? null,
    web:
      row.webHostname !== null && row.webPort !== null
        ? {
            hostname: row.webHostname,
            port: row.webPort,
            url: `https://${row.webHostname}`,
          }
        : null,
  };
}

function execFailure(row: ExecRow): AgentFailure {
  switch (row.error) {
    case "machine_not_running":
      return {
        status: 409,
        code: "machine_not_running",
        error: "machine is not running",
      };
    case "file_not_found":
      return { status: 404, code: "file_not_found", error: "file not found" };
    case "is_directory":
      return {
        status: 409,
        code: "is_directory",
        error: "path is a directory",
      };
    case "expired":
      return {
        status: 504,
        code: "exec_timeout",
        error: "no worker finished the operation in time",
      };
    default:
      return {
        status: 502,
        code: "exec_failed",
        error: "the worker could not run the operation",
      };
  }
}

const utf8 = new TextDecoder("utf-8", { fatal: true });

function encodeFile(
  bytes: Buffer,
): Pick<FileReadResult, "encoding" | "content"> {
  try {
    return { encoding: "utf8", content: utf8.decode(bytes) };
  } catch {
    return { encoding: "base64", content: bytes.toString("base64") };
  }
}

/**
 * Wakes waiting requests on `machine_exec_done`. The callers re-read the row
 * at least once a second, so a dropped LISTEN connection only adds latency.
 */
export function createExecWaiter(url: string, onError: (err: unknown) => void) {
  const subscribers = new Map<string, Set<() => void>>();
  let sql: postgres.Sql | null = null;
  let closed = false;
  function start() {
    if (sql || closed) return;
    const conn = postgres(url, { max: 1, onnotice: () => {} });
    sql = conn;
    conn
      .listen("machine_exec_done", (id) => {
        for (const wake of subscribers.get(id) ?? []) wake();
      })
      .catch((err: unknown) => {
        sql = null;
        void conn.end({ timeout: 1 });
        onError(err);
      });
  }
  return {
    subscribe(id: string) {
      start();
      let notified = false;
      let wakeWaiter: (() => void) | null = null;
      const onNotify = () => {
        notified = true;
        wakeWaiter?.();
      };
      let set = subscribers.get(id);
      if (!set) subscribers.set(id, (set = new Set()));
      set.add(onNotify);
      const own = set;
      return {
        next(ms: number) {
          if (notified) {
            notified = false;
            return Promise.resolve();
          }
          return new Promise<void>((resolve) => {
            const finish = () => {
              clearTimeout(timer);
              wakeWaiter = null;
              notified = false;
              resolve();
            };
            const timer = setTimeout(finish, ms);
            wakeWaiter = finish;
          });
        },
        close() {
          own.delete(onNotify);
          if (own.size === 0) subscribers.delete(id);
        },
      };
    },
    async close() {
      closed = true;
      const conn = sql;
      sql = null;
      await conn?.end({ timeout: 5 });
    },
  };
}
export type ExecWaiter = ReturnType<typeof createExecWaiter>;

const MachineParams = z.object({ machine: z.string().min(1).max(200) });
const ServiceParams = z.object({
  machine: z.string().min(1).max(200),
  service: z.string().uuid(),
});
const TokenParams = z.object({ id: z.string().uuid() });
const MachineRef = z.string().min(1).max(200);
const NoArgs = z.object({}).strict();
const MachineArgs = z.object({ machine: MachineRef }).strict();
const RunArgs = ExecBody.extend({ machine: MachineRef }).strict();
const ReadArgs = ReadFileBody.extend({ machine: MachineRef }).strict();
const WriteArgs = WriteFileBody.extend({ machine: MachineRef }).strict();
const PowerArgs = PowerBody.extend({ machine: MachineRef }).strict();
const DecisionArgs = DecisionBody.extend({ machine: MachineRef }).strict();
const WebArgs = z
  .object({
    machine: MachineRef,
    hostname: z.string().max(300).nullable(),
    port: z.number().int().min(1).max(65535).nullable(),
  })
  .strict()
  .refine(
    (b) => (b.hostname === null) === (b.port === null),
    "hostname and port must be set together or both null",
  );
const CreateMachineArgs = CreateRequestBody;
const ServiceArgs = z
  .object({ machine: MachineRef, service: z.string().uuid() })
  .strict();
const ServiceActionArgs = ServiceArgs.extend({
  action: ServiceActionBody.shape.action,
}).strict();
const ServicePortArgs = ServiceArgs.extend({
  port: SetServicePortBody.shape.port,
}).strict();
const CreateServiceArgs = z
  .object({ machine: MachineRef, body: CreateServiceBody })
  .strict();
const WRITE_BODY_LIMIT = Math.ceil((FILE_MAX_BYTES * 4) / 3) + 64 * 1024;
const BASE64 = /^[A-Za-z0-9+/]*={0,2}$/;

export const MCP_PROTOCOL_VERSIONS = ["2025-06-18", "2025-03-26", "2024-11-05"];

export function registerAgentAccess(
  app: FastifyInstance,
  deps: AgentAccessDeps,
) {
  const { runtime, waiter } = deps;

  async function run<A>(
    effect: Effect.Effect<A, AgentError, DatabaseTag>,
  ): Promise<Outcome<A>> {
    const result = await runtime.runPromise(Effect.either(effect));
    return Either.isRight(result)
      ? { ok: true, value: result.right }
      : { ok: false, failure: agentFailure(result.left) };
  }

  async function runService<A>(
    effect: Effect.Effect<A, BoxError, DatabaseTag>,
  ): Promise<Outcome<A>> {
    const result = await runtime.runPromise(Effect.either(effect));
    return Either.isRight(result)
      ? { ok: true, value: result.right }
      : { ok: false, failure: serviceFailure(result.left) };
  }

  async function authenticate(
    req: FastifyRequest,
  ): Promise<AuthenticatedToken | null> {
    const match = /^Bearer (\S+)$/.exec(req.headers.authorization ?? "");
    const secret = match?.[1];
    if (!secret || !ACCESS_TOKEN_PATTERN.test(secret)) return null;
    const outcome = await run(
      authenticateAccessToken({ secret, now: new Date() }),
    );
    return outcome.ok ? outcome.value : null;
  }

  function unauthorized(reply: FastifyReply) {
    return reply
      .code(401)
      .header("WWW-Authenticate", 'Bearer realm="homehost"')
      .send({ error: "valid access token required", code: "unauthorized" });
  }

  function hasScope(ctx: AuthenticatedToken, scope: AccessScope) {
    return ctx.token.scopes.includes(scope);
  }

  function scoped(ctx: AuthenticatedToken, scope: AccessScope) {
    return hasScope(ctx, scope)
      ? null
      : failure(403, "scope_required", `token lacks the ${scope} scope`);
  }

  async function execute(
    ctx: AuthenticatedToken,
    machine: MachineRow,
    operation: ExecOperation,
    maxBytes: number,
    timeoutMs: number,
  ): Promise<Outcome<ExecRow>> {
    if (machine.status !== "running")
      return failure(409, "machine_not_running", "machine is not running");
    const maxConcurrency =
      ctx.user.role === "operator" && deps.operatorExecConcurrency
        ? deps.operatorExecConcurrency
        : undefined;
    return run(
      executeExec(waiter, {
        owner: { userId: ctx.token.userId, tokenId: ctx.token.id },
        machineId: machine.id,
        operation,
        maxBytes,
        timeoutMs,
        maxConcurrency,
      }),
    );
  }

  const ops = {
    tokenInfo(ctx: AuthenticatedToken): Outcome<TokenInfoResponse> {
      return {
        ok: true,
        value: {
          user: {
            id: ctx.user.id,
            name: ctx.user.name,
            role: ctx.user.role,
            tier: ctx.user.tier,
            email: ctx.user.email,
          },
          scopes: ctx.token.scopes.filter((s): s is AccessScope =>
            (ACCESS_SCOPES as readonly string[]).includes(s),
          ),
          machineIds: ctx.token.machineIds,
          expiresAt: ctx.token.expiresAt.toISOString(),
        },
      };
    },
    async listMachines(ctx: AuthenticatedToken) {
      const denied = scoped(ctx, "machines:read");
      if (denied) return denied;
      const listed = await run(listVisibleMachines(ctx.token));
      if (!listed.ok) return listed;
      return {
        ok: true as const,
        value: {
          machines: listed.value.map((row) =>
            toAgentMachine(row, deps.sshGatewayHost),
          ),
        },
      };
    },
    async machineStatus(
      ctx: AuthenticatedToken,
      ref: string,
    ): Promise<Outcome<AgentMachine>> {
      const denied = scoped(ctx, "machines:read");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      return {
        ok: true,
        value: toAgentMachine(found.value, deps.sshGatewayHost),
      };
    },
    async createMachine(
      ctx: AuthenticatedToken,
      body: z.infer<typeof CreateRequestBody>,
    ): Promise<Outcome<AgentMachine>> {
      const denied = scoped(ctx, "machines:provision");
      if (denied) return denied;
      if (ctx.token.machineIds !== null)
        return failure(
          409,
          "token_pinned",
          "a token pinned to machines cannot create a new machine",
        );
      const validation = validateServerSetup(body, ctx.user.tier);
      if (!validation.ok)
        return failure(validation.status, validation.code, validation.message);
      const recipeId: StoredRecipeId | null =
        body.recipeId === undefined || body.recipeId === "none"
          ? null
          : body.recipeId;
      const created = await run(
        createRequest({
          user: ctx.user,
          agentProposalId: body.agentProposalId,
          name: body.name,
          plan: validation.plan,
          baseDomain: deps.baseDomain,
          sshPubkey: body.sshPubkey,
          recipeId,
          eulaAccepted:
            recipeId !== null &&
            RECIPES[recipeId].eula !== null &&
            body.eulaAccepted === true,
          operatorQuota: deps.operatorQuota,
        }),
      );
      if (!created.ok) return created;
      return {
        ok: true,
        status: 201,
        value: toAgentMachine(created.value, deps.sshGatewayHost),
      };
    },
    async deleteMachine(
      ctx: AuthenticatedToken,
      ref: string,
    ): Promise<Outcome<void>> {
      const denied = scoped(ctx, "machines:provision");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      const cancelled = await run(
        cancelRequest({ id: found.value.id, user: ctx.user }),
      );
      if (!cancelled.ok) return cancelled;
      return { ok: true, value: undefined };
    },
    async retrySetup(
      ctx: AuthenticatedToken,
      ref: string,
    ): Promise<Outcome<AgentMachine>> {
      const denied = scoped(ctx, "machines:provision");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      const retried = await run(
        retrySetup({ id: found.value.id, user: ctx.user }),
      );
      if (!retried.ok) return retried;
      return {
        ok: true,
        value: toAgentMachine(retried.value, deps.sshGatewayHost),
      };
    },
    async decideMachine(
      ctx: AuthenticatedToken,
      ref: string,
      body: z.infer<typeof DecisionBody>,
    ): Promise<Outcome<AgentMachine>> {
      const denied = scoped(ctx, "machines:approve");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      if (ctx.user.role !== "operator")
        return failure(403, "forbidden", "operator role required");
      const trimmed = body.reason?.trim() ?? "";
      const decided = await run(
        decideRequest({
          id: found.value.id,
          actorName: ctx.user.name,
          decision: body.decision,
          reason: trimmed ? trimmed : null,
        }),
      );
      if (!decided.ok) return decided;
      return {
        ok: true,
        value: toAgentMachine(decided.value, deps.sshGatewayHost),
      };
    },
    async retryProvision(
      ctx: AuthenticatedToken,
      ref: string,
    ): Promise<Outcome<AgentMachine>> {
      const denied = scoped(ctx, "machines:approve");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      if (ctx.user.role !== "operator")
        return failure(403, "forbidden", "operator role required");
      const retried = await run(retryProvision({ id: found.value.id }));
      if (!retried.ok) return retried;
      return {
        ok: true,
        value: toAgentMachine(retried.value, deps.sshGatewayHost),
      };
    },
    async setWeb(
      ctx: AuthenticatedToken,
      ref: string,
      body: z.infer<typeof SetBoxWebBody>,
    ): Promise<Outcome<AgentMachine>> {
      const denied = scoped(ctx, "machines:services");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      const updated = await runService(
        setBoxWeb({
          user: ctx.user,
          requestId: found.value.id,
          baseDomain: deps.baseDomain,
          body,
        }),
      );
      if (!updated.ok) return updated;
      return {
        ok: true,
        value: toAgentMachine(updated.value, deps.sshGatewayHost),
      };
    },
    async listServices(
      ctx: AuthenticatedToken,
      ref: string,
    ): Promise<Outcome<ServiceListResponse>> {
      const denied = scoped(ctx, "machines:services");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      const listed = await runService(
        listServices({ user: ctx.user, requestId: found.value.id }),
      );
      if (!listed.ok) return listed;
      return { ok: true, value: { services: listed.value } };
    },
    async createService(
      ctx: AuthenticatedToken,
      ref: string,
      body: z.infer<typeof CreateServiceBody>,
    ): Promise<Outcome<ManagedService>> {
      const denied = scoped(ctx, "machines:services");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      const created = await runService(
        createService({ user: ctx.user, requestId: found.value.id, body }),
      );
      if (!created.ok) return created;
      return { ok: true, status: 201, value: created.value };
    },
    async runServiceAction(
      ctx: AuthenticatedToken,
      ref: string,
      serviceId: string,
      body: z.infer<typeof ServiceActionBody>,
    ): Promise<Outcome<ManagedService>> {
      const denied = scoped(ctx, "machines:services");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      const acted = await runService(
        runServiceAction(waiter, {
          user: ctx.user,
          id: serviceId,
          action: body.action,
          requestId: found.value.id,
        }),
      );
      if (!acted.ok) return acted;
      return { ok: true, value: acted.value };
    },
    async setServicePort(
      ctx: AuthenticatedToken,
      ref: string,
      serviceId: string,
      body: z.infer<typeof SetServicePortBody>,
    ): Promise<Outcome<ManagedService>> {
      const denied = scoped(ctx, "machines:services");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      const updated = await runService(
        setServicePort(waiter, {
          user: ctx.user,
          id: serviceId,
          body,
          requestId: found.value.id,
        }),
      );
      if (!updated.ok) return updated;
      return { ok: true, value: updated.value };
    },
    async readServiceLogs(
      ctx: AuthenticatedToken,
      ref: string,
      serviceId: string,
    ): Promise<Outcome<ServiceLogs>> {
      const denied = scoped(ctx, "machines:services");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      const logs = await runService(
        readServiceLogs(waiter, {
          user: ctx.user,
          id: serviceId,
          requestId: found.value.id,
        }),
      );
      if (!logs.ok) return logs;
      return { ok: true, value: logs.value };
    },
    async deleteService(
      ctx: AuthenticatedToken,
      ref: string,
      serviceId: string,
    ): Promise<Outcome<void>> {
      const denied = scoped(ctx, "machines:services");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      const deleted = await runService(
        deleteService(waiter, {
          user: ctx.user,
          id: serviceId,
          requestId: found.value.id,
        }),
      );
      if (!deleted.ok) return deleted;
      return { ok: true, value: undefined };
    },
    async runCommand(
      ctx: AuthenticatedToken,
      ref: string,
      input: ExecInput,
    ): Promise<Outcome<ExecResult>> {
      const denied = scoped(ctx, "machines:exec");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      const done = await execute(
        ctx,
        found.value,
        { op: "command", command: input.command, cwd: input.cwd ?? null },
        EXEC_OUTPUT_MAX_BYTES,
        (input.timeoutSeconds ?? EXEC_TIMEOUT_DEFAULT_S) * 1000,
      );
      if (!done.ok) return done;
      const row = done.value;
      return {
        ok: true,
        value: {
          id: row.id,
          exitCode: row.exitCode,
          timedOut: row.timedOut,
          stdout: row.stdout?.toString("utf8") ?? "",
          stderr: row.stderr?.toString("utf8") ?? "",
          stdoutTruncated: row.stdoutTruncated,
          stderrTruncated: row.stderrTruncated,
          durationMs:
            row.finishedAt && row.startedAt
              ? row.finishedAt.getTime() - row.startedAt.getTime()
              : 0,
        },
      };
    },
    async readFile(
      ctx: AuthenticatedToken,
      ref: string,
      input: ReadFileInput,
    ): Promise<Outcome<FileReadResult>> {
      const denied = scoped(ctx, "machines:exec");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      const done = await execute(
        ctx,
        found.value,
        { op: "read_file", path: input.path },
        input.maxBytes ?? FILE_READ_DEFAULT_BYTES,
        60_000,
      );
      if (!done.ok) return done;
      const bytes = done.value.stdout ?? Buffer.alloc(0);
      return {
        ok: true,
        value: {
          path: input.path,
          ...encodeFile(bytes),
          bytes: bytes.length,
          truncated: done.value.stdoutTruncated,
        },
      };
    },
    async writeFile(
      ctx: AuthenticatedToken,
      ref: string,
      input: z.infer<typeof WriteFileBody>,
    ): Promise<Outcome<FileWriteResult>> {
      const denied = scoped(ctx, "machines:exec");
      if (denied) return denied;
      if (input.encoding === "base64" && !BASE64.test(input.content))
        return failure(400, "invalid", "content is not valid base64");
      const bytes = Buffer.from(input.content, input.encoding);
      if (bytes.length > FILE_MAX_BYTES)
        return failure(400, "invalid", "file content exceeds 4 MiB");
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      const done = await execute(
        ctx,
        found.value,
        {
          op: "write_file",
          path: input.path,
          input: bytes,
          fileMode: input.mode ?? null,
        },
        Math.max(bytes.length, 1),
        60_000,
      );
      if (!done.ok) return done;
      return { ok: true, value: { path: input.path, bytes: bytes.length } };
    },
    async setPower(
      ctx: AuthenticatedToken,
      ref: string,
      input: PowerInput,
    ): Promise<Outcome<AgentMachine>> {
      const denied = scoped(ctx, "machines:power");
      if (denied) return denied;
      const found = await run(resolveMachine(ctx.token, ref));
      if (!found.ok) return found;
      const target = { id: found.value.id, user: ctx.user };
      const changed = await run(
        input.action === "start" ? startInstance(target) : stopInstance(target),
      );
      if (!changed.ok) return changed;
      return {
        ok: true,
        value: toAgentMachine(changed.value, deps.sshGatewayHost),
      };
    },
  };

  app.get("/api/access-tokens", async (req, reply) => {
    const user = await deps.resolveUser(req);
    if (!user)
      return reply
        .code(401)
        .send({ error: "session required", code: "unauthorized" });
    const listed = await run(listAccessTokens(user.id));
    if (!listed.ok) return sendFailure(reply, listed.failure);
    return { tokens: listed.value.map(toAccessToken) };
  });

  app.post("/api/access-tokens", async (req, reply) => {
    const session = await deps.requireApprovedUser(req, reply);
    if (!session) return;
    if (!deps.requireJsonBody(req, reply)) return;
    const parsed = CreateAccessTokenBody.safeParse(req.body);
    if (!parsed.success)
      return reply
        .code(400)
        .send({ error: zodMessage(parsed.error.issues), code: "invalid" });
    const created = await run(
      createAccessToken({
        user: session.user,
        body: parsed.data,
        now: new Date(),
      }),
    );
    if (!created.ok) return sendFailure(reply, created.failure);
    const body: CreatedAccessToken = {
      token: toAccessToken(created.value.row),
      secret: created.value.secret,
    };
    return reply.code(201).header("Cache-Control", "no-store").send(body);
  });

  app.delete<{ Params: { id: string } }>(
    "/api/access-tokens/:id",
    async (req, reply) => {
      const user = await deps.resolveUser(req);
      if (!user)
        return reply
          .code(401)
          .send({ error: "session required", code: "unauthorized" });
      const params = TokenParams.safeParse(req.params);
      if (!params.success)
        return reply
          .code(404)
          .send({ error: "token not found", code: "not_found" });
      const revoked = await run(
        revokeAccessToken({
          userId: user.id,
          id: params.data.id,
          now: new Date(),
        }),
      );
      if (!revoked.ok) return sendFailure(reply, revoked.failure);
      return toAccessToken(revoked.value);
    },
  );

  // Bearer routes: Authorization header only, cookies are never consulted.
  async function bearerRequest<T>(
    req: FastifyRequest,
    reply: FastifyReply,
    handler: (ctx: AuthenticatedToken) => Promise<Outcome<T>>,
  ) {
    const ctx = await authenticate(req);
    if (!ctx) return unauthorized(reply);
    const outcome = await handler(ctx);
    if (!outcome.ok) return sendFailure(reply, outcome.failure);
    const status = outcome.status ?? (outcome.value === undefined ? 204 : 200);
    if (outcome.value === undefined)
      return reply.code(status).header("Cache-Control", "no-store").send();
    return reply
      .code(status)
      .header("Cache-Control", "no-store")
      .send(outcome.value);
  }

  async function bearerRoute<T>(
    req: FastifyRequest,
    reply: FastifyReply,
    handler: (ctx: AuthenticatedToken, machine: string) => Promise<Outcome<T>>,
  ) {
    return bearerRequest(req, reply, (ctx) => {
      const params = MachineParams.safeParse(req.params);
      return handler(ctx, params.success ? params.data.machine : "");
    });
  }

  async function bearerServiceRoute<T>(
    req: FastifyRequest,
    reply: FastifyReply,
    handler: (
      ctx: AuthenticatedToken,
      machine: string,
      service: string,
    ) => Promise<Outcome<T>>,
  ) {
    return bearerRequest(req, reply, (ctx) => {
      const params = ServiceParams.safeParse(req.params);
      if (!params.success)
        return Promise.resolve(failure(404, "not_found", "service not found"));
      return handler(ctx, params.data.machine, params.data.service);
    });
  }

  app.get("/api/token", (req, reply) =>
    bearerRequest(req, reply, async (ctx) => ops.tokenInfo(ctx)),
  );

  function parseBody<S extends z.ZodTypeAny>(
    schema: S,
    req: FastifyRequest,
  ): Outcome<z.infer<S>> {
    const parsed = schema.safeParse(req.body ?? {});
    return parsed.success
      ? { ok: true, value: parsed.data }
      : failure(400, "invalid", zodMessage(parsed.error.issues));
  }

  app.get("/api/machines", (req, reply) =>
    bearerRoute(req, reply, (ctx) => ops.listMachines(ctx)),
  );
  app.post("/api/machines", (req, reply) =>
    bearerRequest(req, reply, async (ctx) => {
      const denied = scoped(ctx, "machines:provision");
      if (denied) return denied;
      const body = parseBody(CreateRequestBody, req);
      return body.ok ? ops.createMachine(ctx, body.value) : body;
    }),
  );
  app.delete("/api/machines/:machine", (req, reply) =>
    bearerRoute(req, reply, (ctx, ref) => ops.deleteMachine(ctx, ref)),
  );
  app.post("/api/machines/:machine/setup/retry", (req, reply) =>
    bearerRoute(req, reply, (ctx, ref) => ops.retrySetup(ctx, ref)),
  );
  app.post("/api/machines/:machine/decision", (req, reply) =>
    bearerRoute(req, reply, async (ctx, ref) => {
      const body = parseBody(DecisionBody, req);
      return body.ok ? ops.decideMachine(ctx, ref, body.value) : body;
    }),
  );
  app.post("/api/machines/:machine/retry", (req, reply) =>
    bearerRoute(req, reply, (ctx, ref) => ops.retryProvision(ctx, ref)),
  );
  app.put("/api/machines/:machine/web", (req, reply) =>
    bearerRoute(req, reply, async (ctx, ref) => {
      const body = parseBody(SetBoxWebBody, req);
      return body.ok ? ops.setWeb(ctx, ref, body.value) : body;
    }),
  );
  app.get("/api/machines/:machine/services", (req, reply) =>
    bearerRoute(req, reply, (ctx, ref) => ops.listServices(ctx, ref)),
  );
  app.post("/api/machines/:machine/services", (req, reply) =>
    bearerRoute(req, reply, async (ctx, ref) => {
      const body = parseBody(CreateServiceBody, req);
      return body.ok ? ops.createService(ctx, ref, body.value) : body;
    }),
  );
  app.post("/api/machines/:machine/services/:service/actions", (req, reply) =>
    bearerServiceRoute(req, reply, async (ctx, ref, service) => {
      const body = parseBody(ServiceActionBody, req);
      return body.ok
        ? ops.runServiceAction(ctx, ref, service, body.value)
        : body;
    }),
  );
  app.put("/api/machines/:machine/services/:service/port", (req, reply) =>
    bearerServiceRoute(req, reply, async (ctx, ref, service) => {
      const body = parseBody(SetServicePortBody, req);
      return body.ok ? ops.setServicePort(ctx, ref, service, body.value) : body;
    }),
  );
  app.get("/api/machines/:machine/services/:service/logs", (req, reply) =>
    bearerServiceRoute(req, reply, (ctx, ref, service) =>
      ops.readServiceLogs(ctx, ref, service),
    ),
  );
  app.delete("/api/machines/:machine/services/:service", (req, reply) =>
    bearerServiceRoute(req, reply, (ctx, ref, service) =>
      ops.deleteService(ctx, ref, service),
    ),
  );
  app.get("/api/machines/:machine", (req, reply) =>
    bearerRoute(req, reply, (ctx, ref) => ops.machineStatus(ctx, ref)),
  );
  app.post("/api/machines/:machine/exec", (req, reply) =>
    bearerRoute(req, reply, async (ctx, ref) => {
      const body = parseBody(ExecBody, req);
      return body.ok ? ops.runCommand(ctx, ref, body.value) : body;
    }),
  );
  app.post("/api/machines/:machine/files/read", (req, reply) =>
    bearerRoute(req, reply, async (ctx, ref) => {
      const body = parseBody(ReadFileBody, req);
      return body.ok ? ops.readFile(ctx, ref, body.value) : body;
    }),
  );
  app.post(
    "/api/machines/:machine/files/write",
    { bodyLimit: WRITE_BODY_LIMIT },
    (req, reply) =>
      bearerRoute(req, reply, async (ctx, ref) => {
        const body = parseBody(WriteFileBody, req);
        return body.ok ? ops.writeFile(ctx, ref, body.value) : body;
      }),
  );
  app.post("/api/machines/:machine/power", (req, reply) =>
    bearerRoute(req, reply, async (ctx, ref) => {
      const body = parseBody(PowerBody, req);
      return body.ok ? ops.setPower(ctx, ref, body.value) : body;
    }),
  );

  const machineProp = {
    type: "string",
    description: "Machine id or its unique name, from list_machines.",
  };
  const tools: {
    name: string;
    scope: AccessScope;
    description: string;
    inputSchema: Record<string, unknown>;
    annotations: Record<string, boolean>;
    call: (ctx: AuthenticatedToken, args: unknown) => Promise<Outcome<unknown>>;
  }[] = [
    {
      name: "list_machines",
      scope: "machines:read",
      description:
        "List the homehost machines this token can reach: id, name, kind (container or vm), status, hostname and capabilities.",
      inputSchema: {
        type: "object",
        properties: {},
        additionalProperties: false,
      },
      annotations: { readOnlyHint: true },
      call: async (ctx, args) => {
        const parsed = NoArgs.safeParse(args);
        return parsed.success
          ? ops.listMachines(ctx)
          : failure(400, "invalid", zodMessage(parsed.error.issues));
      },
    },
    {
      name: "machine_status",
      scope: "machines:read",
      description:
        "Show one machine's status, kind, hostname and capabilities.",
      inputSchema: {
        type: "object",
        properties: { machine: machineProp },
        required: ["machine"],
        additionalProperties: false,
      },
      annotations: { readOnlyHint: true },
      call: async (ctx, args) => {
        const parsed = MachineArgs.safeParse(args);
        return parsed.success
          ? ops.machineStatus(ctx, parsed.data.machine)
          : failure(400, "invalid", zodMessage(parsed.error.issues));
      },
    },
    {
      name: "run_command",
      scope: "machines:exec",
      description:
        "Run a shell command as root on a running machine through /bin/sh -c. Non-interactive: stdin is closed and there is no TTY. Returns exitCode, stdout and stderr (each keeps the last 256 KiB) and timedOut.",
      inputSchema: {
        type: "object",
        properties: {
          machine: machineProp,
          command: { type: "string", description: "Shell command line." },
          cwd: { type: "string", description: "Absolute working directory." },
          timeoutSeconds: {
            type: "integer",
            minimum: 1,
            maximum: 600,
            description:
              "Kill the command after this many seconds (default 60).",
          },
        },
        required: ["machine", "command"],
        additionalProperties: false,
      },
      annotations: { destructiveHint: true, openWorldHint: true },
      call: async (ctx, args) => {
        const parsed = RunArgs.safeParse(args);
        if (!parsed.success)
          return failure(400, "invalid", zodMessage(parsed.error.issues));
        const { machine, ...input } = parsed.data;
        return ops.runCommand(ctx, machine, input);
      },
    },
    {
      name: "read_file",
      scope: "machines:exec",
      description:
        "Read a file from a running machine. Returns UTF-8 text, or base64 for binary content, and whether it was truncated at maxBytes.",
      inputSchema: {
        type: "object",
        properties: {
          machine: machineProp,
          path: { type: "string", description: "Absolute file path." },
          maxBytes: {
            type: "integer",
            minimum: 1,
            maximum: FILE_MAX_BYTES,
            description: "Read at most this many bytes (default 1 MiB).",
          },
        },
        required: ["machine", "path"],
        additionalProperties: false,
      },
      annotations: { readOnlyHint: true },
      call: async (ctx, args) => {
        const parsed = ReadArgs.safeParse(args);
        if (!parsed.success)
          return failure(400, "invalid", zodMessage(parsed.error.issues));
        const { machine, ...input } = parsed.data;
        return ops.readFile(ctx, machine, input);
      },
    },
    {
      name: "write_file",
      scope: "machines:exec",
      description:
        "Create or overwrite a file on a running machine (owned by root, up to 4 MiB). Parent directories must exist.",
      inputSchema: {
        type: "object",
        properties: {
          machine: machineProp,
          path: { type: "string", description: "Absolute file path." },
          content: { type: "string", description: "File content." },
          encoding: {
            type: "string",
            enum: ["utf8", "base64"],
            description: "How content is encoded (default utf8).",
          },
          mode: {
            type: "integer",
            minimum: 0,
            maximum: 4095,
            description: "Permission bits as a number, e.g. 420 for 0644.",
          },
        },
        required: ["machine", "path", "content"],
        additionalProperties: false,
      },
      annotations: { destructiveHint: true },
      call: async (ctx, args) => {
        const parsed = WriteArgs.safeParse(args);
        if (!parsed.success)
          return failure(400, "invalid", zodMessage(parsed.error.issues));
        const { machine, ...input } = parsed.data;
        return ops.writeFile(ctx, machine, input);
      },
    },
    {
      name: "set_power",
      scope: "machines:power",
      description:
        "Start a stopped machine or stop a running one. Returns the machine; the change completes in the background.",
      inputSchema: {
        type: "object",
        properties: {
          machine: machineProp,
          action: { type: "string", enum: ["start", "stop"] },
        },
        required: ["machine", "action"],
        additionalProperties: false,
      },
      annotations: { destructiveHint: true },
      call: async (ctx, args) => {
        const parsed = PowerArgs.safeParse(args);
        if (!parsed.success)
          return failure(400, "invalid", zodMessage(parsed.error.issues));
        const { machine, ...input } = parsed.data;
        return ops.setPower(ctx, machine, input);
      },
    },
    {
      name: "create_machine",
      scope: "machines:provision",
      description:
        "Create a new machine request for the token owner. It starts pending approval; an operator token can then approve it.",
      inputSchema: {
        type: "object",
        properties: {
          name: { type: "string", minLength: 1, maxLength: 48 },
          planId: { type: "string" },
          recipeId: { type: "string" },
          sshPubkey: { type: "string" },
          desktopEnv: { type: "string", enum: ["ubuntu-xfce", "omarchy"] },
          eulaAccepted: { type: "boolean" },
        },
        required: ["name", "planId"],
        additionalProperties: false,
      },
      annotations: { destructiveHint: true },
      call: async (ctx, args) => {
        const parsed = CreateMachineArgs.safeParse(args);
        return parsed.success
          ? ops.createMachine(ctx, parsed.data)
          : failure(400, "invalid", zodMessage(parsed.error.issues));
      },
    },
    {
      name: "delete_machine",
      scope: "machines:provision",
      description:
        "Delete a machine you own. A live machine is queued for teardown.",
      inputSchema: {
        type: "object",
        properties: { machine: machineProp },
        required: ["machine"],
        additionalProperties: false,
      },
      annotations: { destructiveHint: true },
      call: async (ctx, args) => {
        const parsed = MachineArgs.safeParse(args);
        if (!parsed.success)
          return failure(400, "invalid", zodMessage(parsed.error.issues));
        const outcome = await ops.deleteMachine(ctx, parsed.data.machine);
        return outcome.ok
          ? { ok: true, value: { deleted: true, id: parsed.data.machine } }
          : outcome;
      },
    },
    {
      name: "retry_setup",
      scope: "machines:provision",
      description: "Retry a failed setup step on a running machine you own.",
      inputSchema: {
        type: "object",
        properties: { machine: machineProp },
        required: ["machine"],
        additionalProperties: false,
      },
      annotations: { destructiveHint: true },
      call: async (ctx, args) => {
        const parsed = MachineArgs.safeParse(args);
        return parsed.success
          ? ops.retrySetup(ctx, parsed.data.machine)
          : failure(400, "invalid", zodMessage(parsed.error.issues));
      },
    },
    {
      name: "decide_machine",
      scope: "machines:approve",
      description:
        "Approve or reject a pending machine request. Operator tokens only.",
      inputSchema: {
        type: "object",
        properties: {
          machine: machineProp,
          decision: { type: "string", enum: ["approve", "reject"] },
          reason: { type: "string" },
        },
        required: ["machine", "decision"],
        additionalProperties: false,
      },
      annotations: { destructiveHint: true },
      call: async (ctx, args) => {
        const parsed = DecisionArgs.safeParse(args);
        return parsed.success
          ? ops.decideMachine(ctx, parsed.data.machine, {
              decision: parsed.data.decision,
              reason: parsed.data.reason,
            })
          : failure(400, "invalid", zodMessage(parsed.error.issues));
      },
    },
    {
      name: "retry_provision",
      scope: "machines:approve",
      description:
        "Retry provisioning for an approved machine whose provision failed. Operator tokens only.",
      inputSchema: {
        type: "object",
        properties: { machine: machineProp },
        required: ["machine"],
        additionalProperties: false,
      },
      annotations: { destructiveHint: true },
      call: async (ctx, args) => {
        const parsed = MachineArgs.safeParse(args);
        return parsed.success
          ? ops.retryProvision(ctx, parsed.data.machine)
          : failure(400, "invalid", zodMessage(parsed.error.issues));
      },
    },
    {
      name: "set_web_address",
      scope: "machines:services",
      description:
        "Expose a running machine's HTTP port at one hostname under the panel base domain, or clear it with null hostname and port.",
      inputSchema: {
        type: "object",
        properties: {
          machine: machineProp,
          hostname: { type: ["string", "null"] },
          port: { type: ["integer", "null"], minimum: 1, maximum: 65535 },
        },
        required: ["machine", "hostname", "port"],
        additionalProperties: false,
      },
      annotations: { destructiveHint: true },
      call: async (ctx, args) => {
        const parsed = WebArgs.safeParse(args);
        return parsed.success
          ? ops.setWeb(ctx, parsed.data.machine, {
              hostname: parsed.data.hostname,
              port: parsed.data.port,
            })
          : failure(400, "invalid", zodMessage(parsed.error.issues));
      },
    },
    {
      name: "list_services",
      scope: "machines:services",
      description: "List managed services on one of your machines.",
      inputSchema: {
        type: "object",
        properties: { machine: machineProp },
        required: ["machine"],
        additionalProperties: false,
      },
      annotations: { readOnlyHint: true },
      call: async (ctx, args) => {
        const parsed = MachineArgs.safeParse(args);
        return parsed.success
          ? ops.listServices(ctx, parsed.data.machine)
          : failure(400, "invalid", zodMessage(parsed.error.issues));
      },
    },
    {
      name: "create_service",
      scope: "machines:services",
      description:
        "Create a managed service on a machine. Env values are never accepted or returned.",
      inputSchema: {
        type: "object",
        properties: {
          machine: machineProp,
          body: { type: "object" },
        },
        required: ["machine", "body"],
        additionalProperties: false,
      },
      annotations: { destructiveHint: true },
      call: async (ctx, args) => {
        const parsed = CreateServiceArgs.safeParse(args);
        return parsed.success
          ? ops.createService(ctx, parsed.data.machine, parsed.data.body)
          : failure(400, "invalid", zodMessage(parsed.error.issues));
      },
    },
    {
      name: "service_action",
      scope: "machines:services",
      description:
        "Deploy, start, stop or restart a managed service on a machine.",
      inputSchema: {
        type: "object",
        properties: {
          machine: machineProp,
          service: { type: "string", format: "uuid" },
          action: {
            type: "string",
            enum: ["deploy", "start", "stop", "restart"],
          },
        },
        required: ["machine", "service", "action"],
        additionalProperties: false,
      },
      annotations: { destructiveHint: true },
      call: async (ctx, args) => {
        const parsed = ServiceActionArgs.safeParse(args);
        return parsed.success
          ? ops.runServiceAction(
              ctx,
              parsed.data.machine,
              parsed.data.service,
              {
                action: parsed.data.action,
              },
            )
          : failure(400, "invalid", zodMessage(parsed.error.issues));
      },
    },
    {
      name: "set_service_port",
      scope: "machines:services",
      description:
        "Set the web port of a managed service, or null to remove its web address.",
      inputSchema: {
        type: "object",
        properties: {
          machine: machineProp,
          service: { type: "string", format: "uuid" },
          port: { type: ["integer", "null"], minimum: 1, maximum: 65535 },
        },
        required: ["machine", "service", "port"],
        additionalProperties: false,
      },
      annotations: { destructiveHint: true },
      call: async (ctx, args) => {
        const parsed = ServicePortArgs.safeParse(args);
        return parsed.success
          ? ops.setServicePort(ctx, parsed.data.machine, parsed.data.service, {
              port: parsed.data.port,
            })
          : failure(400, "invalid", zodMessage(parsed.error.issues));
      },
    },
    {
      name: "read_service_logs",
      scope: "machines:services",
      description: "Read the last 200 log lines of a managed service.",
      inputSchema: {
        type: "object",
        properties: {
          machine: machineProp,
          service: { type: "string", format: "uuid" },
        },
        required: ["machine", "service"],
        additionalProperties: false,
      },
      annotations: { readOnlyHint: true },
      call: async (ctx, args) => {
        const parsed = ServiceArgs.safeParse(args);
        return parsed.success
          ? ops.readServiceLogs(ctx, parsed.data.machine, parsed.data.service)
          : failure(400, "invalid", zodMessage(parsed.error.issues));
      },
    },
    {
      name: "delete_service",
      scope: "machines:services",
      description: "Delete a managed service from a machine.",
      inputSchema: {
        type: "object",
        properties: {
          machine: machineProp,
          service: { type: "string", format: "uuid" },
        },
        required: ["machine", "service"],
        additionalProperties: false,
      },
      annotations: { destructiveHint: true },
      call: async (ctx, args) => {
        const parsed = ServiceArgs.safeParse(args);
        if (!parsed.success)
          return failure(400, "invalid", zodMessage(parsed.error.issues));
        const outcome = await ops.deleteService(
          ctx,
          parsed.data.machine,
          parsed.data.service,
        );
        return outcome.ok
          ? {
              ok: true,
              value: { deleted: true, id: parsed.data.service },
            }
          : outcome;
      },
    },
  ];

  const RpcRequest = z.object({
    jsonrpc: z.literal("2.0"),
    id: z.union([z.string(), z.number()]).optional(),
    method: z.string(),
    params: z.record(z.unknown()).optional(),
  });
  const ToolCallParams = z.object({
    name: z.string(),
    arguments: z.record(z.unknown()).optional(),
  });
  const rpcError = (
    id: string | number | null,
    code: number,
    message: string,
  ) => ({
    jsonrpc: "2.0",
    id,
    error: { code, message },
  });

  const methodNotAllowed = (_req: FastifyRequest, reply: FastifyReply) =>
    reply
      .code(405)
      .header("Allow", "POST")
      .send({ error: "use POST", code: "method_not_allowed" });
  app.get("/api/mcp", methodNotAllowed);
  app.delete("/api/mcp", methodNotAllowed);

  app.post("/api/mcp", { bodyLimit: WRITE_BODY_LIMIT }, async (req, reply) => {
    const ctx = await authenticate(req);
    if (!ctx) return unauthorized(reply);
    const parsed = RpcRequest.safeParse(req.body);
    if (!parsed.success)
      return reply.code(400).send(rpcError(null, -32600, "invalid request"));
    const message = parsed.data;
    if (message.id === undefined) return reply.code(202).send();
    const id = message.id;
    const respond = (result: unknown) =>
      reply
        .header("Cache-Control", "no-store")
        .send({ jsonrpc: "2.0", id, result });

    switch (message.method) {
      case "initialize": {
        const requested = message.params?.["protocolVersion"];
        const protocolVersion =
          typeof requested === "string" &&
          MCP_PROTOCOL_VERSIONS.includes(requested)
            ? requested
            : MCP_PROTOCOL_VERSIONS[0];
        return respond({
          protocolVersion,
          capabilities: { tools: { listChanged: false } },
          serverInfo: { name: "homehost", version: deps.version },
          instructions:
            "Homehost machines you can reach with this token. Call list_machines first, then address a machine by id or name. Commands run as root, non-interactively.",
        });
      }
      case "ping":
        return respond({});
      case "tools/list":
        return respond({
          tools: tools
            .filter((t) => hasScope(ctx, t.scope))
            .map(({ name, description, inputSchema, annotations }) => ({
              name,
              description,
              inputSchema,
              annotations,
            })),
        });
      case "tools/call": {
        const params = ToolCallParams.safeParse(message.params);
        if (!params.success)
          return reply.send(rpcError(id, -32602, "invalid tool call"));
        const tool = tools.find((t) => t.name === params.data.name);
        if (!tool)
          return reply.send(
            rpcError(id, -32602, `unknown tool: ${params.data.name}`),
          );
        const outcome = await tool.call(ctx, params.data.arguments ?? {});
        if (!outcome.ok) {
          const body = {
            error: outcome.failure.error,
            code: outcome.failure.code,
          };
          return respond({
            content: [{ type: "text", text: JSON.stringify(body) }],
            isError: true,
          });
        }
        return respond({
          content: [{ type: "text", text: JSON.stringify(outcome.value) }],
          structuredContent: outcome.value,
        });
      }
      default:
        return reply.send(
          rpcError(id, -32601, `method not found: ${message.method}`),
        );
    }
  });
}
