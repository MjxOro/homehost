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
import {
  TIER_QUOTAS,
  type CreatedAccessToken,
  type DashboardResponse,
} from "@homehost/shared";
import { buildApp } from "../src/app.js";
import * as schema from "../src/db/schema.js";
import { getEnv } from "../src/env.js";

describe("operator override env parsing", () => {
  const keys = [
    "DATABASE_URL",
    "SHOWCASE_MODE",
    "NODE_ENV",
    "OPERATOR_QUOTA_SERVERS",
    "OPERATOR_QUOTA_CPU",
    "OPERATOR_QUOTA_MEMORY_MB",
    "OPERATOR_QUOTA_DISK_GB",
    "OPERATOR_EXEC_CONCURRENCY",
  ] as const;

  function withEnv(
    overrides: Partial<Record<(typeof keys)[number], string | undefined>>,
    fn: () => void,
  ) {
    const saved = new Map<string, string | undefined>();
    for (const k of keys) {
      saved.set(k, process.env[k]);
      delete process.env[k];
    }
    process.env.DATABASE_URL = "postgres://u:p@127.0.0.1:5432/db";
    process.env.SHOWCASE_MODE = "true";
    for (const [k, v] of Object.entries(overrides)) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
    try {
      fn();
    } finally {
      for (const k of keys) {
        const old = saved.get(k);
        if (old === undefined) delete process.env[k];
        else process.env[k] = old;
      }
    }
  }

  test("defaults to null when unset or blank", () => {
    withEnv(
      {
        OPERATOR_QUOTA_SERVERS: "",
        OPERATOR_EXEC_CONCURRENCY: "  ",
      },
      () => {
        const env = getEnv();
        expect(env.operatorQuota).toBeNull();
        expect(env.operatorExecConcurrency).toBeNull();
      },
    );
  });

  test("parses partial quota overrides and exec concurrency", () => {
    withEnv(
      {
        OPERATOR_QUOTA_SERVERS: "16",
        OPERATOR_QUOTA_MEMORY_MB: "65536",
        OPERATOR_EXEC_CONCURRENCY: "16",
      },
      () => {
        const env = getEnv();
        expect(env.operatorQuota).toEqual({
          servers: 16,
          memoryMb: 65536,
        });
        expect(env.operatorExecConcurrency).toBe(16);
      },
    );
  });

  test("rejects non-integer and out-of-range values", () => {
    for (const [key, val] of [
      ["OPERATOR_QUOTA_SERVERS", "0"],
      ["OPERATOR_QUOTA_CPU", "-1"],
      ["OPERATOR_QUOTA_MEMORY_MB", "1.5"],
      ["OPERATOR_QUOTA_DISK_GB", "abc"],
      ["OPERATOR_EXEC_CONCURRENCY", "65"],
      ["OPERATOR_EXEC_CONCURRENCY", "0"],
    ] as const) {
      withEnv({ [key]: val }, () => {
        expect(() => getEnv()).toThrow(key);
      });
    }
  });
});

const databaseUrl = process.env.TEST_DATABASE_URL;
describe.skipIf(!databaseUrl)("operator-only quota and exec overrides", () => {
  const namespace = `test_${randomUUID().replaceAll("-", "")}`;
  let admin: postgres.Sql;
  let client: postgres.Sql;
  let worker: postgres.Sql;
  let app: FastifyInstance;
  let bob: string;
  let operator: string;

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
    await worker.listen("machine_execs", async (id) => {
      await worker`
        UPDATE machine_execs
        SET status = 'done', exit_code = 0, timed_out = false,
            stdout = ${Buffer.from("ok")}, stderr = ${Buffer.from("")},
            started_at = now(), finished_at = now(), input = NULL
        WHERE id = ${id} AND status = 'queued'`;
    });
    app = buildApp({
      db: drizzle(client, { schema }),
      databaseUrl: `${databaseUrl!}${databaseUrl!.includes("?") ? "&" : "?"}options=-csearch_path%3D${namespace}`,
      baseDomain: "test.example",
      operatorQuota: {
        servers: 6,
        cpu: 32,
        memoryMb: 32768,
        diskGb: 400,
      },
      operatorExecConcurrency: 6,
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
    [bob, operator] = await Promise.all([login("bob"), login("operator")]);
  });

  afterEach(async () => {
    await client`TRUNCATE machine_execs, access_tokens, provision_jobs, activity_events, server_requests CASCADE`;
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

  async function issueToken(cookie: string, scopes: string[]) {
    const res = await app.inject({
      method: "POST",
      url: "/api/access-tokens",
      headers: { cookie },
      payload: {
        name: "test-token",
        scopes,
        machineIds: null,
        expiresInDays: 7,
      },
    });
    expect(res.statusCode).toBe(201);
    return res.json<CreatedAccessToken>();
  }

  test("applies quota override only to operators on dashboard and machine creation", async () => {
    const opDash = await app.inject({
      method: "GET",
      url: "/api/dashboard",
      headers: { cookie: operator },
    });
    expect(opDash.statusCode).toBe(200);
    expect(opDash.json<DashboardResponse>().quota).toEqual({
      servers: 6,
      cpu: 32,
      memoryMb: 32768,
      diskGb: 400,
    });

    const bobDash = await app.inject({
      method: "GET",
      url: "/api/dashboard",
      headers: { cookie: bob },
    });
    expect(bobDash.statusCode).toBe(200);
    expect(bobDash.json<DashboardResponse>().quota).toEqual(
      TIER_QUOTAS.technical,
    );

    const opToken = (await issueToken(operator, ["machines:provision"])).secret;
    const bobToken = (await issueToken(bob, ["machines:provision"])).secret;

    // Operator can reserve 4 vm-medium boxes (16 vCPU, 16 GB, 160 GB) past default technical quota.
    for (let i = 1; i <= 4; i++) {
      const res = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: { authorization: `Bearer ${opToken}` },
        payload: { name: `op-box-${i}`, planId: "vm-medium" },
      });
      expect(res.statusCode).toBe(201);
    }

    // Bob (technical member) is still capped at 2 vm-medium boxes (8 vCPU).
    for (let i = 1; i <= 2; i++) {
      const res = await app.inject({
        method: "POST",
        url: "/api/machines",
        headers: { authorization: `Bearer ${bobToken}` },
        payload: { name: `bob-box-${i}`, planId: "vm-medium" },
      });
      expect(res.statusCode).toBe(201);
    }
    const bobThird = await app.inject({
      method: "POST",
      url: "/api/machines",
      headers: { authorization: `Bearer ${bobToken}` },
      payload: { name: "bob-box-3", planId: "vm-medium" },
    });
    expect(bobThird.statusCode).toBe(429);
    expect(bobThird.json().code).toBe("quota");
  });

  test("applies exec concurrency override only to operator tokens", async () => {
    const insertRunningBox = async (owner: string, name: string) => {
      const short = randomUUID().replaceAll("-", "").slice(0, 8);
      const [row] = await client<{ id: string }[]>`
        INSERT INTO server_requests
          (owner_id, owner_name, name, plan_id, status, subdomain, cpu, memory_mb, disk_gb, instance_name)
        VALUES (${owner}, ${owner}, ${name}, 'container-small', 'running',
          ${`${name}-${short}.test.example`}, 1, 512, 5, ${`req-${short}`})
        RETURNING id`;
      return row!.id;
    };

    const opBox = await insertRunningBox("operator", "op-exec");
    const bobBox = await insertRunningBox("bob", "bob-exec");

    const opToken = await issueToken(operator, ["machines:exec"]);
    const bobToken = await issueToken(bob, ["machines:exec"]);

    // Seed 4 running rows for each token.
    await client`
      INSERT INTO machine_execs (request_id, user_id, token_id, op, command, max_bytes, timeout_ms, status)
      SELECT ${opBox}, 'operator', ${opToken.token.id}, 'command', 'sleep 60', 1024, 60000, 'running'
      FROM generate_series(1, 4)`;
    await client`
      INSERT INTO machine_execs (request_id, user_id, token_id, op, command, max_bytes, timeout_ms, status)
      SELECT ${bobBox}, 'bob', ${bobToken.token.id}, 'command', 'sleep 60', 1024, 60000, 'running'
      FROM generate_series(1, 4)`;

    // Bob is capped at 4.
    const bobBusy = await app.inject({
      method: "POST",
      url: "/api/machines/bob-exec/exec",
      headers: { authorization: `Bearer ${bobToken.secret}` },
      payload: { command: "echo hi" },
    });
    expect(bobBusy.statusCode).toBe(429);
    expect(bobBusy.json().code).toBe("exec_busy");

    // Operator can run a 5th operation under override 6.
    const opAllowed = await app.inject({
      method: "POST",
      url: "/api/machines/op-exec/exec",
      headers: { authorization: `Bearer ${opToken.secret}` },
      payload: { command: "echo hi" },
    });
    expect(opAllowed.statusCode).toBe(200);
    expect(opAllowed.json().stdout).toBe("ok");

    // With 6 running rows, operator hits exec_busy.
    await client`
      INSERT INTO machine_execs (request_id, user_id, token_id, op, command, max_bytes, timeout_ms, status)
      SELECT ${opBox}, 'operator', ${opToken.token.id}, 'command', 'sleep 60', 1024, 60000, 'running'
      FROM generate_series(1, 2)`;
    const opBusy = await app.inject({
      method: "POST",
      url: "/api/machines/op-exec/exec",
      headers: { authorization: `Bearer ${opToken.secret}` },
      payload: { command: "echo hi" },
    });
    expect(opBusy.statusCode).toBe(429);
    expect(opBusy.json().code).toBe("exec_busy");
  });
});
