import { afterAll, beforeAll, describe, expect, test } from "bun:test";
import { createHash, randomBytes, randomUUID } from "node:crypto";
import { readdir, readFile } from "node:fs/promises";
import postgres from "postgres";
import { drizzle } from "drizzle-orm/postgres-js";
import type { FastifyInstance } from "fastify";
import type { AgentConversation, ManagedService } from "@homehost/shared";
import { buildApp } from "../src/app.js";
import * as schema from "../src/db/schema.js";
import type { Database } from "../src/db/client.js";
import { AGENT_MODEL, type AgentChatConfig } from "../src/domain/agent-chat.js";

type Tool = { name: string; args: unknown };
const completion = (tool?: Tool, text = "Done.") => ({
  status: 200,
  body: {
    id: randomUUID(),
    model: AGENT_MODEL,
    usage: { prompt_tokens: 100, completion_tokens: 20, cost: 0.0000012 },
    choices: [
      {
        finish_reason: tool ? "tool_calls" : "stop",
        message: tool
          ? {
              content: null,
              tool_calls: [
                {
                  id: randomUUID(),
                  type: "function",
                  function: {
                    name: tool.name,
                    arguments: JSON.stringify(tool.args),
                  },
                },
              ],
            }
          : { content: text },
      },
    ],
  },
});

const REPO = "https://github.com/acme/cool-bot";
const github: Record<string, string> = {
  "https://api.github.com/repos/acme/cool-bot": JSON.stringify({
    default_branch: "main",
    description: "A cool bot",
  }),
  "https://api.github.com/repos/acme/cool-bot/languages": JSON.stringify({
    JavaScript: 900,
  }),
  "https://api.github.com/repos/acme/cool-bot/contents/": JSON.stringify([
    { name: "package.json" },
    { name: "index.js" },
    { name: "Dockerfile" },
  ]),
  "https://raw.githubusercontent.com/acme/cool-bot/main/README.md":
    "# Cool bot\nRun it with npm start.",
  "https://raw.githubusercontent.com/acme/cool-bot/main/package.json":
    JSON.stringify({
      scripts: { start: "node index.js" },
      dependencies: { "discord.js": "^14" },
    }),
  "https://raw.githubusercontent.com/acme/cool-bot/main/.env.example":
    "DISCORD_TOKEN=abc123realvalue\nAPI_KEY=\n# note\nPORT=8080\n",
};

/** Provider replies come from a queue; GitHub answers from the fixture. */
function transport(replies: ReturnType<typeof completion>[]) {
  const calls: Record<string, unknown>[] = [];
  const githubUrls: string[] = [];
  const fetch = (async (url: unknown, init: RequestInit) => {
    const u = String(url);
    if (u.includes("github")) {
      githubUrls.push(u);
      const body = github[u];
      return body === undefined
        ? new Response("{}", { status: 404 })
        : new Response(body, { status: 200 });
    }
    calls.push(JSON.parse(String(init.body)));
    const reply = replies.shift();
    if (!reply) throw new Error("unexpected call");
    return new Response(JSON.stringify(reply.body), { status: reply.status });
  }) as typeof globalThis.fetch;
  return { fetch, calls, githubUrls };
}

const databaseUrl = process.env.TEST_DATABASE_URL;
describe.skipIf(!databaseUrl)("agent chat service and settings tools", () => {
  const namespace = `test_${randomUUID().replaceAll("-", "")}`;
  let admin: postgres.Sql;
  let client: postgres.Sql;
  let worker: postgres.Sql;
  let db: Database;
  const apps: FastifyInstance[] = [];
  let configOut = "";

  beforeAll(async () => {
    admin = postgres(databaseUrl!, { max: 1 });
    await admin.unsafe(`CREATE SCHEMA ${namespace}`);
    client = postgres(databaseUrl!, {
      connection: { search_path: namespace },
      max: 10,
    });
    const dir = new URL("../migrations/", import.meta.url);
    for (const file of (await readdir(dir))
      .filter((f) => f.endsWith(".sql"))
      .sort())
      await client.unsafe(await readFile(new URL(file, dir), "utf8"));
    db = drizzle(client, { schema });
    worker = postgres(databaseUrl!, {
      connection: { search_path: namespace },
      max: 2,
    });
    await worker.listen("machine_execs", async (id) => {
      const [row] = await worker<{ id: string; command: string | null }[]>`
        UPDATE machine_execs SET status = 'running', started_at = now()
        WHERE id = ${id} AND status = 'queued' RETURNING id, command`;
      if (!row) return;
      const out = row.command?.includes("'config-get'") ? configOut : "";
      await worker`UPDATE machine_execs SET status='done', exit_code=0,
        stdout=${Buffer.from(out)}, stderr=${Buffer.from("")},
        started_at=now(), finished_at=now(), input=NULL WHERE id=${row.id}`;
    });
  });
  afterAll(async () => {
    for (const app of apps) await app.close();
    await worker?.end();
    await client?.end();
    if (admin) {
      await admin.unsafe(`DROP SCHEMA IF EXISTS ${namespace} CASCADE`);
      await admin.end();
    }
  });

  async function identity() {
    const id = randomUUID();
    const token = randomBytes(32).toString("hex");
    await client`INSERT INTO users (id,name,role,tier,account_status) VALUES (${id}, 'Test member', 'member', 'nontechnical', 'approved')`;
    await client`INSERT INTO sessions (token_hash,user_id,expires_at) VALUES (${createHash("sha256").update(token).digest("hex")},${id},${new Date(Date.now() + 86400000).toISOString()})`;
    return { id, cookie: `hh_session=${token}` };
  }
  async function box(owner: string, recipe: string) {
    const short = randomUUID().replaceAll("-", "").slice(0, 8);
    const [row] = await client<{ id: string }[]>`
      INSERT INTO server_requests (owner_id, owner_name, name, plan_id, status, subdomain, cpu, memory_mb, disk_gb, instance_name, recipe_id, setup_status)
      VALUES (${owner}, 'x', ${`box-${short}`}, 'container-small', 'running', ${`b-${short}.test.example`}, 1, 512, 5, ${`req-${short}`}, ${recipe}, 'done')
      RETURNING id`;
    return row!.id;
  }
  function appFor(t: ReturnType<typeof transport>, sshGatewayHost?: string) {
    const config: AgentChatConfig = {
      apiKey: randomUUID(),
      dailyCap: 40,
      now: () => new Date(),
      fetch: t.fetch,
    };
    const app = buildApp({
      db,
      agentChat: config,
      concierge: null,
      sshGatewayHost: sshGatewayHost ?? null,
    });
    apps.push(app);
    return app;
  }
  /** Starts a conversation and runs one turn that ends after the tool call. */
  async function turn(
    app: FastifyInstance,
    cookie: string,
  ): Promise<AgentConversation> {
    const created = await app.inject({
      method: "POST",
      url: "/api/agent/conversations",
      headers: { cookie },
      payload: { text: "help me" },
    });
    const conversation = created.json<AgentConversation>();
    const res = await app.inject({
      method: "POST",
      url: `/api/agent/conversations/${conversation.id}/turns`,
      headers: { cookie },
      payload: {},
    });
    expect(res.statusCode).toBe(200);
    return res.json<AgentConversation>();
  }
  const toolMessage = (c: AgentConversation, name: string) =>
    c.messages.find((m) => m.toolName === name)!;

  test("inspect_repo reads GitHub only, bounded, with env keys but never values", async () => {
    const t = transport([
      completion({ name: "inspect_repo", args: { url: REPO } }),
      completion(),
    ]);
    const conversation = await turn(appFor(t), (await identity()).cookie);
    const result = toolMessage(conversation, "inspect_repo").toolResult as {
      ok: boolean;
      repo: Record<string, unknown>;
    };
    expect(result.ok).toBe(true);
    expect(result.repo).toMatchObject({
      defaultBranch: "main",
      languages: ["JavaScript"],
      hasDockerfile: true,
      envKeys: ["DISCORD_TOKEN", "API_KEY", "PORT"],
      packageJson: { scripts: { start: "node index.js" } },
    });
    expect(JSON.stringify(result)).not.toContain("abc123realvalue");
    expect(
      t.githubUrls.every(
        (u) =>
          u.startsWith("https://api.github.com/") ||
          u.startsWith("https://raw.githubusercontent.com/"),
      ),
    ).toBe(true);

    const other = transport([
      completion({
        name: "inspect_repo",
        args: { url: "https://evil.example/acme/cool-bot" },
      }),
      completion(),
    ]);
    const refused = await turn(appFor(other), (await identity()).cookie);
    expect(toolMessage(refused, "inspect_repo").toolResult?.ok).toBe(false);
    expect(other.githubUrls).toHaveLength(0);
  });

  test("propose_service validates, creates nothing, and the card's click is verified", async () => {
    const user = await identity();
    const node = await box(user.id, "node");
    const spec = {
      kind: "git",
      name: "cool-bot",
      runtime: "node",
      repoUrl: REPO,
      start: "npm start",
      env: [
        {
          key: "DISCORD_TOKEN",
          secret: true,
          required: true,
          description: "bot token",
        },
      ],
    };
    const t = transport([
      completion({ name: "propose_service", args: { requestId: node, spec } }),
      completion(),
    ]);
    const app = appFor(t);
    const conversation = await turn(app, user.cookie);
    const card = toolMessage(conversation, "propose_service");
    expect(card.toolResult?.serviceProposal).toEqual({
      requestId: node,
      spec,
    });
    expect((await client`SELECT count(*)::int AS n FROM services`)[0]!.n).toBe(0);
    // The id the model sees on the tool result is the card's message id.
    expect(
      JSON.stringify((t.calls[1]!.messages as unknown[]).at(-1)),
    ).toContain(card.id);

    const post = (body: unknown) =>
      app.inject({
        method: "POST",
        url: `/api/requests/${node}/services`,
        headers: { cookie: user.cookie },
        payload: body as Record<string, unknown>,
      });
    const changed = await post({
      ...spec,
      start: "node evil.js",
      proposalMessageId: card.id,
    });
    expect(changed.statusCode).toBe(400);
    expect(changed.json()).toMatchObject({ code: "proposal_mismatch" });
    const created = await post({ ...spec, proposalMessageId: card.id });
    expect(created.statusCode).toBe(201);
    expect(created.json<ManagedService>()).toMatchObject({
      name: "cool-bot",
      status: "draft",
      missingEnv: ["DISCORD_TOKEN"],
    });
    // Someone else's card id never verifies.
    const stranger = await identity();
    const theirs = await box(stranger.id, "node");
    const forged = await app.inject({
      method: "POST",
      url: `/api/requests/${theirs}/services`,
      headers: { cookie: stranger.cookie },
      payload: { ...spec, proposalMessageId: card.id },
    });
    expect(forged.json()).toMatchObject({ code: "proposal_mismatch" });
  });

  test("propose_service refuses a wrong runtime, secrets in the spec, and foreign boxes", async () => {
    const user = await identity();
    const py = await box(user.id, "python");
    const foreign = await box((await identity()).id, "node");
    const template = {
      kind: "template",
      name: "starter",
      templateId: "discord_js_starter",
    };
    const t = transport([
      completion({ name: "propose_service", args: { requestId: py, spec: template } }),
      completion({
        name: "propose_service",
        args: { requestId: foreign, spec: template },
      }),
      completion(),
    ]);
    const conversation = await turn(appFor(t), user.cookie);
    const results = conversation.messages
      .filter((m) => m.toolName === "propose_service")
      .map((m) => m.toolResult!);
    expect(results.map((r) => r.ok)).toEqual([false, false]);
    expect(results[0]!.message).toContain("node server");
  });

  test("server_status and list_my_servers carry services without values", async () => {
    const user = await identity();
    const node = await box(user.id, "node");
    await client`INSERT INTO services (request_id, user_id, name, kind, template_id, runtime, start_command, env_keys, env_set, status)
      VALUES (${node}, ${user.id}, 'bot', 'template', 'discord_js_starter', 'node', 'npm start',
        ${JSON.stringify([{ key: "DISCORD_TOKEN", secret: true, required: true, description: "t" }])}::jsonb, '{}', 'draft')`;
    const t = transport([
      completion({ name: "server_status", args: { requestId: node } }),
      completion({ name: "list_my_servers", args: {} }),
      completion(),
    ]);
    const conversation = await turn(appFor(t), user.cookie);
    const status = toolMessage(conversation, "server_status").toolResult as {
      server: { services: unknown[] };
    };
    expect(status.server.services).toEqual([
      expect.objectContaining({
        name: "bot",
        status: "draft",
        error: null,
        missingEnv: ["DISCORD_TOKEN"],
      }),
    ]);
    const list = toolMessage(conversation, "list_my_servers").toolResult as {
      servers: { services: unknown[] }[];
    };
    expect(list.servers[0]!.services).toHaveLength(1);
  });

  test("login commands use the SSH gateway only for enrolled boxes", async () => {
    const user = await identity();
    const enrolled = await box(user.id, "node");
    const pending = await box(user.id, "node");
    await client`UPDATE server_requests
      SET ssh_host_keys = ${`ssh-ed25519 ${randomBytes(32).toString("base64")}`},
          ssh_gateway_key = ${`SHA256:${randomBytes(32).toString("base64url")}`}
      WHERE id = ${enrolled}`;
    const t = transport([
      completion({ name: "list_my_servers", args: {} }),
      completion(),
    ]);
    const conversation = await turn(
      appFor(t, "ssh.test.example"),
      user.cookie,
    );
    const list = toolMessage(conversation, "list_my_servers").toolResult as {
      servers: { requestId: string; address: string; loginCommand: string }[];
    };
    const server = (id: string) =>
      list.servers.find((s) => s.requestId === id)!;
    // Test subdomains carry no 32-hex id, so the handle is the whole label.
    const label = (id: string) => server(id).address.split(".")[0];
    expect(server(enrolled).loginCommand).toBe(
      `ssh ${label(enrolled)}@ssh.test.example`,
    );
    expect(server(pending).loginCommand).toBe(
      `ssh root@${server(pending).address}`,
    );
  });

  test("read_game_config hides secrets; propose_config_change validates and never applies", async () => {
    const user = await identity();
    const valheim = await box(user.id, "valheim");
    configOut =
      'SERVER_NAME="Home"\nWORLD_NAME=Dedicated\nSERVER_PASSWORD="hunter22"\nSERVER_PUBLIC=false\n';
    const t = transport([
      completion({ name: "read_game_config", args: { requestId: valheim } }),
      completion({
        name: "propose_config_change",
        args: { requestId: valheim, values: { SERVER_PUBLIC: true } },
      }),
      completion({
        name: "propose_config_change",
        args: { requestId: valheim, values: { SERVER_PASSWORD: "newpass99" } },
      }),
      completion({
        name: "propose_config_change",
        args: { requestId: valheim, values: { WORLD_NAME: "bad name!" } },
      }),
      completion(),
    ]);
    const conversation = await turn(appFor(t), user.cookie);
    const read = toolMessage(conversation, "read_game_config").toolResult as {
      ok: boolean;
      settings: { key: string; value: unknown }[];
    };
    expect(read.ok).toBe(true);
    expect(read.settings.map((s) => s.key)).toEqual([
      "SERVER_NAME",
      "WORLD_NAME",
      "SERVER_PUBLIC",
    ]);
    expect(JSON.stringify(conversation)).not.toContain("hunter22");
    const proposals = conversation.messages.filter(
      (m) => m.toolName === "propose_config_change",
    );
    expect(proposals[0]!.toolResult?.configProposal).toEqual({
      requestId: valheim,
      values: { SERVER_PUBLIC: true },
    });
    expect(proposals[1]!.toolResult?.ok).toBe(false);
    expect(proposals[1]!.toolResult?.message).toContain("secret");
    expect(proposals[2]!.toolResult?.ok).toBe(false);
    expect(
      (await client`SELECT count(*)::int AS n FROM machine_execs WHERE path LIKE '%incoming'`)[0]!.n,
    ).toBe(0);

    const app = apps.at(-1)!;
    const apply = (values: unknown) =>
      app.inject({
        method: "PUT",
        url: `/api/requests/${valheim}/config`,
        headers: { cookie: user.cookie },
        payload: {
          values,
          proposalMessageId: proposals[0]!.id,
        } as Record<string, unknown>,
      });
    expect((await apply({ SERVER_PUBLIC: false })).json()).toMatchObject({
      code: "proposal_mismatch",
    });
    expect((await apply({ SERVER_PUBLIC: true })).statusCode).toBe(200);
  });
});
