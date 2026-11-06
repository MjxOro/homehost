// Managed services: a user's bot or app running as a systemd service on one
// of their boxes (docs/services.md). The API drives every operation through
// the machine_execs queue; env values (tokens, API keys) go straight to the
// box and are never stored by the panel or shown to the agent.
import { z } from "zod";
import type { StoredRecipeId } from "./setup.js";
import { containsSecret } from "./secrets.js";

export const SERVICE_RUNTIMES = ["node", "python", "docker"] as const;
export type ServiceRuntime = (typeof SERVICE_RUNTIMES)[number];

/** The box recipe that installs each runtime; a service needs that recipe. */
export const SERVICE_RUNTIME_RECIPE: Record<ServiceRuntime, StoredRecipeId> = {
  node: "node",
  python: "python",
  docker: "docker",
};

export const SERVICE_KINDS = ["template", "git", "paste"] as const;
export type ServiceKind = (typeof SERVICE_KINDS)[number];

export const SERVICE_STATUSES = [
  // Created; waiting for required env values or the first deploy.
  "draft",
  "deploying",
  "running",
  "stopped",
  "failed",
] as const;
export type ServiceStatus = (typeof SERVICE_STATUSES)[number];

/** Stable `error` values on a failed service. */
export const SERVICE_ERROR_CODES = [
  "runtime_missing",
  "clone_failed",
  "install_failed",
  "start_failed",
  "timeout",
  "machine_not_running",
  "unknown",
] as const;
export type ServiceErrorCode = (typeof SERVICE_ERROR_CODES)[number];

/** systemd unit and guest user are `hh-<name>`. */
export const SERVICE_NAME_PATTERN = /^[a-z][a-z0-9-]{0,30}[a-z0-9]$/;
export const SERVICE_ENV_KEY_PATTERN = /^[A-Z][A-Z0-9_]{0,63}$/;
/** Relative file path inside the service directory; no `..`, no leading `/`. */
export const SERVICE_FILE_PATH_PATTERN =
  /^(?!.*(?:^|\/)\.\.?(?:\/|$))[A-Za-z0-9._-]+(?:\/[A-Za-z0-9._-]+)*$/;
export const SERVICE_REF_PATTERN = /^[A-Za-z0-9._/-]{1,100}$/;
/** Public https repositories on these hosts only. */
export const SERVICE_REPO_HOSTS = [
  "github.com",
  "gitlab.com",
  "codeberg.org",
] as const;

export const SERVICES_PER_SERVER_MAX = 5;
export const SERVICE_ENV_KEYS_MAX = 20;
export const SERVICE_ENV_VALUE_MAX = 4096;
export const SERVICE_COMMAND_MAX = 500;
export const SERVICE_FILES_MAX = 10;
export const SERVICE_PASTE_MAX_BYTES = 64 * 1024;
export const SERVICE_LOG_LINES = 200;
/** Wall clock for one deploy (clone, install, start). */
export const SERVICE_DEPLOY_TIMEOUT_MS = 10 * 60_000;
/** Custom domains one user may hold across all their services. */
export const SERVICE_DOMAINS_PER_USER_MAX = 10;
/**
 * Ownership proof for a custom domain: a TXT record at
 * `<SERVICE_DOMAIN_VERIFY_LABEL>.<hostname>` whose value is
 * `<SERVICE_DOMAIN_VERIFY_PREFIX><token>`.
 */
export const SERVICE_DOMAIN_VERIFY_LABEL = "_homehost";
export const SERVICE_DOMAIN_VERIFY_PREFIX = "homehost-verify=";

/** Shown when pasted code or a command contains something token-shaped. */
export const SERVICE_SECRET_COPY =
  "That looks like a token or password. Keep it out of the code: add it as an environment variable instead.";

export interface ServiceEnvKey {
  key: string;
  /** Masked input, never read back. Non-secret values are also write-only. */
  secret: boolean;
  required: boolean;
  description: string;
}

export interface ServiceFile {
  path: string;
  content: string;
}

export interface ServiceTemplate {
  label: string;
  description: string;
  runtime: ServiceRuntime;
  files: readonly ServiceFile[];
  /** Null = the runtime default (see docs/services.md). */
  install: string | null;
  start: string;
  env: readonly ServiceEnvKey[];
}

export const SERVICE_TEMPLATE_IDS = [
  "discord_js_starter",
  "discord_py_starter",
  "telegram_py_starter",
] as const;
export type ServiceTemplateId = (typeof SERVICE_TEMPLATE_IDS)[number];

const DISCORD_TOKEN: ServiceEnvKey = {
  key: "DISCORD_TOKEN",
  secret: true,
  required: true,
  description: "Bot token from the Discord Developer Portal (Bot > Reset Token)",
};

/** Starter bots the user can deploy and then grow. */
export const SERVICE_TEMPLATES: Record<ServiceTemplateId, ServiceTemplate> = {
  discord_js_starter: {
    label: "Discord bot (JavaScript)",
    description:
      "A discord.js bot with a /ping slash command, ready to extend",
    runtime: "node",
    files: [
      {
        path: "package.json",
        content: `{
  "name": "discord-bot",
  "private": true,
  "type": "module",
  "scripts": { "start": "node index.js" },
  "dependencies": { "discord.js": "^14.16.3" }
}
`,
      },
      {
        path: "index.js",
        content: `import { Client, Events, GatewayIntentBits } from "discord.js";

const client = new Client({ intents: [GatewayIntentBits.Guilds] });

client.once(Events.ClientReady, async (ready) => {
  await ready.application.commands.set([
    { name: "ping", description: "Check that the bot is online" },
  ]);
  console.log(\`Logged in as \${ready.user.tag}\`);
});

client.on(Events.InteractionCreate, async (interaction) => {
  if (!interaction.isChatInputCommand()) return;
  if (interaction.commandName === "ping") await interaction.reply("Pong!");
});

client.login(process.env.DISCORD_TOKEN);
`,
      },
    ],
    install: null,
    start: "npm start",
    env: [DISCORD_TOKEN],
  },
  discord_py_starter: {
    label: "Discord bot (Python)",
    description: "A discord.py bot with a /ping slash command, ready to extend",
    runtime: "python",
    files: [
      { path: "requirements.txt", content: "discord.py>=2.4,<3\n" },
      {
        path: "bot.py",
        content: `import os

import discord
from discord import app_commands

client = discord.Client(intents=discord.Intents.default())
tree = app_commands.CommandTree(client)


@tree.command(name="ping", description="Check that the bot is online")
async def ping(interaction: discord.Interaction) -> None:
    await interaction.response.send_message("Pong!")


@client.event
async def on_ready() -> None:
    await tree.sync()
    print(f"Logged in as {client.user}", flush=True)


client.run(os.environ["DISCORD_TOKEN"])
`,
      },
    ],
    install: null,
    start: "python bot.py",
    env: [DISCORD_TOKEN],
  },
  telegram_py_starter: {
    label: "Telegram bot (Python)",
    description:
      "A python-telegram-bot bot that answers /start and echoes messages",
    runtime: "python",
    files: [
      { path: "requirements.txt", content: "python-telegram-bot>=21,<23\n" },
      {
        path: "bot.py",
        content: `import os

from telegram import Update
from telegram.ext import (
    Application,
    CommandHandler,
    ContextTypes,
    MessageHandler,
    filters,
)


async def start(update: Update, context: ContextTypes.DEFAULT_TYPE) -> None:
    await update.message.reply_text("Hi! I'm running on homehost.")


async def echo(update: Update, context: ContextTypes.DEFAULT_TYPE) -> None:
    await update.message.reply_text(update.message.text)


app = Application.builder().token(os.environ["TELEGRAM_BOT_TOKEN"]).build()
app.add_handler(CommandHandler("start", start))
app.add_handler(MessageHandler(filters.TEXT & ~filters.COMMAND, echo))
print("Bot started", flush=True)
app.run_polling()
`,
      },
    ],
    install: null,
    start: "python bot.py",
    env: [
      {
        key: "TELEGRAM_BOT_TOKEN",
        secret: true,
        required: true,
        description: "Token BotFather gave you for this bot",
      },
    ],
  },
};

const ServiceName = z
  .string()
  .regex(SERVICE_NAME_PATTERN, "2-32 lowercase letters, digits and dashes");

const Command = z
  .string()
  .trim()
  .min(1)
  .max(SERVICE_COMMAND_MAX)
  .refine((s) => !/[\r\n\0]/.test(s), "one line only")
  .refine((s) => !containsSecret(s), SERVICE_SECRET_COPY);

/**
 * The port a web app listens on. The panel sets `PORT` to it and the edge
 * proxies the service's web address to it. Bots have none.
 */
const Port = z.number().int().min(1).max(65535);
export const ServiceEnvKeySchema = z
  .object({
    key: z.string().regex(SERVICE_ENV_KEY_PATTERN, "UPPER_SNAKE_CASE"),
    secret: z.boolean(),
    required: z.boolean(),
    description: z.string().trim().max(200),
  })
  .strict();

const EnvKeys = z
  .array(ServiceEnvKeySchema)
  .max(SERVICE_ENV_KEYS_MAX)
  .refine(
    (keys) => new Set(keys.map((k) => k.key)).size === keys.length,
    "duplicate env key",
  );

const RepoUrl = z
  .string()
  .max(300)
  .refine((raw) => {
    let url: URL;
    try {
      url = new URL(raw);
    } catch {
      return false;
    }
    return (
      url.protocol === "https:" &&
      url.username === "" &&
      url.password === "" &&
      url.port === "" &&
      url.search === "" &&
      url.hash === "" &&
      (SERVICE_REPO_HOSTS as readonly string[]).includes(url.hostname) &&
      /^\/[A-Za-z0-9._-]+\/[A-Za-z0-9._-]+(?:\.git)?\/?$/.test(url.pathname)
    );
  }, "a public https repository URL on GitHub, GitLab or Codeberg");

const Files = z
  .array(
    z
      .object({
        path: z.string().max(200).regex(SERVICE_FILE_PATH_PATTERN, "invalid path"),
        content: z.string(),
      })
      .strict(),
  )
  .min(1)
  .max(SERVICE_FILES_MAX)
  .refine(
    (files) => new Set(files.map((f) => f.path)).size === files.length,
    "duplicate file path",
  )
  .refine(
    (files) =>
      files.reduce((n, f) => n + new TextEncoder().encode(f.content).length, 0) <=
      SERVICE_PASTE_MAX_BYTES,
    "pasted files are limited to 64 KB in total",
  )
  .refine(
    (files) => !files.some((f) => containsSecret(f.content)),
    SERVICE_SECRET_COPY,
  );

/**
 * POST /api/requests/:id/services. A template carries its own runtime,
 * files, commands and env keys; git and paste spell them out. `install`
 * omitted = the runtime default.
 */
export const CreateServiceBody = z.discriminatedUnion("kind", [
  z
    .object({
      kind: z.literal("template"),
      name: ServiceName,
      templateId: z.enum(SERVICE_TEMPLATE_IDS),
      proposalMessageId: z.string().uuid().optional(),
    })
    .strict(),
  z
    .object({
      kind: z.literal("git"),
      name: ServiceName,
      runtime: z.enum(SERVICE_RUNTIMES),
      repoUrl: RepoUrl,
      repoRef: z.string().regex(SERVICE_REF_PATTERN).optional(),
      install: Command.optional(),
      start: Command,
      env: EnvKeys,
      port: Port.optional(),
      proposalMessageId: z.string().uuid().optional(),
    })
    .strict(),
  z
    .object({
      kind: z.literal("paste"),
      name: ServiceName,
      runtime: z.enum(SERVICE_RUNTIMES),
      files: Files,
      install: Command.optional(),
      start: Command,
      env: EnvKeys,
      port: Port.optional(),
      proposalMessageId: z.string().uuid().optional(),
    })
    .strict(),
]);
export type CreateServiceInput = z.infer<typeof CreateServiceBody>;
/** A service spec as the agent proposes it (no proposal id yet). */
export type ServiceSpec =
  | Omit<Extract<CreateServiceInput, { kind: "template" }>, "proposalMessageId">
  | Omit<Extract<CreateServiceInput, { kind: "git" }>, "proposalMessageId">
  | Omit<Extract<CreateServiceInput, { kind: "paste" }>, "proposalMessageId">;

/**
 * PUT /api/services/:id/env. Values are delivered to the box and never
 * stored; an empty string clears a value.
 */
export const SetServiceEnvBody = z
  .object({
    values: z
      .record(
        z.string().regex(SERVICE_ENV_KEY_PATTERN),
        z
          .string()
          .max(SERVICE_ENV_VALUE_MAX)
          .refine((v) => !/[\r\n\0]/.test(v), "one line only"),
      )
      .refine((v) => Object.keys(v).length > 0, "no values")
      .refine(
        (v) => Object.keys(v).length <= SERVICE_ENV_KEYS_MAX,
        "too many values",
      ),
  })
  .strict();
export type SetServiceEnvInput = z.infer<typeof SetServiceEnvBody>;

export const SERVICE_ACTIONS = ["deploy", "start", "stop", "restart"] as const;
export type ServiceAction = (typeof SERVICE_ACTIONS)[number];
export const ServiceActionBody = z
  .object({ action: z.enum(SERVICE_ACTIONS) })
  .strict();

/**
 * PUT /api/services/:id/port. null turns the web address off. A deployed
 * service gets the new PORT and restarts if it was running.
 */
export const SetServicePortBody = z.object({ port: Port.nullable() }).strict();
export type SetServicePortInput = z.infer<typeof SetServicePortBody>;

/**
 * A custom domain as the owner types it, normalized: lowercase ASCII
 * (internationalized names become punycode), no scheme, path, port or
 * trailing dot. Null when it is not a public DNS name.
 */
export function normalizeDomain(input: string): string | null {
  const typed = input
    .trim()
    .toLowerCase()
    .replace(/^https?:\/\//, "")
    .replace(/\/.*$/, "")
    .replace(/\.$/, "");
  // Ports, credentials, IP literals and escapes are not DNS names.
  if (typed.length === 0 || /[\s:@[\]\\?#%]/.test(typed)) return null;
  let host: string;
  try {
    // Lowercases and turns internationalized labels into punycode.
    host = new URL(`http://${typed}`).hostname;
  } catch {
    return null;
  }
  if (host.length > 253) return null;
  const labels = host.split(".");
  if (labels.length < 2) return null;
  if (!labels.every((l) => /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(l)))
    return null;
  // A numeric last label is an IPv4 address.
  const tld = labels[labels.length - 1]!;
  if (!/^(?:[a-z]{2,63}|xn--[a-z0-9-]{1,59})$/.test(tld)) return null;
  return host;
}

export const AddServiceDomainBody = z
  .object({
    hostname: z
      .string()
      .max(300)
      .transform((raw, ctx) => {
        const host = normalizeDomain(raw);
        if (host) return host;
        ctx.addIssue({
          code: z.ZodIssueCode.custom,
          message: "a domain name such as app.example.com",
        });
        return z.NEVER;
      }),
  })
  .strict();
export type AddServiceDomainInput = z.infer<typeof AddServiceDomainBody>;

export const SERVICE_DOMAIN_STATUSES = ["pending", "active"] as const;
export type ServiceDomainStatus = (typeof SERVICE_DOMAIN_STATUSES)[number];

/** A DNS record the owner creates at their own DNS provider. */
export interface ServiceDomainRecord {
  type: "CNAME" | "TXT";
  /** Fully qualified record name. */
  name: string;
  value: string;
}

export interface ServiceDomain {
  id: string;
  serviceId: string;
  hostname: string;
  /** `active` is routed with its own certificate; `pending` is not. */
  status: ServiceDomainStatus;
  /** CNAME to the service's web address and the ownership TXT. */
  records: ServiceDomainRecord[];
  verifiedAt: string | null;
  createdAt: string;
}

/**
 * What a check found. `routing` is `ok` when every A/AAAA answer for the
 * domain is an address of the edge, `elsewhere` when some answer is not
 * (another host, or a proxy such as Cloudflare's orange cloud).
 */
export interface ServiceDomainCheck {
  ownership: "ok" | "missing";
  routing: "ok" | "missing" | "elsewhere";
}

/** POST /api/services/:id/domains/:domainId/verify. */
export interface VerifyServiceDomainResponse {
  domain: ServiceDomain;
  check: ServiceDomainCheck;
}

export interface ManagedServiceEnvKey extends ServiceEnvKey {
  /** A value was delivered to the box. The value itself is never returned. */
  set: boolean;
}

export interface ManagedService {
  id: string;
  requestId: string;
  name: string;
  kind: ServiceKind;
  templateId: ServiceTemplateId | null;
  runtime: ServiceRuntime;
  repoUrl: string | null;
  repoRef: string | null;
  /** Paths of pasted or template files (contents are not returned). */
  files: string[];
  install: string | null;
  start: string;
  env: ManagedServiceEnvKey[];
  /** Required keys without a value; deploy is refused until empty. */
  missingEnv: string[];
  status: ServiceStatus;
  error: ServiceErrorCode | null;
  deployedAt: string | null;
  createdAt: string;
  updatedAt: string;
  /** The port the app listens on; null for a bot without a web address. */
  port: number | null;
  /** `https://<web hostname>` when the service has a port, else null. */
  url: string | null;
  domains: ServiceDomain[];
}

export interface ServiceListResponse {
  services: ManagedService[];
}

/** GET /api/services/:id/logs: the last SERVICE_LOG_LINES journal lines. */
export interface ServiceLogs {
  text: string;
  truncated: boolean;
}

/** `hh-<name>`: the systemd unit and the guest user that runs it. */
export function serviceUnitName(name: string): string {
  return `hh-${name}`;
}

/** Keys of a service's env spec that are required and not yet set. */
export function missingServiceEnv(
  env: readonly ServiceEnvKey[],
  set: readonly string[],
): string[] {
  return env.filter((k) => k.required && !set.includes(k.key)).map((k) => k.key);
}
