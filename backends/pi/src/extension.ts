import {
  HypergravityClient,
  type ControlSignal,
  type HypergravityClientOptions,
  type ToolSpec,
} from "./client.js";
import { runCachedCompaction } from "./pi-compaction.js";

export interface HypergravityPiExtensionOptions extends HypergravityClientOptions {
  readonly maxWakeups?: number;
  readonly executionMode?: "sequential" | "parallel";
  readonly cacheCompaction?: boolean;
}

function splitShellArgs(raw: string): string[] {
  return [...raw.matchAll(/"([^"]*)"|'([^']*)'|(\S+)/g)].map((m) => m[1] ?? m[2] ?? m[3] ?? "");
}

interface ExtensionState {
  client: HypergravityClient | null;
  maxWakeups: number;
  pendingWakes: Record<string, unknown>[];
  wakeups: number;
}

function wireExtension(pi: any, state: ExtensionState, enableCompaction: boolean) {
  const consumeSignals = (signals?: readonly ControlSignal[]) => {
    if (!signals) return;
    for (const sig of signals) {
      if (sig.type === "wake" && sig.data) state.pendingWakes.push(sig.data);
      else if (sig.type === "clear_wake") state.pendingWakes.length = 0;
    }
  };

  const registerPrimaryTool = (
    client: HypergravityClient,
    primaryTool: ToolSpec,
    executionMode: "sequential" | "parallel",
  ) => {
    const desc = primaryTool.description || "Execute bash command";
    pi.registerTool({
      name: primaryTool.name,
      label: primaryTool.name,
      description: desc,
      promptSnippet: desc.split("\n")[0]?.slice(0, 140) || primaryTool.name,
      parameters: primaryTool.inputSchema,
      executionMode,
      execute: async (_toolCallId: string, params: Record<string, unknown>, signal?: AbortSignal) => {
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

  pi.on("session_shutdown", async () => {
    state.pendingWakes.length = 0;
    state.wakeups = 0;
    const c = state.client;
    state.client = null;
    if (c) await c.close();
  });

  if (enableCompaction) {
    pi.on("session_before_compact", async (ev: any, ctx: any) => runCachedCompaction(ev, ctx));
  }

  return { registerPrimaryTool };
}

/**
 * Programmatic factory for Hypergravity's Pi extension (used by tests and custom hosts).
 */
export async function createHypergravityPiExtension(opts: HypergravityPiExtensionOptions = {}) {
  const client = new HypergravityClient(opts);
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
  const state: ExtensionState = { client, maxWakeups: opts.maxWakeups ?? 32, pendingWakes: [], wakeups: 0 };

  const factory = (pi: any) => {
    const { registerPrimaryTool } = wireExtension(pi, state, enableCompaction);
    registerPrimaryTool(client, primaryTool!, executionMode);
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
 */
export default function hypergravityPiExtension(pi: any): void {
  pi.registerFlag("hyg-bin", { description: "Path to hyg binary (default: HYPERGRAVITY_BIN or 'hyg')", type: "string" });
  pi.registerFlag("hyg-args", { description: "Extra flags passed to `hyg daemon` (use --hyg-args='...')", type: "string" });
  pi.registerFlag("hyg-max-wakeups", { description: "Maximum alarm wakeups per turn (default: 32)", type: "string" });
  pi.registerFlag("hyg-parallel", { description: "Enable parallel bash execution mode", type: "boolean", default: false });

  const state: ExtensionState = { client: null, maxWakeups: 32, pendingWakes: [], wakeups: 0 };
  const { registerPrimaryTool } = wireExtension(pi, state, true);

  pi.on("session_start", async () => {
    state.pendingWakes.length = 0;
    state.wakeups = 0;
    const prev = state.client;
    state.client = null;
    if (prev) await prev.close();

    const binary = (pi.getFlag("hyg-bin") as string | undefined) || process.env.HYPERGRAVITY_BIN;
    const flagArgs = pi.getFlag("hyg-args") as string | undefined;
    const args = splitShellArgs(flagArgs !== undefined ? flagArgs : (process.env.HYPERGRAVITY_ARGS ?? ""));
    const rawWake = pi.getFlag("hyg-max-wakeups") as string | undefined;
    if (rawWake !== undefined && rawWake.trim() !== "") {
      const parsed = Number(rawWake);
      if (!Number.isInteger(parsed) || parsed < 0) {
        throw new Error(`invalid --hyg-max-wakeups value: ${rawWake}`);
      }
      state.maxWakeups = parsed;
    } else {
      state.maxWakeups = 32;
    }
    const executionMode = pi.getFlag("hyg-parallel") === true ? "parallel" : "sequential";

    const nextClient = new HypergravityClient({ binary, args });
    try {
      await nextClient.initialize();
      const primaryTool = (await nextClient.listTools())[0];
      if (!primaryTool) {
        throw new Error("hypergravity daemon returned no tools from tools/list");
      }
      state.client = nextClient;
      registerPrimaryTool(nextClient, primaryTool, executionMode);
      pi.setActiveTools([primaryTool.name]);
    } catch (err) {
      await nextClient.close();
      throw err;
    }
  });
}
