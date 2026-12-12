const PILL_BASE =
  "inline-flex items-center gap-1.5 whitespace-nowrap rounded-full border px-2 py-0.5 text-[12px] font-semibold";

const NEUTRAL_PILL = `${PILL_BASE} border-line-strong text-text-2`;

const OUTCOME_META: Record<string, { label: string; className: string }> = {
  open: {
    label: "Open",
    className: `${PILL_BASE} border-accent-line bg-accent-dim text-accent`,
  },
  closed: {
    label: "Closed",
    className: `${PILL_BASE} border-[rgba(94,201,143,0.4)] bg-ok-dim text-ok`,
  },
  interrupted: {
    label: "Interrupted",
    className: `${PILL_BASE} border-[rgba(217,169,78,0.4)] bg-pending-dim text-pending`,
  },
  auth_failed: {
    label: "Auth failed",
    className: `${PILL_BASE} border-[rgba(224,108,108,0.4)] bg-bad-dim text-bad`,
  },
  rate_limited: {
    label: "Rate limited",
    className: `${PILL_BASE} border-[rgba(217,169,78,0.4)] bg-pending-dim text-pending`,
  },
  policy_denied: {
    label: "Policy denied",
    className: `${PILL_BASE} border-[rgba(224,108,108,0.4)] bg-bad-dim text-bad`,
  },
  upstream_failed: {
    label: "Upstream failed",
    className: `${PILL_BASE} border-[rgba(224,108,108,0.4)] bg-bad-dim text-bad`,
  },
};

/**
 * Display label and pill styling for an SSH gateway session outcome.
 * Unknown future enum values degrade to a neutral pill showing the raw string.
 */
export function sessionOutcomeMeta(outcome: string): {
  label: string;
  className: string;
} {
  const known = OUTCOME_META[outcome];
  if (known !== undefined) return known;
  return { label: outcome || "Unknown", className: NEUTRAL_PILL };
}

const AUTH_METHOD_LABELS: Record<string, string> = {
  publickey: "Key",
  password: "Password",
};

/** Human label for an SSH auth method; unknown values pass through verbatim. */
export function authMethodLabel(method: string | null | undefined): string {
  if (!method) return "—";
  return AUTH_METHOD_LABELS[method] ?? method;
}

const BAN_SCOPE_LABELS: Record<string, string> = {
  ip: "IP / CIDR",
  password: "Password lock",
};

/** Human label for a ban scope; unknown values pass through verbatim. */
export function banScopeLabel(scope: string): string {
  return BAN_SCOPE_LABELS[scope] ?? (scope || "Unknown");
}

const BYTE_UNITS = ["B", "KB", "MB", "GB", "TB"] as const;

/** Compact human-readable byte count for session traffic counters. */
export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return "0 B";
  let value = bytes;
  let idx = 0;
  while (value >= 1024 && idx < BYTE_UNITS.length - 1) {
    value /= 1024;
    idx += 1;
  }
  const unit = BYTE_UNITS[idx] ?? "B";
  return idx === 0
    ? `${Math.round(value)} ${unit}`
    : `${value.toLocaleString("en", { maximumFractionDigits: 1 })} ${unit}`;
}
