import type {
  AccessTokenListResponse,
  AdminSshSessionsResponse,
  AgentConversation,
  AgentConversationSummary,
  ApprovalResponse,
  AccessToken,
  CreatedAccessToken,
  CreateAccessTokenInput,
  CreateRequestInput,
  CreateSshGatewayBanInput,
  CredentialsResponse,
  DashboardResponse,
  DesktopSessionResponse,
  Plan,
  ServerRequest,
  SessionResponse,
  SuggestBody,
  Suggestion,
  CreateServiceInput,
  GameConfigInput,
  GameConfigResponse,
  ManagedService,
  ServiceAction,
  ServiceListResponse,
  ServiceLogs,
  SshGatewayBan,
  SshGatewayBansResponse,
  SshGatewaySessionsResponse,
  SshGatewayStatsResponse,
  SshPasswordResponse,
  VerifyServiceDomainResponse,
  ServiceDomain,
} from "@homehost/shared";

export interface AdminSshSessionsParams {
  requestId?: string;
  userId?: string;
  ip?: string;
  before?: string;
  limit?: number;
}

/**
 * Error surfaced by every API call. `status` is the HTTP status, or 0 when the
 * request never reached the API (network/DNS/proxy failure). `code` mirrors the
 * server `code` field ("invalid" | "unauthorized" | "forbidden" | "not_found" |
 * "conflict" | "quota" | ...), or "network" for transport failures.
 */
export class ApiError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
  }
}

export function isApiError(error: unknown): error is ApiError {
  return error instanceof ApiError;
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  let response: Response;
  try {
    response = await fetch(path, { credentials: "same-origin", ...init });
  } catch {
    throw new ApiError(
      0,
      "network",
      "Network error — the API did not respond.",
    );
  }
  if (!response.ok) {
    let message = `Request failed with status ${response.status}.`;
    let code = "unknown";
    try {
      const body: unknown = await response.json();
      if (body && typeof body === "object") {
        const record = body as Record<string, unknown>;
        if (typeof record.error === "string" && record.error.length > 0)
          message = record.error;
        if (typeof record.code === "string" && record.code.length > 0)
          code = record.code;
      }
    } catch {
      // Not JSON (or unreadable) — keep the status-based fallback message.
    }
    throw new ApiError(response.status, code, message);
  }
  if (response.status === 204) return undefined as T;
  return (await response.json()) as T;
}

const jsonHeaders = { "Content-Type": "application/json" };

export const api = {
  createConversation: (text: string): Promise<AgentConversation> =>
    request("/api/agent/conversations", {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify({ text }),
    }),
  listConversations: (): Promise<AgentConversationSummary[]> =>
    request("/api/agent/conversations"),
  getConversation: (id: string): Promise<AgentConversation> =>
    request(`/api/agent/conversations/${encodeURIComponent(id)}`),
  agentTurn: (id: string, text?: string): Promise<AgentConversation> =>
    request(`/api/agent/conversations/${encodeURIComponent(id)}/turns`, {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify(text === undefined ? {} : { text }),
    }),

  getSession: (): Promise<SessionResponse> => request("/api/session"),

  switchPersona: (personaId: string): Promise<SessionResponse> =>
    request("/api/demo/session", {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify({ personaId }),
    }),

  logout: (): Promise<{ ok: true }> =>
    request("/api/session", { method: "DELETE" }),

  getPlans: (): Promise<Plan[]> => request("/api/plans"),

  /** Build the server is deploying now (static file, not an API route). */
  getDeployedVersion: (): Promise<{ version: string }> =>
    request("/version.json", { cache: "no-store" }),

  getDashboard: (): Promise<DashboardResponse> => request("/api/dashboard"),

  listAccessTokens: (): Promise<AccessTokenListResponse> =>
    request("/api/access-tokens"),

  createAccessToken: (
    input: CreateAccessTokenInput,
  ): Promise<CreatedAccessToken> =>
    request("/api/access-tokens", {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify(input),
    }),

  revokeAccessToken: (id: string): Promise<AccessToken> =>
    request(`/api/access-tokens/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),

  createRequest: (input: CreateRequestInput): Promise<ServerRequest> =>
    request("/api/requests", {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify(input),
    }),

  suggest: (body: SuggestBody): Promise<Suggestion> =>
    request("/api/concierge/suggest", {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify(body),
    }),

  cancelRequest: (id: string): Promise<{ ok: true }> =>
    request(`/api/requests/${encodeURIComponent(id)}`, { method: "DELETE" }),

  stopInstance: (id: string): Promise<ServerRequest> =>
    request(`/api/requests/${encodeURIComponent(id)}/stop`, {
      method: "POST",
    }),

  startInstance: (id: string): Promise<ServerRequest> =>
    request(`/api/requests/${encodeURIComponent(id)}/start`, {
      method: "POST",
    }),
  retryProvision: (id: string): Promise<ServerRequest> =>
    request(`/api/requests/${encodeURIComponent(id)}/retry`, {
      method: "POST",
    }),

  retrySetup: (id: string): Promise<ServerRequest> =>
    request(`/api/requests/${encodeURIComponent(id)}/setup/retry`, {
      method: "POST",
    }),

  getCredentials: (id: string): Promise<CredentialsResponse> =>
    request(`/api/requests/${encodeURIComponent(id)}/credentials`),

  resetSshPassword: (id: string): Promise<SshPasswordResponse> =>
    request(`/api/requests/${encodeURIComponent(id)}/ssh-password`, {
      method: "POST",
    }),

  getRequestSshSessions: (id: string): Promise<SshGatewaySessionsResponse> =>
    request(`/api/requests/${encodeURIComponent(id)}/ssh-sessions`),

  listAdminSshBans: (
    state: "active" | "all" = "active",
  ): Promise<SshGatewayBansResponse> =>
    request(`/api/admin/ssh/bans?state=${encodeURIComponent(state)}`),

  createAdminSshBan: (
    input: CreateSshGatewayBanInput,
  ): Promise<SshGatewayBan> =>
    request("/api/admin/ssh/bans", {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify(input),
    }),

  liftAdminSshBan: (id: string): Promise<SshGatewayBan> =>
    request(`/api/admin/ssh/bans/${encodeURIComponent(id)}/lift`, {
      method: "POST",
    }),

  listAdminSshSessions: (
    params?: AdminSshSessionsParams,
  ): Promise<AdminSshSessionsResponse> => {
    const search = new URLSearchParams();
    if (params?.requestId) search.set("requestId", params.requestId);
    if (params?.userId) search.set("userId", params.userId);
    if (params?.ip) search.set("ip", params.ip);
    if (params?.before) search.set("before", params.before);
    if (params?.limit !== undefined) search.set("limit", String(params.limit));
    const query = search.toString();
    return request(
      query ? `/api/admin/ssh/sessions?${query}` : "/api/admin/ssh/sessions",
    );
  },

  getAdminSshStats: (hours = 24): Promise<SshGatewayStatsResponse> =>
    request(`/api/admin/ssh/stats?hours=${encodeURIComponent(String(hours))}`),

  getDesktopSession: (id: string): Promise<DesktopSessionResponse> =>
    request(`/api/requests/${encodeURIComponent(id)}/desktop`),
  getInstances: (): Promise<ApprovalResponse> => request("/api/instances"),

  getApprovals: (): Promise<ApprovalResponse> => request("/api/approvals"),

  decide: (
    id: string,
    decision: "approve" | "reject",
    reason: string,
  ): Promise<ServerRequest> =>
    request(`/api/requests/${encodeURIComponent(id)}/decision`, {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify({ decision, reason }),
    }),

  listServices: (requestId: string): Promise<ServiceListResponse> =>
    request(`/api/requests/${encodeURIComponent(requestId)}/services`),

  createService: (
    requestId: string,
    body: CreateServiceInput,
  ): Promise<ManagedService> =>
    request(`/api/requests/${encodeURIComponent(requestId)}/services`, {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify(body),
    }),

  setServiceEnv: (
    serviceId: string,
    values: Record<string, string>,
  ): Promise<ManagedService> =>
    request(`/api/services/${encodeURIComponent(serviceId)}/env`, {
      method: "PUT",
      headers: jsonHeaders,
      body: JSON.stringify({ values }),
    }),

  serviceAction: (
    serviceId: string,
    action: ServiceAction,
  ): Promise<ManagedService> =>
    request(`/api/services/${encodeURIComponent(serviceId)}/actions`, {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify({ action }),
    }),

  getServiceLogs: (serviceId: string): Promise<ServiceLogs> =>
    request(`/api/services/${encodeURIComponent(serviceId)}/logs`),

  setServicePort: (
    serviceId: string,
    port: number | null,
  ): Promise<ManagedService> =>
    request(`/api/services/${encodeURIComponent(serviceId)}/port`, {
      method: "PUT",
      headers: jsonHeaders,
      body: JSON.stringify({ port }),
    }),

  addServiceDomain: (
    serviceId: string,
    hostname: string,
  ): Promise<ServiceDomain> =>
    request(`/api/services/${encodeURIComponent(serviceId)}/domains`, {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify({ hostname }),
    }),

  verifyServiceDomain: (
    serviceId: string,
    domainId: string,
  ): Promise<VerifyServiceDomainResponse> =>
    request(
      `/api/services/${encodeURIComponent(serviceId)}/domains/${encodeURIComponent(domainId)}/verify`,
      { method: "POST" },
    ),

  deleteServiceDomain: async (
    serviceId: string,
    domainId: string,
  ): Promise<void> => {
    await request<unknown>(
      `/api/services/${encodeURIComponent(serviceId)}/domains/${encodeURIComponent(domainId)}`,
      { method: "DELETE" },
    );
  },

  deleteService: async (serviceId: string): Promise<void> => {
    await request<unknown>(`/api/services/${encodeURIComponent(serviceId)}`, {
      method: "DELETE",
    });
  },

  getGameConfig: (requestId: string): Promise<GameConfigResponse> =>
    request(`/api/requests/${encodeURIComponent(requestId)}/config`),

  setGameConfig: (
    requestId: string,
    body: GameConfigInput,
  ): Promise<GameConfigResponse> =>
    request(`/api/requests/${encodeURIComponent(requestId)}/config`, {
      method: "PUT",
      headers: jsonHeaders,
      body: JSON.stringify(body),
    }),
};
