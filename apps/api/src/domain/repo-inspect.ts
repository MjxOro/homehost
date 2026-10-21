import { containsSecret } from "@homehost/shared";

const REPO_URL = /^https:\/\/github\.com\/([A-Za-z0-9._-]+)\/([A-Za-z0-9._-]+?)(?:\.git)?\/?$/;
const TIMEOUT_MS = 5_000;
const README_CHARS = 1500;
const LIST_MAX = 40;
const ENV_EXAMPLES = [".env.example", ".env.sample", "example.env", ".env.template"];

export interface RepoSummary {
  repoUrl: string;
  defaultBranch: string;
  description: string | null;
  languages: string[];
  rootFiles: string[];
  readme: string | null;
  packageJson: {
    scripts: Record<string, string>;
    dependencies: string[];
  } | null;
  requirements: string[] | null;
  /** Variable names from an example env file; values are never read. */
  envKeys: string[];
  hasDockerfile: boolean;
  hasCompose: boolean;
}

/** Null for anything that is not a plain public github.com repository URL. */
export function parseGithubRepo(
  url: string,
): { owner: string; repo: string } | null {
  const m = REPO_URL.exec(url);
  return m ? { owner: m[1]!, repo: m[2]! } : null;
}

async function get(
  fetchFn: typeof globalThis.fetch,
  url: string,
): Promise<string | null> {
  try {
    const res = await fetchFn(url, {
      method: "GET",
      headers: { accept: "application/vnd.github+json", "user-agent": "homehost" },
      signal: AbortSignal.timeout(TIMEOUT_MS),
    });
    if (!res.ok) return null;
    return (await res.text()).slice(0, 100_000);
  } catch {
    return null;
  }
}

const json = <T>(text: string | null): T | null => {
  if (text === null) return null;
  try {
    return JSON.parse(text) as T;
  } catch {
    return null;
  }
};

/**
 * Bounded facts about a public GitHub repository, enough to propose a
 * service. Only api.github.com and raw.githubusercontent.com are contacted.
 */
export async function inspectRepo(
  fetchFn: typeof globalThis.fetch,
  url: string,
): Promise<RepoSummary | null> {
  const parsed = parseGithubRepo(url);
  if (!parsed) return null;
  const { owner, repo } = parsed;
  const api = `https://api.github.com/repos/${owner}/${repo}`;
  const meta = json<{ default_branch?: string; description?: string | null }>(
    await get(fetchFn, api),
  );
  if (!meta?.default_branch) return null;
  const branch = meta.default_branch;
  const raw = (path: string) =>
    get(
      fetchFn,
      `https://raw.githubusercontent.com/${owner}/${repo}/${encodeURIComponent(branch)}/${path}`,
    );
  const [languages, root, readme, pkg, reqs, ...examples] = await Promise.all([
    get(fetchFn, `${api}/languages`),
    get(fetchFn, `${api}/contents/`),
    raw("README.md"),
    raw("package.json"),
    raw("requirements.txt"),
    ...ENV_EXAMPLES.map(raw),
  ]);
  const rootFiles = (json<{ name?: string }[]>(root) ?? [])
    .map((f) => f.name ?? "")
    .filter((n) => n !== "")
    .slice(0, LIST_MAX);
  const pkgJson = json<{
    scripts?: Record<string, string>;
    dependencies?: Record<string, string>;
  }>(pkg);
  const exampleText = examples.find((e) => e !== null) ?? null;
  const readmeHead = readme?.slice(0, README_CHARS) ?? null;
  return {
    repoUrl: `https://github.com/${owner}/${repo}`,
    defaultBranch: branch,
    description: meta.description?.slice(0, 200) ?? null,
    languages: Object.keys(json<Record<string, number>>(languages) ?? {}).slice(0, 5),
    rootFiles,
    readme: readmeHead && !containsSecret(readmeHead) ? readmeHead : null,
    packageJson: pkgJson
      ? {
          scripts: Object.fromEntries(
            Object.entries(pkgJson.scripts ?? {})
              .slice(0, 10)
              .map(([k, v]) => [k, String(v).slice(0, 120)]),
          ),
          dependencies: Object.keys(pkgJson.dependencies ?? {}).slice(0, LIST_MAX),
        }
      : null,
    requirements: reqs
      ? reqs
          .split("\n")
          .map((l) => l.trim())
          .filter((l) => l !== "" && !l.startsWith("#"))
          .slice(0, LIST_MAX)
          .map((l) => l.slice(0, 80))
      : null,
    envKeys: exampleText
      ? [
          ...new Set(
            exampleText
              .split("\n")
              .map((l) => /^\s*(?:export\s+)?([A-Z][A-Z0-9_]{0,63})\s*=/.exec(l)?.[1])
              .filter((k): k is string => k !== undefined),
          ),
        ].slice(0, 20)
      : [],
    hasDockerfile: rootFiles.includes("Dockerfile"),
    hasCompose: rootFiles.some((n) =>
      /^(docker-)?compose\.ya?ml$/.test(n),
    ),
  };
}
