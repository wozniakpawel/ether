import type { Job } from "./dvr";
import { toast } from "@braedonsaunders/appkit-ui";
import { useCallback, useEffect, useMemo, useState, type ReactNode } from "react";
import { Segmented } from "../../components/fields";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { t, tn } from "../../i18n";
import { PageStatusLine } from "../../components/PageHeader";
import { useLocale } from "../../i18n/react";
import { errorMessage } from "../../lib/api";
import { formatNumber } from "../../lib/format";
import { useDebouncedValue, useInterval } from "../../lib/hooks";
import { LIVE_APPS, liveAppName } from "./ChannelApps";
import { GuideSourceList, GuideWorkbench, type MappingView } from "./GuideData";
import { GuideGrid } from "./GuideGrid";
import {
  channelMatchesScope,
  filterGuideChannels,
  groupGuideChannels,
  scopeValue,
  type ChannelScope,
  type GuideAppFilter,
} from "./guide-filter";
import {
  hasListings,
  MINUTE,
  groupBy,
  isChannelSource,
  sortByNumber,
  tv,
  type Channel,
  type ChannelSummary,
  type Coverage,
  type OwnerGroup,
  type Programme,
  type Source,
} from "./model";

const HOUR = 60 * MINUTE;
const GUIDE_APP_KEY = "ether:guide-app";

function readStored(key: string): string | null {
  try {
    return typeof localStorage !== "undefined" ? localStorage.getItem(key) : null;
  } catch {
    return null;
  }
}

function writeStored(key: string, value: string): void {
  try {
    if (typeof localStorage !== "undefined") localStorage.setItem(key, value);
  } catch {
    /* ignore storage errors */
  }
}

function initialGuideApp(stored: string | null): GuideAppFilter {
  if (stored === "all" || stored === "vela") return stored;
  return LIVE_APPS.includes(stored as (typeof LIVE_APPS)[number])
    ? (stored as GuideAppFilter)
    : "all";
}

function windowStart(shiftHours: number): Date {
  const d = new Date();
  d.setMinutes(0, 0, 0);
  return new Date(d.getTime() - HOUR + shiftHours * HOUR);
}

type Sub = "grid" | "mapping";

/**
 * The Guide tab as one full-width page: the TV guide grid and channel mapping
 * behind a segmented control in one toolbar row.
 */
export function GuidePage({
  initialSub = "grid",
  channels,
  sources,
  ownerGroups = [],
  scope,
  onScopeChange,
  mappingView,
  onMappingViewChange,
  toolbarActions,
  coverage,
  query,
  guideUntil,
  missingCount,
  selectedChannelId,
  guideSourceId,
  onSelectGuideSource,
  onSelectChannel,
  onInspect,
  recordingJobs,
  onPlay,
  onMapChannel,
  onToggleFavorite,
  onAddGuideSource,
  onAddPlaylistSource,
  onEditSource,
  onReload,
}: {
  /** The guide-data route opens on channel mapping, the Guide tab on the grid. */
  initialSub?: Sub;
  channels: ChannelSummary[];
  sources: Source[];
  ownerGroups?: OwnerGroup[];
  scope: ChannelScope;
  onScopeChange: (scope: ChannelScope) => void;
  mappingView?: MappingView;
  onMappingViewChange: (view: MappingView) => void;
  toolbarActions: ReactNode;
  coverage: Map<string, Coverage> | null;
  query: string;
  /** When listings run out (ms); undefined when some channel never runs out. */
  guideUntil?: number;
  missingCount: number | null;
  selectedChannelId: string | null;
  guideSourceId: string | null;
  onSelectGuideSource: (id: string | null) => void;
  onSelectChannel: (id: string) => void;
  recordingJobs?: ReadonlyMap<string, Job>;
  onInspect: (c: Channel, p: Programme) => void;
  onPlay: (c: Channel) => void;
  onMapChannel: (id: string) => void;
  onToggleFavorite?: (c: Channel) => void;
  onAddGuideSource?: () => void;
  onAddPlaylistSource?: () => void;
  onEditSource: (id: string) => void;
  onReload: () => Promise<void>;
}) {
  const { locale } = useLocale();
  const [sub, setSub] = useState<Sub>(initialSub === "mapping" ? "mapping" : "grid");
  const [app, setApp] = useState<GuideAppFilter>(() => initialGuideApp(readStored(GUIDE_APP_KEY)));
  const [mappingToolbar, setMappingToolbar] = useState<HTMLDivElement | null>(null);
  const changeApp = (next: GuideAppFilter) => {
    setApp(next);
    writeStored(GUIDE_APP_KEY, next);
  };
  const [now, setNow] = useState(() => Date.now());
  useInterval(() => setNow(Date.now()), 30_000);

  const guideSource = guideSourceId ? sources.find((s) => s.id === guideSourceId) : undefined;

  // Coverage over live IPTV channels (virtual channels build their own).
  const live = useMemo(() => channels.filter((c) => c.kind === "iptv" && c.enabled), [channels]);
  const missing = useMemo(
    () => live.filter((c) => coverage && !hasListings(coverage.get(c.id))).length,
    [live, coverage],
  );
  const missingLabel = missingCount ?? missing;

  const guideChannels = useMemo(
    () => channels.filter((channel) => channelMatchesScope(channel, scope)),
    [channels, scope],
  );
  const groupChoices = useMemo(() => {
    const groups = groupGuideChannels(channels);
    const sourceNames = new Map(sources.map((source) => [source.id, source.name]));
    const bySource = new Map(
      sources.filter(isChannelSource).map((source) => [source.id, new Set<string>()]),
    );
    for (const channel of channels) {
      if (channel.kind === "virtual") continue;
      const sourceId = channel.sourceId ?? "";
      const names = bySource.get(sourceId) ?? new Set<string>();
      names.add(channel.group ?? "");
      bySource.set(sourceId, names);
    }
    const choices: { scope: ChannelScope; label: string; group?: string }[] = [
      { scope: { kind: "every" }, label: t("All groups") },
      ...ownerGroups.map((group) => ({
        scope: { kind: "ownerGroup" as const, id: group.id },
        label: group.name,
        group: t("Your groups"),
      })),
    ];
    if (channels.some((channel) => channel.kind === "virtual") || scope.kind === "virtual") {
      choices.push({
        scope: { kind: "virtual" },
        label: t("Virtual channels"),
        group: t("Your groups"),
      });
    }
    const namedChoices = new Set<string>();
    for (const [names, filter, label] of [
      [groups.yours, "yours", t("Your groups")],
      [groups.provider, "provider", t("Provider groups")],
    ] as const) {
      if (!names.length) continue;
      if (filter !== "yours" || !ownerGroups.length) {
        choices.push({ scope: { kind: "named", filter }, label, group: label });
      }
      for (const name of names) {
        if (namedChoices.has(name)) continue;
        namedChoices.add(name);
        choices.push({
          scope: { kind: "named", filter: `name:${name}` },
          label: name,
          group: label,
        });
      }
    }
    for (const [sourceId, names] of bySource) {
      const sourceName = sourceNames.get(sourceId) || sourceId || "IPTV";
      choices.push({
        scope: { kind: "source", sourceId },
        label: sourceName,
        group: t("Providers"),
      });
      for (const name of names) {
        choices.push({
          scope: { kind: "providerGroup", sourceId, group: name },
          label: name || t("Ungrouped"),
          group: sourceName,
        });
      }
    }
    return choices;
  }, [channels, ownerGroups, scope.kind, sources, locale]);

  const groupPicker =
    groupChoices.length > 1 || scope.kind !== "every" ? (
      <ToolbarPicker
        ariaLabel={t("Group")}
        value={scopeValue(scope)}
        onChange={(value) => {
          const choice = groupChoices.find((choice) => scopeValue(choice.scope) === value);
          if (choice) onScopeChange(choice.scope);
        }}
        className="max-w-44"
        options={groupChoices.map((choice) => ({ ...choice, value: scopeValue(choice.scope) }))}
      />
    ) : null;

  const subTabs = (
    <Segmented
      ariaLabel={t("Guide")}
      size="sm"
      className="p-px"
      value={sub}
      onChange={setSub}
      options={[
        { value: "grid", label: t("TV guide") },
        {
          value: "mapping",
          label: `${t("Channel mapping")} · ${formatNumber(missingLabel)}`,
        },
      ]}
    />
  );

  // One toolbar row: these sit at the start of the grid's own toolbar.
  const gridFilters = (
    <div className="flex min-w-0 flex-wrap items-center gap-2">
      <ToolbarPicker
        ariaLabel={t("As seen in")}
        value={app}
        onChange={(v) => changeApp(v as GuideAppFilter)}
        options={[
          { value: "all", label: t("All apps") },
          ...LIVE_APPS.map((a) => ({ value: a, label: liveAppName(a) })),
        ]}
        searchable={false}
        menuClassName="w-48"
      />
      {groupPicker}
    </div>
  );

  return (
    <div className="flex min-h-0 min-w-0 flex-1 flex-col overflow-x-hidden">
      {sub !== "grid" ? (
        <div
          role="toolbar"
          aria-label={t("Channel mapping")}
          className="flex min-w-0 shrink-0 flex-wrap items-center gap-2 border-b border-border bg-surface px-3 py-2 sm:px-4"
        >
          {subTabs}
          {groupPicker}
          <div ref={setMappingToolbar} className="contents" />
          {toolbarActions}
        </div>
      ) : null}

      {sub === "grid" && missingCount ? (
        <div className="shrink-0 border-b border-border bg-surface px-3 py-2 sm:px-4">
          <PageStatusLine
            active="guide"
            status={[
              {
                id: "guide",
                level: "warn",
                summary: tn(
                  missingCount,
                  "{count} channel needs a guide",
                  "{count} channels need a guide",
                ),
                onOpen: () => setSub("mapping"),
              },
            ]}
          />
        </div>
      ) : null}
      {sub === "grid" ? (
        <TVGuide
          channels={guideChannels}
          app={app}
          query={query}
          now={now}
          guideUntil={guideUntil}
          toolbarStart={subTabs}
          toolbarFilters={gridFilters}
          toolbarActions={toolbarActions}
          selectedChannelId={selectedChannelId}
          onSelectChannel={onSelectChannel}
          onInspect={onInspect}
          recordingJobs={recordingJobs}
          onPlay={onPlay}
          onMapChannel={onMapChannel}
          onToggleFavorite={onToggleFavorite}
        />
      ) : (
        <div className="app-scroll flex min-h-0 min-w-0 flex-1 flex-col overflow-x-hidden lg:grid lg:grid-cols-[272px_minmax(0,1fr)] lg:overflow-hidden">
          <aside
            aria-label={t("Guide sources")}
            className="app-scroll shrink-0 border-b border-border bg-surface lg:min-h-0 lg:overflow-x-hidden lg:overflow-y-auto lg:border-b-0 lg:border-r"
          >
            <GuideSourceList
              query={query}
              lineup={channels}
              sources={sources}
              selected={guideSourceId}
              onSelect={onSelectGuideSource}
              onAddGuideSource={onAddGuideSource}
              now={now}
            />
          </aside>
          <div className="app-scroll min-h-0 min-w-0 flex-1 lg:overflow-x-hidden lg:overflow-y-auto">
            <GuideWorkbench
              channels={channels}
              query={query}
              sources={sources}
              scopedChannels={guideChannels}
              scopeKey={scopeValue(scope)}
              mappingView={mappingView}
              onMappingViewChange={onMappingViewChange}
              toolbarTarget={mappingToolbar}
              coverage={coverage}
              source={guideSource}
              showCoverageCard={false}
              onMapChannel={onMapChannel}
              onAddPlaylistSource={onAddPlaylistSource}
              onEditSource={onEditSource}
              onReload={onReload}
              now={now}
            />
          </div>
        </div>
      )}
    </div>
  );
}

/**
 * The EPG grid over the filtered lineup. GuideGrid virtualises rows and
 * reports the visible range; listings are fetched only for that window
 * (plus the first rows), never for the whole lineup.
 */
function TVGuide({
  channels,
  app,
  query,
  now,
  guideUntil,
  toolbarStart,
  toolbarFilters,
  toolbarActions,
  selectedChannelId,
  onSelectChannel,
  onInspect,
  recordingJobs,
  onPlay,
  onMapChannel,
  onToggleFavorite,
}: {
  channels: ChannelSummary[];
  app: GuideAppFilter;
  query: string;
  now: number;
  guideUntil?: number;
  toolbarStart?: ReactNode;
  toolbarFilters?: ReactNode;
  toolbarActions?: ReactNode;
  selectedChannelId: string | null;
  onSelectChannel: (id: string) => void;
  recordingJobs?: ReadonlyMap<string, Job>;
  onInspect: (c: Channel, p: Programme) => void;
  onPlay: (c: Channel) => void;
  onMapChannel: (id: string) => void;
  onToggleFavorite?: (c: Channel) => void;
}) {
  const [shift, setShift] = useState(0);
  const [range, setRange] = useState<[number, number]>([0, 40]);
  const [programmes, setProgrammes] = useState<Programme[]>([]);
  const [loading, setLoading] = useState(false);
  const from = useMemo(() => windowStart(shift), [shift]);
  const until = useMemo(() => new Date(from.getTime() + 24 * HOUR), [from]);

  const needle = query.trim().toLowerCase();
  const rows = useMemo(() => {
    const filtered = sortByNumber(filterGuideChannels(channels, { app, group: "" }));
    return needle
      ? filtered.filter((c) =>
          `${c.number} ${c.name} ${c.group ?? ""}`.toLowerCase().includes(needle),
        )
      : filtered;
  }, [channels, app, needle]);

  const guideIDs = useMemo(() => {
    const ids = new Set<string>();
    rows.slice(0, 120).forEach((c) => ids.add(c.id));
    rows.slice(range[0], range[1]).forEach((c) => ids.add(c.id));
    if (selectedChannelId) ids.add(selectedChannelId);
    return [...ids].join(",");
  }, [rows, range, selectedChannelId]);
  const debouncedIDs = useDebouncedValue(guideIDs, 150);

  useEffect(() => {
    if (!debouncedIDs) {
      setProgrammes([]);
      return;
    }
    const ctl = new AbortController();
    setLoading(true);
    tv.guide(from, until, debouncedIDs.split(","), ctl.signal)
      .then((ps) => {
        if (!ctl.signal.aborted) setProgrammes(ps ?? []);
      })
      .catch((e) => {
        if (!ctl.signal.aborted)
          toast.error(t("Couldn't load the guide"), { description: errorMessage(e) });
      })
      .finally(() => {
        if (!ctl.signal.aborted) setLoading(false);
      });
    return () => ctl.abort();
  }, [debouncedIDs, from, until]);

  const guide = useMemo(() => groupBy(programmes, (p) => p.channelId), [programmes]);
  const onRange = useCallback(
    (first: number, last: number) =>
      setRange((prev) => (prev[0] === first && prev[1] === last ? prev : [first, last])),
    [],
  );

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <GuideGrid
        toolbarStart={toolbarStart}
        toolbarFilters={toolbarFilters}
        toolbarActions={toolbarActions}
        // Summaries carry everything the grid's channel column reads.
        channels={rows as Channel[]}
        guide={guide}
        from={from}
        until={until}
        now={now}
        selected={selectedChannelId}
        onSelect={onSelectChannel}
        onInspect={onInspect}
        recordingJobs={recordingJobs}
        onPlay={onPlay}
        onMapGuide={(c) => onMapChannel(c.id)}
        onToggleFavorite={onToggleFavorite}
        guideUntil={guideUntil}
        onShift={(h) => setShift((s) => s + h)}
        onNow={() => setShift(0)}
        onRange={onRange}
        loading={loading}
        emptyHint={<p className="text-xs text-fg-muted">{t("No channels match.")}</p>}
      />
    </div>
  );
}
