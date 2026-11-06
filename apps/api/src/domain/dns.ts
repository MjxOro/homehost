/** Public DNS answers for custom-domain checks. */
export interface DnsResolver {
  /**
   * Records of exactly `type` at `name` (CNAME chains are followed by the
   * resolver). TXT values are decoded: one string per record, split chunks
   * joined. An empty list means the name has no such record (or does not
   * exist); a failed lookup throws.
   */
  lookup(name: string, type: "A" | "AAAA" | "TXT"): Promise<string[]>;
}

const DOH_URL = "https://cloudflare-dns.com/dns-query";
const DOH_TIMEOUT_MS = 5000;
const RECORD_TYPE = { A: 1, AAAA: 28, TXT: 16 } as const;
const STATUS_NOERROR = 0;
const STATUS_NXDOMAIN = 3;

interface DohAnswer {
  type?: unknown;
  data?: unknown;
}
interface DohResponse {
  Status?: unknown;
  Answer?: unknown;
}

/**
 * A DoH TXT `data` is one or more quoted character-strings
 * (`"abc" "def"`); the record's value is their concatenation.
 */
function decodeTxt(data: string): string {
  const chunks = [...data.matchAll(/"((?:[^"\\]|\\.)*)"/g)];
  if (chunks.length === 0) return data;
  return chunks
    .map((m) =>
      m[1]!.replace(/\\(\d{3}|.)/g, (_all, c: string) =>
        c.length === 3 ? String.fromCharCode(Number(c)) : c,
      ),
    )
    .join("");
}

/** Cloudflare's DNS-over-HTTPS JSON API. */
export function createDohResolver(
  fetchImpl: typeof globalThis.fetch = globalThis.fetch,
): DnsResolver {
  return {
    async lookup(name, type) {
      const url = `${DOH_URL}?name=${encodeURIComponent(name)}&type=${type}`;
      const res = await fetchImpl(url, {
        headers: { accept: "application/dns-json" },
        signal: AbortSignal.timeout(DOH_TIMEOUT_MS),
      });
      if (!res.ok) throw new Error(`DoH lookup failed: HTTP ${res.status}`);
      const body = (await res.json()) as DohResponse;
      if (body.Status === STATUS_NXDOMAIN) return [];
      if (body.Status !== STATUS_NOERROR)
        throw new Error(`DoH lookup failed: status ${String(body.Status)}`);
      const answers = Array.isArray(body.Answer)
        ? (body.Answer as DohAnswer[])
        : [];
      return answers
        .filter(
          (a): a is { type: number; data: string } =>
            a.type === RECORD_TYPE[type] && typeof a.data === "string",
        )
        .map((a) => (type === "TXT" ? decodeTxt(a.data) : a.data));
    },
  };
}
