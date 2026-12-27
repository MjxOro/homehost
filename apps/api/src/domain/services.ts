import { randomBytes } from "node:crypto";
import { and, asc, eq, inArray, isNull, ne, sql } from "drizzle-orm";
import { Effect } from "effect";
import {
  SERVICES_PER_SERVER_MAX,
  SERVICE_DOMAINS_PER_USER_MAX,
  SERVICE_DOMAIN_VERIFY_LABEL,
  SERVICE_DOMAIN_VERIFY_PREFIX,
  SERVICE_DEPLOY_TIMEOUT_MS,
  SERVICE_ENV_KEYS_MAX,
  SERVICE_LOG_LINES,
  SERVICE_RUNTIME_RECIPE,
  SERVICE_TEMPLATES,
  missingServiceEnv,
  type CreateServiceInput,
  type AddServiceDomainInput,
  type ServiceDomain,
  type ServiceDomainCheck,
  type SetServicePortInput,
  type VerifyServiceDomainResponse,
  type ManagedService,
  type PortalUser,
  type ServiceAction,
  type ServiceEnvKey,
  type ServiceErrorCode,
  type ServiceFile,
  type ServiceLogs,
  type ServiceStatus,
  type ServiceTemplateId,
  type SetServiceEnvInput,
} from "@homehost/shared";
import * as schema from "../db/schema.js";
import type { DatabaseTag } from "./Database.js";
import {
  enqueueExec,
  expireQueuedExec,
  isExecFinished,
  newExecId,
  readExec,
  withDb,
  EXEC_QUEUE_GRACE_MS,
  type ExecRow,
  type ExecSubscriber,
  type MachineRow,
} from "./agent-access.js";
import {
  BoxConflict,
  BoxInvalid,
  BoxNotFound,
  DnsUnavailable,
  boxOf,
  canonicalJson,
  expectExit0,
  ownedMachine,
  proposalMatches,
  shq,
  EXEC_STDOUT_MAX,
  type BoxError,
} from "./box.js";
import { GUEST_TOOL_PATH } from "./guest-tool.js";
import type { DnsResolver } from "./dns.js";
import type { DbFailure } from "./errors.js";

export type ServiceRow = typeof schema.services.$inferSelect;
export type ServiceError = BoxError;

/** Exit codes of `hh service-deploy`, as documented in docs/services.md. */
const DEPLOY_EXIT_ERRORS: Record<number, ServiceErrorCode> = {
  20: "runtime_missing",
  21: "clone_failed",
  22: "install_failed",
  23: "start_failed",
};
/** A deploy that is still preparing (no exec row yet) is given this long. */
const PREPARE_GRACE_MS = 3 * 60_000;
const SERVICES_DIR = "/etc/homehost/services";

const b64 = (s: string) => Buffer.from(s, "utf8").toString("base64");
function filesOf(row: ServiceRow): readonly ServiceFile[] {
  if (row.kind === "template")
    return SERVICE_TEMPLATES[row.templateId as ServiceTemplateId].files;
  return row.files ?? [];
}

export type ServiceDomainRow = typeof schema.serviceDomains.$inferSelect;

export function toServiceDomain(
  row: ServiceDomainRow,
  serviceHostname: string,
): ServiceDomain {
  return {
    id: row.id,
    serviceId: row.serviceId,
    hostname: row.hostname,
    status: row.status as ServiceDomain["status"],
    records: [
      { type: "CNAME", name: row.hostname, value: serviceHostname },
      {
        type: "TXT",
        name: `${SERVICE_DOMAIN_VERIFY_LABEL}.${row.hostname}`,
        value: `${SERVICE_DOMAIN_VERIFY_PREFIX}${row.verifyToken}`,
      },
    ],
    verifiedAt: row.verifiedAt?.toISOString() ?? null,
    createdAt: row.createdAt.toISOString(),
  };
}

export function toManagedService(
  row: ServiceRow,
  domains: readonly ServiceDomainRow[],
): ManagedService {
  const missingEnv = missingServiceEnv(row.envKeys, row.envSet);
  return {
    id: row.id,
    requestId: row.requestId,
    name: row.name,
    kind: row.kind as ManagedService["kind"],
    templateId: row.templateId as ManagedService["templateId"],
    runtime: row.runtime as ManagedService["runtime"],
    repoUrl: row.repoUrl,
    repoRef: row.repoRef,
    files: filesOf(row).map((f) => f.path),
    install: row.install,
    start: row.startCommand,
    env: row.envKeys.map((k) => ({ ...k, set: row.envSet.includes(k.key) })),
    missingEnv,
    status: row.status as ServiceStatus,
    error: row.error as ServiceErrorCode | null,
    deployedAt: row.deployedAt?.toISOString() ?? null,
    createdAt: row.createdAt.toISOString(),
    updatedAt: row.updatedAt.toISOString(),
    port: row.port,
    url: row.port === null ? null : `https://${row.hostname}`,
    domains: domains.map((d) => toServiceDomain(d, row.hostname)),
  };
}

/** Services with their domains: one query for any number of rows. */
const managed = (
  rows: readonly ServiceRow[],
): Effect.Effect<ManagedService[], DbFailure, DatabaseTag> =>
  Effect.gen(function* () {
    if (rows.length === 0) return [];
    const domains = yield* withDb((db) =>
      db
        .select()
        .from(schema.serviceDomains)
        .where(
          inArray(
            schema.serviceDomains.serviceId,
            rows.map((r) => r.id),
          ),
        )
        .orderBy(
          asc(schema.serviceDomains.createdAt),
          asc(schema.serviceDomains.id),
        ),
    );
    return rows.map((row) =>
      toManagedService(
        row,
        domains.filter((d) => d.serviceId === row.id),
      ),
    );
  });

const managedOne = (row: ServiceRow) =>
  Effect.map(managed([row]), ([service]) => service!);

/** Where a service stands once the deploy exec row it waits for is read. */
function deployOutcome(
  exec: ExecRow,
): { status: "running" } | { status: "failed"; error: ServiceErrorCode } {
  if (exec.status === "done") {
    if (exec.timedOut) return { status: "failed", error: "timeout" };
    if (exec.exitCode === 0) return { status: "running" };
    return {
      status: "failed",
      error: DEPLOY_EXIT_ERRORS[exec.exitCode ?? -1] ?? "unknown",
    };
  }
  switch (exec.error) {
    case "machine_not_running":
      return { status: "failed", error: "machine_not_running" };
    case "expired":
      return { status: "failed", error: "timeout" };
    default:
      return { status: "failed", error: "unknown" };
  }
}

const finishDeploy = (
  row: ServiceRow,
  outcome: ReturnType<typeof deployOutcome>,
) =>
  withDb(async (db) => {
    const [updated] = await db
      .update(schema.services)
      .set({
        status: outcome.status,
        error: outcome.status === "failed" ? outcome.error : null,
        opExecId: null,
        deployedAt: outcome.status === "running" ? new Date() : row.deployedAt,
        updatedAt: new Date(),
      })
      .where(
        and(
          eq(schema.services.id, row.id),
          eq(schema.services.status, "deploying"),
          row.opExecId
            ? eq(schema.services.opExecId, row.opExecId)
            : isNull(schema.services.opExecId),
        ),
      )
      .returning();
    if (updated) return updated;
    const [current] = await db
      .select()
      .from(schema.services)
      .where(eq(schema.services.id, row.id));
    return current ?? row;
  });

/**
 * A deploy is asynchronous: the row keeps the id of its exec row and every
 * read settles it from that row. A purged or never-finished row ends as a
 * stable error code instead of staying `deploying` forever.
 */
export const reconcileService = (
  row: ServiceRow,
): Effect.Effect<ServiceRow, DbFailure, DatabaseTag> =>
  Effect.gen(function* () {
    if (row.status !== "deploying") return row;
    if (!row.opExecId) {
      // Still writing files to the box, or the request died while doing so.
      if (Date.now() - row.updatedAt.getTime() < PREPARE_GRACE_MS) return row;
      return yield* finishDeploy(row, { status: "failed", error: "unknown" });
    }
    let exec = yield* readExec(row.opExecId);
    if (!exec)
      return yield* finishDeploy(row, { status: "failed", error: "unknown" });
    if (!isExecFinished(exec)) {
      const age = Date.now() - exec.createdAt.getTime();
      if (age <= exec.timeoutMs + EXEC_QUEUE_GRACE_MS) return row;
      yield* expireQueuedExec(exec.id);
      exec = yield* readExec(exec.id);
      if (!exec || !isExecFinished(exec))
        return yield* finishDeploy(row, { status: "failed", error: "timeout" });
    }
    return yield* finishDeploy(row, deployOutcome(exec));
  });

interface LoadedService {
  service: ServiceRow;
  machine: MachineRow;
}

/** Owner-only: a foreign, deleted or unknown service is simply not found. */
const loadService = (
  userId: string,
  id: string,
  requestId?: string,
): Effect.Effect<LoadedService, BoxNotFound | DbFailure, DatabaseTag> =>
  Effect.gen(function* () {
    const [found] = yield* withDb((db) =>
      db
        .select({
          service: schema.services,
          machine: schema.serverRequests,
        })
        .from(schema.services)
        .innerJoin(
          schema.serverRequests,
          eq(schema.services.requestId, schema.serverRequests.id),
        )
        .where(
          and(
            eq(schema.services.id, id),
            eq(schema.services.userId, userId),
            ne(schema.serverRequests.status, "deleted"),
            requestId ? eq(schema.services.requestId, requestId) : undefined,
          ),
        )
        .limit(1),
    );
    if (!found) return yield* new BoxNotFound();
    const service = yield* reconcileService(found.service);
    return { service, machine: found.machine };
  });

const requireRunning = (machine: MachineRow) =>
  machine.status === "running"
    ? Effect.void
    : Effect.fail(new BoxConflict({ code: "machine_not_running" }));

const update = (
  id: string,
  set: Partial<typeof schema.services.$inferInsert>,
) =>
  Effect.map(
    withDb((db) =>
      db
        .update(schema.services)
        .set({ ...set, updatedAt: new Date() })
        .where(eq(schema.services.id, id))
        .returning(),
    ),
    ([row]) => row!,
  );

export const listServices = (input: {
  user: PortalUser;
  requestId: string;
}): Effect.Effect<ManagedService[], BoxNotFound | DbFailure, DatabaseTag> =>
  Effect.gen(function* () {
    yield* ownedMachine(input.user.id, input.requestId);
    const rows = yield* withDb((db) =>
      db
        .select()
        .from(schema.services)
        .where(eq(schema.services.requestId, input.requestId))
        .orderBy(asc(schema.services.createdAt)),
    );
    const settled = yield* Effect.forEach(rows, reconcileService);
    return yield* managed(settled);
  });

export const getService = (input: {
  user: PortalUser;
  id: string;
}): Effect.Effect<ManagedService, BoxNotFound | DbFailure, DatabaseTag> =>
  Effect.flatMap(loadService(input.user.id, input.id), ({ service }) =>
    managedOne(service),
  );

/** The fields a service stores, resolved from a template where it names one. */
function specColumns(body: CreateServiceInput) {
  if (body.kind === "template") {
    const t = SERVICE_TEMPLATES[body.templateId];
    return {
      runtime: t.runtime,
      templateId: body.templateId,
      repoUrl: null,
      port: null,
      repoRef: null,
      files: null,
      install: t.install,
      startCommand: t.start,
      envKeys: t.env.map((k) => ({ ...k })),
    };
  }
  return {
    runtime: body.runtime,
    templateId: null,
    port: body.port ?? null,
    repoUrl: body.kind === "git" ? body.repoUrl : null,
    repoRef: body.kind === "git" ? (body.repoRef ?? null) : null,
    files: body.kind === "paste" ? body.files : null,
    install: body.install ?? null,
    startCommand: body.start,
    envKeys: body.env.map((k) => ({ ...k })),
  };
}

/** What the agent proposes: the create body minus the proposal id. */
const specOf = (body: CreateServiceInput) => {
  const { proposalMessageId: _unused, ...spec } = body;
  return spec;
};

export const createService = (input: {
  user: PortalUser;
  requestId: string;
  body: CreateServiceInput;
}): Effect.Effect<ManagedService, ServiceError, DatabaseTag> =>
  Effect.gen(function* () {
    const { user, body } = input;
    const machine = yield* ownedMachine(user.id, input.requestId);
    if (body.proposalMessageId) {
      const wanted = canonicalJson(specOf(body));
      const ok = yield* proposalMatches(
        user.id,
        body.proposalMessageId,
        "propose_service",
        (result) =>
          result.serviceProposal?.requestId === machine.id &&
          canonicalJson(result.serviceProposal.spec) === wanted,
      );
      if (!ok)
        return yield* new BoxInvalid({
          code: "proposal_mismatch",
          message: "That proposal no longer matches. Ask me again.",
        });
    }
    const columns = specColumns(body);
    if (machine.recipeId !== SERVICE_RUNTIME_RECIPE[columns.runtime])
      return yield* new BoxConflict({ code: "runtime_mismatch" });
    if (machine.setupStatus !== "done")
      return yield* new BoxConflict({ code: "setup_not_done" });
    const created = yield* withDb((db) =>
      db.transaction(async (tx) => {
        // The box row lock serializes the limit and name checks against
        // concurrent creates.
        await tx.execute(
          sql`SELECT 1 FROM server_requests WHERE id = ${machine.id} FOR UPDATE`,
        );
        const existing = await tx
          .select({ name: schema.services.name })
          .from(schema.services)
          .where(eq(schema.services.requestId, machine.id));
        if (existing.some((s) => s.name === body.name))
          return "service_exists" as const;
        if (existing.length >= SERVICES_PER_SERVER_MAX)
          return "service_limit" as const;
        const [row] = await tx
          .insert(schema.services)
          .values({
            requestId: machine.id,
            userId: user.id,
            name: body.name,
            kind: body.kind,
            ...columns,
          })
          .returning();
        return row!;
      }),
    );
    if (typeof created === "string")
      return yield* new BoxConflict({ code: created });
    return toManagedService(created, []);
  });

const etcDir = (name: string) => `${SERVICES_DIR}/${name}`;
/** Root-only directories the API writes env and bundle files into. */
const privateDirs = (name: string) => [SERVICES_DIR, etcDir(name)];

const bundleOf = (row: ServiceRow): string =>
  [
    `S runtime ${b64(row.runtime)}`,
    `S repo_url ${b64(row.repoUrl ?? "")}`,
    `S repo_ref ${b64(row.repoRef ?? "")}`,
    `S install ${b64(row.install ?? "")}`,
    `S start ${b64(row.startCommand)}`,
    `S port ${b64(row.port === null ? "" : String(row.port))}`,
    ...filesOf(row).map((f) => `F ${f.path} ${b64(f.content)}`),
  ].join("\n") + "\n";

const deploy = (
  waiter: ExecSubscriber,
  service: ServiceRow,
  machine: MachineRow,
): Effect.Effect<ServiceRow, ServiceError, DatabaseTag> =>
  Effect.gen(function* () {
    if (service.status === "deploying")
      return yield* new BoxConflict({ code: "busy" });
    if (missingServiceEnv(service.envKeys, service.envSet).length > 0)
      return yield* new BoxConflict({ code: "env_missing" });
    yield* requireRunning(machine);
    const claimed = yield* withDb((db) =>
      db
        .update(schema.services)
        .set({
          status: "deploying",
          error: null,
          opExecId: null,
          updatedAt: new Date(),
        })
        .where(
          and(
            eq(schema.services.id, service.id),
            ne(schema.services.status, "deploying"),
          ),
        )
        .returning(),
    );
    if (!claimed[0]) return yield* new BoxConflict({ code: "busy" });
    const box = boxOf(waiter, machine);
    const execId = newExecId();
    const start = Effect.gen(function* () {
      yield* box.prepare(privateDirs(service.name));
      yield* box.write(
        `${etcDir(service.name)}/bundle.incoming`,
        bundleOf(service),
        0o600,
      );
      // Not awaited: the deploy installs and starts the unit and can take
      // minutes. Every read of the service settles it from this row.
      yield* enqueueExec({
        id: execId,
        owner: { userId: machine.ownerId, tokenId: null },
        machineId: machine.id,
        operation: {
          op: "command",
          command: `${GUEST_TOOL_PATH} ${shq("service-deploy")} ${shq(service.name)}`,
          cwd: null,
        },
        maxBytes: 64 * 1024,
        timeoutMs: SERVICE_DEPLOY_TIMEOUT_MS,
      });
      return yield* withDb(async (db) => {
        const [row] = await db
          .update(schema.services)
          .set({ opExecId: execId, updatedAt: new Date() })
          .where(
            and(
              eq(schema.services.id, service.id),
              eq(schema.services.status, "deploying"),
              isNull(schema.services.opExecId),
            ),
          )
          .returning();
        return row ?? claimed[0]!;
      });
    });
    return yield* start.pipe(
      Effect.tapError(() =>
        Effect.ignore(
          withDb((db) =>
            db
              .update(schema.services)
              .set({
                status: service.status,
                error: service.error,
                updatedAt: new Date(),
              })
              .where(
                and(
                  eq(schema.services.id, service.id),
                  eq(schema.services.status, "deploying"),
                  isNull(schema.services.opExecId),
                ),
              ),
          ),
        ),
      ),
    );
  });

const control = (
  waiter: ExecSubscriber,
  service: ServiceRow,
  machine: MachineRow,
  action: Exclude<ServiceAction, "deploy">,
): Effect.Effect<ServiceRow, ServiceError, DatabaseTag> =>
  Effect.gen(function* () {
    if (service.status === "deploying")
      return yield* new BoxConflict({ code: "busy" });
    yield* requireRunning(machine);
    if (!service.deployedAt)
      return yield* new BoxConflict({ code: "not_deployed" });
    const box = boxOf(waiter, machine);
    yield* box.prepare();
    const done = yield* box.hh(["service-ctl", service.name, action]);
    if (done.exitCode === 23)
      return yield* update(service.id, {
        status: "failed",
        error: "start_failed",
      });
    yield* expectExit0(done);
    return yield* update(service.id, {
      status: action === "stop" ? "stopped" : "running",
      error: null,
    });
  });

export const runServiceAction = (
  waiter: ExecSubscriber,
  input: {
    user: PortalUser;
    id: string;
    action: ServiceAction;
    requestId?: string;
  },
): Effect.Effect<ManagedService, ServiceError, DatabaseTag> =>
  Effect.gen(function* () {
    const { service, machine } = yield* loadService(
      input.user.id,
      input.id,
      input.requestId,
    );
    const next =
      input.action === "deploy"
        ? yield* deploy(waiter, service, machine)
        : yield* control(waiter, service, machine, input.action);
    return yield* managedOne(next);
  });

/** `KEY="value"` as systemd's EnvironmentFile reads it. */
const envLine = (key: string, value: string) =>
  `${key}="${value.replaceAll("\\", "\\\\").replaceAll('"', '\\"')}"`;

/**
 * Delivers values to the box's env file. The values are the input of one
 * write_file and are not stored anywhere; only the key names are recorded.
 */
export const setServiceEnv = (
  waiter: ExecSubscriber,
  input: { user: PortalUser; id: string; body: SetServiceEnvInput },
): Effect.Effect<ManagedService, ServiceError, DatabaseTag> =>
  Effect.gen(function* () {
    const { service, machine } = yield* loadService(input.user.id, input.id);
    if (service.status === "deploying")
      return yield* new BoxConflict({ code: "busy" });
    yield* requireRunning(machine);
    const entries = Object.entries(input.body.values);
    const envKeys: ServiceEnvKey[] = [...service.envKeys];
    for (const [key] of entries) {
      // A key the spec doesn't list is still accepted, masked like a secret.
      if (!envKeys.some((k) => k.key === key))
        envKeys.push({ key, secret: true, required: false, description: "" });
    }
    if (envKeys.length > SERVICE_ENV_KEYS_MAX)
      return yield* new BoxInvalid({
        code: "invalid",
        message: `A service can have at most ${SERVICE_ENV_KEYS_MAX} variables`,
      });
    const box = boxOf(waiter, machine);
    yield* box.prepare(privateDirs(service.name));
    yield* box.write(
      `${etcDir(service.name)}/env.incoming`,
      entries.map(([k, v]) => envLine(k, v)).join("\n") + "\n",
      0o600,
    );
    yield* expectExit0(yield* box.hh(["service-env", service.name]));
    const envSet = new Set(service.envSet);
    for (const [key, value] of entries) {
      if (value === "") envSet.delete(key);
      else envSet.add(key);
    }
    const updated = yield* update(service.id, {
      envKeys,
      envSet: [...envSet],
    });
    return yield* managedOne(updated);
  });

export const readServiceLogs = (
  waiter: ExecSubscriber,
  input: { user: PortalUser; id: string; requestId?: string },
): Effect.Effect<ServiceLogs, ServiceError, DatabaseTag> =>
  Effect.gen(function* () {
    const { service, machine } = yield* loadService(
      input.user.id,
      input.id,
      input.requestId,
    );
    yield* requireRunning(machine);
    const box = boxOf(waiter, machine);
    yield* box.prepare();
    const done = yield* expectExit0(
      yield* box.hh(
        ["service-logs", service.name, String(SERVICE_LOG_LINES)],
        undefined,
        EXEC_STDOUT_MAX,
      ),
    );
    return {
      text: done.stdout?.toString("utf8") ?? "",
      truncated: done.stdoutTruncated,
    };
  });

export const deleteService = (
  waiter: ExecSubscriber,
  input: { user: PortalUser; id: string; requestId?: string },
): Effect.Effect<void, ServiceError, DatabaseTag> =>
  Effect.gen(function* () {
    const { service, machine } = yield* loadService(
      input.user.id,
      input.id,
      input.requestId,
    );
    if (service.status === "deploying")
      return yield* new BoxConflict({ code: "busy" });
    if (machine.status === "running") {
      const box = boxOf(waiter, machine);
      // Best effort: a box that can't be cleaned up must not keep the row.
      yield* box.prepare().pipe(
        Effect.zipRight(box.hh(["service-remove", service.name])),
        Effect.catchTags({
          ExecFailed: () => Effect.void,
          ExecTimeout: () => Effect.void,
        }),
      );
    }
    yield* withDb((db) =>
      db.delete(schema.services).where(eq(schema.services.id, service.id)),
    );
  });

/**
 * Sets or clears the port. A service that was ever deployed gets it on the
 * box (PORT for the unit) before it is stored; one that never was just
 * stores it for its first deploy.
 */
export const setServicePort = (
  waiter: ExecSubscriber,
  input: {
    user: PortalUser;
    id: string;
    body: SetServicePortInput;
    requestId?: string;
  },
): Effect.Effect<ManagedService, ServiceError, DatabaseTag> =>
  Effect.gen(function* () {
    const { service, machine } = yield* loadService(
      input.user.id,
      input.id,
      input.requestId,
    );
    if (service.status === "deploying")
      return yield* new BoxConflict({ code: "busy" });
    const { port } = input.body;
    if (service.deployedAt) {
      yield* requireRunning(machine);
      const box = boxOf(waiter, machine);
      yield* box.prepare(privateDirs(service.name));
      yield* box.write(
        `${etcDir(service.name)}/bundle.incoming`,
        `S port ${b64(port === null ? "" : String(port))}\n`,
        0o600,
      );
      yield* expectExit0(yield* box.hh(["service-port", service.name]));
    }
    return yield* managedOne(yield* update(service.id, { port }));
  });

/** IPv6 answers compared in canonical form; IPv4 as is. */
const canonicalIp = (ip: string) => {
  if (!ip.includes(":")) return ip;
  try {
    return new URL(`http://[${ip}]`).hostname;
  } catch {
    return ip.toLowerCase();
  }
};

const findDomain = (
  service: ServiceRow,
  domainId: string,
): Effect.Effect<ServiceDomainRow, BoxNotFound | DbFailure, DatabaseTag> =>
  Effect.flatMap(
    withDb((db) =>
      db
        .select()
        .from(schema.serviceDomains)
        .where(
          and(
            eq(schema.serviceDomains.id, domainId),
            eq(schema.serviceDomains.serviceId, service.id),
            eq(schema.serviceDomains.userId, service.userId),
          ),
        )
        .limit(1),
    ),
    ([row]) => (row ? Effect.succeed(row) : Effect.fail(new BoxNotFound())),
  );

export const addServiceDomain = (input: {
  user: PortalUser;
  id: string;
  body: AddServiceDomainInput;
  baseDomain: string;
}): Effect.Effect<ServiceDomain, ServiceError, DatabaseTag> =>
  Effect.gen(function* () {
    const { service } = yield* loadService(input.user.id, input.id);
    const hostname = input.body.hostname;
    const base = input.baseDomain.toLowerCase();
    if (hostname === base || hostname.endsWith(`.${base}`))
      return yield* new BoxInvalid({
        code: "invalid",
        message: `Names under ${base} are managed for you. Use a domain you own.`,
      });
    if (service.port === null)
      return yield* new BoxConflict({ code: "no_port" });
    const created = yield* withDb((db) =>
      db.transaction(async (tx) => {
        // The user row lock serializes the duplicate and limit checks
        // against concurrent adds.
        await tx.execute(
          sql`SELECT 1 FROM users WHERE id = ${input.user.id} FOR UPDATE`,
        );
        const mine = await tx
          .select({ hostname: schema.serviceDomains.hostname })
          .from(schema.serviceDomains)
          .where(eq(schema.serviceDomains.userId, input.user.id));
        if (mine.some((d) => d.hostname === hostname))
          return "domain_exists" as const;
        if (mine.length >= SERVICE_DOMAINS_PER_USER_MAX)
          return "domain_limit" as const;
        const [row] = await tx
          .insert(schema.serviceDomains)
          .values({
            serviceId: service.id,
            userId: input.user.id,
            hostname,
            verifyToken: randomBytes(16).toString("hex"),
          })
          .returning();
        return row!;
      }),
    );
    if (typeof created === "string")
      return yield* new BoxConflict({ code: created });
    return toServiceDomain(created, service.hostname);
  });

/**
 * Checks ownership (the TXT token) and routing (every A/AAAA answer of the
 * domain is an address of the service's own hostname, i.e. the edge). Both
 * ok makes the claim active and demotes another user's active claim on the
 * same hostname; a failed check changes nothing.
 */
export const verifyServiceDomain = (
  dns: DnsResolver,
  input: { user: PortalUser; id: string; domainId: string },
): Effect.Effect<VerifyServiceDomainResponse, ServiceError, DatabaseTag> =>
  Effect.gen(function* () {
    const { service } = yield* loadService(input.user.id, input.id);
    const domain = yield* findDomain(service, input.domainId);
    const found = yield* Effect.tryPromise({
      try: async () => {
        const [txt, a, aaaa, edgeA, edgeAaaa] = await Promise.all([
          dns.lookup(
            `${SERVICE_DOMAIN_VERIFY_LABEL}.${domain.hostname}`,
            "TXT",
          ),
          dns.lookup(domain.hostname, "A"),
          dns.lookup(domain.hostname, "AAAA"),
          dns.lookup(service.hostname, "A"),
          dns.lookup(service.hostname, "AAAA"),
        ]);
        return { txt, answers: [...a, ...aaaa], edge: [...edgeA, ...edgeAaaa] };
      },
      catch: () => new DnsUnavailable(),
    });
    const expected = `${SERVICE_DOMAIN_VERIFY_PREFIX}${domain.verifyToken}`;
    const edge = new Set(found.edge.map(canonicalIp));
    const check: ServiceDomainCheck = {
      ownership: found.txt.includes(expected) ? "ok" : "missing",
      routing:
        found.answers.length === 0
          ? "missing"
          : found.answers.every((ip) => edge.has(canonicalIp(ip)))
            ? "ok"
            : "elsewhere",
    };
    if (check.ownership !== "ok" || check.routing !== "ok")
      return { domain: toServiceDomain(domain, service.hostname), check };
    const activated = yield* withDb((db) =>
      db.transaction(async (tx) => {
        // One claim per hostname becomes active at a time.
        await tx.execute(
          sql`SELECT pg_advisory_xact_lock(hashtext(${domain.hostname}))`,
        );
        const now = new Date();
        await tx
          .update(schema.serviceDomains)
          .set({ status: "pending", verifiedAt: null, updatedAt: now })
          .where(
            and(
              eq(schema.serviceDomains.hostname, domain.hostname),
              eq(schema.serviceDomains.status, "active"),
              ne(schema.serviceDomains.userId, domain.userId),
            ),
          );
        const [row] = await tx
          .update(schema.serviceDomains)
          .set({ status: "active", verifiedAt: now, updatedAt: now })
          .where(eq(schema.serviceDomains.id, domain.id))
          .returning();
        return row;
      }),
    );
    if (!activated) return yield* new BoxNotFound();
    return { domain: toServiceDomain(activated, service.hostname), check };
  });

export const deleteServiceDomain = (input: {
  user: PortalUser;
  id: string;
  domainId: string;
}): Effect.Effect<void, ServiceError, DatabaseTag> =>
  Effect.gen(function* () {
    const { service } = yield* loadService(input.user.id, input.id);
    const domain = yield* findDomain(service, input.domainId);
    yield* withDb((db) =>
      db
        .delete(schema.serviceDomains)
        .where(eq(schema.serviceDomains.id, domain.id)),
    );
  });
