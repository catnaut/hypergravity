import {
  HypergravityClient,
  type ControlSignal,
  type HypergravityClientOptions,
  type ToolSpec,
} from "./client.js";
import { resolveEnvLaunch, type HypergravityEnvOptions } from "./env.js";
import { runCachedCompaction } from "./pi-compaction.js";

export interface HypergravityPiExtensionOptions extends HypergravityClientOptions {
  readonly sandbox?: HypergravityEnvOptions;
  readonly maxWakeups?: number;
  readonly executionMode?: "sequential" | "parallel";
  readonly cacheCompaction?: boolean;
}

interface RuntimeConfig {
  env: "local" | "apple";
  binary?: string;
  args: string[];
  image: string;
  memoryMB: number;
  cpus: number;
  network: boolean;
  executionMode: "sequential" | "parallel";
  workspace: string;
}

interface PersistedSandboxConfig {
  env: "local" | "apple";
  image?: string;
  memoryMB?: number;
  cpus?: number;
  network?: boolean;
}

interface ExtensionState {
  client: HypergravityClient | null;
  systemPrompt: string;
  maxWakeups: number;
  pendingWakes: Record<string, unknown>[];
  wakeups: number;
}

const DEFAULT_APPLE_IMAGE = "docker.io/library/debian:bookworm-slim";
const SANDBOX_ENTRY_TYPE = "hypergravity-sandbox";

/**
 * Programmatically derives the minimal system prompt solely from the runtime's
 * active tool spec (composed by Go kernel plugins). Unplugging a plugin removes
 * it from both the tool schema and the system prompt automatically.
 */
export function composeSystemPrompt(tool: ToolSpec): string {
  const parts = [`You are a coding agent with a single \`${tool.name}\` tool.`];
  if (tool.description) parts.push(tool.description);
  return parts.join("\n\n");
}

function splitShellArgs(raw: string): string[] {
  return [...raw.matchAll(/"([^"]*)"|'([^']*)'|(\S+)/g)].map((m) => m[1] ?? m[2] ?? m[3] ?? "");
}

function shortImageName(image: string): string {
  return image.replace(/^docker\.io\/library\//, "");
}

function formatStatus(cfg: RuntimeConfig): string {
  if (cfg.env === "local") return "sandbox: local";
  const net = cfg.network ? "net" : "offline";
  return `sandbox: apple (${shortImageName(cfg.image)} · ${cfg.memoryMB}M · ${cfg.cpus}c · ${net})`;
}

function parsePositiveInt(raw: string | undefined, fallback: number, min: number): number {
  if (!raw || !raw.trim()) return fallback;
  const n = Number(raw);
  return Number.isInteger(n) && n >= min ? n : fallback;
}

function loadSessionSandbox(ctx: any): PersistedSandboxConfig | null {
  const entries = ctx?.sessionManager?.getBranch?.();
  if (!Array.isArray(entries)) return null;
  for (let i = entries.length - 1; i >= 0; i--) {
    const e = entries[i];
    if (e?.type === "custom" && e.customType === SANDBOX_ENTRY_TYPE && e.data && typeof e.data === "object") {
      const env = e.data.env;
      if (env === "local" || env === "apple") {
        return e.data as PersistedSandboxConfig;
      }
    }
  }
  return null;
}

function saveSessionSandbox(pi: any, cfg: RuntimeConfig): void {
  if (typeof pi.appendEntry !== "function") return;
  const data: PersistedSandboxConfig = {
    env: cfg.env,
    image: cfg.image,
    memoryMB: cfg.memoryMB,
    cpus: cfg.cpus,
    network: cfg.network,
  };
  pi.appendEntry(SANDBOX_ENTRY_TYPE, data);
}

function wireExtension(pi: any, state: ExtensionState, enableCompaction: boolean) {
  const consumeSignals = (signals?: readonly ControlSignal[]) => {
    if (!signals) return;
    for (const sig of signals) {
      if (sig.type === "wake" && sig.data) state.pendingWakes.push(sig.data);
      else if (sig.type === "clear_wake") state.pendingWakes.length = 0;
    }
  };

  const closeClient = async (ctx?: any) => {
    state.pendingWakes.length = 0;
    state.wakeups = 0;
    const prev = state.client;
    state.client = null;
    ctx?.ui?.setStatus?.("sandbox", undefined);
    if (prev) await prev.close();
  };

  const bindTool = (primaryTool: ToolSpec, executionMode: "sequential" | "parallel") => {
    state.systemPrompt = composeSystemPrompt(primaryTool);
    pi.registerTool({
      name: primaryTool.name,
      label: primaryTool.name,
      description: primaryTool.description || "Run a bash command.",
      parameters: primaryTool.inputSchema,
      executionMode,
      execute: async (_toolCallId: string, params: Record<string, unknown>, signal?: AbortSignal) => {
        if (!state.client) throw new Error("hypergravity runtime is not connected");
        const res = await state.client.callTool(primaryTool.name, params ?? {}, signal);
        consumeSignals(res.signals);
        return {
          content: res.content.map((b) => (b.type === "image" ? b : { type: "text", text: b.text ?? "" })),
          details: {},
          ...(res.isError ? { isError: true } : {}),
        };
      },
    });
  };

  pi.on("before_agent_start", () =>
    state.systemPrompt ? { systemPrompt: state.systemPrompt } : undefined,
  );

  pi.on("agent_settled", () => {
    state.pendingWakes.length = 0;
    state.wakeups = 0;
  });

  pi.on("agent_before_settle", async (ev: any, ctx: any) => {
    if (
      !state.client ||
      (ev?.outcome && ev.outcome !== "completed") ||
      state.pendingWakes.length === 0 ||
      state.wakeups >= state.maxWakeups
    ) {
      return undefined;
    }
    const wake = state.pendingWakes.shift()!;
    const res = await state.client.wait(wake, ctx?.signal);
    state.wakeups++;
    const note = typeof wake.note === "string" && wake.note ? ` (${wake.note})` : "";
    const prompt = `[hypergravity wakeup: ${res.reason}, waited=${res.waited_s.toFixed(1)}s${note}]`;
    return {
      entries: [
        ...(ev.entries ?? []),
        { type: "custom_message", customType: "hypergravity-wakeup", content: prompt, display: true },
      ],
      continue: true,
    };
  });

  pi.on("session_shutdown", async (_ev: any, ctx: any) => {
    await closeClient(ctx);
  });

  if (enableCompaction) {
    pi.on("session_before_compact", async (ev: any, ctx: any) =>
      runCachedCompaction(ev, ctx, state.systemPrompt || undefined),
    );
  }

  return { closeClient, bindTool };
}

/**
 * Programmatic factory for Hypergravity's Pi extension (used by tests and custom hosts).
 */
export async function createHypergravityPiExtension(opts: HypergravityPiExtensionOptions = {}) {
  const clientOpts: HypergravityClientOptions = opts.sandbox
    ? { ...opts, ...resolveEnvLaunch(opts.sandbox) }
    : opts;
  const client = new HypergravityClient(clientOpts);
  let primaryTool: ToolSpec | undefined;
  try {
    await client.initialize();
    primaryTool = (await client.listTools())[0];
    if (!primaryTool) {
      throw new Error("hypergravity daemon returned no tools from tools/list");
    }
  } catch (err) {
    await client.close();
    throw err;
  }

  const executionMode = opts.executionMode ?? "sequential";
  const enableCompaction = opts.cacheCompaction !== false;
  const state: ExtensionState = {
    client,
    systemPrompt: composeSystemPrompt(primaryTool),
    maxWakeups: opts.maxWakeups ?? 32,
    pendingWakes: [],
    wakeups: 0,
  };

  const factory = (pi: any) => {
    const { bindTool } = wireExtension(pi, state, enableCompaction);
    bindTool(primaryTool!, executionMode);
    pi.on("session_start", () => {
      pi.setActiveTools([primaryTool!.name]);
    });
  };

  return {
    extension: { name: "hypergravity", hidden: false, factory },
    factory,
    client,
    tool: primaryTool,
  };
}

/**
 * Standard Pi 1.10.0+ extension entrypoint (`pi install` / `pi -e`).
 * Binds sandbox configuration to the Pi session (surviving `/reload`, `/resume`, `/fork`),
 * programmatically composes the system prompt from active runtime plugins, and provides
 * the interactive `/sandbox` TUI command and footer status bar.
 */
export default function hypergravityPiExtension(pi: any): void {
  pi.registerFlag("sandbox", { description: "Execution environment: local | apple (default: HYPERGRAVITY_ENV or 'local')", type: "string" });
  pi.registerFlag("sandbox-image", { description: "OCI image for Apple sandbox (default: debian:bookworm-slim)", type: "string" });
  pi.registerFlag("sandbox-bin", { description: "Path to local runtime binary (default: HYPERGRAVITY_BIN or dist/bin/hyg)", type: "string" });
  pi.registerFlag("sandbox-args", { description: "Extra flags passed to the runtime daemon (use --sandbox-args='...')", type: "string" });
  pi.registerFlag("sandbox-max-wakeups", { description: "Maximum alarm wakeups per turn (default: 32)", type: "string" });
  pi.registerFlag("sandbox-parallel", { description: "Enable parallel bash execution mode", type: "boolean", default: false });

  let cfg: RuntimeConfig = {
    env: "local",
    args: [],
    image: DEFAULT_APPLE_IMAGE,
    memoryMB: 1024,
    cpus: 2,
    network: true,
    executionMode: "sequential",
    workspace: process.cwd(),
  };

  const state: ExtensionState = { client: null, systemPrompt: "", maxWakeups: 32, pendingWakes: [], wakeups: 0 };
  const { closeClient, bindTool } = wireExtension(pi, state, true);

  const connect = async (ctx?: any) => {
    await closeClient(ctx);

    const clientOpts: HypergravityClientOptions =
      cfg.env === "apple"
        ? resolveEnvLaunch({
            type: "apple",
            workspace: cfg.workspace,
            image: cfg.image,
            memoryMB: cfg.memoryMB,
            cpus: cfg.cpus,
            network: cfg.network,
            args: cfg.args,
          })
        : resolveEnvLaunch({ type: "local", binary: cfg.binary, args: cfg.args });

    const nextClient = new HypergravityClient(clientOpts);
    try {
      await nextClient.initialize();
      const primaryTool = (await nextClient.listTools())[0];
      if (!primaryTool) {
        throw new Error("hypergravity daemon returned no tools from tools/list");
      }
      state.client = nextClient;
      bindTool(primaryTool, cfg.executionMode);
      pi.setActiveTools([primaryTool.name]);
      ctx?.ui?.setStatus?.("sandbox", formatStatus(cfg));
    } catch (err) {
      await nextClient.close();
      throw err;
    }
  };

  const applyUpdate = async (ctx: any, patch: Partial<RuntimeConfig>) => {
    const prev = { ...cfg };
    cfg = { ...cfg, ...patch };
    try {
      await connect(ctx);
      saveSessionSandbox(pi, cfg);
      ctx?.ui?.notify?.(`Sandbox ready — ${formatStatus(cfg)}`, "info");
    } catch (err) {
      cfg = prev;
      try {
        await connect(ctx);
      } catch {
        // Surface the requested switch error below.
      }
      const msg = err instanceof Error ? err.message : String(err);
      ctx?.ui?.notify?.(`Sandbox switch failed: ${msg}`, "error");
    }
  };

  pi.on("session_start", async (ev: any, ctx: any) => {
    const flagEnv = pi.getFlag("sandbox") as string | undefined;
    const rawWake = pi.getFlag("sandbox-max-wakeups") as string | undefined;
    if (rawWake !== undefined && rawWake.trim() !== "") {
      const parsed = Number(rawWake);
      if (!Number.isInteger(parsed) || parsed < 0) {
        throw new Error(`invalid --sandbox-max-wakeups value: ${rawWake}`);
      }
      state.maxWakeups = parsed;
    } else {
      state.maxWakeups = 32;
    }

    const reason = ev?.reason as string | undefined;
    const saved = reason === "new" ? null : loadSessionSandbox(ctx);
    const preferSaved = Boolean(saved) && (reason === "reload" || reason === "resume" || reason === "fork" || !flagEnv);
    const chosenEnv = (
      preferSaved ? saved!.env : (flagEnv || process.env.HYPERGRAVITY_ENV || "local")
    ).trim();
    if (chosenEnv !== "local" && chosenEnv !== "apple") {
      throw new Error(`unsupported --sandbox value: ${chosenEnv} (expected "local" or "apple")`);
    }

    const flagArgs = pi.getFlag("sandbox-args") as string | undefined;
    const flagImage = pi.getFlag("sandbox-image") as string | undefined;
    cfg = {
      env: chosenEnv,
      binary: (pi.getFlag("sandbox-bin") as string | undefined) || process.env.HYPERGRAVITY_BIN,
      args: splitShellArgs(flagArgs !== undefined ? flagArgs : (process.env.HYPERGRAVITY_ARGS ?? "")),
      image:
        (preferSaved ? saved?.image : undefined) || flagImage || process.env.HYPERGRAVITY_IMAGE || DEFAULT_APPLE_IMAGE,
      memoryMB:
        (preferSaved && typeof saved?.memoryMB === "number" && saved.memoryMB >= 128 ? saved.memoryMB : undefined) ??
        parsePositiveInt(process.env.HYPERGRAVITY_MEMORY, 1024, 128),
      cpus:
        (preferSaved && typeof saved?.cpus === "number" && saved.cpus >= 1 ? saved.cpus : undefined) ??
        parsePositiveInt(process.env.HYPERGRAVITY_CPUS, 2, 1),
      network:
        preferSaved && typeof saved?.network === "boolean"
          ? saved.network
          : process.env.HYPERGRAVITY_NO_NET !== "1",
      executionMode: pi.getFlag("sandbox-parallel") === true ? "parallel" : "sequential",
      workspace: typeof ctx?.cwd === "string" && ctx.cwd ? ctx.cwd : process.cwd(),
    };

    await connect(ctx);
    if (!preferSaved) {
      saveSessionSandbox(pi, cfg);
    }
  });

  if (typeof pi.registerCommand === "function") {
    pi.registerCommand("sandbox", {
      description: "Configure execution sandbox (local / Apple Debian microVM, memory, CPU, network, restart)",
      getArgumentCompletions: (prefix: string) =>
        ["local", "apple", "offline", "restart", "status"]
          .filter((s) => s.startsWith(prefix))
          .map((value) => ({ value, label: value })),
      handler: async (rawArgs: string, ctx: any) => {
        const sub = rawArgs.trim();
        if (sub === "status") {
          ctx?.ui?.notify?.(formatStatus(cfg), "info");
          return;
        }
        if (sub === "local") {
          await applyUpdate(ctx, { env: "local" });
          return;
        }
        if (sub === "apple") {
          await applyUpdate(ctx, { env: "apple", network: true });
          return;
        }
        if (sub === "offline") {
          await applyUpdate(ctx, { env: "apple", network: false });
          return;
        }
        if (sub === "restart") {
          await applyUpdate(ctx, {});
          return;
        }
        if (!ctx?.ui?.select) {
          ctx?.ui?.notify?.(`Usage: /sandbox [local | apple | offline | restart | status] (${formatStatus(cfg)})`, "info");
          return;
        }

        const items: { label: string; run: () => Promise<void> }[] = [
          cfg.env === "apple"
            ? { label: "Switch to Local shell (destroy microVM & reclaim RAM)", run: () => applyUpdate(ctx, { env: "local" }) }
            : { label: `Switch to Apple microVM (${shortImageName(cfg.image)} · ${cfg.memoryMB}M · ${cfg.cpus}c)`, run: () => applyUpdate(ctx, { env: "apple" }) },
        ];

        if (cfg.env === "apple") {
          items.push(
            {
              label: `Network: ${cfg.network ? "Online -> switch to Offline (--no-net)" : "Offline -> switch to Online (vmnet)"}`,
              run: () => applyUpdate(ctx, { network: !cfg.network }),
            },
            {
              label: `Memory: ${cfg.memoryMB} MiB (change...)`,
              run: async () => {
                const choice = await ctx.ui.select("Apple microVM Memory", ["512 MiB", "1024 MiB", "2048 MiB", "4096 MiB"]);
                if (!choice) return;
                const mb = Number(choice.split(" ")[0]);
                if (Number.isInteger(mb) && mb >= 128) await applyUpdate(ctx, { memoryMB: mb });
              },
            },
            {
              label: `vCPUs: ${cfg.cpus} (change...)`,
              run: async () => {
                const choice = await ctx.ui.select("Apple microVM vCPUs", ["1", "2", "4", "8"]);
                if (!choice) return;
                const n = Number(choice);
                if (Number.isInteger(n) && n >= 1) await applyUpdate(ctx, { cpus: n });
              },
            },
            {
              label: `Image: ${shortImageName(cfg.image)} (change...)`,
              run: async () => {
                const next = await ctx.ui.input("OCI Image (must include bash)", cfg.image);
                if (next && next.trim()) await applyUpdate(ctx, { image: next.trim() });
              },
            },
          );
        }

        items.push({
          label: cfg.env === "apple" ? "Restart Apple microVM (reclaim RAM & reset rootfs)" : "Restart local runtime",
          run: () => applyUpdate(ctx, {}),
        });

        const picked = await ctx.ui.select(`Sandbox (${formatStatus(cfg)})`, items.map((i) => i.label));
        const selected = items.find((i) => i.label === picked);
        if (selected) await selected.run();
      },
    });
  }
}
