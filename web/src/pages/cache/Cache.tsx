import {
  Badge,
  Button,
  Input,
  Popover,
  SettingsSection,
  Spinner,
  Switch,
  cn,
  toast,
} from "@braedonsaunders/appkit-ui";
import {
  ArrowLeft,
  ArrowUpRight,
  ChevronDown,
  HardDrive,
  Network,
  Settings2,
  Sparkles,
  Upload,
} from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { useApp } from "../../app-context";
import { useInlineConfigError } from "../../components/ConfigProblems";
import { MoreOptions } from "../../components/ConfigSection";
import { useViewers, viewerName } from "../../components/pickers";
import { Drawer } from "../../components/Drawer";
import { ResponsiveActions } from "../../components/ResponsiveActions";
import { RestartButton } from "../../components/RestartDrawer";
import { SaveBar, useDraft, useUnsavedGuard } from "../../components/SaveBar";
import { SettingsRow } from "../../components/SettingsRow";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { ErrorPanel } from "../../components/feedback";
import { Field, NumberInput, SecretInput } from "../../components/fields";
import { useRouteTab } from "../../components/layout";
import { PageSections, pageGutters } from "../../components/PageHeader";
import { Workspace } from "../../components/workspace";
import { localized, t, tn, tx } from "../../i18n";
import { api, apiFetch, ApiError } from "../../lib/api";
import { configFieldMessage, translateConfigMessage } from "../../lib/config-fields";
import { formatBytes, formatNumber, relativeTime } from "../../lib/format";
import { useAsync, useInterval } from "../../lib/hooks";
import type { ReleaseInfo } from "../../lib/releases";
import { REDACTED, type EtherConfig } from "../../lib/types";
import { LibraryCaches } from "../libraries/LibraryCache";
import { formatDuration, parseDuration, type DurationUnit } from "../settings/duration";
import { useDiscoverySettings } from "../viewers/sections/WatchlistDefaults";
import { CacheArtwork, useArtworkStorage } from "./CacheArtwork";
import { CacheLibrary } from "./CacheLibrary";
import { CacheExplorer } from "./CacheExplorer";
import { CacheOverview } from "./CacheOverview";
import { saveWarmingPin, WarmingPolicy } from "./WarmingControls";
import { CACHE_PRESETS, CachePresetCards, cachePresetKey } from "./presets";
import { preloadModeLabel, selectionReason, shelfStateLabel } from "./reasons";

const CACHE_TABS = localized(
  () =>
    [
      { key: "overview", label: t("Overview") },
      { key: "explorer", label: t("Explorer") },
      { key: "library", label: t("Library") },
      { key: "preloading", label: t("Preloading") },
      { key: "libraries", label: t("Libraries") },
      { key: "artwork", label: t("Artwork") },
    ] as const,
);

type Policy = EtherConfig["cache"];
export type CacheCause = {
  code: string;
  firstSeen?: string;
  shelf?: { reasonCodes?: string[]; score?: number; state?: string };
};
export type CacheRetention = {
  kind: "pinned" | "expiry" | "replay" | "lru";
  pins?: string[];
  days?: number;
  hours?: number;
  until?: string;
};
export type ReleaseReason = {
  causes: CacheCause[];
  retention: CacheRetention;
  file: string;
  source: string;
  indexer?: string;
  origin?: string;
  ratingKey?: number;
  cachedAt?: string;
  info?: ReleaseInfo;
};
export type SegmentSpan = {
  start: number;
  end: number;
};
export type ReleaseDetail = {
  releaseId: string;
  segments: number;
  estimatedTotal?: number;
  spanCount: number;
  spans: SegmentSpan[];
  coverage?: number[];
  firstCached?: string;
};
type Release = {
  ReleaseID: string;
  Title: string;
  Bytes: number;
  Size: number;
  Segments: number;
  Plays: number;
  LastUsed: string;
  LastPlayed: string;
  Pins: string[] | null;
  reason?: ReleaseReason;
};
type PreloadStatus = {
  state: string;
  message: string;
  title: string;
  fetched: number;
  size: number;
  allocated: number;
  ready: number;
  failed: number;
  paused: boolean;
  viewers?: number;
  lastSelectedAt?: string;
  emptySelectionReason?: string;
  deferredReason?: string;
  failureSummary?: Record<string, number>;
  selection?: {
    key: number;
    title: string;
    type: string;
    score: number;
    catalogue: number;
    household: number;
    reason: string;
    reasonCodes?: string[];
    reasonArgs?: Record<string, number>;
    state?: string;
  }[];
  items: {
    key: number;
    title: string;
    releaseId: string;
    size: number;
    complete: boolean;
    state?: string;
  }[];
};

function preloadWaitMessage(preload?: PreloadStatus) {
  if (preload?.paused) return t("Preloading is paused");
  switch (preload?.deferredReason) {
    case "playback":
      return t("Paused while someone is watching. The next check can run after playback stops.");
    case "disk-reserve":
      return t("Waiting for more free disk space");
    case "disk-unknown":
      return t("Could not check free disk space");
    case "owner":
      return t("Waiting for the server owner to sign in");
    case "disabled":
      return t("Preloading is turned off by the cache settings");
    case "retry":
      return t("Preloading will try again at the next check");
    default:
      return preload?.state === "disabled"
        ? t("Preloading is turned off by the cache settings")
        : "";
  }
}

function emptyPreloadSelection(source: string | undefined, preload?: PreloadStatus) {
  if (
    source !== "popular" &&
    source !== "recent" &&
    preload?.emptySelectionReason !== "no-requested-titles"
  ) {
    return t("Nothing to preload yet: Ether fills this from what your household watches");
  }
  if (!preload?.lastSelectedAt) return t("Waiting for the first selection");
  switch (preload.emptySelectionReason) {
    case "no-requested-titles":
      return t(
        "No titles selected. Only requested titles and titles already being watched can be chosen with these settings.",
      );
    default:
      return t("No titles selected. No available titles matched your preload settings.");
  }
}

function preloadFailureReasons(summary: PreloadStatus["failureSummary"]) {
  return [
    { count: summary?.quality, label: t("No release met the quality rules") },
    { count: summary?.source, label: t("The source failed") },
    { count: summary?.unavailable, label: t("No matching source was available") },
    { count: summary?.unplayable, label: t("The source contained no playable file") },
    { count: summary?.service, label: t("Could not find or open a source") },
    { count: summary?.read, label: t("Could not finish fetching the file") },
    { count: summary?.storage, label: t("The file did not stay in the cache") },
    { count: summary?.space, label: t("The source did not fit in the preload allocation") },
  ];
}

export type CacheSnapshot = {
  readingDrive?: boolean;
  files?:
    | {
        libraryKey: string;
        library: string;
        ref: string;
        name: string;
        size: number;
        lastOpen: string;
        inUse: boolean;
        retained?: boolean;
      }[]
    | null;
  policy?: Policy;
  shared?: boolean;
  clustered?: boolean;
  restartRequired?: boolean;
  storageError?: string;
  preload: PreloadStatus;
  used: number;
  budget: number;
  memory?: { requestedBytes: number; limitBytes: number; usedBytes: number };
  posters?: { bytes: number; count: number };
  directory: string;
  protectedBytes: number;
  releases: Release[];
  metrics: { hits: number; misses: number; servedBytes: number; evictedBytes: number };
  prefetch: {
    queued: number;
    running: number;
    completed: number;
    failed: number;
    dropped: number;
    current?: { title: string; cause: string };
  };
};

const GiB = 1024 ** 3,
  MiB = 1024 ** 2;

function DurationPicker({
  id,
  label,
  value,
  disabled,
  onChange,
}: {
  id: string;
  label: string;
  value: string;
  disabled?: boolean;
  onChange: (next: string) => void;
}) {
  const parsed = parseDuration(value);
  const count = Number(parsed.amount) || 0;
  return (
    <span className="flex items-center gap-2">
      <NumberInput
        id={id}
        aria-label={label}
        className="w-24"
        min={0}
        step={1}
        disabled={disabled}
        value={count}
        onChange={(n) => onChange(formatDuration(String(Math.max(0, n)), parsed.unit))}
      />
      <ToolbarPicker
        ariaLabel={t("{label} unit", { label })}
        disabled={disabled}
        value={parsed.unit}
        onChange={(u) => onChange(formatDuration(String(count), u as DurationUnit))}
        searchable={false}
        className="h-9 px-3 text-xs"
        menuClassName="w-32"
        options={[
          { value: "m", label: tn(count, "Minute", "Minutes") },
          { value: "h", label: tn(count, "Hour", "Hours") },
          { value: "d", label: tn(count, "Day", "Days") },
        ]}
      />
    </span>
  );
}

function ArtworkClearMenu({
  artwork,
  mediaBusy,
  onClearMedia,
}: {
  artwork: ReturnType<typeof useArtworkStorage>;
  mediaBusy: boolean;
  onClearMedia: () => Promise<void>;
}) {
  const [open, setOpen] = useState(false);
  return (
    <Popover
      open={open}
      onOpenChange={setOpen}
      align="end"
      className="w-52 p-1"
      trigger={
        <Button
          variant="outline"
          size="sm"
          aria-expanded={open}
          disabled={mediaBusy || artwork.busy}
          onClick={() => setOpen(!open)}
        >
          {t("Clear cache")} <ChevronDown size={14} aria-hidden />
        </Button>
      }
    >
      <Button
        variant="ghost"
        className="w-full justify-start"
        disabled={!artwork.storage.data?.workingBytes}
        onClick={() => {
          setOpen(false);
          if (window.confirm(t("Clear working artwork? Kept images will stay."))) {
            void artwork.change("/cache/artwork/clear-working", { method: "POST" });
          }
        }}
      >
        {t("Working artwork")}
      </Button>
      <Button
        variant="ghost"
        className="w-full justify-start"
        onClick={() => {
          setOpen(false);
          void onClearMedia();
        }}
      >
        {t("Playback cache")}
      </Button>
    </Popover>
  );
}

async function loadCacheSnapshot(path: string, signal: AbortSignal): Promise<CacheSnapshot | null> {
  try {
    const snapshot = await apiFetch<CacheSnapshot | { pending: true }>(path, {
      signal: AbortSignal.any([signal, AbortSignal.timeout(10_000)]),
    });
    return "pending" in snapshot ? null : snapshot;
  } catch (error) {
    if (error instanceof ApiError) {
      if (error.code === "cache_snapshot_pending") return null;
      if (error.status === 401 || error.status === 403) throw error;
      const detail = (error.body as { error?: string | { message?: unknown } } | null)?.error;
      const message = typeof detail === "string" ? detail : detail?.message;
      if (typeof message === "string" && message.trim()) throw new Error(message);
    }
    throw new Error(t("Could not load cache information."));
  }
}

function retainKnownCacheValues(snapshot: CacheSnapshot, previous?: CacheSnapshot): CacheSnapshot {
  if (!snapshot.readingDrive || !previous || snapshot.directory !== previous.directory)
    return snapshot;
  return {
    ...snapshot,
    used: snapshot.used || previous.used,
    protectedBytes: snapshot.protectedBytes || previous.protectedBytes,
    posters:
      snapshot.posters?.count || snapshot.posters?.bytes ? snapshot.posters : previous.posters,
    files: snapshot.files ?? previous.files,
    releases: snapshot.releases.length ? snapshot.releases : previous.releases,
  };
}

export default function Cache() {
  const { boot, health } = useApp();
  const persistent = boot.capabilities?.["cache.persistent"] !== false;
  const policyEditable =
    persistent &&
    !boot.locked?.some(
      (path) =>
        path.startsWith("cache.") &&
        ![
          "cache.memoryBytes",
          "cache.nasShare",
          "cache.username",
          "cache.password",
          "cache.preloadSource",
        ].includes(path) &&
        !(path === "cache.storage" && boot.environmentLocks?.["cache.nasShare"]),
    );
  const env = boot.environmentLocks ?? {};
  const tabs = CACHE_TABS.filter((item) => {
    if (item.key === "preloading") return policyEditable;
    if (item.key === "explorer") return persistent;
    return true;
  });
  const config = useAsync(() => api.getConfig(), []);
  const tab = useRouteTab(tabs);
  const [params, setParams] = useSearchParams();
  const preloadSection = params.get("section");
  const showPreloadSettings = preloadSection !== "activity" && preloadSection !== "selection";

  const explorer = tab === "explorer";
  const artwork = useArtworkStorage(tab === "artwork");
  const snapshotKind = explorer ? "files" : "summary";
  const previousSnapshots = useRef<Partial<Record<"files" | "summary", CacheSnapshot>>>({});
  const live = useAsync(
    async (signal) => {
      const result = await loadCacheSnapshot(explorer ? "/cache/?files=1" : "/cache/", signal);
      signal.throwIfAborted();
      const previous = previousSnapshots.current[snapshotKind] ?? previousSnapshots.current.summary;
      if (!result) return { snapshot: previous, readingDrive: true, pending: true };
      const snapshot = retainKnownCacheValues(result, previous);
      previousSnapshots.current[snapshotKind] = snapshot;
      return { snapshot, readingDrive: result.readingDrive === true, pending: false };
    },
    [],
    snapshotKind,
  );
  const snap = live.data?.snapshot;
  const readingDrive = live.data?.readingDrive === true;
  const discovery = useDiscoverySettings();

  // Keep the explorer live, and back off after failures.
  const [pollFailures, setPollFailures] = useState(0);
  useEffect(() => {
    if (live.error) setPollFailures((n) => Math.min(n + 1, 4));
    else if (live.data) setPollFailures(0);
  }, [live.error, live.data]);
  useInterval(
    () => {
      if (!live.loading) void live.reload();
    },
    live.data?.pending ? 1_000 : Math.min(5000 * 2 ** pollFailures, 60_000),
  );
  const { draft, setDraft, dirty, reset, rebase } = useDraft<Policy>(config.data?.cache);
  useUnsavedGuard(dirty);
  const [saving, setSaving] = useState(false),
    [error, setError] = useState<unknown>(null);
  const [pinningKey, setPinningKey] = useState<string | null>(null);
  const [libraryImportOpen, setLibraryImportOpen] = useState(false);
  useEffect(() => {
    if (tab !== "library") setLibraryImportOpen(false);
  }, [tab]);
  const [editor, setEditor] = useState<"profiles" | "policy" | null>(null);
  const [profileChoice, setProfileChoice] = useState<{
    key: string;
    name: string;
    values: Partial<Policy>;
  } | null>(null);
  const navigate = useNavigate();
  const [unit, setUnit] = useState<"GiB" | "TiB">("GiB");
  const [busy, setBusy] = useState<string | null>(null);
  const cacheConflict = error instanceof ApiError && error.status === 409;
  const fields = error instanceof ApiError ? error.fields : undefined;
  const dirProblems =
    editor === "policy"
      ? fields?.filter(({ field }) =>
          ["cache.dir", "cache.nasShare", "cache.password"].includes(field),
        )
      : undefined;
  const dirProblem = dirProblems?.find(({ field }) => field !== "cache.password");
  const passwordProblem = dirProblems?.find(({ field }) => field === "cache.password");
  const passwordError = passwordProblem && configFieldMessage(passwordProblem);
  const dirError = dirProblem && configFieldMessage(dirProblem);
  useInlineConfigError(error, dirProblems);
  const activeDirectory = snap?.directory ?? config.data?.cache.dir ?? "";
  const disk = useAsync(() => api.disk(activeDirectory), [activeDirectory]);
  const draftUsesActiveDisk =
    draft?.storage === "shared" && draft.nasShare
      ? draft.nasShare === snap?.policy?.nasShare
      : draft?.dir === activeDirectory;
  const patch = (v: Partial<Policy>) => {
    if (
      dirProblems?.length &&
      ["dir", "nasShare", "storage", "username", "password"].some((key) => key in v)
    ) {
      setError(null);
    }
    setDraft((d) =>
      d
        ? { ...d, ...v, ...(env["cache.preloadSource"] ? { preloadSource: d.preloadSource } : {}) }
        : d,
    );
  };

  async function pinTitle(titleKey: string) {
    const current = config.data;
    if (!current || saving || pinningKey !== null) return;
    const key = Number(titleKey);
    const withPin = (policy: Policy): Policy => ({
      ...policy,
      keepWarmTitles: [...new Set([...(policy.keepWarmTitles ?? []), key])],
    });
    setPinningKey(titleKey);
    try {
      await saveWarmingPin(key, true);
      const cache = withPin(current.cache);
      config.setData({ ...current, cache });
      rebase(cache, withPin);
    } finally {
      setPinningKey(null);
    }
  }

  async function save() {
    const saved = config.data?.cache;
    if (!draft || !saved || saving || pinningKey !== null) return;
    setSaving(true);
    setError(null);
    try {
      const changes = Object.fromEntries(
        (Object.keys(draft) as (keyof Policy)[])
          .filter(
            (key) =>
              key !== "memoryBytes" &&
              !(key === "preloadSource" && env["cache.preloadSource"]) &&
              !(key === "dir" && draft.storage === "shared" && draft.nasShare) &&
              JSON.stringify(draft[key]) !== JSON.stringify(saved[key]),
          )
          .map((key) => [key, draft[key]]),
      );
      await apiFetch("/config/cache", { method: "PATCH", body: JSON.stringify(changes) });
      await config.reload();
      await live.reload();
      setEditor(null);
      setProfileChoice(null);
      toast.success(t("Cache policy saved"));
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  }

  async function action(path: string, body?: unknown) {
    setBusy(path);
    setError(null);
    try {
      await apiFetch(`/cache/${path}`, {
        method: "POST",
        ...(body ? { body: JSON.stringify(body) } : {}),
      });
      await live.reload();
      if (path === "warm") toast.success(t("Resume warming requested"));
    } catch (e) {
      setError(e);
    } finally {
      setBusy(null);
    }
  }

  async function clearAll() {
    if (
      !window.confirm(
        t(
          "Clear cache? Everything cached is removed, including the openings kept for titles people are partway through; they cache again on the next play. Stop playback first.",
        ),
      )
    )
      return;
    setBusy("clear-all");
    setError(null);
    try {
      const result = await apiFetch<{ freedBytes: number; complete: boolean }>("/cache/clear-all", {
        method: "POST",
      });
      toast.success(t("Freed {size}", { size: formatBytes(result.freedBytes) }));
      if (!result.complete)
        toast.info(
          t("A few files are still being written and were kept. Clear again in a minute."),
        );
      await live.reload();
    } catch (e) {
      setError(e);
    } finally {
      setBusy(null);
    }
  }

  async function clearRelease(releaseId: string, title: string, block: boolean): Promise<boolean> {
    const question = block
      ? t(
          "Clear cached bytes for {title} and block this release from future playback? Active or paused playback must be stopped first. Protected bytes may remain until background work ends. You can unblock it in the release controls.",
          { title },
        )
      : t(
          "Clear cached bytes for {title}? The release stays playable and is fetched again the next time it plays. Active or paused playback must be stopped first. Protected bytes may remain until background work ends.",
          { title },
        );
    if (!window.confirm(question)) return false;
    const path = block ? "clear-block" : "clear";
    setBusy(path);
    setError(null);
    try {
      const result = await apiFetch<{ cleared: boolean; message: string }>(`/cache/${path}`, {
        method: "POST",
        body: JSON.stringify({ releaseId }),
      });
      await live.reload();
      if (result.cleared) toast.success(result.message);
      else setError(new Error(result.message));
      return result.cleared;
    } catch (e) {
      setError(e);
      return false;
    } finally {
      setBusy(null);
    }
  }

  if (!draft)
    return (
      <Workspace title={t("Cache")}>
        {config.error ? (
          <ErrorPanel error={config.error} onRetry={() => void config.reload()} />
        ) : (
          <div className="grid flex-1 place-items-center">
            <Spinner label={t("Loading cache")} />
          </div>
        )}
      </Workspace>
    );

  const preloadStatusTab = tab === "preloading" && !showPreloadSettings;
  const showSnapshotError = tab === "overview" || explorer || preloadStatusTab;
  const snapshotLoading = !snap && !live.error;
  const storage = health.find((h) => h.id === "storage");
  const used = snap?.used ?? 0;
  const saved = config.data!.cache;
  const matched = cachePresetKey(saved);
  const savedPreset = CACHE_PRESETS.find((p) => p.key === matched);
  const policyName =
    saved.mode === "off" || matched === "pass-through"
      ? t("No disk cache")
      : savedPreset?.name || t("Custom policy");
  const activePolicyName = snap?.policy
    ? snap.policy.mode === "off"
      ? t("No disk cache")
      : (CACHE_PRESETS.find((p) => p.key === cachePresetKey(snap.policy!))?.name ??
        t("Custom policy"))
    : policyName;
  // The preset line names a preset only when every value it sets matches the saved policy.
  const presetLineName = (() => {
    if (saved.mode === "off" || matched === "pass-through") return t("No disk cache");
    if (!savedPreset) return t("Custom policy");
    const exact = (Object.keys(savedPreset.values) as (keyof Policy)[]).every((k) => {
      const want = savedPreset.values[k];
      const have =
        saved[k] ?? (typeof want === "boolean" ? false : typeof want === "number" ? 0 : want);
      return JSON.stringify(have) === JSON.stringify(want);
    });
    return exact ? savedPreset.name : t("Custom policy");
  })();
  const presetLineText =
    presetLineName === t("No disk cache")
      ? t("Streams without keeping playback data in the disk cache.")
      : presetLineName === t("Custom policy")
        ? t("Your saved settings do not match one of the presets.")
        : (savedPreset?.description ?? "");
  const preloadSource = env["cache.preloadSource"] ? saved.preloadSource : draft.preloadSource;
  const cataloguePreload = preloadSource === "popular" || preloadSource === "recent";
  const enabled = draft.mode !== "off",
    speculate = enabled && !draft.disableSpeculation,
    shelfEnabled = enabled && Boolean(draft.preloadEnabled);
  const openingWindowMode = draft.detailBytes ? "fixed" : "automatic";

  const preloadWait = preloadWaitMessage(snap?.preload);
  const preloadActivityMessage =
    preloadWait ||
    (snap?.preload.state === "selecting"
      ? t("Choosing titles to preload")
      : snap?.preload.state === "ready"
        ? t("Preload check finished")
        : snap?.preload.message) ||
    (saved.preloadEnabled ? "" : t("Enable movie and TV preloading to build a local shelf."));
  const preloadFailures = preloadFailureReasons(snap?.preload.failureSummary).filter(
    (reason) => reason.count,
  );
  const storageScope = snap?.shared
    ? snap.clustered
      ? { label: t("Shared cluster pool"), compact: t("Cluster") }
      : { label: t("NAS storage"), compact: "NAS" }
    : { label: t("This node"), compact: t("Local") };

  return (
    <Workspace
      title={t("Cache")}
      showTitleBadgesOnPhone
      titleBadges={
        <Badge variant="secondary" title={storageScope.label} className="max-sm:px-1.5">
          <span className="max-sm:sr-only">{storageScope.label}</span>
          <span className="max-w-8 truncate sm:hidden" aria-hidden>
            {storageScope.compact}
          </span>
        </Badge>
      }
      actions={
        <>
          {dirty && <Badge variant="warning">{t("Unsaved policy")}</Badge>}
          <ResponsiveActions
            secondary={
              tab === "artwork" ? (
                <ArtworkClearMenu
                  artwork={artwork}
                  mediaBusy={busy !== null}
                  onClearMedia={clearAll}
                />
              ) : (
                <Button
                  variant="outline"
                  size="sm"
                  disabled={busy !== null}
                  onClick={() => void clearAll()}
                >
                  {t("Clear cache")}
                </Button>
              )
            }
            menuItems={
              tab === "artwork"
                ? [
                    {
                      key: "clear-working-artwork",
                      label: t("Working artwork"),
                      disabled:
                        busy !== null || artwork.busy || !artwork.storage.data?.workingBytes,
                      onSelect: () => {
                        if (window.confirm(t("Clear working artwork? Kept images will stay."))) {
                          void artwork.change("/cache/artwork/clear-working", { method: "POST" });
                        }
                      },
                    },
                    {
                      key: "clear-playback-cache",
                      label: t("Playback cache"),
                      disabled: busy !== null || artwork.busy,
                      onSelect: () => void clearAll(),
                    },
                  ]
                : [
                    ...(tab === "library"
                      ? [
                          {
                            key: "import-existing-setup",
                            label: t("Import an existing setup"),
                            icon: Upload,
                            onSelect: () => setLibraryImportOpen(true),
                          },
                        ]
                      : []),
                    {
                      key: "clear-cache",
                      label: t("Clear cache"),
                      disabled: busy !== null,
                      onSelect: () => void clearAll(),
                    },
                  ]
            }
            primary={
              policyEditable ? (
                <Button size="sm" onClick={() => setEditor("policy")}>
                  <Settings2 size={14} /> {t("Edit policy")}
                </Button>
              ) : (
                <span className="text-xs text-fg-muted">{t("Fixed by operator policy")}</span>
              )
            }
          />
        </>
      }
      notices={
        <>
          {storage && (
            <div
              role="status"
              title={storage.details.join("\n")}
              className="flex shrink-0 flex-col gap-0.5 border-b border-warning/20 bg-warning/10 px-5 py-2 text-xs text-warning"
            >
              <span className="font-medium">{storage.summary}</span>
              <span>
                {storage.details[0]} {storage.note}
              </span>
            </div>
          )}
          {snap?.restartRequired && (
            <div
              role="status"
              className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-warning/20 bg-warning/10 px-5 py-2 text-xs text-warning"
            >
              <span>
                {t(
                  "Storage change saved. Restart this node to use the new backend or folder. The overview shows the currently active cache.",
                )}
              </span>
              <RestartButton
                context={t("Restarting puts your new cache storage to work.")}
                label={t("Restart now")}
              />
            </div>
          )}
          {snap?.storageError && (
            <div
              role="alert"
              className="shrink-0 border-b border-danger/20 bg-danger/10 px-5 py-2 text-xs text-danger"
            >
              {t(
                "{error}. Cache writes are suspended until the mount and database are available.",
                {
                  error: translateConfigMessage(snap.storageError),
                },
              )}
            </div>
          )}
        </>
      }
      tabs={{
        ariaLabel: t("Cache sections"),
        active: tab,
        onSelect: (key) => navigate(`/cache/${key}`),
        tabs: tabs.map((tabDef) =>
          tabDef.key === "explorer" && snap?.releases.length
            ? { ...tabDef, count: snap.releases.length }
            : tabDef,
        ),
      }}
    >
      <div className="workspace-scroll-pane @container flex flex-1 flex-col lg:min-h-0">
        <main
          aria-label={
            tab === "overview"
              ? t("Cache overview")
              : tab === "explorer"
                ? t("Cache explorer")
                : tab === "library"
                  ? t("Release library")
                  : tab === "libraries"
                    ? t("Library file caches")
                    : tab === "artwork"
                      ? t("Artwork")
                      : t("Cache preloading")
          }
          className={cn(
            "app-scroll flex flex-1 flex-col lg:min-h-0",
            tab === "explorer"
              ? "lg:overflow-hidden"
              : tab === "overview"
                ? "lg:overflow-y-auto cockpit:overflow-hidden"
                : "lg:overflow-y-auto",
          )}
        >
          {error && editor === null ? (
            <div className="shrink-0 px-4 pt-3">
              <ErrorPanel error={error} messageAsTitle={cacheConflict} />
            </div>
          ) : null}
          {showSnapshotError && live.error ? (
            <div className="shrink-0 px-4 pt-3">
              <ErrorPanel
                error={live.error}
                messageAsTitle={!(live.error instanceof ApiError)}
                onRetry={live.reloadIfIdle}
              />
            </div>
          ) : null}
          {tab === "overview" ? (
            <div className={cn(pageGutters, "py-4 sm:py-6 cockpit:min-h-0 cockpit:flex-1")}>
              <CacheOverview
                snapshot={snap}
                readingDrive={readingDrive}
                policy={snap?.policy ?? saved}
                name={activePolicyName}
                freeBytes={disk.data?.freeBytes}
                memoryBytes={saved.memoryBytes ?? 0}
                memoryLocked={Boolean(
                  boot.locked?.some((path) => path === "cache" || path === "cache.memoryBytes"),
                )}
                onMemorySaved={async () => {
                  await config.reload();
                  await live.reload();
                }}
                busy={busy !== null}
                onProfile={
                  policyEditable
                    ? () => {
                        setProfileChoice(null);
                        setEditor("profiles");
                      }
                    : undefined
                }
                onExplore={persistent ? () => navigate("/cache/explorer") : undefined}
                onPreloading={policyEditable ? () => navigate("/cache/preloading") : undefined}
                onWarm={policyEditable ? () => void action("warm") : undefined}
              />
            </div>
          ) : tab === "explorer" ? (
            snap || readingDrive ? (
              <div className={cn(pageGutters, "flex flex-1 flex-col py-4 sm:py-6 lg:min-h-0")}>
                <CacheExplorer
                  snapshot={snap ? { ...snap, policy: snap.policy ?? saved } : undefined}
                  readingDrive={readingDrive}
                  policyName={activePolicyName}
                  busy={busy !== null}
                  onPin={(releaseId, pinned) => void action("pin", { releaseId, pinned })}
                  onClearFile={(libraryKey, ref, name) => {
                    if (window.confirm(t("Clear {name}?", { name })))
                      void action("clear-file", { libraryKey, ref });
                  }}
                  onClear={(id, title, block) => clearRelease(id, title, block)}
                />
              </div>
            ) : snapshotLoading ? (
              <div className="grid flex-1 place-items-center">
                <Spinner label={t("Loading cache")} />
              </div>
            ) : null
          ) : tab === "library" ? (
            <div className={cn(pageGutters, "py-4 sm:py-6")}>
              <CacheLibrary
                importOpen={libraryImportOpen}
                onImportOpenChange={setLibraryImportOpen}
              />
            </div>
          ) : tab === "artwork" ? (
            <CacheArtwork artwork={artwork} />
          ) : tab === "libraries" ? (
            <div className={cn(pageGutters, "py-4 sm:py-6")}>
              <LibraryCaches />
            </div>
          ) : (
            <div className={cn(pageGutters, "space-y-5 py-4 sm:py-6")}>
              <PageSections
                ariaLabel={t("Preloading")}
                active={showPreloadSettings ? "settings" : preloadSection!}
                onSelect={(key) => setParams(key === "settings" ? {} : { section: key })}
                tabs={[
                  { key: "settings", label: t("Settings") },
                  { key: "activity", label: t("Preload activity") },
                  { key: "selection", label: t("Preload selection") },
                ]}
              />
              <div hidden={!showPreloadSettings} className="space-y-5">
                <div
                  data-testid="cache-preset-line"
                  className="flex flex-wrap items-center gap-x-3 gap-y-1 rounded-xl border border-border bg-surface px-4 py-3 text-sm"
                >
                  <span className="text-xs font-semibold uppercase tracking-[.16em] text-fg-muted">
                    {t("Cache preset")}
                  </span>
                  <span className="font-semibold text-fg">{presetLineName}</span>
                  <span className="text-fg-muted">{presetLineText}</span>
                  {policyEditable && (
                    <button
                      type="button"
                      className="ml-auto rounded font-medium text-primary underline-offset-2 hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary max-md:min-h-10"
                      onClick={() => {
                        setProfileChoice(null);
                        setEditor("profiles");
                      }}
                    >
                      {t("Change preset")}
                    </button>
                  )}
                </div>
                {!enabled && (
                  <div
                    role="status"
                    className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-warning/25 bg-warning/10 px-4 py-3 text-xs text-warning"
                  >
                    <span>
                      {t(
                        "Persistent media caching is turned off in your storage policy. Turn retention back on in Edit policy to enable warming and preloading.",
                      )}
                    </span>
                    <Button variant="secondary" size="sm" onClick={() => setEditor("policy")}>
                      <Settings2 size={14} /> {t("Edit policy")}
                    </Button>
                  </div>
                )}
                <SettingsSection title={t("Opening & playback warming")}>
                  <SettingsRow
                    setting="allow-opening-and-resume-warming"
                    title={
                      <label htmlFor="cache-allow-warming">
                        {t("Allow opening and resume warming")}
                      </label>
                    }

                    control={
                      <Switch
                        id="cache-allow-warming"
                        aria-label={t("Allow opening and resume warming")}
                        checked={speculate}
                        disabled={!enabled}
                        onChange={(e) => patch({ disableSpeculation: !e.currentTarget.checked })}
                      />
                    }
                  />
                  <SettingsRow
                    setting="warm-detail-pages"
                    title={<label htmlFor="cache-detail-warmup">{t("Warm detail pages")}</label>}
                    description={t(
                      "Opening a movie or episode prepares its source and opening bytes. Shows warm their On Deck episode when supported.",
                    )}
                    control={
                      <Switch
                        id="cache-detail-warmup"
                        aria-label={t("Warm detail pages")}
                        checked={draft.detailWarmup !== "off"}
                        disabled={!speculate}
                        onChange={(e) =>
                          patch({ detailWarmup: e.currentTarget.checked ? "on" : "off" })
                        }
                      />
                    }
                  />
                  <SettingsRow
                    setting="prepare-the-next-episode"
                    title={
                      <label htmlFor="cache-next-episode">{t("Prepare the next episode")}</label>
                    }

                    control={
                      <Switch
                        id="cache-next-episode"
                        aria-label={t("Prepare the next episode")}
                        checked={draft.prefetchNextEpisode}
                        disabled={!speculate}
                        onChange={(e) => patch({ prefetchNextEpisode: e.currentTarget.checked })}
                      />
                    }
                  />
                  <SettingsRow
                    setting="keep-resume-points-warm"
                    title={
                      <label htmlFor="cache-resume-warm">{t("Keep resume points warm")}</label>
                    }
                    description={t(
                      "When on, Ether automatically gets your place in unfinished movies and episodes ready to resume.",
                    )}
                    control={
                      <Switch
                        id="cache-resume-warm"
                        aria-label={t("Keep resume points warm")}
                        checked={draft.keepInProgressWarm}
                        disabled={!speculate}
                        onChange={(e) => patch({ keepInProgressWarm: e.currentTarget.checked })}
                      />
                    }
                  />
                  {discovery.doc.error ? (
                    <div className="px-5 py-3">
                      <ErrorPanel
                        error={discovery.doc.error}
                        onRetry={() => void discovery.doc.reload()}
                      />
                    </div>
                  ) : (
                    <SettingsRow
                      setting="warm-up-new-arrivals"
                      title={<label htmlFor="watchlist-prewarm">{t("Warm up new arrivals")}</label>}
                      description={tx(
                        "Fetch the opening minutes as soon as a title becomes available, so it starts quickly. Needs {monitoring}.",
                        {
                          monitoring: (
                            <Link to="/viewers/watchlists" className="font-medium underline">
                              {t("watchlist monitoring in Viewers")}
                            </Link>
                          ),
                        },
                      )}
                      control={
                        discovery.draft ? (
                          <Switch
                            id="watchlist-prewarm"
                            aria-label={t("Warm up new arrivals")}
                            checked={discovery.draft.prewarm}
                            disabled={!discovery.draft.enabled || discovery.saving}
                            onChange={(e) =>
                              discovery.setDraft({
                                ...discovery.draft!,
                                prewarm: e.currentTarget.checked,
                              })
                            }
                          />
                        ) : (
                          <Spinner size={16} label={t("Loading watchlist settings")} />
                        )
                      }
                    />
                  )}
                  <SettingsRow
                    setting="read-ahead-while-playing"
                    title={
                      <label htmlFor="cache-playback-read-ahead">
                        {t("Read ahead while playing")}
                      </label>
                    }
                    description={t(
                      "Keeps the next minutes of whatever is playing downloaded to this cache, so a slow Usenet provider does not make viewers buffer. Uses spare connections; playback always comes first.",
                    )}
                    control={
                      <ToolbarPicker
                        id="cache-playback-read-ahead"
                        ariaLabel={t("Read ahead while playing")}
                        disabled={!enabled}
                        value={String(draft.playbackReadAheadMinutes ?? 5)}
                        onChange={(v) => patch({ playbackReadAheadMinutes: Number(v) })}
                        searchable={false}
                        className="h-9 w-full justify-between px-3 sm:w-auto sm:min-w-48"
                        options={[...new Set([0, 2, 5, 10, draft.playbackReadAheadMinutes ?? 5])]
                          .sort((a, b) => a - b)
                          .map((minutes) => ({
                            value: String(minutes),
                            label:
                              minutes === 0
                                ? t("Off")
                                : minutes === 5
                                  ? t("5 minutes (recommended)")
                                  : tn(minutes, "{count} minute", "{count} minutes"),
                          }))}
                      />
                    }
                  />
                  <MoreOptions
                    setting="playback-warming"
                    label={t("More options: Opening & playback warming")}
                  >
                    <SettingsRow
                      setting="opening-window"
                      title={<label htmlFor="cache-opening">{t("Opening window")}</label>}
                      description={
                        draft.detailBytes
                          ? t(
                              "2–64 MiB for detail pages. Larger windows use more bandwidth; startup still depends on the source and client.",
                            )
                          : t("Automatic: about 25 seconds of the source, capped at 256 MiB.")
                      }
                      control={
                        <span className="flex flex-wrap items-center gap-2">
                          <ToolbarPicker
                            id="cache-opening"
                            ariaLabel={t("Opening window")}
                            disabled={!speculate}
                            searchable={false}
                            value={openingWindowMode}
                            onChange={(mode) => {
                              if (mode !== openingWindowMode)
                                patch({ detailBytes: mode === "automatic" ? 0 : 32 * MiB });
                            }}
                            options={[
                              { value: "automatic", label: t("Automatic") },
                              { value: "fixed", label: t("Fixed size") },
                            ]}
                          />
                          {draft.detailBytes ? (
                            <span className="flex items-center gap-2">
                              <NumberInput
                                aria-label={t("Fixed size")}
                                className="w-28"
                                min={2}
                                max={64}
                                disabled={!speculate}
                                value={draft.detailBytes / MiB}
                                onChange={(n) => patch({ detailBytes: Math.round(n * MiB) })}
                              />
                              <span className="text-sm text-fg-muted">MiB</span>
                            </span>
                          ) : null}
                        </span>
                      }
                    />
                    <SettingsRow
                      setting="next-episode-resume-window"
                      title={
                        <label htmlFor="cache-prefetch">{t("Next episode / resume window")}</label>
                      }
                      description={t(
                        "Detail warming is rate limited and pauses during active playback. Trailer and post-play warming also require background warming here and their own feature settings.",
                      )}
                      control={
                        <span className="flex items-center gap-2">
                          <NumberInput
                            id="cache-prefetch"
                            aria-label={t("Next episode / resume window")}
                            className="w-28"
                            min={1}
                            disabled={!speculate}
                            value={draft.prefetchBytes / MiB}
                            onChange={(n) => patch({ prefetchBytes: Math.round(n * MiB) })}
                          />
                          <span className="text-sm text-fg-muted">MiB</span>
                        </span>
                      }
                    />
                    <SettingsRow
                      setting="prepare-next-episode-at"
                      title={<label htmlFor="cache-trigger">{t("Prepare next episode at")}</label>}
                      description={t(
                        "When next-episode preparation is on, Ether automatically gets the next episode ready at this point in the current one.",
                      )}
                      control={
                        <span className="flex items-center gap-2">
                          <NumberInput
                            id="cache-trigger"
                            aria-label={t("Prepare next episode at")}
                            className="w-28"
                            min={1}
                            max={99}
                            disabled={!speculate || !draft.prefetchNextEpisode}
                            value={Math.round(draft.nextEpisodeAt * 100)}
                            onChange={(n) => patch({ nextEpisodeAt: n / 100 })}
                          />
                          <span className="text-sm text-fg-muted">%</span>
                        </span>
                      }
                    />
                  </MoreOptions>
                </SettingsSection>

                <SettingsSection title={t("Managed local shelf")}>
                  <SettingsRow
                    setting="preload-movies-and-tv"
                    title={
                      <label htmlFor="cache-preload-enabled">{t("Preload movies & TV")}</label>
                    }
                    description={t(
                      "Downloads complete movie and episode sources so chosen titles play from local disk.",
                    )}
                    control={
                      <Switch
                        id="cache-preload-enabled"
                        aria-label={t("Preload movies & TV")}
                        checked={draft.preloadEnabled ?? false}
                        disabled={!enabled}
                        onChange={(e) => {
                          const v = e.currentTarget.checked;
                          patch({
                            preloadEnabled: v,
                            ...(v && !draft.preloadBudgetBytes
                              ? {
                                  preloadBudgetBytes: Math.min(
                                    draft.budgetBytes || 100 * GiB,
                                    100 * GiB,
                                  ),
                                }
                              : {}),
                          });
                        }}
                      />
                    }
                  />
                  <WarmingPolicy
                    keys={draft.keepWarmTitles ?? []}
                    speculative={draft.speculativeWarming !== "off"}
                    disabled={!enabled || saving || pinningKey !== null}
                    pinningKey={pinningKey}
                    onPin={pinTitle}
                    onRemove={(key) =>
                      patch({
                        keepWarmTitles: (draft.keepWarmTitles ?? []).filter((k) => k !== key),
                      })
                    }
                    onSpeculativeChange={(value) =>
                      patch({ speculativeWarming: value ? "on" : "off" })
                    }
                  />
                  <SettingsRow
                    setting="preload-allocation"
                    title={<label htmlFor="preload-budget">{t("Preload allocation")}</label>}
                    description={
                      <>
                        {t("Part of the total budget, not additional storage.")}{" "}
                        {draft.preloadBudgetBytes
                          ? tn(
                              Math.floor((draft.preloadBudgetBytes ?? 0) / (8 * GiB)),
                              "Room for roughly {count} movie-sized source at 8 GiB each. Episode sizes vary; both share this allocation.",
                              "Room for roughly {count} movie-sized sources at 8 GiB each. Episode sizes vary; both share this allocation.",
                            )
                          : null}
                      </>
                    }
                    control={
                      <span className="flex items-center gap-2">
                        <NumberInput
                          id="preload-budget"
                          aria-label={t("Preload allocation")}
                          className="w-28"
                          min={1}
                          disabled={!shelfEnabled}
                          value={Math.round(((draft.preloadBudgetBytes ?? 0) / GiB) * 100) / 100}
                          onChange={(n) => patch({ preloadBudgetBytes: Math.round(n * GiB) })}
                        />
                        <span className="text-sm text-fg-muted">GiB</span>
                      </span>
                    }
                  />
                  <SettingsRow
                    setting="include-in-your-shelf"
                    title={<label htmlFor="preload-content">{t("Include in your shelf")}</label>}
                    control={
                      <ToolbarPicker
                        id="preload-content"
                        ariaLabel={t("Include in your shelf")}
                        disabled={!shelfEnabled}
                        value={draft.preloadContent || "mixed"}
                        onChange={(v) => patch({ preloadContent: v })}
                        searchable={false}
                        className="h-9 w-full justify-between px-3 sm:w-auto sm:min-w-48"
                        options={[
                          { value: "mixed", label: t("Movies & TV episodes") },
                          { value: "movies", label: t("Movies only") },
                          { value: "tv", label: t("TV episodes only") },
                        ]}
                      />
                    }
                  />
                  <SettingsRow
                    setting="selection-strategy"
                    title={<label htmlFor="preload-source">{t("Selection strategy")}</label>}
                    description={
                      env["cache.preloadSource"] ? t("Set by the environment") : undefined
                    }
                    control={
                      <ToolbarPicker
                        id="preload-source"
                        ariaLabel={t("Selection strategy")}
                        disabled={!shelfEnabled || !!env["cache.preloadSource"]}
                        value={preloadSource || "smart"}
                        onChange={(v) => patch({ preloadSource: v })}
                        searchable={false}
                        className="h-9 w-full justify-between px-3 sm:w-auto sm:min-w-48"
                        options={[
                          { value: "smart", label: preloadModeLabel("smart") },
                          { value: "popular", label: preloadModeLabel("popular") },
                          { value: "recent", label: preloadModeLabel("recent") },
                        ]}
                      />
                    }
                  />
                  <SettingsRow
                    setting="household-influence"
                    title={<label htmlFor="household-weight">{t("Household influence")}</label>}
                    description={t(
                      "In catalogue modes, this controls how much familiar genres influence the extra picks.",
                    )}
                    control={
                      <span className="flex items-center gap-2">
                        <NumberInput
                          id="household-weight"
                          aria-label={t("Household influence")}
                          className="w-28"
                          min={0}
                          max={100}
                          step={5}
                          disabled={!shelfEnabled || !cataloguePreload}
                          value={draft.preloadHouseholdWeight ?? 65}
                          onChange={(n) =>
                            patch({ preloadHouseholdWeight: Math.max(0, Math.min(100, n)) })
                          }
                        />
                        <span className="text-sm text-fg-muted">%</span>
                      </span>
                    }
                  />
                  <SettingsRow
                    setting="learn-from"
                    title={<label htmlFor="household-scope">{t("Learn from")}</label>}

                    control={
                      <ToolbarPicker
                        id="household-scope"
                        ariaLabel={t("Learn from")}
                        disabled={!shelfEnabled}
                        value={draft.preloadHouseholdScope || "home"}
                        onChange={(v) => patch({ preloadHouseholdScope: v })}
                        searchable={false}
                        className="h-9 w-full justify-between px-3 sm:w-auto sm:min-w-48"
                        options={[
                          { value: "home", label: t("Owner & Plex Home members") },
                          { value: "all", label: t("All active shared viewers") },
                          { value: "viewers", label: t("Specific viewers") },
                        ]}
                      />
                    }
                  />
                  {draft.preloadHouseholdScope === "viewers" && (
                    <PreloadViewerChoice
                      disabled={!shelfEnabled}
                      value={draft.preloadHouseholdViewers ?? []}
                      onChange={(ids) => patch({ preloadHouseholdViewers: ids })}
                    />
                  )}
                  {draft.preloadContent !== "movies" && (
                    <SettingsRow
                      setting="episode-window-per-show"
                      title={<label htmlFor="episode-window">{t("Episode window per show")}</label>}
                      description={t(
                        "A rolling shelf around current viewing positions. New shows start at episode one; different viewers share this limit.",
                      )}
                      control={
                        <span className="flex items-center gap-2">
                          <NumberInput
                            id="episode-window"
                            aria-label={t("Episode window per show")}
                            className="w-28"
                            min={1}
                            max={24}
                            disabled={!shelfEnabled}
                            value={draft.preloadEpisodesAhead || 3}
                            onChange={(n) => patch({ preloadEpisodesAhead: n })}
                          />
                          <span className="text-sm text-fg-muted">{t("episodes")}</span>
                        </span>
                      }
                    />
                  )}
                  <MoreOptions setting="local-shelf" label={t("More options: Managed local shelf")}>
                    <SettingsRow
                      setting="household-history-window"
                      title={
                        <label htmlFor="history-window">{t("Household history window")}</label>
                      }
                      description={t(
                        "Recent views count more; frequency is capped per viewer. Completed watches and reviewed imports contribute, never preload activity.",
                      )}
                      control={
                        <span className="flex items-center gap-2">
                          <NumberInput
                            id="history-window"
                            aria-label={t("Household history window")}
                            className="w-28"
                            min={1}
                            max={730}
                            disabled={!shelfEnabled}
                            value={draft.preloadHistoryDays || 90}
                            onChange={(n) => patch({ preloadHistoryDays: n })}
                          />
                          <span className="text-sm text-fg-muted">{t("days")}</span>
                        </span>
                      }
                    />
                    <SettingsRow
                      setting="maximum-preloaded-titles"
                      title={
                        <label htmlFor="preload-count">
                          {cataloguePreload
                            ? t("Maximum titles per check")
                            : t("Maximum preloaded titles")}
                        </label>
                      }
                      description={
                        cataloguePreload
                          ? t(
                              "The space you set aside controls how many titles the shelf can hold.",
                            )
                          : t("Up to {max}. The allocation still limits how many fit.", {
                              max: formatNumber(5000),
                            })
                      }
                      control={
                        <NumberInput
                          id="preload-count"
                          aria-label={
                            cataloguePreload
                              ? t("Maximum titles per check")
                              : t("Maximum preloaded titles")
                          }
                          className="w-28"
                          min={1}
                          max={5000}
                          disabled={!shelfEnabled}
                          value={draft.preloadMaxTitles || 200}
                          onChange={(n) => patch({ preloadMaxTitles: n })}
                        />
                      }
                    />
                    <SettingsRow
                      setting="preload-speed"
                      title={<label htmlFor="preload-rate">{t("Preload speed")}</label>}
                      description={t(
                        "Average payload cap, with short bursts for each 16 MiB window. Zero removes the cap.",
                      )}
                      control={
                        <span className="flex items-center gap-2">
                          <NumberInput
                            id="preload-rate"
                            aria-label={t("Preload speed")}
                            className="w-28"
                            min={0}
                            max={10000}
                            disabled={!shelfEnabled}
                            value={draft.preloadRateMiB ?? 0}
                            onChange={(n) => patch({ preloadRateMiB: n })}
                          />
                          <span className="text-sm text-fg-muted">MiB/s</span>
                        </span>
                      }
                    />
                    <SettingsRow
                      setting="keep-disk-space-free"
                      title={<label htmlFor="preload-reserve">{t("Keep disk space free")}</label>}
                      description={t(
                        "Preloading waits below this reserve. Zero uses the 5 GiB default.",
                      )}
                      control={
                        <span className="flex items-center gap-2">
                          <NumberInput
                            id="preload-reserve"
                            aria-label={t("Keep disk space free")}
                            className="w-28"
                            min={0}
                            disabled={!shelfEnabled}
                            value={
                              Math.round(((draft.preloadMinFreeBytes ?? 5 * GiB) / GiB) * 100) / 100
                            }
                            onChange={(n) => patch({ preloadMinFreeBytes: Math.round(n * GiB) })}
                          />
                          <span className="text-sm text-fg-muted">GiB</span>
                        </span>
                      }
                    />
                    <SettingsRow
                      setting="preload-during-playback"
                      title={
                        <label htmlFor="preload-during-playback">
                          {t("Preload during playback")}
                        </label>
                      }
                      description={t(
                        "Otherwise, complete-title filling waits while viewers are streaming. Opening and next-episode warming use their separate controls.",
                      )}
                      control={
                        <Switch
                          id="preload-during-playback"
                          aria-label={t("Preload during playback")}
                          checked={draft.preloadDuringPlayback ?? false}
                          disabled={!shelfEnabled}
                          onChange={(e) =>
                            patch({ preloadDuringPlayback: e.currentTarget.checked })
                          }
                        />
                      }
                    />
                  </MoreOptions>
                </SettingsSection>
              </div>
              {preloadStatusTab && snapshotLoading && (
                <div className="grid place-items-center py-8">
                  <Spinner label={t("Loading cache")} />
                </div>
              )}
              {preloadSection === "activity" && snap ? (
                <section className="rounded-xl border border-border bg-surface">
                  <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border px-5 py-4">
                    <div>
                      <h2 className="text-sm font-semibold">{t("Preload activity")}</h2>
                    </div>
                    <Button
                      variant="secondary"
                      size="sm"
                      disabled={busy !== null || !saved.preloadEnabled}
                      onClick={() => void action("preload", { paused: !snap?.preload.paused })}
                    >
                      {snap?.preload.paused ? t("Resume preloading") : t("Pause preloading")}
                    </Button>
                  </div>
                  <div className="space-y-4 p-5">
                    <div className="grid grid-cols-2 gap-3 sm:grid-cols-3">
                      <div>
                        <p className="text-2xl font-semibold tabular-nums">
                          {snap?.preload.ready ?? 0}
                        </p>
                        <p className="text-xs text-fg-muted">{t("Sources preloaded")}</p>
                      </div>
                      <div>
                        <p className="text-2xl font-semibold tabular-nums">
                          {formatBytes(snap?.preload.allocated ?? 0)}
                        </p>
                        <p className="text-xs text-fg-muted">{t("Reserved, including overhead")}</p>
                      </div>
                      <div>
                        <p className="text-2xl font-semibold tabular-nums">
                          {formatBytes(saved.preloadBudgetBytes ?? 0)}
                        </p>
                        <p className="text-xs text-fg-muted">{t("Preload allocation")}</p>
                      </div>
                    </div>
                    <div className="rounded-lg bg-bg-subtle p-3">
                      <p className="text-sm font-medium">
                        {snap?.preload.paused
                          ? t("Paused")
                          : snap?.preload.state === "filling"
                            ? snap.preload.title
                            : snap?.preload.state === "resolving"
                              ? t("Finding a source for {title}", { title: snap.preload.title })
                              : !saved.preloadEnabled
                                ? t("Preloading disabled")
                                : snap?.preload.state === "selecting"
                                  ? t("Selecting titles")
                                  : snap?.preload.state === "ready"
                                    ? t("Selection pass complete")
                                    : t("Waiting for the next pass")}
                      </p>
                      {preloadActivityMessage && (
                        <p className="mt-1 text-xs text-fg-muted">{preloadActivityMessage}</p>
                      )}
                      {snap?.preload.state === "filling" && (
                        <>
                          <div
                            role="progressbar"
                            aria-label={t("Current preload")}
                            aria-valuenow={snap.preload.fetched}
                            aria-valuemax={snap.preload.size}
                            className="mt-3 h-1.5 overflow-hidden rounded bg-primary/10"
                          >
                            <div
                              className="h-full bg-primary"
                              style={{
                                width: `${snap.preload.size ? Math.min(100, (snap.preload.fetched / snap.preload.size) * 100) : 0}%`,
                              }}
                            />
                          </div>
                          <p className="mt-1 text-[10px] text-fg-subtle">
                            {formatBytes(snap.preload.fetched)} / {formatBytes(snap.preload.size)}
                          </p>
                        </>
                      )}
                    </div>
                    <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border pt-3">
                      <p className="text-xs text-fg-muted">
                        {saved.preloadDuringPlayback
                          ? t("May run during playback")
                          : t("Waits during playback")}{" "}
                        ·{" "}
                        {saved.preloadRateMiB
                          ? t("{rate} MiB/s limit", { rate: saved.preloadRateMiB })
                          : t("No bandwidth cap")}
                      </p>
                    </div>
                    {preloadFailures.length > 0 && (
                      <div className="border-t border-border pt-3">
                        <h3 className="text-sm font-medium">{t("Recent preload problems")}</h3>
                        <ul className="mt-2 space-y-1 text-xs text-fg-muted">
                          {preloadFailures.map(({ count, label }) => (
                            <li key={label} className="flex justify-between gap-2">
                              <span>{label}</span>
                              <span>{formatNumber(count ?? 0)}</span>
                            </li>
                          ))}
                        </ul>
                      </div>
                    )}
                    {!!snap?.preload.items?.length && (
                      <div className="border-t border-border pt-3">
                        <h3 className="text-sm font-medium">{t("Shelf manifest")}</h3>
                        <ul className="mt-2 space-y-2">
                          {snap.preload.items.slice(0, 8).map((it) => (
                            <li
                              key={it.key}
                              className="flex items-center justify-between gap-2 text-xs"
                            >
                              <span className="truncate">{it.title}</span>
                              <Badge
                                variant={
                                  it.state === "failed"
                                    ? "destructive"
                                    : it.state === "cached"
                                      ? "success"
                                      : "secondary"
                                }
                              >
                                {shelfStateLabel(it.state)}
                              </Badge>
                            </li>
                          ))}
                        </ul>
                      </div>
                    )}
                  </div>
                </section>
              ) : null}
              {preloadSection === "selection" && snap ? (
                <section className="rounded-xl border border-border bg-surface">
                  <div className="flex items-start justify-between gap-3 border-b border-border px-5 py-4">
                    <div>
                      <h2 className="flex items-center gap-2 text-sm font-semibold">
                        <Sparkles size={16} className="text-primary" /> {t("Preload selection")}
                      </h2>
                      <p className="mt-1 text-xs text-fg-muted">
                        {preloadModeLabel(saved.preloadSource)}
                      </p>
                      {snap?.preload.lastSelectedAt && (
                        <p className="mt-1 text-xs text-fg-muted">
                          {tn(
                            snap.preload.viewers ?? 0,
                            "Selected {time} · {count} viewer considered",
                            "Selected {time} · {count} viewers considered",
                            { time: relativeTime(snap.preload.lastSelectedAt) },
                          )}
                        </p>
                      )}
                      {saved.preloadEnabled && preloadWait && (
                        <p className="mt-1 text-xs text-fg-muted">{preloadWait}</p>
                      )}
                    </div>
                  </div>
                  {snap?.preload.selection?.length ? (
                    <div className="divide-y divide-border">
                      {snap.preload.selection.slice(0, 6).map((item, i) => (
                        <div key={item.key} className="flex items-start gap-3 px-5 py-4">
                          <span className="mt-0.5 w-5 shrink-0 font-mono text-xs text-fg-subtle">
                            {String(i + 1).padStart(2, "0")}
                          </span>
                          <div className="min-w-0 flex-1">
                            <div className="flex flex-wrap items-center gap-2">
                              <span className="truncate text-sm font-medium">{item.title}</span>
                              <span className="shrink-0 text-[10px] uppercase text-fg-subtle">
                                {item.type === "episode" ? t("TV") : t("Film")}
                              </span>
                              {(() => {
                                const state =
                                  item.state ??
                                  snap.preload.items.find((it) => it.key === item.key)?.state;
                                return (
                                  <Badge
                                    variant={
                                      state === "failed"
                                        ? "destructive"
                                        : state === "cached"
                                          ? "success"
                                          : "secondary"
                                    }
                                  >
                                    {shelfStateLabel(state)}
                                  </Badge>
                                );
                              })()}
                            </div>
                            <p className="mt-1 text-xs text-fg-muted">
                              {selectionReason(item.reasonCodes, item.reasonArgs)}
                            </p>
                            <div className="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-[10px] text-fg-subtle">
                              <span>
                                {t("Catalogue {score}/100", { score: Math.round(item.catalogue) })}
                              </span>
                              <span>
                                {t("Household {score}/100", { score: Math.round(item.household) })}
                              </span>
                            </div>
                          </div>
                          <span
                            className="shrink-0 rounded-md bg-primary/10 px-2 py-1 font-mono text-xs text-primary"
                            aria-label={t("Selection score {score} out of 100", {
                              score: Math.round(item.score),
                            })}
                          >
                            {Math.round(item.score)}
                          </span>
                        </div>
                      ))}
                    </div>
                  ) : (
                    <p className="px-5 py-4 text-sm leading-relaxed text-fg-muted">
                      {saved.preloadEnabled
                        ? emptyPreloadSelection(saved.preloadSource, snap?.preload)
                        : t("Turn on preloading and save to see which titles Ether picks.")}
                    </p>
                  )}
                </section>
              ) : null}
            </div>
          )}
        </main>
      </div>
      <SaveBar
        dirty={dirty && editor === null}
        saving={saving}
        disabled={pinningKey !== null}
        error={editor === null && !cacheConflict ? error : null}
        onSave={save}
        onDiscard={() => {
          reset();
          setProfileChoice(null);
          setError(null);
        }}
      />
      <SaveBar
        dirty={discovery.dirty && editor === null}
        saving={discovery.saving}
        error={editor === null ? discovery.error : null}
        onSave={() => discovery.save(t("Watchlist settings saved"))}
        onDiscard={discovery.discard}
      />
      <Drawer
        open={editor !== null}
        onClose={() => {
          setError(null);
          setEditor(null);
        }}
        title={
          editor === "profiles"
            ? t("Choose a cache profile")
            : profileChoice
              ? t("Review your cache profile")
              : t("Edit cache policy")
        }
        size="lg"
        footer={
          editor === "profiles" ? (
            <div className="flex items-center justify-end gap-3">
              <Button
                disabled={!profileChoice}
                onClick={() => {
                  if (profileChoice) {
                    patch(profileChoice.values);
                    setEditor("policy");
                  }
                }}
              >
                {t("Review profile")} <ArrowUpRight size={14} />
              </Button>
            </div>
          ) : (
            <div className="flex flex-wrap items-center justify-between gap-2">
              <Button
                variant="ghost"
                onClick={() => {
                  reset();
                  setError(null);
                  setEditor(null);
                  setProfileChoice(null);
                }}
                disabled={saving}
              >
                {t("Discard changes")}
              </Button>
              <Button
                onClick={() => void save()}
                disabled={!dirty || saving || pinningKey !== null}
              >
                {saving ? t("Saving…") : t("Save policy")}
              </Button>
            </div>
          )
        }
      >
        {editor === "profiles" ? (
          <div className="space-y-4">
            <CachePresetCards selected={profileChoice?.key ?? null} onSelect={setProfileChoice} />
          </div>
        ) : (
          <div className="space-y-6">
            <div className="rounded-xl border border-primary/20 bg-primary/5 p-4">
              <div className="flex flex-wrap items-center justify-between gap-3">
                <div>
                  <p className="text-[10px] font-semibold uppercase tracking-[.16em] text-primary">
                    {profileChoice ? t("Review your preset") : t("Your starting point")}
                  </p>
                  <p className="mt-1 text-sm font-semibold">{profileChoice?.name ?? policyName}</p>
                </div>
                <Button variant="secondary" size="sm" onClick={() => setEditor("profiles")}>
                  <ArrowLeft size={14} /> {t("Back to presets")}
                </Button>
              </div>
            </div>
            {error ? <ErrorPanel error={error} /> : null}
            <section aria-label={t("Cache storage")} className="space-y-3">
              <div className="flex items-center justify-between">
                <h3 className="text-sm font-semibold">{t("Where your cache lives")}</h3>
                <Badge variant="secondary">
                  {draft.storage === "shared" && snap?.clustered
                    ? t("Cluster policy")
                    : t("Server policy")}
                </Badge>
              </div>
              <div
                className="grid grid-cols-1 gap-3 sm:grid-cols-2"
                role="radiogroup"
                aria-label={t("Storage backend")}
              >
                <button
                  type="button"
                  role="radio"
                  aria-checked={draft.storage !== "shared"}
                  disabled={!!env["cache.storage"]}
                  onClick={() => patch({ storage: "local" })}
                  className={cn(
                    "rounded-xl border p-3 text-left transition",
                    draft.storage !== "shared"
                      ? "border-primary bg-primary/5"
                      : "border-border hover:border-primary/40",
                  )}
                >
                  <HardDrive size={18} className="mb-2 text-primary" />
                  <span className="block text-sm font-medium">{t("Local disk")}</span>
                  <span className="mt-1 block text-xs text-fg-muted">
                    {t("An independent cache on this node.")}
                  </span>
                </button>
                <button
                  type="button"
                  role="radio"
                  aria-checked={draft.storage === "shared"}
                  onClick={() =>
                    patch({ ...config.data?.sharedCache, storage: "shared", dir: draft.dir })
                  }
                  className={cn(
                    "rounded-xl border p-3 text-left transition disabled:opacity-50",
                    draft.storage === "shared"
                      ? "border-primary bg-primary/5"
                      : "border-border hover:border-primary/40",
                  )}
                >
                  <Network size={18} className="mb-2 text-primary" />
                  <span className="block text-sm font-medium">{t("Shared NAS")}</span>
                  <span className="mt-1 block text-xs text-fg-muted">
                    {snap?.clustered
                      ? t("One library and budget across your cluster.")
                      : t("Keep your cache on a network share.")}
                  </span>
                </button>
              </div>
              {draft.storage === "shared" && (
                <p className="rounded-lg bg-primary/5 p-3 text-xs leading-relaxed text-fg-muted">
                  {snap?.clustered
                    ? t(
                        "Use the same NAS share across your cluster. If you mounted it yourself, each server can use its own folder path.",
                      )
                    : t("Enter a NAS share or choose a folder you already mounted.")}
                </p>
              )}
              <Field
                label={draft.storage === "shared" ? t("Share") : t("Cache directory")}
                htmlFor="cache-dir"
                error={dirError}
                hint={
                  env["cache.nasShare"] && draft.storage === "shared"
                    ? t("Set by the environment")
                    : undefined
                }
              >
                <Input
                  id="cache-dir"
                  aria-invalid={dirError ? true : undefined}
                  aria-describedby={dirError ? "cache-dir-error" : undefined}
                  disabled={draft.storage === "shared" && !!env["cache.nasShare"]}
                  value={draft.storage === "shared" ? draft.nasShare || draft.dir : draft.dir}
                  onChange={(e) => {
                    const value = e.target.value;
                    if (draft.storage !== "shared") {
                      patch({ dir: value });
                    } else if (/^(smb:|\/\/|\\\\)/i.test(value.trim())) {
                      patch({ nasShare: value });
                    } else {
                      patch({ dir: value, nasShare: "" });
                    }
                  }}
                  placeholder={draft.storage === "shared" ? "smb://nas/share/folder" : undefined}
                />
              </Field>
              {draft.storage === "shared" && draft.nasShare && (
                <div className="grid gap-3 sm:grid-cols-2">
                  <Field
                    label={t("Username (optional)")}
                    htmlFor="nas-username"
                    hint={env["cache.username"] ? t("Set by the environment") : undefined}
                  >
                    <Input
                      id="nas-username"
                      autoComplete="off"
                      disabled={!!env["cache.username"]}
                      value={draft.username ?? ""}
                      onChange={(e) => patch({ username: e.target.value })}
                    />
                  </Field>
                  <Field
                    label={t("Password (optional)")}
                    htmlFor="nas-password"
                    error={passwordError}
                    hint={env["cache.password"] ? t("Set by the environment") : undefined}
                  >
                    {draft.password === REDACTED ? (
                      <div className="flex min-h-9 items-center justify-between gap-2">
                        <span className="text-sm text-fg-muted">{t("Saved")}</span>
                        <Button
                          id="nas-password"
                          type="button"
                          size="sm"
                          variant="secondary"
                          disabled={!!env["cache.password"]}
                          onClick={() => patch({ password: "" })}
                        >
                          {t("Change password")}
                        </Button>
                      </div>
                    ) : (
                      <SecretInput
                        id="nas-password"
                        disabled={!!env["cache.password"]}
                        invalid={!!passwordError}
                        value={draft.password ?? ""}
                        onChange={(password) => patch({ password })}
                      />
                    )}
                  </Field>
                </div>
              )}
              {draft.storage !== "shared" && (
                <p className="text-xs text-fg-muted">
                  {t(
                    "Changing storage or its folder requires a node restart. Existing cache bytes stay in their original folder.",
                  )}
                </p>
              )}
            </section>

            <SettingsSection title={t("Budget & retention")}>
              <SettingsRow
                setting="media-disk-budget"
                title={<label htmlFor="cache-budget">{t("Media disk budget")}</label>}
                description={
                  <>
                    {t(
                      "A disk budget of 0 allows unlimited space. Choose No disk cache under Back to presets to turn it off.",
                    )}
                    {disk.data && draftUsesActiveDisk && (
                      <span className="mt-1.5 flex items-center gap-1.5 text-xs text-fg-muted">
                        <HardDrive size={12} aria-hidden />
                        {t("{size} currently free", { size: formatBytes(disk.data.freeBytes) })}
                      </span>
                    )}
                    {disk.data &&
                      draftUsesActiveDisk &&
                      enabled &&
                      draft.budgetBytes > 0 &&
                      draft.budgetBytes - used > disk.data.freeBytes && (
                        <span className="mt-1.5 block rounded-md bg-warning/10 px-2.5 py-1.5 text-xs text-warning">
                          {t(
                            "This budget needs more space than is currently free. Choose a smaller budget.",
                          )}
                        </span>
                      )}
                  </>
                }
                control={
                  <span className="flex items-center gap-2">
                    <NumberInput
                      id="cache-budget"
                      aria-label={t("Media disk budget")}
                      className="w-28"
                      min={0}
                      step={0.25}
                      value={
                        Math.round(
                          (draft.budgetBytes / (unit === "TiB" ? 1024 * GiB : GiB)) * 1000,
                        ) / 1000
                      }
                      onChange={(n) =>
                        patch({
                          budgetBytes: Math.round(n * (unit === "TiB" ? 1024 * GiB : GiB)),
                        })
                      }
                    />
                    <ToolbarPicker
                      ariaLabel={t("Budget unit")}
                      value={unit}
                      onChange={(v) => setUnit(v)}
                      searchable={false}
                      className="h-9 shrink-0 px-3 text-xs"
                      menuClassName="w-28"
                      options={[
                        { value: "GiB", label: "GiB" },
                        { value: "TiB", label: "TiB" },
                      ]}
                    />
                  </span>
                }
              />
              <SettingsRow
                setting="release-library-limit"
                title={<label htmlFor="cache-library-budget">{t("Release library limit")}</label>}
                description={t(
                  "Saved NZBs and torrent records share this limit. Zero means no limit. To make room, releases nobody replayed are removed first. Pinned releases, releases playing now, and NZBs you attached to a title are kept.",
                )}
                control={
                  <span className="flex items-center gap-2">
                    <NumberInput
                      id="cache-library-budget"
                      aria-label={t("Release library limit")}
                      className="w-28"
                      min={0}
                      step={1}
                      value={Math.round(((draft.libraryBudgetBytes ?? 0) / GiB) * 100) / 100}
                      onChange={(n) => patch({ libraryBudgetBytes: Math.round(n * GiB) })}
                    />
                    <span className="text-xs text-fg-muted">GiB</span>
                  </span>
                }
              />
              <SettingsRow
                setting="retention-strategy"
                title={<label htmlFor="cache-mode">{t("Retention strategy")}</label>}
                description={
                  !enabled
                    ? t(
                        "New media bytes bypass disk. Unprotected existing bytes are released; playback and pinned bytes remain protected.",
                      )
                    : draft.mode === "adaptive"
                      ? t(
                          "Repeat plays earn extra time before eviction. Popularity is learned from playback, never from background reads.",
                        )
                      : t(
                          "Keep recently used bytes. The oldest unprotected segments make room first.",
                        )
                }
                control={
                  <ToolbarPicker
                    id="cache-mode"
                    ariaLabel={t("Retention strategy")}
                    value={draft.mode || "demand"}
                    onChange={(next) =>
                      patch({
                        mode: next,
                        ...(next === "off" ? { preloadEnabled: false } : {}),
                      })
                    }
                    searchable={false}
                    className="h-9 w-full justify-between px-3 sm:w-auto sm:min-w-48"
                    options={[
                      { value: "off", label: t("No disk cache") },
                      { value: "demand", label: t("Keep what is streamed") },
                      { value: "adaptive", label: t("Favour repeat watches") },
                    ]}
                  />
                }
              />
              <SettingsRow
                setting="expire-after-inactivity"
                title={<label htmlFor="cache-retention">{t("Expire after inactivity")}</label>}
                description={t(
                  "Days since last cache use. Zero keeps bytes until space is needed.",
                )}
                control={
                  <span className="flex items-center gap-2">
                    <NumberInput
                      id="cache-retention"
                      aria-label={t("Expire after inactivity")}
                      className="w-28"
                      min={0}
                      max={3650}
                      disabled={!enabled}
                      value={draft.retentionDays ?? 0}
                      onChange={(n) => patch({ retentionDays: n })}
                    />
                    <span className="text-sm text-fg-muted">{t("days")}</span>
                  </span>
                }
              />
              <MoreOptions label={t("More options: Budget & retention")}>
                <SettingsRow
                  setting="replay-credit"
                  title={<label htmlFor="cache-boost">{t("Replay credit")}</label>}
                  description={t(
                    "Adaptive mode gives up to eight repeat plays a recency credit. It never overrides expiry or pins. Credit fades out after 30 days without a play.",
                  )}
                  control={
                    <span className="flex items-center gap-2">
                      <NumberInput
                        id="cache-boost"
                        aria-label={t("Replay credit")}
                        className="w-28"
                        min={0}
                        max={720}
                        disabled={!enabled || draft.mode !== "adaptive"}
                        value={draft.replayBoostHours ?? 0}
                        onChange={(n) => patch({ replayBoostHours: n })}
                      />
                      <span className="text-sm text-fg-muted">{t("hours")}</span>
                    </span>
                  }
                />
                <SettingsRow
                  setting="resume-protection-share"
                  title={<label htmlFor="cache-share">{t("Resume protection share")}</label>}
                  description={t(
                    "Maximum share of the budget assigned to in-progress releases. The most recently watched are considered first.",
                  )}
                  control={
                    <span className="flex items-center gap-2">
                      <NumberInput
                        id="cache-share"
                        aria-label={t("Resume protection share")}
                        className="w-28"
                        min={1}
                        max={100}
                        disabled={!enabled}
                        value={draft.inProgressPinPercent || 50}
                        onChange={(n) => patch({ inProgressPinPercent: n })}
                      />
                      <span className="text-sm text-fg-muted">%</span>
                    </span>
                  }
                />
                <SettingsRow
                  setting="resume-protection-age"
                  title={<label htmlFor="cache-age">{t("Resume protection age")}</label>}
                  description={t("Abandoned titles lose their resume pin after this interval.")}
                  control={
                    <DurationPicker
                      id="cache-age"
                      label={t("Resume protection age")}
                      disabled={!enabled}
                      value={draft.inProgressPinMaxAge || "720h"}
                      onChange={(v) => patch({ inProgressPinMaxAge: v })}
                    />
                  }
                />
              </MoreOptions>
            </SettingsSection>

            <p className="text-[11px] leading-relaxed text-fg-subtle">
              {t(
                "Live streams and pinned releases can exceed the budget. Expiry never removes protected bytes. This budget covers playback segments and files downloaded by plugin libraries.",
              )}
            </p>
          </div>
        )}
      </Drawer>
    </Workspace>
  );
}

/** Chooses the viewers whose history guides the preload shelf. */
function PreloadViewerChoice({
  value,
  onChange,
  disabled,
}: {
  value: number[];
  onChange: (ids: number[]) => void;
  disabled: boolean;
}) {
  const { viewers } = useViewers();
  const active = (viewers ?? []).filter((v) => v.accessStatus !== "inactive");
  return (
    <SettingsRow
      setting="learn-from-viewers"
      title={t("Viewers to learn from")}
      description={t(
        "Only these viewers' watching guides the shelf. Inactive viewers are skipped.",
      )}
      control={
        <div
          role="group"
          aria-label={t("Viewers to learn from")}
          className="grid max-h-56 gap-1 overflow-y-auto text-sm sm:min-w-48"
        >
          {active.map((v) => (
            <label key={v.id} className="flex items-center gap-2 max-md:min-h-10">
              <input
                type="checkbox"
                disabled={disabled}
                checked={value.includes(v.id)}
                onChange={(e) =>
                  onChange(e.target.checked ? [...value, v.id] : value.filter((id) => id !== v.id))
                }
              />
              <span className="min-w-0 break-words">{viewerName(v)}</span>
            </label>
          ))}
        </div>
      }
    />
  );
}
