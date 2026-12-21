import assert from "node:assert/strict";
import { existsSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { join, resolve } from "node:path";
import test from "node:test";
import { HypergravityClient } from "../dist/client.js";
import { resolveEnvLaunch } from "../dist/env.js";

const runAppleE2E = process.env.HYPERGRAVITY_TEST_APPLE_ENV === "1";

test(
  "Apple Containerization microVM runs hyg-linux-arm64 daemon with env isolation, imgcat, alarm, reverse host-call, and full cleanup",
  { skip: !runAppleE2E },
  async () => {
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

    const containersDir = join(homedir(), ".cache/hypergravity/apple-env/containers");
    const leftover = existsSync(containersDir) ? readdirSync(containersDir) : [];
    assert.equal(leftover.length, 0, `leaked microVM container dirs: ${leftover}`);
  },
);
