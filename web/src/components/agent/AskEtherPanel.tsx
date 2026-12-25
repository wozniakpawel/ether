/**
 * The Ask Ether transcript and composer, loaded lazily by AskEther.tsx.
 */
import {
  type AgentApprovalRequestLabels,
  type AgentMessage,
  type AgentPanelLabels,
  type AgentSecretRequestLabels,
} from "@braedonsaunders/appkit-ai/react";
import { useEffect, useMemo, useRef, useState } from "react";
import { Button } from "@braedonsaunders/appkit-ui";
import { t } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { useRegistry } from "../../lib/extend";
import { humanizeToolName, registrySuggestions, toolLabelsFromDescriptors } from "./agentApi";
import EtherAgentPanel from "./EtherAgentPanel";
import "./ask-ether-panel.css";

const KNOWN_TOOLS = [
  "server_status",
  "health_details",
  "playback_history",
  "resolve_trace",
  "release_health",
  "logs_tail",
  "catalog_search",
  "title_details",
  "collection_list",
  "collection_preview",
  "collection_draft",
  "livetv_channels",
  "sources_list",
  "plugins_list",
  "plugin_health",
  "approval_status",
  "navigate",
  "collection_create_from_prompt",
  "release_blocklist",
  "release_pin",
  "quality_profiles",
  "quality_order_set",
  "format_scores_set",
  "rule_add",
  "source_add_stremio",
  "source_add_m3u",
  "frontend_enable",
  "plugin_enable",
  "server_restart",
];

/** Page defaults used until WS1d serves agentSuggestion command descriptors. */
function defaultSuggestion(route: string): string {
  if (route.startsWith("/releases")) return t("Why did this title pick this release?");
  if (route.startsWith("/livetv")) return t("Which channels are failing?");
  if (route.startsWith("/sources")) return t("Add a plugin from Stremio");
  return t("What needs my attention?");
}

/** Types text into the panel's composer and presses Enter, as the owner would. */
function submitComposer(root: HTMLElement | null, text: string): boolean {
  const box = root?.querySelector("textarea");
  if (!box) return false;
  Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")?.set?.call(box, text);
  box.dispatchEvent(new Event("input", { bubbles: true }));
  box.focus();
  requestAnimationFrame(() =>
    box.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true })),
  );
  return true;
}

/**
 * The panel plus its registry-driven suggestions and tool titles. It only
 * mounts while the drawer is open (AppKit's Drawer unmounts its body on
 * close), so the top bar never fetches the registry on pages where the
 * owner never opens Ask Ether.
 */
export default function AskEtherPanel({
  route,
  messages,
  labels,
  approvalRequestLabels,
  secretRequestLabels,
  canChat = true,
  send,
  onDecideApprovalRequest,
  onSubmitSecretRequest,
  hasOlderMessages,
  onLoadOlderMessages,
  prefill,
  onPrefilled,
}: {
  route: string;
  messages: AgentMessage[];
  labels: Partial<AgentPanelLabels>;
  approvalRequestLabels: Partial<AgentApprovalRequestLabels>;
  secretRequestLabels: Partial<AgentSecretRequestLabels>;
  canChat?: boolean;
  send: (prompt: string, signal: AbortSignal) => Promise<Response>;
  onDecideApprovalRequest: (
    approvalId: string,
    decision: "approved" | "rejected",
    note?: string,
  ) => Promise<void>;
  onSubmitSecretRequest: (requestId: string, value: string) => Promise<void>;
  hasOlderMessages: boolean;
  onLoadOlderMessages: () => Promise<void>;
  /** A question to send as soon as the composer is ready. */
  prefill?: string;
  onPrefilled?: () => void;
}) {
  const panel = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!canChat || !prefill) return;
    let tries = 0;
    let timer = 0;
    const attempt = () => {
      if (submitComposer(panel.current, prefill) || ++tries > 40) onPrefilled?.();
      else timer = window.setTimeout(attempt, 50);
    };
    attempt();
    return () => window.clearTimeout(timer);
  }, [canChat, prefill, onPrefilled]);
  const [retryPrompt, setRetryPrompt] = useState("");
  const sendWithRetry = async (prompt: string, signal: AbortSignal) => {
    setRetryPrompt("");
    try {
      const response = await send(prompt, signal);
      if (!response.ok || !response.body) {
        setRetryPrompt(prompt);
        return response;
      }
      const decoder = new TextDecoder();
      const encoder = new TextEncoder();
      let pending = "";
      const body = response.body.pipeThrough(
        new TransformStream<Uint8Array, Uint8Array>({
          transform(chunk, controller) {
            pending += decoder.decode(chunk, { stream: true });
            const lines = pending.split("\n");
            pending = lines.pop() ?? "";
            for (const line of lines) {
              let output = line;
              if (line.startsWith("data: {")) {
                try {
                  const event = JSON.parse(line.slice(6));
                  if (event.type === "error") {
                    // The SDK may stop reading on an error chunk.
                    if (!signal.aborted) setRetryPrompt(prompt);
                    if (event.errorText === "Ether couldn't save this reply.") {
                      event.errorText = t("Ether couldn't save this reply.");
                      output = `data: ${JSON.stringify(event)}`;
                    }
                  }
                } catch {
                  /* Pass through a non-JSON SSE line. */
                }
              }
              controller.enqueue(encoder.encode(output + "\n"));
            }
          },
          flush(controller) {
            pending += decoder.decode();
            if (pending) controller.enqueue(encoder.encode(pending));
          },
        }),
      );
      return new Response(body, { status: response.status, headers: response.headers });
    } catch (error) {
      if (!signal.aborted) setRetryPrompt(prompt);
      throw error;
    }
  };
  const { locale } = useLocale();
  const { descriptors } = useRegistry("command", "tool");

  const suggestions = useMemo(() => {
    if (route === "/livetv/channel-builder") return [];
    const fromRegistry = registrySuggestions(
      descriptors.filter((d) => d.kind === "command"),
      route,
    );
    const fallback = defaultSuggestion(route);
    const out = [...fromRegistry];
    if (!out.includes(fallback)) out.push(fallback);
    return out.slice(0, 4);
    // locale re-renders the fallback copy in the active language.
  }, [descriptors, route, locale]);

  const toolLabels = useMemo(() => {
    const humanized: Record<string, string> = {};
    for (const name of KNOWN_TOOLS) humanized[name] = t(humanizeToolName(name));
    return {
      ...humanized,
      livetv_channel_apply: t("Apply channel"),
      look_draft: t("Draft a style"),
      tool_result_read: t("Read more of a result"),
      ...toolLabelsFromDescriptors(descriptors.filter((d) => d.kind === "tool")),
    };
  }, [descriptors, locale]);

  // The Drawer already renders the 'Ask Ether' title bar and options menu,
  // and AppKit's AgentPanel has no prop to omit its own <header>.
  return (
    <div
      ref={panel}
      className="ask-ether-panel flex min-h-0 flex-1 flex-col [&>div>header]:hidden [&_section[aria-label]_dl_dd]:whitespace-pre-line"
    >
      <EtherAgentPanel
        enabled={canChat}
        initialMessages={messages}
        suggestions={suggestions}
        labels={labels}
        approvalRequestLabels={approvalRequestLabels}
        secretRequestLabels={secretRequestLabels}
        toolLabels={toolLabels}
        send={canChat ? sendWithRetry : undefined}
        composerActions={
          retryPrompt ? (
            <Button
              variant="outline"
              size="sm"
              onClick={() => void submitComposer(panel.current, retryPrompt)}
            >
              {t("Try again")}
            </Button>
          ) : undefined
        }
        onDecideApprovalRequest={onDecideApprovalRequest}
        onSubmitSecretRequest={onSubmitSecretRequest}
        hasOlderMessages={hasOlderMessages}
        onLoadOlderMessages={onLoadOlderMessages}
      />
    </div>
  );
}
