import {
  HypergravityClient,
  type ControlSignal,
  type HypergravityClientOptions,
  type ToolSpec,
} from "./client.js";
import {
  defaultUserConfigPath,
  loadUserConfig,
  saveUserConfig,
  type SandboxEnvKind,
  type SandboxFsType,
  type SandboxSharingMode,
} from "./config.js";
import {
  buildAppleEnvNote,
  listAppleSharedSandboxes,
  reclaimAppleSharedSandbox,
  resolveEnvLaunch,
  resolveLocalBinary,
  stopAppleSharedSandbox,
  type HypergravityEnvOptions,
} from "./env.js";
import { runCachedCompaction } from "./pi-compaction.js";

export interface HypergravityPiExtensionOptions extends HypergravityClientOptions {
  readonly sandbox?: HypergravityEnvOptions;
  readonly maxWakeups?: number;
  readonly executionMode?: "sequential" | "parallel";
  readonly cacheCompaction?: boolean;
}

interface RuntimeConfig {
  env: SandboxEnvKind;
  mode: SandboxSharingMode;
  sharedName: string;
  binary?: string;
  args: string[];
  image: string;
  fs: SandboxFsType;
  hostMount: boolean;
  memoryMB: number;
  diskGB: number;
  cpus: number;
  network: boolean;
  balloon: boolean;
  idleReclaimS: number;
  executionMode: "sequential" | "parallel";
  hostDir: string;
}

interface PersistedSandboxConfig {
  env: SandboxEnvKind;
  mode?: SandboxSharingMode;
  sharedName?: string;
  image?: string;
  fs?: SandboxFsType;
  hostMount?: boolean;
  memoryMB?: number;
  diskGB?: number;
  cpus?: number;
  network?: boolean;
  balloon?: boolean;
  idleReclaimS?: number;
}

interface ExtensionState {
  client: HypergravityClient | null;
  connecting: Promise<HypergravityClient> | null;
  systemPrompt: string;
  maxWakeups: number;
  pendingWakes: Record<string, unknown>[];
  wakeups: number;
}

const DEFAULT_APPLE_IMAGE = "docker.io/library/debian:bookworm-slim";
const SANDBOX_ENTRY_TYPE = "hypergravity-sandbox";

const FALLBACK_BASH_SPEC: ToolSpec = {
  name: "bash",
  description: "Run a bash command.",
  inputSchema: {
    type: "object",
    properties: { command: { type: "string", description: "Shell command to execute" } },
    required: ["command"],
  },
};

function splitShellArgs(raw: string): string[] {
  return [...raw.matchAll(/"([^"]*)"|'([^']*)'|(\S+)/g)].map((m) => m[1] ?? m[2] ?? m[3] ?? "");
}

function shortImageName(image: string): string {
  return image.replace(/^docker\.io\/library\//, "");
}

function formatStatus(cfg: RuntimeConfig, lifecycle: "idle" | "starting" | "running"): string {
  if (cfg.env === "local") return lifecycle === "idle" ? "sandbox: local · idle" : "sandbox: local";
  const net = cfg.network ? "net" : "offline";
  const tag = cfg.mode === "shared" ? `shared:${cfg.sharedName}` : "new";
  const host = cfg.hostMount ? " · /host" : "";
  const balloon = cfg.balloon ? " · balloon" : "";
  return `sandbox: apple [${tag}] · ${lifecycle} (${shortImageName(cfg.image)} · ${cfg.fs} · ${cfg.memoryMB}M · ${cfg.cpus}c · ${net}${host}${balloon})`;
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
    mode: cfg.mode,
    sharedName: cfg.sharedName,
    image: cfg.image,
    fs: cfg.fs,
    hostMount: cfg.hostMount,
    memoryMB: cfg.memoryMB,
    diskGB: cfg.diskGB,
    cpus: cfg.cpus,
    network: cfg.network,
    balloon: cfg.balloon,
    idleReclaimS: cfg.idleReclaimS,
  };
  pi.appendEntry(SANDBOX_ENTRY_TYPE, data);
}

function buildProbeArgs(cfg: RuntimeConfig): string[] {
  if (cfg.env !== "apple") return [...cfg.args];
  const note = buildAppleEnvNote({ fs: cfg.fs, hostMountPath: cfg.hostMount ? "/host" : false });
  return ["--env-note", note, ...cfg.args];
}

/**
 * Probes the local Go runtime (~8ms, zero microVM booted) to fetch the exact upstream
 * ToolSpec and MCP `initialize.instructions` for the active plugin flags (`--sandbox-args`).
 */
async function probeUpstreamSpec(
  binary: string | undefined,
  args: readonly string[],
): Promise<{ tool: ToolSpec; instructions: string } | null> {
  const localBin = resolveLocalBinary(binary);
  if (!localBin) return null;
  const probeClient = new HypergravityClient({ binary: localBin, args });
  try {
    await probeClient.initialize();
    const tool = (await probeClient.listTools())[0];
    if (!tool) return null;
    return { tool, instructions: probeClient.instructions ?? "" };
  } catch {
    return null;
  } finally {
    await probeClient.close();
  }
}

function wireExtension(
  pi: any,
  state: ExtensionState,
  enableCompaction: boolean,
  ensureClient: () => Promise<HypergravityClient>,
) {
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
    const inflight = state.connecting;
    state.connecting = null;
    const prev = state.client;
    state.client = null;
    ctx?.ui?.setStatus?.("sandbox", undefined);
    if (prev) await prev.close();
    if (inflight) {
      try {
        const c = await inflight;
        if (c !== prev) await c.close();
      } catch {
        // Ignore startup error of abandoned connection.
      }
    }
  };

  const bindTool = (primaryTool: ToolSpec, executionMode: "sequential" | "parallel") => {
    pi.registerTool({
      name: primaryTool.name,
      label: primaryTool.name,
      description: primaryTool.description || "Run a bash command.",
      parameters: primaryTool.inputSchema,
      executionMode,
      execute: async (_toolCallId: string, params: Record<string, unknown>, signal?: AbortSignal) => {
        const client = await ensureClient();
        const res = await client.callTool(primaryTool.name, params ?? {}, signal);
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
    connecting: null,
    systemPrompt: client.instructions ?? "",
    maxWakeups: opts.maxWakeups ?? 32,
    pendingWakes: [],
    wakeups: 0,
  };

  const factory = (pi: any) => {
    const { bindTool } = wireExtension(pi, state, enableCompaction, async () => {
      if (!state.client) throw new Error("hypergravity runtime is not connected");
      return state.client;
    });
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
 * - Lazy sandbox creation: 0 microVMs booted until `bash` is actually called.
 * - Persistent user defaults (`~/.config/hypergravity/config.json`) + session binding across `/reload` & `/resume`.
 * - Ephemeral per-session or shared named Apple Debian microVMs via interactive `/sandbox` TUI command.
 */
export default function hypergravityPiExtension(pi: any): void {
  pi.registerFlag("sandbox", { description: "Execution environment: local | apple (default: config or 'local')", type: "string" });
  pi.registerFlag("sandbox-share", { description: "Attach/share a named Apple sandbox (e.g. --sandbox-share dev)", type: "string" });
  pi.registerFlag("sandbox-image", { description: "OCI image for Apple sandbox (default: debian:bookworm-slim)", type: "string" });
  pi.registerFlag("sandbox-bin", { description: "Path to local runtime binary (default: HYPERGRAVITY_BIN or dist/bin/hyg)", type: "string" });
  pi.registerFlag("sandbox-args", { description: "Extra flags passed to the runtime daemon (use --sandbox-args='...')", type: "string" });
  pi.registerFlag("sandbox-max-wakeups", { description: "Maximum alarm wakeups per turn (default: 32)", type: "string" });
  pi.registerFlag("sandbox-parallel", { description: "Enable parallel bash execution mode", type: "boolean", default: false });
  pi.registerFlag("sandbox-fs", { description: "Apple sandbox root filesystem: xfs | ext4 (default: xfs)", type: "string" });
  pi.registerFlag("sandbox-disk", { description: "Apple sandbox sparse disk cap in GiB (default: 64; XFS: 16|64|256)", type: "string" });
  pi.registerFlag("sandbox-no-host", { description: "Do not mount host directory at /host inside Apple sandbox", type: "boolean", default: false });
  pi.registerFlag("sandbox-no-balloon", { description: "Beta: disable live virtio-balloon idle memory reclamation", type: "boolean", default: false });

  let cfg: RuntimeConfig = {
    env: "local",
    mode: "ephemeral",
    sharedName: "default",
    args: [],
    image: DEFAULT_APPLE_IMAGE,
    fs: "xfs",
    hostMount: true,
    memoryMB: 1024,
    diskGB: 64,
    cpus: 2,
    network: true,
    balloon: true,
    idleReclaimS: 20,
    executionMode: "sequential",
    hostDir: process.cwd(),
  };
  let lastCtx: any = null;
  let primaryToolSpec: ToolSpec = FALLBACK_BASH_SPEC;

  const state: ExtensionState = {
    client: null,
    connecting: null,
    systemPrompt: "",
    maxWakeups: 32,
    pendingWakes: [],
    wakeups: 0,
  };

  const setStatus = (lifecycle: "idle" | "starting" | "running", ctx?: any) => {
    (ctx ?? lastCtx)?.ui?.setStatus?.("sandbox", formatStatus(cfg, lifecycle));
  };

  const buildClientOptions = (): HypergravityClientOptions =>
    cfg.env === "apple"
      ? resolveEnvLaunch({
          type: "apple",
          mode: cfg.mode,
          sharedName: cfg.sharedName,
          hostDir: cfg.hostMount ? cfg.hostDir : false,
          image: cfg.image,
          fs: cfg.fs,
          memoryMB: cfg.memoryMB,
          diskGB: cfg.diskGB,
          cpus: cfg.cpus,
          network: cfg.network,
          balloon: cfg.balloon,
          idleReclaimS: cfg.idleReclaimS,
          args: cfg.args,
        })
      : resolveEnvLaunch({ type: "local", binary: cfg.binary, args: cfg.args });

  const ensureClient = async (): Promise<HypergravityClient> => {
    if (state.client) return state.client;
    if (state.connecting) return state.connecting;

    let p!: Promise<HypergravityClient>;
    p = (async () => {
      setStatus("starting");
      const nextClient = new HypergravityClient(buildClientOptions());
      try {
        await nextClient.initialize();
        const liveTool = (await nextClient.listTools())[0];
        if (!liveTool) {
          throw new Error("hypergravity daemon returned no tools from tools/list");
        }
        if (state.connecting !== p) {
          await nextClient.close();
          throw new Error("sandbox connection cancelled");
        }
        primaryToolSpec = liveTool;
        if (nextClient.instructions) state.systemPrompt = nextClient.instructions;
        state.client = nextClient;
        setStatus("running");
        return nextClient;
      } catch (err) {
        await nextClient.close();
        if (state.connecting === p) setStatus("idle");
        throw err;
      } finally {
        if (state.connecting === p) state.connecting = null;
      }
    })();

    state.connecting = p;
    return p;
  };

  const { closeClient, bindTool } = wireExtension(pi, state, true, ensureClient);

  const applyConfig = async (ctx: any, patch: Partial<RuntimeConfig>, opts: { eager?: boolean } = {}) => {
    lastCtx = ctx ?? lastCtx;
    await closeClient(ctx);
    cfg = { ...cfg, ...patch };
    saveSessionSandbox(pi, cfg);
    const probed = await probeUpstreamSpec(cfg.binary, buildProbeArgs(cfg));
    if (probed) {
      primaryToolSpec = probed.tool;
      state.systemPrompt = probed.instructions;
    }
    setStatus("idle", ctx);
    if (opts.eager) {
      await ensureClient();
    }
    ctx?.ui?.notify?.(`Sandbox configured — ${formatStatus(cfg, state.client ? "running" : "idle")}`, "info");
  };

  pi.on("session_start", async (ev: any, ctx: any) => {
    lastCtx = ctx;
    await closeClient(ctx);

    const userDefaults = loadUserConfig();
    const flagEnv = pi.getFlag("sandbox") as string | undefined;
    const flagShare = pi.getFlag("sandbox-share") as string | undefined;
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
    const hasCliEnv = Boolean(flagEnv || flagShare);
    const preferSaved = Boolean(saved) && (reason === "reload" || reason === "resume" || reason === "fork" || !hasCliEnv);

    const chosenEnv = (
      preferSaved
        ? saved!.env
        : (flagEnv || (flagShare ? "apple" : undefined) || process.env.HYPERGRAVITY_ENV || userDefaults.env || "local")
    ).trim();
    if (chosenEnv !== "local" && chosenEnv !== "apple") {
      throw new Error(`unsupported --sandbox value: ${chosenEnv} (expected "local" or "apple")`);
    }

    const chosenMode: SandboxSharingMode = preferSaved
      ? (saved?.mode ?? "ephemeral")
      : (flagShare ? "shared" : (userDefaults.mode ?? "ephemeral"));
    const chosenSharedName =
      (preferSaved ? saved?.sharedName : undefined) || flagShare || userDefaults.sharedName || "default";

    const flagArgs = pi.getFlag("sandbox-args") as string | undefined;
    const flagImage = pi.getFlag("sandbox-image") as string | undefined;
    const flagFs = (pi.getFlag("sandbox-fs") as string | undefined)?.trim().toLowerCase();
    const chosenFs: SandboxFsType =
      (preferSaved && (saved?.fs === "xfs" || saved?.fs === "ext4") ? saved.fs : undefined) ??
      (flagFs === "xfs" || flagFs === "ext4" ? flagFs : undefined) ??
      (process.env.HYPERGRAVITY_FS === "ext4" ? "ext4" : process.env.HYPERGRAVITY_FS === "xfs" ? "xfs" : undefined) ??
      userDefaults.fs ??
      "xfs";
    const chosenHostMount =
      preferSaved && typeof saved?.hostMount === "boolean"
        ? saved.hostMount
        : pi.getFlag("sandbox-no-host") === true
          ? false
          : process.env.HYPERGRAVITY_NO_HOST === "1"
            ? false
            : (userDefaults.hostMount ?? true);

    cfg = {
      env: chosenEnv,
      mode: chosenMode,
      sharedName: chosenSharedName,
      binary: (pi.getFlag("sandbox-bin") as string | undefined) || process.env.HYPERGRAVITY_BIN,
      args: splitShellArgs(flagArgs !== undefined ? flagArgs : (process.env.HYPERGRAVITY_ARGS ?? "")),
      image:
        (preferSaved ? saved?.image : undefined) ||
        flagImage ||
        process.env.HYPERGRAVITY_IMAGE ||
        userDefaults.image ||
        DEFAULT_APPLE_IMAGE,
      fs: chosenFs,
      hostMount: chosenHostMount,
      memoryMB:
        (preferSaved && typeof saved?.memoryMB === "number" && saved.memoryMB >= 128 ? saved.memoryMB : undefined) ??
        parsePositiveInt(process.env.HYPERGRAVITY_MEMORY, userDefaults.memoryMB ?? 1024, 128),
      diskGB:
        (preferSaved && typeof saved?.diskGB === "number" && saved.diskGB >= 4 ? saved.diskGB : undefined) ??
        parsePositiveInt(
          (pi.getFlag("sandbox-disk") as string | undefined) || process.env.HYPERGRAVITY_DISK_GB,
          userDefaults.diskGB ?? 64,
          4,
        ),
      cpus:
        (preferSaved && typeof saved?.cpus === "number" && saved.cpus >= 1 ? saved.cpus : undefined) ??
        parsePositiveInt(process.env.HYPERGRAVITY_CPUS, userDefaults.cpus ?? 2, 1),
      network:
        preferSaved && typeof saved?.network === "boolean"
          ? saved.network
          : process.env.HYPERGRAVITY_NO_NET === "1"
            ? false
            : (userDefaults.network ?? true),
      balloon:
        preferSaved && typeof saved?.balloon === "boolean"
          ? saved.balloon
          : pi.getFlag("sandbox-no-balloon") === true
            ? false
            : process.env.HYPERGRAVITY_BALLOON === "0"
              ? false
              : process.env.HYPERGRAVITY_BALLOON === "1"
                ? true
                : (userDefaults.balloon ?? true),
      idleReclaimS:
        (preferSaved && typeof saved?.idleReclaimS === "number" && saved.idleReclaimS >= 1 ? saved.idleReclaimS : undefined) ??
        parsePositiveInt(process.env.HYPERGRAVITY_IDLE_RECLAIM_S, userDefaults.idleReclaimS ?? 20, 1),
      executionMode: pi.getFlag("sandbox-parallel") === true ? "parallel" : "sequential",
      hostDir: typeof ctx?.cwd === "string" && ctx.cwd ? ctx.cwd : process.cwd(),
    };

    // Lazy creation: fetch upstream tool schema & instructions (~8ms) without booting any microVM!
    const probed = await probeUpstreamSpec(cfg.binary, buildProbeArgs(cfg));
    if (probed) {
      primaryToolSpec = probed.tool;
      state.systemPrompt = probed.instructions;
    } else if (cfg.env === "local") {
      // Fallback: if local binary isn't discoverable for probe, eager connect surfaces the exact error.
      await ensureClient();
    }

    bindTool(primaryToolSpec, cfg.executionMode);
    pi.setActiveTools([primaryToolSpec.name]);
    setStatus(state.client ? "running" : "idle", ctx);

    if (!preferSaved) {
      saveSessionSandbox(pi, cfg);
    }
  });

  if (typeof pi.registerCommand === "function") {
    pi.registerCommand("sandbox", {
      description: "Manage execution sandbox (lazy Apple Debian microVM, shared/new, defaults, stop & reclaim RAM)",
      getArgumentCompletions: (prefix: string) =>
        ["apple", "share", "local", "offline", "host", "fs", "balloon", "reclaim", "stop", "ls", "default", "status"]
          .filter((s) => s.startsWith(prefix))
          .map((value) => ({ value, label: value })),
      handler: async (rawArgs: string, ctx: any) => {
        lastCtx = ctx;
        const parts = rawArgs.trim().split(/\s+/).filter(Boolean);
        const sub = parts[0] ?? "";
        const arg = parts[1];

        if (sub === "status") {
          ctx?.ui?.notify?.(formatStatus(cfg, state.client ? "running" : "idle"), "info");
          return;
        }
        if (sub === "local") {
          await applyConfig(ctx, { env: "local" });
          return;
        }
        if (sub === "apple") {
          await applyConfig(ctx, { env: "apple", mode: "ephemeral", network: true });
          return;
        }
        if (sub === "offline") {
          await applyConfig(ctx, { env: "apple", network: false });
          return;
        }
        if (sub === "share") {
          const name = arg || cfg.sharedName || "default";
          await applyConfig(ctx, { env: "apple", mode: "shared", sharedName: name });
          return;
        }
        if (sub === "host") {
          const next = arg === "on" ? true : arg === "off" ? false : !cfg.hostMount;
          await applyConfig(ctx, { hostMount: next });
          return;
        }
        if (sub === "fs") {
          const next: SandboxFsType = arg === "ext4" ? "ext4" : arg === "xfs" ? "xfs" : cfg.fs === "xfs" ? "ext4" : "xfs";
          await applyConfig(ctx, { fs: next });
          return;
        }
        if (sub === "balloon") {
          const next = arg === "on" ? true : arg === "off" ? false : !cfg.balloon;
          await applyConfig(ctx, { balloon: next });
          return;
        }
        if (sub === "reclaim") {
          const target = arg || (cfg.env === "apple" && cfg.mode === "shared" ? cfg.sharedName : undefined);
          if (!target) {
            ctx?.ui?.notify?.("Usage: /sandbox reclaim <shared-name> (ephemeral VMs auto-reclaim when idle)", "info");
            return;
          }
          const msg = await reclaimAppleSharedSandbox(target);
          ctx?.ui?.notify?.(msg || `Triggered virtio-balloon memory reclaim on '${target}'`, "info");
          return;
        }
        if (sub === "stop") {
          await closeClient(ctx);
          if (arg) {
            await stopAppleSharedSandbox(arg);
            ctx?.ui?.notify?.(`Stopped shared sandbox '${arg}' (RAM reclaimed)`, "info");
          } else if (cfg.env === "apple" && cfg.mode === "shared") {
            try {
              await stopAppleSharedSandbox(cfg.sharedName);
            } catch {
              // Already stopped.
            }
            ctx?.ui?.notify?.(`Stopped shared sandbox '${cfg.sharedName}' (RAM reclaimed)`, "info");
          } else {
            ctx?.ui?.notify?.("Sandbox stopped (RAM reclaimed; will boot lazily on next bash call)", "info");
          }
          setStatus("idle", ctx);
          return;
        }
        if (sub === "ls") {
          const live = await listAppleSharedSandboxes();
          if (live.length === 0) {
            ctx?.ui?.notify?.("No running shared Apple sandboxes.", "info");
          } else {
            const lines = live.map(
              (s) => `${s.name} (pid=${s.pid}, ${shortImageName(s.image)}, ${s.memoryMB}M, ${s.cpus}c, ${s.network ? "net" : "offline"})`,
            );
            ctx?.ui?.notify?.(`Shared sandboxes:\n${lines.join("\n")}`, "info");
          }
          return;
        }
        if (sub === "default") {
          saveUserConfig({
            env: cfg.env,
            mode: cfg.mode,
            sharedName: cfg.sharedName,
            image: cfg.image,
            fs: cfg.fs,
            hostMount: cfg.hostMount,
            memoryMB: cfg.memoryMB,
            diskGB: cfg.diskGB,
            cpus: cfg.cpus,
            network: cfg.network,
            balloon: cfg.balloon,
            idleReclaimS: cfg.idleReclaimS,
          });
          ctx?.ui?.notify?.(`Saved default sandbox config to ${defaultUserConfigPath()}`, "info");
          return;
        }
        if (!ctx?.ui?.select) {
          ctx?.ui?.notify?.(
            `Usage: /sandbox [apple | share <name> | local | offline | host [on|off] | fs [xfs|ext4] | balloon | reclaim <name> | stop [name] | ls | default | status]`,
            "info",
          );
          return;
        }

        const liveShared = await listAppleSharedSandboxes();
        const items: { label: string; run: () => Promise<void> }[] = [
          {
            label: `Apple microVM — New per session (lazy · ${shortImageName(cfg.image)} · ${cfg.memoryMB}M · ${cfg.cpus}c)`,
            run: () => applyConfig(ctx, { env: "apple", mode: "ephemeral" }),
          },
          {
            label: `Apple microVM — Attach / create shared sandbox (${liveShared.length} running)...`,
            run: async () => {
              const choices = [
                ...liveShared.map(
                  (s) => `Attach: ${s.name} (${shortImageName(s.image)} · ${s.memoryMB}M · ${s.cpus}c · ${s.network ? "net" : "offline"})`,
                ),
                "+ Create / attach named shared sandbox...",
              ];
              const picked = await ctx.ui.select("Shared Apple Sandboxes", choices);
              if (!picked) return;
              if (picked.startsWith("Attach: ")) {
                const name = picked.slice("Attach: ".length).split(" ")[0]!;
                await applyConfig(ctx, { env: "apple", mode: "shared", sharedName: name });
              } else {
                const name = await ctx.ui.input("Shared sandbox name (e.g. dev)", cfg.sharedName || "default");
                if (name && name.trim()) {
                  await applyConfig(ctx, { env: "apple", mode: "shared", sharedName: name.trim() });
                }
              }
            },
          },
          {
            label: "Local host shell (no VM)",
            run: () => applyConfig(ctx, { env: "local" }),
          },
        ];

        if (cfg.env === "apple") {
          items.push(
            {
              label: `Network: ${cfg.network ? "Online -> Offline (--no-net)" : "Offline -> Online (vmnet)"}`,
              run: () => applyConfig(ctx, { network: !cfg.network }),
            },
            {
              label: `Host mount (/host): ${cfg.hostMount ? "Mounted -> Disabled (air-gapped)" : "Disabled -> Mounted at /host"}`,
              run: () => applyConfig(ctx, { hostMount: !cfg.hostMount }),
            },
            {
              label: `Filesystem: ${cfg.fs === "xfs" ? "XFS (CoW reflink) -> ext4" : "ext4 -> XFS (CoW reflink)"}`,
              run: () => applyConfig(ctx, { fs: cfg.fs === "xfs" ? "ext4" : "xfs" }),
            },
            {
              label: `Memory balloon (beta): ${cfg.balloon ? `On (idle ${cfg.idleReclaimS}s) -> Off` : "Off -> On (auto-reclaim)"}`,
              run: () => applyConfig(ctx, { balloon: !cfg.balloon }),
            },
            {
              label: `Memory: ${cfg.memoryMB} MiB (change...)`,
              run: async () => {
                const choice = await ctx.ui.select("Apple microVM Memory", ["512 MiB", "1024 MiB", "2048 MiB", "4096 MiB"]);
                if (!choice) return;
                const mb = Number(choice.split(" ")[0]);
                if (Number.isInteger(mb) && mb >= 128) await applyConfig(ctx, { memoryMB: mb });
              },
            },
            {
              label: `Disk cap: ${cfg.diskGB} GiB sparse (change...)`,
              run: async () => {
                const choice = await ctx.ui.select("Apple microVM Sparse Disk Cap", ["16 GiB", "64 GiB", "256 GiB"]);
                if (!choice) return;
                const gb = Number(choice.split(" ")[0]);
                if (Number.isInteger(gb) && gb >= 4) await applyConfig(ctx, { diskGB: gb });
              },
            },
            {
              label: `vCPUs: ${cfg.cpus} (change...)`,
              run: async () => {
                const choice = await ctx.ui.select("Apple microVM vCPUs", ["1", "2", "4", "8"]);
                if (!choice) return;
                const n = Number(choice);
                if (Number.isInteger(n) && n >= 1) await applyConfig(ctx, { cpus: n });
              },
            },
            {
              label: `Image: ${shortImageName(cfg.image)} (change...)`,
              run: async () => {
                const next = await ctx.ui.input("OCI Image (must include bash)", cfg.image);
                if (next && next.trim()) await applyConfig(ctx, { image: next.trim() });
              },
            },
          );
        }

        if (cfg.env === "apple" && cfg.mode === "shared" && liveShared.some((s) => s.name === cfg.sharedName)) {
          items.push({
            label: `Reclaim unused RAM now ('${cfg.sharedName}' via virtio-balloon)`,
            run: async () => {
              const msg = await reclaimAppleSharedSandbox(cfg.sharedName);
              ctx?.ui?.notify?.(msg || `Triggered balloon reclaim on '${cfg.sharedName}'`, "info");
            },
          });
        }

        if (state.client || liveShared.length > 0) {
          items.push({
            label: "Stop sandbox & reclaim RAM...",
            run: async () => {
              const stopChoices: { label: string; run: () => Promise<void> }[] = [];
              if (state.client) {
                stopChoices.push({
                  label: `Stop current session connection (${formatStatus(cfg, "running")})`,
                  run: async () => {
                    await closeClient(ctx);
                    setStatus("idle", ctx);
                    ctx?.ui?.notify?.("Session sandbox disconnected (RAM reclaimed if ephemeral)", "info");
                  },
                });
              }
              for (const s of liveShared) {
                stopChoices.push({
                  label: `Destroy shared microVM '${s.name}' (pid=${s.pid}, ${s.memoryMB}M)`,
                  run: async () => {
                    if (cfg.env === "apple" && cfg.mode === "shared" && cfg.sharedName === s.name) {
                      await closeClient(ctx);
                      setStatus("idle", ctx);
                    }
                    await stopAppleSharedSandbox(s.name);
                    ctx?.ui?.notify?.(`Destroyed shared microVM '${s.name}' (100% RAM reclaimed)`, "info");
                  },
                });
              }
              if (stopChoices.length === 1) {
                await stopChoices[0]!.run();
                return;
              }
              const pick = await ctx.ui.select("Stop & Reclaim Memory", stopChoices.map((c) => c.label));
              const found = stopChoices.find((c) => c.label === pick);
              if (found) await found.run();
            },
          });
        }

        items.push({
          label: `Save as default (${defaultUserConfigPath()})`,
          run: async () => {
            saveUserConfig({
              env: cfg.env,
              mode: cfg.mode,
              sharedName: cfg.sharedName,
              image: cfg.image,
              fs: cfg.fs,
              hostMount: cfg.hostMount,
              memoryMB: cfg.memoryMB,
              diskGB: cfg.diskGB,
              cpus: cfg.cpus,
              network: cfg.network,
              balloon: cfg.balloon,
              idleReclaimS: cfg.idleReclaimS,
            });
            ctx?.ui?.notify?.(`Saved default sandbox config to ${defaultUserConfigPath()}`, "info");
          },
        });

        const picked = await ctx.ui.select(
          `Sandbox (${formatStatus(cfg, state.client ? "running" : "idle")})`,
          items.map((i) => i.label),
        );
        const selected = items.find((i) => i.label === picked);
        if (selected) await selected.run();
      },
    });
  }
}
