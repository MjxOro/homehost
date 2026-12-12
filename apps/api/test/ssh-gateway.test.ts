import {
  afterAll,
  afterEach,
  beforeAll,
  describe,
  expect,
  test,
} from "bun:test";
import { createHash, randomBytes, randomUUID } from "node:crypto";
import { readdir, readFile } from "node:fs/promises";
import postgres from "postgres";
import { drizzle } from "drizzle-orm/postgres-js";
import type { FastifyInstance } from "fastify";
import { buildApp } from "../src/app.js";
import * as schema from "../src/db/schema.js";
import type {
  AdminSshSessionsResponse,
  DashboardResponse,
  SshGatewayBan,
  SshGatewayBansResponse,
  SshGatewaySessionsResponse,
  SshGatewayStatsResponse,
  SshPasswordResponse,
} from "@homehost/shared";

const GATEWAY_HOST = "ssh.lab.example.test";

// Opt-in real Postgres coverage. Each run owns a fresh schema, never the demo tables.
const databaseUrl = process.env.TEST_DATABASE_URL;
describe.skipIf(!databaseUrl)("ssh gateway api", () => {
  const namespace = `test_${randomUUID().replaceAll("-", "")}`;
  let admin: postgres.Sql;
  let client: postgres.Sql;
  let app: FastifyInstance;
  let noGatewayApp: FastifyInstance;
  let alice: string;
  let bob: string;
  let operator: string;
  let fixtures: string[] = [];

  async function login(personaId: string) {
    const response = await app.inject({
      method: "POST",
      url: "/api/demo/session",
      payload: { personaId },
    });
    expect(response.statusCode).toBe(200);
    return String(response.headers["set-cookie"]).split(";")[0];
  }

  // Random member with a session minted exactly like the app does.
  async function createMember(status: "pending" | "approved") {
    const id = randomUUID();
    await client`INSERT INTO users (id, name, role, tier, email, account_status)
      VALUES (${id}, ${`Member ${id.slice(0, 8)}`}, 'member', 'nontechnical', ${`${id}@example.test`}, ${status})`;
    const token = randomBytes(32).toString("hex");
    await client`INSERT INTO sessions (token_hash, user_id, expires_at)
      VALUES (${createHash("sha256").update(token).digest("hex")}, ${id}, ${new Date(Date.now() + 86_400_000).toISOString()})`;
    fixtures.push(id);
    return { id, cookie: `hh_session=${token}` };
  }

  interface BoxOptions {
    ownerId?: string;
    status?: string;
    hostKeys?: boolean;
    gatewayKey?: boolean;
    instancePassword?: string | null;
  }

  // Boxes are inserted directly: the worker owns every post-approval state.
  async function insertBox(options: BoxOptions = {}) {
    const id = randomUUID();
    const hex = id.replaceAll("-", "");
    const label = `web-alice-${hex}`;
    const ownerId = options.ownerId ?? "alice";
    await client`INSERT INTO server_requests
      (id, owner_id, owner_name, name, plan_id, status, subdomain, cpu, memory_mb, disk_gb,
       instance_password, ssh_host_keys, ssh_gateway_key)
      VALUES (${id}, ${ownerId}, 'Owner', ${`Box ${hex.slice(0, 6)}`}, 'container-small',
        ${options.status ?? "running"}, ${`${label}.lab.example.test`}, 1, 1024, 10,
        ${options.instancePassword ?? null},
        ${options.hostKeys === false ? null : `ssh-ed25519 ${randomBytes(32).toString("base64")}`},
        ${options.gatewayKey === false ? null : `SHA256:${randomBytes(32).toString("base64").replace(/=+$/, "")}`})`;
    return { id, handle: `web-alice-${hex.slice(0, 8)}` };
  }

  interface SessionOptions {
    requestId?: string | null;
    userId?: string | null;
    startedAt: string;
    ip?: string;
    outcome?: string;
  }

  async function insertSession(options: SessionOptions) {
    const id = randomUUID();
    await client`INSERT INTO ssh_gateway_sessions
      (id, started_at, authed_at, client_ip, client_port, target, request_id, user_id,
       auth_method, outcome, auth_failures, bytes_in, bytes_out)
      VALUES (${id}, ${options.startedAt}, ${options.startedAt}, ${options.ip ?? "198.51.100.7"}, 50022,
        'web-alice-01234567', ${options.requestId ?? null}, ${options.userId ?? null},
        'password', ${options.outcome ?? "closed"}, 1, 5000000000, 42)`;
    return id;
  }

  beforeAll(async () => {
    admin = postgres(databaseUrl!, { max: 1 });
    await admin.unsafe(`CREATE SCHEMA ${namespace}`);
    client = postgres(databaseUrl!, {
      connection: { search_path: namespace },
      max: 8,
    });
    const dir = new URL("../migrations/", import.meta.url);
    const files = (await readdir(dir)).filter((f) => f.endsWith(".sql")).sort();
    for (const f of files) {
      await client.unsafe(await readFile(new URL(f, dir), "utf8"));
    }
    const db = drizzle(client, { schema });
    app = buildApp({ db, sshGatewayHost: GATEWAY_HOST });
    noGatewayApp = buildApp({ db, sshGatewayHost: null });
    [alice, bob, operator] = await Promise.all([
      login("alice"),
      login("bob"),
      login("operator"),
    ]);
  });

  afterEach(async () => {
    if (!client) return;
    await client`TRUNCATE ssh_gateway_sessions, ssh_gateway_bans, ssh_gateway_stats, service_domains, services, machine_execs, agent_messages, agent_conversations, provision_jobs, activity_events, server_requests`;
    if (fixtures.length > 0) {
      await client`DELETE FROM users WHERE id = ANY(${fixtures})`;
      fixtures = [];
    }
  });

  afterAll(async () => {
    if (app) await app.close();
    if (noGatewayApp) await noGatewayApp.close();
    if (client) await client.end();
    if (admin) {
      await admin.unsafe(`DROP SCHEMA IF EXISTS ${namespace} CASCADE`);
      await admin.end();
    }
  });

  describe("ServerRequest.sshGateway", () => {
    test("set only for running boxes with host keys and the gateway key", async () => {
      const enrolled = await insertBox();
      const noHostKeys = await insertBox({ hostKeys: false });
      const noGatewayKey = await insertBox({ gatewayKey: false });
      const stopped = await insertBox({ status: "stopped" });
      const provisioning = await insertBox({ status: "provisioning" });
      const dashboard = (
        await app.inject({ url: "/api/dashboard", headers: { cookie: alice } })
      ).json<DashboardResponse>();
      const gatewayOf = (id: string) =>
        dashboard.requests.find((r) => r.id === id)?.sshGateway;
      expect(gatewayOf(enrolled.id)).toEqual({
        host: GATEWAY_HOST,
        user: enrolled.handle,
      });
      for (const box of [noHostKeys, noGatewayKey, stopped, provisioning])
        expect(gatewayOf(box.id)).toBeNull();
    });

    test("null when the panel has no gateway host", async () => {
      const enrolled = await insertBox();
      const dashboard = (
        await noGatewayApp.inject({
          url: "/api/dashboard",
          headers: { cookie: alice },
        })
      ).json<DashboardResponse>();
      expect(
        dashboard.requests.find((r) => r.id === enrolled.id)?.sshGateway,
      ).toBeNull();
    });
  });

  describe("POST /api/requests/:id/ssh-password", () => {
    const reset = (id: string, cookie?: string) =>
      app.inject({
        method: "POST",
        url: `/api/requests/${id}/ssh-password`,
        headers: cookie ? { cookie } : {},
      });
    const stored = async (id: string) =>
      (
        await client<
          {
            ssh_password_hash: string | null;
            instance_password: string | null;
          }[]
        >`SELECT ssh_password_hash, instance_password FROM server_requests WHERE id = ${id}`
      )[0]!;

    test("returns a new password once, stores only its sha256 and clears the unread one", async () => {
      const box = await insertBox({ instancePassword: randomUUID() });
      const first = await reset(box.id, alice);
      expect(first.statusCode).toBe(200);
      expect(first.headers["cache-control"]).toBe("no-store");
      const { password } = first.json<SshPasswordResponse>();
      expect(password).toMatch(/^[A-Za-z0-9_-]{24}$/);
      const row = await stored(box.id);
      expect(row.ssh_password_hash).toBe(
        createHash("sha256").update(password).digest("hex"),
      );
      expect(row.instance_password).toBeNull();
      // The one-read credentials route has nothing left to reveal.
      const credentials = await app.inject({
        url: `/api/requests/${box.id}/credentials`,
        headers: { cookie: alice },
      });
      expect(credentials.statusCode).toBe(200);
      expect(credentials.json()).toEqual({ password: null });
      const events = await client<
        { action: string; actor_name: string }[]
      >`SELECT action, actor_name FROM activity_events WHERE request_id = ${box.id}`;
      expect(events).toEqual([
        { action: "ssh_password_reset", actor_name: "Alice Chen" },
      ]);

      const second = await reset(box.id, alice);
      expect(second.statusCode).toBe(200);
      const next = second.json<SshPasswordResponse>().password;
      expect(next).not.toBe(password);
      expect((await stored(box.id)).ssh_password_hash).toBe(
        createHash("sha256").update(next).digest("hex"),
      );
    });

    test("stopped boxes can reset too", async () => {
      const box = await insertBox({ status: "stopped" });
      expect((await reset(box.id, alice)).statusCode).toBe(200);
    });

    test("owner only: others get 404, anonymous 401, and nothing changes", async () => {
      const box = await insertBox({ instancePassword: randomUUID() });
      const before = await stored(box.id);
      for (const cookie of [bob, operator]) {
        const denied = await reset(box.id, cookie);
        expect(denied.statusCode).toBe(404);
        expect(denied.json().code).toBe("not_found");
      }
      expect((await reset(box.id)).statusCode).toBe(401);
      expect((await reset(randomUUID(), alice)).statusCode).toBe(404);
      expect((await reset("not-a-uuid", alice)).statusCode).toBe(400);
      expect(await stored(box.id)).toEqual(before);
    });

    test("pending accounts get AccountPending", async () => {
      const member = await createMember("pending");
      const box = await insertBox({ ownerId: member.id });
      const blocked = await reset(box.id, member.cookie);
      expect(blocked.statusCode).toBe(403);
      expect(blocked.json().code).toBe("AccountPending");
      expect((await stored(box.id)).ssh_password_hash).toBeNull();
    });

    test("deleted boxes are 404; requests without a built box are refused", async () => {
      const deleted = await insertBox({ status: "deleted" });
      expect((await reset(deleted.id, alice)).statusCode).toBe(404);
      // approved/provisioning: the worker's provision write would overwrite
      // a reset password, so it must not be handed out yet.
      for (const status of [
        "pending_approval",
        "rejected",
        "approved",
        "provisioning",
      ]) {
        const box = await insertBox({ status, instancePassword: randomUUID() });
        const refused = await reset(box.id, alice);
        expect(refused.statusCode).toBe(409);
        expect(refused.json().code).toBe("conflict");
        const row = await stored(box.id);
        expect(row.ssh_password_hash).toBeNull();
        expect(row.instance_password).not.toBeNull();
      }
    });
  });

  describe("GET /api/requests/:id/ssh-sessions", () => {
    const list = (id: string, cookie?: string) =>
      app.inject({
        url: `/api/requests/${id}/ssh-sessions`,
        headers: cookie ? { cookie } : {},
      });

    test("owner and operator see the newest 50 for that box only", async () => {
      const box = await insertBox();
      const other = await insertBox();
      const base = Date.UTC(2026, 0, 1);
      for (let i = 0; i < 55; i++)
        await insertSession({
          requestId: box.id,
          userId: "alice",
          startedAt: new Date(base + i * 60_000).toISOString(),
        });
      await insertSession({
        requestId: other.id,
        userId: "alice",
        startedAt: new Date(base + 999 * 60_000).toISOString(),
      });
      for (const cookie of [alice, operator]) {
        const response = await list(box.id, cookie);
        expect(response.statusCode).toBe(200);
        const { sessions } = response.json<SshGatewaySessionsResponse>();
        expect(sessions).toHaveLength(50);
        expect(sessions.every((s) => s.requestId === box.id)).toBe(true);
        expect(sessions[0]!.startedAt).toBe(
          new Date(base + 54 * 60_000).toISOString(),
        );
        expect(sessions[49]!.startedAt).toBe(
          new Date(base + 5 * 60_000).toISOString(),
        );
        // Byte counters beyond 32 bits survive as numbers.
        expect(sessions[0]).toMatchObject({
          clientIp: "198.51.100.7",
          clientPort: 50022,
          authMethod: "password",
          outcome: "closed",
          authFailures: 1,
          bytesIn: 5_000_000_000,
          bytesOut: 42,
        });
      }
    });

    test("others get 404, anonymous 401, deleted boxes 404", async () => {
      const box = await insertBox();
      expect((await list(box.id, bob)).statusCode).toBe(404);
      expect((await list(box.id)).statusCode).toBe(401);
      const deleted = await insertBox({ status: "deleted" });
      expect((await list(deleted.id, alice)).statusCode).toBe(404);
    });
  });

  describe("GET /api/admin/ssh/sessions", () => {
    const list = (query: string, cookie: string = operator) =>
      app.inject({
        url: `/api/admin/ssh/sessions${query}`,
        headers: { cookie },
      });

    test("filters by request, user and ip/cidr, newest first", async () => {
      const box = await insertBox();
      const a = await insertSession({
        requestId: box.id,
        userId: "alice",
        startedAt: "2026-02-01T00:00:01Z",
        ip: "203.0.113.5",
      });
      const b = await insertSession({
        requestId: null,
        userId: "bob",
        startedAt: "2026-02-01T00:00:02Z",
        ip: "2001:db8:1:2::9",
      });
      const c = await insertSession({
        requestId: box.id,
        userId: null,
        startedAt: "2026-02-01T00:00:03Z",
        ip: "203.0.113.200",
        outcome: "auth_failed",
      });
      const ids = async (query: string) => {
        const response = await list(query);
        expect(response.statusCode).toBe(200);
        return response
          .json<AdminSshSessionsResponse>()
          .sessions.map((s) => s.id);
      };
      expect(await ids("")).toEqual([c, b, a]);
      expect(await ids(`?requestId=${box.id}`)).toEqual([c, a]);
      expect(await ids("?userId=bob")).toEqual([b]);
      expect(await ids("?ip=203.0.113.5")).toEqual([a]);
      expect(await ids(`?ip=${encodeURIComponent("203.0.113.0/24")}`)).toEqual([
        c,
        a,
      ]);
      expect(
        await ids(`?ip=${encodeURIComponent("2001:db8:1:2::/64")}`),
      ).toEqual([b]);
      expect(await ids(`?requestId=${box.id}&userId=alice`)).toEqual([a]);
    });

    test("keyset pages cover every row once, even within one millisecond", async () => {
      const inserted: string[] = [];
      // Same millisecond, different microseconds, plus exact ties on started_at.
      for (const micros of ["001", "002", "002", "003", "004", "004", "005"])
        inserted.push(
          await insertSession({
            requestId: null,
            userId: "alice",
            startedAt: `2026-03-01T00:00:00.123${micros}Z`,
          }),
        );
      const seen: string[] = [];
      let before: string | null = null;
      let pages = 0;
      do {
        const query: string = `?limit=2${before ? `&before=${before}` : ""}`;
        const response = await list(query);
        expect(response.statusCode).toBe(200);
        const page = response.json<AdminSshSessionsResponse>();
        seen.push(...page.sessions.map((s) => s.id));
        before = page.nextBefore;
        pages += 1;
      } while (before !== null && pages < 10);
      expect(pages).toBe(4);
      expect(seen).toHaveLength(inserted.length);
      expect(new Set(seen)).toEqual(new Set(inserted));
      const all = (await list("?limit=200")).json<AdminSshSessionsResponse>();
      expect(all.sessions.map((s) => s.id)).toEqual(seen);
      expect(all.nextBefore).toBeNull();
    });

    test("operator only, and bad queries are 400", async () => {
      expect((await list("", alice)).statusCode).toBe(403);
      expect(
        (await app.inject({ url: "/api/admin/ssh/sessions" })).statusCode,
      ).toBe(401);
      for (const query of [
        "?limit=201",
        "?limit=0",
        "?ip=not-an-ip",
        "?ip=10.0.0.0%2F33",
        "?requestId=nope",
        "?before=garbage",
        `?before=${Buffer.from(`2026-01-01T00:00:00.000Z|${randomUUID()}`).toString("base64url")}`,
        // Well-formed but impossible instants that Postgres would reject.
        ...[
          "2026-02-31T00:00:00.000000Z",
          "0000-01-01T00:00:00.000000Z",
          "2026-01-01T24:00:00.000000Z",
          "2026-12-31T23:59:60.000000Z",
        ].map(
          (at) =>
            `?before=${Buffer.from(`${at}|${randomUUID()}`).toString("base64url")}`,
        ),
        "?unknown=1",
      ])
        expect((await list(query)).statusCode).toBe(400);
    });
  });

  describe("/api/admin/ssh/bans", () => {
    const create = (payload: unknown, cookie: string = operator) =>
      app.inject({
        method: "POST",
        url: "/api/admin/ssh/bans",
        headers: { cookie },
        payload: payload as Record<string, unknown>,
      });
    const lift = (id: string, cookie: string = operator) =>
      app.inject({
        method: "POST",
        url: `/api/admin/ssh/bans/${id}/lift`,
        headers: { cookie },
      });
    const listBans = async (query = "") => {
      const response = await app.inject({
        url: `/api/admin/ssh/bans${query}`,
        headers: { cookie: operator },
      });
      expect(response.statusCode).toBe(200);
      return response.json<SshGatewayBansResponse>().bans;
    };

    test("ip bans store the network address", async () => {
      const cases: [string, string][] = [
        ["203.0.113.77/24", "203.0.113.0/24"],
        ["198.51.100.9", "198.51.100.9/32"],
        ["2001:db8:aa:bb:1:2:3:4/64", "2001:db8:aa:bb::/64"],
        ["2001:db8::1", "2001:db8::1/128"],
      ];
      for (const [input, cidr] of cases) {
        const started = Date.now();
        const response = await create({
          scope: "ip",
          cidr: input,
          minutes: 90,
          reason: "  scanner  ",
        });
        expect(response.statusCode).toBe(201);
        const ban = response.json<SshGatewayBan>();
        expect(ban).toMatchObject({
          scope: "ip",
          cidr,
          requestId: null,
          reason: "scanner",
          failures: 0,
          strike: 1,
          createdBy: "operator",
          liftedAt: null,
          liftedBy: null,
          active: true,
        });
        const ttl = Date.parse(ban.expiresAt) - Date.parse(ban.createdAt);
        expect(ttl).toBe(90 * 60_000);
        expect(Date.parse(ban.createdAt)).toBeGreaterThan(started - 60_000);
      }
    });

    test("password bans need an existing box", async () => {
      const box = await insertBox();
      const response = await create({
        scope: "password",
        requestId: box.id,
        minutes: 1,
        reason: "guessing",
      });
      expect(response.statusCode).toBe(201);
      expect(response.json<SshGatewayBan>()).toMatchObject({
        scope: "password",
        cidr: null,
        requestId: box.id,
        active: true,
      });
      const missing = await create({
        scope: "password",
        requestId: randomUUID(),
        minutes: 1,
        reason: "guessing",
      });
      expect(missing.statusCode).toBe(404);
      const deleted = await insertBox({ status: "deleted" });
      expect(
        (
          await create({
            scope: "password",
            requestId: deleted.id,
            minutes: 1,
            reason: "guessing",
          })
        ).statusCode,
      ).toBe(404);
    });

    test("invalid bodies are 400 and create nothing", async () => {
      const box = await insertBox();
      const ip = { scope: "ip", cidr: "192.0.2.1", minutes: 5, reason: "x" };
      for (const payload of [
        { ...ip, minutes: 0 },
        { ...ip, minutes: 43_201 },
        { ...ip, minutes: 1.5 },
        { ...ip, reason: "" },
        { ...ip, reason: "   " },
        { ...ip, reason: "r".repeat(201) },
        { ...ip, cidr: "nope" },
        { ...ip, cidr: "10.0.0.0/33" },
        { ...ip, cidr: "2001:db8::/129" },
        { ...ip, cidr: "10.0.0.0/08" },
        { ...ip, cidr: "::ffff:192.0.2.1" },
        { ...ip, cidr: "fe80::1%eth0" },
        { ...ip, requestId: box.id },
        { scope: "password", cidr: "192.0.2.1", minutes: 5, reason: "x" },
        { scope: "password", requestId: "nope", minutes: 5, reason: "x" },
        { scope: "everything", minutes: 5, reason: "x" },
      ])
        expect((await create(payload)).statusCode).toBe(400);
      expect(
        (await create({ ...ip, minutes: 43_200, reason: "r".repeat(200) }))
          .statusCode,
      ).toBe(201);
      expect(await listBans("?state=all")).toHaveLength(1);
    });

    test("list shows active bans by default and every ban with state=all", async () => {
      const active = (
        await create({
          scope: "ip",
          cidr: "192.0.2.0/24",
          minutes: 60,
          reason: "a",
        })
      ).json<SshGatewayBan>();
      const lifted = (
        await create({
          scope: "ip",
          cidr: "192.0.2.9",
          minutes: 60,
          reason: "b",
        })
      ).json<SshGatewayBan>();
      expect((await lift(lifted.id)).statusCode).toBe(200);
      const [expired] = await client<
        { id: string }[]
      >`INSERT INTO ssh_gateway_bans
        (scope, cidr, reason, failures, strike, created_by, created_at, expires_at)
        VALUES ('ip', '198.51.100.0/24', 'auto', 30, 2, 'gateway',
          now() - interval '2 hours', now() - interval '1 hour')
        RETURNING id::text`;
      expect((await listBans()).map((b) => b.id)).toEqual([active.id]);
      expect((await listBans("?state=active")).map((b) => b.id)).toEqual([
        active.id,
      ]);
      const all = await listBans("?state=all");
      expect(new Set(all.map((b) => b.id))).toEqual(
        new Set([active.id, lifted.id, expired!.id]),
      );
      const byId = new Map(all.map((b) => [b.id, b]));
      expect(byId.get(active.id)?.active).toBe(true);
      expect(byId.get(lifted.id)?.active).toBe(false);
      expect(byId.get(expired!.id)).toMatchObject({
        active: false,
        createdBy: "gateway",
        failures: 30,
        strike: 2,
      });
      const bad = await app.inject({
        url: "/api/admin/ssh/bans?state=expired",
        headers: { cookie: operator },
      });
      expect(bad.statusCode).toBe(400);
    });

    test("lift ends a ban; lifting again keeps the first lift", async () => {
      const ban = (
        await create({
          scope: "ip",
          cidr: "192.0.2.1",
          minutes: 60,
          reason: "x",
        })
      ).json<SshGatewayBan>();
      const first = await lift(ban.id);
      expect(first.statusCode).toBe(200);
      const lifted = first.json<SshGatewayBan>();
      expect(lifted).toMatchObject({
        id: ban.id,
        liftedBy: "operator",
        active: false,
      });
      expect(lifted.liftedAt).not.toBeNull();
      const second = await lift(ban.id);
      expect(second.statusCode).toBe(200);
      expect(second.json<SshGatewayBan>()).toEqual(lifted);
      const [row] = await client<
        { lifted_ms: string; lifted_by: string }[]
      >`SELECT (extract(epoch FROM lifted_at) * 1000)::text AS lifted_ms, lifted_by
        FROM ssh_gateway_bans WHERE id = ${ban.id}`;
      expect(row!.lifted_by).toBe("operator");
      expect(
        Math.abs(Number(row!.lifted_ms) - Date.parse(lifted.liftedAt!)),
      ).toBeLessThan(1);
      expect((await lift("999999")).statusCode).toBe(404);
      expect((await lift("abc")).statusCode).toBe(400);
      expect((await lift("0")).statusCode).toBe(400);
      // Ids past MAX_SAFE_INTEGER would round to another ban's id.
      expect((await lift("9007199254740992")).statusCode).toBe(400);
      expect((await lift("12345678901234567")).statusCode).toBe(400);
      expect((await lift(String(Number.MAX_SAFE_INTEGER))).statusCode).toBe(
        404,
      );
    });

    test("operator only", async () => {
      const ban = (
        await create({
          scope: "ip",
          cidr: "192.0.2.1",
          minutes: 60,
          reason: "x",
        })
      ).json<SshGatewayBan>();
      for (const cookie of [alice, bob]) {
        expect(
          (
            await create(
              { scope: "ip", cidr: "192.0.2.2", minutes: 60, reason: "x" },
              cookie,
            )
          ).statusCode,
        ).toBe(403);
        expect((await lift(ban.id, cookie)).statusCode).toBe(403);
        expect(
          (
            await app.inject({
              url: "/api/admin/ssh/bans",
              headers: { cookie },
            })
          ).statusCode,
        ).toBe(403);
      }
      expect(
        (await app.inject({ url: "/api/admin/ssh/bans" })).statusCode,
      ).toBe(401);
      expect((await listBans("?state=all")).map((b) => b.id)).toEqual([ban.id]);
      expect((await listBans())[0]?.active).toBe(true);
    });
  });

  describe("GET /api/admin/ssh/stats", () => {
    const stats = async (query: string, cookie: string = operator) =>
      app.inject({ url: `/api/admin/ssh/stats${query}`, headers: { cookie } });

    test("sums minutes per UTC hour, zero-filled, oldest first", async () => {
      const [{ ms }] = (await client<{ ms: string }[]>`
        SELECT (extract(epoch FROM date_trunc('hour', now(), 'UTC')) * 1000)::bigint::text AS ms`) as [
        { ms: string },
      ];
      const hour = Number(ms);
      const at = (hoursAgo: number, minute: number) =>
        new Date(hour - hoursAgo * 3_600_000 + minute * 60_000).toISOString();
      const insert = (
        minute: string,
        connections: number,
        authFailed: number,
      ) =>
        client`INSERT INTO ssh_gateway_stats (minute, connections, auth_failed, bans_created)
          VALUES (${minute}, ${connections}, ${authFailed}, 1)`;
      await insert(at(1, 0), 3, 1);
      await insert(at(1, 59), 4, 2);
      await insert(at(2, 30), 10, 0);
      await insert(at(10, 5), 100, 0);

      const response = await stats("?hours=4");
      expect(response.statusCode).toBe(200);
      const rows = response.json<SshGatewayStatsResponse>().stats;
      expect(rows).toHaveLength(4);
      for (let i = 1; i < rows.length; i++)
        expect(Date.parse(rows[i]!.hour) - Date.parse(rows[i - 1]!.hour)).toBe(
          3_600_000,
        );
      const byHour = new Map(rows.map((r) => [r.hour, r]));
      expect(byHour.get(at(1, 0))).toEqual({
        hour: at(1, 0),
        connections: 7,
        rejectedBanned: 0,
        rejectedBusy: 0,
        handshakeFailed: 0,
        unknownTarget: 0,
        authFailed: 3,
        rateLimited: 0,
        policyDenied: 0,
        upstreamFailed: 0,
        sessionsOpened: 0,
        bansCreated: 2,
        droppedEvents: 0,
      });
      expect(byHour.get(at(2, 0))?.connections).toBe(10);
      expect(rows.reduce((sum, r) => sum + r.connections, 0)).toBe(17);

      const day = (await stats("")).json<SshGatewayStatsResponse>().stats;
      expect(day).toHaveLength(24);
      expect(day.reduce((sum, r) => sum + r.connections, 0)).toBe(117);
    });

    test("operator only, hours bounded to 1..168", async () => {
      expect((await stats("", alice)).statusCode).toBe(403);
      expect((await stats("?hours=0")).statusCode).toBe(400);
      expect((await stats("?hours=169")).statusCode).toBe(400);
      expect(
        (await stats("?hours=168")).json<SshGatewayStatsResponse>().stats,
      ).toHaveLength(168);
    });
  });
});
