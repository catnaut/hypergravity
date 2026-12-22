import assert from "node:assert/strict";
import { cpSync, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { resolve } from "node:path";
import test from "node:test";
import {
  CACHED_COMPACTION_MARKER,
  createHypergravityPiExtension,
  runCachedCompaction,
} from "../dist/index.js";

test("runCachedCompaction preserves exact live prefix and sessionId for KV-cache reuse", async () => {
  const livePrefix = [
    { role: "system", content: "You are a single-bash coding agent." },
    { role: "user", content: [{ type: "text", text: "Check git status" }] },
    { role: "assistant", content: [{ type: "text", text: "Checking now." }] },
  ];

  let capturedContext: any = null;
  let capturedOptions: any = null;

  const res = await runCachedCompaction(
    {
      branchEntries: [],
      preparation: {
        firstKeptEntryId: "entry-42",
        messagesToSummarize: livePrefix.slice(1),
        turnPrefixMessages: [],
        isSplitTurn: false,
        tokensBefore: 12345,
        previousSummary: undefined,
      },
    },
    {
      model: { provider: "openai", id: "test-model", reasoning: true },
      thinkingLevel: "low",
      sessionManager: {
        getSessionId: () => "sess-kv-1",
        buildSessionProjection: () => ({ messages: livePrefix }),
      },
      modelRegistry: {
        streamSimple: async (_model: any, context: any, options: any) => {
          capturedContext = context;
          capturedOptions = options;
          return {
            result: async () => ({
              stopReason: "stop",
              content: [{ type: "text", text: "## Goal\nKeep KV cache hot." }],
              usage: { input: 100, output: 20, cacheRead: 95 },
            }),
          };
        },
      },
    },
  );

  assert.ok(capturedContext, "expected streamSimple to be called");
  assert.equal(capturedContext.messages.length, livePrefix.length + 1);
  assert.deepEqual(capturedContext.messages.slice(0, livePrefix.length), livePrefix);
  const appended = capturedContext.messages[livePrefix.length];
  assert.equal(appended.role, "user");
  assert.match(appended.content[0].text, new RegExp(CACHED_COMPACTION_MARKER));
  assert.equal(capturedOptions.sessionId, "sess-kv-1");

  const comp = res.compaction as any;
  assert.equal(comp.firstKeptEntryId, "entry-42");
  assert.equal(comp.details.cacheFriendly, true);
  assert.equal(comp.summary, "## Goal\nKeep KV cache hot.");
});

test("runCachedCompaction uses explicit systemPromptOverride over stale Pi base prompt", async () => {
  const projectionMessages = [
    { role: "system", content: "pi default prompt", toolsAdded: [{ name: "bash", description: "hyg bash" }] },
    { role: "user", content: [{ type: "text", text: "hi" }] },
    { role: "assistant", content: [{ type: "text", text: "ok" }] },
  ];
  let captured: any = null;
  const res = await runCachedCompaction(
    { preparation: { firstKeptEntryId: "e-2", tokensBefore: 200 } },
    {
      model: { provider: "test-provider", id: "test-model" },
      getSystemPrompt: () => "stale pi base prompt with /Users/example",
      sessionManager: {
        getSessionId: () => "sess-sp",
        buildSessionProjection: () => ({ messages: projectionMessages }),
      },
      modelRegistry: {
        streamSimple: async (_m: any, ctx: any) => {
          captured = ctx;
          return { result: async () => ({ stopReason: "stop", content: [{ type: "text", text: "summary" }] }) };
        },
      },
    },
    "You are a coding agent with a single `bash` tool.\n\nRun a bash command.",
  );
  assert.ok(res.compaction);
  assert.equal(captured.messages[0].role, "system");
  assert.equal(captured.messages[0].content, "You are a coding agent with a single `bash` tool.\n\nRun a bash command.");
  assert.deepEqual(captured.messages[0].toolsAdded, [{ name: "bash", description: "hyg bash" }]);
});

test("runCachedCompaction cancels instead of falling back when model attempts a tool call", async () => {
  const res = await runCachedCompaction(
    {
      branchEntries: [],
      preparation: {
        firstKeptEntryId: "e-1",
        messagesToSummarize: [],
        turnPrefixMessages: [],
        isSplitTurn: false,
        tokensBefore: 100,
        fileOps: { read: new Set<string>(), edited: new Set<string>(), written: new Set<string>() },
      },
    },
    {
      model: { provider: "openai", id: "test-model" },
      sessionManager: {
        getSessionId: () => "sess-kv-2",
        buildSessionProjection: () => ({
          messages: [
            { role: "system", content: "sys" },
            { role: "user", content: [{ type: "text", text: "hi" }] },
          ],
        }),
      },
      modelRegistry: {
        streamSimple: async () => ({
          result: async () => ({
            stopReason: "toolUse",
            content: [{ type: "toolCall", id: "bad", name: "bash", arguments: { command: "ls" } }],
          }),
        }),
      },
    },
  );

  assert.deepEqual(res, { cancel: true });
});

test("native Pi extension sets activeTools to bash, defaults sequential, and never falls back on compaction error", async () => {
  let onMsg: ((line: string) => void) | undefined;
  let closed = false;
  const transport = {
    onMessage: (cb: (line: string) => void) => {
      onMsg = cb;
    },
    onClose: () => {},
    send: (line: string) => {
      const req = JSON.parse(line);
      if (req.method === "initialize") {
        onMsg?.(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { protocolVersion: "2025-11-25" } }));
      } else if (req.method === "tools/list") {
        onMsg?.(
          JSON.stringify({
            jsonrpc: "2.0",
            id: req.id,
            result: { tools: [{ name: "bash", description: "Run bash", inputSchema: { type: "object" } }] },
          }),
        );
      }
    },
    close: async () => {
      closed = true;
    },
  };

  const { factory } = await createHypergravityPiExtension({ transport });
  const tools: any[] = [];
  let activeTools: string[] | null = null;
  const handlers = new Map<string, (...args: any[]) => any>();
  factory({
    registerTool: (t: any) => tools.push(t),
    setActiveTools: (names: string[]) => {
      activeTools = names;
    },
    on: (ev: string, fn: (...args: any[]) => any) => handlers.set(ev, fn),
  });

  // 1. executionMode defaults to "sequential" and session_start restricts active tools to ["bash"].
  assert.equal(tools[0]?.executionMode, "sequential");
  handlers.get("session_start")?.();
  assert.deepEqual(activeTools, ["bash"]);

  // 2. session_before_compact uses real Pi 1.10.0 exports and NEVER returns undefined on failure.
  const compactHandler = handlers.get("session_before_compact");
  assert.ok(compactHandler);
  const failRes = await compactHandler(
    { branchEntries: [], preparation: {} },
    { sessionManager: { getSessionId: () => "s1" } },
  );
  assert.deepEqual(failRes, { cancel: true });

  // 3. session_shutdown unconditionally closes HypergravityClient (prevents leaks on reload/new/fork).
  const shutdownHandler = handlers.get("session_shutdown");
  assert.ok(shutdownHandler);
  await shutdownHandler({ reason: "reload" });
  assert.equal(closed, true);
});

test("real Pi 1.10.0 loads standalone TS extension without node_modules, runs bash and cached compaction", async () => {
  const piPkg: any = await import("@earendil-works/pi-coding-agent");
  const repoRoot = resolve(import.meta.dirname, "../../..");
  const binary = resolve(repoRoot, "dist/bin/hyg");
  const agentDir = mkdtempSync(resolve(tmpdir(), "hypergravity-pi-agent-"));
  // Copy ONLY src/ + package.json into an isolated dir with NO node_modules to test standalone `pi install`.
  const isolatedExtDir = mkdtempSync(resolve(tmpdir(), "hypergravity-pi-isolated-"));

  try {
    cpSync(resolve(import.meta.dirname, "../src"), resolve(isolatedExtDir, "src"), { recursive: true });
    cpSync(resolve(import.meta.dirname, "../package.json"), resolve(isolatedExtDir, "package.json"));
    const extPath = resolve(isolatedExtDir, "src/extension.ts");

    const services = await piPkg.createAgentSessionServices({
      cwd: repoRoot,
      agentDir,
      resourceLoaderOptions: {
        noExtensions: true,
        noSkills: true,
        noPromptTemplates: true,
        noThemes: true,
        additionalExtensionPaths: [extPath],
      },
      extensionFlagValues: new Map<string, boolean | string>([
        ["sandbox-bin", binary],
        ["sandbox-args", "--no-meter"],
        ["sandbox-parallel", true],
      ]),
    });

    const { session } = await piPkg.createAgentSessionFromServices({
      services,
      sessionManager: piPkg.SessionManager.inMemory(repoRoot),
    });

    try {
      await session.bindExtensions({});
      // 1. Active tools restricted to ["bash"].
      assert.deepEqual(session.getActiveToolNames(), ["bash"]);

      // 2. Registered bash tool reflects --hyg-parallel and executes against hyg daemon with --no-meter.
      const bashTool = session.agent.state.tools.find((t: any) => t.name === "bash");
      assert.ok(bashTool, "expected bash tool to be registered");
      assert.equal(bashTool.executionMode, "parallel");

      const out = await bashTool.execute("tc-real-1", { command: "echo pi-real-ok" });
      const text = out.content.map((b: any) => b.text ?? "").join("\n");
      assert.match(text, /pi-real-ok/);
      assert.doesNotMatch(text, /\[exit=0/);

      // 3. Static import of @earendil-works/pi-coding-agent resolves cleanly in isolated install (zero node_modules!).
      const livePrefix = [
        { role: "system", content: "You are a single-bash coding agent." },
        { role: "user", content: [{ type: "text", text: "Hello" }] },
      ];
      let compactOut: any = null;
      const runner = session.extensionRunner!;
      const handlers = runner.extensions.flatMap((e: any) => e.handlers.get("session_before_compact") ?? []);
      assert.equal(handlers.length, 1);
      compactOut = await handlers[0](
        {
          branchEntries: [],
          preparation: {
            firstKeptEntryId: "e-iso",
            tokensBefore: 500,
            fileOps: { read: new Set<string>(), edited: new Set<string>(), written: new Set<string>() },
          },
        },
        {
          model: { provider: "openai", id: "test-model" },
          sessionManager: {
            getSessionId: () => "sess-isolated",
            buildSessionProjection: () => ({ messages: livePrefix }),
          },
          modelRegistry: {
            streamSimple: async () => ({
              result: async () => ({
                stopReason: "stop",
                content: [{ type: "text", text: "## Goal\nIsolated compaction works!" }],
              }),
            }),
          },
        },
      );
      assert.ok(compactOut?.compaction, `isolated compaction failed: ${JSON.stringify(compactOut)}`);
      assert.match(compactOut.compaction.summary, /Isolated compaction works!/);
    } finally {
      await session.extensionRunner?.emit({ type: "session_shutdown", reason: "quit" });
      session.dispose();
    }
  } finally {
    rmSync(agentDir, { recursive: true, force: true });
    rmSync(isolatedExtDir, { recursive: true, force: true });
  }
});
