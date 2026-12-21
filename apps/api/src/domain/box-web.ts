import { and, eq, ne, or, sql } from "drizzle-orm";
import { Effect } from "effect";
import type { PortalUser, SetBoxWebInput } from "@homehost/shared";
import * as schema from "../db/schema.js";
import { BoxConflict, BoxInvalid, BoxNotFound } from "./box.js";
import { DatabaseTag } from "./Database.js";
import { DbFailure } from "./errors.js";
import type { MachineRow } from "./agent-access.js";

const LABEL = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
// Labels that already belong to fixed edge services under the base domain.
const RESERVED_LABELS: Record<string, true> = { ssh: true };

function isUniqueViolation(e: unknown): boolean {
  let current = e;
  for (let depth = 0; depth < 4; depth++) {
    if (typeof current !== "object" || current === null) return false;
    if ("code" in current && current.code === "23505") return true;
    current = "cause" in current ? current.cause : null;
  }
  return false;
}

/** Normalize one label under the panel base domain, or report why not. */
function webHostnameOf(
  raw: string,
  baseDomain: string,
): { ok: true; hostname: string } | { ok: false; message: string } {
  const hostname = raw.trim().toLowerCase();
  const base = baseDomain.toLowerCase();
  if (hostname === base)
    return { ok: false, message: "choose a hostname under the panel domain" };
  if (!hostname.endsWith(`.${base}`))
    return { ok: false, message: `hostname must end in .${base}` };
  const label = hostname.slice(0, -(base.length + 1));
  if (!LABEL.test(label))
    return {
      ok: false,
      message: "use one lowercase DNS label under the panel domain",
    };
  if (RESERVED_LABELS[label])
    return { ok: false, message: "that hostname is reserved" };
  return { ok: true, hostname };
}

type SetOutcome =
  { ok: true; row: MachineRow } | { ok: false; reason: "missing" | "taken" };

/**
 * Sets or clears explicit box-level HTTP exposure. Owner-only; the hostname
 * must be free of collisions with every routed hostname in the panel.
 */
export const setBoxWeb = (input: {
  user: PortalUser;
  requestId: string;
  baseDomain: string;
  body: SetBoxWebInput;
}): Effect.Effect<
  MachineRow,
  BoxConflict | BoxInvalid | BoxNotFound | DbFailure,
  DatabaseTag
> =>
  Effect.gen(function* () {
    const { hostname: rawHostname, port } = input.body;
    if ((rawHostname === null) !== (port === null))
      return yield* new BoxInvalid({
        code: "invalid",
        message: "hostname and port must be set together or both null",
      });

    let hostname: string | null = null;
    if (rawHostname !== null) {
      const checked = webHostnameOf(rawHostname, input.baseDomain);
      if (!checked.ok)
        return yield* new BoxInvalid({
          code: "invalid",
          message: checked.message,
        });
      hostname = checked.hostname;
    }

    const db = yield* DatabaseTag;
    const outcome: SetOutcome = yield* Effect.tryPromise({
      try: () =>
        db.transaction(async (tx) => {
          await tx.execute(
            sql`SELECT 1 FROM server_requests WHERE id = ${input.requestId} FOR UPDATE`,
          );
          const [row] = await tx
            .select()
            .from(schema.serverRequests)
            .where(
              and(
                eq(schema.serverRequests.id, input.requestId),
                eq(schema.serverRequests.ownerId, input.user.id),
                ne(schema.serverRequests.status, "deleted"),
              ),
            )
            .limit(1);
          if (!row) return { ok: false as const, reason: "missing" as const };

          if (hostname !== null) {
            // Serialize collisions on the same public hostname.
            await tx.execute(
              sql`SELECT pg_advisory_xact_lock(hashtext(${hostname}))`,
            );
            const [boxHit] = await tx
              .select({ id: schema.serverRequests.id })
              .from(schema.serverRequests)
              .where(
                and(
                  ne(schema.serverRequests.id, row.id),
                  or(
                    eq(schema.serverRequests.subdomain, hostname),
                    eq(schema.serverRequests.desktopHostname, hostname),
                    eq(schema.serverRequests.webHostname, hostname),
                  ),
                ),
              )
              .limit(1);
            const [serviceHit] = await tx
              .select({ id: schema.services.id })
              .from(schema.services)
              .where(eq(schema.services.hostname, hostname))
              .limit(1);
            const [domainHit] = await tx
              .select({ id: schema.serviceDomains.id })
              .from(schema.serviceDomains)
              .where(eq(schema.serviceDomains.hostname, hostname))
              .limit(1);
            if (boxHit || serviceHit || domainHit)
              return { ok: false as const, reason: "taken" as const };
          }

          const [updated] = await tx
            .update(schema.serverRequests)
            .set({
              webHostname: hostname,
              webPort: port,
              updatedAt: new Date(),
            })
            .where(eq(schema.serverRequests.id, row.id))
            .returning();
          return { ok: true as const, row: updated! };
        }),
      catch: (cause): BoxConflict | DbFailure =>
        isUniqueViolation(cause)
          ? new BoxConflict({ code: "web_hostname_taken" })
          : new DbFailure({ cause }),
    });
    if (!outcome.ok)
      return yield* outcome.reason === "missing"
        ? new BoxNotFound()
        : new BoxConflict({ code: "web_hostname_taken" });
    return outcome.row;
  });
