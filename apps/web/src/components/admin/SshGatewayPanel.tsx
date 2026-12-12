import { useEffect, useId, useState, type FormEvent } from "react";
import { useQueryClient } from "@tanstack/react-query";
import type {
  PortalUser,
  SshGatewayBan,
  SshGatewayStatsHour,
} from "@homehost/shared";
import { isApiError } from "../../lib/api";
import { formatDateTime, formatRelative } from "../../lib/format";
import {
  queryKeys,
  useAdminSshBans,
  useAdminSshSessions,
  useAdminSshStats,
  useCreateAdminSshBan,
  useLiftAdminSshBan,
} from "../../lib/query";
import {
  authMethodLabel,
  banScopeLabel,
  formatBytes,
  sessionOutcomeMeta,
} from "../../lib/ssh-gateway";
import { Spinner } from "../icons";
import {
  BUTTON_DANGER,
  BUTTON_GHOST_SM,
  BUTTON_OUTLINE_SM,
  CARD,
  CARD_HEAD,
  CARD_SUB,
  CARD_TITLE,
  Chip,
  EmptyState,
  ErrorState,
  FORM_ERROR,
  LiveRegion,
} from "../primitives";

const CODE_BADGE =
  "rounded-md border border-line bg-ink-2 px-1.5 py-0.5 font-mono text-[12.5px] text-accent [overflow-wrap:anywhere]";
const INPUT =
  "min-h-11 w-full rounded-control border border-line-strong bg-ink-2 px-3 py-2 text-[14px] text-text-1 placeholder:text-text-3 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent disabled:opacity-60";
const LABEL = "text-[13px] font-[650] text-text-1";
const TAB_BASE =
  "inline-flex min-h-11 cursor-pointer items-center justify-center rounded-full px-4 py-2 text-[13.5px] font-[650] no-underline transition-colors duration-(--duration-fast) ease-out-quint enabled:active:scale-[0.98] motion-reduce:enabled:active:scale-100 disabled:cursor-not-allowed disabled:opacity-55";
const TAB_IDLE = `${TAB_BASE} border border-line-strong bg-ink-2 text-text-2 enabled:hover:border-accent-line enabled:hover:text-accent`;
const TAB_ACTIVE = `${TAB_BASE} border border-accent-line bg-accent-dim text-accent`;

const BAN_MINUTES_MIN = 1;
const BAN_MINUTES_MAX = 43_200;
const BAN_REASON_MAX = 200;
const SESSIONS_PAGE_SIZE = 50;

interface StatsTotals {
  connections: number;
  rejectedBanned: number;
  rejectedBusy: number;
  handshakeFailed: number;
  unknownTarget: number;
  authFailed: number;
  rateLimited: number;
  policyDenied: number;
  upstreamFailed: number;
  sessionsOpened: number;
  bansCreated: number;
  droppedEvents: number;
}

function sumStats(hours: readonly SshGatewayStatsHour[]): StatsTotals {
  const totals: StatsTotals = {
    connections: 0,
    rejectedBanned: 0,
    rejectedBusy: 0,
    handshakeFailed: 0,
    unknownTarget: 0,
    authFailed: 0,
    rateLimited: 0,
    policyDenied: 0,
    upstreamFailed: 0,
    sessionsOpened: 0,
    bansCreated: 0,
    droppedEvents: 0,
  };
  for (const bucket of hours) {
    totals.connections += bucket.connections;
    totals.rejectedBanned += bucket.rejectedBanned;
    totals.rejectedBusy += bucket.rejectedBusy;
    totals.handshakeFailed += bucket.handshakeFailed;
    totals.unknownTarget += bucket.unknownTarget;
    totals.authFailed += bucket.authFailed;
    totals.rateLimited += bucket.rateLimited;
    totals.policyDenied += bucket.policyDenied;
    totals.upstreamFailed += bucket.upstreamFailed;
    totals.sessionsOpened += bucket.sessionsOpened;
    totals.bansCreated += bucket.bansCreated;
    totals.droppedEvents += bucket.droppedEvents;
  }
  return totals;
}

function StatTile({
  label,
  value,
  hint,
  tone = "plain",
}: {
  label: string;
  value: number;
  hint?: string;
  tone?: "plain" | "accent" | "bad";
}) {
  const valueClass =
    tone === "accent"
      ? "text-accent"
      : tone === "bad" && value > 0
        ? "text-bad"
        : "text-text-1";
  return (
    <div className="rounded-control border border-line bg-ink-2 px-3 py-2.5">
      <div className="text-[12px] font-medium text-text-3">{label}</div>
      <div
        className={`mt-1 font-mono text-[20px] font-bold tabular-nums leading-tight ${valueClass}`}
      >
        {value.toLocaleString("en")}
      </div>
      {hint ? (
        <div className="mt-0.5 text-[11.5px] text-text-3">{hint}</div>
      ) : null}
    </div>
  );
}

function StatsSummary({ user }: { user: PortalUser }) {
  const stats = useAdminSshStats(user, 24);
  const queryClient = useQueryClient();

  const sessionExpired = isApiError(stats.error) && stats.error.status === 401;
  useEffect(() => {
    if (sessionExpired) {
      void queryClient.invalidateQueries({ queryKey: queryKeys.session });
    }
  }, [sessionExpired, queryClient]);

  if (stats.isPending) {
    return (
      <div className="mb-5" aria-hidden="true">
        <div className="skeleton skeleton-line w-36" />
        <div className="mt-2 grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-6">
          {[0, 1, 2, 3, 4, 5].map((i) => (
            <div key={i} className="skeleton h-[72px]" />
          ))}
        </div>
      </div>
    );
  }

  if (stats.isError) {
    return (
      <div className="mb-5">
        <ErrorState
          error={stats.error}
          title="Could not load 24h SSH stats"
          onRetry={() => void stats.refetch()}
        />
      </div>
    );
  }

  const hours = stats.data.stats;
  const totals = sumStats(hours);
  const rejected = totals.rejectedBanned + totals.rejectedBusy;
  const throttled = totals.rateLimited + totals.policyDenied;

  return (
    <div className="mb-5 flex flex-col gap-3">
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <h3 className="text-[14.5px] font-[650] text-text-1">
          Last 24 hours
        </h3>
        {totals.connections === 0 ? (
          <span className="text-[12.5px] text-text-3">
            No gateway connections recorded in the last 24 hours.
          </span>
        ) : null}
      </div>
      <div className="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-6">
        <StatTile label="Connections" value={totals.connections} />
        <StatTile
          label="Sessions opened"
          value={totals.sessionsOpened}
          tone="accent"
        />
        <StatTile
          label="Auth failed"
          value={totals.authFailed}
          tone="bad"
        />
        <StatTile
          label="Rejected"
          value={rejected}
          hint={
            rejected > 0
              ? `${totals.rejectedBanned.toLocaleString("en")} banned · ${totals.rejectedBusy.toLocaleString("en")} busy`
              : undefined
          }
        />
        <StatTile
          label="Limited / denied"
          value={throttled}
          hint={
            throttled > 0
              ? `${totals.rateLimited.toLocaleString("en")} rate · ${totals.policyDenied.toLocaleString("en")} policy`
              : undefined
          }
        />
        <StatTile label="Bans created" value={totals.bansCreated} />
      </div>
      <dl className="m-0 flex flex-wrap gap-x-5 gap-y-1 text-[12.5px] text-text-3">
        <div className="flex items-center gap-1.5">
          <dt>Unknown target:</dt>
          <dd className="m-0 font-mono tabular-nums text-text-2">
            {totals.unknownTarget.toLocaleString("en")}
          </dd>
        </div>
        <div className="flex items-center gap-1.5">
          <dt>Handshake failed:</dt>
          <dd className="m-0 font-mono tabular-nums text-text-2">
            {totals.handshakeFailed.toLocaleString("en")}
          </dd>
        </div>
        <div className="flex items-center gap-1.5">
          <dt>Upstream failed:</dt>
          <dd className="m-0 font-mono tabular-nums text-text-2">
            {totals.upstreamFailed.toLocaleString("en")}
          </dd>
        </div>
        <div className="flex items-center gap-1.5">
          <dt>Dropped events:</dt>
          <dd
            className={`m-0 font-mono tabular-nums ${totals.droppedEvents > 0 ? "font-semibold text-bad" : "text-text-2"}`}
          >
            {totals.droppedEvents.toLocaleString("en")}
          </dd>
        </div>
      </dl>
    </div>
  );
}

function BanStatusPill({ ban }: { ban: SshGatewayBan }) {
  const base =
    "inline-flex items-center gap-1.5 whitespace-nowrap rounded-full border px-2 py-0.5 text-[12px] font-semibold";
  if (ban.active) {
    return (
      <span
        className={`${base} border-[rgba(224,108,108,0.4)] bg-bad-dim text-bad`}
      >
        Active
      </span>
    );
  }
  if (ban.liftedAt) {
    return (
      <span className={`${base} border-line-strong text-text-2`}>Lifted</span>
    );
  }
  return (
    <span className={`${base} border-line-strong text-text-3`}>Expired</span>
  );
}

function CreateBanForm({
  onCreated,
}: {
  onCreated: (message: string) => void;
}) {
  const createBan = useCreateAdminSshBan();
  const [scope, setScope] = useState<"ip" | "password">("ip");
  const [cidr, setCidr] = useState("");
  const [requestId, setRequestId] = useState("");
  const [minutesText, setMinutesText] = useState("60");
  const [reason, setReason] = useState("");
  const [validationError, setValidationError] = useState<string | null>(null);

  const scopeName = useId();
  const targetId = useId();
  const minutesId = useId();
  const reasonId = useId();

  const onSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    setValidationError(null);

    const trimmedTarget = (scope === "ip" ? cidr : requestId).trim();
    if (trimmedTarget.length === 0) {
      setValidationError(
        scope === "ip"
          ? "Enter an IP address or CIDR range."
          : "Enter the request ID to lock password sign-ins on.",
      );
      return;
    }

    const parsedMinutes = Number(minutesText);
    if (
      !Number.isInteger(parsedMinutes) ||
      parsedMinutes < BAN_MINUTES_MIN ||
      parsedMinutes > BAN_MINUTES_MAX
    ) {
      setValidationError(
        `Duration must be a whole number between ${BAN_MINUTES_MIN} and ${BAN_MINUTES_MAX.toLocaleString("en")} minutes.`,
      );
      return;
    }

    const trimmedReason = reason.trim();
    if (trimmedReason.length === 0 || trimmedReason.length > BAN_REASON_MAX) {
      setValidationError(
        `Reason must be between 1 and ${BAN_REASON_MAX} characters.`,
      );
      return;
    }

    const payload =
      scope === "ip"
        ? {
            scope: "ip" as const,
            cidr: trimmedTarget,
            minutes: parsedMinutes,
            reason: trimmedReason,
          }
        : {
            scope: "password" as const,
            requestId: trimmedTarget,
            minutes: parsedMinutes,
            reason: trimmedReason,
          };

    createBan.mutate(payload, {
      onSuccess: () => {
        setCidr("");
        setRequestId("");
        setReason("");
        setMinutesText("60");
        onCreated(
          scope === "ip"
            ? `Added IP ban for ${trimmedTarget} (${parsedMinutes} min).`
            : `Locked SSH password sign-ins for request ${trimmedTarget} (${parsedMinutes} min).`,
        );
      },
    });
  };

  return (
    <form
      onSubmit={onSubmit}
      noValidate
      className="rounded-control border border-line bg-ink-0/40 p-3.5 sm:p-4"
    >
      <h4 className="m-0 text-[14px] font-[650] text-text-1">Create ban</h4>
      <div className="mt-3 grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-12">
        <fieldset className="m-0 border-0 p-0 sm:col-span-2 lg:col-span-4">
          <legend className={`${LABEL} mb-1.5`}>Scope</legend>
          <div className="grid grid-cols-2 gap-2">
            {(
              [
                { value: "ip", label: "IP / CIDR" },
                { value: "password", label: "Password lock" },
              ] as const
            ).map((option) => (
              <label
                key={option.value}
                className="inline-flex min-h-11 cursor-pointer items-center gap-2 rounded-control border border-line-strong bg-ink-2 px-3 py-2 text-[13.5px] transition-colors duration-(--duration-fast) has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-offset-2 has-[:focus-visible]:outline-accent has-checked:border-accent-line has-checked:bg-accent-dim"
              >
                <input
                  type="radio"
                  name={scopeName}
                  value={option.value}
                  checked={scope === option.value}
                  onChange={() => {
                    setScope(option.value);
                    setValidationError(null);
                  }}
                  disabled={createBan.isPending}
                  className="size-4 shrink-0 accent-[var(--color-accent)]"
                />
                <span>{option.label}</span>
              </label>
            ))}
          </div>
        </fieldset>

        <div className="flex flex-col gap-1.5 lg:col-span-4">
          <label htmlFor={targetId} className={LABEL}>
            {scope === "ip" ? "IP or CIDR" : "Request ID"}
          </label>
          <input
            id={targetId}
            type="text"
            className={INPUT}
            value={scope === "ip" ? cidr : requestId}
            onChange={(event) =>
              scope === "ip"
                ? setCidr(event.target.value)
                : setRequestId(event.target.value)
            }
            placeholder={
              scope === "ip" ? "203.0.113.42/32 or 2001:db8::/64" : "Request UUID"
            }
            disabled={createBan.isPending}
            autoComplete="off"
          />
        </div>

        <div className="flex flex-col gap-1.5 lg:col-span-4">
          <label htmlFor={minutesId} className={LABEL}>
            Duration (minutes)
          </label>
          <input
            id={minutesId}
            type="number"
            min={BAN_MINUTES_MIN}
            max={BAN_MINUTES_MAX}
            step={1}
            className={INPUT}
            value={minutesText}
            onChange={(event) => setMinutesText(event.target.value)}
            disabled={createBan.isPending}
          />
        </div>

        <div className="flex flex-col gap-1.5 sm:col-span-2 lg:col-span-9">
          <label htmlFor={reasonId} className={LABEL}>
            Reason
          </label>
          <input
            id={reasonId}
            type="text"
            maxLength={BAN_REASON_MAX}
            className={INPUT}
            value={reason}
            onChange={(event) => setReason(event.target.value)}
            placeholder="Brief explanation (1–200 characters)"
            disabled={createBan.isPending}
            autoComplete="off"
          />
        </div>

        <div className="flex items-end sm:col-span-2 lg:col-span-3">
          <button
            type="submit"
            className={`${BUTTON_DANGER} w-full`}
            disabled={createBan.isPending}
          >
            {createBan.isPending ? <Spinner className="spinner-sm" /> : null}
            Create ban
          </button>
        </div>
      </div>

      {validationError ? (
        <p className={`${FORM_ERROR} mt-3`} role="alert">
          {validationError}
        </p>
      ) : null}
      {createBan.isError ? (
        <p className={`${FORM_ERROR} mt-3`} role="alert">
          {createBan.error instanceof Error
            ? createBan.error.message
            : "Could not create ban."}
        </p>
      ) : null}
    </form>
  );
}

function BansSection({
  user,
  onAnnounce,
}: {
  user: PortalUser;
  onAnnounce: (message: string) => void;
}) {
  const [stateFilter, setStateFilter] = useState<"active" | "all">("active");
  const bansQuery = useAdminSshBans(user, stateFilter);
  const liftBan = useLiftAdminSshBan();
  const [liftingId, setLiftingId] = useState<string | null>(null);
  const [liftError, setLiftError] = useState<string | null>(null);
  const queryClient = useQueryClient();

  const sessionExpired =
    isApiError(bansQuery.error) && bansQuery.error.status === 401;
  useEffect(() => {
    if (sessionExpired) {
      void queryClient.invalidateQueries({ queryKey: queryKeys.session });
    }
  }, [sessionExpired, queryClient]);

  const bans = bansQuery.data?.bans ?? [];

  const handleLift = (ban: SshGatewayBan) => {
    setLiftError(null);
    setLiftingId(ban.id);
    liftBan.mutate(ban.id, {
      onSuccess: () => {
        setLiftingId(null);
        const target = ban.cidr ?? ban.requestId ?? ban.id;
        onAnnounce(`Lifted SSH gateway ban for ${target}.`);
      },
      onError: (error) => {
        setLiftingId(null);
        setLiftError(
          error instanceof Error ? error.message : "Could not lift ban.",
        );
      },
    });
  };

  return (
    <div className="mb-6 flex flex-col gap-4 border-t border-line pt-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h3 className="text-[15px] font-[650] text-text-1">Bans</h3>
          <p className="mt-0.5 text-[13px] text-text-3">
            IP blocks drop connections before handshake; password locks disable
            password auth for one box while keeping SSH keys working.
          </p>
        </div>
        <div
          className="flex flex-wrap gap-2"
          role="group"
          aria-label="Filter bans"
        >
          {(
            [
              { value: "active", label: "Active" },
              { value: "all", label: "All" },
            ] as const
          ).map((option) => (
            <button
              key={option.value}
              type="button"
              className={stateFilter === option.value ? TAB_ACTIVE : TAB_IDLE}
              aria-pressed={stateFilter === option.value}
              onClick={() => setStateFilter(option.value)}
            >
              {option.label}
            </button>
          ))}
        </div>
      </div>

      <CreateBanForm onCreated={onAnnounce} />

      {liftError ? (
        <p className={FORM_ERROR} role="alert">
          {liftError}
        </p>
      ) : null}

      {bansQuery.isPending ? (
        <div aria-hidden="true">
          <div className="skeleton skeleton-row" />
          <div className="skeleton skeleton-row" />
        </div>
      ) : bansQuery.isError ? (
        <ErrorState
          error={bansQuery.error}
          title="Could not load SSH bans"
          onRetry={() => void bansQuery.refetch()}
        />
      ) : bans.length === 0 ? (
        <EmptyState
          title={stateFilter === "active" ? "No active bans" : "No bans"}
          copy={
            stateFilter === "active"
              ? "No IP ranges or box passwords are currently banned."
              : "No gateway bans have been recorded yet."
          }
        />
      ) : (
        <div className="relative lg:overflow-x-auto">
          <table className="block w-full border-collapse text-left text-[13.5px] lg:table">
            <caption className="sr-only">SSH gateway bans</caption>
            <thead className="sr-only lg:not-sr-only lg:table-header-group">
              <tr className="border-b border-line text-[12px] uppercase tracking-[0.04em] text-text-3">
                <th scope="col" className="px-2 py-2.5 pr-3 font-semibold">
                  Target
                </th>
                <th scope="col" className="px-2 py-2.5 font-semibold">
                  Reason
                </th>
                <th scope="col" className="px-2 py-2.5 font-semibold">
                  Status
                </th>
                <th scope="col" className="px-2 py-2.5 font-semibold">
                  Expires
                </th>
                <th scope="col" className="px-2 py-2.5 pl-3 font-semibold">
                  <span className="sr-only">Actions</span>
                </th>
              </tr>
            </thead>
            <tbody className="block divide-y divide-line lg:table-row-group">
              {bans.map((ban) => {
                const isLifting = liftingId === ban.id && liftBan.isPending;
                const target = ban.cidr ?? ban.requestId ?? "—";
                return (
                  <tr
                    key={ban.id}
                    className="grid grid-cols-2 align-top lg:table-row"
                  >
                    <td className="col-span-2 block min-w-0 px-2 py-3 pr-3 lg:table-cell">
                      <div className="flex flex-wrap items-center gap-2">
                        <Chip tone={ban.scope === "ip" ? "accent" : "plain"}>
                          {banScopeLabel(ban.scope)}
                        </Chip>
                        <code className={`${CODE_BADGE} break-all`}>
                          {target}
                        </code>
                      </div>
                    </td>
                    <td className="col-span-2 block min-w-0 px-2 py-2 lg:table-cell lg:py-3">
                      <span
                        aria-hidden="true"
                        className="mb-1 block text-[12px] text-text-3 lg:hidden"
                      >
                        Reason
                      </span>
                      <div className="text-text-1">{ban.reason}</div>
                      <div className="mt-0.5 text-[12px] text-text-3">
                        Strike {ban.strike}
                        {ban.failures > 0 ? ` · ${ban.failures} failures` : ""}
                        {" · by "}
                        <span translate="no">{ban.createdBy}</span>
                      </div>
                    </td>
                    <td className="block min-w-0 px-2 py-2 lg:table-cell lg:whitespace-nowrap lg:py-3">
                      <span
                        aria-hidden="true"
                        className="mb-1 block text-[12px] text-text-3 lg:hidden"
                      >
                        Status
                      </span>
                      <BanStatusPill ban={ban} />
                    </td>
                    <td className="block min-w-0 px-2 py-2 text-[13px] text-text-2 lg:table-cell lg:whitespace-nowrap lg:py-3">
                      <span
                        aria-hidden="true"
                        className="mb-1 block text-[12px] text-text-3 lg:hidden"
                      >
                        Expires
                      </span>
                      {ban.liftedAt ? (
                        <div className="flex flex-col gap-0.5">
                          <time
                            dateTime={ban.liftedAt}
                            title={formatDateTime(ban.liftedAt)}
                          >
                            Lifted {formatRelative(ban.liftedAt)}
                          </time>
                          {ban.liftedBy ? (
                            <span className="text-[12px] text-text-3">
                              by {ban.liftedBy}
                            </span>
                          ) : null}
                        </div>
                      ) : (
                        <time
                          dateTime={ban.expiresAt}
                          title={formatDateTime(ban.expiresAt)}
                        >
                          {formatRelative(ban.expiresAt)}
                        </time>
                      )}
                    </td>
                    <td className="col-span-2 block min-w-0 px-2 py-2 pl-3 lg:table-cell lg:whitespace-nowrap lg:py-3">
                      {ban.active ? (
                        <button
                          type="button"
                          className={BUTTON_OUTLINE_SM}
                          disabled={liftBan.isPending}
                          onClick={() => handleLift(ban)}
                        >
                          {isLifting ? <Spinner className="spinner-sm" /> : null}
                          Lift
                        </button>
                      ) : null}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}

function SessionsSection({ user }: { user: PortalUser }) {
  const [draftRequestId, setDraftRequestId] = useState("");
  const [draftUserId, setDraftUserId] = useState("");
  const [draftIp, setDraftIp] = useState("");
  const [applied, setApplied] = useState<{
    requestId: string;
    userId: string;
    ip: string;
  }>({ requestId: "", userId: "", ip: "" });
  const [before, setBefore] = useState<string | undefined>(undefined);

  const reqFilterId = useId();
  const userFilterId = useId();
  const ipFilterId = useId();

  const sessionsQuery = useAdminSshSessions(user, {
    requestId: applied.requestId || undefined,
    userId: applied.userId || undefined,
    ip: applied.ip || undefined,
    before,
    limit: SESSIONS_PAGE_SIZE,
  });
  const queryClient = useQueryClient();

  const sessionExpired =
    isApiError(sessionsQuery.error) && sessionsQuery.error.status === 401;
  useEffect(() => {
    if (sessionExpired) {
      void queryClient.invalidateQueries({ queryKey: queryKeys.session });
    }
  }, [sessionExpired, queryClient]);

  const hasFilters =
    applied.requestId !== "" || applied.userId !== "" || applied.ip !== "";

  const applyFilters = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    setBefore(undefined);
    setApplied({
      requestId: draftRequestId.trim(),
      userId: draftUserId.trim(),
      ip: draftIp.trim(),
    });
  };

  const clearFilters = () => {
    setDraftRequestId("");
    setDraftUserId("");
    setDraftIp("");
    setApplied({ requestId: "", userId: "", ip: "" });
    setBefore(undefined);
  };

  const sessions = sessionsQuery.data?.sessions ?? [];
  const nextBefore = sessionsQuery.data?.nextBefore ?? null;

  return (
    <div className="flex flex-col gap-4 border-t border-line pt-5">
      <div>
        <h3 className="text-[15px] font-[650] text-text-1">Recent sessions</h3>
        <p className="mt-0.5 text-[13px] text-text-3">
          Connection metadata only — never commands or session contents.
        </p>
      </div>

      <form
        onSubmit={applyFilters}
        className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-12"
      >
        <div className="flex flex-col gap-1.5 lg:col-span-3">
          <label htmlFor={reqFilterId} className={LABEL}>
            Request ID
          </label>
          <input
            id={reqFilterId}
            type="text"
            className={INPUT}
            value={draftRequestId}
            onChange={(event) => setDraftRequestId(event.target.value)}
            placeholder="Filter by request UUID"
            autoComplete="off"
          />
        </div>
        <div className="flex flex-col gap-1.5 lg:col-span-3">
          <label htmlFor={userFilterId} className={LABEL}>
            User ID
          </label>
          <input
            id={userFilterId}
            type="text"
            className={INPUT}
            value={draftUserId}
            onChange={(event) => setDraftUserId(event.target.value)}
            placeholder="Filter by user ID"
            autoComplete="off"
          />
        </div>
        <div className="flex flex-col gap-1.5 lg:col-span-3">
          <label htmlFor={ipFilterId} className={LABEL}>
            Client IP
          </label>
          <input
            id={ipFilterId}
            type="text"
            className={INPUT}
            value={draftIp}
            onChange={(event) => setDraftIp(event.target.value)}
            placeholder="Filter by IP address"
            autoComplete="off"
          />
        </div>
        <div className="flex flex-wrap items-end gap-2 lg:col-span-3">
          <button type="submit" className={BUTTON_OUTLINE_SM}>
            Apply filters
          </button>
          {hasFilters ||
          draftRequestId !== "" ||
          draftUserId !== "" ||
          draftIp !== "" ? (
            <button
              type="button"
              className={BUTTON_GHOST_SM}
              onClick={clearFilters}
            >
              Clear
            </button>
          ) : null}
        </div>
      </form>

      {sessionsQuery.isPending ? (
        <div aria-hidden="true">
          <div className="skeleton skeleton-row" />
          <div className="skeleton skeleton-row" />
          <div className="skeleton skeleton-row" />
        </div>
      ) : sessionsQuery.isError ? (
        <ErrorState
          error={sessionsQuery.error}
          title="Could not load SSH sessions"
          onRetry={() => void sessionsQuery.refetch()}
        />
      ) : sessions.length === 0 ? (
        <EmptyState
          title="No sessions"
          copy={
            hasFilters
              ? "No SSH gateway sessions match the current filters."
              : "No SSH gateway sessions have been recorded yet."
          }
        />
      ) : (
        <>
          <div className="relative lg:overflow-x-auto">
            <table className="block w-full border-collapse text-left text-[13.5px] lg:table">
              <caption className="sr-only">
                Recent SSH gateway sessions
              </caption>
              <thead className="sr-only lg:not-sr-only lg:table-header-group">
                <tr className="border-b border-line text-[12px] uppercase tracking-[0.04em] text-text-3">
                  <th scope="col" className="px-2 py-2.5 pr-3 font-semibold">
                    Time
                  </th>
                  <th scope="col" className="px-2 py-2.5 font-semibold">
                    Target
                  </th>
                  <th scope="col" className="px-2 py-2.5 font-semibold">
                    Client
                  </th>
                  <th scope="col" className="px-2 py-2.5 font-semibold">
                    Auth
                  </th>
                  <th scope="col" className="px-2 py-2.5 font-semibold">
                    Outcome
                  </th>
                  <th scope="col" className="px-2 py-2.5 pl-3 font-semibold">
                    Traffic
                  </th>
                </tr>
              </thead>
              <tbody className="block divide-y divide-line lg:table-row-group">
                {sessions.map((entry) => {
                  const outcome = sessionOutcomeMeta(entry.outcome);
                  return (
                    <tr
                      key={entry.id}
                      className="grid grid-cols-2 align-top lg:table-row"
                    >
                      <td className="block min-w-0 px-2 py-2.5 pr-3 text-[13px] text-text-2 lg:table-cell lg:whitespace-nowrap">
                        <span
                          aria-hidden="true"
                          className="mb-1 block text-[12px] text-text-3 lg:hidden"
                        >
                          Time
                        </span>
                        <time
                          dateTime={entry.startedAt}
                          title={formatDateTime(entry.startedAt)}
                        >
                          {formatRelative(entry.startedAt)}
                        </time>
                      </td>
                      <td className="col-span-2 block min-w-0 px-2 py-2.5 lg:table-cell">
                        <span
                          aria-hidden="true"
                          className="mb-1 block text-[12px] text-text-3 lg:hidden"
                        >
                          Target
                        </span>
                        <code className={`${CODE_BADGE} break-all`}>
                          {entry.target}
                        </code>
                        {entry.requestId || entry.userId ? (
                          <div className="mt-1 flex flex-col gap-0.5 font-mono text-[11.5px] text-text-3">
                            {entry.requestId ? (
                              <span className="break-all">
                                req: {entry.requestId}
                              </span>
                            ) : null}
                            {entry.userId ? (
                              <span className="break-all">
                                user: {entry.userId}
                              </span>
                            ) : null}
                          </div>
                        ) : null}
                      </td>
                      <td className="col-span-2 block min-w-0 px-2 py-2.5 lg:table-cell">
                        <span
                          aria-hidden="true"
                          className="mb-1 block text-[12px] text-text-3 lg:hidden"
                        >
                          Client
                        </span>
                        <code className={`${CODE_BADGE} break-all`}>
                          {entry.clientIp}:{entry.clientPort}
                        </code>
                      </td>
                      <td className="block min-w-0 px-2 py-2.5 text-[13px] text-text-2 lg:table-cell">
                        <span
                          aria-hidden="true"
                          className="mb-1 block text-[12px] text-text-3 lg:hidden"
                        >
                          Auth
                        </span>
                        <div>{authMethodLabel(entry.authMethod)}</div>
                        {entry.keyFingerprint ? (
                          <div
                            className="mt-0.5 max-w-[18ch] truncate font-mono text-[11.5px] text-text-3"
                            title={entry.keyFingerprint}
                          >
                            {entry.keyFingerprint}
                          </div>
                        ) : null}
                        {entry.authFailures > 0 ? (
                          <div className="mt-0.5 text-[11.5px] text-bad">
                            {entry.authFailures} failed{" "}
                            {entry.authFailures === 1 ? "try" : "tries"}
                          </div>
                        ) : null}
                      </td>
                      <td className="block min-w-0 px-2 py-2.5 lg:table-cell lg:whitespace-nowrap">
                        <span
                          aria-hidden="true"
                          className="mb-1 block text-[12px] text-text-3 lg:hidden"
                        >
                          Outcome
                        </span>
                        <span className={outcome.className}>
                          {outcome.label}
                        </span>
                      </td>
                      <td className="col-span-2 block min-w-0 px-2 py-2.5 pl-3 font-mono text-[12px] tabular-nums text-text-2 lg:table-cell lg:whitespace-nowrap">
                        <span
                          aria-hidden="true"
                          className="mb-1 block font-sans text-[12px] text-text-3 lg:hidden"
                        >
                          Traffic
                        </span>
                        <span title="Client to box">
                          ↓ {formatBytes(entry.bytesIn)}
                        </span>
                        <span className="mx-1.5 text-text-3" aria-hidden="true">
                          ·
                        </span>
                        <span title="Box to client">
                          ↑ {formatBytes(entry.bytesOut)}
                        </span>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>

          {before !== undefined || nextBefore !== null ? (
            <nav
              className="flex flex-wrap items-center justify-between gap-2 pt-1"
              aria-label="Session pages"
            >
              <div>
                {before !== undefined ? (
                  <button
                    type="button"
                    className={BUTTON_OUTLINE_SM}
                    onClick={() => setBefore(undefined)}
                  >
                    Newest sessions
                  </button>
                ) : null}
              </div>
              <div>
                {nextBefore !== null ? (
                  <button
                    type="button"
                    className={BUTTON_OUTLINE_SM}
                    onClick={() => setBefore(nextBefore)}
                  >
                    Older sessions
                  </button>
                ) : null}
              </div>
            </nav>
          ) : null}
        </>
      )}
    </div>
  );
}

/**
 * Operator SSH gateway panel: 24h traffic summary, active/all bans with
 * creation and lift controls, and filterable recent gateway sessions.
 */
export function SshGatewayPanel({ user }: { user: PortalUser }) {
  const [liveMessage, setLiveMessage] = useState<string | null>(null);

  return (
    <section className={CARD} aria-labelledby="ssh-gateway-heading">
      <div className={CARD_HEAD}>
        <div>
          <h2 id="ssh-gateway-heading" className={CARD_TITLE}>
            SSH gateway
          </h2>
          <p className={CARD_SUB}>
            24-hour traffic totals, active IP and password bans, and recent
            gateway sign-ins across every box.
          </p>
        </div>
      </div>

      <StatsSummary user={user} />
      <BansSection user={user} onAnnounce={setLiveMessage} />
      <SessionsSection user={user} />
      <LiveRegion message={liveMessage} />
    </section>
  );
}
