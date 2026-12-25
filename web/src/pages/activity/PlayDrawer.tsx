import { configuredUploadBudgetLabel } from "./UploadBudget";
import { Badge, Button, Switch, cn } from "@braedonsaunders/appkit-ui";
import {
  AlertCircle,
  AlertTriangle,
  ArrowRight,
  Bug,
  CheckCircle2,
  Info,
  XCircle,
} from "lucide-react";
import { Suspense, useEffect, useRef, useState, type ComponentProps } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { ActionMenu } from "../../components/ActionMenu";
import { Artwork } from "../../components/Artwork";
import { Meter } from "../../components/charts";
import { CopyButton } from "../../components/CopyButton";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Kpi } from "../../components/Kpi";
import { SubtabNav } from "../../components/layout";
import { LiveChannelArtwork, SessionArtwork } from "../../components/SessionArtwork";
import { getLocale, t, tn } from "../../i18n";
import { ADMIN_ROUTES, adminsCanOpen } from "../../lib/admins";
import { api, apiFetch } from "../../lib/api";
import {
  fixed,
  formatBitrate,
  formatBytes,
  formatDateTime,
  formatPercent,
  relativeTime,
} from "../../lib/format";
import type { TitleDetail } from "../../lib/contract";
import {
  channelLabel,
  playbackSourceLabel,
  decisionLabel as liveDecisionLabel,
  type NowPlaying as Stream,
} from "../../lib/health";
import { useAsync, useInterval } from "../../lib/hooks";
import { lazyComponent } from "../../lib/lazy";
import { qualityFallback } from "../../lib/quality-fallback";
import { releaseReasonLabel } from "../../lib/releases";
import { releaseTitleHref } from "../libraries/browser/releaseTitleHref";
import { itemGUID, openWebPlayer, preferredWebPlayer } from "../../lib/webPlayer";
import { TitleLink } from "../../components/TitleLink";
import { useAvailableWebPlayers } from "../../components/WatchButton";
import { trackLanguageName } from "../viewers/shared";
import { ToneValue } from "./ExperienceDrawer";
import { decisionReasonLabel, mp4InterleaveRemuxLabel, networkReasonLabel } from "./types";
import {
  activityMediaSubtitle,
  DASH,
  decisionLabel as historyDecisionLabel,
  failedReason,
  formatSeconds,
  formatViewingTime,
  reasonPhrase,
  startTone,
} from "./experience-format";
import { LiveProvider } from "./LiveProvider";
import { BadRelease, useCanBlockRelease } from "./BadRelease";
import { PlayerMessageDrawer, sendPlayerMessage } from "./PlayerMessage";
import type { PlayDetail, PlayTimeline, TimelineEntry, TimelineLevel } from "./types";

const ItemDrawer = lazyComponent(async () => ({
  default: (await import("../collections/CollectionItemDrawer")).CollectionItemDrawer,
}));

type OpenTitle = Pick<ComponentProps<typeof ItemDrawer>, "item" | "episode">;

/** What a play's title opens: a film itself, an episode its show at that episode. */
function titleTarget(media: TitleDetail): OpenTitle {
  if (media.type !== "episode" || media.itemRef || !media.showKey || media.season == null)
    return { item: media };
  return {
    item: { key: media.showKey, type: "show", title: media.showTitle || media.title },
    episode: { season: media.season, key: media.key },
  };
}

type PlayDrawerTab = "overview" | "timeline";

export const clockOf = (ms: number) => {
  const total = Math.max(0, Math.round(ms / 1000));
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const sec = String(total % 60).padStart(2, "0");
  return h ? `${h}:${String(m).padStart(2, "0")}:${sec}` : `${m}:${sec}`;
};

/** Offset from session start (`+0.0 s`, `+2.4 s`, `+1m 12.0s`). */
export function formatTimelineOffset(offsetMs: number): string {
  const sec = Math.max(0, offsetMs) / 1000;
  if (sec < 60) {
    return `+${sec.toFixed(1)} s`;
  }
  const mins = Math.floor(sec / 60);
  const rem = sec - mins * 60;
  return `+${mins}m ${rem.toFixed(1)}s`;
}

function levelIcon(entry: TimelineEntry) {
  switch (entry.level) {
    case "error":
      return <XCircle size={15} className="shrink-0 text-danger" aria-label={t("Error")} />;
    case "warn":
      return (
        <AlertTriangle size={15} className="shrink-0 text-warning" aria-label={t("Warning")} />
      );
    case "debug":
      return <Bug size={15} className="shrink-0 text-fg-subtle" aria-label={t("Diagnostic")} />;
    default:
      if (entry.kind === "completed") {
        return (
          <CheckCircle2 size={15} className="shrink-0 text-success" aria-label={t("Completed")} />
        );
      }
      return <Info size={15} className="shrink-0 text-info" aria-label={t("Info")} />;
  }
}

function levelTag(level: TimelineLevel): string {
  switch (level) {
    case "error":
      return "ERROR";
    case "warn":
      return "WARN";
    case "debug":
      return "DEBUG";
    default:
      return "INFO";
  }
}

function timelineMessage(entry: TimelineEntry) {
  if (entry.kind === "local_disk_wait") {
    const time = new Intl.NumberFormat(getLocale(), {
      style: "unit",
      unit: "second",
      unitDisplay: "long",
    }).format(Number(entry.detail));
    return t("Waited {time} for the disk", { time });
  }
  if (entry.kind === "picked_release") {
    return t("Release picked");
  }
  if (entry.kind === "provider_connection_refused") {
    const detail = entry.detail ?? "";
    const separator = detail.indexOf("|");
    if (separator > 0) {
      return t("{provider} is refusing connections from this server; Ether will retry at {time}", {
        provider: detail.slice(separator + 1),
        time: formatDateTime(detail.slice(0, separator)),
      });
    }
  }
  if (entry.kind === "usenet_check_missing") {
    return t("Usenet source was missing parts. The check took {seconds} s.", {
      seconds: fixed(Number(entry.detail ?? 0) / 1000, 2),
    });
  }
  if (entry.kind === "usenet_backup_added") {
    return t("Primary provider was too slow. Added backup providers.");
  }
  if (entry.kind === "usenet_backup_ineffective") {
    const [before, after] = (entry.detail ?? "").split("|");
    if (before && after) {
      return t(
        "Backup providers didn't help (shared bottleneck): {before} MB/s before, {after} MB/s after",
        { before: fixed(Number(before), 1), after: fixed(Number(after), 1) },
      );
    }
  }
  if (entry.kind === "usenet_primary_recovered") {
    return t("Returned to the primary provider.");
  }
  if (entry.kind === "request" && entry.message === "Playback requested") {
    return t("Playback requested");
  }
  if (entry.kind === "error" && entry.message === "Playback failed") {
    return t("Playback failed");
  }
  if (entry.kind === "vela_source_timing") {
    const [stage] = (entry.detail ?? "").split("|");
    switch (stage) {
      case "resolver":
      case "prepared_source_recheck":
      case "indexer_search":
        return t("Search");
      case "quality_replay":
        return t("Quality");
      case "open_and_probe":
      case "replay_source_fetch":
      case "alternate_source_fetch":
      case "alternate_open":
        return t("Open a source");
      default:
        return t("Source check");
    }
  }
  if (entry.kind === "hls_copy_step_down") {
    return t("Playback switched to a lower video quality");
  }
  if (entry.kind === "media_request") {
    return t("Media request");
  }
  if (entry.kind === "version_copy") {
    return t("Picked copy unavailable; playing another copy of the same version");
  }
  if (entry.kind === "preferred_debrid_hold") {
    return t("Waited for debrid sources (preferred)");
  }
  if (entry.kind === "read_ahead_gap") {
    return t("Found a gap ahead. Looking for another copy.");
  }
  if (entry.kind === "read_ahead_backup") {
    return t("Found another copy to try if playback needs it.");
  }
  if (entry.kind === "read_ahead_no_backup") {
    return t("Could not prepare another copy in advance.");
  }
  if (entry.kind === "audio_language_fallback") {
    const [wanted, subtitle] = (entry.detail ?? "").split("|");
    const audio = trackLanguageName(wanted ?? "");
    return subtitle
      ? t(
          "No release with {audio} audio found. Playing original audio with {subtitle} subtitles.",
          {
            audio,
            subtitle: trackLanguageName(subtitle),
          },
        )
      : t("No release with {audio} audio found. Playing original audio.", { audio });
  }
  return entry.kind === "damage_concealed" ? t("Usenet data gap concealed") : entry.message;
}

function conversionReason(kind: PlayDetail["reasonKind"] | undefined, detail = "") {
  if (kind === "mp4_interleave") return mp4InterleaveRemuxLabel();
  const why = kind && kind !== "other" ? reasonPhrase(kind, detail) : "";
  return why ? t("Converted because of {reason}", { reason: why }) : "";
}

function timelineDetail(entry: TimelineEntry) {
  if (entry.kind === "usenet_check_missing" || entry.kind === "local_disk_wait") {
    return "";
  }
  if (
    entry.kind === "source_selection" &&
    entry.detail === "Prefers Dolby Vision with HDR10 fallback"
  ) {
    return t("Prefers Dolby Vision with HDR10 fallback");
  }
  if (entry.kind === "hls_copy_step_down") {
    const [, goodput, pull, media] = (entry.detail ?? "").split("|").map(Number);
    const delivered = goodput && media && goodput < media ? goodput : pull;
    return delivered && media
      ? t("{delivered} MB/s received, {needed} MB/s needed", {
          delivered: fixed(delivered / 8000, 1),
          needed: fixed(media / 8000, 1),
        })
      : "";
  }
  if (entry.kind === "source_startup_timeout") {
    const [rule, received, read] = (entry.detail ?? "").split("|");
    if (received === undefined || read === undefined) return "";
    return rule === "stalled"
      ? t("The source stopped making progress. Received {received} bytes and read {read} bytes.", {
          received,
          read,
        })
      : t(
          "The source reached the startup time limit. Received {received} bytes and read {read} bytes.",
          {
            received,
            read,
          },
        );
  }
  if (entry.kind === "usenet_backup_added" || entry.kind === "usenet_primary_recovered") {
    const [delivered, needed] = (entry.detail ?? "").split("|");
    return delivered && needed
      ? t("{delivered} MB/s received, {needed} MB/s needed", {
          delivered: fixed(Number(delivered), 1),
          needed: fixed(Number(needed), 1),
        })
      : "";
  }
  if (
    !entry.detail ||
    entry.kind === "usenet_backup_ineffective" ||
    entry.kind === "audio_language_fallback" ||
    entry.kind === "provider_connection_refused"
  )
    return "";
  if (entry.kind === "vela_source_timing") {
    const [, elapsed] = entry.detail.split("|");
    return elapsed ? `${elapsed} ms` : "";
  }
  if (entry.kind === "source_selection") {
    switch (entry.detail) {
      case "This release was ready while other checks were still running.":
        return t("This release was ready while other checks were still running.");
      case "This release can play with less video processing.":
        return t("This release can play with less video processing.");
      case "Higher-ranked releases did not become ready in time.":
        return t("Higher-ranked releases did not become ready in time.");
      case "Higher-ranked releases did not pass their playback checks.":
        return t("Higher-ranked releases did not pass their playback checks.");
    }
    return qualityFallback(releaseReasonLabel(entry.detail));
  }
  return entry.kind === "read_ahead_gap"
    ? t("Around {position} in the video", { position: entry.detail })
    : qualityFallback(entry.detail);
}

function formatTimelineCopy(
  title: string,
  startedAt: Date | null,
  failureCause: string,
  timeline: PlayTimeline,
): string {
  const lines: string[] = [title];
  if (startedAt) {
    lines.push(`${t("Started")}: ${formatDateTime(startedAt)}`);
  }
  if (failureCause) {
    lines.push(`${t("Playback failed")}: ${failureCause}`);
  }
  lines.push("");
  for (const e of timeline.entries ?? []) {
    const kind = e.type === "log" ? " (log)" : "";
    const detail = timelineDetail(e);
    lines.push(
      `${formatTimelineOffset(e.offsetMs)} [${levelTag(e.level)}]${kind} ${timelineMessage(e)}${detail ? ` — ${detail}` : ""}`,
    );
  }
  return lines.join("\n");
}

/** Watched share, plus the read-ahead buffer when it runs past the playhead. */
export function progressLabel(progress: number, buffered: number) {
  return buffered > progress
    ? t("{watched} watched · {buffered} buffered", {
        watched: formatPercent(progress),
        buffered: formatPercent(buffered),
      })
    : t("{percent}% watched", { percent: Math.round(progress * 100) });
}

/** Source → output, or just the source when it's passed through unchanged. */
export function Flow({ from, to }: { from: string; to: string }) {
  if (!from && !to) return null;
  if (!to || to === from) return <>{from}</>;
  return (
    <span>
      <span className="text-fg-muted">{from || DASH}</span>
      <ArrowRight size={12} className="mx-1 inline text-fg-subtle" aria-label={t("becomes")} />
      <span>{to}</span>
    </span>
  );
}

/** Deep-linkable `?play=` query parameter shared by Overview, Now playing and History. */
export function usePlayParam(): [string | null, (id: string | null) => void] {
  const [params, setParams] = useSearchParams();
  const playId = params.get("play");
  const openPlay = (id: string | null) =>
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        if (id) next.set("play", id);
        else next.delete("play");
        return next;
      },
      { preventScrollReset: true },
    );
  return [playId, openPlay];
}

function Detail({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="grid grid-cols-1 gap-0.5 py-2 text-sm sm:grid-cols-[9rem_1fr] sm:gap-3">
      <dt className="text-fg-muted">{label}</dt>
      <dd className="min-w-0 break-words text-fg">{children}</dd>
    </div>
  );
}

const isStreamConverting = (s: Stream) =>
  s.decision === "transcode" || (s.decision === "copy" && !s.audioCopy);

function TimelinePanel({
  timeline,
  tl,
  showAll,
  hasFailure,
  failureRaw,
  failureCause,
}: {
  timeline: ReturnType<typeof useAsync<PlayTimeline | null>>;
  tl: PlayTimeline | null;
  showAll: boolean;
  hasFailure: boolean;
  failureRaw: string;
  failureCause: string;
}) {
  if (timeline.error && !tl) {
    return <ErrorPanel error={timeline.error} onRetry={() => void timeline.reload()} />;
  }
  if (!tl) {
    return <LoadingRows rows={4} />;
  }

  const entries = tl.entries ?? [];
  const visibleEntries = entries.filter(
    (entry) =>
      showAll || entry.type === "event" || entry.level === "warn" || entry.level === "error",
  );
  const hiddenCount = entries.length - visibleEntries.length;

  return (
    <div className="space-y-4">
      {hasFailure ? (
        <div
          role="alert"
          className="flex items-start gap-2.5 rounded-xl border border-danger/30 bg-danger/10 px-4 py-3 text-sm"
        >
          <AlertCircle size={16} className="mt-0.5 shrink-0 text-danger" aria-hidden="true" />
          <div className="min-w-0 space-y-0.5">
            <p className="font-medium text-danger">{t("Playback failed")}</p>
            <p className="break-words text-fg" title={failureRaw || undefined}>
              {failureCause}
            </p>
          </div>
        </div>
      ) : null}

      {entries.length === 0 ? (
        <div className="rounded-xl border border-border bg-surface px-4 py-6 text-center text-sm text-fg-muted">
          {t("No timeline was recorded for this play.")}
        </div>
      ) : (
        <section aria-label={t("Events and session logs")} className="space-y-4">
          <div>
            <h3 className="text-sm font-semibold text-fg">{t("Events and session logs")}</h3>
            {!showAll && hiddenCount > 0 ? (
              <p className="text-xs text-fg-muted">
                {tn(
                  hiddenCount,
                  "{count} routine log line hidden",
                  "{count} routine log lines hidden",
                )}
              </p>
            ) : tl.capped ? (
              <p className="text-xs text-fg-muted">{t("Showing opening and final entries")}</p>
            ) : null}
          </div>
          <div>
            {visibleEntries.length === 0 ? (
              <p className="text-sm text-fg-muted">
                {t("No warnings or errors were logged. Turn on Show all to inspect session logs.")}
              </p>
            ) : (
              <ol
                aria-label={t("Playback timeline")}
                className="relative ml-2 space-y-3 border-l border-border pl-4"
              >
                {visibleEntries.map((entry) => {
                  const isLog = entry.type === "log";
                  const message = timelineMessage(entry);
                  const detail = timelineDetail(entry);
                  const why = conversionReason(entry.reasonKind, entry.reasonDetail);
                  return (
                    <li key={entry.seq} className="relative text-sm">
                      <span
                        aria-hidden="true"
                        className="absolute -left-[1.35rem] top-1.5 h-2 w-2 rounded-full bg-border"
                      />
                      <div className="flex items-start gap-2.5">
                        <span className="mt-0.5">{levelIcon(entry)}</span>
                        <div className="min-w-0 flex-1 space-y-0.5">
                          <div className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
                            <span className="font-mono text-xs tabular-nums text-fg-subtle">
                              {formatTimelineOffset(entry.offsetMs)}
                            </span>
                            <span
                              title={message}
                              className={cn(
                                "min-w-0 max-w-full [overflow-wrap:anywhere]",
                                isLog
                                  ? "font-mono text-xs text-fg-muted"
                                  : entry.level === "error"
                                    ? "font-medium text-danger"
                                    : "font-medium text-fg",
                              )}
                            >
                              {message}
                            </span>
                          </div>
                          {why ? <p className="text-xs text-fg-muted">{why}</p> : null}
                          {detail ? (
                            <p
                              className="font-mono text-xs text-fg-muted [overflow-wrap:anywhere]"
                              title={detail}
                            >
                              {detail}
                            </p>
                          ) : null}
                        </div>
                      </div>
                    </li>
                  );
                })}
              </ol>
            )}
          </div>
        </section>
      )}
    </div>
  );
}

/**
 * One recorded or currently streaming play, opened from Overview, Activity › Now
 * playing, Activity › History, or a `?play=` link.
 */
export function PlayDrawer({
  id,
  session,
  showReleaseAvailability = false,
  onClose,
}: {
  id: string | null;
  session?: Stream | null;
  showReleaseAvailability?: boolean;
  onClose: () => void;
}) {
  const canOpenTitles = adminsCanOpen(useAppOptional()?.boot.admins, ADMIN_ROUTES, "/libraries");
  // Kept from the click on: a session can move to its next episode meanwhile.
  const [openTitle, setOpenTitle] = useState<OpenTitle | null>(null);
  const [messageOpen, setMessageOpen] = useState(false);
  const [tab, setTab] = useState<PlayDrawerTab>("overview");
  const [showAll, setShowAll] = useState(false);
  const [openingPlayer, setOpeningPlayer] = useState(false);
  const [playerFailure, setPlayerFailure] = useState<{ playId: string; item: string } | null>(null);
  const launchInFlight = useRef(false);
  const players = useAvailableWebPlayers();
  useEffect(() => {
    setTab("overview");
    setShowAll(false);
    setMessageOpen(false);
    setOpenTitle(null);
  }, [id]);

  const timelineId = tab === "timeline" ? id : null;
  const timeline = useAsync(
    (signal) =>
      timelineId
        ? apiFetch<PlayTimeline>(`/activity/plays/${encodeURIComponent(timelineId)}/timeline`, {
            signal,
          })
        : Promise.resolve(null),
    [],
    timelineId ?? "",
  );
  useInterval(() => void timeline.reload(), timelineId && session ? 5_000 : null);
  const tl = timeline.data && timeline.data.playId === timelineId ? timeline.data : null;

  const play = useAsync(
    (signal) =>
      id
        ? apiFetch<PlayDetail>(`/stats/plays/${encodeURIComponent(id)}`, { signal })
        : Promise.resolve(null),
    [id],
  );
  useInterval(() => void play.reload(), id && session ? 10_000 : null);

  const p = play.data && play.data.id === id ? play.data : null;
  const hasFailure = Boolean(tl?.failed || p?.failed || tl?.error || p?.error);
  const failureRaw = tl?.error || p?.error || "";
  const reason =
    p?.error && /^(?:context canceled|the app stopped waiting)$/i.test(failureRaw)
      ? p.error
      : failureRaw;
  const failureCause = hasFailure ? failedReason(reason, p?.attemptOutcome) : "";
  const live = id && session ? session : null;
  const isLivePlay = Boolean(
    live?.isLive ||
    live?.channelId ||
    live?.channelName ||
    live?.channelNumber ||
    p?.channelId ||
    p?.channelName ||
    p?.channelNumber,
  );
  const ratingKey = live?.ratingKey || p?.ratingKey;
  const titleKey =
    !isLivePlay && ratingKey && Number.isSafeInteger(ratingKey) && ratingKey > 0
      ? String(ratingKey)
      : !isLivePlay && live?.key && live.key !== "0"
        ? live.key
        : undefined;
  // Resolve again for each play. Shared artwork can outlive a deleted title.
  const title = useAsync(
    (signal) => (id && titleKey ? api.title(titleKey, signal) : Promise.resolve(null)),
    [],
    id && titleKey ? JSON.stringify([id, titleKey]) : undefined,
  );
  const media =
    !title.loading && !title.error && title.data && title.data.key === titleKey ? title.data : null;
  const availabilityHref =
    showReleaseAvailability &&
    media &&
    !media.contentKind &&
    (media.type === "movie" || media.type === "show" || media.type === "episode")
      ? releaseTitleHref(media.key)
      : null;
  const onOpenTitle =
    media && canOpenTitles && (media.itemRef || ["movie", "show", "episode"].includes(media.type))
      ? () => setOpenTitle(titleTarget(media))
      : undefined;
  const item = !isLivePlay && media ? itemGUID(media.key) : undefined;
  const chosenPlayer = () =>
    players?.find((option) => option.id === preferredWebPlayer()) ?? players?.[0];
  async function launchPlayer() {
    if (!id || !item || chosenPlayer()?.id !== "jellyfin" || launchInFlight.current) return;
    launchInFlight.current = true;
    setOpeningPlayer(true);
    setPlayerFailure(null);
    try {
      if (!(await openWebPlayer("jellyfin", item))) setPlayerFailure({ playId: id, item });
    } finally {
      launchInFlight.current = false;
      setOpeningPlayer(false);
    }
  }
  const onOpenPlayer =
    item && chosenPlayer()?.id === "jellyfin" ? () => void launchPlayer() : undefined;
  const playerFailed = playerFailure?.playId === id && playerFailure.item === item;
  const releaseId = live?.releaseId || p?.releaseId;
  const canBlockRelease = useCanBlockRelease();

  const displayTitle =
    (live || media?.musicTrack || media?.audiobookPart ? media?.title : undefined) ||
    live?.title ||
    (isLivePlay ? p?.channelName || p?.title : p?.title) ||
    t("Play");
  const subtitle =
    activityMediaSubtitle(media) || (isLivePlay && p?.title !== displayTitle ? p?.title || "" : "");
  const channel = live
    ? channelLabel(live)
    : p?.channelName || p?.channelNumber
      ? channelLabel({ channelName: p.channelName ?? "", channelNumber: p.channelNumber ?? "" })
      : "";

  const converting = live ? isStreamConverting(live) : p?.decision === "transcode";
  const decision = live ? liveDecisionLabel(live) : p ? historyDecisionLabel(p.decision) : "";
  const why =
    p && p.decision !== "directplay" ? conversionReason(p.reasonKind, p.reasonDetail) : "";

  const viewer = live?.user || p?.username || t("Unknown viewer");
  const userId = live?.userId || p?.userId || 0;
  const device = live?.device || p?.device || p?.platform || t("Unknown");
  const platform = live?.platform || p?.platform || "";
  const product = live?.product && live.product !== device ? live.product : "";
  const secondaryDevice = [
    product,
    platform && platform !== device && platform !== product ? platform : "",
  ]
    .filter(Boolean)
    .join(" · ");
  const remote = live ? live.remote : Boolean(p?.remote);
  const ip = live?.ip || p?.ip || "";
  const networkReason = networkReasonLabel(live?.networkReason || p?.networkReason);
  const origin = live?.origin ?? p?.origin ?? "";
  const release = live?.release ?? p?.release ?? "";
  const fallback = live?.qualityFallback || p?.qualityFallback;
  const bytes = Math.max(live?.bytesServed ?? 0, p?.bytes ?? 0);
  const switches = Math.max(live?.failovers ?? 0, p?.switches ?? p?.failovers ?? 0);
  const sourceKbps = live?.sourceKbps || p?.sourceKbps || 0;
  const uhd = Boolean(p?.uhd || (live && /\b(2160p|4k)\b/i.test(live.sourceVideo)));
  const hdr = Boolean(
    p?.hdr || (live && /\b(hdr10\+?|hdr|dolby vision|hlg)\b/i.test(live.sourceVideo)),
  );

  const measured = Boolean(
    p?.measured || live?.startMs !== undefined || live?.bufferEvents !== undefined,
  );
  const startMs = p?.measured && p.startMs != null ? p.startMs : (live?.startMs ?? null);
  const bufferEvents =
    p?.measured && p.bufferEvents != null
      ? Math.max(p.bufferEvents, live?.bufferEvents ?? 0)
      : (live?.bufferEvents ?? null);
  const bufferMs =
    p?.measured && p.bufferMs != null
      ? Math.max(p.bufferMs, live?.bufferMs ?? 0)
      : (live?.bufferMs ?? null);

  const startedAt = live?.startedAt ?? (p?.started ? new Date(p.started * 1000) : null);
  const elapsed =
    live && live.progress !== null && live.durationMs ? live.progress * live.durationMs : null;

  const description = live
    ? live.startedAt
      ? t("Started {time}", { time: relativeTime(live.startedAt) })
      : startedAt
        ? startedAt.toLocaleString(getLocale())
        : t("Streaming now")
    : p
      ? new Date(p.started * 1000).toLocaleString(getLocale())
      : undefined;

  const hasTimelineActions = tab === "timeline" && tl && Boolean(tl.entries?.length);
  const canReportRelease = canBlockRelease && titleKey && releaseId;
  const canMessagePlayer =
    live && ["plex", "jellyfin", "emby", "vela", "silo"].includes(live.protocol);
  if (live && messageOpen) {
    return (
      <PlayerMessageDrawer
        open
        viewer={viewer}
        stopOnly={live.protocol === "plex"}
        onClose={() => setMessageOpen(false)}
        onSend={(message, stop) => sendPlayerMessage(live.id, message, stop)}
      />
    );
  }

  return (
    <Drawer
      open={id != null}
      onClose={onClose}
      size="md"
      title={<TitleLink onOpen={onOpenTitle}>{displayTitle}</TitleLink>}
      documentTitle={displayTitle}
      description={
        availabilityHref ? (
          <span className="inline-flex flex-wrap items-baseline gap-x-3">
            {description ? <span>{description}</span> : null}
            <Link className="text-primary hover:underline" to={availabilityHref}>
              {t("Release availability")}
            </Link>
          </span>
        ) : (
          description
        )
      }
      footer={
        hasTimelineActions ||
        canReportRelease ||
        canMessagePlayer ||
        onOpenPlayer ||
        playerFailed ? (
          <div className="flex w-full flex-wrap items-center justify-end gap-3">
            {playerFailed ? (
              <p role="alert" className="w-full text-right text-sm text-danger">
                {t("Could not open the web player. Try again.")}
              </p>
            ) : null}
            {hasTimelineActions && tl ? (
              <>
                {tl.entries.some(
                  (entry) =>
                    entry.type !== "event" && entry.level !== "warn" && entry.level !== "error",
                ) ? (
                  <label className="inline-flex cursor-pointer items-center gap-2 text-xs font-medium text-fg max-md:min-h-10">
                    <Switch
                      aria-label={t("Show all")}
                      checked={showAll}
                      onChange={(e) => setShowAll(e.currentTarget.checked)}
                    />
                    <span>{t("Show all")}</span>
                  </label>
                ) : null}
                <CopyButton
                  value={formatTimelineCopy(
                    displayTitle,
                    startedAt,
                    failureRaw || failureCause,
                    tl,
                  )}
                  label={t("Copy timeline")}
                />
              </>
            ) : null}
            {canReportRelease ? (
              <BadRelease
                titleKey={titleKey}
                releaseId={releaseId}
                releaseName={live?.release || p?.releaseName}
              />
            ) : null}
            {onOpenPlayer ? (
              <Button variant="outline" onClick={onOpenPlayer} disabled={openingPlayer}>
                {t("Open the web player")}
              </Button>
            ) : null}
            {canMessagePlayer ? (
              <ActionMenu
                scrollable
                items={[
                  {
                    key: "message",
                    label:
                      live.protocol === "plex" ? t("Stop with this message") : t("Send message"),
                    onSelect: () => setMessageOpen(true),
                  },
                ]}
              />
            ) : null}
          </div>
        ) : undefined
      }
      subtabs={
        id ? (
          <div className="[&>div]:mb-0">
            <SubtabNav
              ariaLabel={t("Play sections")}
              active={tab}
              onSelect={(k) => {
                setShowAll(false);
                setTab(k as PlayDrawerTab);
              }}
              tabs={[
                { key: "overview", label: t("Overview") },
                { key: "timeline", label: t("Timeline") },
              ]}
            />
          </div>
        ) : undefined
      }
    >
      {openTitle ? (
        <Suspense fallback={null}>
          <ItemDrawer {...openTitle} onClose={() => setOpenTitle(null)} />
        </Suspense>
      ) : null}
      {tab === "timeline" && id ? (
        <TimelinePanel
          timeline={timeline}
          tl={tl}
          showAll={showAll}
          hasFailure={hasFailure}
          failureRaw={failureRaw}
          failureCause={failureCause}
        />
      ) : !live && play.error && !p ? (
        <ErrorPanel error={play.error} onRetry={() => void play.reload()} />
      ) : !live && !p ? (
        <LoadingRows rows={4} />
      ) : (
        <div className="space-y-5">
          <div className="flex items-center gap-3">
            <TitleLink onOpen={onOpenTitle} label={displayTitle}>
              {live ? (
                <SessionArtwork
                  s={live}
                  poster={media?.poster}
                  posterTitle={displayTitle}
                  className="aspect-[2/3] w-14 shrink-0 rounded-md"
                />
              ) : isLivePlay ? (
                <LiveChannelArtwork
                  channelId={p?.channelId}
                  name={p?.channelName || p?.channelNumber || displayTitle}
                  className="aspect-[2/3] w-14 shrink-0 rounded-md"
                />
              ) : (
                <Artwork
                  src={media?.poster}
                  alt={displayTitle}
                  title={displayTitle}
                  className="aspect-[2/3] w-14 shrink-0 rounded-md"
                />
              )}
            </TitleLink>
            <div className="min-w-0 flex-1 space-y-1.5">
              <div className="flex flex-wrap gap-1">
                {live ? (
                  <Badge variant="info">{live.isLive ? t("Live") : t("Streaming now")}</Badge>
                ) : (
                  <>
                    {isLivePlay ? <Badge variant="info">{t("Live TV")}</Badge> : null}
                    <Badge variant={p!.completed ? "success" : "secondary"}>
                      {p!.completed ? t("Completed") : p!.ended ? t("Ended") : t("Last observed")}
                    </Badge>
                  </>
                )}
                {!live && p?.failed ? (
                  <Badge variant="destructive">{t("Never started")}</Badge>
                ) : null}
                {decision ? (
                  <Badge variant={live ? (converting ? "warning" : "success") : "secondary"}>
                    {decision}
                  </Badge>
                ) : null}
                {live?.bitrateCapSource === "upload_budget" ? (
                  <Badge variant="info">{t("Upload budget")}</Badge>
                ) : null}
                {uhd ? <Badge variant="secondary">4K</Badge> : null}
                {hdr ? <Badge variant="secondary">HDR</Badge> : null}
                {live && switches ? (
                  <Badge variant="warning">
                    {tn(switches, "{count} failover", "{count} failovers")}
                  </Badge>
                ) : null}
              </div>
              {channel && channel !== displayTitle ? (
                <p className="truncate text-xs text-fg-muted">{channel}</p>
              ) : null}
              <LiveProvider
                provider={
                  live?.liveProvider ??
                  (p?.liveSourceName
                    ? {
                        sourceName: p.liveSourceName,
                        loginLabel: p.liveLoginLabel,
                        loginNumber: p.liveLoginNumber,
                      }
                    : undefined)
                }
                previous={live?.previousLiveProvider}
              />
              {subtitle ? (
                <p className="truncate text-xs text-fg-muted">
                  <TitleLink onOpen={onOpenTitle}>{subtitle}</TitleLink>
                </p>
              ) : null}
              <p className="text-sm text-fg-muted">
                {viewer} · {device}
              </p>
            </div>
          </div>

          {live ? (
            live.isLive ? (
              <p className="text-xs text-fg-muted">{t("Live")}</p>
            ) : live.progress !== null ? (
              <Meter
                value={live.progress}
                buffered={live.buffered}
                label={
                  elapsed !== null
                    ? t("{elapsed} of {total}", {
                        elapsed: clockOf(elapsed),
                        total: clockOf(live.durationMs),
                      })
                    : undefined
                }
                valueLabel={progressLabel(live.progress, live.buffered)}
              />
            ) : (
              <p className="text-xs text-fg-muted">{t("Waiting for playback position")}</p>
            )
          ) : null}

          {fallback ? <p className="text-sm text-fg-muted">{qualityFallback(fallback)}</p> : null}

          {live ? (
            <div className="grid grid-cols-2 gap-3">
              <Kpi
                label={t("Bitrate")}
                value={
                  live.bitrateKbps
                    ? formatBitrate(live.bitrateKbps * 1000)
                    : p?.avgBitrateKbps
                      ? t("{rate} Mbps", { rate: fixed(p.avgBitrateKbps / 1000, 1) })
                      : DASH
                }
                detail={
                  live.bitrateCapSource === "upload_budget" && live.bitrateCapKbps
                    ? configuredUploadBudgetLabel(live.bitrateCapKbps)
                    : sourceKbps
                      ? t("Source {rate} Mbps", { rate: fixed(sourceKbps / 1000, 1) })
                      : undefined
                }
              />
              <Kpi
                label={t("Throughput")}
                value={formatBitrate((live.speedBps || 0) * 8)}
                detail={bytes ? formatBytes(bytes) : undefined}
              />
              <Kpi
                label={t("Transferred")}
                value={bytes ? formatBytes(bytes) : DASH}
                detail={p?.watchedMs ? formatViewingTime(p.watchedMs) : undefined}
              />
              <Kpi
                label={t("Start time")}
                value={
                  startMs != null ? (
                    <ToneValue value={formatSeconds(startMs)} tone={startTone(startMs)} />
                  ) : (
                    DASH
                  )
                }
              />
            </div>
          ) : p ? (
            <div className="grid grid-cols-2 gap-3">
              <Kpi
                label={t("Watched")}
                value={formatViewingTime(p.watchedMs)}
                detail={
                  !isLivePlay && p.durationMs
                    ? t("{percent} of {length}", {
                        percent: formatPercent(Math.min(1, p.watchedMs / p.durationMs)),
                        length: t("{minutes} min", { minutes: fixed(p.durationMs / 60000, 0) }),
                      })
                    : undefined
                }
              />
              <Kpi label={t("Transferred")} value={p.bytes ? formatBytes(p.bytes) : DASH} />
              <Kpi
                label={t("Average bitrate")}
                value={
                  p.avgBitrateKbps
                    ? t("{rate} Mbps", { rate: fixed(p.avgBitrateKbps / 1000, 1) })
                    : DASH
                }
                detail={
                  p.sourceKbps
                    ? t("Source {rate} Mbps", { rate: fixed(p.sourceKbps / 1000, 1) })
                    : undefined
                }
              />
              <Kpi
                label={t("Start time")}
                value={
                  p.failed ? (
                    <span className="text-danger">{t("Failed")}</span>
                  ) : p.measured ? (
                    <ToneValue value={formatSeconds(p.startMs)} tone={startTone(p.startMs)} />
                  ) : (
                    DASH
                  )
                }
                detail={
                  p.failed ? (
                    <span title={p.error || undefined}>
                      {failedReason(p.error, p.attemptOutcome)}
                    </span>
                  ) : undefined
                }
              />
            </div>
          ) : null}

          <section aria-label={t("Viewer and network")}>
            <h3 className="mb-1 text-xs font-semibold uppercase tracking-wider text-fg-subtle">
              {t("Viewer and network")}
            </h3>
            <dl className="divide-y divide-border">
              <Detail label={t("Viewer")}>
                {userId ? (
                  <Link
                    to={`/activity/experience?viewer=${userId}`}
                    className="text-primary hover:underline"
                  >
                    {viewer}
                  </Link>
                ) : (
                  viewer
                )}
              </Detail>
              <Detail label={t("Device")}>
                {device}
                {secondaryDevice ? (
                  <span className="block text-xs text-fg-muted">{secondaryDevice}</span>
                ) : null}
              </Detail>
              {live?.protocol ? <Detail label={t("App")}>{live.protocol}</Detail> : null}
              <Detail label={t("Network")}>
                {remote ? t("Away from home") : t("At home")}
                {ip ? <span className="block font-mono text-xs text-fg-muted">{ip}</span> : null}
                {networkReason ? (
                  <span className="block text-xs text-fg-muted">{networkReason}</span>
                ) : null}
              </Detail>
            </dl>
          </section>

          <section aria-label={t("Playback")}>
            <h3 className="mb-1 text-xs font-semibold uppercase tracking-wider text-fg-subtle">
              {t("Playback")}
            </h3>
            <dl className="divide-y divide-border">
              <Detail label={t("Delivered as")}>
                {decision || DASH}
                {why ? <span className="block text-xs text-fg-muted">{why}</span> : null}
                {live && live.decision !== "directplay" && live.decisionReason ? (
                  <span className="block text-xs text-fg-muted">
                    {decisionReasonLabel(live.decisionReason)}
                  </span>
                ) : null}
              </Detail>
              {(!live || !live.cluster) && (p?.transcodeNodeName || p?.transcodeNodeId) ? (
                <Detail label={t("Transcoding node")}>
                  {p.transcodeNodeName || p.transcodeNodeId}
                </Detail>
              ) : null}
              {live?.bitrateCapSource === "upload_budget" && live.bitrateCapKbps ? (
                <Detail label={t("Bitrate cap")}>
                  <span>{configuredUploadBudgetLabel(live.bitrateCapKbps)}</span>
                  <span className="block text-xs text-fg-muted">
                    {t("Capped to {rate} to share remote upload capacity", {
                      rate: formatBitrate(live.bitrateCapKbps * 1000),
                    })}
                  </span>
                </Detail>
              ) : null}
              {live && (live.sourceVideo || live.outputVideo) ? (
                <Detail label={t("Video")}>
                  <Flow from={live.sourceVideo} to={live.outputVideo} />
                </Detail>
              ) : null}
              {live && (live.sourceAudio || live.outputAudio) ? (
                <Detail label={t("Audio")}>
                  <Flow from={live.sourceAudio} to={live.outputAudio} />
                </Detail>
              ) : null}
              {live?.container ? <Detail label={t("Container")}>{live.container}</Detail> : null}
              {live?.subtitle ? <Detail label={t("Subtitles")}>{live.subtitle}</Detail> : null}
              {p?.chapterCount != null ? (
                <Detail label={t("Detected chapters")}>{p.chapterCount}</Detail>
              ) : null}
              <Detail label={t("Buffering")}>
                {measured && bufferEvents != null
                  ? bufferEvents
                    ? tn(bufferEvents, "{count} time, {time}", "{count} times, {time}", {
                        time: formatSeconds(bufferMs),
                      })
                    : t("none")
                  : DASH}
              </Detail>
              <Detail label={t("Source switches")}>{String(switches)}</Detail>
              <Detail label={t("Source")}>
                {playbackSourceLabel(origin, live?.sourceServedBytes, live?.sourceCachedBytes) ||
                  DASH}
                {release ? (
                  <span
                    className="block font-mono text-xs text-fg-muted [overflow-wrap:anywhere]"
                    title={release}
                  >
                    {release}
                  </span>
                ) : null}
              </Detail>
            </dl>
          </section>

          {live?.cluster ? (
            <section aria-label={t("Cluster")}>
              <h3 className="mb-1 text-xs font-semibold uppercase tracking-wider text-fg-subtle">
                {t("Cluster")}
              </h3>
              <dl className="divide-y divide-border">
                <Detail label={t("Source node")}>{live.cluster.source}</Detail>
                <Detail label={t("Transcoding node")}>{live.cluster.encoder}</Detail>
                <Detail label={t("Delivery")}>{live.cluster.delivery}</Detail>
              </dl>
              {live.cluster.recovery ? (
                <Link
                  className="mt-2 inline-flex items-center gap-2 text-sm text-primary underline max-md:min-h-10"
                  to={live.cluster.recovery}
                >
                  {live.cluster.recovering ? (
                    <Badge variant="warning">{t("Recovering")}</Badge>
                  ) : null}
                  {t("Recovery history")}
                </Link>
              ) : null}
            </section>
          ) : null}

          <section aria-label={t("Timing")}>
            <h3 className="mb-1 text-xs font-semibold uppercase tracking-wider text-fg-subtle">
              {t("Timing")}
            </h3>
            <dl className="divide-y divide-border">
              <Detail label={t("Started")}>{startedAt ? formatDateTime(startedAt) : DASH}</Detail>
              {!live && p?.ended ? (
                <Detail label={t("Ended")}>{formatDateTime(new Date(p.ended * 1000))}</Detail>
              ) : null}
              {p?.error && !p.failed ? (
                <Detail label={t("Error")}>
                  <span className="text-danger" title={p.error}>
                    {failedReason(p.error, p.attemptOutcome)}
                  </span>
                </Detail>
              ) : null}
            </dl>
          </section>
          {!live && p && !p.measured ? (
            <p className="text-xs text-fg-muted">
              {t("This play was recorded before start time and buffering were measured.")}
            </p>
          ) : null}
        </div>
      )}
    </Drawer>
  );
}
