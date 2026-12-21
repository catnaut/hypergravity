/**
 * KV-cache-preserving compaction for Pi 1.10.0+.
 *
 * Pi's built-in compaction replaces the live system prompt with SUMMARIZATION_SYSTEM_PROMPT
 * and flattens the conversation into `<conversation>`, dropping prompt cache hits to 0%.
 *
 * This handler preserves the exact live `buildSessionProjection()` prefix (system prompt,
 * declared tools, `sessionId`, and prior messages), appending ONLY a trailing user checkpoint
 * message so compaction achieves ~100% KV-cache reuse.
 *
 * On any error or missing summary, it logs to stderr and returns `{ cancel: true }` — NEVER
 * silently falling back to Pi's default prefix-destroying compaction.
 */

import { convertToLlm } from "@earendil-works/pi-coding-agent";

export const CACHED_COMPACTION_MARKER = "CONTEXT COMPACTION CHECKPOINT";

const CACHED_COMPACTION_PROMPT = `${CACHED_COMPACTION_MARKER} — DO NOT CALL ANY TOOLS.

Stop the current workflow momentarily and write a structured handoff checkpoint summary of the ENTIRE conversation above so the next turn can continue seamlessly without losing technical details.

Rules:
- Do NOT invoke any tool or function call. Respond with plain Markdown text ONLY.
- Preserve exact file paths, symbol/function names, line numbers, error codes, git commits, test results, and user constraints.
- Be concise and factual; do not omit critical findings or open tasks.

Use this EXACT structure:

## Goal
[What is the user trying to accomplish?]

## Constraints & Preferences
- [Explicit constraints, guardrails, or preferences mentioned]

## Progress
### Done
- [x] [Completed items with exact file paths / symbols / results]

### In Progress
- [ ] [Unfinished work]

### Blocked
- [Blockers or "(none)"]

## Key Decisions
- **[Decision]**: [Brief rationale]

## Next Steps
1. [Ordered next actions]

## Critical Context
- [Exact paths, symbol names, numbers, invariants, or error messages needed to continue]`;

const CACHED_UPDATE_COMPACTION_PROMPT = `${CACHED_COMPACTION_MARKER} (UPDATE) — DO NOT CALL ANY TOOLS.

Update the checkpoint summary for the ENTIRE conversation above (incorporating both the earlier summary and all subsequent turns) so the next turn can continue seamlessly.

Rules:
- Do NOT invoke any tool or function call. Respond with plain Markdown text ONLY.
- Preserve all still-relevant facts, decisions, exact file paths, symbol names, line numbers, and error messages.
- Move completed items from "In Progress" to "Done" and update "Next Steps".

Use this EXACT structure:

## Goal
## Constraints & Preferences
## Progress
### Done
### In Progress
### Blocked
## Key Decisions
## Next Steps
## Critical Context`;

function extractResponseText(response: any): string {
  if (!Array.isArray(response?.content)) return "";
  return response.content
    .filter((b: any) => b?.type === "text" && typeof b.text === "string")
    .map((b: any) => b.text)
    .join("\n")
    .trim();
}

/**
 * Direct `session_before_compact` handler for Pi 1.10.0+.
 * Always returns `{ compaction }` on success or `{ cancel: true }` on failure (never `undefined`).
 */
export async function runCachedCompaction(
  ev: any,
  ctx: any,
): Promise<{ compaction?: Record<string, unknown>; cancel?: boolean }> {
  const cancelWithLog = (reason: string) => {
    process.stderr.write(
      `hypergravity: cached compaction aborted (${reason}); refusing to fall back to prefix-breaking default compaction\n`,
    );
    return { cancel: true };
  };

  try {
    const { preparation, customInstructions, signal } = ev ?? {};
    if (!preparation || signal?.aborted) return { cancel: true };

    const { firstKeptEntryId, tokensBefore, previousSummary } = preparation;
    const model = ctx?.model;
    const sessionManager = ctx?.sessionManager;
    if (!model || !sessionManager) {
      return cancelWithLog("missing_model_or_session");
    }

    const projection = sessionManager.buildSessionProjection();
    let liveLlmMessages = convertToLlm(projection.messages);
    const sysIdx = liveLlmMessages.findIndex((m: any) => m?.role === "system");
    if (sysIdx < 0 || !liveLlmMessages.some((m: any) => m?.role !== "system")) {
      return cancelWithLog("missing_live_prefix_messages");
    }
    if (typeof ctx?.getSystemPrompt === "function") {
      const liveSys = ctx.getSystemPrompt();
      if (typeof liveSys === "string" && liveSys.length > 0) {
        const curSys: any = liveLlmMessages[sysIdx];
        const syncedSys = {
          role: "system" as const,
          content: liveSys,
          ...(curSys?.toolsAdded ? { toolsAdded: curSys.toolsAdded } : {}),
          timestamp: curSys?.timestamp ?? Date.now(),
        };
        liveLlmMessages = [syncedSys, ...liveLlmMessages.filter((m: any) => m?.role !== "system")];
      }
    }

    let instruction = previousSummary ? CACHED_UPDATE_COMPACTION_PROMPT : CACHED_COMPACTION_PROMPT;
    if (customInstructions) {
      instruction += `\n\nAdditional focus from user: ${customInstructions}`;
    }

    const compactContext = {
      messages: [
        ...liveLlmMessages,
        { role: "user", content: [{ type: "text", text: instruction }], timestamp: Date.now() },
      ],
    };

    const thinkingLevel = ctx?.thinkingLevel;
    const streamOptions: Record<string, unknown> = {
      ...(model.reasoning && thinkingLevel && thinkingLevel !== "off" ? { reasoning: thinkingLevel } : {}),
      sessionId: sessionManager.getSessionId(),
      signal,
    };

    const stream = await ctx.modelRegistry.streamSimple(model, compactContext, streamOptions);
    const response = await stream.result();
    if (signal?.aborted || response?.stopReason === "aborted") return { cancel: true };

    const hasToolCall = Array.isArray(response?.content) && response.content.some((b: any) => b?.type === "toolCall");
    if (response?.stopReason === "toolUse" || hasToolCall) {
      return cancelWithLog("unexpected_tool_call_in_compaction");
    }

    const text = extractResponseText(response);
    if (response?.stopReason === "error" || response?.stopReason === "length" || !text) {
      return cancelWithLog(
        response?.stopReason === "error" ? (response.errorMessage ?? "error") : (response?.stopReason ?? "empty_text"),
      );
    }

    return {
      compaction: {
        summary: text,
        firstKeptEntryId,
        tokensBefore,
        usage: response.usage,
        details: { cacheFriendly: true },
      },
    };
  } catch (err) {
    return cancelWithLog(err instanceof Error ? err.message : String(err));
  }
}
