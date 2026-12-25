import { Workspace } from "../components/workspace";
import { PanelSlots } from "../viewspec/slots/Slots";
import { DashboardPanel } from "@braedonsaunders/appkit-dashboard/primitives";
import {
  Alert,
  AlertDescription,
  AlertTitle,
  Badge,
  Button,
  EmptyState,
  Skeleton,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  cn,
} from "@braedonsaunders/appkit-ui";
import {
  Activity,
  BarChart3,
  Film,
  HeartPulse,
  MonitorPlay,
  PlayCircle,
  Table2,
  TrendingUp,
  X,
} from "lucide-react";
import { useMemo, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { useApp, useLiveDashboard } from "../app-context";
import { Artwork } from "../components/Artwork";
import { SessionArtwork } from "../components/SessionArtwork";
import { Meter, TimeBars } from "../components/charts";
import { ErrorPanel, LoadingRows } from "../components/feedback";
import {
  HealthPill,
  healthProblems,
  healthVerdict,
  useServerVerdict,
  type HealthVerdict,
} from "../components/HealthPill";
import { ServerPanel } from "../components/ServerPanel";
import { StatusDot, UpgradeStepLine } from "../components/status";
import { getLocale, localized, t, tn } from "../i18n";
import { api } from "../lib/api";
import type { ActivityDay, RowInsight, Viewer } from "../lib/contract";
import {
  fixed,
  formatClockTime,
  formatNumber,
  formatPercent,
  formatRate,
  relativeTime,
} from "../lib/format";
import {
  channelLabel,
  hasOwnMedia,
  isAwaySession,
  isPausedSession,
  isPlayingSession,
  reservationLabel,
  type HealthItem,
  type NowPlaying,
} from "../lib/health";
import { useAsync, useInterval } from "../lib/hooks";
import {
  fetchLiveSessions,
  useLiveSessionProgress,
  useLiveSessionsRefresh,
  useSessionsChanged,
} from "../lib/sessions";
import { useTitle } from "../lib/titles";
import type { EtherConfig } from "../lib/types";
import { useLocale } from "../i18n/react";
import { streamNodeName } from "./activity/cluster";
import { PlayDrawer, usePlayParam } from "./activity/PlayDrawer";
import { hoursOf, streamDeliveryReasonLabel } from "./activity/types";
import { connectDevicePath } from "./setup/connect-path";

const GETTING_STARTED_KEY = "ether.getting-started.dismissed";

function sourceReady(cfg: EtherConfig): boolean {
  const debrid = (cfg.debrid?.providers ?? []).some(
    (provider) => provider.enabled && provider.apiKey.trim() !== "",
  );
  const usenet = (cfg.usenet?.providers ?? []).some(
    (provider) => provider.enabled && provider.host.trim() !== "",
  );
  return debrid || usenet;
}

function GettingStarted({ sessions }: { sessions: NowPlaying[] }) {
  const { dashboard } = useApp();
  const [dismissed, setDismissed] = useState(
    () => localStorage.getItem(GETTING_STARTED_KEY) === "1",
  );
  const config = useAsync(() => api.getConfig(), [dashboard]);
  const viewers = useAsync(() => api.viewers(), [dashboard]);
  if (dismissed) return null;
  const cfg = config.data;
  const people = viewers.data;
  if (!cfg || !people) return null;
  const apps = Object.entries(cfg.frontends ?? {})
    .filter(([, row]) => row?.enabled)
    .map(([id]) => id);
  const profile = cfg.quality?.default?.trim() || "4K";
  const nothingToPlay = !sourceReady(cfg) && !hasOwnMedia(dashboard?.sections?.["own-media"]);
  const steps = [
    {
      id: "folder",
      todo: nothingToPlay,
      label: t("Add local files"),
      to: "/libraries?new=folder",
    },
    { id: "source", todo: nothingToPlay, label: t("Add a streaming source"), to: "/sources" },
    {
      id: "plex",
      todo: apps.includes("plex") && !(cfg.plex?.claimed || cfg.plex?.token),
      label: t("Connect Plex"),
      to: "/apps/plex/account",
    },
    {
      id: "device",
      todo:
        apps.length > 0 &&
        sessions.length === 0 &&
        !people.some((viewer: Viewer) => !viewer.isOwner && Boolean(viewer.lastActive)),
      label: t("Connect a device"),
      to: connectDevicePath(cfg.frontends),
    },
    {
      id: "viewers",
      todo: !people.some((viewer) => !viewer.isOwner),
      label: t("Add viewers"),
      to: "/viewers",
    },
  ].filter((step) => step.todo);
  if (steps.length === 0) return <span hidden data-testid="getting-started-clear" />;
  // The quality chip only reports the current default. It is never a todo,
  // so a deliberate choice (say 1080p) cannot keep this bar alive.
  const qualityChip = {
    id: "quality",
    label: t("Playback quality: {profile} at home · change", { profile }),
    to: "/releases/profiles",
  };
  return (
    <section
      aria-label={t("Next steps")}
      className="flex shrink-0 flex-wrap items-center gap-2 rounded-lg border border-border bg-surface py-1.5 pl-3 pr-1.5"
    >
      <span className="text-xs font-medium text-fg-muted">{t("Next steps")}</span>
      {[...steps, qualityChip].map((step) => (
        <Link
          key={step.id}
          to={step.to}
          className="rounded-full border border-border px-3 py-1 text-xs font-medium text-fg transition hover:border-primary hover:text-primary focus:outline-none focus-visible:ring-2 focus-visible:ring-accent"
        >
          {step.label}
        </Link>
      ))}
      <Button
        variant="ghost"
        size="icon"
        className="ml-auto size-7"
        aria-label={t("Dismiss")}
        onClick={() => {
          localStorage.setItem(GETTING_STARTED_KEY, "1");
          setDismissed(true);
        }}
      >
        <X size={14} aria-hidden />
      </Button>
    </section>
  );
}

function SetupNotice() {
  const status = useAsync(() => api.setupStatus(), []);
  if ((!status.data && !status.error) || status.data?.setupComplete) return null;
  return (
    <Alert variant="warning" className="shrink-0">
      <AlertTitle>{t("Setup isn't finished")}</AlertTitle>
      <AlertDescription>
        <p>{t("Your saved settings are kept. Continue with the remaining setup steps.")}</p>
        <Link className="font-medium underline" to="/setup?resume=1">
          {t("Continue setup")}
        </Link>
        {status.error ? (
          <ErrorPanel error={status.error} onRetry={() => void status.reload()} />
        ) : null}
      </AlertDescription>
    </Alert>
  );
}

/** How often the slow-moving panels (30-day activity, best rows) re-read. */
const OVERVIEW_POLL_MS = 30_000;

/**
 * Overview keeps itself current: the dashboard and the live streams arrive
 * over the console stream, and the slower panels re-read quietly while the
 * tab is visible. On a desktop window the page fits the height and each
 * panel scrolls inside itself; narrower screens stack and scroll the page.
 */
export default function Home() {
  useLiveDashboard();
  const { boot, dashboard, dashboardError, refreshDashboard, health } = useApp();
  const verdict = useServerVerdict();
  const activity = useAsync((_s) => api.activity(), []);
  const rows = useAsync((_s) => api.rowInsights(), []);
  const { locale } = useLocale();
  // Now playing reads the same live list as Activity, under the same rule.
  const live = useAsync((signal) => fetchLiveSessions(signal), [locale]);
  useLiveSessionsRefresh(live.reload);
  // Cluster membership names the node each stream plays from; unused when standalone.
  const cluster = useAsync((signal) => api.clusterStatus(signal), []);
  const reloadSlow = () => {
    void activity.reload();
    void rows.reload();
    if (cluster.data?.mode !== "solo") void cluster.reload();
  };
  useSessionsChanged(reloadSlow);
  useInterval(reloadSlow, OVERVIEW_POLL_MS);
  const [playId, openPlay] = usePlayParam();
  const sessions = useLiveSessionProgress(live.data ?? []);
  const activeSession = playId ? (sessions.find((s) => (s.id || s.key) === playId) ?? null) : null;
  const hw = dashboard?.sections.hwaccel as
    { hwaccel?: { name?: string }; ffmpeg?: string; error?: string } | undefined;

  return (
    <Workspace title={t("Overview")} hideHeader>
      <div className="@container-size flex min-h-0 flex-1 flex-col">
        <div className="app-scroll min-h-0 flex-1 overflow-y-auto">
          <div className="reveal mx-auto flex w-full max-w-(--breakpoint-2xl) flex-col gap-4 p-4 sm:p-6 @5xl:max-w-none">
            {!boot.setupComplete ? <SetupNotice /> : <GettingStarted sessions={sessions} />}
            {dashboardError && !dashboard ? (
              <div className="shrink-0">
                <ErrorPanel error={dashboardError} onRetry={() => void refreshDashboard()} />
              </div>
            ) : null}

            {/* Size the grid from the scroll viewport minus the page padding.
                The setup steps above can change when playback starts or stops. */}
            <div className="grid items-start gap-4 @3xl:grid-cols-2 @3xl:items-stretch @5xl:h-[calc(100cqh-3rem)] @5xl:min-h-[38rem] @5xl:grid-cols-12 @5xl:grid-rows-[minmax(0,max-content)_minmax(18rem,1fr)]">
              <div className="flex min-h-0 min-w-0 flex-col gap-4 @3xl:col-span-2 @5xl:col-span-5 @5xl:row-span-2 @5xl:grid @5xl:grid-rows-subgrid">
                {/* The taller of Now playing and Health sizes the shared row; Now playing scrolls only once Activity reaches its minimum. */}
                <NowPlayingPanel
                  loading={!live.data && !live.error}
                  error={live.data ? null : live.error}
                  onRetry={() => void live.reload()}
                  sessions={sessions}
                  nodeName={(s) => streamNodeName(s, cluster.data)}
                  onSelect={openPlay}
                />
                <ActivityPanel state={activity} />
              </div>
              <ServerPanel
                hwaccel={hw?.hwaccel?.name}
                className="@5xl:col-span-4 @5xl:row-span-2"
              />
              <div className="flex min-h-0 min-w-0 flex-col gap-4 @5xl:col-span-3 @5xl:row-span-2 @5xl:grid @5xl:grid-rows-subgrid">
                <HealthPanel loading={!dashboard} items={health} verdict={verdict} />
                <RowsPanel state={rows} />
              </div>
            </div>
          </div>
          {/* Plugin panels sit below the fold so the built-in view always fits. */}
          <div className="mx-auto w-full max-w-(--breakpoint-2xl) px-4 pb-4 empty:hidden sm:px-6 sm:pb-6 @5xl:max-w-none">
            <PanelSlots slot="dashboard.panel" />
          </div>
        </div>
        <PlayDrawer id={playId} session={activeSession} onClose={() => openPlay(null)} />
      </div>
    </Workspace>
  );
}

function NowPlayingPanel({
  loading,
  error,
  onRetry,
  sessions,
  nodeName,
  onSelect,
}: {
  loading: boolean;
  error: unknown;
  onRetry: () => void;
  sessions: NowPlaying[];
  /** The cluster node a stream plays from; undefined on a standalone server. */
  nodeName?: (s: NowPlaying) => string | undefined;
  onSelect: (id: string) => void;
}) {
  const visibleSessions = sessions.filter((s) => !isAwaySession(s));
  const awaySessions = sessions.filter(isAwaySession);
  const activeSessions = visibleSessions.filter(isPlayingSession);
  const pausedCount = visibleSessions.filter(isPausedSession).length;
  const total = activeSessions.reduce((n, s) => n + s.speedBps, 0);
  return (
    <DashboardPanel
      title={t("Now playing")}
      icon={<PlayCircle size={16} />}
      className="@5xl:h-full [&>header]:flex-wrap [&>header]:gap-y-1 [&>header]:py-2"
      bodyClassName="app-scroll @5xl:overflow-y-auto @5xl:[scrollbar-gutter:stable]"
      actions={
        <span className="ml-auto flex flex-wrap items-center justify-end gap-x-2 gap-y-1">
          {activeSessions.length ? (
            <Badge variant="info">
              {tn(activeSessions.length, "{count} stream", "{count} streams")}
              {pausedCount > 0 ? ` · ${t("{count} paused", { count: pausedCount })}` : ""}
              {total > 0 ? ` · ${formatRate(total)}` : ""}
            </Badge>
          ) : pausedCount > 0 ? (
            <Badge variant="warning">{t("{count} paused", { count: pausedCount })}</Badge>
          ) : null}
          <Link to="/activity/now" className="text-xs font-medium text-primary hover:underline">
            {t("Activity")}
          </Link>
        </span>
      }
    >
      {loading ? (
        <LoadingRows rows={2} />
      ) : error ? (
        <ErrorPanel error={error} onRetry={onRetry} />
      ) : (
        <>
          {visibleSessions.length === 0 ? (
            <EmptyState
              icon={<MonitorPlay />}
              title={t("Nothing playing")}
              className={cn(
                "rounded-none border-0 bg-transparent px-0 py-6",
                awaySessions.length === 0 && "min-h-full",
              )}
            />
          ) : (
            <ul className="space-y-3">
              {visibleSessions.map((s) => (
                <SessionCard
                  key={s.id || s.key}
                  s={s}
                  node={nodeName?.(s)}
                  onOpen={() => onSelect(s.id || s.key)}
                />
              ))}
            </ul>
          )}
          {awaySessions.length > 0 ? (
            <ul
              className={cn(
                "divide-y divide-border/60 border-t border-border pt-2",
                visibleSessions.length > 0 && "mt-3",
              )}
            >
              {awaySessions.map((s) => (
                <SessionCard
                  key={s.id || s.key}
                  s={s}
                  node={nodeName?.(s)}
                  onOpen={() => onSelect(s.id || s.key)}
                />
              ))}
            </ul>
          ) : null}
        </>
      )}
    </DashboardPanel>
  );
}

function SessionCard({ s, node, onOpen }: { s: NowPlaying; node?: string; onOpen: () => void }) {
  const title = useTitle(s.key);
  const displayTitle = title?.title ?? s.title;
  if (isAwaySession(s)) {
    const since = formatClockTime(s.pausedAt ?? s.startedAt);
    return (
      <li
        onClick={(e) => {
          if ((e.target as Element | null)?.closest?.("button, a")) return;
          onOpen();
        }}
        className="flex cursor-pointer items-center justify-between gap-3 rounded-md px-2 py-1.5 text-xs text-fg-muted transition hover:bg-surface-hover"
      >
        <button
          type="button"
          data-stream-open
          onClick={onOpen}
          className="min-w-0 truncate text-left font-medium text-fg hover:underline focus-visible:outline-none"
        >
          {displayTitle}
        </button>
        <span className="shrink-0 truncate">
          {t("Paused on {device} since {time}", { device: s.device, time: since })}
        </span>
      </li>
    );
  }
  const channel = channelLabel(s);
  const playbackLabel = s.isLive
    ? t("Live")
    : s.progress === null
      ? t("Waiting for playback position")
      : t("Started {time}", { time: relativeTime(s.startedAt) });
  const progressLabel =
    s.isLive || s.progress === null
      ? undefined
      : s.buffered > s.progress
        ? t("{watched} watched · {buffered} buffered", {
            watched: formatPercent(s.progress),
            buffered: formatPercent(s.buffered),
          })
        : t("{percent}% watched", { percent: Math.round(s.progress * 100) });
  return (
    <li
      onClick={(e) => {
        if ((e.target as Element | null)?.closest?.("button, a")) return;
        onOpen();
      }}
      className="relative h-40 cursor-pointer overflow-hidden rounded-lg border border-border transition hover:border-primary/40 has-[button[data-stream-open]:focus-visible]:ring-2 has-[button[data-stream-open]:focus-visible]:ring-ring/60"
    >
      <Artwork src={title?.backdrop} alt="" title="" className="absolute inset-0" icon={<span />} />
      <div className="scrim-left absolute inset-0" />
      <div className="relative flex items-start gap-3 px-3 py-2.5">
        <SessionArtwork
          s={s}
          poster={title?.poster}
          posterTitle={s.title}
          className="aspect-[2/3] w-14 shrink-0 rounded-md shadow-md sm:w-16 [&>img]:object-contain"
        />
        <div className="min-w-0 flex-1 space-y-1 text-on-scrim">
          <div>
            <p className="truncate font-semibold">
              <button
                type="button"
                data-stream-open
                onClick={onOpen}
                className="block max-w-full cursor-pointer truncate text-left hover:underline focus-visible:outline-none"
              >
                {displayTitle}
              </button>
            </p>
            {channel && channel !== displayTitle ? (
              <p className="truncate text-sm opacity-80">{channel}</p>
            ) : null}
            <p className="truncate text-sm opacity-80">
              {s.user} · {s.device}
              {s.product && s.product !== s.device ? ` (${s.product})` : ""}
            </p>
          </div>
          <div
            role="group"
            aria-label={t("Playback")}
            tabIndex={0}
            className="flex gap-1 overflow-x-auto whitespace-nowrap rounded-sm [scrollbar-width:none] focus-visible:outline-1 [&>*]:shrink-0 [&>*]:px-2"
          >
            {isPausedSession(s) ? <Badge variant="warning">{t("Paused")}</Badge> : null}
            <Badge
              variant={s.decision === "transcode" ? "warning" : "success"}
              title={s.decisionReason ? streamDeliveryReasonLabel(s.decisionReason) : undefined}
            >
              {reservationLabel(s) ||
                (s.decision === "transcode"
                  ? t("Transcoding")
                  : s.decision === "copy"
                    ? t("Direct stream")
                    : s.decision
                      ? t("Direct play")
                      : t("Starting"))}
            </Badge>
            {s.origin ? <Badge variant="secondary">{s.origin}</Badge> : null}
            {s.remote ? <Badge variant="info">{t("Remote")}</Badge> : null}
            {node ? (
              <Badge variant="secondary" title={t("Node")}>
                {node}
              </Badge>
            ) : null}
            {s.failovers ? (
              <Badge variant="warning">
                {tn(s.failovers, "{count} failover", "{count} failovers")}
              </Badge>
            ) : null}
            {s.speedBps ? <Badge variant="secondary">{formatRate(s.speedBps)}</Badge> : null}
          </div>
          <div
            className="max-w-md [&_span]:truncate"
            title={progressLabel ? `${playbackLabel} · ${progressLabel}` : playbackLabel}
          >
            {s.isLive || s.progress === null ? (
              <p className="truncate text-xs opacity-80">{playbackLabel}</p>
            ) : (
              <Meter
                onScrim
                value={s.progress}
                buffered={s.buffered}
                label={playbackLabel}
                valueLabel={progressLabel}
              />
            )}
          </div>
          {s.release ? (
            <p className="truncate font-mono text-[11px] opacity-70" title={s.release}>
              {s.release}
            </p>
          ) : null}
        </div>
      </div>
    </li>
  );
}

/**
 * Health at a glance: the verdict pill, anything that needs attention with
 * its reason and fix, then one line per healthy item. The pill opens the
 * full detail in a drawer.
 */
export function HealthPanel({
  loading,
  items,
  verdict,
  className,
}: {
  loading: boolean;
  items: HealthItem[];
  /** Defaults to the verdict these items give on their own. */
  verdict?: HealthVerdict;
  className?: string;
}) {
  const problems = healthProblems(items);
  const rest = items.filter((h) => !problems.includes(h));
  return (
    <DashboardPanel
      title={t("Health")}
      icon={<HeartPulse size={16} />}
      className={className}
      bodyClassName="px-2 py-2 @5xl:overflow-y-auto"
      actions={
        <HealthPill items={items} verdict={verdict ?? healthVerdict(items, { pending: loading })} />
      }
    >
      {loading ? (
        <LoadingRows rows={4} />
      ) : (
        <>
          {problems.length ? (
            <section
              role="region"
              aria-label={t("Needs attention")}
              className={rest.length ? "mb-1.5 border-b border-border pb-1.5" : undefined}
            >
              <ul className="space-y-0.5">
                {problems.map((h) => (
                  <HealthRow key={h.key ?? h.id} h={h} fix />
                ))}
              </ul>
            </section>
          ) : null}
          <ul>
            {rest.map((h) => (
              <HealthRow key={h.key ?? h.id} h={h} />
            ))}
          </ul>
        </>
      )}
    </DashboardPanel>
  );
}

const LEVEL_TEXT: Record<HealthItem["level"], string> = localized(() => ({
  ok: t("Healthy"),
  warn: t("Degraded"),
  error: t("Failing"),
  off: t("Off"),
  unknown: t("Unknown"),
}));

const LEVEL_TONE: Record<HealthItem["level"], string> = {
  ok: "text-success",
  warn: "text-warning",
  error: "text-danger",
  off: "text-fg-subtle",
  unknown: "text-fg-subtle",
};

/**
 * One health item. A healthy one is a single line; anything else also says
 * why. The whole row leads to the page that manages it.
 */
function HealthRow({ h, fix = false }: { h: HealthItem; fix?: boolean }) {
  const statusText = h.statusLabel ?? LEVEL_TEXT[h.level];
  const summary = h.summary && h.summary !== statusText ? h.summary : "";
  const explain = (fix || (h.level !== "ok" && h.level !== "off")) && Boolean(summary);
  const showDetails = h.id === "artwork";
  const more = showDetails ? "" : [explain ? "" : summary, ...h.details].filter(Boolean).join("\n");
  return (
    <li className="relative rounded-md px-2 py-1 hover:bg-surface-hover" title={more || undefined}>
      {/* A status too long to sit beside the label wraps onto its own line, on the right. */}
      <span className="flex flex-wrap items-center gap-x-2.5 gap-y-0.5">
        <StatusDot level={h.level} pulse={fix} />
        <Link
          to={h.href}
          className="min-w-0 text-sm font-medium text-fg [overflow-wrap:anywhere] after:absolute after:inset-0 focus-visible:outline-none focus-visible:after:rounded-md focus-visible:after:ring-2 focus-visible:after:ring-ring/50"
        >
          {h.label}
        </Link>
        <span className="min-w-0 flex-1">
          {h.fill !== undefined ? (
            <Meter
              value={h.fill}
              tone={h.fill > 0.95 && h.id !== "cache" ? "warning" : "primary"}
            />
          ) : null}
        </span>
        <span
          className={cn(
            "ml-auto max-w-full shrink-0 text-right text-xs font-medium",
            LEVEL_TONE[h.level],
          )}
        >
          {statusText}
        </span>
      </span>
      {explain ? (
        <span className="block text-pretty pl-5 text-xs text-fg-muted [overflow-wrap:anywhere]">
          {summary}
        </span>
      ) : null}
      {h.step ? <UpgradeStepLine step={h.step} className="pl-5" /> : null}
      {showDetails &&
        h.details.map((detail, i) => (
          <span
            key={i}
            className="mt-1 block text-pretty pl-5 text-xs text-fg-muted [overflow-wrap:anywhere]"
          >
            {detail}
          </span>
        ))}
    </li>
  );
}

/** A headline figure inside a panel: label, value, one line of context. */
function Readout({ label, value, detail }: { label: string; value: ReactNode; detail: ReactNode }) {
  return (
    <div className="min-w-0 border-l border-border-subtle pl-3 first:border-l-0 first:pl-0">
      <dt className="wrap-anywhere text-[11px] font-medium uppercase tracking-wide text-fg-subtle">
        {label}
      </dt>
      <dd className="wrap-anywhere text-xl font-semibold text-fg">{value}</dd>
      <dd className="wrap-anywhere text-xs text-fg-muted">{detail}</dd>
    </div>
  );
}

function ActivityPanel({ state }: { state: ReturnType<typeof useAsync<ActivityDay[]>> }) {
  const [metric, setMetric] = useState<"plays" | "hours">("plays");
  const [asTable, setAsTable] = useState(false);
  const days = state.data ?? [];
  const totals = useMemo(() => {
    const plays = days.reduce((n, x) => n + x.plays, 0);
    const hasWatchedMs = days.some((x) => x.watchedMs !== undefined);
    const hours = hasWatchedMs
      ? hoursOf(days.reduce((n, x) => n + (x.watchedMs ?? 0), 0))
      : days.reduce((n, x) => n + x.hours, 0);
    const peakViewers = days.reduce((n, x) => Math.max(n, x.uniqueViewers), 0);
    // The rolling window can cut through its first and last calendar days.
    // Compare equal groups of complete days, dropping an extra oldest day if needed.
    const complete = days.slice(1, -1);
    const half = Math.floor(complete.length / 2);
    const split = complete.length - half;
    const recent = complete.slice(split).reduce((n, x) => n + x.plays, 0);
    const earlier = complete.slice(split - half, split).reduce((n, x) => n + x.plays, 0);
    return { plays, hours, peakViewers, change: earlier > 0 ? (recent - earlier) / earlier : null };
  }, [days]);
  const data = days.map((d) => ({
    key: d.date,
    label: new Date(`${d.date}T12:00:00`).toLocaleDateString(getLocale(), {
      month: "short",
      day: "numeric",
    }),
    value: d[metric],
    detail:
      metric === "plays"
        ? `${t("{hours} h", { hours: formatNumber(d.hours, 1) })} · ${tn(d.uniqueViewers, "{count} viewer", "{count} viewers")}`
        : `${tn(d.plays, "{count} play", "{count} plays")} · ${tn(d.uniqueViewers, "{count} viewer", "{count} viewers")}`,
  }));
  // A failed quiet refresh keeps the last good figures instead of an error.
  const error = state.data ? null : state.error;
  const na = error ? "—" : undefined;
  return (
    <DashboardPanel
      title={<span className="whitespace-normal">{t("Activity · last 30 days")}</span>}
      icon={<BarChart3 size={16} />}
      className={cn(
        "@container [&>header>h3>span:first-child]:shrink-0",
        asTable && "overflow-clip",
      )}
      bodyClassName="flex flex-col gap-3 @5xl:overflow-y-auto"
      actions={
        <div className="flex shrink-0 items-center gap-1">
          <div
            role="radiogroup"
            aria-label={t("Metric")}
            className="inline-flex gap-1 rounded-md border border-border bg-bg-subtle p-0.5"
          >
            {(["plays", "hours"] as const).map((m) => (
              <button
                key={m}
                type="button"
                role="radio"
                aria-checked={metric === m}
                onClick={() => setMetric(m)}
                className={`rounded px-2 py-0.5 text-xs font-medium ${metric === m ? "bg-surface text-fg shadow-sm" : "text-fg-muted hover:text-fg"}`}
              >
                {m === "plays" ? t("Plays") : t("Hours")}
              </button>
            ))}
          </div>
          <Button
            variant="ghost"
            size="sm"
            className="h-7 px-2"
            onClick={() => setAsTable((on) => !on)}
            aria-pressed={asTable}
            title={asTable ? t("Show chart") : t("Show as table")}
          >
            {asTable ? <BarChart3 size={14} /> : <Table2 size={14} />}
            <span className="sr-only">{asTable ? t("Show chart") : t("Show as table")}</span>
          </Button>
        </div>
      }
    >
      {state.loading && !state.data ? (
        <Skeleton className="h-44 w-full" />
      ) : (
        <>
          <dl className="grid shrink-0 grid-cols-2 gap-3 @sm:grid-cols-3">
            <Readout
              label={t("Plays · 30 days")}
              value={na ?? formatNumber(totals.plays, 0)}
              detail={
                totals.change === null
                  ? t("Across every viewer")
                  : t("{change} vs. prior", {
                      change: `${totals.change >= 0 ? "+" : "−"}${formatPercent(Math.abs(totals.change))}`,
                    })
              }
            />
            <Readout
              label={t("Hours watched")}
              value={na ?? fixed(totals.hours, 1)}
              detail={t("Last 30 days")}
            />
            <Readout
              label={t("Busiest day")}
              value={na ?? tn(totals.peakViewers, "{count} viewer", "{count} viewers")}
              detail={t("Peak in one day")}
            />
          </dl>
          {error ? (
            <ErrorPanel error={error} onRetry={() => void state.reload()} />
          ) : days.length === 0 ? (
            <EmptyState icon={<Activity />} title={t("No plays yet")} className="py-6" />
          ) : asTable ? (
            <Table containerClassName="overflow-visible rounded-none border-0 shadow-none @5xl:min-h-0 @5xl:flex-1 @5xl:overflow-y-auto">
              <TableHeader className="sticky top-0 z-10 bg-surface">
                <TableRow>
                  <TableHead>{t("Day")}</TableHead>
                  <TableHead className="text-right">{t("Plays")}</TableHead>
                  <TableHead className="text-right">{t("Hours")}</TableHead>
                  <TableHead className="text-right">{t("Viewers")}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {[...days].reverse().map((d) => (
                  <TableRow key={d.date}>
                    <TableCell>{d.date}</TableCell>
                    <TableCell className="text-right tabular-nums">{d.plays}</TableCell>
                    <TableCell className="text-right tabular-nums">
                      {formatNumber(d.hours, 1)}
                    </TableCell>
                    <TableCell className="text-right tabular-nums">{d.uniqueViewers}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          ) : (
            <TimeBars
              fill
              height={176}
              className="h-44 @5xl:h-auto @5xl:min-h-24 @5xl:flex-1"
              data={data}
              ariaLabel={
                metric === "plays"
                  ? t("Plays per day over the last 30 days")
                  : t("Hours watched per day over the last 30 days")
              }
              valueFormat={(v) => formatNumber(v, metric === "hours" ? 1 : 0)}
            />
          )}
        </>
      )}
    </DashboardPanel>
  );
}

/** The fitted layout can scroll through twelve rows; a stacked page stops at six. */
const ROWS_SHOWN_FITTED = 12;

function RowsPanel({ state }: { state: ReturnType<typeof useAsync<RowInsight[]>> }) {
  const rows = (state.data ?? []).slice(0, ROWS_SHOWN_FITTED);
  const maxRate = Math.max(0.0001, ...rows.map((r) => (r.lowSample ? 0 : r.playRate)));
  return (
    <DashboardPanel
      title={t("Best rows")}
      icon={<TrendingUp size={16} />}
      className="@3xl:flex-1"
      bodyClassName="app-scroll @5xl:overflow-y-auto"
      actions={
        <Link to="/recommendations" className="text-xs font-medium text-primary hover:underline">
          {t("Open Home Screens")}
        </Link>
      }
    >
      {state.error && !state.data ? (
        <ErrorPanel error={state.error} onRetry={() => void state.reload()} />
      ) : state.loading && !state.data ? (
        <LoadingRows rows={4} />
      ) : rows.length === 0 ? (
        <EmptyState icon={<Film />} title={t("No row data yet")} className="py-6" />
      ) : (
        <ol className="flex flex-col gap-y-2.5 @max-5xl:[&>li:nth-child(n+7)]:hidden">
          {rows.map((r, i) => {
            const rate = r.lowSample ? null : r.playRate;
            return (
              <li
                key={r.hubId}
                className="w-full"
                title={tn(
                  r.plays7d,
                  "{count} play from {impressions} impressions in 7 days",
                  "{count} plays from {impressions} impressions in 7 days",
                  { impressions: formatNumber(r.impressions7d, 0) },
                )}
              >
                <div className="mb-1 flex items-baseline gap-2 text-sm">
                  <span className="shrink-0 tabular-nums text-fg-subtle">{i + 1}</span>
                  <span className="min-w-0 flex-1 text-fg [overflow-wrap:anywhere]">
                    {r.title === "other" ? t("Other") : r.title}
                  </span>
                  {rate !== null ? (
                    <span className="shrink-0 tabular-nums text-fg-muted">
                      {formatPercent(rate, 1)}
                    </span>
                  ) : null}
                </div>
                <div className="h-1.5 rounded-full bg-bg-subtle">
                  <div
                    className="h-full rounded-full bg-primary"
                    style={{ width: `${rate !== null ? (rate / maxRate) * 100 : 0}%` }}
                  />
                </div>
                <p className="mt-0.5 flex flex-wrap gap-x-2 text-[11px] text-fg-subtle">
                  <span>
                    {tn(r.plays7d, "{count} play", "{count} plays")} ·{" "}
                    {tn(r.impressions7d, "{count} impression", "{count} impressions")}
                  </span>
                  {rate === null ? <span>{t("Not enough data yet")}</span> : null}
                </p>
              </li>
            );
          })}
        </ol>
      )}
    </DashboardPanel>
  );
}
