// Concierge catalogs and plain constants. Deliberately zod-free so the web
// can import labels and codes without bundling the contract schemas.

export const OFFERED_USE_CASE_IDS = [
  "game_server",
  "dev_box",
  "always_on",
  "remote_desktop",
  "learn_linux",
  "website",
] as const;
export type OfferedUseCaseId = (typeof OFFERED_USE_CASE_IDS)[number];
export const USE_CASE_IDS = [...OFFERED_USE_CASE_IDS, "not_offered"] as const;
export type UseCaseId = (typeof USE_CASE_IDS)[number];

/** `description` doubles as the Jev criterion for the option. */
export const USE_CASES: Record<
  UseCaseId,
  { label: string; description: string }
> = {
  game_server: {
    label: "Game server",
    description:
      "Host a multiplayer game server (Minecraft, Valheim, ...) to play with friends",
  },
  dev_box: {
    label: "Dev box",
    description: "A remote Linux machine to write, build and test code",
  },
  always_on: {
    label: "Apps & services",
    description:
      "Deploy and run your own apps, web apps, APIs, bots, scripts or background jobs on a server you control",
  },
  remote_desktop: {
    label: "Remote desktop",
    description: "A graphical Linux desktop used from the browser",
  },
  learn_linux: {
    label: "Learn Linux",
    description: "Learn Linux and the command line on a safe machine",
  },
  website: {
    label: "Website or blog",
    description:
      "A website, blog or portfolio: mostly pages for people to read",
  },
  not_offered: {
    label: "Not offered",
    description:
      "Not offered here: GPU or AI model hosting, email servers, VPNs or proxies for other people, Windows, crypto mining",
  },
};

export const RECIPE_IDS = [
  "none",
  "node",
  "python",
  "docker",
  "code_server",
  "minecraft_java",
  "minecraft_paper",
  "minecraft_fabric",
  "minecraft_bedrock",
  "valheim",
] as const;
export type RecipeId = (typeof RECIPE_IDS)[number];

export const SETUP_STEP_IDS = [
  "update_packages",
  "install_java",
  "download_minecraft",
  "install_paper",
  "install_fabric",
  "configure_minecraft",
  "install_valheim",
  "configure_valheim",
  "start_valheim",
  "wait_valheim",
  "install_node",
  "install_python",
  "install_docker",
  "start_service",
  "wait_ready",
] as const;
export type SetupStepId = (typeof SETUP_STEP_IDS)[number];

/** Plain-language step labels shown while a box is being set up. */
export const SETUP_STEPS: Record<SetupStepId, { label: string }> = {
  update_packages: { label: "Updating the system packages" },
  install_java: { label: "Installing the Java version Minecraft needs" },
  download_minecraft: { label: "Downloading the official Minecraft server" },
  install_paper: {
    label: "Installing Java and the latest Paper server for Minecraft",
  },
  install_fabric: {
    label: "Installing Java and the latest Fabric server for Minecraft",
  },
  configure_minecraft: { label: "Creating the world and server settings" },
  install_valheim: {
    label: "Downloading the Valheim server with SteamCMD",
  },
  configure_valheim: { label: "Creating the world and server settings" },
  start_valheim: { label: "Starting Valheim as a background service" },
  wait_valheim: { label: "Waiting for the Valheim join code" },
  install_node: { label: "Installing Node.js and npm" },
  install_python: { label: "Installing Python, pip and venv" },
  install_docker: { label: "Installing Docker and Docker Compose" },
  start_service: { label: "Starting it as a background service" },
  wait_ready: { label: "Waiting for it to answer" },
};

/** Lifecycle of a request's setup recipe. `none` = no recipe (plain Ubuntu). */
export const SETUP_STATUSES = [
  "none",
  "pending",
  "running",
  "done",
  "failed",
] as const;
export type SetupStatus = (typeof SETUP_STATUSES)[number];

/**
 * Setups for first boot. `requiresVm`: cannot run in a container plan.
 * `game`: players connect to it directly (drives connection warnings).
 * `connection`: how players reach a game: `address` = type the box hostname,
 * `join_code` = enter a code the game prints (Valheim crossplay relay), null
 * for non-games. `minMemoryMb`: smallest plan memory the recipe runs on.
 * `installable`: the worker can install it today; others are suggested but
 * "coming soon" and can't be requested. `eula`: the user must accept that
 * license when requesting. `steps`: what the worker runs, in order.
 */
export type RecipeConnection = "address" | "join_code";

export const RECIPES: Record<
  RecipeId,
  {
    label: string;
    description: string;
    requiresVm: boolean;
    game: boolean;
    connection: RecipeConnection | null;
    minMemoryMb: number;
    installable: boolean;
    eula: "minecraft" | null;
    steps: readonly SetupStepId[];
  }
> = {
  none: {
    label: "Plain Ubuntu",
    description: "Plain Ubuntu, nothing extra installed",
    requiresVm: false,
    game: false,
    connection: null,
    minMemoryMb: 0,
    installable: true,
    eula: null,
    steps: [],
  },
  node: {
    label: "Node.js",
    description: "Node.js runtime for JavaScript or TypeScript apps and bots",
    requiresVm: false,
    game: false,
    connection: null,
    minMemoryMb: 0,
    installable: true,
    eula: null,
    steps: ["update_packages", "install_node"],
  },
  python: {
    label: "Python",
    description: "Python runtime for scripts, bots and web apps",
    requiresVm: false,
    game: false,
    connection: null,
    minMemoryMb: 0,
    installable: true,
    eula: null,
    steps: ["update_packages", "install_python"],
  },
  docker: {
    label: "Docker",
    description: "Docker engine to run containerized apps",
    requiresVm: false,
    game: false,
    connection: null,
    minMemoryMb: 0,
    installable: true,
    eula: null,
    steps: ["update_packages", "install_docker"],
  },
  code_server: {
    label: "VS Code in the browser",
    description: "VS Code in the browser (code-server) for coding",
    requiresVm: false,
    game: false,
    connection: null,
    minMemoryMb: 0,
    installable: false,
    eula: null,
    steps: [],
  },
  minecraft_java: {
    label: "Minecraft Java",
    description: "Minecraft Java Edition server (PC and Mac players)",
    requiresVm: false,
    game: true,
    connection: "address",
    minMemoryMb: 2048,
    installable: true,
    eula: "minecraft",
    steps: [
      "update_packages",
      "install_java",
      "download_minecraft",
      "configure_minecraft",
      "start_service",
      "wait_ready",
    ],
  },
  minecraft_paper: {
    label: "Minecraft Paper",
    description:
      "Minecraft Java server on Paper, for plugins and better performance",
    requiresVm: false,
    game: true,
    connection: "address",
    minMemoryMb: 2048,
    installable: true,
    eula: "minecraft",
    steps: [
      "update_packages",
      "install_paper",
      "configure_minecraft",
      "start_service",
      "wait_ready",
    ],
  },
  minecraft_fabric: {
    label: "Minecraft Fabric",
    description: "Minecraft Java server with the Fabric mod loader",
    requiresVm: false,
    game: true,
    connection: "address",
    minMemoryMb: 2048,
    installable: true,
    eula: "minecraft",
    steps: [
      "update_packages",
      "install_fabric",
      "configure_minecraft",
      "start_service",
      "wait_ready",
    ],
  },
  minecraft_bedrock: {
    label: "Minecraft Bedrock",
    description: "Minecraft Bedrock server (console, phone, Windows players)",
    requiresVm: false,
    game: true,
    connection: "address",
    minMemoryMb: 2048,
    installable: false,
    eula: null,
    steps: [],
  },
  valheim: {
    label: "Valheim",
    description:
      "Valheim dedicated server; players join with a code, no address needed",
    requiresVm: false,
    game: true,
    connection: "join_code",
    minMemoryMb: 4096,
    installable: true,
    eula: null,
    steps: [
      "update_packages",
      "install_valheim",
      "configure_valheim",
      "start_valheim",
      "wait_valheim",
    ],
  },
};

/** Where the user accepts a recipe's license; shown next to the checkbox. */
export const EULAS: Record<"minecraft", { label: string; url: string }> = {
  minecraft: {
    label: "Minecraft End User License Agreement",
    url: "https://www.minecraft.net/en-us/eula",
  },
};

export const WARNING_CODES = [
  "needs_review",
  "upgraded_for_recipe",
  "console_not_supported",
] as const;
export type WarningCode = (typeof WARNING_CODES)[number];

export const NOT_OFFERED_REASONS = [
  "unsupported_use_case",
  "no_fitting_plan",
  "tier_locked",
] as const;
export type NotOfferedReason = (typeof NOT_OFFERED_REASONS)[number];

export const SUGGEST_TEXT_MAX = 500;
