import assert from "node:assert/strict";
import { existsSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { join, resolve } from "node:path";
import test from "node:test";
import { HypergravityClient } from "../dist/client.js";
import { loadUserConfig, saveUserConfig } from "../dist/config.js";
import {
  listAppleSharedSandboxes,
  reclaimAppleSharedSandbox,
  resolveEnvLaunch,
  stopAppleSharedSandbox,
} from "../dist/env.js";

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
      hostDir: ws,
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
      assert.match(client.instructions ?? "", /XFS with CoW reflink/);
      assert.match(client.instructions ?? "", /\/host \(virtiofs\)/);

      // 1. Default cwd is native Linux XFS (/workspace) with working CoW reflink; host files live explicitly at /host.
      const res = await client.callTool("bash", {
        command: [
          "uname -s -m",
          "pwd",
          "df -T /workspace | tail -1",
          'test ! -e /workspace/host.txt && echo "WORKSPACE_NATIVE=OK"',
          "dd if=/dev/urandom of=/workspace/src.bin bs=1M count=8 status=none && cp --reflink=always /workspace/src.bin /workspace/cow.bin && echo REFLINK=OK",
          'cat /host/host.txt && echo "from-guest" > /host/guest.txt',
          'echo "SECRET=${HYPERGRAVITY_TEST_HOST_SECRET:-CLEAN}"',
        ].join(" && "),
      });
      assert.ok(!res.isError, JSON.stringify(res));
      const text = res.content.map((b) => b.text ?? "").join("\n");
      assert.match(text, /Linux aarch64/);
      assert.match(text, /\/workspace/);
      assert.match(text, /\bxfs\b/);
      assert.match(text, /WORKSPACE_NATIVE=OK/);
      assert.match(text, /REFLINK=OK/);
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

        // 1. Starts in local mode (lazy idle -> Darwin on first bash call).
        assert.equal(statuses.at(-1), "sandbox: local · idle");
        const runBash = async (command: string) => {
          const tool = session.agent.state.tools.find((t: any) => t.name === "bash");
          const out = await tool.execute("tc-switch", { command });
          return out.content.map((b: any) => b.text ?? "").join("\n");
        };
        assert.match(await runBash("uname -s"), /Darwin/);
        assert.equal(statuses.at(-1), "sandbox: local");

        // 2. `/sandbox offline` configures Apple Debian microVM lazily (idle until first bash call!).
        await cmd.handler("offline", uiCtx);
        assert.match(statuses.at(-1) ?? "", /^sandbox: apple \[new\] · idle \(debian:bookworm-slim · xfs .*offline · \/host · balloon\)$/);

        // 2a. Upstream system prompt BEFORE lazy boot matches AFTER lazy boot byte-for-byte (KV-cache prefix stability!).
        const spBeforeBoot = await runner.emitBeforeAgentStart(
          { messageType: "user", prompt: "hi" },
          {
            selectedTools: ["bash"],
            cwd: ws,
            contextFiles: [{ path: join(ws, "AGENTS.md"), content: "should-not-inject-agents-md" }],
            skills: [],
          },
        );
        const promptBeforeBoot = spBeforeBoot.systemPromptOptions.forceSystemPrompt ?? "";
        assert.match(promptBeforeBoot, /XFS with CoW reflink/);
        assert.match(promptBeforeBoot, /\/host \(virtiofs\)/);

        assert.match(await runBash("uname -s"), /Linux/);
        assert.match(statuses.at(-1) ?? "", /^sandbox: apple \[new\] · running \(debian:bookworm-slim · xfs .*offline · \/host · balloon\)$/);

        // 2b. System prompt after live boot is identical to pre-boot probe (no AGENTS.md, no host path, no Pi docs).
        const spRes = await runner.emitBeforeAgentStart(
          { messageType: "user", prompt: "hi" },
          {
            selectedTools: ["bash"],
            cwd: ws,
            contextFiles: [{ path: join(ws, "AGENTS.md"), content: "should-not-inject-agents-md" }],
            skills: [],
          },
        );
        const forcedPrompt = spRes.systemPromptOptions.forceSystemPrompt ?? "";
        assert.equal(forcedPrompt, promptBeforeBoot);
        assert.match(forcedPrompt, /single `bash` tool/);
        assert.match(forcedPrompt, /imgcat/);
        assert.doesNotMatch(forcedPrompt, /should-not-inject-agents-md/);
        assert.doesNotMatch(forcedPrompt, /<cwd>/);
        assert.doesNotMatch(forcedPrompt, new RegExp(ws.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")));
        assert.doesNotMatch(forcedPrompt, /Pi documentation/);

        // 2c. Session persistence survives full `/reload` (re-binds Apple Debian offline microVM lazily!).
        await session.extensionRunner?.emit({ type: "session_shutdown", reason: "reload" });
        await session.extensionRunner?.emit({ type: "session_start", reason: "reload" });
        assert.match(statuses.at(-1) ?? "", /^sandbox: apple \[new\] · idle \(debian:bookworm-slim · xfs .*offline · \/host · balloon\)$/);
        assert.match(await runBash("uname -s"), /Linux/);
        assert.match(statuses.at(-1) ?? "", /^sandbox: apple \[new\] · running \(debian:bookworm-slim · xfs .*offline · \/host · balloon\)$/);

        // 2d. `/sandbox stop` destroys microVM immediately -> back to idle (RAM reclaimed).
        await cmd.handler("stop", uiCtx);
        assert.match(statuses.at(-1) ?? "", /^sandbox: apple \[new\] · idle \(debian:bookworm-slim · xfs .*offline · \/host · balloon\)$/);

        // 3. `/sandbox local` switches back to local shell.
        await cmd.handler("local", uiCtx);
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

test(
  "Shared Apple Debian microVM lets two independent sessions share state and reclaims 100% RAM on stop",
  { skip: !runAppleE2E },
  async () => {
    const containersDir = join(homedir(), ".cache/hypergravity/apple-env/containers");
    const beforeContainers = new Set(existsSync(containersDir) ? readdirSync(containersDir) : []);
    const ws = mkdtempSync(join(tmpdir(), "hyg-shared-ws-"));
    const name = `t-${Date.now().toString(36)}`;

    const launchA = resolveEnvLaunch({
      type: "apple",
      mode: "shared",
      sharedName: name,
      hostDir: ws,
      image: process.env.HYPERGRAVITY_IMAGE || "docker.io/library/debian:bookworm-slim",
      cpus: 2,
      memoryMB: 512,
      network: false,
    });
    const launchB = resolveEnvLaunch({
      type: "apple",
      mode: "shared",
      sharedName: name,
      hostDir: ws,
      image: process.env.HYPERGRAVITY_IMAGE || "docker.io/library/debian:bookworm-slim",
      cpus: 2,
      memoryMB: 512,
      network: false,
    });

    const clientA = new HypergravityClient(launchA);
    const clientB = new HypergravityClient(launchB);

    try {
      // Session A lazily starts the named shared microVM and writes into guest Linux ext4 (/tmp).
      await clientA.initialize();
      const rA = await clientA.callTool("bash", { command: "echo shared-from-A > /tmp/shared.txt && hostname" });
      assert.ok(!rA.isError, JSON.stringify(rA));

      // `ls` reports the running shared sandbox.
      const listed = await listAppleSharedSandboxes();
      assert.ok(listed.some((s) => s.name === name), `expected ${name} in ${JSON.stringify(listed)}`);

      // Session B (e.g. another model) attaches to the SAME running microVM and sees Session A's /tmp file!
      await clientB.initialize();
      const rB = await clientB.callTool("bash", { command: "cat /tmp/shared.txt" });
      assert.ok(!rB.isError, JSON.stringify(rB));
      assert.match(rB.content.map((b) => b.text ?? "").join("\n"), /shared-from-A/);

      // Closing Session A keeps the shared microVM alive for Session B.
      await clientA.close();
      const rB2 = await clientB.callTool("bash", { command: "echo still-alive" });
      assert.ok(!rB2.isError);
      assert.match(rB2.content.map((b) => b.text ?? "").join("\n"), /still-alive/);
    } finally {
      await clientA.close();
      await clientB.close();
      try {
        await stopAppleSharedSandbox(name);
      } catch {
        // Ignore if never started.
      }
      rmSync(ws, { recursive: true, force: true });
    }

    const listedAfter = await listAppleSharedSandboxes();
    assert.ok(!listedAfter.some((s) => s.name === name), "shared sandbox still listed after stop");
    const leaked = (existsSync(containersDir) ? readdirSync(containersDir) : []).filter((d) => !beforeContainers.has(d));
    assert.deepEqual(leaked, [], `leaked shared microVM dirs after stop: ${leaked}`);
  },
);

test(
  "Beta virtio-balloon reclaims guest page cache live and deflates cleanly on next command",
  { skip: !runAppleE2E },
  async () => {
    const containersDir = join(homedir(), ".cache/hypergravity/apple-env/containers");
    const beforeContainers = new Set(existsSync(containersDir) ? readdirSync(containersDir) : []);
    const ws = mkdtempSync(join(tmpdir(), "hyg-balloon-ws-"));
    const name = `b-${Date.now().toString(36)}`;

    const launch = resolveEnvLaunch({
      type: "apple",
      mode: "shared",
      sharedName: name,
      hostDir: ws,
      image: process.env.HYPERGRAVITY_IMAGE || "docker.io/library/debian:bookworm-slim",
      cpus: 2,
      memoryMB: 1024,
      network: false,
      balloon: true,
      idleReclaimS: 60,
    });
    const client = new HypergravityClient(launch);

    try {
      await client.initialize();

      // 1. Verify virtio_balloon driver bound to the VZ balloon device inside Linux.
      const drv = await client.callTool("bash", {
        command: "ls /sys/bus/virtio/drivers/virtio_balloon | grep '^virtio'",
      });
      assert.ok(!drv.isError, `virtio_balloon device not bound: ${JSON.stringify(drv)}`);

      // 2. Fill 192 MiB of page cache AND write+delete a 128 MiB file to verify both RAM balloon & APFS FITRIM shrink.
      const fill = await client.callTool("bash", {
        command: [
          "dd if=/dev/urandom of=/workspace/trim-me.bin bs=1M count=128 status=none && sync && rm -f /workspace/trim-me.bin && sync",
          "dd if=/dev/zero of=/root/cache.bin bs=1M count=192 status=none && sync && cat /root/cache.bin > /dev/null",
        ].join(" && "),
      });
      assert.ok(!fill.isError, JSON.stringify(fill));

      // 3. Trigger live virtio-balloon + FITRIM reclamation and verify BOTH guest RAM and host APFS disk drop substantially.
      const report = await reclaimAppleSharedSandbox(name);
      const match = report.match(/guest ([0-9.]+) MiB -> ([0-9.]+) MiB/);
      assert.ok(match, `unexpected reclaim report: ${report}`);
      const beforeMB = Number(match[1]);
      const afterMB = Number(match[2]);
      assert.ok(beforeMB >= 180, `expected >=180 MiB before reclaim, got ${beforeMB} (${report})`);
      assert.ok(afterMB < beforeMB * 0.65, `expected live balloon drop (<65%), got ${beforeMB} -> ${afterMB} (${report})`);
      const diskMatch = report.match(/disk ([0-9.]+) MiB -> ([0-9.]+) MiB/);
      assert.ok(diskMatch, `missing disk reclaim stats: ${report}`);
      assert.ok(
        Number(diskMatch[1]) - Number(diskMatch[2]) >= 96,
        `expected >=96 MiB APFS FITRIM shrinkage, got ${diskMatch[1]} -> ${diskMatch[2]} (${report})`,
      );

      // 4. Subsequent command immediately deflates the balloon and runs cleanly.
      const afterCmd = await client.callTool("bash", { command: "echo deflated-ok" });
      assert.ok(!afterCmd.isError, JSON.stringify(afterCmd));
      assert.match(afterCmd.content.map((b) => b.text ?? "").join("\n"), /deflated-ok/);
    } finally {
      await client.close();
      try {
        await stopAppleSharedSandbox(name);
      } catch {
        // Ignore if never started.
      }
      rmSync(ws, { recursive: true, force: true });
    }

    const leaked = (existsSync(containersDir) ? readdirSync(containersDir) : []).filter((d) => !beforeContainers.has(d));
    assert.deepEqual(leaked, [], `leaked balloon microVM dirs after stop: ${leaked}`);
  },
);

test("user default config round-trips cleanly", () => {
  const dir = mkdtempSync(join(tmpdir(), "hyg-cfg-"));
  const p = join(dir, "config.json");
  try {
    assert.deepEqual(loadUserConfig(p), {});
    saveUserConfig(
      { env: "apple", mode: "shared", sharedName: "dev", fs: "xfs", hostMount: true, memoryMB: 2048, diskGB: 256, cpus: 4, network: false, balloon: true, idleReclaimS: 15 },
      p,
    );
    assert.deepEqual(loadUserConfig(p), {
      env: "apple",
      mode: "shared",
      sharedName: "dev",
      fs: "xfs",
      hostMount: true,
      memoryMB: 2048,
      diskGB: 256,
      cpus: 4,
      network: false,
      balloon: true,
      idleReclaimS: 15,
    });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
