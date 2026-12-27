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
import {
  type AgentMachine,
  type AgentMachineListResponse,
  type CreatedAccessToken,
  type ManagedService,
  type ServiceListResponse,
  type ServiceLogs,
  type TokenInfoResponse,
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
describe.skipIf(!databaseUrl)(
  "agent bearer provisioning, approval, box web and services",
  () => {
    const namespace = `test_${randomUUID().replaceAll("-", "")}`;
    let admin: postgres.Sql;
    let client: postgres.Sql;
    let worker: postgres.Sql;
    let app: FastifyInstance;
    let bob: string;
    let alice: string;
    let operator: string;
    const seen: Claimed[] = [];
    const held: string[] = [];
    const heldWaiters: (() => void)[] = [];
    let answer: (row: Claimed) => { stdout?: string; exitCode?: number };
    const defaultAnswer = () => ({ stdout: "" });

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

    const finishRow = (
      id: string,
      o: { stdout?: string; exitCode?: number; timedOut?: boolean } = {},
    ) =>
      worker`UPDATE machine_execs SET status = 'done', exit_code = ${o.exitCode ?? 0},
        timed_out = ${o.timedOut ?? false},
        stdout = ${Buffer.from(o.stdout ?? "")}, stderr = ${Buffer.from("")},
        started_at = now(), finished_at = now(), input = NULL
        WHERE id = ${id}`.then(() => undefined);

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
        sshGatewayHost: "ssh.test.example",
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
      [bob, alice, operator] = await Promise.all([
        login("bob"),
        login("alice"),
        login("operator"),
      ]);
    });

    afterEach(async () => {
      answer = defaultAnswer;
      seen.length = 0;
      held.length = 0;
      await client`UPDATE users SET account_status = 'approved' WHERE id IN ('bob','alice','operator')`;
      await client`TRUNCATE service_domains, services, machine_execs, access_tokens, agent_messages, agent_conversations, provision_jobs, activity_events, server_requests`;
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
      name: string,
      opts: {
        status?: string;
        recipe?: string | null;
        setup?: string;
      } = {},
    ) {
      const short = randomUUID().replaceAll("-", "").slice(0, 8);
      const recipe = opts.recipe === undefined ? null : opts.recipe;
      const setup = opts.setup ?? (recipe ? "done" : "none");
      const [row] = await client<{ id: string }[]>`
        INSERT INTO server_requests
          (owner_id, owner_name, name, plan_id, status, subdomain, cpu, memory_mb,
           disk_gb, instance_name, recipe_id, setup_status)
        VALUES (${owner}, ${owner}, ${name}, 'container-small',
          ${opts.status ?? "running"}, ${`${name}-${short}.test.example`},
          1, 512, 5, ${`req-${short}`}, ${recipe}, ${setup})
        RETURNING id`;
      return row!.id;
    }

    async function issue(
      cookie: string,
      body: Partial<{
        name: string;
        scopes: string[];
        machineIds: string[] | null;
        expiresInDays: number;
      }> = {},
    ) {
      return app.inject({
        method: "POST",
        url: "/api/access-tokens",
        headers: { cookie },
        payload: {
          name: "agent",
          scopes: ["machines:read", "machines:exec"],
          machineIds: null,
          expiresInDays: 30,
          ...body,
        },
      });
    }

    async function secretFor(
      cookie: string,
      body: Parameters<typeof issue>[1] = {},
    ) {
      const response = await issue(cookie, body);
      expect(response.statusCode).toBe(201);
      return response.json<CreatedAccessToken>().secret;
    }

    const bearer = (secret: string) => ({ authorization: `Bearer ${secret}` });
    const pasteBody = (name: string, port = 8080) => ({
      kind: "paste",
      name,
      runtime: "node",
      files: [{ path: "index.js", content: "console.log(1)" }],
      start: "node index.js",
      env: [],
      port,
    });

    test("GET /api/token works without machines:read", async () => {
      const secret = await secretFor(bob, { scopes: ["machines:provision"] });
      const info = await app.inject({
        method: "GET",
        url: "/api/token",
        headers: bearer(secret),
      });
      expect(info.statusCode).toBe(200);
      const body = info.json<TokenInfoResponse>();
      expect(body).toMatchObject({
        user: {
          id: "bob",
          name: "Bob Martin",
          role: "member",
          tier: "technical",
        },
        scopes: ["machines:provision"],
        machineIds: null,
      });
      expect(Number.isNaN(Date.parse(body.expiresAt))).toBe(false);
      expect(
        (await app.inject({ method: "GET", url: "/api/token" })).statusCode,
      ).toBe(401);
    });

    test("bearer create enforces scope, validation, EULA, quota and pinned tokens", async () => {
      const bobToken = await secretFor(bob, { scopes: ["machines:provision"] });
      const readOnly = await secretFor(bob, { scopes: ["machines:read"] });
      const denied = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(readOnly),
        payload: { name: "nope", planId: "container-small" },
      });
      expect(denied.statusCode).toBe(403);
      expect(denied.json().code).toBe("scope_required");

      const unknown = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(bobToken),
        payload: { name: "bad", planId: "no-such-plan" },
      });
      expect(unknown.statusCode).toBe(404);
      expect(unknown.json().code).toBe("not_found");

      const invalid = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(bobToken),
        payload: { planId: "container-small" },
      });
      expect(invalid.statusCode).toBe(400);
      expect(invalid.json().code).toBe("invalid");

      const aliceToken = await secretFor(alice, {
        scopes: ["machines:provision"],
      });
      const tier = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(aliceToken),
        payload: { name: "vm", planId: "vm-medium" },
      });
      expect(tier.statusCode).toBe(403);
      expect(tier.json().code).toBe("forbidden");

      const notInstallable = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(aliceToken),
        payload: {
          name: "code",
          planId: "container-small",
          recipeId: "code_server",
        },
      });
      expect(notInstallable.statusCode).toBe(400);
      expect(notInstallable.json().code).toBe("invalid");

      const noEula = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(aliceToken),
        payload: {
          name: "mc",
          planId: "container-small",
          recipeId: "minecraft_java",
        },
      });
      expect(noEula.statusCode).toBe(400);
      expect(noEula.json().code).toBe("invalid");

      const created = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(aliceToken),
        payload: {
          name: "mc",
          planId: "container-small",
          recipeId: "minecraft_java",
          eulaAccepted: true,
        },
      });
      expect(created.statusCode).toBe(201);
      const box = created.json<AgentMachine>();
      expect(box).toMatchObject({
        name: "mc",
        kind: "container",
        planId: "container-small",
        status: "pending_approval",
        recipeId: "minecraft_java",
        setupStatus: "pending",
        sshGateway: null,
        web: null,
      });
      expect(box.hostname.endsWith(".test.example")).toBe(true);
      const [eula] = await client<{ eula_accepted_at: Date | null }[]>`
        SELECT eula_accepted_at FROM server_requests WHERE id = ${box.id}`;
      expect(eula!.eula_accepted_at).not.toBeNull();

      const quota = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(aliceToken),
        payload: { name: "second", planId: "container-small" },
      });
      expect(quota.statusCode).toBe(429);
      expect(quota.json().code).toBe("quota");

      const docker = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(bobToken),
        payload: {
          name: "docker-box",
          planId: "container-small",
          recipeId: "docker",
        },
      });
      expect(docker.statusCode).toBe(201);
      expect(docker.json<AgentMachine>()).toMatchObject({
        recipeId: "docker",
        setupStatus: "pending",
      });

      const owned = await machine("bob", "pinned");
      const pinned = await secretFor(bob, {
        scopes: ["machines:provision"],
        machineIds: [owned],
      });
      const pinnedCreate = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(pinned),
        payload: { name: "pinned-new", planId: "container-small" },
      });
      expect(pinnedCreate.statusCode).toBe(409);
      expect(pinnedCreate.json().code).toBe("token_pinned");
    });

    test("bearer delete, setup retry and ownership rules", async () => {
      const provision = await secretFor(bob, {
        scopes: ["machines:provision"],
      });
      const readOnly = await secretFor(bob, { scopes: ["machines:read"] });
      const aliceProvision = await secretFor(alice, {
        scopes: ["machines:provision"],
      });

      const pending = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(provision),
        payload: { name: "dropme", planId: "container-small" },
      });
      expect(pending.statusCode).toBe(201);
      const pendingId = pending.json<AgentMachine>().id;

      const denied = await app.inject({
        method: "DELETE",
        url: `/api/machines/${pendingId}`,
        headers: bearer(readOnly),
      });
      expect(denied.statusCode).toBe(403);
      expect(denied.json().code).toBe("scope_required");

      const foreign = await app.inject({
        method: "DELETE",
        url: `/api/machines/${pendingId}`,
        headers: bearer(aliceProvision),
      });
      expect(foreign.statusCode).toBe(404);
      expect(foreign.json().code).toBe("not_found");

      const deleted = await app.inject({
        method: "DELETE",
        url: `/api/machines/${pendingId}`,
        headers: bearer(provision),
      });
      expect(deleted.statusCode).toBe(204);
      const [row] = await client<{ status: string }[]>`
        SELECT status FROM server_requests WHERE id = ${pendingId}`;
      expect(row!.status).toBe("deleted");
      expect(
        (
          await app.inject({
            method: "GET",
            url: `/api/machines/${pendingId}`,
            headers: bearer(readOnly),
          })
        ).statusCode,
      ).toBe(404);

      const running = await machine("bob", "teardown");
      const gone = await app.inject({
        method: "DELETE",
        url: `/api/machines/${running}`,
        headers: bearer(provision),
      });
      expect(gone.statusCode).toBe(204);
      const jobs = await client<{ action: string }[]>`
        SELECT action FROM provision_jobs WHERE request_id = ${running}`;
      expect(jobs.map((j) => j.action)).toEqual(["teardown"]);

      const failedSetup = await machine("bob", "setup-retry", {
        recipe: "node",
        setup: "failed",
      });
      const retried = await app.inject({
        method: "POST",
        url: `/api/machines/${failedSetup}/setup/retry`,
        headers: bearer(provision),
      });
      expect(retried.statusCode).toBe(200);
      expect(retried.json<AgentMachine>()).toMatchObject({
        setupStatus: "pending",
        setupStep: null,
        setupError: null,
      });
      const setupJobs = await client<{ action: string }[]>`
        SELECT action FROM provision_jobs WHERE request_id = ${failedSetup}`;
      expect(setupJobs.map((j) => j.action)).toEqual(["setup"]);
      const again = await app.inject({
        method: "POST",
        url: `/api/machines/${failedSetup}/setup/retry`,
        headers: bearer(provision),
      });
      expect(again.statusCode).toBe(409);
      expect(again.json().code).toBe("conflict");
    });

    test("operator approval and retry require operator role and own machine", async () => {
      const operatorProvision = await secretFor(operator, {
        scopes: ["machines:provision", "machines:approve"],
      });
      const bobProvision = await secretFor(bob, {
        scopes: ["machines:provision"],
      });
      const bobApprove = await secretFor(bob, {
        scopes: ["machines:approve"],
      });
      const bobApproved = await machine("bob", "approved-box", {
        status: "approved",
      });
      const bobPending = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(bobProvision),
        payload: { name: "bob-pending", planId: "container-small" },
      });
      const bobPendingId = bobPending.json<AgentMachine>().id;

      const memberDecision = await app.inject({
        method: "POST",
        url: `/api/machines/${bobPendingId}/decision`,
        headers: bearer(bobApprove),
        payload: { decision: "approve" },
      });
      expect(memberDecision.statusCode).toBe(403);
      expect(memberDecision.json().code).toBe("forbidden");

      const memberRetry = await app.inject({
        method: "POST",
        url: `/api/machines/${bobApproved}/retry`,
        headers: bearer(bobApprove),
      });
      expect(memberRetry.statusCode).toBe(403);
      expect(memberRetry.json().code).toBe("forbidden");

      const foreignOperator = await app.inject({
        method: "POST",
        url: `/api/machines/${bobPendingId}/decision`,
        headers: bearer(operatorProvision),
        payload: { decision: "approve" },
      });
      expect(foreignOperator.statusCode).toBe(404);
      expect(foreignOperator.json().code).toBe("not_found");

      const created = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(operatorProvision),
        payload: { name: "op-box", planId: "container-small" },
      });
      expect(created.statusCode).toBe(201);
      const opBox = created.json<AgentMachine>();
      const approved = await app.inject({
        method: "POST",
        url: `/api/machines/${opBox.id}/decision`,
        headers: bearer(operatorProvision),
        payload: { decision: "approve", reason: "ok" },
      });
      expect(approved.statusCode).toBe(200);
      expect(approved.json<AgentMachine>().status).toBe("approved");
      const jobs = await client<{ action: string; status: string }[]>`
        SELECT action, status FROM provision_jobs WHERE request_id = ${opBox.id}`;
      expect(jobs).toEqual([{ action: "provision", status: "queued" }]);

      const twice = await app.inject({
        method: "POST",
        url: `/api/machines/${opBox.id}/decision`,
        headers: bearer(operatorProvision),
        payload: { decision: "approve" },
      });
      expect(twice.statusCode).toBe(409);
      expect(twice.json()).toMatchObject({ code: "conflict" });

      await client`UPDATE provision_jobs SET status = 'done' WHERE request_id = ${opBox.id}`;
      const retry = await app.inject({
        method: "POST",
        url: `/api/machines/${opBox.id}/retry`,
        headers: bearer(operatorProvision),
      });
      expect(retry.statusCode).toBe(200);
      const duplicate = await app.inject({
        method: "POST",
        url: `/api/machines/${opBox.id}/retry`,
        headers: bearer(operatorProvision),
      });
      expect(duplicate.statusCode).toBe(409);
      expect(duplicate.json()).toMatchObject({ code: "conflict" });

      const rejectedCreate = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: bearer(operatorProvision),
        payload: { name: "op-reject", planId: "container-small" },
      });
      const rejectId = rejectedCreate.json<AgentMachine>().id;
      const rejected = await app.inject({
        method: "POST",
        url: `/api/machines/${rejectId}/decision`,
        headers: bearer(operatorProvision),
        payload: { decision: "reject", reason: "no" },
      });
      expect(rejected.statusCode).toBe(200);
      expect(rejected.json<AgentMachine>().status).toBe("rejected");
      const rejectJobs = await client<{ action: string }[]>`
        SELECT action FROM provision_jobs WHERE request_id = ${rejectId}`;
      expect(rejectJobs).toHaveLength(0);
    });

    test("box web exposure validates, rejects collisions and clears", async () => {
      const servicesToken = await secretFor(bob, {
        scopes: ["machines:services"],
      });
      const readOnly = await secretFor(bob, { scopes: ["machines:read"] });
      const aliceServices = await secretFor(alice, {
        scopes: ["machines:services"],
      });
      const box = await machine("bob", "webbox");
      const other = await machine("bob", "otherbox");
      const nodebox = await machine("bob", "nodebox", { recipe: "node" });

      const setWeb = (
        ref: string,
        hostname: string | null,
        port: number | null,
      ) =>
        app.inject({
          method: "PUT",
          url: `/api/machines/${ref}/web`,
          headers: bearer(servicesToken),
          payload: { hostname, port },
        });

      const denied = await app.inject({
        method: "PUT",
        url: `/api/machines/${box}/web`,
        headers: bearer(readOnly),
        payload: { hostname: "app.test.example", port: 8080 },
      });
      expect(denied.statusCode).toBe(403);
      expect(denied.json().code).toBe("scope_required");

      const foreign = await app.inject({
        method: "PUT",
        url: `/api/machines/${box}/web`,
        headers: bearer(aliceServices),
        payload: { hostname: "app.test.example", port: 8080 },
      });
      expect(foreign.statusCode).toBe(404);

      const pair = await setWeb(box, "app.test.example", null);
      expect(pair.statusCode).toBe(400);
      expect(pair.json().code).toBe("invalid");

      for (const hostname of [
        "test.example",
        "app.other.example",
        "a.b.test.example",
        "ssh.test.example",
      ]) {
        const invalid = await setWeb(box, hostname, 8080);
        expect(invalid.statusCode).toBe(400);
        expect(invalid.json().code).toBe("invalid");
      }
      const badPort = await setWeb(box, "app.test.example", 0);
      expect(badPort.statusCode).toBe(400);
      expect(badPort.json().code).toBe("invalid");

      const set = await setWeb(box, "app.test.example", 8080);
      expect(set.statusCode).toBe(200);
      expect(set.json<AgentMachine>().web).toEqual({
        hostname: "app.test.example",
        port: 8080,
        url: "https://app.test.example",
      });

      const [boxRow] = await client<{ subdomain: string }[]>`
        SELECT subdomain FROM server_requests WHERE id = ${box}`;
      const boxSubdomain = boxRow!.subdomain;
      const takenByBox = await setWeb(other, boxSubdomain, 8080);
      expect(takenByBox.statusCode).toBe(409);
      expect(takenByBox.json().code).toBe("web_hostname_taken");

      await client`UPDATE server_requests SET desktop_hostname = 'desk.test.example' WHERE id = ${other}`;
      const takenByDesktop = await setWeb(box, "desk.test.example", 8080);
      expect(takenByDesktop.statusCode).toBe(409);
      expect(takenByDesktop.json().code).toBe("web_hostname_taken");

      const takenByWeb = await setWeb(other, "app.test.example", 8080);
      expect(takenByWeb.statusCode).toBe(409);
      expect(takenByWeb.json().code).toBe("web_hostname_taken");

      const created = await app.inject({
        method: "POST",
        url: `/api/machines/${nodebox}/services`,
        headers: bearer(servicesToken),
        payload: pasteBody("svcweb"),
      });
      expect(created.statusCode).toBe(201);
      const [svcHost] = await client<{ hostname: string }[]>`
        SELECT hostname FROM services WHERE id = ${created.json<ManagedService>().id}`;
      const takenByService = await setWeb(box, svcHost!.hostname, 8080);
      expect(takenByService.statusCode).toBe(409);
      expect(takenByService.json().code).toBe("web_hostname_taken");

      await client`
        INSERT INTO service_domains (service_id, user_id, hostname, verify_token)
        VALUES (${created.json<ManagedService>().id}, 'bob', 'claimed.test.example', 'tok')`;
      const takenByDomain = await setWeb(box, "claimed.test.example", 8080);
      expect(takenByDomain.statusCode).toBe(409);
      expect(takenByDomain.json().code).toBe("web_hostname_taken");

      const panel = await app.inject({
        method: "PUT",
        url: `/api/requests/${box}/web`,
        headers: { cookie: bob },
        payload: { hostname: "panel.test.example", port: 3000 },
      });
      expect(panel.statusCode).toBe(200);
      expect(panel.json().web).toEqual({
        hostname: "panel.test.example",
        port: 3000,
        url: "https://panel.test.example",
      });

      const cleared = await setWeb(box, null, null);
      expect(cleared.statusCode).toBe(200);
      expect(cleared.json<AgentMachine>().web).toBeNull();
    });

    test("machine-scoped service routes isolate machines and require scope", async () => {
      const servicesToken = await secretFor(bob, {
        scopes: ["machines:services"],
      });
      const readOnly = await secretFor(bob, { scopes: ["machines:read"] });
      const aliceServices = await secretFor(alice, {
        scopes: ["machines:services"],
      });
      const box = await machine("bob", "nodebox", { recipe: "node" });
      const second = await machine("bob", "othernode", { recipe: "node" });

      const denied = await app.inject({
        method: "GET",
        url: `/api/machines/${box}/services`,
        headers: bearer(readOnly),
      });
      expect(denied.statusCode).toBe(403);
      expect(denied.json().code).toBe("scope_required");

      const foreign = await app.inject({
        method: "GET",
        url: `/api/machines/${box}/services`,
        headers: bearer(aliceServices),
      });
      expect(foreign.statusCode).toBe(404);

      const empty = await app.inject({
        method: "GET",
        url: `/api/machines/${box}/services`,
        headers: bearer(servicesToken),
      });
      expect(empty.statusCode).toBe(200);
      expect(empty.json<ServiceListResponse>()).toEqual({ services: [] });

      const created = await app.inject({
        method: "POST",
        url: `/api/machines/${box}/services`,
        headers: bearer(servicesToken),
        payload: {
          ...pasteBody("app"),
          env: [
            {
              key: "FOO",
              secret: true,
              required: false,
              description: "metadata only",
            },
          ],
        },
      });
      expect(created.statusCode).toBe(201);
      const svc = created.json<ManagedService>();
      expect(svc).toMatchObject({
        name: "app",
        kind: "paste",
        runtime: "node",
        status: "draft",
        port: 8080,
      });
      expect(svc.env).toEqual([
        {
          key: "FOO",
          secret: true,
          required: false,
          description: "metadata only",
          set: false,
        },
      ]);

      const port = await app.inject({
        method: "PUT",
        url: `/api/machines/${box}/services/${svc.id}/port`,
        headers: bearer(servicesToken),
        payload: { port: 9090 },
      });
      expect(port.statusCode).toBe(200);
      expect(port.json<ManagedService>().port).toBe(9090);

      const deploy = await app.inject({
        method: "POST",
        url: `/api/machines/${box}/services/${svc.id}/actions`,
        headers: bearer(servicesToken),
        payload: { action: "deploy" },
      });
      expect(deploy.statusCode).toBe(200);
      expect(deploy.json<ManagedService>().status).toBe("deploying");
      const heldId = await waitForHeld();
      expect(held).toHaveLength(1);
      await finishRow(heldId, { exitCode: 0 });
      held.length = 0;

      const listed = await app.inject({
        method: "GET",
        url: `/api/machines/${box}/services`,
        headers: bearer(servicesToken),
      });
      expect(listed.statusCode).toBe(200);
      const running = listed.json<ServiceListResponse>().services[0]!;
      expect(running.status).toBe("running");
      expect(running.deployedAt).not.toBeNull();

      const stop = await app.inject({
        method: "POST",
        url: `/api/machines/${box}/services/${svc.id}/actions`,
        headers: bearer(servicesToken),
        payload: { action: "stop" },
      });
      expect(stop.statusCode).toBe(200);
      expect(stop.json<ManagedService>().status).toBe("stopped");

      answer = (row) =>
        row.command?.includes("'service-logs'")
          ? { stdout: "line one\nline two\n" }
          : {};
      const logs = await app.inject({
        method: "GET",
        url: `/api/machines/${box}/services/${svc.id}/logs`,
        headers: bearer(servicesToken),
      });
      expect(logs.statusCode).toBe(200);
      expect(logs.json<ServiceLogs>()).toEqual({
        text: "line one\nline two\n",
        truncated: false,
      });
      answer = defaultAnswer;

      const otherSvc = await app.inject({
        method: "POST",
        url: `/api/machines/${second}/services`,
        headers: bearer(servicesToken),
        payload: pasteBody("other"),
      });
      expect(otherSvc.statusCode).toBe(201);
      const otherId = otherSvc.json<ManagedService>().id;
      const wrongMachine = await app.inject({
        method: "DELETE",
        url: `/api/machines/${box}/services/${otherId}`,
        headers: bearer(servicesToken),
      });
      expect(wrongMachine.statusCode).toBe(404);
      expect(wrongMachine.json().code).toBe("not_found");
      expect(
        (
          await client`SELECT count(*)::int AS n FROM services WHERE id = ${otherId}`
        )[0]!.n,
      ).toBe(1);

      seen.length = 0;
      const deleted = await app.inject({
        method: "DELETE",
        url: `/api/machines/${box}/services/${svc.id}`,
        headers: bearer(servicesToken),
      });
      expect(deleted.statusCode).toBe(204);
      expect(
        seen.some((r) => r.command?.includes("'service-remove' 'app'")),
      ).toBe(true);
      expect(
        (
          await client`SELECT count(*)::int AS n FROM services WHERE id = ${svc.id}`
        )[0]!.n,
      ).toBe(0);
    });

    test("MCP exposes provisioning, approval and service tools only with their scopes", async () => {
      const readExec = await secretFor(bob, {
        scopes: ["machines:read", "machines:exec"],
      });
      const manage = await secretFor(bob, {
        scopes: ["machines:provision", "machines:approve", "machines:services"],
      });
      const rpc = (body: unknown, token: string) =>
        app.inject({
          method: "POST",
          url: "/api/mcp",
          headers: {
            ...bearer(token),
            "content-type": "application/json",
            accept: "application/json, text/event-stream",
          },
          payload: body as Record<string, unknown>,
        });
      const listNames = async (token: string) =>
        (await rpc({ jsonrpc: "2.0", id: 1, method: "tools/list" }, token))
          .json()
          .result.tools.map((t: { name: string }) => t.name);

      expect(await listNames(readExec)).toEqual([
        "list_machines",
        "machine_status",
        "run_command",
        "read_file",
        "write_file",
      ]);
      expect(await listNames(manage)).toEqual([
        "create_machine",
        "delete_machine",
        "retry_setup",
        "decide_machine",
        "retry_provision",
        "set_web_address",
        "list_services",
        "create_service",
        "service_action",
        "set_service_port",
        "read_service_logs",
        "delete_service",
      ]);

      const denied = await rpc(
        {
          jsonrpc: "2.0",
          id: 2,
          method: "tools/call",
          params: {
            name: "create_machine",
            arguments: { name: "nope", planId: "container-small" },
          },
        },
        readExec,
      );
      expect(denied.json().result.isError).toBe(true);
      expect(JSON.parse(denied.json().result.content[0].text).code).toBe(
        "scope_required",
      );

      const created = await rpc(
        {
          jsonrpc: "2.0",
          id: 3,
          method: "tools/call",
          params: {
            name: "create_machine",
            arguments: {
              name: "mcpbox",
              planId: "container-small",
              recipeId: "docker",
            },
          },
        },
        manage,
      );
      expect(created.json().result.structuredContent).toMatchObject({
        name: "mcpbox",
        status: "pending_approval",
        recipeId: "docker",
      });

      const webBox = await machine("bob", "mcpweb", { recipe: "node" });
      const web = await rpc(
        {
          jsonrpc: "2.0",
          id: 4,
          method: "tools/call",
          params: {
            name: "set_web_address",
            arguments: {
              machine: webBox,
              hostname: "mcp.test.example",
              port: 8080,
            },
          },
        },
        manage,
      );
      expect(web.json().result.structuredContent.web).toEqual({
        hostname: "mcp.test.example",
        port: 8080,
        url: "https://mcp.test.example",
      });

      const services = await rpc(
        {
          jsonrpc: "2.0",
          id: 5,
          method: "tools/call",
          params: { name: "list_services", arguments: { machine: webBox } },
        },
        manage,
      );
      expect(services.json().result.structuredContent).toEqual({
        services: [],
      });

      const removed = await rpc(
        {
          jsonrpc: "2.0",
          id: 6,
          method: "tools/call",
          params: { name: "delete_machine", arguments: { machine: "mcpbox" } },
        },
        manage,
      );
      expect(removed.json().result.structuredContent).toEqual({
        deleted: true,
        id: "mcpbox",
      });

      const machines = await app.inject({
        method: "GET",
        url: "/api/machines",
        headers: bearer(
          await secretFor(bob, {
            scopes: ["machines:read"],
          }),
        ),
      });
      expect(
        machines.json<AgentMachineListResponse>().machines.map((m) => m.name),
      ).toEqual(["mcpweb"]);
    });
  },
);
