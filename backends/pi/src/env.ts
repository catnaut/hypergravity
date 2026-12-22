import { execFile } from "node:child_process";
import { existsSync } from "node:fs";
import { join, resolve } from "node:path";
import { promisify } from "node:util";
import type { HypergravityClientOptions } from "./client.js";

const execFileAsync = promisify(execFile);

export interface LocalEnvOptions {
  readonly type: "local";
  readonly binary?: string;
  readonly args?: readonly string[];
  readonly cwd?: string;
}

export interface AppleEnvOptions {
  readonly type: "apple";
  /** Ephemeral VM per session (default) or attach/share a named microVM across sessions & models. */
  readonly mode?: "ephemeral" | "shared";
  /** Shared sandbox name when mode === "shared" (default: "default"). */
  readonly sharedName?: string;
  /** Path to compiled `hyg-env-apple` binary (default: $HYPERGRAVITY_ENV_APPLE_BIN, repo dist/bin, or "hyg-env-apple"). */
  readonly envBinary?: string;
  /** Directory containing the Linux arm64 `hyg` binary mounted read-only at /opt/hyg. */
  readonly guestBinDir?: string;
  /** Filename of the Linux arm64 `hyg` binary inside guestBinDir (default: "hyg-linux-arm64"). */
  readonly guestBinName?: string;
  /**
   * Host directory mounted explicitly at `hostMountPath` (default "/host") via virtiofs.
   * Defaults to `process.cwd()`. Pass `false` to disable host virtiofs mount entirely.
   * Default working directory (`guestCwd`, "/workspace") always stays on native Linux FS.
   */
  readonly hostDir?: string | false;
  /** Mount point inside the microVM for `hostDir` (default: "/host"). */
  readonly hostMountPath?: string;
  /** Default working directory on native Linux FS inside the microVM (default: "/workspace"). */
  readonly guestCwd?: string;
  /** Container root filesystem inside the microVM (default: "xfs" with CoW reflink). */
  readonly fs?: "xfs" | "ext4";
  /** Optional override for the short environment note appended upstream to MCP initialize.instructions. */
  readonly envNote?: string;
  /** OCI image reference (default: "docker.io/library/debian:bookworm-slim"). */
  readonly image?: string;
  /** Optional Linux arm64 vmlinux kernel path. */
  readonly kernel?: string;
  /** Optional vminit OCI image reference. */
  readonly initfs?: string;
  /** Optional image & APFS snapshot store directory. */
  readonly storeDir?: string;
  /** vCPU count (default: 2). */
  readonly cpus?: number;
  /** Memory limit in MiB (default: 1024). */
  readonly memoryMB?: number;
  /** Sparse virtual disk cap in GiB (default: 64; XFS supports 16, 64, 256). */
  readonly diskGB?: number;
  /** Enable vmnet networking inside the microVM (default: true). */
  readonly network?: boolean;
  /** Beta: enable live virtio-balloon idle memory reclamation (default: false unless passed). */
  readonly balloon?: boolean;
  /** Beta: idle seconds before auto-inflating virtio-balloon (default: 20). */
  readonly idleReclaimS?: number;
  /** Enable Rosetta x86_64 emulation (default: false). */
  readonly rosetta?: boolean;
  /** Run tiny init inside the container for signal forwarding (default: false). */
  readonly init?: boolean;
  /** Additional virtiofs directory mounts ("hostDir:guestDir[:ro]"). */
  readonly mounts?: readonly string[];
  /** Explicit guest environment variables ("K=V"). Host process.env is never forwarded. */
  readonly guestEnv?: readonly string[];
  /** Extra CLI flags forwarded to `hyg daemon` inside the microVM. */
  readonly args?: readonly string[];
}

export interface SharedSandboxInfo {
  readonly name: string;
  readonly pid: number;
  readonly image: string;
  readonly workspace: string;
  readonly cpus: number;
  readonly memoryMB: number;
  readonly network: boolean;
  readonly balloon?: boolean;
  readonly socketPath: string;
  readonly startedAt: string;
}

export type HypergravityEnvOptions = LocalEnvOptions | AppleEnvOptions;

function defaultDistBinDir(): string {
  // Works from both backends/pi/src and backends/pi/dist inside the monorepo.
  return resolve(import.meta.dirname, "../../../dist/bin");
}

export function resolveLocalBinary(explicit?: string): string | undefined {
  if (explicit) return explicit;
  if (process.env.HYPERGRAVITY_BIN) return process.env.HYPERGRAVITY_BIN;
  const repoBin = join(defaultDistBinDir(), "hyg");
  if (existsSync(repoBin)) return repoBin;
  return undefined;
}

export function resolveAppleEnvBinary(explicit?: string): string {
  if (explicit) return explicit;
  if (process.env.HYPERGRAVITY_ENV_APPLE_BIN) return process.env.HYPERGRAVITY_ENV_APPLE_BIN;
  const repoBin = join(defaultDistBinDir(), "hyg-env-apple");
  if (existsSync(repoBin)) return repoBin;
  return "hyg-env-apple";
}

function resolveGuestBinDir(explicitDir: string | undefined, binName: string): string {
  const candidates = [explicitDir, process.env.HYPERGRAVITY_LINUX_BIN_DIR, defaultDistBinDir()].filter(
    (v): v is string => Boolean(v),
  );
  for (const dir of candidates) {
    const abs = resolve(dir);
    if (existsSync(join(abs, binName))) return abs;
  }
  throw new Error(
    `Apple sandbox requires ${binName} inside guestBinDir (run 'make build-release' or set HYPERGRAVITY_LINUX_BIN_DIR)`,
  );
}

/**
 * Builds the minimalist environment note forwarded upstream to `hyg daemon --env-note`
 * (composed into MCP `initialize.instructions` by `core/kernel`).
 */
export function buildAppleEnvNote(opts: {
  fs?: "xfs" | "ext4";
  guestCwd?: string;
  hostMountPath?: string | false;
} = {}): string {
  const fsLabel = (opts.fs ?? "xfs") === "xfs" ? "XFS with CoW reflink" : "ext4";
  const cwd = opts.guestCwd || "/workspace";
  if (opts.hostMountPath) {
    return `Environment: Linux microVM (${fsLabel}). Default cwd ${cwd} is native Linux FS; host directory is mounted at ${opts.hostMountPath} (virtiofs). Prefer ${cwd} for installs and builds; access ${opts.hostMountPath} only for host files.`;
  }
  return `Environment: Linux microVM (${fsLabel}). Default cwd ${cwd} is native Linux FS.`;
}

/**
 * Resolves a declarative environment target ("local" or "apple" ephemeral/shared microVM)
 * into HypergravityClient launch options (`command` or `binary`/`args`).
 */
export function resolveEnvLaunch(
  env: HypergravityEnvOptions,
): Pick<HypergravityClientOptions, "command" | "binary" | "args" | "cwd"> {
  if (env.type === "local") {
    return {
      binary: resolveLocalBinary(env.binary),
      args: env.args,
      cwd: env.cwd,
    };
  }

  const envBin = resolveAppleEnvBinary(env.envBinary);
  const guestBinName = env.guestBinName || "hyg-linux-arm64";
  const guestBinDir = resolveGuestBinDir(env.guestBinDir, guestBinName);
  const guestCwd = env.guestCwd || "/workspace";
  const fsType = env.fs ?? "xfs";
  const hostMountPath = env.hostDir === false ? false : (env.hostMountPath || "/host");
  const image = env.image || process.env.HYPERGRAVITY_IMAGE || "docker.io/library/debian:bookworm-slim";
  const cpus = env.cpus ?? 2;
  const memoryMB = env.memoryMB ?? 1024;
  const diskGB = env.diskGB ?? 64;
  const envNote = env.envNote ?? buildAppleEnvNote({ fs: fsType, guestCwd, hostMountPath });

  const command: string[] = [envBin];
  if (env.mode === "shared") {
    command.push("attach", "--name", env.sharedName || "default");
  }
  command.push(
    "--image",
    image,
    "--fs",
    fsType,
    "--cpus",
    String(cpus),
    "--memory",
    String(memoryMB),
    "--disk",
    String(diskGB),
    "--cwd",
    guestCwd,
    "--mount",
    `${guestBinDir}:/opt/hyg:ro`,
  );
  if (env.hostDir !== false && hostMountPath) {
    command.push("--mount", `${resolve(env.hostDir || process.cwd())}:${hostMountPath}`);
  }

  if (env.kernel) command.push("--kernel", env.kernel);
  if (env.initfs) command.push("--initfs", env.initfs);
  if (env.storeDir) command.push("--store", env.storeDir);
  if (env.network === false) command.push("--no-net");
  if (env.balloon) {
    command.push("--balloon");
    if (env.idleReclaimS !== undefined) {
      command.push("--idle-reclaim-s", String(env.idleReclaimS));
    }
  }
  if (env.rosetta) command.push("--rosetta");
  if (env.init) command.push("--init");
  for (const m of env.mounts ?? []) command.push("--mount", m);
  for (const e of env.guestEnv ?? []) command.push("--env", e);

  const daemonArgs = ["--workdir", guestCwd];
  if (envNote) daemonArgs.push("--env-note", envNote);
  command.push("--", `/opt/hyg/${guestBinName}`, "daemon", ...daemonArgs, ...(env.args ?? []));
  return { command };
}

/** Lists currently running Apple shared sandboxes. */
export async function listAppleSharedSandboxes(opts: { envBinary?: string; storeDir?: string } = {}): Promise<SharedSandboxInfo[]> {
  const bin = resolveAppleEnvBinary(opts.envBinary);
  const args = ["ls", ...(opts.storeDir ? ["--store", opts.storeDir] : [])];
  try {
    const { stdout } = await execFileAsync(bin, args, { timeout: 5000 });
    const parsed = JSON.parse(stdout.trim() || "[]");
    return Array.isArray(parsed) ? parsed : [];
  } catch {
    return [];
  }
}

/** Stops a named Apple shared microVM, immediately reclaiming 100% of its host RAM and rootfs clone. */
export async function stopAppleSharedSandbox(name: string, opts: { envBinary?: string; storeDir?: string } = {}): Promise<void> {
  const bin = resolveAppleEnvBinary(opts.envBinary);
  const args = ["stop", name, ...(opts.storeDir ? ["--store", opts.storeDir] : [])];
  await execFileAsync(bin, args, { timeout: 15000 });
}

/** Beta: asks a running named Apple shared microVM to reclaim unused memory via virtio-balloon now. */
export async function reclaimAppleSharedSandbox(
  name: string,
  opts: { envBinary?: string; storeDir?: string } = {},
): Promise<string> {
  const bin = resolveAppleEnvBinary(opts.envBinary);
  const args = ["reclaim", name, ...(opts.storeDir ? ["--store", opts.storeDir] : [])];
  const { stdout } = await execFileAsync(bin, args, { timeout: 10000 });
  return stdout.trim();
}
