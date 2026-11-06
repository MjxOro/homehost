import {
  GAME_CONFIGS,
  type AgentMessage,
  type ConfigProposal,
  type GameConfigField,
  type GameConfigValue,
  type RecipeId,
  type ServerRequest,
  type ServiceProposal,
} from "@homehost/shared";
import { serviceRequestErrorCopy } from "../lib/concierge";
import {
  useCreateService,
  useGameConfig,
  useServices,
  useSetGameConfig,
} from "../lib/query";
import { Spinner } from "./icons";
import { BUTTON_PRIMARY, CARD, FORM_ERROR } from "./primitives";
import { FIELD_HINT, ServiceCard, SpecSummary } from "./ServicesPanel";

const CARD_BODY = `${CARD} flex flex-col gap-3 text-[14px] leading-[1.55]`;

/** "Add it" creates the service from the proposal; secrets go in the form after. */
export function ServiceProposalCard({
  message,
  proposal,
  request,
}: {
  message: AgentMessage;
  proposal: ServiceProposal;
  request: ServerRequest | undefined;
}) {
  const services = useServices(proposal.requestId);
  const create = useCreateService(proposal.requestId);
  const existing = services.data?.services.find(
    (s) => s.name === proposal.spec.name,
  );
  const online = request?.status === "running";
  return (
    <section
      className={CARD_BODY}
      aria-label={`Suggested service ${proposal.spec.name}`}
    >
      <h3 className="m-0 text-[15px] font-semibold">
        <span className="font-mono">{proposal.spec.name}</span>
      </h3>
      <SpecSummary spec={proposal.spec} />
      {proposal.spec.kind !== "template" && proposal.spec.port !== undefined ? (
        <p className="m-0 text-[13px] text-text-2">
          Web address on port{" "}
          <span className="font-mono">{proposal.spec.port}</span>
        </p>
      ) : null}
      {existing ? (
        <>
          <p className="m-0 text-[13px] text-text-3">
            Added. Fill in its settings, then deploy it.
          </p>
          <ul className="m-0 list-none p-0">
            <ServiceCard
              requestId={proposal.requestId}
              service={existing}
              online={online}
              defaultPanel={
                existing.status === "draft" && existing.env.length > 0
                  ? "env"
                  : null
              }
            />
          </ul>
        </>
      ) : (
        <>
          <button
            type="button"
            className={`${BUTTON_PRIMARY} w-full sm:w-fit`}
            disabled={create.isPending || !online}
            onClick={() =>
              create.mutate({ ...proposal.spec, proposalMessageId: message.id })
            }
          >
            {create.isPending ? <Spinner className="spinner-sm" /> : null}
            Add it
          </button>
          {!online ? (
            <p className={FIELD_HINT}>Start the server first.</p>
          ) : (
            <p className={FIELD_HINT}>
              Nothing runs until you deploy it. You'll type any tokens into a
              private form, never into this chat.
            </p>
          )}
        </>
      )}
      {create.isError ? (
        <p className={FORM_ERROR} role="alert">
          {serviceRequestErrorCopy(create.error)}
        </p>
      ) : null}
    </section>
  );
}

function showValue(
  field: GameConfigField | undefined,
  value: GameConfigValue | null | undefined,
): string {
  if (field?.type === "string" && field.secret) return "hidden";
  if (value === null || value === undefined) return "not set";
  if (typeof value === "boolean") return value ? "on" : "off";
  return String(value) === "" ? "empty" : String(value);
}

/** Current → proposed diff; "Apply" saves exactly the proposed keys. */
export function ConfigProposalCard({
  message,
  proposal,
}: {
  message: AgentMessage;
  proposal: ConfigProposal;
}) {
  const config = useGameConfig(proposal.requestId, true);
  const apply = useSetGameConfig(proposal.requestId);
  const recipeId = config.data?.recipeId;
  const spec =
    recipeId !== undefined && Object.hasOwn(GAME_CONFIGS, recipeId)
      ? GAME_CONFIGS[recipeId as RecipeId]
      : undefined;
  const entries = Object.entries(proposal.values);
  const current = config.data?.values ?? {};
  const applied =
    apply.isSuccess ||
    (config.data !== undefined &&
      entries.every(([key, value]) => {
        const field = spec?.fields.find((f) => f.key === key);
        if (field?.type === "string" && field.secret) return false;
        return current[key] === value;
      }));
  return (
    <section className={CARD_BODY} aria-label="Suggested settings change">
      <h3 className="m-0 text-[15px] font-semibold">Settings change</h3>
      <ul className="m-0 flex list-none flex-col gap-1.5 p-0">
        {entries.map(([key, value]) => {
          const field = spec?.fields.find((f) => f.key === key);
          return (
            <li
              key={key}
              className="flex flex-wrap items-baseline gap-x-2 text-[13.5px] [overflow-wrap:anywhere]"
            >
              <span className="font-semibold">{field?.label ?? key}</span>
              <span className="text-text-3">
                {config.data === undefined
                  ? "checking…"
                  : showValue(field, current[key])}
              </span>
              <span aria-hidden="true">→</span>
              <span className="sr-only">changes to</span>
              <span className="font-semibold text-accent">
                {showValue(field, value)}
              </span>
            </li>
          );
        })}
      </ul>
      {applied ? (
        <p className="m-0 text-[13px] text-ok" role="status">
          Applied.
        </p>
      ) : (
        <>
          <button
            type="button"
            className={`${BUTTON_PRIMARY} w-full sm:w-fit`}
            disabled={apply.isPending || config.isPending}
            onClick={() =>
              apply.mutate({
                values: proposal.values,
                proposalMessageId: message.id,
              })
            }
          >
            {apply.isPending ? <Spinner className="spinner-sm" /> : null}
            Apply
          </button>
          <p className={FIELD_HINT}>Applying restarts the game server.</p>
        </>
      )}
      {config.isError ? (
        <p className={FORM_ERROR} role="alert">
          {serviceRequestErrorCopy(config.error)}
        </p>
      ) : null}
      {apply.isError ? (
        <p className={FORM_ERROR} role="alert">
          {serviceRequestErrorCopy(apply.error)}
        </p>
      ) : null}
    </section>
  );
}
