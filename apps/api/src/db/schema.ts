import {
  bigint,
  boolean,
  char,
  cidr,
  check,
  customType,
  index,
  inet,
  integer,
  jsonb,
  pgTable,
  smallint,
  text,
  timestamp,
  uniqueIndex,
  uuid,
} from "drizzle-orm/pg-core";
import { sql } from "drizzle-orm";

export const users = pgTable(
  "users",
  {
    id: text("id").primaryKey(),
    name: text("name").notNull(),
    role: text("role").notNull(),
    tier: text("tier").notNull(),
    email: text("email").unique(),
    provider: text("provider"),
    providerSub: text("provider_sub"),
    accountStatus: text("account_status").notNull().default("pending"),
    technicalLevel: text("technical_level"),
    reviewedBy: text("reviewed_by"),
    reviewedAt: timestamp("reviewed_at", { withTimezone: true }),
  },
  (t) => [
    check("users_role_check", sql`${t.role} IN ('member','operator')`),
    check("users_tier_check", sql`${t.tier} IN ('nontechnical','technical')`),
    check(
      "users_account_status_check",
      sql`${t.accountStatus} IN ('pending','approved','rejected','suspended')`,
    ),
    check(
      "users_technical_level_check",
      sql`${t.technicalLevel} IS NULL OR ${t.technicalLevel} IN ('technical','non_technical')`,
    ),
  ],
);

export const sessions = pgTable(
  "sessions",
  {
    tokenHash: text("token_hash").primaryKey(),
    userId: text("user_id")
      .notNull()
      .references(() => users.id, { onDelete: "cascade" }),
    createdAt: timestamp("created_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
    expiresAt: timestamp("expires_at", { withTimezone: true }).notNull(),
  },
  (t) => [
    index("sessions_user_id_idx").on(t.userId),
    index("sessions_expires_at_idx").on(t.expiresAt),
  ],
);

export const serverRequests = pgTable(
  "server_requests",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    ownerId: text("owner_id")
      .notNull()
      .references(() => users.id),
    ownerName: text("owner_name").notNull(),
    name: text("name").notNull(),
    planId: text("plan_id").notNull(),
    status: text("status").notNull().default("pending_approval"),
    subdomain: text("subdomain").notNull().unique(),
    instanceName: text("instance_name").unique(),
    cpu: integer("cpu").notNull(),
    memoryMb: integer("memory_mb").notNull(),
    diskGb: integer("disk_gb").notNull(),
    decisionReason: text("decision_reason"),
    ipv4: text("ipv4"),
    sshPubkey: text("ssh_pubkey"),
    instancePassword: text("instance_password"),
    sshPort: integer("ssh_port"),
    ipv6: text("ipv6"),
    desktopEnv: text("desktop_env"),
    desktopHostname: text("desktop_hostname").unique(),
    desktopPort: integer("desktop_port"),
    // Persistent KasmVNC secret: the ONLY desktop credential. The panel never
    // sees it (proxy injects Basic auth from this column). Survives refresh;
    // never cleared on read (unlike instance_password, the one-read SSH
    // password, which signs in through the SSH gateway, never on the box).
    desktopPassword: text("desktop_password"),
    // Setup recipe (migration 0015): NULL recipe = plain Ubuntu, and then
    // setup_status is 'none'. eula_accepted_at records the owner's license
    // acceptance at request time.
    recipeId: text("recipe_id"),
    setupStatus: text("setup_status").notNull().default("none"),
    setupStep: text("setup_step"),
    setupError: text("setup_error"),
    eulaAcceptedAt: timestamp("eula_accepted_at", { withTimezone: true }),
    // Migration 0018: latest provision request -> box ready, in ms. Written
    // by the worker; null until built.
    buildMs: integer("build_ms"),
    // Migration 0024 (SSH gateway): sha256 hex of the box's SSH password,
    // checked by the gateway only; the box's own host keys ("type base64"
    // lines) and the fingerprint of the gateway key installed on it, both
    // written by the worker. The gateway routes only boxes with both.
    sshPasswordHash: text("ssh_password_hash"),
    sshHostKeys: text("ssh_host_keys"),
    sshGatewayKey: text("ssh_gateway_key"),
    // Migration 0025 (agent-managed machines): explicit box-level HTTP
    // exposure, one label under the panel base domain proxied to ipv4:port.
    webHostname: text("web_hostname"),
    webPort: integer("web_port"),
    createdAt: timestamp("created_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
    updatedAt: timestamp("updated_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
  },
  (t) => [
    check(
      "server_requests_ssh_password_hash_check",
      sql`${t.sshPasswordHash} IS NULL OR ${t.sshPasswordHash} ~ '^[0-9a-f]{64}$'`,
    ),
    check(
      "server_requests_status_check",
      sql`${t.status} IN ('pending_approval','approved','provisioning','running','stopped','rejected','deleted')`,
    ),
    check("server_requests_cpu_check", sql`${t.cpu} > 0`),
    check("server_requests_memory_check", sql`${t.memoryMb} > 0`),
    check("server_requests_disk_check", sql`${t.diskGb} > 0`),
    check(
      "server_requests_recipe_id_check",
      sql`${t.recipeId} IS NULL OR ${t.recipeId} IN ('node','python','docker','code_server','minecraft_java','minecraft_bedrock','valheim')`,
    ),
    check(
      "server_requests_setup_status_check",
      sql`${t.setupStatus} IN ('none','pending','running','done','failed')`,
    ),
    check(
      "server_requests_setup_recipe_check",
      sql`(${t.recipeId} IS NULL) = (${t.setupStatus} = 'none')`,
    ),
    check(
      "server_requests_setup_step_check",
      sql`${t.setupStep} IS NULL OR ${t.setupStep} IN ('update_packages','install_java','download_minecraft','configure_minecraft','install_node','install_python','install_docker','start_service','wait_ready')`,
    ),
    check(
      "server_requests_web_pair_check",
      sql`(${t.webHostname} IS NULL) = (${t.webPort} IS NULL)`,
    ),
    check(
      "server_requests_web_port_check",
      sql`${t.webPort} IS NULL OR ${t.webPort} BETWEEN 1 AND 65535`,
    ),
    check(
      "server_requests_web_hostname_check",
      sql`${t.webHostname} IS NULL OR (length(${t.webHostname}) <= 253 AND ${t.webHostname} ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$')`,
    ),
    uniqueIndex("server_requests_web_hostname_unique")
      .on(t.webHostname)
      .where(sql`${t.webHostname} IS NOT NULL`),
    index("server_requests_owner_id_idx").on(t.ownerId),
    index("server_requests_status_idx").on(t.status),
    index("server_requests_owner_status_idx").on(t.ownerId, t.status),
    index("server_requests_created_at_idx").on(t.createdAt),
  ],
);

export const activityEvents = pgTable(
  "activity_events",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    requestId: uuid("request_id")
      .notNull()
      .references(() => serverRequests.id, { onDelete: "cascade" }),
    actorName: text("actor_name").notNull(),
    action: text("action").notNull(),
    serverName: text("server_name").notNull(),
    detail: text("detail"),
    // Migration 0019: set on the ready event that finished a build (worker).
    buildMs: integer("build_ms"),
    createdAt: timestamp("created_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
  },
  (t) => [
    check(
      "activity_events_action_check",
      sql`${t.action} IN ('requested','approved','rejected','deleted','provisioning','running','stopped','provision_failed','setup_started','setup_done','setup_failed','ssh_password_reset')`,
    ),
    index("activity_events_request_id_idx").on(t.requestId),
    index("activity_events_created_at_idx").on(t.createdAt),
  ],
);

export const invites = pgTable(
  "invites",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    email: text("email").notNull().unique(),
    tier: text("tier").notNull().default("nontechnical"),
    createdBy: text("created_by")
      .notNull()
      .references(() => users.id),
    usedAt: timestamp("used_at", { withTimezone: true }),
    createdAt: timestamp("created_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
  },
  (t) => [index("invites_email_idx").on(t.email)],
);

export const provisionJobs = pgTable(
  "provision_jobs",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    requestId: uuid("request_id")
      .notNull()
      .references(() => serverRequests.id, { onDelete: "cascade" }),
    action: text("action").notNull(),
    status: text("status").notNull().default("queued"),
    attempts: integer("attempts").notNull().default(0),
    lastError: text("last_error"),
    // Migration 0018: per-phase durations of the final attempt (worker).
    timings: jsonb("timings"),
    createdAt: timestamp("created_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
    updatedAt: timestamp("updated_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
  },
  (t) => [
    check(
      "provision_jobs_action_check",
      sql`${t.action} IN ('provision','teardown','stop','start','setup')`,
    ),
    check(
      "provision_jobs_status_check",
      sql`${t.status} IN ('queued','leased','done','failed')`,
    ),
    check("provision_jobs_attempts_check", sql`${t.attempts} >= 0`),
    uniqueIndex("provision_jobs_active_unique")
      .on(t.requestId, t.action)
      .where(sql`${t.status} IN ('queued','leased')`),
    index("provision_jobs_status_idx").on(t.status),
    index("provision_jobs_request_id_idx").on(t.requestId),
  ],
);

export const agentRuns = pgTable(
  "agent_runs",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    userId: text("user_id").references(() => users.id),
    kind: text("kind").notNull(),
    purpose: text("purpose").notNull(),
    refType: text("ref_type"),
    refId: text("ref_id"),
    status: text("status").notNull().default("running"),
    startedAt: timestamp("started_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
    finishedAt: timestamp("finished_at", { withTimezone: true }),
    metadata: jsonb("metadata")
      .notNull()
      .default(sql`'{}'::jsonb`),
  },
  (t) => [
    check(
      "agent_runs_kind_check",
      sql`${t.kind} IN ('site_build','site_edit','site_import','concierge','agent_chat','bench')`,
    ),
    check(
      "agent_runs_purpose_check",
      sql`${t.purpose} IN ('prod','bench','dev')`,
    ),
    check(
      "agent_runs_status_check",
      sql`${t.status} IN ('running','succeeded','failed','cancelled')`,
    ),
    index("agent_runs_user_id_started_at_idx").on(t.userId, t.startedAt),
  ],
);

export const llmCalls = pgTable(
  "llm_calls",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    agentRunId: uuid("agent_run_id").references(() => agentRuns.id),
    userId: text("user_id").references(() => users.id),
    purpose: text("purpose").notNull(),
    provider: text("provider").notNull(),
    model: text("model").notNull(),
    providerRequestId: text("provider_request_id"),
    promptHash: text("prompt_hash").notNull(),
    inputTokens: integer("input_tokens").notNull(),
    outputTokens: integer("output_tokens").notNull(),
    cachedInputTokens: integer("cached_input_tokens").notNull(),
    cacheWriteTokens: integer("cache_write_tokens").notNull(),
    costMicroUsd: bigint("cost_micro_usd", { mode: "bigint" }).notNull(),
    priceTableVersion: text("price_table_version").notNull(),
    latencyMs: integer("latency_ms").notNull(),
    status: text("status").notNull(),
    errorCode: text("error_code"),
    createdAt: timestamp("created_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
  },
  (t) => [
    check(
      "llm_calls_purpose_check",
      sql`${t.purpose} IN ('prod','bench','dev')`,
    ),
    check(
      "llm_calls_prompt_hash_check",
      sql`${t.promptHash} ~ '^[0-9a-f]{64}$'`,
    ),
    check("llm_calls_input_tokens_check", sql`${t.inputTokens} >= 0`),
    check("llm_calls_output_tokens_check", sql`${t.outputTokens} >= 0`),
    check(
      "llm_calls_cached_input_tokens_check",
      sql`${t.cachedInputTokens} >= 0`,
    ),
    check(
      "llm_calls_cache_write_tokens_check",
      sql`${t.cacheWriteTokens} >= 0`,
    ),
    check("llm_calls_cost_micro_usd_check", sql`${t.costMicroUsd} >= 0`),
    check("llm_calls_latency_ms_check", sql`${t.latencyMs} >= 0`),
    check("llm_calls_status_check", sql`${t.status} IN ('ok','error')`),
    index("llm_calls_user_id_created_at_idx").on(t.userId, t.createdAt),
    index("llm_calls_agent_run_id_idx").on(t.agentRunId),
    uniqueIndex("llm_calls_provider_request_unique")
      .on(t.provider, t.providerRequestId)
      .where(sql`${t.providerRequestId} IS NOT NULL`),
  ],
);

// Append-only, hash-chained; see docs/ledger.md. Rows are written only through
// domain/ledger.ts, which owns the hash formula and the append lock.
export const creditLedger = pgTable(
  "credit_ledger",
  {
    id: bigint("id", { mode: "bigint" })
      .primaryKey()
      .generatedAlwaysAsIdentity(),
    userId: text("user_id")
      .notNull()
      .references(() => users.id),
    delta: bigint("delta", { mode: "bigint" }).notNull(),
    balanceAfter: bigint("balance_after", { mode: "bigint" }).notNull(),
    reason: text("reason").notNull(),
    refType: text("ref_type"),
    refId: text("ref_id"),
    confirmId: uuid("confirm_id"),
    createdAt: timestamp("created_at", { withTimezone: true }).notNull(),
    prevHash: char("prev_hash", { length: 64 }).notNull(),
    hash: char("hash", { length: 64 }).notNull().unique(),
  },
  (t) => [
    check("credit_ledger_delta_check", sql`${t.delta} <> 0`),
    check("credit_ledger_balance_after_check", sql`${t.balanceAfter} >= 0`),
    check(
      "credit_ledger_reason_check",
      sql`${t.reason} IN ('purchase','usage','refund','grant','adjustment')`,
    ),
    check(
      "credit_ledger_prev_hash_check",
      sql`${t.prevHash} ~ '^[0-9a-f]{64}$'`,
    ),
    check("credit_ledger_hash_check", sql`${t.hash} ~ '^[0-9a-f]{64}$'`),
    index("credit_ledger_user_id_id_idx").on(t.userId, t.id),
  ],
);

// Historical IDs intentionally have no foreign keys: history survives even
// physical deletion/truncation of its request and owner. Contact is snapshotted.
export const ipAssignments = pgTable(
  "ip_assignments",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    requestId: uuid("request_id").notNull(),
    userId: text("user_id").notNull(),
    ownerName: text("owner_name").notNull(),
    ownerEmail: text("owner_email"),
    address: inet("address").notNull(),
    subdomain: text("subdomain").notNull(),
    prefix: text("prefix").notNull(),
    assignedAt: timestamp("assigned_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
    releasedAt: timestamp("released_at", { withTimezone: true }),
  },
  (t) => [
    check(
      "ip_assignments_release_check",
      sql`${t.releasedAt} IS NULL OR ${t.releasedAt} >= ${t.assignedAt}`,
    ),
    check(
      "ip_assignments_host_check",
      sql`masklen(${t.address}) = CASE family(${t.address}) WHEN 6 THEN 128 ELSE 32 END`,
    ),
    uniqueIndex("ip_assignments_open_address_unique")
      .on(t.address)
      .where(sql`${t.releasedAt} IS NULL`),
    index("ip_assignments_address_assigned_at_idx").on(t.address, t.assignedAt),
    index("ip_assignments_request_id_idx").on(t.requestId),
  ],
);

export const agentConversations = pgTable(
  "agent_conversations",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    userId: text("user_id")
      .notNull()
      .references(() => users.id, { onDelete: "cascade" }),
    title: text("title").notNull(),
    status: text("status").notNull().default("idle"),
    createdAt: timestamp("created_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
    updatedAt: timestamp("updated_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
  },
  (t) => [
    index("agent_conversations_owner_updated_idx").on(t.userId, t.updatedAt),
    check(
      "agent_conversations_status_check",
      sql`${t.status} IN ('pending','running','idle')`,
    ),
  ],
);

export const agentMessages = pgTable(
  "agent_messages",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    conversationId: uuid("conversation_id")
      .notNull()
      .references(() => agentConversations.id, { onDelete: "cascade" }),
    seq: integer("seq").notNull(),
    role: text("role").notNull(),
    content: text("content").notNull(),
    toolName: text("tool_name"),
    toolArgs: jsonb("tool_args"),
    toolResult: jsonb("tool_result"),
    requestId: uuid("request_id").references(() => serverRequests.id, {
      onDelete: "set null",
    }),
    dedupeKey: text("dedupe_key"),
    createdAt: timestamp("created_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
  },
  (t) => [
    uniqueIndex("agent_messages_conversation_seq_unique").on(
      t.conversationId,
      t.seq,
    ),
    uniqueIndex("agent_messages_conversation_dedupe_unique").on(
      t.conversationId,
      t.dedupeKey,
    ),
    index("agent_messages_request_idx").on(t.requestId),
  ],
);

const bytea = customType<{ data: Buffer; driverData: Buffer }>({
  dataType: () => "bytea",
});

// Migration 0020: agent bearer tokens. Only the sha256 of the secret is stored.
export const accessTokens = pgTable(
  "access_tokens",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    userId: text("user_id")
      .notNull()
      .references(() => users.id, { onDelete: "cascade" }),
    name: text("name").notNull(),
    tokenHash: text("token_hash").notNull().unique(),
    tokenHint: text("token_hint").notNull(),
    scopes: text("scopes").array().notNull(),
    machineIds: uuid("machine_ids").array(),
    expiresAt: timestamp("expires_at", { withTimezone: true }).notNull(),
    lastUsedAt: timestamp("last_used_at", { withTimezone: true }),
    revokedAt: timestamp("revoked_at", { withTimezone: true }),
    createdAt: timestamp("created_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
  },
  (t) => [index("access_tokens_user_created_idx").on(t.userId, t.createdAt)],
);

// Migration 0020: agent operations the host worker runs once through Incus.
export const machineExecs = pgTable(
  "machine_execs",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    requestId: uuid("request_id")
      .notNull()
      .references(() => serverRequests.id, { onDelete: "cascade" }),
    userId: text("user_id")
      .notNull()
      .references(() => users.id, { onDelete: "cascade" }),
    tokenId: uuid("token_id").references(() => accessTokens.id, {
      onDelete: "set null",
    }),
    op: text("op").notNull(),
    command: text("command"),
    cwd: text("cwd"),
    path: text("path"),
    input: bytea("input"),
    fileMode: integer("file_mode"),
    maxBytes: integer("max_bytes").notNull(),
    timeoutMs: integer("timeout_ms").notNull(),
    status: text("status").notNull().default("queued"),
    exitCode: integer("exit_code"),
    timedOut: boolean("timed_out").notNull().default(false),
    stdout: bytea("stdout"),
    stderr: bytea("stderr"),
    stdoutTruncated: boolean("stdout_truncated").notNull().default(false),
    stderrTruncated: boolean("stderr_truncated").notNull().default(false),
    error: text("error"),
    createdAt: timestamp("created_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
    startedAt: timestamp("started_at", { withTimezone: true }),
    finishedAt: timestamp("finished_at", { withTimezone: true }),
  },
  (t) => [
    check(
      "machine_execs_op_check",
      sql`${t.op} IN ('command','read_file','write_file')`,
    ),
    check(
      "machine_execs_status_check",
      sql`${t.status} IN ('queued','running','done','failed')`,
    ),
    index("machine_execs_active_idx")
      .on(t.createdAt)
      .where(sql`${t.status} IN ('queued','running')`),
    index("machine_execs_token_active_idx")
      .on(t.tokenId)
      .where(sql`${t.status} IN ('queued','running')`),
    index("machine_execs_panel_active_idx")
      .on(t.userId)
      .where(sql`${t.tokenId} IS NULL AND ${t.status} IN ('queued','running')`),
  ],
);

// Migration 0021: managed services. Env values are never stored; env_set holds
// only the names of keys that have a value on the box.
export const services = pgTable(
  "services",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    requestId: uuid("request_id")
      .notNull()
      .references(() => serverRequests.id, { onDelete: "cascade" }),
    userId: text("user_id")
      .notNull()
      .references(() => users.id, { onDelete: "cascade" }),
    name: text("name").notNull(),
    kind: text("kind").notNull(),
    templateId: text("template_id"),
    runtime: text("runtime").notNull(),
    repoUrl: text("repo_url"),
    repoRef: text("repo_ref"),
    files: jsonb("files").$type<{ path: string; content: string }[]>(),
    install: text("install"),
    startCommand: text("start_command").notNull(),
    envKeys: jsonb("env_keys")
      .$type<
        {
          key: string;
          secret: boolean;
          required: boolean;
          description: string;
        }[]
      >()
      .notNull()
      .default(sql`'[]'::jsonb`),
    envSet: text("env_set")
      .array()
      .notNull()
      .default(sql`'{}'`),
    status: text("status").notNull().default("draft"),
    error: text("error"),
    opExecId: uuid("op_exec_id"),
    deployedAt: timestamp("deployed_at", { withTimezone: true }),
    // Migration 0023: the app's listen port (null for bots) and its edge
    // hostname. The services_set_hostname trigger fills the hostname on
    // insert; the default only makes it optional for inserts here.
    port: integer("port"),
    hostname: text("hostname")
      .notNull()
      .default(sql`NULL`),
    createdAt: timestamp("created_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
    updatedAt: timestamp("updated_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
  },
  (t) => [
    uniqueIndex("services_request_name_unique").on(t.requestId, t.name),
    index("services_user_idx").on(t.userId),
    check(
      "services_name_check",
      sql`${t.name} ~ '^[a-z][a-z0-9-]{0,30}[a-z0-9]$'`,
    ),
    check("services_kind_check", sql`${t.kind} IN ('template','git','paste')`),
    check(
      "services_runtime_check",
      sql`${t.runtime} IN ('node','python','docker')`,
    ),
    check(
      "services_status_check",
      sql`${t.status} IN ('draft','deploying','running','stopped','failed')`,
    ),
  ],
);

// Migration 0023: custom domains for a service's web address.
export const serviceDomains = pgTable(
  "service_domains",
  {
    id: uuid("id").defaultRandom().primaryKey(),
    serviceId: uuid("service_id")
      .notNull()
      .references(() => services.id, { onDelete: "cascade" }),
    userId: text("user_id")
      .notNull()
      .references(() => users.id, { onDelete: "cascade" }),
    hostname: text("hostname").notNull(),
    verifyToken: text("verify_token").notNull(),
    status: text("status").notNull().default("pending"),
    verifiedAt: timestamp("verified_at", { withTimezone: true }),
    createdAt: timestamp("created_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
    updatedAt: timestamp("updated_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
  },
  (t) => [
    uniqueIndex("service_domains_user_hostname_key").on(t.userId, t.hostname),
    index("service_domains_service_idx").on(t.serviceId),
    uniqueIndex("service_domains_active_unique")
      .on(t.hostname)
      .where(sql`${t.status} = 'active'`),
    check(
      "service_domains_status_check",
      sql`${t.status} IN ('pending','active')`,
    ),
  ],
);

// Migration 0024: SSH gateway connection log, written only by the gateway.
// Metadata only. No FKs: rows outlive deleted boxes and users.
export const sshGatewaySessions = pgTable(
  "ssh_gateway_sessions",
  {
    id: uuid("id").primaryKey(),
    startedAt: timestamp("started_at", { withTimezone: true }).notNull(),
    authedAt: timestamp("authed_at", { withTimezone: true }),
    endedAt: timestamp("ended_at", { withTimezone: true }),
    clientIp: inet("client_ip").notNull(),
    clientPort: integer("client_port").notNull(),
    target: text("target").notNull(),
    requestId: uuid("request_id"),
    userId: text("user_id"),
    authMethod: text("auth_method"),
    keyFingerprint: text("key_fingerprint"),
    outcome: text("outcome").notNull(),
    authFailures: smallint("auth_failures").notNull().default(0),
    bytesIn: bigint("bytes_in", { mode: "number" }).notNull().default(0),
    bytesOut: bigint("bytes_out", { mode: "number" }).notNull().default(0),
    clientVersion: text("client_version"),
  },
  (t) => [
    check(
      "ssh_gateway_sessions_client_port_check",
      sql`${t.clientPort} BETWEEN 0 AND 65535`,
    ),
    check(
      "ssh_gateway_sessions_target_check",
      sql`length(${t.target}) BETWEEN 1 AND 64`,
    ),
    check(
      "ssh_gateway_sessions_auth_method_check",
      sql`${t.authMethod} IS NULL OR ${t.authMethod} IN ('publickey','password')`,
    ),
    check(
      "ssh_gateway_sessions_key_fingerprint_check",
      sql`${t.keyFingerprint} IS NULL OR length(${t.keyFingerprint}) <= 128`,
    ),
    check(
      "ssh_gateway_sessions_outcome_check",
      sql`${t.outcome} IN ('open','closed','interrupted','auth_failed','rate_limited','policy_denied','upstream_failed')`,
    ),
    check(
      "ssh_gateway_sessions_auth_failures_check",
      sql`${t.authFailures} >= 0`,
    ),
    check("ssh_gateway_sessions_bytes_in_check", sql`${t.bytesIn} >= 0`),
    check("ssh_gateway_sessions_bytes_out_check", sql`${t.bytesOut} >= 0`),
    check(
      "ssh_gateway_sessions_client_version_check",
      sql`${t.clientVersion} IS NULL OR length(${t.clientVersion}) <= 128`,
    ),
    index("ssh_gateway_sessions_started_brin").using("brin", t.startedAt),
    index("ssh_gateway_sessions_request_idx")
      .on(t.requestId, t.startedAt.desc())
      .where(sql`${t.requestId} IS NOT NULL`),
    index("ssh_gateway_sessions_user_idx")
      .on(t.userId, t.startedAt.desc())
      .where(sql`${t.userId} IS NOT NULL`),
    index("ssh_gateway_sessions_ip_idx").on(t.clientIp, t.startedAt.desc()),
    index("ssh_gateway_sessions_open_idx")
      .on(t.startedAt)
      .where(sql`${t.outcome} = 'open'`),
  ],
);

// Migration 0024: gateway bans. scope 'ip' closes connections from cidr
// before the handshake; scope 'password' locks password sign-in to one box.
// created_by is 'gateway' or the operator's users.id.
export const sshGatewayBans = pgTable(
  "ssh_gateway_bans",
  {
    id: bigint("id", { mode: "number" })
      .primaryKey()
      .generatedAlwaysAsIdentity(),
    scope: text("scope").notNull(),
    cidr: cidr("cidr"),
    requestId: uuid("request_id"),
    reason: text("reason").notNull(),
    failures: integer("failures").notNull().default(0),
    strike: smallint("strike").notNull().default(1),
    createdBy: text("created_by").notNull(),
    createdAt: timestamp("created_at", { withTimezone: true })
      .defaultNow()
      .notNull(),
    expiresAt: timestamp("expires_at", { withTimezone: true }).notNull(),
    liftedAt: timestamp("lifted_at", { withTimezone: true }),
    liftedBy: text("lifted_by"),
  },
  (t) => [
    check("ssh_gateway_bans_scope_check", sql`${t.scope} IN ('ip','password')`),
    check(
      "ssh_gateway_bans_reason_check",
      sql`length(${t.reason}) BETWEEN 1 AND 200`,
    ),
    check("ssh_gateway_bans_failures_check", sql`${t.failures} >= 0`),
    check("ssh_gateway_bans_strike_check", sql`${t.strike} >= 1`),
    check(
      "ssh_gateway_bans_check",
      sql`(${t.scope} = 'ip') = (${t.cidr} IS NOT NULL)`,
    ),
    check(
      "ssh_gateway_bans_check1",
      sql`(${t.scope} = 'password') = (${t.requestId} IS NOT NULL)`,
    ),
    check("ssh_gateway_bans_check2", sql`${t.expiresAt} > ${t.createdAt}`),
    index("ssh_gateway_bans_active_idx")
      .on(t.expiresAt)
      .where(sql`${t.liftedAt} IS NULL`),
    index("ssh_gateway_bans_cidr_idx")
      .using("gist", t.cidr.op("inet_ops"))
      .where(sql`${t.cidr} IS NOT NULL`),
  ],
);

// Migration 0024: per-minute gateway counters, including scanner traffic
// that never named a real target.
export const sshGatewayStats = pgTable(
  "ssh_gateway_stats",
  {
    minute: timestamp("minute", { withTimezone: true }).primaryKey(),
    connections: integer("connections").notNull().default(0),
    rejectedBanned: integer("rejected_banned").notNull().default(0),
    rejectedBusy: integer("rejected_busy").notNull().default(0),
    handshakeFailed: integer("handshake_failed").notNull().default(0),
    unknownTarget: integer("unknown_target").notNull().default(0),
    authFailed: integer("auth_failed").notNull().default(0),
    rateLimited: integer("rate_limited").notNull().default(0),
    policyDenied: integer("policy_denied").notNull().default(0),
    upstreamFailed: integer("upstream_failed").notNull().default(0),
    sessionsOpened: integer("sessions_opened").notNull().default(0),
    bansCreated: integer("bans_created").notNull().default(0),
    droppedEvents: integer("dropped_events").notNull().default(0),
  },
  (t) => [
    check(
      "ssh_gateway_stats_minute_check",
      sql`date_trunc('minute', ${t.minute}) = ${t.minute}`,
    ),
  ],
);
