import { Bell, Blocks, FolderOpen, Globe, Library, Network, Plug, Puzzle, Tv } from "lucide-react";
import { createElement, type ReactNode } from "react";
import { settingHref } from "../../components/SettingFocus";
import { formatBytes, formatNumber } from "../../lib/format";
import { getLocale, localized, t } from "../../i18n";
import type { Viewer } from "../../lib/contract";
import { textOf, type Descriptor } from "../../lib/extend";
import type { HealthLevel } from "../../lib/health";
import { humanizeKey, isPlainObject } from "../../lib/format";
import type { FieldDef, FieldGroup, FieldVisibility } from "../settings/SchemaForm";

export interface PluginSummary {
  id: string;
  name: string;
  version: string;
  kind?: string;
  summary?: string;
  icon?: string;
  enabled: boolean;
  verified: boolean;
  shadow: boolean;
  autoUpdate: boolean;
  updateVersion?: string;
  prevVersion?: string;
  health: string;
  /** The plain-language reason behind a non-ok health. */
  healthReason?: string;
  /** "waiting" while a plugin that runs as its own program has no sidecar connected. */
  healthSidecar?: string;
  capabilities?: string[];
  sourceKind?: string;
  stremioOnly?: boolean;
  installedAt: number;
  roles?: { role: string; on: boolean }[] | null;
  rolesManaged?: boolean;
  sourceScope?: "own" | "shared";
  scopeManaged?: boolean;
  host?: string;
}

export interface PluginHealth {
  status: string;
  reason?: string;
  restarts: number;
  slow: number;
  drops: number;
  lastError?: string;
  lastOk?: string;
  nextRetry?: string;
  observed?: Record<string, number>;
  egressBytes: number;
  /** Resolves since its last complete ranking that left its ranking step out for running out of time. */
  rankingSkipped?: number;
  /** "waiting" while a plugin that runs as its own program has no sidecar connected. */
  sidecar?: string;
  rankingSkippedAt?: string;
}

export interface PluginGrants {
  viewers?: number[];
  folders?: string[];
  revoked?: string[];
  lan?: boolean;
  localHosts?: string[];
  operatorHosts?: string[];
}

export const TCP_OWNER_PERMISSION = "This plugin can connect to servers you list";

export interface DeclaredPermissions {
  tcp?: {
    destinations: string[];
    caSetting?: string;
    insecureSetting?: string;
    playback?: boolean;
  };
  network?: string[];
  catalog?: string;
  viewers?: {
    identity?: string;
    watch_history?: string;
    write_watch_state?: string;
  };
  collections?: string;
  folders?: string;
  sources?: string;
  ai?: string;
  media?: string;
  storage?: string;
  secrets?: string[];
}

export interface LiveFeedContribution {
  id: string;
  title: string;
  minIntervalSec?: number;
  entityKinds?: string[];
}

export interface ScreenContribution {
  id: string;
  title: string;
  icon?: string;
  frontends?: string[];
  /** Page id to document file (or renderer variants). */
  pages?: Record<string, string | string[]>;
}

export interface PluginFeedHealth {
  lastPollAt?: string;
  lastOkAt?: string;
  lastError?: string;
  consecutiveErrors: number;
  nextPollSec?: number;
  nextPollAt?: string;
  subscribers: number;
  polling: boolean;
}

export interface PluginFeedLeagueSummary {
  id: string;
  name: string;
  abbr?: string;
  eventCount: number;
}

export interface PluginFeedOverview {
  id: string;
  title: string;
  minIntervalSec: number;
  entityKinds?: string[];
  active: boolean;
  health: PluginFeedHealth;
  eventCount: number;
  liveCount: number;
  upcomingCount: number;
  leagues?: PluginFeedLeagueSummary[];
  entityCounts?: Record<string, number>;
  entityTotal: number;
}

export interface PluginScreenFrontendOverview {
  id: string;
  name: string;
  published: boolean;
  reason: string;
  /** The owner's switch, for document screens and surfaces. */
  enabled?: boolean;
}

export interface PluginScreenOverview {
  id: string;
  title: string;
  icon?: string;
  feed?: string;
  frontends: PluginScreenFrontendOverview[];
  /** "screen" or "surface"; absent on 0.3.19 section screens. */
  kind?: "screen" | "surface";
  presentation?: string;
}

export interface PluginLiveEventCompetitor {
  id: string;
  name: string;
  short?: string;
  abbr?: string;
  logo?: string;
  score?: string;
  home?: boolean;
  winner?: boolean;
}

export interface PluginLiveEventRankRow {
  pos: number;
  name: string;
  abbr?: string;
  detail?: string;
  secondary?: string;
}

export interface PluginLiveEventSummary {
  id: string;
  feed: string;
  league: { id: string; name: string; abbr?: string; logo?: string };
  title?: string;
  start: string;
  status: { state: string; detail?: string; period?: number; clock?: string; close?: boolean };
  competitors: PluginLiveEventCompetitor[];
  ranking?: PluginLiveEventRankRow[];
  venue?: string;
  watchCount: number;
  watch?: PluginLiveWatchTarget[];
}

/** Where an event can be watched; never carries stream addresses. */
export interface PluginLiveWatchTarget {
  kind: "channel" | "addon" | "plugin" | string;
  channelId?: string;
  name: string;
  number?: string;
  live: boolean;
  confidence?: number;
  available: boolean;
  sourceName?: string;
  alternates?: PluginLiveWatchTarget[];
}

export interface PluginLiveEventsOverview {
  pluginId: string;
  feeds: PluginFeedOverview[];
  screens: PluginScreenOverview[];
  events: PluginLiveEventSummary[];
  totalEvents: number;
  liveCount: number;
  upcomingCount: number;
}

export interface PluginManifest {
  id: string;
  version: string;
  name: string;
  description?: string;
  logo?: string;
  /** Stremio add-on manifests declare resources and catalogues directly. */
  resources?: (string | { name: string })[];
  catalogs?: { id: string; type: string; name?: string }[];
  ether?: {
    protocol?: number;
    kind?: string;
    capabilities?: string[];
    summary?: string;
    author?: { name?: string; url?: string };
    license?: string;
    repo?: string;
    icon?: string;
    runtime?: { kind?: string; entry?: string; module?: string; limits?: Partial<RuntimeLimits> };
    /** How to run a remote plugin's program (sidecars). */
    sidecar?: {
      docker?: string;
      download?: string;
      command?: string;
      docs?: string;
    };
    permissions?: DeclaredPermissions;
    contributes?: {
      source?: { class?: string };
      frontendAdapters?: { uploadPaths?: { path: string; maxBytes: number }[] }[];
      mediaKinds?: { key: string; label: string; library?: { name: string } }[];
      liveFeeds?: LiveFeedContribution[];
      screens?: ScreenContribution[];
      setup?: import("../libraries/api").SetupCopy & {
        steps: import("../libraries/api").SetupStepSpec[];
      };
      events?: { subscribe?: string[] };
      pages?: { key: string; label: string; route: string }[];
      slots?: { slot: string; key: string; label: string; route: string }[];
    };
  };
}

export interface RuntimeLimits {
  uploadBytes?: number;
  durableBytes?: number;
  durableFiles?: number;
  durableFreePercent?: number;
  fetchBytes?: number;
  archiveMemberBytes?: number;
  archiveExpandedBytes?: number;
  archiveMembers?: number;
  maxItems?: number;
  /** Owner limit on titles one sync of each plugin list reads (config only). */
  listItems?: number;
  memoryBytes: number;
  deadline: string;
  unitBudget: number;
  poolSize?: number;
}

/** Titles one sync of each plugin list reads: asked for and allowed. */
export interface ListItemsGrant {
  requested: number;
  granted: number;
}

export interface DurableQuota {
  quotaBytes: number;
  quotaFiles: number;
}

export interface PluginDetail extends PluginSummary {
  connectionEndpoint?: string;
  durableQuota?: DurableQuota;
  runtimeLimits?: RuntimeLimits;
  listItems?: ListItemsGrant;
  manifest: PluginManifest;
  permissions: {
    lines: string[];
    declared: DeclaredPermissions;
    grants: PluginGrants;
    needsViewers: boolean;
    needsFolders: boolean;
    needsOperatorHosts?: boolean;
  };
  blockedLocalHosts?: string[];
  pendingOperatorHosts?: string[];
  healthDetail: PluginHealth;
  privacy: {
    declaredHosts: string[];
    observedHosts: Record<string, number>;
    undeclared?: string[];
  };
  impact: {
    calls: number;
    errors: number;
    p50Ms: number;
    p95Ms: number;
    egressBytes: number;
    kvBytes: number;
    items?: number;
    maxItems?: number;
    slow: number;
    eventDrops: number;
    restarts: number;
  };
  addedPermissions?: string[];
  changelog?: string;
}

export interface InstallPreview {
  reviewFingerprint?: string;
  durableQuota?: DurableQuota;
  runtimeLimits?: RuntimeLimits;
  listItems?: ListItemsGrant;
  manifest: PluginManifest;
  /** Manifest summary with any "$t:" reference resolved by the server. */
  summary?: string;
  /** Resolved preview icon URL or data URI (packaged SVGs are rasterized). */
  icon?: string;
  permissions: string[];
  needsViewers: boolean;
  needsFolders: boolean;
  needsOperatorHosts?: boolean;
  localHosts?: string[];
  pendingOperatorHosts?: string[];
  verified: boolean;
  stremioOnly: boolean;
  alreadyInstalled?: boolean;
  installedVersion?: string;
  addedPermissions?: string[];
}

export interface JournalEntry {
  id: number;
  plugin: string;
  op: string;
  detail?: string;
  shadow: boolean;
  undone: boolean;
  created: string;
}

export interface CatalogueVersion {
  version: string;
  url: string;
  sha256: string;
  releasedAt?: string;
  minEther?: string;
  permissions?: DeclaredPermissions;
}

export interface CatalogueEntry {
  adult?: boolean;
  marketplaceId?: string;
  marketplaceName?: string;
  id: string;
  name: string;
  summary: string;
  description?: string;
  kind: string;
  category?: string;
  icon?: string;
  repo?: string;
  homepage?: string;
  author?: string;
  license?: string;
  capabilities?: string[];
  permissions?: DeclaredPermissions;
  screenshots?: string[];
  versions: CatalogueVersion[];
  revoked?: boolean;
  reason?: string;
  latestVersion?: string;
  artifactUrl?: string;
  sha256?: string;
  permissionLines?: string[];
  installed: boolean;
  installedVersion?: string;
  updateAvailable?: boolean;
}

/** A plugin that answers as a Stremio add-on, edited in Studio or not. */
export function isAddon(p: { stremioOnly?: boolean; host?: string }): boolean {
  return Boolean(p.stremioOnly || p.host);
}

export function kindLabel(kind?: string, addon?: boolean): string {
  if (addon) return t("Stremio");
  switch (kind) {
    case "source":
      return t("Source");
    case "integration":
      return t("Integration");
    case "notification_channel":
      return t("Notification");
    case "livetv_source":
      return t("Live TV");
    case "extension":
      return t("Extension");
    case "content":
      return t("Content");
    default:
      return t("Plugin");
  }
}

export function categoryLabel(category?: string): string {
  switch (category) {
    case "live_tv":
      return t("Live TV");
    case "subtitles":
      return t("Subtitles");
    case "sources":
      return t("Sources");
    case "automation":
      return t("Automation");
    case "lists":
      return t("Lists and shelves");
    case "ranking":
      return t("Release ranking");
    default:
      return category ? humanizeKey(category) : t("General");
  }
}

export function kindIcon(kind?: string, size = 18): ReactNode {
  switch (kind) {
    case "source":
      return createElement(Network, { size });
    case "integration":
      return createElement(Plug, { size });
    case "notification_channel":
      return createElement(Bell, { size });
    case "livetv_source":
      return createElement(Tv, { size });
    case "extension":
      return createElement(Blocks, { size });
    case "content":
      return createElement(Library, { size });
    default:
      return createElement(Puzzle, { size });
  }
}

export function pluginHealthLevel(health: string, enabled = true): HealthLevel {
  if (!enabled || health === "disabled") return "off";
  switch (health) {
    case "ok":
      return "ok";
    case "attention":
    case "warn":
      return "warn";
    case "error":
      return "error";
    default:
      return "unknown";
  }
}

const LOCAL_REACH_PREFIX = "May reach on your network: ";
const CONNECTS_PREFIX = "Connects to ";
const ADDS_SCREEN_PREFIX = "Adds a screen: ";

const LIST_ITEMS_LINE = /^Syncs up to ([\d,]+) titles per list$/;

/** The review line for a list size, from the server's English line. */
export function listItemsLine(count: number): string {
  return t("Syncs up to {count} titles per list", {
    count: new Intl.NumberFormat(getLocale()).format(count),
  });
}

export function durablePermissionLine(quota?: DurableQuota): string {
  return quota
    ? t("Stores up to {size} and {files} saved files", {
        size: formatBytes(quota.quotaBytes),
        files: formatNumber(quota.quotaFiles),
      })
    : t("Stores saved data until deleted");
}

const capabilityPermissionLabels = localized((): Record<string, string> => ({
  "Adds tools for the AI assistant": t("Assistant tool"),
  "Adds a frontend adapter": t("Apps"),
  "Resolves playback sources for custom libraries": t("Playback"),
  "Provides custom library catalogues": t("Catalogue sources"),
  "Matches custom library items": t("Matching"),
  "Acts as a debrid provider": t("Debrid provider"),
  "Provides stream sources": t("Stream sources"),
  "Adds console pages or panels": t("Console"),
  "Provides subtitles": t("Subtitles"),
  "Adds a notification channel": t("Notifications"),
  "Provides metadata": t("Metadata"),
  "Provides playback markers": t("Chapters and skip markers"),
  "Provides live TV channels": t("Live TV channels"),
  "Provides On Air content": t("On air"),
  "Provides a live TV style pack": t("Look"),
  "Provides curated lists": t("Plugin lists"),
  "Provides a plugin directory": t("Plugin directory"),
  "Adds a release ranking step": t("Ranking step"),
  "Adds a rule condition": t("Rule condition"),
}));

const runtimePermissionLabels = localized((): Record<string, string> => ({
  "memory limit": t("Memory"),
  "fetch size limit": t("Download limit"),
  "read size limit": t("Read"),
  "archive member limit": t("Archive member (GiB)"),
  "archive expanded limit": t("Archive total (GiB)"),
  "archive member count limit": t("Archive members"),
  "stored items limit": t("Catalogue items"),
  "compute budget limit": t("Work units"),
  "instance pool size": t("Instances"),
  "call deadline": t("Time"),
}));

export function translatePermissionLine(line: string): string {
  const capabilityPrefix = "Adds capability: ";
  const capability =
    capabilityPermissionLabels[line] ??
    (line.startsWith(capabilityPrefix) ? line.slice(capabilityPrefix.length) : null);
  if (capability) return t("Adds a capability: {capability}", { capability });

  const toolPrefix = "Adds tool: ";
  if (line.startsWith(toolPrefix)) {
    return t("Adds a tool: {tool}", { tool: line.slice(toolPrefix.length) });
  }

  const increase = /^Raises (.+) to (.+)$/.exec(line);
  const limit = increase && runtimePermissionLabels[increase[1]!];
  if (increase && limit) {
    const raw = increase[2]!;
    let value = raw;
    if (raw.endsWith(" bytes")) {
      const bytes = Number(raw.slice(0, -" bytes".length));
      const archiveGiB = ["archive member limit", "archive expanded limit"].includes(increase[1]!);
      value = archiveGiB ? formatNumber(bytes / 1073741824) : formatBytes(bytes);
    } else if (/^\d+$/.test(raw)) {
      value =
        increase[1] === "compute budget limit" && Number(raw) >= 2 ** 53
          ? t("Unlimited")
          : formatNumber(Number(raw));
    }
    return t("Raises {limit} to {value}", { limit, value });
  }

  if (line === "Stores saved data until deleted") return durablePermissionLine();
  const listItems = LIST_ITEMS_LINE.exec(line);
  if (listItems) {
    return listItemsLine(Number(listItems[1]!.replace(/,/g, "")));
  }
  if (line.startsWith(LOCAL_REACH_PREFIX)) {
    return t("May reach on your network: {hosts}", {
      hosts: line.slice(LOCAL_REACH_PREFIX.length),
    });
  }
  if (line.startsWith(ADDS_SCREEN_PREFIX)) {
    return t("Adds a screen: {screen}", {
      screen: line.slice(ADDS_SCREEN_PREFIX.length),
    });
  }
  if (line === "May reach your network when you enter a server IP address and port") {
    return t("May reach your network when you enter a server IP address and port");
  }
  const certificatePrefix = "Can use a certificate you provide in ";
  if (line.startsWith(certificatePrefix)) {
    return t("Can use a certificate you provide in {setting}", {
      setting: line.slice(certificatePrefix.length),
    });
  }
  const skipCheckPrefix = "Can skip checking a server’s identity if you turn on ";
  if (line.startsWith(skipCheckPrefix)) {
    return t("Can skip checking a server’s identity if you turn on {setting}", {
      setting: line.slice(skipCheckPrefix.length),
    });
  }
  if (line === "Stops using a certificate you provide") {
    return t("Stops using a certificate you provide");
  }
  if (line === "Stops letting you skip checking a server’s identity") {
    return t("Stops letting you skip checking a server’s identity");
  }
  if (line === TCP_OWNER_PERMISSION) {
    return t("This plugin can connect to servers you list");
  }
  if (line === "Provides live event feeds") {
    return t("Provides live event feeds");
  }
  if (
    line.startsWith(CONNECTS_PREFIX) &&
    line !== "Connects to the add-on address you gave" &&
    line !== "Connects to the add-on it was made from" &&
    line !== "Connects to addresses you approve"
  ) {
    const rest = line.slice(CONNECTS_PREFIX.length);
    return rest.includes(", ")
      ? t("Connects to {hosts}", { hosts: rest })
      : t("Connects to {host}", { host: rest });
  }
  return t(line);
}

export interface GrantItem {
  key: string;
  label: string;
  revocable: boolean;
}

/**
 * Maps a plugin's declared permissions and capabilities to revocable grant rows
 * in plain words (SPEC §5.4).
 */
export function buildGrantItems(detail: PluginDetail): GrantItem[] {
  const d = detail.permissions.declared ?? {};
  const items: GrantItem[] = [];

  if (d.network && d.network.length > 0) {
    const fixed = d.network.filter((h) => h !== "operator");
    const hasOperator = d.network.includes("operator");
    let label: string;
    if (hasOperator && fixed.length === 0) {
      label = t("Connects to addresses you approve");
    } else {
      const parts = hasOperator ? [...fixed, t("addresses you approve")] : fixed;
      label =
        parts.length === 1
          ? t("Connects to {host}", { host: parts[0]! })
          : t("Connects to {hosts}", { hosts: parts.join(", ") });
    }
    items.push({
      key: "network",
      label,
      revocable: true,
    });
  }
  if (d.tcp?.destinations.length) {
    const servers = d.tcp.destinations.filter((host) => host !== "operator");
    items.push({
      key: "tcp",
      label: d.tcp.destinations.includes("operator")
        ? t("This plugin can connect to servers you list")
        : t("Connects to {hosts}", { hosts: servers.join(", ") }),
      revocable: true,
    });
  }
  if (d.tcp?.playback) {
    items.push({
      key: "tcp.playback",
      label: t("Keeps approved server connections open while you watch"),
      revocable: true,
    });
  }
  if (d.catalog === "read") {
    items.push({
      key: "catalog",
      label: t("Reads your catalogue"),
      revocable: true,
    });
  }
  if (d.viewers?.identity && d.viewers.identity !== "none") {
    items.push({
      key: "viewers.identity",
      label: t("Sees who is watching (viewers you choose)"),
      revocable: true,
    });
  }
  if (d.viewers?.watch_history && d.viewers.watch_history !== "none") {
    items.push({
      key: "viewers.watch_history",
      label:
        d.viewers.watch_history === "own_items"
          ? t("See what each viewer recently played from this plugin")
          : t("Reads watch history"),
      revocable: true,
    });
  }
  if (d.viewers?.write_watch_state && d.viewers.write_watch_state !== "none") {
    items.push({
      key: "viewers.write_watch_state",
      label: t("Marks titles watched"),
      revocable: true,
    });
  }
  if (d.collections === "write") {
    items.push({
      key: "collections",
      label: t("Creates and updates collections"),
      revocable: true,
    });
  }
  if (d.folders === "read") {
    items.push({
      key: "folders",
      label: t("Reads folders you choose"),
      revocable: true,
    });
  }
  if (d.sources === "acquire" || d.sources === "acquire+check") {
    items.push({
      key: "sources",
      label: t("Searches your indexers and opens sources through your debrid accounts"),
      revocable: true,
    });
  } else if (d.sources === "search" || d.sources === "search+check") {
    items.push({
      key: "sources",
      label: t("Searches your indexers for sources"),
      revocable: true,
    });
  }
  if (d.sources === "search+check" || d.sources === "acquire+check") {
    items.push({
      key: "sources.check",
      label: t("Checks Usenet releases in the background within a daily allowance"),
      revocable: true,
    });
  }
  if (d.ai === "complete" || d.ai === "complete+search") {
    items.push({
      key: "ai",
      label: t("Uses your configured language model"),
      revocable: true,
    });
  }
  if (d.ai === "complete+search") {
    items.push({
      key: "ai.search",
      label: t("Uses your language model while a viewer searches"),
      revocable: true,
    });
  }
  if (d.storage === "durable") {
    items.push({
      key: "storage",
      label: durablePermissionLine(detail.durableQuota),
      revocable: true,
    });
  }
  if (d.media === "probe") {
    items.push({
      key: "media",
      label: t("Probes media container metadata"),
      revocable: true,
    });
  }
  if (d.secrets && d.secrets.length > 0) {
    items.push({
      key: "secrets",
      label: t("Stores an access token"),
      revocable: true,
    });
  }
  const hasEvents =
    detail.capabilities?.includes("events") ||
    Boolean(detail.manifest?.ether?.contributes?.events?.subscribe?.length);
  if (hasEvents) {
    items.push({
      key: "events",
      label: t("Gets play and new-release events"),
      revocable: true,
    });
  }

  if (items.length === 0) {
    const fallbackLines =
      detail.permissions.lines.length > 0
        ? detail.permissions.lines
        : [t("Needs no access to your server or the network")];
    for (const [idx, line] of fallbackLines.entries()) {
      items.push({
        key: `line-${idx}`,
        label: translatePermissionLine(line),
        revocable: false,
      });
    }
  }
  return items;
}

export interface PlacementLink {
  kind: string;
  id: string;
  label: string;
  area: string;
  href: string;
}

function frontendDisplayName(id: string): string {
  switch (id) {
    case "vela":
      return "Vela";
    case "plex":
      return "Plex";
    case "jellyfin":
      return "Jellyfin";
    case "emby":
      return "Emby";
    case "silo":
      return "Silo";
    case "stremio":
      return "Stremio";
    case "xtream":
      return "Xtream";
    default:
      return humanizeKey(id);
  }
}

/**
 * Turns registry descriptors and manifest contributions owned by a plugin into
 * deep links showing where the plugin appears across the console and apps.
 */
export function buildPlacements(
  descriptors: Descriptor[],
  pluginId: string,
  manifest?: PluginManifest,
): PlacementLink[] {
  const owned = descriptors.filter((d) => d.owner === pluginId);
  const out: PlacementLink[] = [];
  const seen = new Set<string>();

  for (const d of owned) {
    if (d.kind === "navItem") continue;
    const rawKey = d.id.includes("/") ? (d.id.split("/").pop() ?? d.id) : d.id;
    const label = textOf(d.label) || rawKey;
    let kind: string = d.kind;
    let area = t("Console");
    let href = "/plugins";

    switch (d.kind) {
      case "page":
        area = t("Plugin page");
        href = `/p/${encodeURIComponent(pluginId)}/${encodeURIComponent(rawKey)}`;
        break;
      case "collectionSource":
        area = t("Collections");
        href = "/collections/new";
        break;
      case "rowSource":
        area = t("Home Screens");
        href = "/recommendations";
        break;
      case "liveTVSource":
        area = t("Live TV");
        href = "/livetv";
        break;
      case "rankingStep":
        area = t("Release ranking");
        href = "/releases/profiles";
        break;
      case "ruleField":
        area = t("Release rules");
        href = "/releases/profiles";
        break;
      case "channelKind":
      case "eventKind":
        area = t("Notifications");
        href = "/notifications";
        break;
      case "subtitleProvider":
        area = t("Integrations");
        href = settingHref("/services/overview", "subtitle-providers");
        break;
      case "markerSource":
        area = t("Playback");
        href = "/playback";
        break;
      case "sourceKind":
        area = t("Sources");
        href = "/sources";
        break;
      case "integration":
        area = t("Integrations");
        href = "/services";
        break;
      case "slot": {
        const meta = (isPlainObject(d.meta) ? d.meta : {}) as { slot?: string };
        area = t("Console slot");
        if (meta.slot === "dashboard.panel") href = "/";
        else if (meta.slot === "title.panel" || meta.slot === "actionMenu.title")
          href = "/libraries";
        else if (meta.slot === "viewer.tab" || meta.slot === "actionMenu.viewer") href = "/viewers";
        else if (meta.slot === "actionMenu.collection") href = "/collections";
        else if (meta.slot === "actionMenu.release") href = "/releases";
        break;
      }
      case "command":
        area = t("Command search");
        href = "/plugins";
        break;
      case "tool":
        area = t("Ask Ether");
        href = "/plugins";
        break;
      default:
        kind = "console";
        break;
    }

    const dedupeKey = `${d.kind}:${rawKey}:${href}`;
    if (seen.has(dedupeKey)) continue;
    seen.add(dedupeKey);
    out.push({ kind, id: dedupeKey, label, area, href });
  }

  const contributes = manifest?.ether?.contributes;
  for (const sc of contributes?.screens ?? []) {
    const title = sc.title && !sc.title.startsWith("$t:") ? sc.title : sc.id;
    const frontends = sc.frontends?.length ? sc.frontends : ["vela"];
    for (const fe of frontends) {
      const label = t("{app} › {screen}", { app: frontendDisplayName(fe), screen: title });
      const href = `/apps/${encodeURIComponent(fe)}`;
      const dedupeKey = `screen:${fe}:${sc.id}`;
      if (seen.has(dedupeKey)) continue;
      seen.add(dedupeKey);
      out.push({ kind: "screen", id: dedupeKey, label, area: label, href });
    }
  }

  for (const lf of contributes?.liveFeeds ?? []) {
    const title = lf.title && !lf.title.startsWith("$t:") ? lf.title : lf.id;
    const dedupeKey = `liveFeed:${lf.id}`;
    if (seen.has(dedupeKey)) continue;
    seen.add(dedupeKey);
    out.push({
      kind: "liveFeed",
      id: dedupeKey,
      label: title,
      area: t("Live events"),
      href: "/apps/vela",
    });
  }

  return out;
}

const LANGUAGE_CODES = ["en", "fr", "es", "de", "it", "pt", "ja", "ko", "zh"];

/** The schema language choices, named in the console language. */
function languageOptions(): { value: string; label: string }[] {
  let names: Intl.DisplayNames | null = null;
  try {
    names = new Intl.DisplayNames([getLocale()], { type: "language" });
  } catch {
    names = null;
  }
  return LANGUAGE_CODES.map((code) => ({ value: code, label: names?.of(code) ?? code }));
}

interface RawFieldOption {
  value: string;
  label: string;
  hint?: string;
  description?: string;
}

export interface RawField {
  key?: string;
  name?: string;
  id?: string;
  field?: string;
  label?: string;
  title?: string;
  hint?: string;
  help?: string;
  description?: string;
  kind?: string;
  type?: string;
  secret?: boolean;
  placeholder?: string;
  wide?: boolean;
  min?: number;
  max?: number;
  step?: number;
  unit?: string;
  numeric?: boolean;
  options?: RawFieldOption[];
  /** Runtime option source (plugin /ether/options) for select-like fields. */
  optionsFrom?: string;
  enum?: string[];
  fields?: RawField[];
  search?: boolean;
  lines?: number;
  code?: boolean;
  columns?: RawField[];
  addLabel?: string;
  /** A bool the person can see but not change; it shows its default. */
  disabled?: boolean;
  default?: unknown;
  visibleWhen?: FieldVisibility;
}

/**
 * Extracts field names that need dynamic options from POST /api/plugins/{id}/options/{field}.
 */
export function selectFieldsNeedingOptions(schema: Record<string, unknown>): string[] {
  const out: string[] = [];
  const visit = (node: unknown) => {
    if (!node) return;
    if (Array.isArray(node)) {
      node.forEach(visit);
      return;
    }
    if (isPlainObject(node)) {
      const f = node as RawField;
      const key = f.key ?? f.name ?? f.id ?? f.field;
      if (
        key &&
        (f.kind === "select" || f.kind === "multiSelect") &&
        !f.search &&
        (!Array.isArray(f.options) || f.options.length === 0) &&
        (!Array.isArray(f.enum) || f.enum.length === 0)
      ) {
        out.push(key);
      }
      for (const v of Object.values(node)) visit(v);
    }
  };
  visit(schema);
  return [...new Set(out)];
}

export function toFieldDef(
  raw: RawField,
  dynamicOptions: Record<string, RawFieldOption[]>,
  viewers: Viewer[] | null,
  currentValue: unknown,
): FieldDef | null {
  const key = raw.key ?? raw.name ?? raw.id ?? raw.field;
  if (!key) return null;
  const label = raw.label ?? raw.title ?? humanizeKey(key);
  const help = raw.hint ?? raw.help ?? raw.description;
  const kind =
    (raw.secret || raw.type === "secret" || raw.type === "password" ? "secret" : raw.kind) ??
    (raw.type === "boolean" || raw.type === "switch"
      ? "bool"
      : raw.type === "number" || raw.type === "integer"
        ? "number"
        : raw.enum || raw.options?.length
          ? "select"
          : "text");

  const common = { key, label, help, visibleWhen: raw.visibleWhen };
  switch (kind) {
    case "group":
      return {
        ...common,
        kind: "group",
        fields: (raw.fields ?? [])
          .map((sub) =>
            toFieldDef(
              sub,
              dynamicOptions,
              viewers,
              isPlainObject(currentValue) ? currentValue[sub.key ?? ""] : undefined,
            ),
          )
          .filter((x): x is FieldDef => x !== null),
      };
    case "bool":
      return raw.disabled === true
        ? { ...common, kind: "bool", disabled: true, disabledValue: raw.default !== false }
        : { ...common, kind: "bool" };
    case "number":
      return {
        ...common,
        kind: "number",
        min: raw.min,
        max: raw.max,
        step: raw.step,
        unit: raw.unit,
      };
    case "bytes":
      return {
        ...common,
        kind: "bytes",
        unit: raw.unit === "GiB" ? "GiB" : "MiB",
      };
    case "secret":
      return {
        ...common,
        kind: "secret",
        placeholder: raw.placeholder,
      };
    case "duration":
      return {
        ...common,
        kind: "duration",
        placeholder: raw.placeholder,
      };
    case "readonly":
      return { ...common, kind: "readonly" };
    case "hidden":
      return { ...common, kind: "hidden" };
    case "list":
      return {
        ...common,
        kind: "list",
        placeholder: raw.placeholder,
        numeric: raw.numeric,
      };
    case "orderedList":
    case "multiSelect": {
      const baseOpts =
        raw.options && raw.options.length > 0
          ? raw.options.map((o) => ({
              value: String(o.value),
              label: String(o.label),
              description: o.hint ?? o.description,
            }))
          : raw.enum
            ? raw.enum.map((e) => ({ value: String(e), label: String(e) }))
            : (dynamicOptions[key] ?? []).map((o) => ({
                value: String(o.value),
                label: String(o.label),
                description: o.hint ?? o.description,
              }));
      if (kind === "orderedList" && baseOpts.length === 0 && !raw.optionsFrom) {
        // An ordered list with no choices to order is a free list of entries.
        return {
          ...common,
          kind: "list",
          placeholder: raw.placeholder,
          numeric: raw.numeric,
        };
      }
      return {
        ...common,
        kind: kind === "orderedList" ? "orderedList" : "multiSelect",
        options: baseOpts,
        optionsFrom: raw.optionsFrom,
        placeholder: raw.placeholder,
        search: raw.search,
        numeric: raw.numeric,
      };
    }
    case "language": {
      const opts = languageOptions();
      if (
        typeof currentValue === "string" &&
        currentValue &&
        !raw.optionsFrom &&
        !opts.some((o) => o.value === currentValue)
      ) {
        opts.push({ value: currentValue, label: currentValue });
      }
      return {
        ...common,
        kind: "select",
        options: opts,
      };
    }
    case "viewer": {
      const opts = (viewers ?? []).map((v) => ({
        value: String(v.id),
        label: v.title || v.username,
      }));
      return {
        ...common,
        kind: "select",
        options: opts,
        numeric: true,
      };
    }
    case "select": {
      const baseOpts =
        raw.options && raw.options.length > 0
          ? raw.options
          : raw.enum
            ? raw.enum.map((e) => ({ value: String(e), label: String(e) }))
            : (dynamicOptions[key] ?? []);
      const opts = [...baseOpts];
      if (
        typeof currentValue === "string" &&
        currentValue &&
        !opts.some((o) => o.value === currentValue)
      ) {
        opts.push({ value: currentValue, label: currentValue });
      }
      return {
        ...common,
        kind: "select",
        search: raw.search,
        placeholder: raw.placeholder,
        options: opts,
        optionsFrom: raw.optionsFrom,
        numeric: raw.numeric,
      };
    }
    case "textarea":
      return {
        ...common,
        kind: "textarea",
        placeholder: raw.placeholder,
        lines: raw.lines,
        code: raw.code,
      };
    case "color":
      return { ...common, kind: "color" };
    case "rows":
      return {
        ...common,
        kind: "rows",
        addLabel: raw.addLabel,
        columns: (raw.columns ?? [])
          .map((col) => toFieldDef(col, dynamicOptions, viewers, undefined))
          .filter((x): x is FieldDef => x !== null),
      };
    case "url":
      return {
        ...common,
        kind: "text",
        placeholder: raw.placeholder ?? "https://",
        wide: raw.wide ?? true,
      };
    default:
      return {
        ...common,
        kind: "text",
        placeholder: raw.placeholder,
        wide: raw.wide,
      };
  }
}

/**
 * Converts a plugin settings schema into FieldGroup[] for SchemaGroups.
 */
export function schemaToFieldGroups(
  schema: Record<string, unknown>,
  values: Record<string, unknown>,
  dynamicOptions: Record<string, RawFieldOption[]>,
  viewers: Viewer[] | null,
): FieldGroup[] {
  if (!schema || Object.keys(schema).length === 0) return [];

  if (Array.isArray(schema.groups)) {
    return (
      schema.groups as {
        id?: string;
        key?: string;
        title?: string;
        label?: string;
        description?: string;
        hint?: string;
        advanced?: boolean;
        fields?: RawField[];
      }[]
    )
      .map((g, idx) => ({
        id: g.id ?? g.key ?? `group-${idx}`,
        title: g.title ?? g.label,
        description: g.description ?? g.hint,
        advanced: Boolean(g.advanced),
        fields: (g.fields ?? [])
          .map((f) => toFieldDef(f, dynamicOptions, viewers, values[f.key ?? f.name ?? ""]))
          .filter((x): x is FieldDef => x !== null),
      }))
      .filter((g) => g.fields.length > 0);
  }

  if (Array.isArray(schema.fields)) {
    const fields = (schema.fields as RawField[])
      .map((f) => toFieldDef(f, dynamicOptions, viewers, values[f.key ?? f.name ?? ""]))
      .filter((x): x is FieldDef => x !== null);
    if (fields.length === 0) return [];
    return [
      {
        id: "general",
        title: typeof schema.title === "string" ? schema.title : undefined,
        description: typeof schema.description === "string" ? schema.description : undefined,
        fields,
      },
    ];
  }

  if (isPlainObject(schema.properties)) {
    const props = schema.properties as Record<string, RawField>;
    const fields = Object.entries(props)
      .map(([k, v]) => toFieldDef({ ...v, key: k }, dynamicOptions, viewers, values[k]))
      .filter((x): x is FieldDef => x !== null);
    if (fields.length === 0) return [];
    return [{ id: "general", fields }];
  }

  return [];
}

/**
 * Maps API field errors (including JSON pointers like "/region" or "/group/key")
 * to SchemaGroups dotted error paths ("settings.region").
 */
export function mapApiFieldErrors(
  fields: { field: string; message: string }[] | undefined,
  prefix = "settings",
): Record<string, string> {
  const out: Record<string, string> = {};
  for (const f of fields ?? []) {
    const clean = f.field
      .replace(/^\/+/, "")
      .replace(/\//g, ".")
      .replace(new RegExp(`^${prefix}\\.`), "");
    const key = clean ? `${prefix}.${clean}` : prefix;
    out[key] = f.message;
  }
  return out;
}

export function journalOpLabel(op: string): string {
  switch (op) {
    case "collections.upsert":
      return t("Updated collection");
    case "viewers.setWatchState":
      return t("Changed watch state");
    default:
      return op;
  }
}

export { FolderOpen, Globe };
