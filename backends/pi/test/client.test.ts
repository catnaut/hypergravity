import test from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, existsSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { HypergravityClient, type HypergravityTransport } from "../dist/client.js";
import { resolveEnvLaunch } from "../dist/env.js";
import { createHypergravityPiExtension } from "../dist/extension.js";

const repoRoot = resolve(import.meta.dirname, "../../..");
const binary = resolve(repoRoot, "dist/bin/hyg");

test("HypergravityClient runs standard MCP tools/call, alarm _meta.signals, and hypergravity/wait", async () => {
  const client = new HypergravityClient({ binary, cwd: repoRoot });
  try {
    await client.initialize();
    const tools = await client.listTools();
    assert.equal(tools.length, 1);
    assert.equal(tools[0].name, "bash");

    const res = await client.callTool("bash", { command: "echo pi-ok" });
    assert.ok(!res.isError);
    assert.match(res.content.map((c) => c.text ?? "").join("\n"), /pi-ok/);

    // Alarm emits structured wake signal via _meta.signals (zero Turn FSM in runtime).
    const armed = await client.callTool("bash", { command: 'alarm 0.1 "quick-check"' });
    assert.ok(!armed.isError);
    assert.ok(armed.signals && armed.signals.length === 1);
    assert.equal(armed.signals[0].type, "wake");
    assert.equal(armed.signals[0].data?.note, "quick-check");

    // Loop consumes wake via `hypergravity/wait`.
    const woke = await client.wait(armed.signals[0].data!);
    assert.equal(woke.reason, "timer");
  } finally {
    await client.close();
  }
});

test("HypergravityClient enforces explicit host allowlist on reverse host/call", async () => {
  const client = new HypergravityClient({
    binary,
    cwd: repoRoot,
    allowedHostMethods: ["allowed_op"],
    onHostCall: async (method, params) => ({ ok: true, method, params }),
  });
  try {
    await client.initialize();
    const okRes = await client.callTool("bash", {
      command: `${binary} host-call allowed_op '{"x":42}'`,
      allow_host_call: true,
    });
    assert.ok(!okRes.isError, JSON.stringify(okRes));
    assert.match(okRes.content.map((c) => c.text ?? "").join("\n"), /"ok":true/);

    const defaultDenied = await client.callTool("bash", {
      command: `${binary} host-call allowed_op '{"x":42}'`,
    });
    assert.equal(defaultDenied.isError, true);
    assert.match(defaultDenied.content.map((c) => c.text ?? "").join("\n"), /not authorized/);

    const deniedRes = await client.callTool("bash", {
      command: `${binary} host-call forbidden_op '{}'`,
      allow_host_call: true,
    });
    assert.equal(deniedRes.isError, true);
    assert.match(deniedRes.content.map((c) => c.text ?? "").join("\n"), /not authorized/);
  } finally {
    await client.close();
  }
});

test("HypergravityClient rejects unserializable or oversized host/call replies without hanging", async () => {
  const client = new HypergravityClient({
    binary,
    cwd: repoRoot,
    allowedHostMethods: ["bad_json"],
    onHostCall: async () => ({ big: 1n }),
  });
  try {
    await client.initialize();
    const res = await client.callTool("bash", {
      command: `${binary} host-call bad_json '{}'`,
      allow_host_call: true,
    });
    assert.equal(res.isError, true);
    assert.match(res.content.map((c) => c.text ?? "").join("\n"), /BigInt/);
  } finally {
    await client.close();
  }
});

test("HypergravityClient AbortSignal cancels running command", async () => {
  const dir = mkdtempSync(join(tmpdir(), "hypergravity-cancel-"));
  const marker = join(dir, "leaked");
  const client = new HypergravityClient({ binary, cwd: repoRoot });
  try {
    await client.initialize();
    const ac = new AbortController();
    setTimeout(() => ac.abort(), 200);
    await assert.rejects(
      () => client.callTool("bash", { command: `sleep 1.2; echo bad > "${marker}"` }, ac.signal),
      /aborted/,
    );
    await new Promise((r) => setTimeout(r, 1400));
    assert.equal(existsSync(marker), false, "cancelled command must not write marker");
  } finally {
    await client.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test("HypergravityClient rejects initialize cleanly when binary is missing", async () => {
  const client = new HypergravityClient({ binary: "/nonexistent/hypergravity-missing" });
  await assert.rejects(() => client.initialize(), /failed to spawn/);
});

test("HypergravityClient reuses --state across restarts without job ID collision", async () => {
  const stateDir = mkdtempSync(join(tmpdir(), "hypergravity-reuse-"));
  try {
    for (let i = 0; i < 2; i++) {
      const client = new HypergravityClient({ binary, args: ["--state", stateDir], cwd: repoRoot });
      try {
        await client.initialize();
        const res = await client.callTool("bash", { command: `echo session-${i}` });
        assert.ok(!res.isError, JSON.stringify(res));
        assert.match(res.content.map((c) => c.text ?? "").join("\n"), new RegExp(`session-${i}`));
      } finally {
        await client.close();
      }
    }
  } finally {
    rmSync(stateDir, { recursive: true, force: true });
  }
});

test("HypergravityClient supports custom Transport and parallel alarm wake queue", async () => {
  let onMsg: ((line: string) => void) | undefined;
  const mockTransport: HypergravityTransport = {
    onMessage(cb) {
      onMsg = cb;
    },
    onClose() {},
    send(line) {
      const req = JSON.parse(line);
      if (req.method === "initialize") {
        onMsg?.(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { protocolVersion: "2024-11-05" } }));
      } else if (req.method === "tools/list") {
        onMsg?.(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { tools: [{ name: "bash", description: "run", inputSchema: {} }] } }));
      } else if (req.method === "tools/call") {
        const note = req.params.arguments.command;
        onMsg?.(
          JSON.stringify({
            jsonrpc: "2.0",
            id: req.id,
            result: { content: [{ type: "text", text: "ok" }], _meta: { signals: [{ type: "wake", data: { after_s: 0.01, note } }] } },
          }),
        );
      } else if (req.method === "hypergravity/wait") {
        onMsg?.(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { reason: "timer", waited_s: 0.01 } }));
      }
    },
    async close() {},
  };

  const ext = await createHypergravityPiExtension({ transport: mockTransport });
  const handlers = new Map<string, (...args: any[]) => any>();
  let toolExec: any;
  ext.factory({
    registerTool(t: any) {
      toolExec = t.execute;
    },
    setActiveTools() {},
    on(name: string, fn: any) {
      handlers.set(name, fn);
    },
  });

  // Two parallel bash calls both emit alarms — neither should overwrite the other!
  await Promise.all([toolExec("1", { command: "wake-A" }), toolExec("2", { command: "wake-B" })]);
  const beforeSettle = handlers.get("agent_before_settle")!;
  const r1 = await beforeSettle({ outcome: "completed", entries: [] }, {});
  const r2 = await beforeSettle({ outcome: "completed", entries: [] }, {});
  const r3 = await beforeSettle({ outcome: "completed", entries: [] }, {});
  assert.match(r1.entries[0].content, /wake-A/);
  assert.match(r2.entries[0].content, /wake-B/);
  assert.equal(r3, undefined);
  await ext.client.close();
});

test("HypergravityClient supports explicit command argv for container/remote daemon launchers", async () => {
  const client = new HypergravityClient({
    command: [binary, "daemon", "--deterministic", "--workdir", repoRoot],
  });
  try {
    await client.initialize();
    const res = await client.callTool("bash", { command: "printf 'CMD_OK'" });
    assert.ok(!res.isError);
    assert.equal(res.content[0]?.text, "CMD_OK");
  } finally {
    await client.close();
  }
});

test("resolveEnvLaunch builds clean hyg-env-apple command argv with native XFS /workspace and explicit /host", () => {
  const launch = resolveEnvLaunch({
    type: "apple",
    envBinary: "/opt/hyg/hyg-env-apple",
    guestBinDir: resolve(repoRoot, "dist/bin"),
    guestBinName: "hyg",
    hostDir: "/tmp/demo-ws",
    image: "docker.io/library/debian:latest",
    cpus: 4,
    memoryMB: 2048,
    network: false,
    args: ["--deterministic"],
  });
  assert.ok(launch.command);
  assert.deepEqual(launch.command, [
    "/opt/hyg/hyg-env-apple",
    "--image",
    "docker.io/library/debian:latest",
    "--fs",
    "xfs",
    "--cpus",
    "4",
    "--memory",
    "2048",
    "--disk",
    "64",
    "--cwd",
    "/workspace",
    "--mount",
    `${resolve(repoRoot, "dist/bin")}:/opt/hyg:ro`,
    "--mount",
    "/tmp/demo-ws:/host",
    "--no-net",
    "--",
    "/opt/hyg/hyg",
    "daemon",
    "--workdir",
    "/workspace",
    "--env-note",
    "Environment: Linux microVM (XFS with CoW reflink). Default cwd /workspace is native Linux FS; host directory is mounted at /host (virtiofs). Prefer /workspace for installs and builds; access /host only for host files.",
    "--deterministic",
  ]);

  const noHost = resolveEnvLaunch({
    type: "apple",
    envBinary: "/opt/hyg/hyg-env-apple",
    guestBinDir: resolve(repoRoot, "dist/bin"),
    guestBinName: "hyg",
    hostDir: false,
  });
  assert.ok(noHost.command && !noHost.command.some((a) => a.endsWith(":/host")));
});
