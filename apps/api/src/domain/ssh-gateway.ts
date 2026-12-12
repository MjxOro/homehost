import { createHash, randomBytes } from "node:crypto";
import { isIP } from "node:net";
import {
  and,
  desc,
  eq,
  getTableColumns,
  isNull,
  sql,
  type SQL,
} from "drizzle-orm";
import { Data, Effect } from "effect";
import { sshGatewayHandle } from "@homehost/shared";
import type { PortalUser, ServerRequest } from "@homehost/shared";
import * as schema from "../db/schema.js";
import { DatabaseTag } from "./Database.js";
import { DbFailure, InvalidTransition, RequestNotFound } from "./errors.js";

export class BanNotFound extends Data.TaggedError("BanNotFound")<{}> {}

export type SshSessionRow = typeof schema.sshGatewaySessions.$inferSelect;
export type SshBanRow = typeof schema.sshGatewayBans.$inferSelect & {
  active: boolean;
};

/**
 * Gateway login for a box, or null when the gateway cannot route it: the
 * gateway serves only running boxes whose host keys it can pin and that
 * carry its key (both written by the worker).
 */
export function sshGatewayOf(
  row: {
    status: string;
    subdomain: string;
    sshHostKeys: string | null;
    sshGatewayKey: string | null;
  },
  host: string | null,
): ServerRequest["sshGateway"] {
  if (
    host === null ||
    row.status !== "running" ||
    row.sshHostKeys === null ||
    row.sshGatewayKey === null
  )
    return null;
  return { host, user: sshGatewayHandle(row.subdomain) };
}

/**
 * Syntax gate for operator input: an IP address or address/prefix. Postgres
 * then masks it to the network address. IPv4-mapped IPv6 is refused because
 * the gateway unmaps client addresses, so such a ban could never match.
 */
export function isBannableCidr(raw: string): boolean {
  const slash = raw.indexOf("/");
  const address = slash === -1 ? raw : raw.slice(0, slash);
  const family = isIP(address);
  if (family === 0 || address.includes("%")) return false;
  if (
    family === 6 &&
    new URL(`http://[${address}]`).hostname.startsWith("[::ffff:")
  )
    return false;
  if (slash === -1) return true;
  const prefix = raw.slice(slash + 1);
  return (
    /^(0|[1-9][0-9]{0,2})$/.test(prefix) &&
    Number(prefix) <= (family === 4 ? 32 : 128)
  );
}

// Only built boxes. Before that there is no box to sign in to, and while it
// is approved/provisioning the worker mints the password itself and would
// silently overwrite a reset, leaving the owner with a dead password.
const PASSWORD_STATUSES: Record<string, true> = {
  running: true,
  stopped: true,
};

/**
 * Mints a new SSH password for the owner's box. Only its sha256 is stored
 * (checked by the gateway); the unread one-time copy is cleared so the old
 * password cannot be revealed later.
 */
export const resetSshPassword = (input: {
  id: string;
  user: PortalUser;
}): Effect.Effect<
  { password: string },
  RequestNotFound | InvalidTransition | DbFailure,
  DatabaseTag
> =>
  Effect.gen(function* () {
    const db = yield* DatabaseTag;
    const outcome = yield* Effect.tryPromise({
      try: () =>
        db.transaction(async (tx) => {
          await tx.execute(
            sql`SELECT 1 FROM server_requests WHERE id = ${input.id} FOR UPDATE`,
          );
          const [row] = await tx
            .select({
              id: schema.serverRequests.id,
              ownerId: schema.serverRequests.ownerId,
              status: schema.serverRequests.status,
              name: schema.serverRequests.name,
            })
            .from(schema.serverRequests)
            .where(eq(schema.serverRequests.id, input.id))
            .limit(1);
          // Owner only: operators gain no cross-tenant credential.
          if (!row || row.ownerId !== input.user.id || row.status === "deleted")
            return { ok: false as const, reason: "missing" as const };
          if (PASSWORD_STATUSES[row.status] !== true)
            return { ok: false as const, reason: "state" as const };
          const password = randomBytes(18).toString("base64url");
          await tx
            .update(schema.serverRequests)
            .set({
              sshPasswordHash: createHash("sha256")
                .update(password)
                .digest("hex"),
              instancePassword: null,
              updatedAt: new Date(),
            })
            .where(eq(schema.serverRequests.id, row.id));
          await tx.insert(schema.activityEvents).values({
            requestId: row.id,
            actorName: input.user.name,
            action: "ssh_password_reset",
            serverName: row.name,
          });
          return { ok: true as const, password };
        }),
      catch: (cause) => new DbFailure({ cause }),
    });
    if (!outcome.ok)
      return yield* outcome.reason === "missing"
        ? new RequestNotFound()
        : new InvalidTransition({
            message: "the SSH password can be reset once the server is built",
          });
    return { password: outcome.password };
  });

export const REQUEST_SESSIONS_LIMIT = 50;

/** Newest gateway sign-ins for one box; owner or operator. */
export const listRequestSshSessions = (input: {
  id: string;
  user: PortalUser;
}): Effect.Effect<SshSessionRow[], RequestNotFound | DbFailure, DatabaseTag> =>
  Effect.gen(function* () {
    const db = yield* DatabaseTag;
    const t = schema.sshGatewaySessions;
    const rows = yield* Effect.tryPromise({
      try: async () => {
        const [row] = await db
          .select({
            ownerId: schema.serverRequests.ownerId,
            status: schema.serverRequests.status,
          })
          .from(schema.serverRequests)
          .where(eq(schema.serverRequests.id, input.id))
          .limit(1);
        if (
          !row ||
          row.status === "deleted" ||
          (row.ownerId !== input.user.id && input.user.role !== "operator")
        )
          return null;
        return db
          .select()
          .from(t)
          .where(eq(t.requestId, input.id))
          .orderBy(desc(t.startedAt), desc(t.id))
          .limit(REQUEST_SESSIONS_LIMIT);
      },
      catch: (cause) => new DbFailure({ cause }),
    });
    if (rows === null) return yield* new RequestNotFound();
    return rows;
  });

/** Keyset position: started_at at full microsecond precision, then id. */
export interface SessionCursor {
  startedAt: string;
  id: string;
}

export interface SessionFilter {
  requestId?: string;
  userId?: string;
  /** Address or CIDR; matches client addresses inside it. */
  ip?: string;
  before?: SessionCursor;
  limit: number;
}

/** Operator view of every gateway session, newest first. */
export const listSshSessions = (
  filter: SessionFilter,
): Effect.Effect<
  { sessions: SshSessionRow[]; nextBefore: SessionCursor | null },
  DbFailure,
  DatabaseTag
> =>
  Effect.gen(function* () {
    const db = yield* DatabaseTag;
    const t = schema.sshGatewaySessions;
    const conditions: SQL[] = [];
    if (filter.requestId !== undefined)
      conditions.push(eq(t.requestId, filter.requestId));
    if (filter.userId !== undefined)
      conditions.push(eq(t.userId, filter.userId));
    if (filter.ip !== undefined)
      conditions.push(sql`${t.clientIp} <<= ${filter.ip}::inet`);
    if (filter.before !== undefined)
      conditions.push(
        sql`(${t.startedAt}, ${t.id}) < (${filter.before.startedAt}::timestamptz, ${filter.before.id}::uuid)`,
      );
    const rows = yield* Effect.tryPromise({
      try: () =>
        db
          .select({
            session: t,
            // JS Dates keep milliseconds only; the cursor needs the exact
            // stored instant or rows sharing a millisecond are skipped.
            cursorAt: sql<string>`to_char(${t.startedAt} AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')`,
          })
          .from(t)
          .where(conditions.length > 0 ? and(...conditions) : undefined)
          .orderBy(desc(t.startedAt), desc(t.id))
          .limit(filter.limit + 1),
      catch: (cause) => new DbFailure({ cause }),
    });
    const page = rows.slice(0, filter.limit);
    const last = page[page.length - 1];
    return {
      sessions: page.map((r) => r.session),
      nextBefore:
        rows.length > filter.limit && last
          ? { startedAt: last.cursorAt, id: last.session.id }
          : null,
    };
  });

const BAN_LIST_LIMIT = 200;

const banColumns = {
  ...getTableColumns(schema.sshGatewayBans),
  active: sql<boolean>`(${schema.sshGatewayBans.liftedAt} IS NULL AND ${schema.sshGatewayBans.expiresAt} > now())`,
};

/** Newest bans first; `all` includes lifted and expired ones. */
export const listSshBans = (
  state: "active" | "all",
): Effect.Effect<SshBanRow[], DbFailure, DatabaseTag> =>
  Effect.gen(function* () {
    const db = yield* DatabaseTag;
    const t = schema.sshGatewayBans;
    return yield* Effect.tryPromise({
      try: () =>
        db
          .select(banColumns)
          .from(t)
          .where(
            state === "active"
              ? and(isNull(t.liftedAt), sql`${t.expiresAt} > now()`)
              : undefined,
          )
          .orderBy(desc(t.createdAt), desc(t.id))
          .limit(BAN_LIST_LIMIT),
      catch: (cause) => new DbFailure({ cause }),
    });
  });

export type BanTarget =
  { scope: "ip"; cidr: string } | { scope: "password"; requestId: string };

/** Operator ban. The gateway picks it up on its next ban refresh. */
export const createSshBan = (input: {
  target: BanTarget;
  minutes: number;
  reason: string;
  operatorId: string;
}): Effect.Effect<SshBanRow, RequestNotFound | DbFailure, DatabaseTag> =>
  Effect.gen(function* () {
    const db = yield* DatabaseTag;
    const t = schema.sshGatewayBans;
    const { target } = input;
    const row = yield* Effect.tryPromise({
      try: async () => {
        if (target.scope === "password") {
          const [box] = await db
            .select({ status: schema.serverRequests.status })
            .from(schema.serverRequests)
            .where(eq(schema.serverRequests.id, target.requestId))
            .limit(1);
          if (!box || box.status === "deleted") return null;
        }
        const [inserted] = await db
          .insert(t)
          .values({
            scope: target.scope,
            // Store the network address: 10.1.2.3/8 becomes 10.0.0.0/8.
            cidr:
              target.scope === "ip" ? sql`network(${target.cidr}::inet)` : null,
            requestId: target.scope === "password" ? target.requestId : null,
            reason: input.reason,
            createdBy: input.operatorId,
            expiresAt: sql`now() + make_interval(mins => ${input.minutes}::int)`,
          })
          .returning();
        return inserted ?? null;
      },
      catch: (cause) => new DbFailure({ cause }),
    });
    if (row === null) return yield* new RequestNotFound();
    return { ...row, active: true };
  });

/**
 * Lifts a ban. Idempotent: lifting an already lifted ban changes nothing and
 * returns it as stored, keeping who lifted it first.
 */
export const liftSshBan = (input: {
  id: number;
  operatorId: string;
}): Effect.Effect<SshBanRow, BanNotFound | DbFailure, DatabaseTag> =>
  Effect.gen(function* () {
    const db = yield* DatabaseTag;
    const t = schema.sshGatewayBans;
    const row = yield* Effect.tryPromise({
      try: async () => {
        const [lifted] = await db
          .update(t)
          .set({ liftedAt: sql`now()`, liftedBy: input.operatorId })
          .where(and(eq(t.id, input.id), isNull(t.liftedAt)))
          .returning();
        if (lifted) return { ...lifted, active: false };
        const [existing] = await db
          .select(banColumns)
          .from(t)
          .where(eq(t.id, input.id))
          .limit(1);
        return existing ?? null;
      },
      catch: (cause) => new DbFailure({ cause }),
    });
    if (row === null) return yield* new BanNotFound();
    return row;
  });

const STAT_COLUMNS = [
  ["connections", "connections"],
  ["rejectedBanned", "rejected_banned"],
  ["rejectedBusy", "rejected_busy"],
  ["handshakeFailed", "handshake_failed"],
  ["unknownTarget", "unknown_target"],
  ["authFailed", "auth_failed"],
  ["rateLimited", "rate_limited"],
  ["policyDenied", "policy_denied"],
  ["upstreamFailed", "upstream_failed"],
  ["sessionsOpened", "sessions_opened"],
  ["bansCreated", "bans_created"],
  ["droppedEvents", "dropped_events"],
] as const;

export type SshStatsHourRow = { hour: Date } & Record<
  (typeof STAT_COLUMNS)[number][0],
  number
>;

/**
 * Gateway counters summed per UTC hour for the last `hours` hours, current
 * hour included, oldest first. Hours without traffic are zero rows so charts
 * keep a fixed axis.
 */
export const sshStatsByHour = (
  hours: number,
): Effect.Effect<SshStatsHourRow[], DbFailure, DatabaseTag> =>
  Effect.gen(function* () {
    const db = yield* DatabaseTag;
    const sums = sql.join(
      STAT_COLUMNS.map(
        ([alias, column]) =>
          sql`COALESCE(sum(s.${sql.identifier(column)}), 0)::bigint AS ${sql.identifier(alias)}`,
      ),
      sql`, `,
    );
    const rows = yield* Effect.tryPromise({
      try: () =>
        db.execute(sql`
          SELECT to_char(h.hour AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') AS hour, ${sums}
          FROM generate_series(
            date_trunc('hour', now(), 'UTC') - make_interval(hours => ${hours - 1}::int),
            date_trunc('hour', now(), 'UTC'),
            interval '1 hour'
          ) AS h(hour)
          LEFT JOIN ssh_gateway_stats s
            ON s.minute >= h.hour AND s.minute < h.hour + interval '1 hour'
          GROUP BY h.hour
          ORDER BY h.hour`),
      catch: (cause) => new DbFailure({ cause }),
    });
    return (rows as Array<Record<string, unknown>>).map((row) => {
      const out = { hour: new Date(String(row.hour)) } as SshStatsHourRow;
      for (const [alias] of STAT_COLUMNS) out[alias] = Number(row[alias]);
      return out;
    });
  });
