import { spawn, type ChildProcessWithoutNullStreams } from "node:child_process";
import { createInterface, type Interface } from "node:readline";

const DEFAULT_MAX_FRAME_BYTES = 16 << 20;

export interface ContentBlock {
  readonly type: "text" | "image";
  readonly text?: string;
  readonly data?: string;
  readonly mimeType?: string;
}

export interface ControlSignal {
  readonly type: string;
  readonly data?: Record<string, unknown>;
}

export interface ToolResult {
  readonly content: readonly ContentBlock[];
  readonly isError?: boolean;
  readonly signals?: readonly ControlSignal[];
}

export interface ToolSpec {
  readonly name: string;
  readonly description: string;
  readonly inputSchema: Record<string, unknown>;
}

export type HostCallHandler = (
  method: string,
  params: Record<string, unknown>,
) => Promise<unknown> | unknown;

/** Minimal line-oriented full-duplex transport for HypergravityClient. */
export interface HypergravityTransport {
  send(line: string, onErr?: (err: Error) => void): void;
  onMessage(cb: (line: string) => void): void;
  onClose(cb: (err: Error) => void): void;
  close(): Promise<void>;
}

export interface HypergravityClientOptions {
  readonly transport?: HypergravityTransport;
  /** Optional full command argv to spawn the daemon (e.g. ["docker", "exec", "-i", cid, "/tmp/hyg", "daemon", ...]). Overrides binary/args. */
  readonly command?: readonly string[];
  readonly binary?: string;
  readonly args?: readonly string[];
  readonly cwd?: string;
  readonly env?: NodeJS.ProcessEnv;
  /** Optional outbound JSON-RPC frame cap in bytes (default: synced from daemon initialize, or 16 MiB). */
  readonly maxFrameBytes?: number;
  /** Optional explicit allowlist of host methods reachable via reverse `host/call`. */
  readonly allowedHostMethods?: readonly string[];
  readonly onHostCall?: HostCallHandler;
}

type Pending = {
  resolve: (value: unknown) => void;
  reject: (err: Error) => void;
};

/** Default transport: spawns `hyg daemon` (or a custom full-duplex command) over stdio. */
export class StdioTransport implements HypergravityTransport {
  private readonly proc: ChildProcessWithoutNullStreams;
  private readonly rl: Interface;
  private stderrBuf = "";
  private closed = false;
  private closeFired = false;
  private closePromise: Promise<void> | null = null;
  private msgCb?: (line: string) => void;
  private closeCb?: (err: Error) => void;

  constructor(opts: { command?: readonly string[]; binary?: string; args?: readonly string[]; cwd?: string; env?: NodeJS.ProcessEnv } = {}) {
    const [bin, args] = opts.command?.length
      ? [opts.command[0]!, opts.command.slice(1)]
      : [opts.binary || process.env.HYPERGRAVITY_BIN || "hyg", ["daemon", ...(opts.args ?? [])]];
    this.proc = spawn(bin, args, {
      cwd: opts.cwd,
      env: opts.env ?? process.env,
      stdio: ["pipe", "pipe", "pipe"],
    });

    const fireClose = (err: Error) => {
      this.closed = true;
      if (this.closeFired) return;
      this.closeFired = true;
      this.closeCb?.(err);
    };

    // Prevent unhandled EPIPE 'error' events from crashing Node if the daemon exits mid-write.
    this.proc.stdin.on("error", () => {});
    this.proc.on("error", (err) => {
      fireClose(new Error(`failed to spawn ${bin}: ${err.message}`));
    });
    this.proc.stderr.setEncoding("utf8");
    this.proc.stderr.on("data", (chunk: string) => {
      this.stderrBuf = (this.stderrBuf + chunk).slice(-4096);
    });
    this.rl = createInterface({ input: this.proc.stdout, crlfDelay: Infinity });
    this.rl.on("line", (line) => {
      if (!this.closed) this.msgCb?.(line);
    });
    // Listen to 'close' (after stdio pipes drain) rather than 'exit' so trailing stdout/stderr isn't dropped.
    this.proc.on("close", (code, signal) => {
      this.rl.close();
      const detail = this.stderrBuf.trim();
      fireClose(new Error(`hypergravity daemon exited (${code ?? signal})${detail ? `: ${detail}` : ""}`));
    });
  }

  onMessage(cb: (line: string) => void): void {
    this.msgCb = cb;
  }

  onClose(cb: (err: Error) => void): void {
    this.closeCb = cb;
  }

  send(line: string, onErr?: (err: Error) => void): void {
    if (this.closed || !this.proc.stdin.writable || this.proc.stdin.destroyed) {
      onErr?.(new Error("hypergravity stdio transport is closed"));
      return;
    }
    this.proc.stdin.write(line + "\n", (err) => {
      if (err && onErr) onErr(err);
    });
  }

  close(): Promise<void> {
    if (this.closePromise) return this.closePromise;
    this.closed = true;
    const cleanupPipes = () => {
      this.rl.close();
      if (!this.proc.stdout.destroyed) this.proc.stdout.destroy();
      if (!this.proc.stderr.destroyed) this.proc.stderr.destroy();
    };
    this.closePromise = new Promise<void>((resolve) => {
      if (this.proc.exitCode !== null || this.proc.signalCode !== null || this.closeFired) {
        cleanupPipes();
        resolve();
        return;
      }
      if (this.proc.stdin.writable && !this.proc.stdin.destroyed) {
        this.proc.stdin.end();
      }
      let killTimer: ReturnType<typeof setTimeout> | undefined;
      const done = () => {
        clearTimeout(termTimer);
        if (killTimer) clearTimeout(killTimer);
        cleanupPipes();
        resolve();
      };
      this.proc.once("close", done);
      const termTimer = setTimeout(() => {
        this.proc.kill("SIGTERM");
        killTimer = setTimeout(() => {
          this.proc.kill("SIGKILL");
          done();
        }, 2000);
      }, 3000);
    });
    return this.closePromise;
  }
}

/**
 * Thin standard MCP / symmetric JSON-RPC client talking to Hypergravity over any
 * full-duplex HypergravityTransport. Enforces an explicit host-side allowlist for
 * reverse `host/call` requests.
 */
export class HypergravityClient {
  private readonly transport: HypergravityTransport;
  private readonly pending = new Map<number, Pending>();
  private readonly allowedMethods: Set<string>;
  private readonly onHostCall?: HostCallHandler;
  private readonly explicitMaxFrameBytes: boolean;
  private maxFrameBytes: number;
  private nextId = 1;
  private activeHostCalls = 0;
  private serverInstructions?: string;
  private closed = false;
  private closePromise: Promise<void> | null = null;
  private fatalErr: Error | null = null;

  constructor(opts: HypergravityClientOptions = {}) {
    this.allowedMethods = new Set(opts.allowedHostMethods ?? []);
    this.onHostCall = opts.onHostCall;
    this.explicitMaxFrameBytes = typeof opts.maxFrameBytes === "number" && opts.maxFrameBytes > 0;
    this.maxFrameBytes = this.explicitMaxFrameBytes ? opts.maxFrameBytes! : DEFAULT_MAX_FRAME_BYTES;
    this.transport = opts.transport ?? new StdioTransport(opts);

    const failAll = (err: Error) => {
      if (!this.fatalErr) this.fatalErr = err;
      this.closed = true;
      for (const p of this.pending.values()) p.reject(err);
      this.pending.clear();
    };

    this.transport.onClose(failAll);
    this.transport.onMessage((line) => {
      const trimmed = line.trim();
      if (!trimmed) return;
      let msg: {
        id?: number | string;
        method?: string;
        params?: Record<string, unknown>;
        result?: unknown;
        error?: { code?: number; message?: string };
      };
      try {
        msg = JSON.parse(trimmed);
      } catch {
        process.stderr.write(`hypergravity: ignoring non-JSON daemon line: ${trimmed.slice(0, 200)}\n`);
        return;
      }

      if (msg.method === "host/call" && msg.id !== undefined) {
        void this.handleReverseHostCall(msg.id, msg.params ?? {});
        return;
      }

      if (typeof msg.id !== "number") return;
      const entry = this.pending.get(msg.id);
      if (!entry) return;
      this.pending.delete(msg.id);
      if (msg.error) {
        entry.reject(new Error(`hypergravity RPC error (${msg.error.code ?? -1}): ${msg.error.message ?? "unknown"}`));
      } else {
        entry.resolve(msg.result);
      }
    });
  }

  private async handleReverseHostCall(id: number | string, params: Record<string, unknown>): Promise<void> {
    const method = typeof params.method === "string" ? params.method : "";
    const callParams =
      params.params && typeof params.params === "object" && !Array.isArray(params.params)
        ? (params.params as Record<string, unknown>)
        : {};
    if (!this.onHostCall || this.activeHostCalls === 0 || !this.allowedMethods.has(method)) {
      this.sendLine({
        jsonrpc: "2.0",
        id,
        error: { code: -32601, message: `host method not authorized: ${method}` },
      });
      return;
    }
    try {
      const result = await this.onHostCall(method, callParams);
      const serialized = JSON.stringify({ jsonrpc: "2.0", id, result: result ?? null });
      if (Buffer.byteLength(serialized, "utf8") > this.maxFrameBytes) {
        this.sendLine({
          jsonrpc: "2.0",
          id,
          error: { code: -32603, message: `host/call response exceeded ${this.maxFrameBytes} byte frame limit` },
        });
        return;
      }
      if (!this.closed) this.transport.send(serialized);
    } catch (err) {
      const message = (err instanceof Error ? err.message : String(err)).slice(0, 4096);
      this.sendLine({
        jsonrpc: "2.0",
        id,
        error: { code: -32603, message },
      });
    }
  }

  private sendLine(obj: Record<string, unknown>): void {
    if (!this.closed) this.transport.send(JSON.stringify(obj));
  }

  private request<T>(method: string, params?: Record<string, unknown>, signal?: AbortSignal): Promise<T> {
    if (this.fatalErr) return Promise.reject(this.fatalErr);
    if (this.closed) return Promise.reject(new Error("HypergravityClient is closed"));
    if (signal?.aborted) return Promise.reject(new Error("aborted"));

    const id = this.nextId++;
    const payload = JSON.stringify({ jsonrpc: "2.0", id, method, ...(params ? { params } : {}) });
    if (Buffer.byteLength(payload, "utf8") > this.maxFrameBytes) {
      return Promise.reject(new Error(`request exceeded ${this.maxFrameBytes} byte frame limit`));
    }

    return new Promise<T>((resolve, reject) => {
      const onAbort = () => {
        if (this.pending.delete(id)) {
          this.sendLine({ jsonrpc: "2.0", method: "notifications/cancelled", params: { requestId: id } });
          reject(new Error("aborted"));
        }
      };
      signal?.addEventListener("abort", onAbort, { once: true });
      this.pending.set(id, {
        resolve: (v) => {
          signal?.removeEventListener("abort", onAbort);
          resolve(v as T);
        },
        reject: (e) => {
          signal?.removeEventListener("abort", onAbort);
          reject(e);
        },
      });
      this.transport.send(payload, (err) => {
        if (this.pending.delete(id)) {
          signal?.removeEventListener("abort", onAbort);
          reject(err);
        }
      });
    });
  }

  /** Upstream system prompt instructions returned by MCP `initialize`. */
  get instructions(): string | undefined {
    return this.serverInstructions;
  }

  async initialize(): Promise<void> {
    const res = await this.request<{ serverInfo?: { maxFrameBytes?: number }; instructions?: string }>("initialize", {
      protocolVersion: "2024-11-05",
    });
    const serverCap = res?.serverInfo?.maxFrameBytes;
    if (!this.explicitMaxFrameBytes && typeof serverCap === "number" && serverCap > 0) {
      this.maxFrameBytes = serverCap;
    }
    if (typeof res?.instructions === "string" && res.instructions.length > 0) {
      this.serverInstructions = res.instructions;
    }
    this.sendLine({ jsonrpc: "2.0", method: "notifications/initialized" });
  }

  async listTools(): Promise<ToolSpec[]> {
    const res = await this.request<{ tools: ToolSpec[] }>("tools/list");
    return res.tools ?? [];
  }

  async callTool(name: string, args: Record<string, unknown>, signal?: AbortSignal): Promise<ToolResult> {
    const allowsHost = args.allow_host_call === true;
    if (allowsHost) this.activeHostCalls++;
    try {
      const raw = await this.request<{
        content?: ContentBlock[];
        isError?: boolean;
        _meta?: { signals?: ControlSignal[] };
      }>("tools/call", { name, arguments: args }, signal);
      return {
        content: raw.content ?? [],
        ...(raw.isError ? { isError: true } : {}),
        ...(raw._meta?.signals?.length ? { signals: raw._meta.signals } : {}),
      };
    } finally {
      if (allowsHost) this.activeHostCalls--;
    }
  }

  async wait(params: Record<string, unknown>, signal?: AbortSignal): Promise<{ reason: string; waited_s: number }> {
    return this.request("hypergravity/wait", params, signal);
  }

  close(): Promise<void> {
    if (this.closePromise) return this.closePromise;
    this.closed = true;
    const err = new Error("HypergravityClient closed");
    for (const [, p] of this.pending) p.reject(err);
    this.pending.clear();
    this.closePromise = this.transport.close();
    return this.closePromise;
  }
}
