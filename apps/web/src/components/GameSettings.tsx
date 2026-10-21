import { useState } from "react";
import {
  GAME_CONFIGS,
  RECIPES,
  validateGameConfig,
  type GameConfigField,
  type GameConfigSpec,
  type GameConfigValue,
  type RecipeId,
  type ServerRequest,
} from "@homehost/shared";
import { serviceRequestErrorCopy } from "../lib/concierge";
import { useGameConfig, useSetGameConfig } from "../lib/query";
import {
  FIELD_HINT,
  FIELD_INPUT,
  FIELD_LABEL,
} from "./ServicesPanel";
import { CopyCode } from "./RequestList";
import { Spinner } from "./icons";
import {
  BUTTON_GHOST_SM,
  BUTTON_PRIMARY,
  CARD,
  CARD_HEAD,
  CARD_SUB,
  CARD_TITLE,
  FORM_ERROR,
} from "./primitives";

/** The settings spec of a box, or null when its recipe has none (or is unknown). */
export function gameSpecOf(
  request: Pick<ServerRequest, "recipeId">,
): GameConfigSpec | null {
  const id = request.recipeId;
  if (id === null || !Object.hasOwn(GAME_CONFIGS, id)) return null;
  return GAME_CONFIGS[id as RecipeId] ?? null;
}

function SettingField({
  id,
  field,
  value,
  onChange,
}: {
  id: string;
  field: GameConfigField;
  value: GameConfigValue | "";
  onChange: (value: GameConfigValue) => void;
}) {
  const [reveal, setReveal] = useState(false);
  switch (field.type) {
    case "bool":
      return (
        <label className="flex min-h-11 items-center gap-3 text-[14px]">
          <input
            id={id}
            type="checkbox"
            className="size-5 accent-[var(--color-accent)]"
            checked={value === true}
            onChange={(event) => onChange(event.target.checked)}
          />
          <span className={FIELD_LABEL}>{field.label}</span>
        </label>
      );
    case "enum":
      return (
        <div className="flex flex-col gap-1.5">
          <label htmlFor={id} className={FIELD_LABEL}>
            {field.label}
          </label>
          <select
            id={id}
            className={FIELD_INPUT}
            value={typeof value === "string" ? value : ""}
            onChange={(event) => onChange(event.target.value)}
          >
            {typeof value !== "string" || !field.options.includes(value) ? (
              <option value="" disabled>
                Not set
              </option>
            ) : null}
            {field.options.map((option) => (
              <option key={option} value={option}>
                {option}
              </option>
            ))}
          </select>
        </div>
      );
    case "int":
      return (
        <div className="flex flex-col gap-1.5">
          <label htmlFor={id} className={FIELD_LABEL}>
            {field.label}
          </label>
          <input
            id={id}
            type="number"
            inputMode="numeric"
            className={FIELD_INPUT}
            min={field.min}
            max={field.max}
            step={1}
            value={value === "" ? "" : String(value)}
            onChange={(event) =>
              onChange(
                event.target.value === "" ? "" : Number(event.target.value),
              )
            }
          />
          <p className={FIELD_HINT}>
            {field.min} to {field.max}
          </p>
        </div>
      );
    case "string":
      return (
        <div className="flex flex-col gap-1.5">
          <label htmlFor={id} className={FIELD_LABEL}>
            {field.label}
          </label>
          <div className="flex items-start gap-2">
            <input
              id={id}
              type={field.secret && !reveal ? "password" : "text"}
              className={FIELD_INPUT}
              value={typeof value === "string" ? value : ""}
              maxLength={field.maxLength}
              autoComplete={field.secret ? "new-password" : "off"}
              spellCheck={false}
              onChange={(event) => onChange(event.target.value)}
            />
            {field.secret ? (
              <button
                type="button"
                className={`${BUTTON_GHOST_SM} shrink-0 whitespace-nowrap`}
                aria-pressed={reveal}
                onClick={() => setReveal((r) => !r)}
              >
                {reveal ? "Hide" : "Show"}
              </button>
            ) : null}
          </div>
        </div>
      );
  }
}

/** Typed settings form for a running game server; sends only what changed. */
export function GameSettings({ request }: { request: ServerRequest }) {
  const spec = gameSpecOf(request);
  const active =
    spec !== null &&
    request.setupStatus === "done" &&
    request.status === "running";
  const config = useGameConfig(request.id, active);
  const save = useSetGameConfig(request.id);
  const [edits, setEdits] = useState<Record<string, GameConfigValue>>({});
  const [problem, setProblem] = useState<string | null>(null);
  const [saved, setSaved] = useState(false);
  if (spec === null || !active) return null;

  const current = config.data?.values ?? {};
  const changed = Object.keys(edits).length;

  const edit = (field: GameConfigField, value: GameConfigValue) => {
    setSaved(false);
    setProblem(null);
    const before = current[field.key] ?? null;
    setEdits((prev) => {
      const next = { ...prev };
      if (before !== null && value === before)
        delete next[field.key];
      else next[field.key] = value;
      return next;
    });
  };

  const submit = () => {
    const checked = validateGameConfig(spec, edits, current);
    if (!checked.ok) {
      setProblem(checked.error);
      return;
    }
    setProblem(null);
    save.mutate(
      { values: edits },
      {
        onSuccess: () => {
          setEdits({});
          setSaved(true);
        },
      },
    );
  };

  return (
    <section className={CARD} aria-labelledby="game-settings-title">
      <div className={CARD_HEAD}>
        <div>
          <h2 id="game-settings-title" className={CARD_TITLE}>
            Game settings
          </h2>
          <p className={CARD_SUB}>
            Saving restarts the game server, so players are disconnected for a
            moment.
          </p>
        </div>
      </div>
      {config.isPending ? (
        <p className={FIELD_HINT}>Loading settings…</p>
      ) : config.isError ? (
        <p className={FORM_ERROR} role="alert">
          {serviceRequestErrorCopy(config.error)}
        </p>
      ) : (
        <form
          className="flex flex-col gap-4"
          autoComplete="off"
          noValidate
          onSubmit={(event) => {
            event.preventDefault();
            submit();
          }}
        >
          {config.data.joinCode ? (
            <div className="flex flex-col gap-1">
              <span className={FIELD_LABEL}>Join code</span>
              <CopyCode
                value={config.data.joinCode}
                name="join code"
                className="mt-0"
              />
              <p className={FIELD_HINT}>
                Players choose Join by code in Valheim and enter this.
              </p>
            </div>
          ) : RECIPES[config.data.recipeId]?.connection === "join_code" ? (
            <p className={FIELD_HINT} role="status">
              Waiting for the join code. It shows up here a few minutes after
              the server starts.
            </p>
          ) : null}
          <div className="grid gap-4 sm:grid-cols-2">
            {spec.fields.map((field) => {
              const id = `cfg-${request.id}-${field.key}`;
              const stored = current[field.key] ?? "";
              return (
                <SettingField
                  key={field.key}
                  id={id}
                  field={field}
                  value={
                    Object.hasOwn(edits, field.key)
                      ? (edits[field.key] ?? "")
                      : stored
                  }
                  onChange={(value) => edit(field, value)}
                />
              );
            })}
          </div>
          <div className="flex flex-wrap items-center gap-3">
            <button
              type="submit"
              className={BUTTON_PRIMARY}
              disabled={save.isPending || changed === 0}
            >
              {save.isPending ? <Spinner className="spinner-sm" /> : null}
              Save and restart
            </button>
            {saved ? (
              <span className="text-[13px] text-ok" role="status">
                Saved. The server is restarting.
              </span>
            ) : null}
          </div>
          {problem ? (
            <p className={FORM_ERROR} role="alert">
              {problem}
            </p>
          ) : null}
          {save.isError ? (
            <p className={FORM_ERROR} role="alert">
              {serviceRequestErrorCopy(save.error)}
            </p>
          ) : null}
        </form>
      )}
    </section>
  );
}
