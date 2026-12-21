/**
 * KV-cache-preserving compaction for Pi 1.10.0+.
 *
 * Pi's built-in compaction replaces the live system prompt with SUMMARIZATION_SYSTEM_PROMPT
 * and flattens the conversation into `<conversation>`, dropping prompt cache hits to 0%.
 *
 * This handler preserves the exact live prefix (system prompt, active tool declarations,
 * `sessionId`, and prior messages), appending ONLY a trailing user checkpoint message so
 * compaction itself reuses ~100% KV-cache.
 *
 * On any error or missing summary, it logs to stderr and returns `{ cancel: true }` — NEVER
 * silently falling back to Pi's default prefix-destroying compaction.
 */

import { convertToLlm } from "@earendil-works/pi-coding-agent";

export const CACHED_COMPACTION_MARKER = "CONTEXT COMPACTION CHECKPOINT";

function buildCheckpointPrompt(isUpdate: boolean, customInstructions?: string): string {
  const header = isUpdate
    ? `${CACHED_COMPACTION_MARKER} (UPDATE) — DO NOT CALL ANY TOOLS.`
    : `${CACHED_COMPACTION_MARKER} — DO NOT CALL ANY TOOLS.`;
  const base = `${header}

Write a concise, factual Markdown handoff checkpoint of the conversation above so the next turn can continue seamlessly without losing exact file paths, symbols, commands, errors, constraints, or decisions. Do NOT invoke any tool.

Sections: ## Goal, ## Constraints, ## Progress (Done / In Progress / Blocked), ## Key Decisions, ## Next Steps, ## Critical Context.`;
  return customInstructions ? `${base}\n\nAdditional focus: ${customInstructions}` : base;
}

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
  systemPromptOverride?: string,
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

    const liveSys =
      (typeof systemPromptOverride === "string" && systemPromptOverride.length > 0 ? systemPromptOverride : undefined) ??
      (typeof ctx?.getSystemPrompt === "function" ? ctx.getSystemPrompt() : undefined);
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

    const instruction = buildCheckpointPrompt(Boolean(previousSummary), customInstructions);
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
