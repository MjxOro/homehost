import { Effect } from "effect";
import {
  GAME_CONFIGS,
  parseGameConfigValue,
  validateGameConfig,
  type GameConfigField,
  type GameConfigInput,
  type GameConfigResponse,
  type GameConfigSpec,
  type GameConfigValue,
  type PortalUser,
  type RecipeId,
} from "@homehost/shared";
import type { DatabaseTag } from "./Database.js";
import type { ExecSubscriber, MachineRow } from "./agent-access.js";
import {
  BoxConflict,
  BoxInvalid,
  NoGameConfig,
  boxOf,
  canonicalJson,
  expectExit0,
  ownedMachine,
  proposalMatches,
  type BoxError,
} from "./box.js";

/** The only escaping rules for the two file formats (docs/services.md). */
export function escapeProperty(value: string): string {
  let out = "";
  for (let i = 0; i < value.length; i++) {
    const ch = value[i]!;
    const code = value.charCodeAt(i);
    if (ch === "\\") out += "\\\\";
    else if (code < 0x20 || code > 0x7e || (ch === " " && i === 0))
      out += `\\u${code.toString(16).padStart(4, "0")}`;
    else out += ch;
  }
  return out;
}

export function unescapeProperty(raw: string): string {
  return raw.replace(/\\(u[0-9a-fA-F]{4}|[\s\S])/g, (_m, e: string) => {
    if (e.length === 5) return String.fromCharCode(parseInt(e.slice(1), 16));
    switch (e) {
      case "n":
        return "\n";
      case "t":
        return "\t";
      case "r":
        return "\r";
      case "f":
        return "\f";
      default:
        return e;
    }
  });
}

export function escapeEnvValue(value: string): string {
  return `"${value.replaceAll("\\", "\\\\").replaceAll('"', '\\"')}"`;
}

export function unescapeEnvValue(raw: string): string {
  const v = raw.trim();
  if (v.length >= 2 && v.startsWith('"') && v.endsWith('"'))
    return v.slice(1, -1).replace(/\\(["\\])/g, "$1");
  if (v.length >= 2 && v.startsWith("'") && v.endsWith("'"))
    return v.slice(1, -1);
  return v;
}

/** Lines of the managed keys, exactly as they are written to the file. */
export function configLines(
  spec: GameConfigSpec,
  values: Record<string, string>,
): string {
  return (
    Object.entries(values)
      .map(([key, value]) =>
        spec.format === "properties"
          ? `${key}=${escapeProperty(value)}`
          : `${key}=${escapeEnvValue(value)}`,
      )
      .join("\n") + "\n"
  );
}

/** Typed values from `config-get` output; unset or odd keys are null. */
export function parseConfigOutput(
  spec: GameConfigSpec,
  stdout: string,
): Record<string, GameConfigValue | null> {
  const raw = new Map<string, string>();
  for (const line of stdout.split("\n")) {
    const eq = line.indexOf("=");
    if (eq <= 0) continue;
    const value = line.slice(eq + 1);
    raw.set(
      line.slice(0, eq),
      spec.format === "properties"
        ? unescapeProperty(value)
        : unescapeEnvValue(value),
    );
  }
  const out: Record<string, GameConfigValue | null> = {};
  for (const field of spec.fields) {
    const text = raw.get(field.key);
    out[field.key] = text === undefined ? null : parseGameConfigValue(field, text);
  }
  return out;
}

export const configSpecOf = (
  recipeId: string | null,
): Effect.Effect<GameConfigSpec, NoGameConfig> => {
  const spec = recipeId ? GAME_CONFIGS[recipeId as RecipeId] : undefined;
  return spec ? Effect.succeed(spec) : Effect.fail(new NoGameConfig());
};

const requireReady = (machine: MachineRow) =>
  machine.setupStatus !== "done"
    ? Effect.fail(new BoxConflict({ code: "setup_not_done" }))
    : machine.status !== "running"
      ? Effect.fail(new BoxConflict({ code: "machine_not_running" }))
      : Effect.void;

const readConfig = (
  waiter: ExecSubscriber,
  machine: MachineRow,
  spec: GameConfigSpec,
): Effect.Effect<GameConfigResponse, BoxError, DatabaseTag> =>
  Effect.gen(function* () {
    const box = boxOf(waiter, machine);
    yield* box.prepare();
    const keys = spec.fields.map((f: GameConfigField) => f.key);
    const read = yield* expectExit0(
      yield* box.hh(["config-get", spec.format, spec.path, ...keys]),
    );
    let joinCode: string | null = null;
    if (machine.recipeId === "valheim") {
      const code = yield* expectExit0(yield* box.hh(["join-code"]));
      joinCode = code.stdout?.toString("utf8").trim() || null;
    }
    return {
      recipeId: machine.recipeId as RecipeId,
      values: parseConfigOutput(spec, read.stdout?.toString("utf8") ?? ""),
      joinCode,
    };
  });

export const getGameConfig = (
  waiter: ExecSubscriber,
  input: { user: PortalUser; requestId: string },
): Effect.Effect<GameConfigResponse, BoxError, DatabaseTag> =>
  Effect.gen(function* () {
    const machine = yield* ownedMachine(input.user.id, input.requestId);
    const spec = yield* configSpecOf(machine.recipeId);
    yield* requireReady(machine);
    return yield* readConfig(waiter, machine, spec);
  });

const invalid = (message: string) =>
  new BoxInvalid({ code: "invalid", message });

export const putGameConfig = (
  waiter: ExecSubscriber,
  input: { user: PortalUser; requestId: string; body: GameConfigInput },
): Effect.Effect<GameConfigResponse, BoxError, DatabaseTag> =>
  Effect.gen(function* () {
    const { user, body } = input;
    const machine = yield* ownedMachine(user.id, input.requestId);
    const spec = yield* configSpecOf(machine.recipeId);
    const first = validateGameConfig(spec, body.values);
    if (!first.ok) return yield* invalid(first.error);
    if (body.proposalMessageId) {
      const wanted = canonicalJson(first.values);
      const ok = yield* proposalMatches(
        user.id,
        body.proposalMessageId,
        "propose_config_change",
        (result) => {
          const proposal = result.configProposal;
          if (!proposal || proposal.requestId !== machine.id) return false;
          const checked = validateGameConfig(spec, proposal.values);
          return checked.ok && canonicalJson(checked.values) === wanted;
        },
      );
      if (!ok)
        return yield* new BoxInvalid({
          code: "proposal_mismatch",
          message: "That proposal no longer matches. Ask me again.",
        });
    }
    yield* requireReady(machine);
    // Cross-field rules (Valheim's password vs name) need the stored values.
    const current = yield* readConfig(waiter, machine, spec);
    const checked = validateGameConfig(spec, body.values, current.values);
    if (!checked.ok) return yield* invalid(checked.error);
    const box = boxOf(waiter, machine);
    yield* box.write(
      `${spec.path}.homehost-incoming`,
      configLines(spec, checked.values),
      0o600,
    );
    yield* expectExit0(
      yield* box.hh(["config-set", spec.format, spec.path, spec.owner, spec.unit]),
    );
    return yield* readConfig(waiter, machine, spec);
  });
