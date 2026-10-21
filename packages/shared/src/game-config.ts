// Typed game server settings the panel and the agent may change
// (docs/services.md). Only listed keys are read or written; anything else in
// the file is left alone and stays editable over SSH.
import { z } from "zod";
import type { RecipeId } from "./concierge-catalog.js";

interface FieldBase {
  key: string;
  label: string;
}
export type GameConfigField =
  | (FieldBase & { type: "int"; min: number; max: number })
  | (FieldBase & { type: "bool" })
  | (FieldBase & { type: "enum"; options: readonly string[] })
  | (FieldBase & {
      type: "string";
      minLength: number;
      maxLength: number;
      /** Extra shape rule; newlines are always refused. */
      pattern: RegExp | null;
      /** Shown to the owner, never to the agent. */
      secret: boolean;
    });

export interface GameConfigSpec {
  /** `properties`: Java key=value; `env`: systemd EnvironmentFile. */
  format: "properties" | "env";
  path: string;
  /** Unix owner of the file. */
  owner: string;
  /** systemd unit restarted after a change. */
  unit: string;
  fields: readonly GameConfigField[];
}

export type GameConfigValue = string | number | boolean;

const MINECRAFT_CONFIG: GameConfigSpec = {
  format: "properties",
  path: "/opt/minecraft/server.properties",
  owner: "minecraft",
  unit: "minecraft",
  fields: [
    {
      key: "motd",
      label: "Message in the server list",
      type: "string",
      minLength: 0,
      maxLength: 59,
      pattern: null,
      secret: false,
    },
    { key: "max-players", label: "Max players", type: "int", min: 1, max: 50 },
    {
      key: "difficulty",
      label: "Difficulty",
      type: "enum",
      options: ["peaceful", "easy", "normal", "hard"],
    },
    {
      key: "gamemode",
      label: "Game mode",
      type: "enum",
      options: ["survival", "creative", "adventure", "spectator"],
    },
    { key: "hardcore", label: "Hardcore", type: "bool" },
    { key: "white-list", label: "Whitelist only", type: "bool" },
    { key: "allow-flight", label: "Allow flight", type: "bool" },
    {
      key: "view-distance",
      label: "View distance (chunks)",
      type: "int",
      min: 3,
      max: 16,
    },
    {
      key: "simulation-distance",
      label: "Simulation distance (chunks)",
      type: "int",
      min: 3,
      max: 16,
    },
    {
      key: "spawn-protection",
      label: "Spawn protection radius",
      type: "int",
      min: 0,
      max: 64,
    },
  ],
};

const VALHEIM_CONFIG: GameConfigSpec = {
  format: "env",
  path: "/opt/valheim/server.env",
  owner: "valheim",
  unit: "valheim",
  fields: [
    {
      key: "SERVER_NAME",
      label: "Server name",
      type: "string",
      minLength: 1,
      maxLength: 40,
      pattern: /^[^"\\$`]+$/,
      secret: false,
    },
    {
      key: "WORLD_NAME",
      label: "World name",
      type: "string",
      minLength: 1,
      maxLength: 40,
      pattern: /^[A-Za-z0-9_-]+$/,
      secret: false,
    },
    {
      key: "SERVER_PASSWORD",
      label: "Join password",
      type: "string",
      minLength: 5,
      maxLength: 40,
      pattern: /^[^"\\$`\s]+$/,
      secret: true,
    },
    { key: "SERVER_PUBLIC", label: "List in the server browser", type: "bool" },
  ],
};

/** Recipes with editable settings. */
export const GAME_CONFIGS: Partial<Record<RecipeId, GameConfigSpec>> = {
  minecraft_java: MINECRAFT_CONFIG,
  minecraft_paper: MINECRAFT_CONFIG,
  minecraft_fabric: MINECRAFT_CONFIG,
  valheim: VALHEIM_CONFIG,
};

/** GET /api/requests/:id/config. Unset or unreadable keys are null. */
export interface GameConfigResponse {
  recipeId: RecipeId;
  values: Record<string, GameConfigValue | null>;
  /** Valheim crossplay join code from the current run; null otherwise. */
  joinCode: string | null;
}

/** PUT /api/requests/:id/config: only the keys being changed. */
export const GameConfigBody = z
  .object({
    values: z
      .record(
        z.string().max(64),
        z.union([z.string().max(200), z.number().int(), z.boolean()]),
      )
      .refine((v) => Object.keys(v).length > 0, "no values"),
    proposalMessageId: z.string().uuid().optional(),
  })
  .strict();
export type GameConfigInput = z.infer<typeof GameConfigBody>;

/** Typed value of one stored line; null when it doesn't fit the field. */
export function parseGameConfigValue(
  field: GameConfigField,
  raw: string,
): GameConfigValue | null {
  switch (field.type) {
    case "int": {
      if (!/^-?\d+$/.test(raw)) return null;
      return Number(raw);
    }
    case "bool":
      return raw === "true" ? true : raw === "false" ? false : null;
    case "enum":
      return field.options.includes(raw) ? raw : null;
    case "string":
      return raw;
  }
}

/**
 * Checks a change against the spec. On success the values are the exact
 * strings to store (`true`/`false`, decimal integers).
 */
export function validateGameConfig(
  spec: GameConfigSpec,
  values: Record<string, GameConfigValue>,
  current: Record<string, GameConfigValue | null> = {},
): { ok: true; values: Record<string, string> } | { ok: false; error: string } {
  const out: Record<string, string> = {};
  for (const [key, value] of Object.entries(values)) {
    const field = spec.fields.find((f) => f.key === key);
    if (!field) return { ok: false, error: `${key} can't be changed here` };
    switch (field.type) {
      case "int":
        if (
          typeof value !== "number" ||
          !Number.isInteger(value) ||
          value < field.min ||
          value > field.max
        )
          return {
            ok: false,
            error: `${field.label} must be a whole number from ${field.min} to ${field.max}`,
          };
        out[key] = String(value);
        break;
      case "bool":
        if (typeof value !== "boolean")
          return { ok: false, error: `${field.label} must be on or off` };
        out[key] = String(value);
        break;
      case "enum":
        if (typeof value !== "string" || !field.options.includes(value))
          return {
            ok: false,
            error: `${field.label} must be one of ${field.options.join(", ")}`,
          };
        out[key] = value;
        break;
      case "string":
        if (
          typeof value !== "string" ||
          value.length < field.minLength ||
          value.length > field.maxLength ||
          /[\r\n\0]/.test(value) ||
          (field.pattern !== null && !field.pattern.test(value))
        )
          return {
            ok: false,
            error: `${field.label} must be ${field.minLength}-${field.maxLength} characters without special characters`,
          };
        out[key] = value;
        break;
    }
  }
  // Valheim refuses to start when the password is part of the server name.
  if (spec === VALHEIM_CONFIG) {
    const name = out.SERVER_NAME ?? current.SERVER_NAME;
    const password = out.SERVER_PASSWORD ?? current.SERVER_PASSWORD;
    if (
      typeof name === "string" &&
      typeof password === "string" &&
      name.includes(password)
    )
      return {
        ok: false,
        error: "The join password can't be part of the server name",
      };
  }
  return { ok: true, values: out };
}
