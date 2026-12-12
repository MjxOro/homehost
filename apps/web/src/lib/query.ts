import {
  QueryClient,
  useMutation,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";
import { RECIPES } from "@homehost/shared";
import type {
  AgentConversation,
  CreateAccessTokenInput,
  CreateServiceInput,
  CreateSshGatewayBanInput,
  GameConfigInput,
  ManagedService,
  ServiceAction,
  ServiceListResponse,
  DashboardResponse,
  PortalUser,
  ServerRequest,
  SessionResponse,
} from "@homehost/shared";
import { api, ApiError, type AdminSshSessionsParams } from "./api";

export const queryKeys = {
  session: ["session"] as const,
  conversations: ["agent-conversations"] as const,
  conversation: ["agent-conversation"] as const,
  plans: ["plans"] as const,
  dashboard: ["dashboard"] as const,
  approvals: ["approvals"] as const,
  instances: ["instances"] as const,
  deployedVersion: ["deployed-version"] as const,
  accessTokens: ["access-tokens"] as const,
  services: ["services"] as const,
  serviceLogs: ["service-logs"] as const,
  gameConfig: ["game-config"] as const,
  sshSessions: ["ssh-sessions"] as const,
  adminSshBans: ["admin-ssh-bans"] as const,
  adminSshSessions: ["admin-ssh-sessions"] as const,
  adminSshStats: ["admin-ssh-stats"] as const,
};

/** Transport-level failure (fetch threw). HTTP 4xx/5xx are NOT network errors. */
export function isNetworkError(error: unknown): boolean {
  return error instanceof ApiError && error.status === 0;
}

export const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 5_000,
      refetchOnWindowFocus: false,
      retry: (failureCount, error) => isNetworkError(error) && failureCount < 2,
    },
  },
});

/**
 * Persona switch / logout must never leak one tenant's cached data to another.
 * In-flight tenant queries are cancelled and their caches dropped, while the
 * observed session query and the public plans catalog are preserved (clear()
 * would unmount-session the whole shell). The caller then seeds the fresh
 * session response via setQueryData.
 */
async function clearTenantData(queryClient: QueryClient) {
  await Promise.all([
    queryClient.cancelQueries({ queryKey: queryKeys.session }),
    queryClient.cancelQueries({ queryKey: queryKeys.dashboard }),
    queryClient.cancelQueries({ queryKey: queryKeys.approvals }),
    queryClient.cancelQueries({ queryKey: queryKeys.conversations }),
    queryClient.cancelQueries({ queryKey: queryKeys.conversation }),
    queryClient.cancelQueries({ queryKey: queryKeys.sshSessions }),
    queryClient.cancelQueries({ queryKey: queryKeys.adminSshBans }),
    queryClient.cancelQueries({ queryKey: queryKeys.adminSshSessions }),
    queryClient.cancelQueries({ queryKey: queryKeys.adminSshStats }),
  ]);
  queryClient.removeQueries({ queryKey: queryKeys.dashboard });
  queryClient.removeQueries({ queryKey: queryKeys.approvals });
  queryClient.removeQueries({ queryKey: queryKeys.conversations });
  queryClient.removeQueries({ queryKey: queryKeys.conversation });
  queryClient.removeQueries({ queryKey: queryKeys.accessTokens });
  queryClient.removeQueries({ queryKey: queryKeys.services });
  queryClient.removeQueries({ queryKey: queryKeys.serviceLogs });
  queryClient.removeQueries({ queryKey: queryKeys.gameConfig });
  queryClient.removeQueries({ queryKey: queryKeys.sshSessions });
  queryClient.removeQueries({ queryKey: queryKeys.adminSshBans });
  queryClient.removeQueries({ queryKey: queryKeys.adminSshSessions });
  queryClient.removeQueries({ queryKey: queryKeys.adminSshStats });
}

export function useSession() {
  return useQuery({
    queryKey: queryKeys.session,
    queryFn: api.getSession,
    staleTime: 30_000,
    refetchOnWindowFocus: true,
  });
}

const BUILD_SHA = import.meta.env.VITE_BUILD_SHA ?? "";

/**
 * The newer build the server deploys while this tab still runs an older one,
 * else null. Checked on focus (at most once a minute) and every five minutes;
 * dev builds carry no SHA and never check.
 */
export function useNewerDeploy(): string | null {
  const { data } = useQuery({
    queryKey: queryKeys.deployedVersion,
    queryFn: api.getDeployedVersion,
    enabled: BUILD_SHA !== "",
    staleTime: 60_000,
    refetchInterval: 5 * 60_000,
    refetchOnWindowFocus: true,
    retry: false,
  });
  const deployed = data?.version;
  return deployed && deployed !== BUILD_SHA ? deployed : null;
}

/** Public catalog endpoint — safe to call signed out. */
export function usePlans() {
  return useQuery({
    queryKey: queryKeys.plans,
    queryFn: api.getPlans,
    staleTime: Number.POSITIVE_INFINITY,
  });
}

/**
 * Keyed by user id so two personas never share a dashboard cache entry.
 * `pollMs` lets a page watching a request poll faster until it settles.
 */
export function useDashboard(
  userId: string | undefined,
  pollMs: (data: DashboardResponse | undefined) => number = () => 10_000,
) {
  return useQuery({
    queryKey: [...queryKeys.dashboard, userId ?? "none"],
    queryFn: api.getDashboard,
    enabled: typeof userId === "string" && userId.length > 0,
    // Worker-driven transitions (approved→provisioning→running, stop/start)
    // land server-side; poll so rows converge without a manual refresh.
    refetchInterval: (query) => pollMs(query.state.data),
  });
}

/** Operator-only queue, keyed by user id and enabled only for a real operator session. */
export function useApprovals(user: PortalUser | null | undefined) {
  const isOperator = user?.role === "operator";
  return useQuery({
    queryKey: [...queryKeys.approvals, user?.id ?? "none"],
    queryFn: api.getApprovals,
    enabled: isOperator,
    refetchInterval: isOperator ? 15_000 : false,
  });
}

/** The signed-in user's agent access tokens, keyed by user id. */
export function useAccessTokens(userId: string | undefined) {
  return useQuery({
    queryKey: [...queryKeys.accessTokens, userId ?? "none"],
    queryFn: api.listAccessTokens,
    enabled: typeof userId === "string" && userId.length > 0,
  });
}

/**
 * Mints a token. The secret comes back only in the mutation result, which the
 * page holds in local state and drops on dismiss; it is never written to the
 * query cache. Success refreshes the list only.
 */
export function useCreateAccessToken() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (input: CreateAccessTokenInput) => api.createAccessToken(input),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.accessTokens });
    },
  });
}

export function useRevokeAccessToken() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: string) => api.revokeAccessToken(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.accessTokens });
    },
  });
}

/** Operator-only provisioned fleet, same gating as the approval queue. */
export function useInstances(user: PortalUser | null | undefined) {
  const isOperator = user?.role === "operator";
  return useQuery({
    queryKey: [...queryKeys.instances, user?.id ?? "none"],
    queryFn: api.getInstances,
    enabled: isOperator,
    refetchInterval: isOperator ? 15_000 : false,
  });
}

export function useSwitchPersona() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (personaId: string) => api.switchPersona(personaId),
    onSuccess: async (session) => {
      await clearTenantData(queryClient);
      queryClient.setQueryData(queryKeys.session, session);
    },
  });
}

export function useLogout() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: api.logout,
    onSuccess: async () => {
      const current = queryClient.getQueryData<SessionResponse>(
        queryKeys.session,
      );
      await clearTenantData(queryClient);
      queryClient.setQueryData<SessionResponse>(queryKeys.session, {
        mode: current?.mode ?? "showcase",
        user: null,
        personas: current?.personas ?? [],
        providers: current?.providers ?? { google: false, github: false },
      });
    },
  });
}

/**
 * Mutations affect whichever tenant is signed in; invalidating by prefix
 * catches every per-user cache entry.
 */
function useInvalidateAfterMutation() {
  const queryClient = useQueryClient();
  return () => {
    void queryClient.invalidateQueries({ queryKey: queryKeys.dashboard });
    void queryClient.invalidateQueries({ queryKey: queryKeys.approvals });
    void queryClient.invalidateQueries({ queryKey: queryKeys.conversation });
    void queryClient.invalidateQueries({ queryKey: queryKeys.conversations });
  };
}

/**
 * Puts a request the API just returned into every cached dashboard, so a page
 * navigated to right after a create or retry shows it without waiting for
 * the refetch the invalidation triggers.
 */
function useUpsertRequest() {
  const queryClient = useQueryClient();
  return (request: ServerRequest) => {
    queryClient.setQueriesData<DashboardResponse>(
      { queryKey: queryKeys.dashboard },
      (old) =>
        old && {
          ...old,
          requests: [
            request,
            ...old.requests.filter((row) => row.id !== request.id),
          ],
        },
    );
  };
}

export function useCreateRequest() {
  const invalidate = useInvalidateAfterMutation();
  const upsert = useUpsertRequest();
  return useMutation({
    mutationFn: api.createRequest,
    onSuccess: (request) => {
      upsert(request);
      invalidate();
    },
  });
}

export function useRetrySetup() {
  const invalidate = useInvalidateAfterMutation();
  const upsert = useUpsertRequest();
  return useMutation({
    mutationFn: api.retrySetup,
    onSuccess: (request) => {
      upsert(request);
      invalidate();
    },
  });
}

export function useCancelRequest() {
  const invalidate = useInvalidateAfterMutation();
  return useMutation({
    mutationFn: api.cancelRequest,
    onSuccess: invalidate,
  });
}

export function useStopInstance() {
  const invalidate = useInvalidateAfterMutation();
  return useMutation({
    mutationFn: api.stopInstance,
    onSuccess: invalidate,
  });
}

export function useStartInstance() {
  const invalidate = useInvalidateAfterMutation();
  return useMutation({
    mutationFn: api.startInstance,
    onSuccess: invalidate,
  });
}

export function useRetryProvision() {
  const invalidate = useInvalidateAfterMutation();
  return useMutation({
    mutationFn: api.retryProvision,
    onSuccess: invalidate,
  });
}

/**
 * One-time password fetch. Deliberately a bare mutation: the secret must
 * never sit in the query cache, and success invalidates nothing.
 */
export function useCredentials() {
  return useMutation({
    mutationFn: (id: string) => api.getCredentials(id),
  });
}

/**
 * Mints a new SSH gateway password. Deliberately a bare mutation: the new
 * password is shown once in local component state and must never be cached in
 * query data longer than the reveal.
 */
export function useResetSshPassword() {
  return useMutation({
    mutationFn: (id: string) => api.resetSshPassword(id),
  });
}

/** Recent gateway sign-ins for one box; fetched on demand when expanded. */
export function useRequestSshSessions(requestId: string, enabled: boolean) {
  return useQuery({
    queryKey: [...queryKeys.sshSessions, requestId],
    queryFn: () => api.getRequestSshSessions(requestId),
    enabled: enabled && requestId.length > 0,
    staleTime: 10_000,
  });
}

/** Operator-only SSH gateway bans list. */
export function useAdminSshBans(
  user: PortalUser | null | undefined,
  state: "active" | "all" = "active",
) {
  const isOperator = user?.role === "operator";
  return useQuery({
    queryKey: [...queryKeys.adminSshBans, user?.id ?? "none", state],
    queryFn: () => api.listAdminSshBans(state),
    enabled: isOperator,
    refetchInterval: isOperator ? 30_000 : false,
  });
}

export function useCreateAdminSshBan() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (input: CreateSshGatewayBanInput) =>
      api.createAdminSshBan(input),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.adminSshBans });
      void queryClient.invalidateQueries({ queryKey: queryKeys.adminSshStats });
    },
  });
}

export function useLiftAdminSshBan() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: string) => api.liftAdminSshBan(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.adminSshBans });
    },
  });
}

/** Operator-only SSH gateway sessions log with optional filters. */
export function useAdminSshSessions(
  user: PortalUser | null | undefined,
  params: AdminSshSessionsParams = {},
) {
  const isOperator = user?.role === "operator";
  return useQuery({
    queryKey: [
      ...queryKeys.adminSshSessions,
      user?.id ?? "none",
      params.requestId ?? "",
      params.userId ?? "",
      params.ip ?? "",
      params.before ?? "",
      params.limit ?? 50,
    ],
    queryFn: () => api.listAdminSshSessions(params),
    enabled: isOperator,
    refetchInterval: isOperator ? 30_000 : false,
  });
}

/** Operator-only SSH gateway hourly stats summary. */
export function useAdminSshStats(
  user: PortalUser | null | undefined,
  hours = 24,
) {
  const isOperator = user?.role === "operator";
  return useQuery({
    queryKey: [...queryKeys.adminSshStats, user?.id ?? "none", hours],
    queryFn: () => api.getAdminSshStats(hours),
    enabled: isOperator,
    refetchInterval: isOperator ? 30_000 : false,
  });
}

/**
 * Concierge suggestion from free text. Creates nothing server-side, so success
 * invalidates nothing; each call counts against the daily cap.
 */
export function useSuggest() {
  return useMutation({
    mutationFn: api.suggest,
  });
}

/**
 * Desktop session URL: same-origin proxied KasmVNC canvas. A query (not a
 * mutation): the secret never leaves the server, the URL carries only
 * Kasm's `?password=` RFB autoconnect query, and refresh must re-fetch.
 */
export function useDesktopSession(id: string | undefined) {
  return useQuery({
    queryKey: ["desktop-session", id ?? "none"],
    queryFn: () => api.getDesktopSession(id ?? ""),
    enabled: typeof id === "string" && id.length > 0,
    staleTime: 30_000,
    refetchOnWindowFocus: false,
  });
}

export function useDecide() {
  const invalidate = useInvalidateAfterMutation();
  return useMutation({
    mutationFn: (input: {
      id: string;
      decision: "approve" | "reject";
      reason: string;
    }) => api.decide(input.id, input.decision, input.reason),
    onSuccess: invalidate,
    onError: (error) => {
      if (error instanceof ApiError && error.status === 409) invalidate();
    },
  });
}

export function useAgentConversations(userId: string | undefined) {
  return useQuery({
    queryKey: [...queryKeys.conversations, userId ?? "none"],
    queryFn: api.listConversations,
    enabled: !!userId,
    refetchInterval: (q) =>
      q.state.data?.some((c) => c.settingUp || c.status !== "idle")
        ? 2500
        : 10000,
  });
}
export function useAgentConversation(userId: string | undefined, id: string) {
  return useQuery({
    queryKey: [...queryKeys.conversation, userId ?? "none", id],
    queryFn: () => api.getConversation(id),
    enabled: !!userId && !!id,
    refetchInterval: (q) =>
      q.state.data?.settingUp || q.state.data?.status === "running"
        ? 2500
        : 10000,
  });
}
export function useAgentTurn(userId: string | undefined, id: string) {
  const client = useQueryClient();
  return useMutation({
    mutationFn: (text: string | undefined) => api.agentTurn(id, text),
    onSuccess: (c: AgentConversation) =>
      client.setQueryData([...queryKeys.conversation, userId ?? "none", id], c),
    onSettled: () => {
      void client.invalidateQueries({ queryKey: queryKeys.conversation });
      void client.invalidateQueries({ queryKey: queryKeys.conversations });
    },
  });
}

/** Services on one box; polls every 3 s while any is deploying. */
export function useServices(requestId: string, enabled = true) {
  return useQuery({
    queryKey: [...queryKeys.services, requestId],
    queryFn: () => api.listServices(requestId),
    enabled: enabled && requestId.length > 0,
    refetchInterval: (query) =>
      query.state.data?.services.some((s) => s.status === "deploying")
        ? 3_000
        : false,
  });
}

/** Replaces one service in the cached list with the API's fresh copy. */
function useUpsertService(requestId: string) {
  const queryClient = useQueryClient();
  return (service: ManagedService) => {
    queryClient.setQueryData<ServiceListResponse>(
      [...queryKeys.services, requestId],
      (old) => {
        const rest = (old?.services ?? []).filter((s) => s.id !== service.id);
        return { services: [...rest, service] };
      },
    );
  };
}

export function useCreateService(requestId: string) {
  const upsert = useUpsertService(requestId);
  return useMutation({
    mutationFn: (body: CreateServiceInput) => api.createService(requestId, body),
    onSuccess: upsert,
  });
}

/** Values travel in the mutation variables only; never cached. */
export function useSetServiceEnv(requestId: string) {
  const upsert = useUpsertService(requestId);
  return useMutation({
    mutationFn: (input: { serviceId: string; values: Record<string, string> }) =>
      api.setServiceEnv(input.serviceId, input.values),
    onSuccess: upsert,
  });
}

export function useServiceAction(requestId: string) {
  const upsert = useUpsertService(requestId);
  return useMutation({
    mutationFn: (input: { serviceId: string; action: ServiceAction }) =>
      api.serviceAction(input.serviceId, input.action),
    onSuccess: upsert,
  });
}

export function useSetServicePort(requestId: string) {
  const upsert = useUpsertService(requestId);
  return useMutation({
    mutationFn: (input: { serviceId: string; port: number | null }) =>
      api.setServicePort(input.serviceId, input.port),
    onSuccess: upsert,
  });
}

/** Domains live inside the service, so every domain change refetches the list. */
function useInvalidateServices(requestId: string) {
  const queryClient = useQueryClient();
  return () =>
    queryClient.invalidateQueries({
      queryKey: [...queryKeys.services, requestId],
    });
}

export function useAddServiceDomain(requestId: string) {
  const invalidate = useInvalidateServices(requestId);
  return useMutation({
    mutationFn: (input: { serviceId: string; hostname: string }) =>
      api.addServiceDomain(input.serviceId, input.hostname),
    onSuccess: invalidate,
  });
}

/** Resolves with the check too; the card renders it, the list refreshes. */
export function useVerifyServiceDomain(requestId: string) {
  const invalidate = useInvalidateServices(requestId);
  return useMutation({
    mutationFn: (input: { serviceId: string; domainId: string }) =>
      api.verifyServiceDomain(input.serviceId, input.domainId),
    onSuccess: invalidate,
  });
}

export function useDeleteServiceDomain(requestId: string) {
  const invalidate = useInvalidateServices(requestId);
  return useMutation({
    mutationFn: (input: { serviceId: string; domainId: string }) =>
      api.deleteServiceDomain(input.serviceId, input.domainId),
    onSuccess: invalidate,
  });
}

export function useDeleteService(requestId: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (serviceId: string) => api.deleteService(serviceId),
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: [...queryKeys.services, requestId],
      });
    },
  });
}

/** Fetched on demand (the viewer opens it), never polled. */
export function useServiceLogs(serviceId: string, enabled: boolean) {
  return useQuery({
    queryKey: [...queryKeys.serviceLogs, serviceId],
    queryFn: () => api.getServiceLogs(serviceId),
    enabled,
    staleTime: 0,
    gcTime: 0,
    retry: false,
  });
}

export function useGameConfig(requestId: string, enabled: boolean) {
  return useQuery({
    queryKey: [...queryKeys.gameConfig, requestId],
    queryFn: () => api.getGameConfig(requestId),
    enabled: enabled && requestId.length > 0,
    retry: false,
    // A restarted Valheim server gets a new join code a few minutes later.
    refetchInterval: (query) =>
      query.state.data?.joinCode === null &&
      RECIPES[query.state.data.recipeId]?.connection === "join_code"
        ? 20_000
        : false,
  });
}

export function useSetGameConfig(requestId: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (body: GameConfigInput) => api.setGameConfig(requestId, body),
    onSuccess: (config) => {
      queryClient.setQueryData([...queryKeys.gameConfig, requestId], config);
    },
  });
}
