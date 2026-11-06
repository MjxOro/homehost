import { useState, type ReactNode } from "react";
import {
  CreateServiceBody,
  SERVICE_COMMAND_MAX,
  SERVICE_ENV_KEYS_MAX,
  SERVICE_FILES_MAX,
  SERVICE_LOG_LINES,
  SERVICE_NAME_PATTERN,
  SERVICE_REPO_HOSTS,
  SERVICE_RUNTIME_RECIPE,
  SERVICE_TEMPLATES,
  SERVICE_TEMPLATE_IDS,
  SetServiceEnvBody,
  SERVICES_PER_SERVER_MAX,
  SERVICE_DOMAINS_PER_USER_MAX,
  type ManagedService,
  type ServiceDomain,
  type ServiceDomainCheck,
  type ServerRequest,
  type ServiceEnvKey,
  type ServiceRuntime,
  type ServiceSpec,
  type ServiceTemplateId,
} from "@homehost/shared";
import {
  serviceErrorCopy,
  serviceRequestErrorCopy,
  serviceStatusLabel,
} from "../lib/concierge";
import { isApiError } from "../lib/api";
import {
  useAddServiceDomain,
  useCreateService,
  useDeleteService,
  useDeleteServiceDomain,
  useServiceAction,
  useServiceLogs,
  useServices,
  useSetServiceEnv,
  useSetServicePort,
  useVerifyServiceDomain,
} from "../lib/query";
import { PlusIcon, Spinner, TrashIcon, XIcon } from "./icons";
import {
  BUTTON_DANGER_SM,
  BUTTON_GHOST_SM,
  BUTTON_OUTLINE_SM,
  BUTTON_PRIMARY,
  CARD,
  CARD_HEAD,
  CARD_SUB,
  CARD_TITLE,
  FORM_ERROR,
  ICON_BTN,
  LiveRegion,
} from "./primitives";

export const FIELD_INPUT =
  "min-h-11 w-full rounded-control border border-line-strong bg-ink-2 px-3 py-2 text-[14px] text-text-1 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent";
export const FIELD_LABEL = "text-[13.5px] font-[650] text-text-1";
export const FIELD_HINT = "m-0 text-[12.5px] leading-[1.5] text-text-3";
const MONO_AREA = `${FIELD_INPUT} min-h-32 font-mono text-[13px] leading-[1.5]`;
const BADGE =
  "inline-flex items-center rounded-md border px-[7px] py-[2px] text-[11.5px] font-semibold";

/** The runtime a box can host services for, from its recipe; null = none. */
export function serviceRuntimeOf(
  request: Pick<ServerRequest, "recipeId">,
): ServiceRuntime | null {
  for (const [runtime, recipe] of Object.entries(SERVICE_RUNTIME_RECIPE)) {
    if (recipe === request.recipeId) return runtime as ServiceRuntime;
  }
  return null;
}

export function canHostServices(
  request: Pick<ServerRequest, "recipeId" | "setupStatus">,
): boolean {
  return serviceRuntimeOf(request) !== null && request.setupStatus === "done";
}

function StatusBadge({ status }: { status: string }) {
  let tone = "border-line-strong text-text-2";
  if (status === "running")
    tone = "border-[rgba(94,201,143,0.4)] bg-ok-dim text-ok";
  else if (status === "deploying")
    tone = "border-accent-line bg-accent-dim text-accent";
  else if (status === "failed")
    tone = "border-[rgba(224,108,108,0.4)] bg-bad-dim text-bad";
  return (
    <span className={`${BADGE} ${tone}`}>{serviceStatusLabel(status)}</span>
  );
}

function sourceSummary(spec: {
  kind: string;
  templateId?: string | null;
  repoUrl?: string | null;
  repoRef?: string | null;
  files?: readonly string[];
}): string {
  if (spec.kind === "template") {
    const template = Object.hasOwn(SERVICE_TEMPLATES, spec.templateId ?? "")
      ? SERVICE_TEMPLATES[spec.templateId as ServiceTemplateId]
      : undefined;
    return `Starter: ${template?.label ?? spec.templateId ?? "template"}`;
  }
  if (spec.kind === "git")
    return `Repository ${spec.repoUrl ?? ""}${spec.repoRef ? ` @ ${spec.repoRef}` : ""}`;
  if (spec.kind === "paste") return `Pasted code: ${(spec.files ?? []).join(", ")}`;
  return "Unknown source";
}

/** Env keys of a service, write-only: values are typed, sent, and forgotten. */
export function ServiceEnvForm({
  requestId,
  service,
  onSaved,
}: {
  requestId: string;
  service: ManagedService;
  onSaved?: () => void;
}) {
  const setEnv = useSetServiceEnv(requestId);
  const [values, setValues] = useState<Record<string, string>>({});
  const [cleared, setCleared] = useState<string[]>([]);
  const [problem, setProblem] = useState<string | null>(null);
  const [saved, setSaved] = useState(false);

  if (service.env.length === 0)
    return <p className={FIELD_HINT}>This service needs no settings.</p>;

  const submit = () => {
    const out: Record<string, string> = {};
    for (const key of service.env) {
      if (cleared.includes(key.key)) out[key.key] = "";
      else if ((values[key.key] ?? "") !== "") out[key.key] = values[key.key] ?? "";
    }
    const parsed = SetServiceEnvBody.safeParse({ values: out });
    if (!parsed.success) {
      setProblem(
        Object.keys(out).length === 0
          ? "Type a value first."
          : "A value is too long or has more than one line.",
      );
      return;
    }
    setProblem(null);
    setSaved(false);
    setEnv.mutate(
      { serviceId: service.id, values: parsed.data.values },
      {
        onSuccess: () => {
          setValues({});
          setCleared([]);
          setSaved(true);
          onSaved?.();
        },
      },
    );
  };

  const dirty =
    cleared.length > 0 || Object.values(values).some((v) => v !== "");

  return (
    <form
      className="flex flex-col gap-3"
      autoComplete="off"
      onSubmit={(event) => {
        event.preventDefault();
        submit();
      }}
    >
      <p className={FIELD_HINT}>
        Values go straight to your server. They're never shown again, and the
        assistant never sees them.
      </p>
      {service.env.map((key) => {
        const id = `env-${service.id}-${key.key}`;
        const willClear = cleared.includes(key.key);
        return (
          <div key={key.key} className="flex flex-col gap-1.5">
            <div className="flex flex-wrap items-center gap-2">
              <label htmlFor={id} className={`${FIELD_LABEL} font-mono`}>
                {key.key}
              </label>
              {key.required ? (
                <span className={`${BADGE} border-line-strong text-text-2`}>
                  required
                </span>
              ) : null}
              {key.set && !willClear ? (
                <span
                  className={`${BADGE} border-[rgba(94,201,143,0.4)] bg-ok-dim text-ok`}
                >
                  set
                </span>
              ) : null}
              {willClear ? (
                <span className={`${BADGE} border-line-strong text-text-2`}>
                  will be cleared
                </span>
              ) : null}
            </div>
            {key.description ? <p className={FIELD_HINT}>{key.description}</p> : null}
            <div className="flex items-start gap-2">
              <input
                id={id}
                type={key.secret ? "password" : "text"}
                className={FIELD_INPUT}
                value={values[key.key] ?? ""}
                disabled={willClear}
                autoComplete={key.secret ? "new-password" : "off"}
                spellCheck={false}
                autoCapitalize="off"
                placeholder={key.set ? "Set. Type to replace it" : ""}
                onChange={(event) =>
                  setValues((v) => ({ ...v, [key.key]: event.target.value }))
                }
              />
              {key.set ? (
                <button
                  type="button"
                  className={BUTTON_GHOST_SM}
                  aria-pressed={willClear}
                  onClick={() => {
                    setValues((v) => ({ ...v, [key.key]: "" }));
                    setCleared((c) =>
                      c.includes(key.key)
                        ? c.filter((k) => k !== key.key)
                        : [...c, key.key],
                    );
                  }}
                >
                  {willClear ? "Keep" : "Clear"}
                </button>
              ) : null}
            </div>
          </div>
        );
      })}
      <div className="flex flex-wrap items-center gap-3">
        <button
          type="submit"
          className={BUTTON_OUTLINE_SM}
          disabled={setEnv.isPending || !dirty}
        >
          {setEnv.isPending ? <Spinner className="spinner-sm" /> : null}
          Save settings
        </button>
        {saved ? (
          <span className="text-[13px] text-ok" role="status">
            Saved to your server.
          </span>
        ) : null}
      </div>
      {problem ? (
        <p className={FORM_ERROR} role="alert">
          {problem}
        </p>
      ) : null}
      {setEnv.isError ? (
        <p className={FORM_ERROR} role="alert">
          {serviceRequestErrorCopy(setEnv.error)}
        </p>
      ) : null}
    </form>
  );
}

function LogsViewer({ serviceId }: { serviceId: string }) {
  const logs = useServiceLogs(serviceId, true);
  return (
    <div className="flex flex-col gap-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className={FIELD_HINT}>Last {SERVICE_LOG_LINES} lines.</p>
        <button
          type="button"
          className={BUTTON_GHOST_SM}
          disabled={logs.isFetching}
          onClick={() => void logs.refetch()}
        >
          {logs.isFetching ? <Spinner className="spinner-sm" /> : null}Refresh
        </button>
      </div>
      {logs.isError ? (
        <p className={FORM_ERROR} role="alert">
          {serviceRequestErrorCopy(logs.error)}
        </p>
      ) : logs.data ? (
        <pre
          tabIndex={0}
          className="m-0 max-h-72 overflow-auto rounded-control border border-line bg-ink-0 p-3 font-mono text-[12.5px] leading-[1.5] whitespace-pre-wrap text-text-2 [overflow-wrap:anywhere] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent"
          aria-label="Service logs"
        >
          {logs.data.text.trim() === "" ? "No output yet." : logs.data.text}
        </pre>
      ) : (
        <p className={FIELD_HINT}>Loading logs…</p>
      )}
      {logs.data?.truncated ? (
        <p className={FIELD_HINT}>Older lines are cut off.</p>
      ) : null}
    </div>
  );
}

const PORT_PROBLEM = "Use a whole number from 1 to 65535.";
const WEB_LINK =
  "inline-flex min-h-11 items-center text-[14px] font-[650] text-accent underline [overflow-wrap:anywhere] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent";

/** Empty = no port; a valid port = the number; anything else = "invalid". */
function parsePort(text: string): number | undefined | "invalid" {
  const trimmed = text.trim();
  if (trimmed === "") return undefined;
  if (!/^\d{1,5}$/.test(trimmed)) return "invalid";
  const port = Number(trimmed);
  return port >= 1 && port <= 65535 ? port : "invalid";
}

const WEB_ERROR_COPY: Record<string, string> = {
  no_port: "Give this service a web port before adding a domain.",
  domain_exists: "You already added that domain.",
  domain_limit: `You can add up to ${SERVICE_DOMAINS_PER_USER_MAX} custom domains. Remove one first.`,
  dns_unavailable:
    "We couldn't look up DNS records just now. Try again in a minute.",
};

/** Copy for a failed port or domain request; `invalid` carries the API's message. */
function webErrorCopy(error: unknown): string {
  if (isApiError(error) && Object.hasOwn(WEB_ERROR_COPY, error.code))
    return WEB_ERROR_COPY[error.code] ?? serviceRequestErrorCopy(error);
  return serviceRequestErrorCopy(error);
}

function checkCopy(check: ServiceDomainCheck, verified: boolean): string {
  if (verified) return "Verified. Your domain is live.";
  if (check.ownership === "missing")
    return "Ownership record missing: we couldn't find the TXT record yet. DNS changes can take a few minutes.";
  if (check.routing === "elsewhere")
    return "This domain points somewhere else. Point it at the address below, and turn off any proxy.";
  if (check.routing === "missing")
    return "Not found yet: the domain has no address record pointing here. DNS changes can take a few minutes.";
  return "We couldn't confirm the domain yet. Try again in a minute.";
}

function CopyButton({ text, label }: { text: string; label: string }) {
  const [copied, setCopied] = useState(false);
  return (
    <button
      type="button"
      className={BUTTON_OUTLINE_SM}
      aria-label={`Copy ${label}`}
      onClick={() => {
        void navigator.clipboard
          .writeText(text)
          .then(() => {
            setCopied(true);
            window.setTimeout(() => setCopied(false), 2000);
          })
          .catch(() => setCopied(false));
      }}
    >
      {copied ? "Copied" : "Copy"}
    </button>
  );
}

function DomainBadge({ status }: { status: string }) {
  let tone = "border-line-strong text-text-2";
  let label = "Unknown";
  if (status === "active") {
    tone = "border-[rgba(94,201,143,0.4)] bg-ok-dim text-ok";
    label = "Active";
  } else if (status === "pending") {
    tone = "border-line-strong text-pending";
    label = "Waiting for DNS";
  }
  return <span className={`${BADGE} ${tone}`}>{label}</span>;
}

function DomainRow({
  requestId,
  serviceId,
  domain,
}: {
  requestId: string;
  serviceId: string;
  domain: ServiceDomain;
}) {
  const verify = useVerifyServiceDomain(requestId);
  const remove = useDeleteServiceDomain(requestId);
  const [confirm, setConfirm] = useState(false);
  const active = domain.status === "active";
  const pending = domain.status === "pending";
  const result = verify.data;
  return (
    <li className="flex flex-col gap-2.5 rounded-control border border-line p-3">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        {active ? (
          <a
            className={WEB_LINK}
            href={`https://${domain.hostname}`}
            target="_blank"
            rel="noreferrer"
          >
            {domain.hostname}
          </a>
        ) : (
          <span className="font-mono text-[13.5px] [overflow-wrap:anywhere]">
            {domain.hostname}
          </span>
        )}
        <DomainBadge status={domain.status} />
      </div>
      {pending ? (
        <>
          <p className={FIELD_HINT}>
            Add these two records at your DNS provider, then check.
          </p>
          <ul className="m-0 flex list-none flex-col gap-2 p-0">
            {domain.records.map((record) => (
              <li
                key={`${record.type}-${record.name}`}
                className="flex flex-col gap-1.5 rounded-control bg-ink-2 p-2.5"
              >
                <span className="text-[12.5px] font-semibold text-text-2">
                  {record.type} record
                </span>
                <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                  <span className="text-[12.5px] text-text-3">Name</span>
                  <code className="font-mono text-[12.5px] [overflow-wrap:anywhere]">
                    {record.name}
                  </code>
                  <CopyButton text={record.name} label={`${record.type} name`} />
                </div>
                <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                  <span className="text-[12.5px] text-text-3">Value</span>
                  <code className="font-mono text-[12.5px] [overflow-wrap:anywhere]">
                    {record.value}
                  </code>
                  <CopyButton
                    text={record.value}
                    label={`${record.type} value`}
                  />
                </div>
              </li>
            ))}
          </ul>
          <p className={FIELD_HINT}>
            A root domain (like example.com) can't use a CNAME unless your DNS
            provider supports ALIAS or CNAME flattening. If your provider
            proxies records (Cloudflare's orange cloud), set them to DNS-only.
          </p>
          <div className="flex flex-wrap gap-2">
            <button
              type="button"
              className={BUTTON_OUTLINE_SM}
              disabled={verify.isPending}
              onClick={() =>
                verify.mutate({ serviceId, domainId: domain.id })
              }
            >
              {verify.isPending ? <Spinner className="spinner-sm" /> : null}
              Check DNS
            </button>
          </div>
          {result && result.domain.id === domain.id ? (
            <p
              className={
                result.domain.status === "active"
                  ? "m-0 text-[13px] leading-[1.5] text-ok"
                  : "m-0 text-[13px] leading-[1.5] text-pending"
              }
              role="status"
            >
              {checkCopy(result.check, result.domain.status === "active")}
            </p>
          ) : null}
        </>
      ) : null}
      {!active && !pending ? (
        <p className={FIELD_HINT}>This domain is in a state we don't recognise.</p>
      ) : null}
      <div className="flex flex-wrap items-center gap-2">
        {confirm ? (
          <>
            <span className="text-[13px] text-text-2">
              Remove {domain.hostname}?
            </span>
            <button
              type="button"
              className={BUTTON_DANGER_SM}
              disabled={remove.isPending}
              onClick={() =>
                remove.mutate({ serviceId, domainId: domain.id })
              }
            >
              {remove.isPending ? <Spinner className="spinner-sm" /> : null}
              Yes, remove
            </button>
            <button
              type="button"
              className={BUTTON_GHOST_SM}
              onClick={() => setConfirm(false)}
            >
              Keep it
            </button>
          </>
        ) : (
          <button
            type="button"
            className={BUTTON_DANGER_SM}
            onClick={() => setConfirm(true)}
          >
            Remove
          </button>
        )}
      </div>
      {verify.isError ? (
        <p className={FORM_ERROR} role="alert">
          {webErrorCopy(verify.error)}
        </p>
      ) : null}
      {remove.isError ? (
        <p className={FORM_ERROR} role="alert">
          {webErrorCopy(remove.error)}
        </p>
      ) : null}
    </li>
  );
}

function DomainsSection({
  requestId,
  service,
}: {
  requestId: string;
  service: ManagedService;
}) {
  const add = useAddServiceDomain(requestId);
  const [hostname, setHostname] = useState("");
  const inputId = `svc-domain-${service.id}`;
  return (
    <div className="flex flex-col gap-2.5">
      <h5 className={`${FIELD_LABEL} m-0`}>Custom domains</h5>
      {service.domains.length > 0 ? (
        <ul className="m-0 flex list-none flex-col gap-2.5 p-0">
          {service.domains.map((domain) => (
            <DomainRow
              key={domain.id}
              requestId={requestId}
              serviceId={service.id}
              domain={domain}
            />
          ))}
        </ul>
      ) : null}
      <form
        className="flex flex-col gap-1.5"
        noValidate
        onSubmit={(event) => {
          event.preventDefault();
          if (hostname.trim() === "") return;
          add.mutate(
            { serviceId: service.id, hostname: hostname.trim() },
            { onSuccess: () => setHostname("") },
          );
        }}
      >
        <label htmlFor={inputId} className={FIELD_HINT}>
          Use your own domain, like app.example.com.
        </label>
        <div className="flex flex-col gap-2 sm:flex-row">
          <input
            id={inputId}
            className={`${FIELD_INPUT} font-mono sm:flex-1`}
            value={hostname}
            inputMode="url"
            placeholder="app.example.com"
            spellCheck={false}
            autoCapitalize="off"
            onChange={(event) => setHostname(event.target.value)}
          />
          <button
            type="submit"
            className={BUTTON_OUTLINE_SM}
            disabled={add.isPending || hostname.trim() === ""}
          >
            {add.isPending ? <Spinner className="spinner-sm" /> : null}
            Add domain
          </button>
        </div>
        {add.isError ? (
          <p className={FORM_ERROR} role="alert">
            {webErrorCopy(add.error)}
          </p>
        ) : null}
      </form>
    </div>
  );
}

function PortEditor({
  requestId,
  service,
}: {
  requestId: string;
  service: ManagedService;
}) {
  const setPort = useSetServicePort(requestId);
  const [text, setText] = useState(service.port === null ? "" : String(service.port));
  const [problem, setProblem] = useState<string | null>(null);
  const inputId = `svc-port-${service.id}`;
  const deploying = service.status === "deploying";
  const save = () => {
    const parsed = parsePort(text);
    if (parsed === "invalid" || parsed === undefined) {
      setProblem(PORT_PROBLEM);
      return;
    }
    setProblem(null);
    setPort.mutate({ serviceId: service.id, port: parsed });
  };
  return (
    <div className="flex flex-col gap-1.5">
      <label htmlFor={inputId} className={FIELD_HINT}>
        {service.port === null
          ? "Web port. For web apps: listen on 0.0.0.0 and the port in $PORT."
          : "Web port"}
      </label>
      <div className="flex flex-wrap items-center gap-2">
        <input
          id={inputId}
          type="number"
          inputMode="numeric"
          min={1}
          max={65535}
          className={`${FIELD_INPUT} w-32 font-mono`}
          value={text}
          aria-invalid={problem !== null}
          onChange={(event) => setText(event.target.value)}
        />
        <button
          type="button"
          className={BUTTON_OUTLINE_SM}
          disabled={
            setPort.isPending ||
            deploying ||
            text.trim() === "" ||
            text.trim() === String(service.port)
          }
          onClick={save}
        >
          {setPort.isPending ? <Spinner className="spinner-sm" /> : null}
          {service.port === null ? "Give it a web address" : "Save port"}
        </button>
        {service.port !== null ? (
          <button
            type="button"
            className={BUTTON_DANGER_SM}
            disabled={setPort.isPending || deploying}
            onClick={() => {
              setProblem(null);
              setPort.mutate({ serviceId: service.id, port: null });
            }}
          >
            Turn off
          </button>
        ) : null}
      </div>
      {problem ? (
        <p className={FORM_ERROR} role="alert">
          {problem}
        </p>
      ) : null}
      {setPort.isError ? (
        <p className={FORM_ERROR} role="alert">
          {webErrorCopy(setPort.error)}
        </p>
      ) : null}
    </div>
  );
}

/** A service's web address, its port, and custom domains. */
function WebAddress({
  requestId,
  service,
  online,
}: {
  requestId: string;
  service: ManagedService;
  online: boolean;
}) {
  const offline = !online || service.status !== "running";
  return (
    <section
      className="flex flex-col gap-2.5 border-t border-line pt-3"
      aria-label={`Web address of ${service.name}`}
    >
      <h5 className={`${FIELD_LABEL} m-0`}>Web address</h5>
      {service.port !== null ? (
        <>
          {service.url ? (
            <a
              className={WEB_LINK}
              href={service.url}
              target="_blank"
              rel="noreferrer"
            >
              {service.url}
            </a>
          ) : null}
          <p className={FIELD_HINT}>Port {service.port}</p>
          {offline ? (
            <p className="m-0 text-[13px] leading-[1.5] text-pending">
              This address is offline until the server and this service are
              running.
            </p>
          ) : null}
        </>
      ) : null}
      <PortEditor
        key={service.port ?? "none"}
        requestId={requestId}
        service={service}
      />
      {service.port !== null ? (
        <DomainsSection requestId={requestId} service={service} />
      ) : null}
    </section>
  );
}

type Panel = "env" | "logs" | null;

/** One service: status, settings, lifecycle buttons, logs. */
export function ServiceCard({
  requestId,
  service,
  online,
  defaultPanel = null,
}: {
  requestId: string;
  service: ManagedService;
  /** The box is running; every service operation needs it. */
  online: boolean;
  defaultPanel?: Panel;
}) {
  const act = useServiceAction(requestId);
  const remove = useDeleteService(requestId);
  const [panel, setPanel] = useState<Panel>(defaultPanel);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const deploying = service.status === "deploying";
  const busy = act.isPending || remove.isPending || deploying || !online;
  const missing = service.missingEnv;
  const run = (action: "deploy" | "start" | "stop" | "restart") =>
    act.mutate({ serviceId: service.id, action });
  const toggle = (next: Exclude<Panel, null>) =>
    setPanel((p) => (p === next ? null : next));

  const canStart = service.status === "stopped";
  const canStop = service.status === "running";
  const canRestart = service.status === "running";
  const deployLabel =
    service.status === "draft" || service.status === "failed"
      ? "Deploy"
      : "Redeploy";
  const knownStatus = ["draft", "deploying", "running", "stopped", "failed"].includes(
    service.status,
  );

  return (
    <li
      className="flex flex-col gap-3 rounded-control border border-line bg-ink-0 p-3.5"
      aria-label={`Service ${service.name}`}
    >
      <LiveRegion
        message={`${service.name}: ${serviceStatusLabel(service.status)}`}
      />
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5">
        <h4 className="m-0 font-mono text-[14.5px] font-semibold [overflow-wrap:anywhere]">
          {service.name}
        </h4>
        <StatusBadge status={service.status} />
        {deploying ? <Spinner className="spinner-sm" /> : null}
        <span className="text-[12.5px] text-text-3">{service.runtime}</span>
      </div>
      <p className="m-0 text-[13px] leading-[1.5] text-text-2 [overflow-wrap:anywhere]">
        {sourceSummary(service)}
      </p>
      <p className="m-0 font-mono text-[12.5px] text-text-3 [overflow-wrap:anywhere]">
        $ {service.start}
      </p>
      <WebAddress requestId={requestId} service={service} online={online} />
      {service.status === "failed" ? (
        <p className={FORM_ERROR} role="alert">
          {serviceErrorCopy(service.error)}
        </p>
      ) : null}
      {missing.length > 0 && service.status !== "deploying" ? (
        <p className="m-0 text-[13px] leading-[1.5] text-pending">
          Needs {missing.join(", ")} before it can be deployed.
        </p>
      ) : null}
      {!online ? (
        <p className={FIELD_HINT}>Start the server to change this service.</p>
      ) : null}

      <div className="flex flex-wrap gap-2">
        {knownStatus ? (
          <button
            type="button"
            className={BUTTON_PRIMARY}
            disabled={busy || missing.length > 0}
            onClick={() => run("deploy")}
          >
            {deployLabel}
          </button>
        ) : null}
        {canStart ? (
          <button
            type="button"
            className={BUTTON_OUTLINE_SM}
            disabled={busy}
            onClick={() => run("start")}
          >
            Start
          </button>
        ) : null}
        {canStop ? (
          <button
            type="button"
            className={BUTTON_OUTLINE_SM}
            disabled={busy}
            onClick={() => run("stop")}
          >
            Stop
          </button>
        ) : null}
        {canRestart ? (
          <button
            type="button"
            className={BUTTON_OUTLINE_SM}
            disabled={busy}
            onClick={() => run("restart")}
          >
            Restart
          </button>
        ) : null}
        {service.env.length > 0 ? (
          <button
            type="button"
            className={BUTTON_GHOST_SM}
            aria-expanded={panel === "env"}
            onClick={() => toggle("env")}
          >
            Settings
          </button>
        ) : null}
        <button
          type="button"
          className={BUTTON_GHOST_SM}
          aria-expanded={panel === "logs"}
          onClick={() => toggle("logs")}
        >
          Logs
        </button>
        {confirmDelete ? (
          <span className="flex flex-wrap items-center gap-2">
            <span className="text-[13px] text-text-2">
              Delete {service.name} and its files?
            </span>
            <button
              type="button"
              className={BUTTON_DANGER_SM}
              disabled={remove.isPending || deploying}
              onClick={() => remove.mutate(service.id)}
            >
              {remove.isPending ? <Spinner className="spinner-sm" /> : null}
              Yes, delete
            </button>
            <button
              type="button"
              className={BUTTON_GHOST_SM}
              onClick={() => setConfirmDelete(false)}
            >
              Keep it
            </button>
          </span>
        ) : (
          <button
            type="button"
            className={BUTTON_DANGER_SM}
            disabled={remove.isPending || deploying}
            onClick={() => setConfirmDelete(true)}
          >
            <TrashIcon aria-hidden="true" />
            Delete
          </button>
        )}
      </div>
      {act.isError ? (
        <p className={FORM_ERROR} role="alert">
          {serviceRequestErrorCopy(act.error)}
        </p>
      ) : null}
      {remove.isError ? (
        <p className={FORM_ERROR} role="alert">
          {serviceRequestErrorCopy(remove.error)}
        </p>
      ) : null}
      {panel === "env" ? (
        <div className="border-t border-line pt-3">
          <ServiceEnvForm requestId={requestId} service={service} />
        </div>
      ) : null}
      {panel === "logs" ? (
        <div className="border-t border-line pt-3">
          <LogsViewer serviceId={service.id} />
        </div>
      ) : null}
    </li>
  );
}

type Mode = "template" | "git" | "paste";
const MODES: { id: Mode; label: string }[] = [
  { id: "template", label: "Starter template" },
  { id: "git", label: "Git repository" },
  { id: "paste", label: "Paste code" },
];

interface EnvRow {
  key: string;
  secret: boolean;
  required: boolean;
  description: string;
}
interface FileRow {
  path: string;
  content: string;
}

const FIELD_NAMES: Record<string, string> = {
  name: "Name",
  repoUrl: "Repository address",
  repoRef: "Branch or tag",
  install: "Install command",
  start: "Start command",
  env: "Settings",
  files: "Files",
  templateId: "Template",
  port: "Web port",
};

function firstIssue(error: {
  issues: readonly { path: PropertyKey[]; message: string }[];
}): string {
  const issue = error.issues[0];
  if (!issue) return "Check the form and try again.";
  const head = String(issue.path[0] ?? "");
  const label = Object.hasOwn(FIELD_NAMES, head) ? FIELD_NAMES[head] : null;
  return label ? `${label}: ${issue.message}` : issue.message;
}

function Field({
  id,
  label,
  hint,
  children,
}: {
  id: string;
  label: string;
  hint?: string;
  children: ReactNode;
}) {
  return (
    <div className="flex flex-col gap-1.5">
      <label htmlFor={id} className={FIELD_LABEL}>
        {label}
      </label>
      {children}
      {hint ? <p className={FIELD_HINT}>{hint}</p> : null}
    </div>
  );
}

function EnvKeysEditor({
  rows,
  onChange,
}: {
  rows: EnvRow[];
  onChange: (rows: EnvRow[]) => void;
}) {
  const patch = (index: number, next: Partial<EnvRow>) =>
    onChange(rows.map((r, i) => (i === index ? { ...r, ...next } : r)));
  return (
    <fieldset className="m-0 flex flex-col gap-3 border-0 p-0">
      <legend className={`${FIELD_LABEL} mb-1`}>Settings it needs</legend>
      <p className={FIELD_HINT}>
        Names only, like DISCORD_TOKEN. You type the values after adding the
        service.
      </p>
      {rows.map((row, index) => (
        <div
          key={index}
          className="flex flex-col gap-2 rounded-control border border-line p-3"
        >
          <div className="flex items-start gap-2">
            <input
              aria-label={`Setting ${index + 1} name`}
              className={`${FIELD_INPUT} font-mono`}
              value={row.key}
              placeholder="API_KEY"
              autoCapitalize="characters"
              spellCheck={false}
              onChange={(event) =>
                patch(index, { key: event.target.value.toUpperCase() })
              }
            />
            <button
              type="button"
              className={ICON_BTN}
              aria-label={`Remove setting ${row.key || index + 1}`}
              onClick={() => onChange(rows.filter((_, i) => i !== index))}
            >
              <XIcon aria-hidden="true" />
            </button>
          </div>
          <input
            aria-label={`Setting ${index + 1} description`}
            className={FIELD_INPUT}
            value={row.description}
            placeholder="What it is (optional)"
            maxLength={200}
            onChange={(event) => patch(index, { description: event.target.value })}
          />
          <div className="flex flex-wrap gap-x-5">
            <label className="flex min-h-11 items-center gap-2 text-[13.5px]">
              <input
                type="checkbox"
                className="size-4 accent-[var(--color-accent)]"
                checked={row.secret}
                onChange={(event) => patch(index, { secret: event.target.checked })}
              />
              Secret (hidden when typed)
            </label>
            <label className="flex min-h-11 items-center gap-2 text-[13.5px]">
              <input
                type="checkbox"
                className="size-4 accent-[var(--color-accent)]"
                checked={row.required}
                onChange={(event) =>
                  patch(index, { required: event.target.checked })
                }
              />
              Required to deploy
            </label>
          </div>
        </div>
      ))}
      {rows.length < SERVICE_ENV_KEYS_MAX ? (
        <button
          type="button"
          className={`${BUTTON_OUTLINE_SM} w-fit`}
          onClick={() =>
            onChange([
              ...rows,
              { key: "", secret: true, required: true, description: "" },
            ])
          }
        >
          <PlusIcon aria-hidden="true" />
          Add a setting
        </button>
      ) : null}
    </fieldset>
  );
}

function FilesEditor({
  rows,
  onChange,
}: {
  rows: FileRow[];
  onChange: (rows: FileRow[]) => void;
}) {
  const patch = (index: number, next: Partial<FileRow>) =>
    onChange(rows.map((r, i) => (i === index ? { ...r, ...next } : r)));
  return (
    <fieldset className="m-0 flex flex-col gap-3 border-0 p-0">
      <legend className={`${FIELD_LABEL} mb-1`}>Files</legend>
      {rows.map((row, index) => (
        <div
          key={index}
          className="flex flex-col gap-2 rounded-control border border-line p-3"
        >
          <div className="flex items-start gap-2">
            <input
              aria-label={`File ${index + 1} path`}
              className={`${FIELD_INPUT} font-mono`}
              value={row.path}
              placeholder="bot.py"
              spellCheck={false}
              autoCapitalize="off"
              onChange={(event) => patch(index, { path: event.target.value })}
            />
            {rows.length > 1 ? (
              <button
                type="button"
                className={ICON_BTN}
                aria-label={`Remove file ${row.path || index + 1}`}
                onClick={() => onChange(rows.filter((_, i) => i !== index))}
              >
                <XIcon aria-hidden="true" />
              </button>
            ) : null}
          </div>
          <textarea
            aria-label={`File ${index + 1} content`}
            className={MONO_AREA}
            value={row.content}
            spellCheck={false}
            onChange={(event) => patch(index, { content: event.target.value })}
          />
        </div>
      ))}
      {rows.length < SERVICE_FILES_MAX ? (
        <button
          type="button"
          className={`${BUTTON_OUTLINE_SM} w-fit`}
          onClick={() => onChange([...rows, { path: "", content: "" }])}
        >
          <PlusIcon aria-hidden="true" />
          Add a file
        </button>
      ) : null}
    </fieldset>
  );
}

const NO_ENV: EnvRow[] = [];

/** Builds the POST body from the form, with the shared schema as the judge. */
export function AddServiceForm({
  requestId,
  runtime,
  onCreated,
  onCancel,
}: {
  requestId: string;
  runtime: ServiceRuntime;
  onCreated: (service: ManagedService) => void;
  onCancel: () => void;
}) {
  const create = useCreateService(requestId);
  const templates = SERVICE_TEMPLATE_IDS.filter(
    (id) => SERVICE_TEMPLATES[id].runtime === runtime,
  );
  const [mode, setMode] = useState<Mode>(templates.length > 0 ? "template" : "git");
  const [name, setName] = useState("");
  const [templateId, setTemplateId] = useState<ServiceTemplateId | null>(
    templates[0] ?? null,
  );
  const [repoUrl, setRepoUrl] = useState("");
  const [repoRef, setRepoRef] = useState("");
  const [install, setInstall] = useState("");
  const [start, setStart] = useState("");
  const [env, setEnv] = useState<EnvRow[]>(NO_ENV);
  const [files, setFiles] = useState<FileRow[]>([{ path: "", content: "" }]);
  const [port, setPort] = useState("");
  const [problem, setProblem] = useState<string | null>(null);
  const modes = MODES.filter((m) => m.id !== "template" || templates.length > 0);

  const submit = () => {
    const webPort = parsePort(port);
    if (mode !== "template" && webPort === "invalid") {
      setProblem(`Web port: ${PORT_PROBLEM}`);
      return;
    }
    const portField =
      typeof webPort === "number" ? { port: webPort } : {};
    const envKeys = env.map((e) => ({
      key: e.key,
      secret: e.secret,
      required: e.required,
      description: e.description.trim(),
    }));
    const common = {
      name,
      runtime,
      install: install.trim() === "" ? undefined : install,
      start,
      env: envKeys,
    };
    const candidate =
      mode === "template"
        ? { kind: "template", name, templateId }
        : mode === "git"
          ? {
              kind: "git",
              ...common,
              repoUrl: repoUrl.trim(),
              repoRef: repoRef.trim() === "" ? undefined : repoRef.trim(),
              ...portField,
            }
          : { kind: "paste", ...common, files, ...portField };
    const parsed = CreateServiceBody.safeParse(candidate);
    if (!parsed.success) {
      setProblem(firstIssue(parsed.error));
      return;
    }
    setProblem(null);
    create.mutate(parsed.data, { onSuccess: onCreated });
  };

  return (
    <form
      className="flex flex-col gap-4 rounded-control border border-line bg-ink-0 p-3.5"
      noValidate
      onSubmit={(event) => {
        event.preventDefault();
        submit();
      }}
    >
      <h4 className="m-0 text-[15px] font-semibold">Add a service</h4>
      <div role="radiogroup" aria-label="Where the code comes from" className="flex flex-wrap gap-2">
        {modes.map((m) => (
          <button
            key={m.id}
            type="button"
            role="radio"
            aria-checked={mode === m.id}
            className={
              mode === m.id
                ? `${BUTTON_OUTLINE_SM} border-accent-line text-accent`
                : BUTTON_OUTLINE_SM
            }
            onClick={() => setMode(m.id)}
          >
            {m.label}
          </button>
        ))}
      </div>

      <Field
        id="svc-name"
        label="Name"
        hint="Lowercase letters, digits and dashes, like my-bot."
      >
        <input
          id="svc-name"
          className={`${FIELD_INPUT} font-mono`}
          value={name}
          maxLength={32}
          spellCheck={false}
          autoCapitalize="off"
          aria-invalid={name !== "" && !SERVICE_NAME_PATTERN.test(name)}
          onChange={(event) => setName(event.target.value)}
        />
      </Field>

      {mode === "template" ? (
        <fieldset className="m-0 flex flex-col gap-2 border-0 p-0">
          <legend className={`${FIELD_LABEL} mb-1`}>Starter</legend>
          {templates.map((id) => {
            const template = SERVICE_TEMPLATES[id];
            return (
              <label
                key={id}
                className="flex min-h-11 cursor-pointer items-start gap-3 rounded-control border border-line p-3 has-[:checked]:border-accent-line has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-accent"
              >
                <input
                  type="radio"
                  name="svc-template"
                  className="mt-1 size-4 accent-[var(--color-accent)]"
                  checked={templateId === id}
                  onChange={() => setTemplateId(id)}
                />
                <span className="flex flex-col gap-0.5">
                  <span className="text-[14px] font-semibold">
                    {template.label}
                  </span>
                  <span className={FIELD_HINT}>{template.description}</span>
                </span>
              </label>
            );
          })}
        </fieldset>
      ) : null}

      {mode === "git" ? (
        <>
          <Field
            id="svc-repo"
            label="Repository address"
            hint={`A public https address on ${SERVICE_REPO_HOSTS.join(", ")}.`}
          >
            <input
              id="svc-repo"
              type="url"
              className={FIELD_INPUT}
              value={repoUrl}
              placeholder="https://github.com/you/your-bot"
              spellCheck={false}
              autoCapitalize="off"
              onChange={(event) => setRepoUrl(event.target.value)}
            />
          </Field>
          <Field
            id="svc-ref"
            label="Branch or tag (optional)"
            hint="Leave empty for the default branch."
          >
            <input
              id="svc-ref"
              className={`${FIELD_INPUT} font-mono`}
              value={repoRef}
              spellCheck={false}
              autoCapitalize="off"
              onChange={(event) => setRepoRef(event.target.value)}
            />
          </Field>
        </>
      ) : null}

      {mode === "paste" ? <FilesEditor rows={files} onChange={setFiles} /> : null}

      {mode !== "template" ? (
        <>
          <Field
            id="svc-install"
            label="Install command (optional)"
            hint="Leave empty for the usual one for this kind of server."
          >
            <input
              id="svc-install"
              className={`${FIELD_INPUT} font-mono`}
              value={install}
              maxLength={SERVICE_COMMAND_MAX}
              spellCheck={false}
              autoCapitalize="off"
              onChange={(event) => setInstall(event.target.value)}
            />
          </Field>
          <Field
            id="svc-start"
            label="Start command"
            hint="Don't put tokens or passwords here. Add them as settings below."
          >
            <input
              id="svc-start"
              className={`${FIELD_INPUT} font-mono`}
              value={start}
              maxLength={SERVICE_COMMAND_MAX}
              placeholder={runtime === "python" ? "python bot.py" : "node index.js"}
              spellCheck={false}
              autoCapitalize="off"
              onChange={(event) => setStart(event.target.value)}
            />
          </Field>
          <Field
            id="svc-port"
            label="Web port (optional)"
            hint="For web apps: listen on 0.0.0.0 and the port in $PORT."
          >
            <input
              id="svc-port"
              type="number"
              inputMode="numeric"
              min={1}
              max={65535}
              className={`${FIELD_INPUT} w-32 font-mono`}
              value={port}
              aria-invalid={parsePort(port) === "invalid"}
              onChange={(event) => setPort(event.target.value)}
            />
          </Field>
          <EnvKeysEditor rows={env} onChange={setEnv} />
        </>
      ) : null}

      {problem ? (
        <p className={FORM_ERROR} role="alert">
          {problem}
        </p>
      ) : null}
      {create.isError ? (
        <p className={FORM_ERROR} role="alert">
          {serviceRequestErrorCopy(create.error)}
        </p>
      ) : null}
      <div className="flex flex-wrap gap-2">
        <button type="submit" className={BUTTON_PRIMARY} disabled={create.isPending}>
          {create.isPending ? <Spinner className="spinner-sm" /> : null}
          Add service
        </button>
        <button type="button" className={BUTTON_GHOST_SM} onClick={onCancel}>
          Cancel
        </button>
      </div>
    </form>
  );
}

/** Env keys, commands and source of a proposed service, for the chat card. */
export function SpecSummary({ spec }: { spec: ServiceSpec }) {
  const envKeys: readonly ServiceEnvKey[] =
    spec.kind === "template"
      ? (Object.hasOwn(SERVICE_TEMPLATES, spec.templateId)
          ? SERVICE_TEMPLATES[spec.templateId].env
          : [])
      : spec.env;
  const template =
    spec.kind === "template" && Object.hasOwn(SERVICE_TEMPLATES, spec.templateId)
      ? SERVICE_TEMPLATES[spec.templateId]
      : null;
  const runtime = spec.kind === "template" ? template?.runtime : spec.runtime;
  const install = spec.kind === "template" ? template?.install : spec.install;
  const start = spec.kind === "template" ? template?.start : spec.start;
  const source =
    spec.kind === "template"
      ? sourceSummary({ kind: "template", templateId: spec.templateId })
      : spec.kind === "git"
        ? sourceSummary({ kind: "git", repoUrl: spec.repoUrl, repoRef: spec.repoRef })
        : spec.kind === "paste"
          ? sourceSummary({ kind: "paste", files: spec.files.map((f) => f.path) })
          : "Unknown source";
  return (
    <dl className="m-0 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-[13.5px] [&>dd]:m-0 [&>dd]:[overflow-wrap:anywhere] [&>dt]:text-text-3">
      <dt>Source</dt>
      <dd>{source}</dd>
      <dt>Runs on</dt>
      <dd>{runtime ?? "unknown"}</dd>
      <dt>Install</dt>
      <dd className="font-mono text-[12.5px]">{install ?? "default for this kind of server"}</dd>
      <dt>Start</dt>
      <dd className="font-mono text-[12.5px]">{start ?? "unknown"}</dd>
      <dt>Settings</dt>
      <dd>
        {envKeys.length === 0
          ? "none"
          : envKeys.map((k) => (
              <span key={k.key} className="mr-2 inline-block font-mono text-[12.5px]">
                {k.key}
                {k.secret ? " (secret)" : ""}
              </span>
            ))}
      </dd>
    </dl>
  );
}

/** The Services section of a server page. */
export function ServicesPanel({ request }: { request: ServerRequest }) {
  const runtime = serviceRuntimeOf(request);
  const hosts = canHostServices(request);
  const services = useServices(request.id, hosts);
  const [adding, setAdding] = useState(false);
  const [openFor, setOpenFor] = useState<string | null>(null);
  if (runtime === null || !hosts) return null;
  const online = request.status === "running";
  const list = [...(services.data?.services ?? [])].sort((a, b) =>
    a.createdAt.localeCompare(b.createdAt),
  );

  return (
    <section className={CARD} aria-labelledby="services-title">
      <div className={CARD_HEAD}>
        <div>
          <h2 id="services-title" className={CARD_TITLE}>
            Bots and apps
          </h2>
          <p className={CARD_SUB}>
            Run your own bot or app on this server. It starts on its own and
            restarts if it crashes.
          </p>
        </div>
        {!adding && list.length < SERVICES_PER_SERVER_MAX ? (
          <button
            type="button"
            className={BUTTON_OUTLINE_SM}
            disabled={!online}
            onClick={() => setAdding(true)}
          >
            <PlusIcon aria-hidden="true" />
            Add a service
          </button>
        ) : null}
      </div>
      {!online ? (
        <p className={`${FIELD_HINT} mb-3`}>
          Start the server to add or change services.
        </p>
      ) : null}
      <div className="flex flex-col gap-3">
        {services.isPending ? (
          <p className={FIELD_HINT}>Loading…</p>
        ) : services.isError ? (
          <p className={FORM_ERROR} role="alert">
            {serviceRequestErrorCopy(services.error)}
          </p>
        ) : list.length === 0 && !adding ? (
          <p className="m-0 text-[13.5px] text-text-2">
            Nothing here yet. Start from a ready-made bot, a Git repository, or
            code you paste.
          </p>
        ) : null}
        {list.length > 0 ? (
          <ul className="m-0 flex list-none flex-col gap-3 p-0">
            {list.map((service) => (
              <ServiceCard
                key={service.id}
                requestId={request.id}
                service={service}
                online={online}
                defaultPanel={
                  openFor === service.id && service.env.length > 0 ? "env" : null
                }
              />
            ))}
          </ul>
        ) : null}
        {adding ? (
          <AddServiceForm
            requestId={request.id}
            runtime={runtime}
            onCancel={() => setAdding(false)}
            onCreated={(service) => {
              setOpenFor(service.id);
              setAdding(false);
            }}
          />
        ) : null}
      </div>
    </section>
  );
}
