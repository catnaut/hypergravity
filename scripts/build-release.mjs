// Cross-compiles the single static `hyg` binary for linux/darwin × amd64/arm64
// and writes a deterministic dist/bin/manifest.json with source and binary SHA-256 digests.
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdirSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { join, relative, resolve } from "node:path";

const root = resolve(import.meta.dirname, "..");
const out = join(root, "dist/bin");
mkdirSync(out, { recursive: true });

function sha256(path) {
  return createHash("sha256").update(readFileSync(path)).digest("hex");
}

function collectGoSources(dir, acc = []) {
  for (const ent of readdirSync(dir, { withFileTypes: true })) {
    if (ent.name === ".git" || ent.name === "dist" || ent.name === "node_modules" || ent.name === "interfaces" || ent.name === "env") continue;
    const full = join(dir, ent.name);
    if (ent.isDirectory()) collectGoSources(full, acc);
    else if (ent.name === "go.mod" || (ent.name.endsWith(".go") && !ent.name.endsWith("_test.go"))) {
      acc.push(relative(root, full).split("\\").join("/"));
    }
  }
  return acc.sort();
}

const files = {};
for (const target of ["linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64"]) {
  const [GOOS, GOARCH] = target.split("-");
  const name = `hyg-${target}`;
  const dest = join(out, name);
  execFileSync(
    "go",
    ["build", "-mod=readonly", "-buildvcs=false", "-trimpath", "-ldflags=-s -w -buildid=", "-o", dest, "./tools/cmd/hyg"],
    { cwd: root, stdio: "inherit", env: { ...process.env, CGO_ENABLED: "0", GOWORK: "off", GOOS, GOARCH } },
  );
  files[name] = sha256(dest);
  console.log(`built ${name}`);
}

const protoMatch = readFileSync(join(root, "core/runtime.go"), "utf8").match(/\bProtocol\s*=\s*(\d+)\b/);
if (!protoMatch) throw new Error("failed to read Protocol from core/runtime.go");
const sources = Object.fromEntries(collectGoSources(root).map((rel) => [rel, sha256(join(root, rel))]));
const manifest = { protocol: Number(protoMatch[1]), sources, files };
writeFileSync(join(out, "manifest.json"), JSON.stringify(manifest, null, 2) + "\n");
console.log("wrote dist/bin/manifest.json");
