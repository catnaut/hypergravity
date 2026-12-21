import assert from "node:assert/strict";
import { existsSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { join, resolve } from "node:path";
import test from "node:test";
import { HypergravityClient } from "../dist/client.js";
import { resolveEnvLaunch } from "../dist/env.js";

const runAppleE2E = process.env.HYPERGRAVITY_TEST_APPLE_ENV === "1";
const repoRoot = resolve(import.meta.dirname, "../../..");

test(
  "Apple Containerization microVM runs hyg-linux-arm64 daemon with env isolation, imgcat, alarm, reverse host-call, and full cleanup",
  { skip: !runAppleE2E },
  async () => {
    const containersDir = join(homedir(), ".cache/hypergravity/apple-env/containers");
    const beforeContainers = new Set(existsSync(containersDir) ? readdirSync(containersDir) : []);
    const ws = mkdtempSync(join(tmpdir(), "hyg-apple-e2e-"));
    writeFileSync(join(ws, "host.txt"), "from-host\n");
    process.env.HYPERGRAVITY_TEST_HOST_SECRET = "must-not-enter-vm";

    const launch = resolveEnvLaunch({
      type: "apple",
      workspace: ws,
      image: process.env.HYPERGRAVITY_IMAGE || "docker.io/library/debian:bookworm-slim",
      cpus: 2,
      memoryMB: 512,
      network: false,
    });

    const client = new HypergravityClient({
      ...launch,
      allowedHostMethods: ["host_ping"],
      onHostCall: async (method, params) => ({ fromHost: true, method, params }),
    });

    try {
      await client.initialize();
      const tools = await client.listTools();
      assert.equal(tools.length, 1);
      assert.equal(tools[0].name, "bash");

      // 1. Linux guest, workspace rw, and zero host secret leakage.
      const res = await client.callTool("bash", {
        command:
          'uname -s -m && cat /workspace/host.txt && echo "from-guest" > /workspace/guest.txt && echo "SECRET=${HYPERGRAVITY_TEST_HOST_SECRET:-CLEAN}"',
      });
      assert.ok(!res.isError, JSON.stringify(res));
      const text = res.content.map((b) => b.text ?? "").join("\n");
      assert.match(text, /Linux aarch64/);
      assert.match(text, /from-host/);
      assert.match(text, /SECRET=CLEAN/);
      assert.equal(readFileSync(join(ws, "guest.txt"), "utf8").trim(), "from-guest");

      // 2. Sideband imgcat across VM boundary.
      const imgRes = await client.callTool("bash", {
        command: `printf '\\x89PNG\\r\\n\\x1a\\nVMIMG' > /tmp/vm.png && imgcat /tmp/vm.png`,
      });
      assert.ok(!imgRes.isError, JSON.stringify(imgRes));
      assert.equal(imgRes.content.find((b) => b.type === "image")?.mimeType, "image/png");

      // 3. Reverse host-call across VM boundary (fail-closed by default, allowed with allow_host_call=true).
      const denied = await client.callTool("bash", {
        command: `/opt/hyg/hyg-linux-arm64 host-call host_ping '{}'`,
      });
      assert.equal(denied.isError, true);

      const allowed = await client.callTool("bash", {
        command: `/opt/hyg/hyg-linux-arm64 host-call host_ping '{"v":1}'`,
        allow_host_call: true,
      });
      assert.ok(!allowed.isError, JSON.stringify(allowed));
      assert.match(allowed.content.map((b) => b.text ?? "").join("\n"), /"fromHost":true/);
    } finally {
      delete process.env.HYPERGRAVITY_TEST_HOST_SECRET;
      await client.close();
      rmSync(ws, { recursive: true, force: true });
    }

    const leaked = (existsSync(containersDir) ? readdirSync(containersDir) : []).filter((d) => !beforeContainers.has(d));
    assert.deepEqual(leaked, [], `leaked microVM container dirs: ${leaked}`);
  },
);

test(
  "Pi TUI /sandbox command hot-switches between local shell and Apple Debian microVM and updates footer status",
  { skip: !runAppleE2E },
  async () => {
    const piPkg: any = await import("@earendil-works/pi-coding-agent");
    const containersDir = join(homedir(), ".cache/hypergravity/apple-env/containers");
    const beforeContainers = new Set(existsSync(containersDir) ? readdirSync(containersDir) : []);
    const ws = mkdtempSync(join(tmpdir(), "hyg-tui-ws-"));
    const agentDir = mkdtempSync(join(tmpdir(), "hyg-tui-agent-"));
    const statuses: (string | undefined)[] = [];
    const notices: string[] = [];

    try {
      const services = await piPkg.createAgentSessionServices({
        cwd: ws,
        agentDir,
        resourceLoaderOptions: {
          noExtensions: true,
          noSkills: true,
          noPromptTemplates: true,
          noThemes: true,
          additionalExtensionPaths: [resolve(repoRoot, "backends/pi/src/extension.ts")],
        },
        extensionFlagValues: new Map<string, boolean | string>([
          ["sandbox-bin", resolve(repoRoot, "dist/bin/hyg")],
        ]),
      });
      const { session } = await piPkg.createAgentSessionFromServices({
        services,
        sessionManager: piPkg.SessionManager.inMemory(ws),
      });

      const uiCtx: any = {
        cwd: ws,
        ui: {
          setStatus: (_k: string, text: string | undefined) => statuses.push(text),
          notify: (msg: string) => notices.push(msg),
          select: async (_title: string, opts: string[]) => opts[0],
        },
      };

      try {
        await session.bindExtensions({ uiContext: uiCtx.ui });
        const runner = session.extensionRunner!;
        const cmd = runner.getCommand("sandbox");
        assert.ok(cmd, "expected /sandbox command to be registered in Pi TUI");

        // 1. Starts in local mode (Darwin on macOS).
        const runBash = async (command: string) => {
          const tool = session.agent.state.tools.find((t: any) => t.name === "bash");
          const out = await tool.execute("tc-switch", { command });
          return out.content.map((b: any) => b.text ?? "").join("\n");
        };
        assert.match(await runBash("uname -s"), /Darwin/);

        // 2. `/sandbox offline` hot-switches into Apple Debian microVM (offline) and updates status bar.
        await cmd.handler("offline", uiCtx);
        assert.match(await runBash("uname -s"), /Linux/);
        assert.match(statuses.at(-1) ?? "", /^sandbox: apple \(debian:bookworm-slim .*offline\)$/);

        // 2b. System prompt uses Hypergravity custom prompt + guest `/workspace` cwd (no host macOS path or Pi docs!).
        const spRes = await runner.emitBeforeAgentStart(
          { messageType: "user", prompt: "hi" },
          {
            selectedTools: ["bash"],
            cwd: ws,
            contextFiles: [{ path: join(ws, "AGENTS.md"), content: "rules" }],
            skills: [],
          },
        );
        assert.equal(spRes.systemPromptOptions.cwd, "/workspace");
        assert.match(spRes.systemPromptOptions.customPrompt ?? "", /single `bash` tool/);
        assert.match(spRes.systemPromptOptions.sections?.environment ?? "", /Isolated Linux arm64 microVM/);
        assert.equal(spRes.systemPromptOptions.contextFiles?.[0]?.path, "/workspace/AGENTS.md");
        assert.doesNotMatch(spRes.systemPrompt ?? "", new RegExp(ws.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")));
        assert.doesNotMatch(spRes.systemPrompt ?? "", /Pi documentation/);

        // 2c. Session persistence survives full `/reload` (re-binds Apple Debian offline microVM instead of falling back to local!).
        await session.extensionRunner?.emit({ type: "session_shutdown", reason: "reload" });
        await session.extensionRunner?.emit({ type: "session_start", reason: "reload" });
        assert.match(await runBash("uname -s"), /Linux/);
        assert.match(statuses.at(-1) ?? "", /^sandbox: apple \(debian:bookworm-slim .*offline\)$/);

        // 3. Interactive `/sandbox` menu (select option 0 = switch back to Local) destroys microVM & reclaims RAM.
        await cmd.handler("", uiCtx);
        assert.match(await runBash("uname -s"), /Darwin/);
        assert.equal(statuses.at(-1), "sandbox: local");
      } finally {
        await session.extensionRunner?.emit({ type: "session_shutdown", reason: "quit" });
        session.dispose();
      }

      const leaked = (existsSync(containersDir) ? readdirSync(containersDir) : []).filter((d) => !beforeContainers.has(d));
      assert.deepEqual(leaked, [], `leaked microVM dirs after TUI switch: ${leaked}`);
    } finally {
      rmSync(ws, { recursive: true, force: true });
      rmSync(agentDir, { recursive: true, force: true });
    }
  },
);
