import {
  afterAll,
  afterEach,
  beforeAll,
  describe,
  expect,
  test,
} from "bun:test";
import { randomUUID } from "node:crypto";
import { readdir, readFile } from "node:fs/promises";
import postgres from "postgres";
import { drizzle } from "drizzle-orm/postgres-js";
import type { FastifyInstance } from "fastify";
import { buildApp } from "../src/app.js";
import * as schema from "../src/db/schema.js";
import type {
  GameConfigResponse,
  ManagedService,
  ServiceListResponse,
  ServiceLogs,
} from "@homehost/shared";

interface Claimed {
  id: string;
  op: string;
  command: string | null;
  path: string | null;
  input: Buffer | null;
  file_mode: number | null;
  timeout_ms: number;
}

const databaseUrl = process.env.TEST_DATABASE_URL;
describe.skipIf(!databaseUrl)("managed services and game settings", () => {
  const namespace = `test_${randomUUID().replaceAll("-", "")}`;
  let admin: postgres.Sql;
  let client: postgres.Sql;
  let worker: postgres.Sql;
  let app: FastifyInstance;
  let bob: string;
  let alice: string;
  /** Everything the fake worker claimed, with the input it carried. */
  const seen: Claimed[] = [];
  /** Deploy rows are held so tests decide how they end. */
  const held: string[] = [];
  const heldWaiters: (() => void)[] = [];
  let answer: (row: Claimed) => { stdout?: string; exitCode?: number };
  /** Fake public DNS: `TYPE:name` -> answers. */
  const dns = new Map<string, string[]>();
  let dnsFail = false;

  const defaultAnswer = () => ({ stdout: "" });
  const finishRow = (
    id: string,
    o: { stdout?: string; exitCode?: number; timedOut?: boolean } = {},
  ) =>
    worker`UPDATE machine_execs SET status = 'done', exit_code = ${o.exitCode ?? 0},
      timed_out = ${o.timedOut ?? false},
      stdout = ${Buffer.from(o.stdout ?? "")}, stderr = ${Buffer.from("")},
      started_at = now(), finished_at = now(), input = NULL
      WHERE id = ${id}`.then(() => undefined);
  const noteHeld = (id: string) => {
    held.push(id);
    for (const resolve of heldWaiters.splice(0)) resolve();
  };
  const waitForHeld = async (count = 1) => {
    while (held.length < count) {
      const { promise, resolve } = Promise.withResolvers<void>();
      heldWaiters.push(resolve);
      await promise;
    }
    return held.at(-1)!;
  };

  beforeAll(async () => {
    admin = postgres(databaseUrl!, { max: 1 });
    await admin.unsafe(`CREATE SCHEMA ${namespace}`);
    client = postgres(databaseUrl!, {
      connection: { search_path: namespace },
      max: 8,
    });
    const dir = new URL("../migrations/", import.meta.url);
    for (const f of (await readdir(dir))
      .filter((f) => f.endsWith(".sql"))
      .sort())
      await client.unsafe(await readFile(new URL(f, dir), "utf8"));
    worker = postgres(databaseUrl!, {
      connection: { search_path: namespace },
      max: 2,
    });
    answer = defaultAnswer;
    await worker.listen("machine_execs", async (id) => {
      const [row] = await worker<Claimed[]>`
        UPDATE machine_execs SET status = 'running', started_at = now()
        WHERE id = ${id} AND status = 'queued'
        RETURNING id, op, command, path, input, file_mode, timeout_ms`;
      if (!row) return;
      seen.push(row);
      if (row.command?.includes("service-deploy")) {
        noteHeld(row.id);
        return;
      }
      await finishRow(row.id, answer(row));
    });
    app = buildApp({
      db: drizzle(client, { schema }),
      baseDomain: "test.example",
      dnsResolver: {
        lookup: async (name, type) => {
          if (dnsFail) throw new Error("resolver down");
          return dns.get(`${type}:${name}`) ?? [];
        },
      },
    });
    const login = async (personaId: string) => {
      const response = await app.inject({
        method: "POST",
        url: "/api/demo/session",
        payload: { personaId },
      });
      expect(response.statusCode).toBe(200);
      return String(response.headers["set-cookie"]).split(";")[0]!;
    };
    [bob, alice] = await Promise.all([login("bob"), login("alice")]);
  });

  afterEach(async () => {
    answer = defaultAnswer;
    seen.length = 0;
    held.length = 0;
    await client`UPDATE users SET account_status = 'approved' WHERE id = 'bob'`;
    dns.clear();
    dnsFail = false;
    await client`TRUNCATE service_domains, services, machine_execs, agent_messages, agent_conversations, provision_jobs, activity_events, server_requests`;
  });

  afterAll(async () => {
    if (app) await app.close();
    if (worker) await worker.end();
    if (client) await client.end();
    if (admin) {
      await admin.unsafe(`DROP SCHEMA IF EXISTS ${namespace} CASCADE`);
      await admin.end();
    }
  });

  async function machine(
    owner: string,
    recipe: string | null = "node",
    opts: { status?: string; setup?: string } = {},
  ) {
    const short = randomUUID().replaceAll("-", "").slice(0, 8);
    const [row] = await client<{ id: string }[]>`
      INSERT INTO server_requests
        (owner_id, owner_name, name, plan_id, status, subdomain, cpu, memory_mb,
         disk_gb, instance_name, recipe_id, setup_status)
      VALUES (${owner}, ${owner}, ${`box-${short}`}, 'container-small',
        ${opts.status ?? "running"}, ${`box-${short}.test.example`}, 1, 512, 5,
        ${`req-${short}`}, ${recipe}, ${opts.setup ?? (recipe ? "done" : "none")})
      RETURNING id`;
    return row!.id;
  }

  const call = (
    cookie: string,
    method: "GET" | "POST" | "PUT" | "DELETE",
    url: string,
    payload?: unknown,
  ) =>
    app.inject({
      method,
      url,
      headers: { cookie },
      ...(payload === undefined
        ? {}
        : { payload: payload as Record<string, unknown> }),
    });

  async function createTemplate(box: string, name = "mybot", cookie = bob) {
    const res = await call(cookie, "POST", `/api/requests/${box}/services`, {
      kind: "template",
      name,
      templateId: "discord_js_starter",
    });
    expect(res.statusCode).toBe(201);
    return res.json<ManagedService>();
  }

  const setEnv = (id: string, values: Record<string, string>) =>
    call(bob, "PUT", `/api/services/${id}/env`, { values });
  const action = (id: string, a: string) =>
    call(bob, "POST", `/api/services/${id}/actions`, { action: a });
  const read = async (box: string) =>
    (
      await call(bob, "GET", `/api/requests/${box}/services`)
    ).json<ServiceListResponse>().services[0]!;
  const deployRow = () =>
    seen.find((r) => r.command?.includes("service-deploy"))!;

  test("services are owner-only and foreign ids look like missing ones", async () => {
    const box = await machine("bob");
    const svc = await createTemplate(box);
    const paths: ["GET" | "POST" | "PUT" | "DELETE", string, unknown?][] = [
      ["GET", `/api/requests/${box}/services`],
      [
        "POST",
        `/api/requests/${box}/services`,
        { kind: "template", name: "other", templateId: "discord_js_starter" },
      ],
      ["PUT", `/api/services/${svc.id}/env`, { values: { A: "b" } }],
      ["POST", `/api/services/${svc.id}/actions`, { action: "stop" }],
      ["GET", `/api/services/${svc.id}/logs`],
      ["DELETE", `/api/services/${svc.id}`],
      ["GET", `/api/requests/${box}/config`],
      ["PUT", `/api/requests/${box}/config`, { values: { motd: "x" } }],
    ];
    for (const [method, url, body] of paths) {
      const res = await call(alice, method, url, body);
      expect(res.statusCode).toBe(404);
      expect(res.json()).toMatchObject({ code: "not_found" });
    }
    const unknown = await call(
      bob,
      "GET",
      `/api/services/${randomUUID()}/logs`,
    );
    expect(unknown.statusCode).toBe(404);
    expect(seen).toHaveLength(0);
    expect(
      (await call(bob, "GET", `/api/requests/${box}/services`)).statusCode,
    ).toBe(200);
    await client`UPDATE users SET account_status = 'pending' WHERE id = 'bob'`;
    const pending = await call(bob, "POST", `/api/requests/${box}/services`, {
      kind: "template",
      name: "late",
      templateId: "discord_js_starter",
    });
    expect(pending.statusCode).toBe(403);
    expect(pending.json()).toMatchObject({ code: "AccountPending" });
  });

  test("creating checks runtime, setup, name, limit and body", async () => {
    const node = await machine("bob", "node");
    const py = {
      kind: "template",
      name: "pybot",
      templateId: "discord_py_starter",
    };
    const mismatch = await call(
      bob,
      "POST",
      `/api/requests/${node}/services`,
      py,
    );
    expect(mismatch.statusCode).toBe(409);
    expect(mismatch.json()).toMatchObject({ code: "runtime_mismatch" });
    const plain = await machine("bob", null);
    expect(
      (await call(bob, "POST", `/api/requests/${plain}/services`, py)).json(),
    ).toMatchObject({ code: "runtime_mismatch" });
    const building = await machine("bob", "node", { setup: "running" });
    const early = await call(
      bob,
      "POST",
      `/api/requests/${building}/services`,
      {
        kind: "template",
        name: "early",
        templateId: "discord_js_starter",
      },
    );
    expect(early.statusCode).toBe(409);
    expect(early.json()).toMatchObject({ code: "setup_not_done" });

    const first = await createTemplate(node, "dup");
    expect(first.status).toBe("draft");
    expect(first.missingEnv).toEqual(["DISCORD_TOKEN"]);
    const dup = await call(bob, "POST", `/api/requests/${node}/services`, {
      kind: "template",
      name: "dup",
      templateId: "discord_js_starter",
    });
    expect(dup.statusCode).toBe(409);
    expect(dup.json()).toMatchObject({ code: "service_exists" });
    for (let i = 0; i < 4; i++) await createTemplate(node, `bot-${i}`);
    const sixth = await call(bob, "POST", `/api/requests/${node}/services`, {
      kind: "template",
      name: "sixth",
      templateId: "discord_js_starter",
    });
    expect(sixth.statusCode).toBe(409);
    expect(sixth.json()).toMatchObject({ code: "service_limit" });

    const bad = await call(bob, "POST", `/api/requests/${node}/services`, {
      kind: "git",
      name: "Bad Name",
      runtime: "node",
      repoUrl: "http://example.com/x/y",
      start: "node x.js",
      env: [],
    });
    expect(bad.statusCode).toBe(400);
    expect(bad.json()).toMatchObject({ code: "invalid" });
    const paste = await call(
      bob,
      "POST",
      `/api/requests/${building}/services`,
      {
        kind: "paste",
        name: "pasted",
        runtime: "node",
        files: [{ path: "../evil.js", content: "x" }],
        start: "node evil.js",
        env: [],
      },
    );
    expect(paste.statusCode).toBe(400);
    expect(
      (
        await call(bob, "POST", `/api/requests/${node}/services`, {
          kind: "template",
          name: "forged",
          templateId: "discord_js_starter",
          proposalMessageId: randomUUID(),
        })
      ).json(),
    ).toMatchObject({ code: "proposal_mismatch" });
  });

  test("env values reach the box only as a write_file input and are never stored", async () => {
    const box = await machine("bob");
    const svc = await createTemplate(box);
    const secret = 'sk-live "quoted" back\\slash 0123456789abcdef';
    const res = await setEnv(svc.id, { DISCORD_TOKEN: secret });
    expect(res.statusCode).toBe(200);
    const body = res.json<ManagedService>();
    expect(body.missingEnv).toEqual([]);
    expect(body.env.find((k) => k.key === "DISCORD_TOKEN")?.set).toBe(true);
    expect(res.body).not.toContain("0123456789abcdef");

    const writes = seen.filter((r) => r.path?.endsWith("/env.incoming"));
    expect(writes).toHaveLength(1);
    expect(writes[0]!.input!.toString("utf8")).toBe(
      'DISCORD_TOKEN="sk-live \\"quoted\\" back\\\\slash 0123456789abcdef"\n',
    );
    expect(writes[0]!.file_mode).toBe(0o600);
    for (const r of seen)
      expect(r.command ?? "").not.toContain("0123456789abcdef");
    expect(seen.some((r) => r.command?.includes("'service-env' 'mybot'"))).toBe(
      true,
    );

    // After the rows finished, nothing in the database holds the value.
    for (const table of [
      "machine_execs",
      "services",
      "agent_messages",
      "activity_events",
      "server_requests",
    ]) {
      const rows = await client.unsafe(
        `SELECT row_to_json(t)::text AS j FROM ${table} t`,
      );
      for (const r of rows) {
        expect(String(r.j)).not.toContain("0123456789abcdef");
        expect(String(r.j)).not.toContain("quoted");
      }
    }
    const [stored] = await client<
      { env_set: string[] }[]
    >`SELECT env_set FROM services`;
    expect(stored!.env_set).toEqual(["DISCORD_TOKEN"]);
    expect(
      (
        await client`SELECT count(*)::int AS n FROM machine_execs WHERE input IS NOT NULL`
      )[0]!.n,
    ).toBe(0);

    // An empty value clears the key again.
    const cleared = await setEnv(svc.id, { DISCORD_TOKEN: "" });
    expect(cleared.json<ManagedService>().missingEnv).toEqual([
      "DISCORD_TOKEN",
    ]);
    // Undeclared keys are accepted, masked like secrets.
    const extra = (
      await setEnv(svc.id, { EXTRA_KEY: "v" })
    ).json<ManagedService>();
    expect(extra.env.find((k) => k.key === "EXTRA_KEY")).toMatchObject({
      secret: true,
      set: true,
    });
    const stopped = await machine("bob", "node", { status: "stopped" });
    const idle = await createTemplate(stopped, "idle");
    const refused = await setEnv(idle.id, { A: "b" });
    expect(refused.statusCode).toBe(409);
    expect(refused.json()).toMatchObject({ code: "machine_not_running" });
  });

  test("deploy is async, ships a bundle and reconciles every outcome", async () => {
    const box = await machine("bob");
    const svc = await createTemplate(box);
    const early = await action(svc.id, "deploy");
    expect(early.statusCode).toBe(409);
    expect(early.json()).toMatchObject({ code: "env_missing" });
    expect((await action(svc.id, "start")).json()).toMatchObject({
      code: "not_deployed",
    });
    await setEnv(svc.id, { DISCORD_TOKEN: "x" });

    const started = await action(svc.id, "deploy");
    expect(started.statusCode).toBe(200);
    expect(started.json<ManagedService>().status).toBe("deploying");
    expect((await action(svc.id, "deploy")).json()).toMatchObject({
      code: "busy",
    });
    expect((await setEnv(svc.id, { A: "b" })).json()).toMatchObject({
      code: "busy",
    });
    expect(
      (await call(bob, "DELETE", `/api/services/${svc.id}`)).json(),
    ).toMatchObject({
      code: "busy",
    });

    await waitForHeld();
    const bundle = seen.find((r) => r.path?.endsWith("/bundle.incoming"))!;
    expect(bundle.path).toBe("/etc/homehost/services/mybot/bundle.incoming");
    expect(bundle.input).not.toBeNull();
    expect(
      seen.some(
        (r) => r.path === "/usr/local/lib/homehost/hh" && r.file_mode === 0o755,
      ),
    ).toBe(true);
    const row = deployRow();
    expect(row.command).toBe(
      "/usr/local/lib/homehost/hh 'service-deploy' 'mybot'",
    );
    expect(row.timeout_ms).toBe(600_000);
    expect((await read(box)).status).toBe("deploying");

    const outcomes: [Parameters<typeof finishRow>[1], string, string | null][] =
      [
        [{ exitCode: 0 }, "running", null],
        [{ exitCode: 20 }, "failed", "runtime_missing"],
        [{ exitCode: 21 }, "failed", "clone_failed"],
        [{ exitCode: 22 }, "failed", "install_failed"],
        [{ exitCode: 23 }, "failed", "start_failed"],
        [{ exitCode: 143, timedOut: true }, "failed", "timeout"],
        [{ exitCode: 5 }, "failed", "unknown"],
      ];
    let first = true;
    for (const [outcome, status, error] of outcomes) {
      if (!first) {
        held.length = 0;
        expect((await action(svc.id, "deploy")).statusCode).toBe(200);
      }
      first = false;
      await finishRow(await waitForHeld(), outcome);
      const now = await read(box);
      expect(now.status).toBe(status as ManagedService["status"]);
      expect(now.error).toBe(error as ManagedService["error"]);
      expect(now.deployedAt !== null).toBe(
        status === "running" || now.deployedAt !== null,
      );
    }

    // Worker-side failure, purged row and a row nobody picked up in time.
    held.length = 0;
    await action(svc.id, "deploy");
    await worker`UPDATE machine_execs SET status='failed', error='machine_not_running', finished_at=now() WHERE id=${await waitForHeld()}`;
    expect((await read(box)).error).toBe("machine_not_running");

    held.length = 0;
    await action(svc.id, "deploy");
    await client`DELETE FROM machine_execs WHERE id = ${await waitForHeld()}`;
    expect((await read(box)).error).toBe("unknown");

    held.length = 0;
    await action(svc.id, "deploy");
    const stale = await waitForHeld();
    await client`UPDATE machine_execs SET status='queued', started_at=NULL, created_at = now() - interval '11 minutes' WHERE id=${stale}`;
    const timedOut = await read(box);
    expect(timedOut).toMatchObject({ status: "failed", error: "timeout" });
    const [expired] = await client<{ status: string; error: string }[]>`
      SELECT status, error FROM machine_execs WHERE id=${stale}`;
    expect(expired).toEqual({ status: "failed", error: "expired" });
  });

  test("start, stop, restart, logs and delete run on the box", async () => {
    const box = await machine("bob");
    const svc = await createTemplate(box);
    await setEnv(svc.id, { DISCORD_TOKEN: "x" });
    await action(svc.id, "deploy");
    await finishRow(await waitForHeld(), { exitCode: 0 });
    expect((await read(box)).status).toBe("running");

    expect((await action(svc.id, "stop")).json<ManagedService>().status).toBe(
      "stopped",
    );
    expect(
      seen.some((r) => r.command?.includes("'service-ctl' 'mybot' 'stop'")),
    ).toBe(true);
    expect((await action(svc.id, "start")).json<ManagedService>().status).toBe(
      "running",
    );
    answer = (r) =>
      r.command?.includes("'service-ctl'") ? { exitCode: 23 } : {};
    const failed = (await action(svc.id, "restart")).json<ManagedService>();
    expect(failed).toMatchObject({ status: "failed", error: "start_failed" });

    answer = (r) =>
      r.command?.includes("'service-logs'")
        ? { stdout: "line one\nline two\n" }
        : {};
    const logs = await call(bob, "GET", `/api/services/${svc.id}/logs`);
    expect(logs.json<ServiceLogs>()).toEqual({
      text: "line one\nline two\n",
      truncated: false,
    });
    expect(
      seen.some((r) => r.command?.endsWith("'service-logs' 'mybot' '200'")),
    ).toBe(true);

    seen.length = 0;
    answer = defaultAnswer;
    const del = await call(bob, "DELETE", `/api/services/${svc.id}`);
    expect(del.statusCode).toBe(204);
    expect(
      seen.some((r) => r.command?.includes("'service-remove' 'mybot'")),
    ).toBe(true);
    expect((await client`SELECT count(*)::int AS n FROM services`)[0]!.n).toBe(
      0,
    );

    const stopped = await machine("bob", "node", { status: "stopped" });
    const idle = await createTemplate(stopped, "idle");
    seen.length = 0;
    expect(
      (await call(bob, "DELETE", `/api/services/${idle.id}`)).statusCode,
    ).toBe(204);
    expect(seen).toHaveLength(0);
  });

  test("panel operations are capped per user and don't use token slots", async () => {
    const box = await machine("bob");
    const svc = await createTemplate(box);
    for (let i = 0; i < 4; i++)
      await client`INSERT INTO machine_execs (request_id, user_id, op, command, max_bytes, timeout_ms, status)
        VALUES (${box}, 'bob', 'command', 'sleep 1', 1000, 60000, 'running')`;
    const busy = await call(bob, "GET", `/api/services/${svc.id}/logs`);
    expect(busy.statusCode).toBe(429);
    expect(busy.json()).toMatchObject({ code: "ops_busy" });
    const aliceBox = await machine("alice");
    const aliceSvc = await createTemplate(aliceBox, "abot", alice);
    expect(
      (await call(alice, "GET", `/api/services/${aliceSvc.id}/logs`))
        .statusCode,
    ).toBe(200);
    expect(
      (
        await client`SELECT count(*)::int AS n FROM machine_execs WHERE token_id IS NULL AND user_id='bob'`
      )[0]!.n,
    ).toBe(4);
  });

  describe("web addresses", () => {
    async function createWeb(
      box: string,
      name = "webapp",
      cookie = bob,
      port = 8080,
    ) {
      const res = await call(cookie, "POST", `/api/requests/${box}/services`, {
        kind: "paste",
        name,
        runtime: "node",
        files: [{ path: "index.js", content: "console.log(1)" }],
        start: "node index.js",
        env: [],
        port,
      });
      expect(res.statusCode).toBe(201);
      return res.json<ManagedService>();
    }
    const hostnameOf = async (id: string) =>
      (
        await client<
          { hostname: string }[]
        >`SELECT hostname FROM services WHERE id = ${id}`
      )[0]!.hostname;
    const addDomain = (id: string, hostname: string, cookie = bob) =>
      call(cookie, "POST", `/api/services/${id}/domains`, { hostname });
    const verify = (id: string, domainId: string, cookie = bob) =>
      call(cookie, "POST", `/api/services/${id}/domains/${domainId}/verify`);
    const EDGE_V4 = "192.0.2.10";
    const EDGE_V6 = "2001:db8::10";
    const setupEdge = async (svcId: string) => {
      const host = await hostnameOf(svcId);
      dns.set(`A:${host}`, [EDGE_V4]);
      dns.set(`AAAA:${host}`, [EDGE_V6]);
    };
    const proveOwnership = (domain: {
      hostname: string;
      records: { type: string; value: string }[];
    }) =>
      dns.set(`TXT:_homehost.${domain.hostname}`, [
        domain.records.find((r) => r.type === "TXT")!.value,
      ]);

    test("a port gives the service a url under the box's base domain", async () => {
      const box = await machine("bob");
      const web = await createWeb(box);
      const host = await hostnameOf(web.id);
      expect(host).toBe(
        `webapp-${web.id.replaceAll("-", "").slice(0, 8)}.test.example`,
      );
      expect(web.port).toBe(8080);
      expect(web.url).toBe(`https://${host}`);
      expect(web.domains).toEqual([]);
      const bot = await createTemplate(box);
      expect(bot.port).toBeNull();
      expect(bot.url).toBeNull();
      const bad = await call(bob, "PUT", `/api/services/${bot.id}/port`, {
        port: 70000,
      });
      expect(bad.statusCode).toBe(400);
      expect(
        (await call(bob, "PUT", "/api/services/not-a-uuid/port", { port: 80 }))
          .statusCode,
      ).toBe(404);
    });

    test("a deployed service gets the port on the box; a never-deployed one only stores it", async () => {
      const box = await machine("bob");
      const draft = await createTemplate(box, "draft");
      const stored = await call(bob, "PUT", `/api/services/${draft.id}/port`, {
        port: 3000,
      });
      expect(stored.statusCode).toBe(200);
      expect(stored.json<ManagedService>()).toMatchObject({ port: 3000 });
      expect(seen).toHaveLength(0);

      const svc = await createTemplate(box);
      await setEnv(svc.id, { DISCORD_TOKEN: "x" });
      await action(svc.id, "deploy");
      expect(
        (
          await call(bob, "PUT", `/api/services/${svc.id}/port`, { port: 3000 })
        ).json(),
      ).toMatchObject({
        code: "busy",
      });
      await finishRow(await waitForHeld(), { exitCode: 0 });
      const settled = (
        await call(bob, "GET", `/api/requests/${box}/services`)
      ).json<ServiceListResponse>();
      expect(settled.services.find((s) => s.id === svc.id)!.status).toBe(
        "running",
      );

      seen.length = 0;
      const res = await call(bob, "PUT", `/api/services/${svc.id}/port`, {
        port: 3000,
      });
      expect(res.statusCode).toBe(200);
      expect(res.json<ManagedService>()).toMatchObject({ port: 3000 });
      const bundle = seen.find((r) => r.path?.endsWith("/bundle.incoming"))!;
      expect(bundle.input!.toString("utf8")).toBe(
        `S port ${Buffer.from("3000").toString("base64")}\n`,
      );
      expect(bundle.file_mode).toBe(0o600);
      expect(
        seen.some((r) => r.command?.endsWith("'service-port' 'mybot'")),
      ).toBe(true);

      seen.length = 0;
      const cleared = await call(bob, "PUT", `/api/services/${svc.id}/port`, {
        port: null,
      });
      expect(cleared.json<ManagedService>()).toMatchObject({
        port: null,
        url: null,
      });
      expect(
        seen
          .find((r) => r.path?.endsWith("/bundle.incoming"))!
          .input!.toString("utf8"),
      ).toBe("S port \n");

      await client`UPDATE server_requests SET status = 'stopped'`;
      const off = await call(bob, "PUT", `/api/services/${svc.id}/port`, {
        port: 3000,
      });
      expect(off.statusCode).toBe(409);
      expect(off.json()).toMatchObject({ code: "machine_not_running" });
      expect(
        (await call(alice, "PUT", `/api/services/${svc.id}/port`, { port: 1 }))
          .statusCode,
      ).toBe(404);
    });

    test("adding a domain validates the name, the port and the limits", async () => {
      const box = await machine("bob");
      const web = await createWeb(box);
      const bot = await createTemplate(box);
      for (const hostname of [
        "not a host",
        "localhost",
        "test.example",
        "x.test.example",
      ]) {
        const res = await addDomain(web.id, hostname);
        expect(res.statusCode).toBe(400);
        expect(res.json()).toMatchObject({ code: "invalid" });
      }
      const noPort = await addDomain(bot.id, "bot.example.org");
      expect(noPort.statusCode).toBe(409);
      expect(noPort.json()).toMatchObject({ code: "no_port" });

      const added = await addDomain(web.id, "WWW.Example.org");
      expect(added.statusCode).toBe(201);
      const domain = added.json<{
        hostname: string;
        status: string;
        verifiedAt: string | null;
        records: { type: string; name: string; value: string }[];
      }>();
      expect(domain).toMatchObject({
        hostname: "www.example.org",
        status: "pending",
        verifiedAt: null,
      });
      expect(domain.records[0]).toEqual({
        type: "CNAME",
        name: "www.example.org",
        value: await hostnameOf(web.id),
      });
      expect(domain.records[1]).toMatchObject({
        type: "TXT",
        name: "_homehost.www.example.org",
      });
      expect(domain.records[1]!.value).toMatch(
        /^homehost-verify=[0-9a-f]{32}$/,
      );
      expect((await read(box)).domains.map((d) => d.hostname)).toEqual([
        "www.example.org",
      ]);

      const dup = await addDomain(web.id, "www.example.org");
      expect(dup.statusCode).toBe(409);
      expect(dup.json()).toMatchObject({ code: "domain_exists" });
      for (let i = 1; i < 10; i++)
        expect(
          (await addDomain(web.id, `site${i}.example.org`)).statusCode,
        ).toBe(201);
      const over = await addDomain(web.id, "one-too-many.example.org");
      expect(over.statusCode).toBe(409);
      expect(over.json()).toMatchObject({ code: "domain_limit" });
      expect(
        (await addDomain(web.id, "www.example.org", alice)).statusCode,
      ).toBe(404);
    });

    test("verify reports what is missing and only activates when ownership and routing pass", async () => {
      const box = await machine("bob");
      const web = await createWeb(box);
      await setupEdge(web.id);
      const domain = (await addDomain(web.id, "app.example.org")).json<
        Parameters<typeof proveOwnership>[0] & { id: string }
      >();

      const missing = await verify(web.id, domain.id);
      expect(missing.statusCode).toBe(200);
      expect(missing.json()).toMatchObject({
        domain: { status: "pending" },
        check: { ownership: "missing", routing: "missing" },
      });

      proveOwnership(domain);
      dns.set("A:app.example.org", ["198.51.100.7"]);
      const elsewhere = await verify(web.id, domain.id);
      expect(elsewhere.json()).toMatchObject({
        domain: { status: "pending" },
        check: { ownership: "ok", routing: "elsewhere" },
      });

      dns.delete("A:app.example.org");
      dns.set("A:app.example.org", [EDGE_V4]);
      dns.set("AAAA:app.example.org", ["2001:0db8:0:0:0:0:0:10"]);
      const ok = await verify(web.id, domain.id);
      expect(ok.json()).toMatchObject({
        domain: { status: "active" },
        check: { ownership: "ok", routing: "ok" },
      });
      expect(ok.json().domain.verifiedAt).not.toBeNull();

      // A later failed check leaves the active claim alone.
      dns.delete("TXT:_homehost.app.example.org");
      const failed = await verify(web.id, domain.id);
      expect(failed.json()).toMatchObject({
        domain: { status: "active" },
        check: { ownership: "missing" },
      });
      expect((await verify(web.id, randomUUID())).statusCode).toBe(404);
    });

    test("a second owner proving the same hostname takes the active claim", async () => {
      const bobBox = await machine("bob");
      const aliceBox = await machine("alice");
      const bobWeb = await createWeb(bobBox);
      const aliceWeb = await createWeb(aliceBox, "aliceapp", alice);
      await setupEdge(bobWeb.id);
      await setupEdge(aliceWeb.id);
      const mine = (await addDomain(bobWeb.id, "shared.example.org")).json<
        Parameters<typeof proveOwnership>[0] & { id: string }
      >();
      const theirs = (
        await addDomain(aliceWeb.id, "shared.example.org", alice)
      ).json<Parameters<typeof proveOwnership>[0] & { id: string }>();
      dns.set("A:shared.example.org", [EDGE_V4]);
      dns.set("AAAA:shared.example.org", [EDGE_V6]);

      proveOwnership(mine);
      expect((await verify(bobWeb.id, mine.id)).json()).toMatchObject({
        domain: { status: "active" },
      });
      proveOwnership(theirs);
      expect(
        (await verify(aliceWeb.id, theirs.id, alice)).json(),
      ).toMatchObject({
        domain: { status: "active" },
      });
      const rows = await client<
        { user_id: string; status: string; verified_at: Date | null }[]
      >`
        SELECT user_id, status, verified_at FROM service_domains ORDER BY user_id`;
      expect(
        rows.map((r) => [r.user_id, r.status, r.verified_at !== null]),
      ).toEqual([
        ["alice", "active", true],
        ["bob", "pending", false],
      ]);
      expect((await read(bobBox)).domains[0]).toMatchObject({
        status: "pending",
        verifiedAt: null,
      });
    });

    test("a failing resolver is dns_unavailable and changes nothing", async () => {
      const box = await machine("bob");
      const web = await createWeb(box);
      const domain = (await addDomain(web.id, "down.example.org")).json<{
        id: string;
      }>();
      dnsFail = true;
      const res = await verify(web.id, domain.id);
      expect(res.statusCode).toBe(503);
      expect(res.json()).toMatchObject({ code: "dns_unavailable" });
      expect((await read(box)).domains[0]!.status).toBe("pending");
    });

    test("deleting a domain is owner-only and removes it from the service", async () => {
      const box = await machine("bob");
      const web = await createWeb(box);
      const domain = (await addDomain(web.id, "gone.example.org")).json<{
        id: string;
      }>();
      const path = `/api/services/${web.id}/domains/${domain.id}`;
      expect((await call(alice, "DELETE", path)).statusCode).toBe(404);
      expect(
        (
          await call(
            bob,
            "DELETE",
            `/api/services/${web.id}/domains/not-a-uuid`,
          )
        ).statusCode,
      ).toBe(404);
      expect((await call(bob, "DELETE", path)).statusCode).toBe(204);
      expect((await read(box)).domains).toEqual([]);
      expect((await call(bob, "DELETE", path)).statusCode).toBe(404);
    });
  });

  describe("game settings", () => {
    const minecraftOut = [
      "motd=H\\u00e9llo \\\\ world",
      "max-players=12",
      "difficulty=hard",
      "gamemode=survival",
    ].join("\n");

    test("GET parses typed values; PUT validates, escapes and restarts", async () => {
      const box = await machine("bob", "minecraft_paper");
      answer = (r) =>
        r.command?.includes("'config-get'") ? { stdout: minecraftOut } : {};
      const got = await call(bob, "GET", `/api/requests/${box}/config`);
      expect(got.statusCode).toBe(200);
      const config = got.json<GameConfigResponse>();
      expect(config.recipeId).toBe("minecraft_paper");
      expect(config.values.motd).toBe("Héllo \\ world");
      expect(config.values["max-players"]).toBe(12);
      expect(config.values.difficulty).toBe("hard");
      expect(config.joinCode).toBeNull();
      expect(
        seen.find((r) => r.command?.includes("'config-get'"))!.command,
      ).toContain("'/opt/minecraft/server.properties'");

      seen.length = 0;
      const put = await call(bob, "PUT", `/api/requests/${box}/config`, {
        values: { motd: "Été \\ ok", "max-players": 20 },
      });
      expect(put.statusCode).toBe(200);
      const write = seen.find((r) => r.path?.endsWith(".homehost-incoming"))!;
      expect(write.path).toBe(
        "/opt/minecraft/server.properties.homehost-incoming",
      );
      expect(write.input!.toString("utf8")).toBe(
        "motd=\\u00c9t\\u00e9 \\\\ ok\nmax-players=20\n",
      );
      expect(
        seen.some((r) =>
          r.command?.endsWith(
            "'config-set' 'properties' '/opt/minecraft/server.properties' 'minecraft' 'minecraft'",
          ),
        ),
      ).toBe(true);

      for (const values of [
        { "max-players": 9999 },
        { difficulty: "impossible" },
        { "level-seed": "x" },
        { motd: "a".repeat(80) },
      ]) {
        seen.length = 0;
        const bad = await call(bob, "PUT", `/api/requests/${box}/config`, {
          values,
        });
        expect(bad.statusCode).toBe(400);
        expect(bad.json()).toMatchObject({ code: "invalid" });
        expect(seen).toHaveLength(0);
      }
    });

    test("valheim returns the join code and checks the password against the name", async () => {
      const box = await machine("bob", "valheim");
      answer = (r) =>
        r.command?.includes("'config-get'")
          ? {
              stdout:
                'SERVER_NAME="Home"\nWORLD_NAME=Dedicated\nSERVER_PASSWORD="hunter22"\nSERVER_PUBLIC=false\n',
            }
          : r.command?.includes("'join-code'")
            ? { stdout: "123456\n" }
            : {};
      const got = (
        await call(bob, "GET", `/api/requests/${box}/config`)
      ).json<GameConfigResponse>();
      expect(got.joinCode).toBe("123456");
      expect(got.values).toMatchObject({
        SERVER_NAME: "Home",
        SERVER_PASSWORD: "hunter22",
        SERVER_PUBLIC: false,
      });
      const clash = await call(bob, "PUT", `/api/requests/${box}/config`, {
        values: { SERVER_NAME: "My hunter22 world" },
      });
      expect(clash.statusCode).toBe(400);
      seen.length = 0;
      const ok = await call(bob, "PUT", `/api/requests/${box}/config`, {
        values: { SERVER_PUBLIC: true, SERVER_NAME: 'Quote"d' },
      });
      expect(ok.statusCode).toBe(400);
      const fine = await call(bob, "PUT", `/api/requests/${box}/config`, {
        values: { SERVER_PUBLIC: true, SERVER_NAME: "Our home" },
      });
      expect(fine.statusCode).toBe(200);
      expect(
        seen
          .find((r) => r.path?.endsWith(".homehost-incoming"))!
          .input!.toString("utf8"),
      ).toBe('SERVER_PUBLIC="true"\nSERVER_NAME="Our home"\n');
    });

    test("no_config, setup_not_done and machine_not_running", async () => {
      const node = await machine("bob", "node");
      const none = await call(bob, "GET", `/api/requests/${node}/config`);
      expect(none.statusCode).toBe(404);
      expect(none.json()).toMatchObject({ code: "no_config" });
      const building = await machine("bob", "minecraft_java", {
        setup: "running",
      });
      expect(
        (await call(bob, "GET", `/api/requests/${building}/config`)).json(),
      ).toMatchObject({
        code: "setup_not_done",
      });
      const stopped = await machine("bob", "minecraft_java", {
        status: "stopped",
      });
      const res = await call(bob, "PUT", `/api/requests/${stopped}/config`, {
        values: { motd: "x" },
      });
      expect(res.statusCode).toBe(409);
      expect(res.json()).toMatchObject({ code: "machine_not_running" });
    });

    test("a proposal id must match the settings being applied", async () => {
      const box = await machine("bob", "minecraft_java");
      const proposal = async (userId: string, values: unknown) => {
        const [c] = await client<{ id: string }[]>`
          INSERT INTO agent_conversations (user_id, title, status) VALUES (${userId}, 't', 'idle') RETURNING id`;
        const [m] = await client<{ id: string }[]>`
          INSERT INTO agent_messages (conversation_id, seq, role, content, tool_name, tool_result)
          VALUES (${c!.id}, 1, 'tool', '', 'propose_config_change',
            ${JSON.stringify({ ok: true, configProposal: { requestId: box, values } })}::jsonb)
          RETURNING id`;
        return m!.id;
      };
      const mine = await proposal("bob", { "max-players": 8, motd: "Hi" });
      const send = (values: Record<string, unknown>, id: string) =>
        call(bob, "PUT", `/api/requests/${box}/config`, {
          values,
          proposalMessageId: id,
        });
      const wrong = await send({ "max-players": 9 }, mine);
      expect(wrong.statusCode).toBe(400);
      expect(wrong.json()).toMatchObject({ code: "proposal_mismatch" });
      const foreign = await proposal("alice", { "max-players": 8 });
      expect((await send({ "max-players": 8 }, foreign)).json()).toMatchObject({
        code: "proposal_mismatch",
      });
      const good = await send({ motd: "Hi", "max-players": 8 }, mine);
      expect(good.statusCode).toBe(200);
    });
  });
});
