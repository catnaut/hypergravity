import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { dirname, join } from "node:path";

export type SandboxEnvKind = "local" | "apple";
export type SandboxSharingMode = "ephemeral" | "shared";
export type SandboxFsType = "xfs" | "ext4";

export interface SandboxUserConfig {
  env?: SandboxEnvKind;
  mode?: SandboxSharingMode;
  sharedName?: string;
  image?: string;
  fs?: SandboxFsType;
  /** Mount the host project directory at /host (virtiofs); default workspace stays native Linux FS. */
  hostMount?: boolean;
  memoryMB?: number;
  /** Sparse virtual disk safety cap in GiB (default: 64; XFS: 16 | 64 | 256). */
  diskGB?: number;
  cpus?: number;
  network?: boolean;
  /** Beta: live virtio-balloon idle memory reclamation (default: true on beta). */
  balloon?: boolean;
  /** Beta: idle seconds before auto-inflating the virtio-balloon (default: 20). */
  idleReclaimS?: number;
}

export function defaultUserConfigPath(): string {
  const xdg = process.env.XDG_CONFIG_HOME;
  const base = xdg && xdg.trim() ? xdg : join(homedir(), ".config");
  return join(base, "hypergravity", "config.json");
}

export function loadUserConfig(path = defaultUserConfigPath()): SandboxUserConfig {
  if (!existsSync(path)) return {};
  try {
    const raw = JSON.parse(readFileSync(path, "utf8"));
    if (!raw || typeof raw !== "object" || Array.isArray(raw)) return {};
    const out: SandboxUserConfig = {};
    if (raw.env === "local" || raw.env === "apple") out.env = raw.env;
    if (raw.mode === "ephemeral" || raw.mode === "shared") out.mode = raw.mode;
    if (typeof raw.sharedName === "string" && raw.sharedName.trim()) out.sharedName = raw.sharedName.trim();
    if (typeof raw.image === "string" && raw.image.trim()) out.image = raw.image.trim();
    if (raw.fs === "xfs" || raw.fs === "ext4") out.fs = raw.fs;
    if (typeof raw.hostMount === "boolean") out.hostMount = raw.hostMount;
    if (typeof raw.memoryMB === "number" && Number.isInteger(raw.memoryMB) && raw.memoryMB >= 128) {
      out.memoryMB = raw.memoryMB;
    }
    if (typeof raw.diskGB === "number" && Number.isInteger(raw.diskGB) && raw.diskGB >= 4) {
      out.diskGB = raw.diskGB;
    }
    if (typeof raw.cpus === "number" && Number.isInteger(raw.cpus) && raw.cpus >= 1) out.cpus = raw.cpus;
    if (typeof raw.network === "boolean") out.network = raw.network;
    if (typeof raw.balloon === "boolean") out.balloon = raw.balloon;
    if (typeof raw.idleReclaimS === "number" && Number.isInteger(raw.idleReclaimS) && raw.idleReclaimS >= 1) {
      out.idleReclaimS = raw.idleReclaimS;
    }
    return out;
  } catch {
    return {};
  }
}

export function saveUserConfig(cfg: SandboxUserConfig, path = defaultUserConfigPath()): void {
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, JSON.stringify(cfg, null, 2) + "\n", { mode: 0o600 });
}
