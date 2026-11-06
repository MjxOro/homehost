import { and, eq, ne } from "drizzle-orm";
import { Data, Effect } from "effect";
import type { AgentToolResult } from "@homehost/shared";
import * as schema from "../db/schema.js";
import {
  executeExec,
  withDb,
  type ExecBusy,
  type ExecFailed,
  type ExecOperation,
  type ExecRow,
  type ExecSubscriber,
  type ExecTimeout,
  type MachineRow,
} from "./agent-access.js";
import { GUEST_TOOL, GUEST_TOOL_DIR, GUEST_TOOL_PATH } from "./guest-tool.js";
import type { DatabaseTag } from "./Database.js";
import type { DbFailure } from "./errors.js";

/** The box (or the service on it) is missing, foreign or deleted. */
export class BoxNotFound extends Data.TaggedError("BoxNotFound")<{}> {}
/** A state precondition failed; `code` is the stable HTTP error code. */
export class BoxConflict extends Data.TaggedError("BoxConflict")<{
  code:
    | "service_exists"
    | "service_limit"
    | "runtime_mismatch"
    | "setup_not_done"
    | "machine_not_running"
    | "env_missing"
    | "busy"
    | "not_deployed"
    | "no_port"
    | "domain_exists"
    | "domain_limit";
}> {}
/** The request is well formed but not acceptable. */
export class BoxInvalid extends Data.TaggedError("BoxInvalid")<{
  code: "invalid" | "proposal_mismatch";
  message: string;
}> {}
/** The recipe has no editable settings. */
export class NoGameConfig extends Data.TaggedError("NoGameConfig")<{}> {}
/** The guest tool ran and exited non-zero. The exit code is ours, not output. */
export class GuestFailed extends Data.TaggedError("GuestFailed")<{
  exitCode: number | null;
}> {}
/** The public DNS lookup for a domain check failed (not "no such record"). */
export class DnsUnavailable extends Data.TaggedError("DnsUnavailable")<{}> {}

export type ExecProblem = ExecBusy | ExecFailed | ExecTimeout;
export type BoxError =
  | BoxNotFound
  | BoxConflict
  | BoxInvalid
  | NoGameConfig
  | GuestFailed
  | DnsUnavailable
  | ExecProblem
  | DbFailure;

export const EXEC_STDOUT_MAX = 256 * 1024;
const COMMAND_TIMEOUT_MS = 60_000;

/** POSIX single-quoting for the few constants and validated names we pass. */
export const shq = (s: string) => `'${s.replaceAll("'", `'\\''`)}'`;

export const ownedMachine = (
  userId: string,
  requestId: string,
): Effect.Effect<MachineRow, BoxNotFound | DbFailure, DatabaseTag> =>
  Effect.flatMap(
    withDb((db) =>
      db
        .select()
        .from(schema.serverRequests)
        .where(
          and(
            eq(schema.serverRequests.id, requestId),
            eq(schema.serverRequests.ownerId, userId),
            ne(schema.serverRequests.status, "deleted"),
          ),
        )
        .limit(1),
    ),
    ([row]) => (row ? Effect.succeed(row) : Effect.fail(new BoxNotFound())),
  );

/**
 * True when the message is a successful tool result of this user's own
 * conversation that `matches`: the card the user clicked is what the agent
 * proposed.
 */
export const proposalMatches = (
  userId: string,
  messageId: string,
  toolName: string,
  matches: (result: AgentToolResult) => boolean,
): Effect.Effect<boolean, DbFailure, DatabaseTag> =>
  withDb(async (db) => {
    const [row] = await db
      .select({ message: schema.agentMessages })
      .from(schema.agentMessages)
      .innerJoin(
        schema.agentConversations,
        eq(schema.agentMessages.conversationId, schema.agentConversations.id),
      )
      .where(
        and(
          eq(schema.agentMessages.id, messageId),
          eq(schema.agentConversations.userId, userId),
        ),
      );
    const message = row?.message;
    const result = message?.toolResult as AgentToolResult | null | undefined;
    return (
      message?.role === "tool" &&
      message.toolName === toolName &&
      result?.ok === true &&
      matches(result)
    );
  });

/** Key-sorted JSON so two structurally equal specs compare equal. */
export function canonicalJson(value: unknown): string {
  if (Array.isArray(value)) return `[${value.map(canonicalJson).join(",")}]`;
  if (typeof value === "object" && value !== null)
    return `{${Object.entries(value)
      .filter(([, v]) => v !== undefined)
      .sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
      .map(([k, v]) => `${JSON.stringify(k)}:${canonicalJson(v)}`)
      .join(",")}}`;
  return JSON.stringify(value);
}

type BoxOp = Effect.Effect<ExecRow, ExecProblem | DbFailure, DatabaseTag>;
/** One box's panel operations: the shared exec queue with `token_id` NULL. */
export interface Box {
  command(text: string, timeoutMs?: number, maxBytes?: number): BoxOp;
  write(path: string, content: string | Buffer, fileMode: number): BoxOp;
  /** Makes the guest tool current; `privateDirs` are created root-only (0700). */
  prepare(privateDirs?: readonly string[]): BoxOp;
  /** Runs one guest tool subcommand; every argument is quoted. */
  hh(args: readonly string[], timeoutMs?: number, maxBytes?: number): BoxOp;
}

/**
 * Operations on one box through the shared machine_execs queue, as the panel
 * (token_id NULL). Commands only interpolate validated names and constants;
 * every value travels as the input of a write_file.
 */
export function boxOf(
  waiter: ExecSubscriber,
  machine: Pick<MachineRow, "id" | "ownerId">,
): Box {
  const run = (
    operation: ExecOperation,
    maxBytes: number,
    timeoutMs: number,
  ) =>
    executeExec(waiter, {
      owner: { userId: machine.ownerId, tokenId: null },
      machineId: machine.id,
      operation,
      maxBytes,
      timeoutMs,
    });
  const command = (
    text: string,
    timeoutMs = COMMAND_TIMEOUT_MS,
    maxBytes = EXEC_STDOUT_MAX,
  ) => run({ op: "command", command: text, cwd: null }, maxBytes, timeoutMs);
  const write = (path: string, content: string | Buffer, fileMode: number) => {
    const input = Buffer.from(content);
    return run(
      { op: "write_file", path, input, fileMode },
      Math.max(input.length, 1),
      COMMAND_TIMEOUT_MS,
    );
  };
  const prepare = (privateDirs: readonly string[] = []) =>
    Effect.gen(function* () {
      const all = [GUEST_TOOL_DIR, ...privateDirs].map(shq).join(" ");
      const priv = privateDirs.map(shq).join(" ");
      yield* command(
        `mkdir -p ${all} && chmod 755 ${shq(GUEST_TOOL_DIR)}` +
          (priv ? ` && chmod 700 ${priv}` : ""),
      );
      return yield* write(GUEST_TOOL_PATH, GUEST_TOOL, 0o755);
    });
  const hh = (args: readonly string[], timeoutMs?: number, maxBytes?: number) =>
    command(
      [GUEST_TOOL_PATH, ...args.map(shq)].join(" "),
      timeoutMs,
      maxBytes,
    );
  return { command, write, prepare, hh };
}

/** Turns a non-zero guest exit into GuestFailed. */
export const expectExit0 = (
  row: ExecRow,
): Effect.Effect<ExecRow, GuestFailed> =>
  row.exitCode === 0
    ? Effect.succeed(row)
    : Effect.fail(new GuestFailed({ exitCode: row.exitCode }));
