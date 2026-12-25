import {
  Badge,
  Button,
  Checkbox,
  Popover,
  Switch,
  Tooltip,
  cn,
  confirmDialog,
} from "@braedonsaunders/appkit-ui";
import {
  ArrowRight,
  ArrowUpDown,
  ChevronDown,
  GripVertical,
  Pencil,
  Plus,
  Settings,
  SlidersHorizontal,
  Trash2,
  Tv,
} from "lucide-react";
import { memo, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { ActionMenu } from "../../components/ActionMenu";
import { Drawer } from "../../components/Drawer";
import { Segmented } from "../../components/fields";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { localized, t, tn } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { uuid } from "../../lib/api";
import { formatNumber } from "../../lib/format";
import { useMediaQuery } from "../../lib/hooks";
import { LIVE_APPS, type LiveApp, liveAppChipLabel, liveAppNote } from "./ChannelApps";
import { ChannelBulkBar, type ChannelPatch, appStates } from "./ChannelBulkBar";
import { channelMatchesScope, scopeValue, type ChannelScope } from "./guide-filter";
import { ChannelLogo } from "./ChannelLogo";
import { MoveChannelDialog } from "./MoveChannelDialog";
import { GuideTabsDrawer } from "./SourceGroups";
import { ManageOwnerGroupsDrawer, OwnerGroupDrawer } from "./OwnerGroupDrawer";
import {
  hasListings,
  channelVisibleInApp,
  compressOwnerGroupMembers,
  isChannelSource,
  normGroup,
  type GuideTabSelection,
  type OwnerGroupBatch,
  type ChannelAppChange,
  type ChannelSummary,
  type Coverage,
  type OwnerGroup,
  type Source,
} from "./model";
import {
  compareChannelNumber,
  compareParsedChannelNumber,
  computeReorderPlan,
  parseChannelNumber,
  slotToTargetIndex,
  targetIndexToSlot,
  type ChannelNumberChange,
  type ReorderPlan,
} from "./reorder";

export type ChannelFilter = "all" | "live" | "favorites" | "virtual" | "iptv" | "missing" | "off";

export type ChannelSort = "number" | "name" | "id" | "source";

export type ChannelStatusFilter = "all" | "enabled" | "disabled" | "shown" | "hidden";

export const CHANNEL_FILTERS = localized<{ value: ChannelFilter; label: string }[]>(() => [
  { value: "all", label: t("Everything") },
  { value: "favorites", label: t("Favourites") },
  { value: "virtual", label: t("Virtual") },
  { value: "iptv", label: "IPTV" },
  { value: "missing", label: t("Needs a guide") },
]);

type ScopeCount = { total: number; shown: number };

type ChannelDragState = {
  mode: "pointer" | "keyboard";
  channelId: string;
  fromIndex: number;
  targetIndex: number;
  activated: boolean;
  pointerId?: number;
  startY?: number;
  clientY?: number;
  ghostLeft?: number;
  ghostWidth?: number;
};

const ROW_HEIGHT = 56;
const DRAG_ACTIVATION_PX = 4;
const AUTOSCROLL_EDGE_PX = 56;
const DEFAULT_VIEWPORT_HEIGHT = 900;
const collator = new Intl.Collator();
const guideTabDismissalsKey = "ether-livetv-guide-tab-dismissals";

function readGuideTabDismissals(): Set<string> {
  try {
    const entries: unknown = JSON.parse(localStorage.getItem(guideTabDismissalsKey) ?? "[]");
    if (Array.isArray(entries))
      return new Set(entries.filter((entry) => typeof entry === "string"));
  } catch {
    // The drawer still works when browser storage is unavailable.
  }
  return new Set();
}

function guideTabKey(sourceId: string, name: string): string {
  return JSON.stringify([sourceId, normGroup(name)]);
}

function sameScope(a: ChannelScope, b: ChannelScope): boolean {
  return scopeValue(a) === scopeValue(b);
}

export function ChannelsWorkspace({
  channels,
  sources,
  coverage,
  ownerGroups,
  scope,
  onScopeChange: setScope,
  toolbarActions,
  onOpenSettings,
  query,
  filter,
  onFilterChange,
  sort,
  onSortChange,
  missingCount,
  selectedChannelId,
  busy,
  onOpenChannel,
  onSaveOwnerGroups,
  onAddGuideTabs,
  onUpdateOwnerGroups,
  onSetChannelsApp,
  onUpdateChannels,
  onRenumberChannels,
  onReorderSources,
}: {
  channels: ChannelSummary[] | null;
  sources: Source[];
  coverage: ReadonlyMap<string, Coverage> | null;
  ownerGroups: OwnerGroup[];
  scope: ChannelScope;
  onScopeChange: (scope: ChannelScope) => void;
  toolbarActions?: ReactNode;
  onOpenSettings?: () => void;
  query: string;
  filter: ChannelFilter;
  onFilterChange: (next: ChannelFilter) => void;
  sort: ChannelSort;
  onSortChange: (next: ChannelSort) => void;
  missingCount: number | null;
  selectedChannelId: string | null;
  busy: boolean;
  onOpenChannel: (id: string) => void;
  onAddGuideTabs?: (selection: GuideTabSelection) => Promise<boolean>;
  onUpdateOwnerGroups?: (batch: OwnerGroupBatch) => Promise<boolean>;
  onSaveOwnerGroups: (groups: OwnerGroup[]) => Promise<boolean>;
  onSetChannelsApp: (change: ChannelAppChange) => Promise<boolean>;
  onUpdateChannels: (ids: string[], patch: ChannelPatch) => Promise<boolean>;
  onRenumberChannels?: (plan: ReorderPlan) => Promise<boolean>;
  onReorderSources?: (ids: string[]) => Promise<void>;
}) {
  const { locale } = useLocale();
  const compactGroups = useMediaQuery("(max-width: 1023px)");
  const isCompactScroll = useMediaQuery("(max-width: 1023px), (max-height: 512px)");
  const isPhone = useMediaQuery("(max-width: 767px)");
  const [groupsOpen, setGroupsOpen] = useState(false);
  const [filtersOpen, setFiltersOpen] = useState(false);
  const filtersTrigger = useRef<HTMLButtonElement>(null);
  const [filterPanel, setFilterPanel] = useState<{ align: "start" | "end"; width: number }>({
    align: "end",
    width: 288,
  });
  const focusFirstFilter = useCallback((panel: HTMLDivElement | null) => {
    panel?.querySelector("button")?.focus({ preventScroll: true });
  }, []);
  const [selectedApp, setSelectedApp] = useState<"all" | LiveApp>("all");
  const [statusFilter, setStatusFilter] = useState<ChannelStatusFilter>("all");
  const [checkedIds, setCheckedIds] = useState<Set<string>>(new Set());
  const selectionAnchor = useRef<string | null>(null);

  const [groupDrawer, setGroupDrawer] = useState<{ open: boolean; group: OwnerGroup | null }>({
    open: false,
    group: null,
  });
  const [groupBusy, setGroupBusy] = useState(false);
  const [groupMenuOpen, setGroupMenuOpen] = useState(false);
  const groupMenuTrigger = useRef<HTMLButtonElement>(null);
  const [dismissedGuideTabs, setDismissedGuideTabs] = useState(readGuideTabDismissals);
  const [tabSourceId, setTabSourceId] = useState("");
  const [manageGroups, setManageGroups] = useState(false);
  const guideTabSources = useMemo(
    () => sources.filter((s) => s.groups?.some((group) => group.name.trim())),
    [sources],
  );
  const linkedBySource = useMemo(() => {
    const linked = new Map<string, Set<string>>();
    for (const group of ownerGroups) {
      for (const member of group.groups) {
        const names = linked.get(member.sourceId) ?? new Set<string>();
        names.add(normGroup(member.name));
        linked.set(member.sourceId, names);
      }
    }
    return linked;
  }, [ownerGroups]);
  const tabSource = guideTabSources.find((s) => s.id === tabSourceId);
  const newTabsBySource = useMemo(() => {
    const pending = new Map<string, Set<string>>();
    if (!onAddGuideTabs) return pending;
    for (const source of guideTabSources) {
      const linked = linkedBySource.get(source.id);
      const names = new Set<string>();
      for (const group of source.groups ?? []) {
        const name = normGroup(group.name);
        if (
          group.newGuideTab &&
          name &&
          !linked?.has(name) &&
          !dismissedGuideTabs.has(guideTabKey(source.id, name))
        ) {
          names.add(name);
        }
      }
      if (names.size) pending.set(source.id, names);
    }
    return pending;
  }, [onAddGuideTabs, guideTabSources, linkedBySource, dismissedGuideTabs]);
  const newTabCount = [...newTabsBySource.values()].reduce((count, names) => count + names.size, 0);

  const openGuideTabs = () => {
    const scopedSource =
      "sourceId" in scope
        ? guideTabSources.find((source) => source.id === scope.sourceId)
        : undefined;
    const pendingSource = newTabsBySource.keys().next().value;
    const sourceId =
      (scopedSource && newTabsBySource.has(scopedSource.id) ? scopedSource.id : pendingSource) ??
      scopedSource?.id ??
      guideTabSources[0]?.id;
    if (sourceId) setTabSourceId(sourceId);
  };

  const dismissGuideTabs = (sourceId: string, names: ReadonlySet<string>) => {
    const next = new Set([...readGuideTabDismissals(), ...dismissedGuideTabs]);
    for (const name of names) next.add(guideTabKey(sourceId, name));
    try {
      localStorage.setItem(guideTabDismissalsKey, JSON.stringify([...next]));
    } catch {
      // Keep the dismissal for this view even when browser storage is unavailable.
    }
    setDismissedGuideTabs(next);
  };

  const applyGuideTabs = async (selection: GuideTabSelection) => {
    if (!onAddGuideTabs || groupBusy) return false;
    setGroupBusy(true);
    try {
      return await onAddGuideTabs(selection);
    } finally {
      setGroupBusy(false);
    }
  };

  const dragIndex = useRef<number | null>(null);
  const sourceDragId = useRef<string | null>(null);

  const [drag, setDrag] = useState<ChannelDragState | null>(null);
  const dragRef = useRef<ChannelDragState | null>(null);
  const [moveChannel, setMoveChannel] = useState<ChannelSummary | null>(null);
  const [announcement, setAnnouncement] = useState("");

  const listRef = useRef<HTMLDivElement>(null);
  const [scrollTop, setScrollTop] = useState(0);
  const [viewportHeight, setViewportHeight] = useState(DEFAULT_VIEWPORT_HEIGHT);

  const all = channels ?? [];

  const fullLineup = useMemo(() => {
    const keyed = all.map((c) => ({ c, k: parseChannelNumber(c.number) }));
    keyed.sort(
      (a, b) =>
        compareParsedChannelNumber(a.k, b.k) ||
        collator.compare(a.c.name, b.c.name) ||
        (a.c.id < b.c.id ? -1 : a.c.id > b.c.id ? 1 : 0),
    );
    return keyed.map((k) => k.c);
  }, [all]);

  useEffect(() => {
    if (!compactGroups) setGroupsOpen(false);
  }, [compactGroups]);

  useEffect(() => {
    if (selectedApp === "all" && (statusFilter === "shown" || statusFilter === "hidden")) {
      setStatusFilter("all");
    }
  }, [selectedApp, statusFilter]);

  const sourceNameById = useMemo(() => {
    const m = new Map<string, string>();
    for (const s of sources) m.set(s.id, s.name);
    return m;
  }, [sources]);

  // Single O(N) pass over allChannels to compute per-app totals, channel-to-owner-group
  // memberships, and counts for every row in the left group tree.
  const index = useMemo(() => {
    const groupsById = new Map(ownerGroups.map((group) => [group.id, group]));

    const appTotals: Record<LiveApp, number> = {
      plex: 0,
      jellyfin: 0,
      emby: 0,
      silo: 0,
      xtream: 0,
      m3u: 0,
      vela: 0,
    };
    const ownerGroupCounts = new Map<string, ScopeCount>();
    for (const g of ownerGroups) ownerGroupCounts.set(g.id, { total: 0, shown: 0 });

    const virtualCounts: ScopeCount = { total: 0, shown: 0 };
    const sourceMap = new Map<string, { counts: ScopeCount; groups: Map<string, ScopeCount> }>();
    for (const s of sources) {
      if (isChannelSource(s)) {
        sourceMap.set(s.id, { counts: { total: 0, shown: 0 }, groups: new Map() });
      }
    }

    const memberGroupsByChannel = new Map<string, OwnerGroup[]>();

    for (const c of all) {
      const cGroups = c.ownerGroupIds?.flatMap((id) => {
        const group = groupsById.get(id);
        return group ? [group] : [];
      });
      if (cGroups?.length) memberGroupsByChannel.set(c.id, cGroups);

      for (const app of LIVE_APPS) {
        if (channelVisibleInApp(c, app, cGroups)) appTotals[app]++;
      }

      const shownInSelected =
        selectedApp === "all" ? true : channelVisibleInApp(c, selectedApp, cGroups);

      if (cGroups) {
        for (const g of cGroups) {
          const stat = ownerGroupCounts.get(g.id);
          if (stat) {
            stat.total++;
            if (shownInSelected) stat.shown++;
          }
        }
      }

      if (c.kind === "virtual") {
        virtualCounts.total++;
        if (shownInSelected) virtualCounts.shown++;
      } else {
        const sid = c.sourceId ?? "";
        let srcEntry = sourceMap.get(sid);
        if (!srcEntry) {
          srcEntry = { counts: { total: 0, shown: 0 }, groups: new Map() };
          sourceMap.set(sid, srcEntry);
        }
        srcEntry.counts.total++;
        if (shownInSelected) srcEntry.counts.shown++;

        const gname = c.group ?? "";
        let grpStat = srcEntry.groups.get(gname);
        if (!grpStat) {
          grpStat = { total: 0, shown: 0 };
          srcEntry.groups.set(gname, grpStat);
        }
        grpStat.total++;
        if (shownInSelected) grpStat.shown++;
      }
    }

    return {
      appTotals,
      ownerGroupCounts,
      virtualCounts,
      sourceMap,
      memberGroupsByChannel,
    };
  }, [all, ownerGroups, sources, selectedApp]);

  const hasCoverage = useCallback(
    (c: ChannelSummary): boolean => {
      if (c.kind === "virtual") return true;
      if (coverage && (coverage.size > 0 || coverage.has(c.id))) {
        return hasListings(coverage.get(c.id));
      }
      return Boolean(c.guideId);
    },
    [coverage],
  );

  // Channels matching the left-tree scope, search query, and Show picker (before status filter).
  const scoped = useMemo(() => {
    const needle = query.trim().toLowerCase();
    return all.filter((c) => {
      if (!channelMatchesScope(c, scope)) return false;

      if (filter === "live" && !c.enabled) return false;
      if (filter === "favorites" && !c.favorite) return false;
      if (filter === "virtual" && c.kind !== "virtual") return false;
      if (filter === "iptv" && c.kind !== "iptv") return false;
      if (filter === "off" && c.enabled) return false;
      if (filter === "missing" && (!c.enabled || c.kind !== "iptv" || hasCoverage(c))) {
        return false;
      }

      if (!needle) return true;
      if (`${c.number} ${c.name} ${c.group ?? ""}`.toLowerCase().includes(needle)) return true;
      const gs = index.memberGroupsByChannel.get(c.id);
      return gs ? gs.some((g) => g.name.toLowerCase().includes(needle)) : false;
    });
  }, [all, scope, filter, query, index.memberGroupsByChannel, hasCoverage]);

  // Live status & app counts within the active scope + search.
  const statusCounts = useMemo(() => {
    let enabled = 0;
    let shown = 0;
    for (const c of scoped) {
      if (c.enabled) enabled++;
      if (
        selectedApp !== "all" &&
        channelVisibleInApp(c, selectedApp, index.memberGroupsByChannel.get(c.id))
      ) {
        shown++;
      }
    }
    return {
      all: scoped.length,
      enabled,
      disabled: scoped.length - enabled,
      shown,
      hidden: scoped.length - shown,
    };
  }, [scoped, selectedApp, index.memberGroupsByChannel]);

  const rows = useMemo(() => {
    const matched =
      statusFilter === "all"
        ? scoped
        : scoped.filter((c) => {
            if (statusFilter === "enabled") return c.enabled;
            if (statusFilter === "disabled") return !c.enabled;
            if (selectedApp === "all") return true;
            const vis = channelVisibleInApp(c, selectedApp, index.memberGroupsByChannel.get(c.id));
            return statusFilter === "shown" ? vis : !vis;
          });

    if (sort === "name") {
      return [...matched].sort(
        (a, b) => collator.compare(a.name, b.name) || collator.compare(a.number, b.number),
      );
    }
    if (sort === "id") {
      return [...matched].sort((a, b) => collator.compare(a.id, b.id));
    }
    if (sort === "source") {
      return [...matched].sort(
        (a, b) =>
          collator.compare(a.sourceId ?? "", b.sourceId ?? "") ||
          collator.compare(a.group ?? "", b.group ?? "") ||
          compareChannelNumber(a.number, b.number) ||
          collator.compare(a.name, b.name),
      );
    }
    const keyed = matched.map((c) => ({ c, k: parseChannelNumber(c.number) }));
    keyed.sort(
      (a, b) =>
        compareParsedChannelNumber(a.k, b.k) ||
        collator.compare(a.c.name, b.c.name) ||
        (a.c.id < b.c.id ? -1 : a.c.id > b.c.id ? 1 : 0),
    );
    return keyed.map((k) => k.c);
  }, [scoped, statusFilter, selectedApp, sort, index.memberGroupsByChannel]);

  const isFiltered =
    scope.kind !== "every" || query.trim() !== "" || filter !== "all" || statusFilter !== "all";
  const canDragReorder =
    Boolean(onRenumberChannels) && sort === "number" && !isFiltered && rows.length > 1 && !busy;
  const dragDisabledReason = !onRenumberChannels
    ? undefined
    : sort !== "number"
      ? t("Sort by Channel # to drag-reorder")
      : isFiltered
        ? t("Clear search and filters to drag-reorder")
        : undefined;

  const setDragState = useCallback((next: ChannelDragState | null) => {
    dragRef.current = next;
    setDrag(next);
  }, []);

  // Cancel any in-progress drag if filtering, sorting, or busy state changes.
  useEffect(() => {
    if (!canDragReorder && dragRef.current) {
      setDragState(null);
    }
  }, [canDragReorder, setDragState]);

  const activePlan = useMemo(() => {
    if (!drag?.activated) return null;
    return computeReorderPlan(rows, drag.channelId, drag.targetIndex);
  }, [drag, rows]);

  const previewById = useMemo(() => {
    if (!activePlan) return null;
    const map = new Map<string, ChannelNumberChange>();
    for (const ch of activePlan.changes) map.set(ch.id, ch);
    return map;
  }, [activePlan]);

  const draggedChannel = useMemo(
    () => (drag?.activated ? (rows.find((c) => c.id === drag.channelId) ?? null) : null),
    [drag, rows],
  );

  const focusHandle = useCallback((channelId: string) => {
    requestAnimationFrame(() => {
      const btn = listRef.current?.querySelector<HTMLButtonElement>(
        `[data-channel-drag-handle="${CSS.escape ? CSS.escape(channelId) : channelId}"]`,
      );
      btn?.focus();
    });
  }, []);

  const ensureSlotVisible = useCallback(
    (slotIndex: number) => {
      const el = listRef.current;
      if (!el) return;
      const top = slotIndex * ROW_HEIGHT;
      const bottom = top + ROW_HEIGHT;
      if (isCompactScroll) {
        const scroller = el.closest<HTMLElement>(".workspace-scroll-root");
        if (!scroller) return;
        const listOffset =
          el.getBoundingClientRect().top -
          scroller.getBoundingClientRect().top +
          scroller.scrollTop;
        const absTop = listOffset + top;
        const absBottom = listOffset + bottom;
        if (absTop < scroller.scrollTop) {
          scroller.scrollTop = Math.max(0, absTop - ROW_HEIGHT);
        } else if (absBottom > scroller.scrollTop + scroller.clientHeight) {
          scroller.scrollTop = absBottom - scroller.clientHeight + ROW_HEIGHT;
        }
        return;
      }
      if (top < el.scrollTop) {
        el.scrollTop = Math.max(0, top - ROW_HEIGHT);
        setScrollTop(el.scrollTop);
      } else if (bottom > el.scrollTop + el.clientHeight) {
        el.scrollTop = bottom - el.clientHeight + ROW_HEIGHT;
        setScrollTop(el.scrollTop);
      }
    },
    [isCompactScroll],
  );

  const commitPlan = useCallback(
    async (plan: ReorderPlan, restoreFocusId?: string): Promise<boolean> => {
      if (!onRenumberChannels) return false;
      const ok = await onRenumberChannels(plan);
      if (ok) {
        const msg =
          plan.shifted.length > 0
            ? tn(
                plan.shifted.length,
                "{name} moved to channel #{number}. {count} following channel shifted.",
                "{name} moved to channel #{number}. {count} following channels shifted.",
                { name: plan.channelName, number: plan.toNumber },
              )
            : t("{name} moved to channel #{number}.", {
                name: plan.channelName,
                number: plan.toNumber,
              });
        setAnnouncement(msg);
        if (restoreFocusId) focusHandle(restoreFocusId);
      }
      return ok;
    },
    [onRenumberChannels, focusHandle],
  );

  const updatePointerTarget = useCallback(
    (clientY: number) => {
      const cur = dragRef.current;
      const el = listRef.current;
      if (!cur || cur.mode !== "pointer" || !el) return;
      const rect = el.getBoundingClientRect();
      const contentY = clientY - rect.top + el.scrollTop;
      const rawSlot = Math.round(contentY / ROW_HEIGHT);
      const nextTarget = slotToTargetIndex(rawSlot, cur.fromIndex, rows.length);
      const movedEnough =
        cur.activated || Math.abs(clientY - (cur.startY ?? clientY)) >= DRAG_ACTIVATION_PX;
      if (
        !movedEnough &&
        nextTarget === cur.targetIndex &&
        Math.abs(clientY - (cur.clientY ?? clientY)) < 1
      ) {
        return;
      }
      const updated: ChannelDragState = {
        ...cur,
        activated: movedEnough,
        targetIndex: movedEnough ? nextTarget : cur.fromIndex,
        clientY,
        ghostLeft: rect.left + 8,
        ghostWidth: Math.max(240, Math.min(rect.width - 16, 560)),
      };
      setDragState(updated);
    },
    [rows.length, setDragState],
  );

  // Window-level pointer listeners & edge auto-scroll so virtualized scrolling
  // never drops a pointer or touch drag.
  const pointerDragActive = drag?.mode === "pointer";
  useEffect(() => {
    if (!pointerDragActive) return;

    let raf = 0;
    const tick = () => {
      const cur = dragRef.current;
      const el = listRef.current;
      if (!cur || cur.mode !== "pointer" || !el) return;
      if (cur.activated && cur.clientY !== undefined) {
        const rect = el.getBoundingClientRect();
        let delta = 0;
        if (cur.clientY < rect.top + AUTOSCROLL_EDGE_PX) {
          const ratio = Math.min(
            1,
            Math.max(0.15, (rect.top + AUTOSCROLL_EDGE_PX - cur.clientY) / AUTOSCROLL_EDGE_PX),
          );
          delta = -Math.round(ratio * 14);
        } else if (cur.clientY > rect.bottom - AUTOSCROLL_EDGE_PX) {
          const ratio = Math.min(
            1,
            Math.max(0.15, (cur.clientY - (rect.bottom - AUTOSCROLL_EDGE_PX)) / AUTOSCROLL_EDGE_PX),
          );
          delta = Math.round(ratio * 14);
        }
        if (delta !== 0) {
          const maxScroll = Math.max(0, el.scrollHeight - el.clientHeight);
          const nextScroll = Math.max(0, Math.min(maxScroll, el.scrollTop + delta));
          if (nextScroll !== el.scrollTop) {
            el.scrollTop = nextScroll;
            setScrollTop(nextScroll);
            updatePointerTarget(cur.clientY);
          }
        }
      }
      raf = requestAnimationFrame(tick);
    };
    raf = requestAnimationFrame(tick);

    const onMove = (e: PointerEvent) => {
      const cur = dragRef.current;
      if (!cur || cur.mode !== "pointer") return;
      if (cur.pointerId !== undefined && e.pointerId !== cur.pointerId) return;
      updatePointerTarget(e.clientY);
    };

    const finish = (commit: boolean) => {
      const cur = dragRef.current;
      if (!cur || cur.mode !== "pointer") return;
      setDragState(null);
      if (commit && cur.activated) {
        const plan = computeReorderPlan(rows, cur.channelId, cur.targetIndex);
        if (plan) void commitPlan(plan);
      } else if (!commit && cur.activated) {
        setAnnouncement(t("Reorder cancelled."));
      }
    };

    const onUp = (e: PointerEvent) => {
      const cur = dragRef.current;
      if (!cur || cur.mode !== "pointer") return;
      if (cur.pointerId !== undefined && e.pointerId !== cur.pointerId) return;
      finish(true);
    };
    const onCancel = () => finish(false);
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        finish(false);
      }
    };

    window.addEventListener("pointermove", onMove);
    window.addEventListener("pointerup", onUp);
    window.addEventListener("pointercancel", onCancel);
    window.addEventListener("keydown", onKeyDown);
    const prevSelect = document.body.style.userSelect;
    const prevCursor = document.body.style.cursor;
    document.body.style.userSelect = "none";
    document.body.style.cursor = "grabbing";
    return () => {
      cancelAnimationFrame(raf);
      document.body.style.userSelect = prevSelect;
      document.body.style.cursor = prevCursor;
      window.removeEventListener("pointermove", onMove);
      window.removeEventListener("pointerup", onUp);
      window.removeEventListener("pointercancel", onCancel);
      window.removeEventListener("keydown", onKeyDown);
    };
  }, [pointerDragActive, rows, setDragState, updatePointerTarget, commitPlan]);

  // Keyboard grab-mode listeners on window so navigating past virtualized rows
  // never drops focus or loses key events.
  const keyboardDragActive = drag?.mode === "keyboard";
  useEffect(() => {
    if (!keyboardDragActive) return;

    const onKeyDown = (e: KeyboardEvent) => {
      const cur = dragRef.current;
      if (!cur || cur.mode !== "keyboard") return;
      const moveTo = (nextIdx: number) => {
        const clamped = Math.max(0, Math.min(rows.length - 1, nextIdx));
        if (clamped === cur.targetIndex) return;
        const next: ChannelDragState = { ...cur, targetIndex: clamped };
        setDragState(next);
        ensureSlotVisible(targetIndexToSlot(clamped, cur.fromIndex));
        const preview = computeReorderPlan(rows, cur.channelId, clamped);
        if (preview) {
          setAnnouncement(
            preview.shifted.length > 0
              ? tn(
                  preview.shifted.length,
                  "Position {position}, channel #{number}; {count} following channel shifts.",
                  "Position {position}, channel #{number}; {count} following channels shift.",
                  {
                    position: formatNumber(clamped + 1),
                    number: preview.toNumber,
                  },
                )
              : t("Position {position}, channel #{number}.", {
                  position: formatNumber(clamped + 1),
                  number: preview.toNumber,
                }),
          );
        } else {
          setAnnouncement(
            t("Original position {position}.", { position: formatNumber(clamped + 1) }),
          );
        }
      };

      switch (e.key) {
        case "ArrowUp":
          e.preventDefault();
          moveTo(cur.targetIndex - 1);
          break;
        case "ArrowDown":
          e.preventDefault();
          moveTo(cur.targetIndex + 1);
          break;
        case "PageUp":
          e.preventDefault();
          moveTo(cur.targetIndex - 10);
          break;
        case "PageDown":
          e.preventDefault();
          moveTo(cur.targetIndex + 10);
          break;
        case "Home":
          e.preventDefault();
          moveTo(0);
          break;
        case "End":
          e.preventDefault();
          moveTo(rows.length - 1);
          break;
        case "Enter":
        case " ": {
          e.preventDefault();
          const plan = computeReorderPlan(rows, cur.channelId, cur.targetIndex);
          const id = cur.channelId;
          setDragState(null);
          if (plan) void commitPlan(plan, id);
          else focusHandle(id);
          break;
        }
        case "Escape":
          e.preventDefault();
          setDragState(null);
          setAnnouncement(t("Reorder cancelled."));
          focusHandle(cur.channelId);
          break;
      }
    };

    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [keyboardDragActive, rows, setDragState, ensureSlotVisible, commitPlan, focusHandle]);

  const handleStartPointerDrag = useCallback(
    (channelId: string, rowIndex: number, e: React.PointerEvent<HTMLButtonElement>) => {
      if (!canDragReorder) return;
      if (e.pointerType === "mouse" && e.button !== 0) return;
      const rect = listRef.current?.getBoundingClientRect();
      setDragState({
        mode: "pointer",
        channelId,
        fromIndex: rowIndex,
        targetIndex: rowIndex,
        activated: false,
        pointerId: e.pointerId,
        startY: e.clientY,
        clientY: e.clientY,
        ghostLeft: rect ? rect.left + 8 : 16,
        ghostWidth: rect ? Math.max(240, Math.min(rect.width - 16, 560)) : 480,
      });
    },
    [canDragReorder, setDragState],
  );

  const handleHandleKeyDown = useCallback(
    (channel: ChannelSummary, rowIndex: number, e: React.KeyboardEvent<HTMLButtonElement>) => {
      if (!canDragReorder) return;
      if (dragRef.current?.mode === "keyboard") return;
      if (e.altKey && (e.key === "ArrowUp" || e.key === "ArrowDown")) {
        e.preventDefault();
        e.stopPropagation();
        const delta = e.key === "ArrowUp" ? -1 : 1;
        const plan = computeReorderPlan(rows, channel.id, rowIndex + delta);
        if (plan) void commitPlan(plan, channel.id);
        return;
      }
      if (e.key === " " || e.key === "Enter") {
        e.preventDefault();
        e.stopPropagation();
        setDragState({
          mode: "keyboard",
          channelId: channel.id,
          fromIndex: rowIndex,
          targetIndex: rowIndex,
          activated: true,
        });
        setAnnouncement(
          t(
            "Picked up {name}, channel #{number}. Use Up and Down arrows to choose a position, Enter to apply, or Escape to cancel.",
            { name: channel.name, number: channel.number },
          ),
        );
      }
    },
    [canDragReorder, rows, commitPlan, setDragState],
  );

  const handleRowKeyDown = useCallback(
    (channel: ChannelSummary, rowIndex: number, e: React.KeyboardEvent<HTMLDivElement>) => {
      if (!canDragReorder || dragRef.current) return;
      if (e.altKey && (e.key === "ArrowUp" || e.key === "ArrowDown")) {
        e.preventDefault();
        const delta = e.key === "ArrowUp" ? -1 : 1;
        const plan = computeReorderPlan(rows, channel.id, rowIndex + delta);
        if (plan) void commitPlan(plan, channel.id);
      }
    },
    [canDragReorder, rows, commitPlan],
  );

  const selectable = useMemo(() => new Set(rows.map((c) => c.id)), [rows]);

  useEffect(() => {
    setCheckedIds((old) => {
      const next = new Set([...old].filter((id) => selectable.has(id)));
      return next.size === old.size ? old : next;
    });
  }, [selectable]);

  const checked = useMemo(
    () => new Set([...checkedIds].filter((id) => selectable.has(id))),
    [checkedIds, selectable],
  );

  useEffect(() => {
    const el = listRef.current;
    if (el) {
      if (isCompactScroll) {
        const scroller = el.closest<HTMLElement>(".workspace-scroll-root");
        if (scroller) scroller.scrollTop = 0;
      } else {
        el.scrollTop = 0;
      }
    }
    setScrollTop(0);
  }, [scope, filter, statusFilter, query, sort, isCompactScroll]);

  useEffect(() => {
    const el = listRef.current;
    if (!el) return;
    if (isCompactScroll) {
      const scroller = el.closest<HTMLElement>(".workspace-scroll-root");
      if (scroller) {
        const sync = () => {
          const listRect = el.getBoundingClientRect();
          const scrollerRect = scroller.getBoundingClientRect();
          setScrollTop(Math.max(0, scrollerRect.top - listRect.top));
          if (scroller.clientHeight > 0) setViewportHeight(scroller.clientHeight);
        };
        sync();
        scroller.addEventListener("scroll", sync, { passive: true });
        let ro: ResizeObserver | undefined;
        if (typeof ResizeObserver !== "undefined") {
          ro = new ResizeObserver(sync);
          ro.observe(scroller);
        }
        return () => {
          scroller.removeEventListener("scroll", sync);
          ro?.disconnect();
        };
      }
    }
    const measure = () => {
      if (el.clientHeight > 0) setViewportHeight(el.clientHeight);
    };
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    return () => ro.disconnect();
  }, [isCompactScroll]);

  const providerGroups = useMemo(
    () => [...new Set(all.map((c) => c.group).filter((g): g is string => Boolean(g)))].sort(),
    [all],
  );

  const selectedAppsState = useMemo(
    () =>
      appStates(
        rows
          .filter((c) => checked.has(c.id))
          .map((c) =>
            LIVE_APPS.filter(
              (app) => !channelVisibleInApp(c, app, index.memberGroupsByChannel.get(c.id)),
            ),
          ),
      ),
    [rows, checked, index.memberGroupsByChannel],
  );

  const clearSelection = useCallback(() => {
    if (busy) return;
    setCheckedIds(new Set());
    selectionAnchor.current = null;
  }, [busy]);

  const selectAllMatches = useCallback(() => {
    if (busy) return;
    setCheckedIds(new Set(rows.map((c) => c.id)));
  }, [busy, rows]);

  const toggleRowChecked = useCallback(
    (id: string, range = false) => {
      if (busy) return;
      const anchor = selectionAnchor.current;
      selectionAnchor.current = id;
      setCheckedIds((old) => {
        const next = new Set(old);
        const include = !old.has(id);
        const first = range && anchor ? rows.findIndex((c) => c.id === anchor) : -1;
        const last = rows.findIndex((c) => c.id === id);
        const ids =
          first >= 0 && last >= 0
            ? rows.slice(Math.min(first, last), Math.max(first, last) + 1).map((c) => c.id)
            : [id];
        for (const key of ids) {
          if (include) next.add(key);
          else next.delete(key);
        }
        return next;
      });
    },
    [busy, rows],
  );

  const toggleSingleChannelApp = useCallback(
    (channelId: string, show: boolean) => {
      if (selectedApp === "all" || busy) return;
      void onSetChannelsApp({ app: selectedApp, show, channels: [channelId] });
    },
    [selectedApp, busy, onSetChannelsApp],
  );

  const handleBulkApply = useCallback(
    async (patch: ChannelPatch) => {
      if (!checked.size) return false;
      const ok = await onUpdateChannels([...checked], patch);
      if (ok) {
        setCheckedIds(new Set());
        selectionAnchor.current = null;
      }
      return ok;
    },
    [checked, onUpdateChannels],
  );

  const handleBulkSetApp = useCallback(
    async (app: LiveApp, show: boolean) => {
      if (!checked.size) return false;
      const ok = await onSetChannelsApp({ app, show, channels: [...checked] });
      if (ok) {
        setCheckedIds(new Set());
        selectionAnchor.current = null;
      }
      return ok;
    },
    [checked, onSetChannelsApp],
  );

  const handleAddToOwnerGroup = useCallback(
    async (target: { id?: string; name: string }) => {
      if (!checked.size) return false;
      const trimmed = target.name.trim();
      if (!trimmed) return false;
      const existing = target.id
        ? ownerGroups.find((g) => g.id === target.id)
        : ownerGroups.find((g) => g.name.toLowerCase() === trimmed.toLowerCase());

      let nextGroups: OwnerGroup[];
      if (existing) {
        const currentIds = new Set<string>(existing.channels ?? []);
        if (existing.all) {
          for (const c of all) currentIds.add(c.id);
        } else {
          const pkeys = new Set((existing.groups ?? []).map((g) => `${g.sourceId}\u0000${g.name}`));
          for (const c of all) {
            if (c.kind !== "virtual" && pkeys.has(`${c.sourceId ?? ""}\u0000${c.group ?? ""}`)) {
              currentIds.add(c.id);
            }
          }
        }
        for (const id of checked) currentIds.add(id);
        const updated = compressOwnerGroupMembers(existing, currentIds, all);
        nextGroups = ownerGroups.map((g) => (g.id === existing.id ? updated : g));
      } else {
        const base: OwnerGroup = { id: uuid(), name: trimmed, groups: [], channels: [] };
        const created = compressOwnerGroupMembers(base, checked, all);
        nextGroups = [...ownerGroups, created];
      }

      const ok = await onSaveOwnerGroups(nextGroups);
      if (ok) {
        setCheckedIds(new Set());
        selectionAnchor.current = null;
      }
      return ok;
    },
    [checked, ownerGroups, all, onSaveOwnerGroups],
  );

  const handleDeleteGroup = async (group: OwnerGroup) => {
    const ok = await confirmDialog({
      title: t("Delete {name}?", { name: group.name }),
      message: t("Channels stay in your lineup; only this group is removed."),
      confirmLabel: t("Delete"),
      tone: "danger",
    });
    if (!ok) return;
    setGroupBusy(true);
    try {
      await onSaveOwnerGroups(ownerGroups.filter((g) => g.id !== group.id));
    } finally {
      setGroupBusy(false);
    }
  };

  const moveOwnerGroup = (from: number, to: number) => {
    if (groupBusy || from === to || from < 0 || to < 0 || to >= ownerGroups.length) return;
    const next = [...ownerGroups];
    const [picked] = next.splice(from, 1);
    if (!picked) return;
    next.splice(to, 0, picked);
    void onSaveOwnerGroups(next);
  };

  const activeOwnerGroup = useMemo(
    () =>
      scope.kind === "ownerGroup" ? (ownerGroups.find((x) => x.id === scope.id) ?? null) : null,
    [scope, ownerGroups],
  );

  const scopeTitle = useMemo(() => {
    switch (scope.kind) {
      case "every":
        return t("Every channel");
      case "virtual":
        return t("Virtual channels");
      case "ownerGroup": {
        const g = ownerGroups.find((x) => x.id === scope.id);
        return g ? `${g.name} · ${t("your group")}` : t("Every channel");
      }
      case "source":
        return sourceNameById.get(scope.sourceId) || scope.sourceId || "IPTV";
      case "named":
        if (scope.filter === "provider") return t("Provider groups");
        if (scope.filter === "yours") return t("Your groups");
        return scope.filter.slice(5);
      case "providerGroup": {
        const sname = sourceNameById.get(scope.sourceId) || scope.sourceId || "IPTV";
        return `${sname} › ${scope.group || t("Ungrouped")}`;
      }
    }
  }, [scope, ownerGroups, sourceNameById, locale]);

  const totalChannels = all.length;
  const rowHeight = isPhone ? 96 : ROW_HEIGHT;
  const variablePhoneRows = isPhone && rows.length <= 250 && !drag?.activated;
  const startRow = variablePhoneRows ? 0 : Math.max(0, Math.floor(scrollTop / rowHeight) - 8);
  const endRow = variablePhoneRows
    ? rows.length
    : Math.min(rows.length, Math.ceil((scrollTop + viewportHeight) / rowHeight) + 12);
  const visibleRows = rows.slice(startRow, endRow);

  const renderCount = (stat: ScopeCount) =>
    selectedApp === "all"
      ? formatNumber(stat.total)
      : `${formatNumber(stat.shown)} / ${formatNumber(stat.total)}`;

  const renderScopeCheckbox = (
    label: string,
    stat: ScopeCount,
    onToggle: (show: boolean) => void,
  ) => {
    if (selectedApp === "all") return null;
    const allOn = stat.total > 0 && stat.shown === stat.total;
    const mixed = stat.shown > 0 && stat.shown < stat.total;
    return (
      <span
        className="flex shrink-0 items-center"
        onClick={(e) => e.stopPropagation()}
        onKeyDown={(e) => e.stopPropagation()}
      >
        <Checkbox
          checked={allOn}
          aria-checked={mixed ? "mixed" : allOn}
          aria-label={t("Show {group} in {app}", {
            group: label,
            app: liveAppChipLabel(selectedApp),
          })}
          disabled={busy || stat.total === 0}
          ref={(el) => {
            if (el) el.indeterminate = mixed;
          }}
          onChange={() => onToggle(!allOn)}
        />
      </span>
    );
  };

  const statusOptions = useMemo(() => {
    const countBadge = (n: number) => (
      <span className="tabular-nums text-[11px] opacity-70">{formatNumber(n)}</span>
    );
    const base: { value: ChannelStatusFilter; label: React.ReactNode }[] = [
      {
        value: "all",
        label: (
          <>
            <span>{t("All")}</span>
            {countBadge(statusCounts.all)}
          </>
        ),
      },
      {
        value: "enabled",
        label: (
          <>
            <span>{t("Enabled")}</span>
            {countBadge(statusCounts.enabled)}
          </>
        ),
      },
      {
        value: "disabled",
        label: (
          <>
            <span>{t("Disabled")}</span>
            {countBadge(statusCounts.disabled)}
          </>
        ),
      },
    ];
    if (selectedApp !== "all") {
      const appName = liveAppChipLabel(selectedApp);
      base.push(
        {
          value: "shown",
          label: (
            <>
              <span>{t("Shown in {app}", { app: appName })}</span>
              {countBadge(statusCounts.shown)}
            </>
          ),
        },
        {
          value: "hidden",
          label: (
            <>
              <span>{t("Hidden from {app}", { app: appName })}</span>
              {countBadge(statusCounts.hidden)}
            </>
          ),
        },
      );
    }
    return base;
  }, [selectedApp, statusCounts, locale]);

  const activeSourceEntries = useMemo(
    () =>
      [...index.sourceMap.entries()]
        .filter(([, entry]) => entry.counts.total > 0)
        .sort(([a], [b]) => {
          const ia = sources.findIndex((s) => s.id === a);
          const ib = sources.findIndex((s) => s.id === b);
          return (ia < 0 ? 9999 : ia) - (ib < 0 ? 9999 : ib);
        }),
    [index.sourceMap, sources],
  );

  const renderGroupsTree = (onPickScope?: () => void) => (
    <>
      {/* Every channel */}
      <button
        type="button"
        onClick={() => {
          setScope({ kind: "every" });
          clearSelection();
          onPickScope?.();
        }}
        className={cn(
          "flex w-full items-center gap-2 rounded-lg px-2 py-1.5 text-left transition-colors",
          scope.kind === "every"
            ? "bg-primary-subtle font-medium text-primary"
            : "text-fg hover:bg-surface-hover",
        )}
      >
        <span className="truncate">{t("Every channel")}</span>
        <span className="ml-auto shrink-0 text-xs tabular-nums text-fg-muted">
          {selectedApp === "all"
            ? formatNumber(totalChannels)
            : `${formatNumber(index.appTotals[selectedApp])} / ${formatNumber(totalChannels)}`}
        </span>
      </button>

      {/* Your groups */}
      <div className="mt-3 mb-1 flex items-center justify-between px-2">
        <span className="text-[11px] font-semibold uppercase tracking-wider text-fg-subtle">
          {t("Your groups")}
        </span>
        <Popover
          open={groupMenuOpen}
          onOpenChange={setGroupMenuOpen}
          align="end"
          className="w-max max-w-[calc(100vw-1rem)] p-1"
          trigger={
            <button
              ref={groupMenuTrigger}
              type="button"
              disabled={groupBusy}
              aria-haspopup="dialog"
              aria-expanded={groupMenuOpen}
              onClick={() => setGroupMenuOpen(!groupMenuOpen)}
              className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-xs font-medium text-primary transition-colors hover:bg-primary-subtle disabled:opacity-50"
            >
              <Plus size={12} aria-hidden />
              {t("New")} <ChevronDown size={12} aria-hidden />
              {newTabCount > 0 ? (
                <Badge variant="secondary" className="bg-primary-subtle px-1 text-primary">
                  {formatNumber(newTabCount)}
                </Badge>
              ) : null}
            </button>
          }
        >
          <div
            onKeyDown={(event) => {
              if (event.key === "Escape") {
                event.stopPropagation();
                setGroupMenuOpen(false);
                groupMenuTrigger.current?.focus();
              }
            }}
          >
            {[
              { label: t("New group"), action: () => setGroupDrawer({ open: true, group: null }) },
              {
                label: t("Import provider groups…"),
                action: openGuideTabs,
                disabled: !onAddGuideTabs || guideTabSources.length === 0,
                count: newTabCount,
              },
              {
                label: t("Manage groups…"),
                action: () => setManageGroups(true),
                disabled: !onUpdateOwnerGroups || ownerGroups.length === 0,
              },
            ].map(({ label, action, disabled, count }, index) => (
              <button
                key={label}
                autoFocus={index === 0}
                type="button"
                disabled={disabled}
                onClick={() => {
                  setGroupMenuOpen(false);
                  setGroupsOpen(false);
                  action();
                }}
                className="flex w-full items-center justify-between gap-3 rounded-md px-2.5 py-1.5 text-start text-sm text-fg hover:bg-surface-hover focus-visible:bg-surface-hover disabled:opacity-50"
              >
                {label} {count ? <Badge variant="secondary">{formatNumber(count)}</Badge> : null}
              </button>
            ))}
          </div>
        </Popover>
      </div>

      {ownerGroups.length === 0 ? (
        <p className="px-2 py-1 text-xs text-fg-subtle">
          {t("Create groups for Sports, News or Kids across sources.")}
        </p>
      ) : null}

      <div className="space-y-0.5">
        {ownerGroups.map((g, idx) => {
          const stat = index.ownerGroupCounts.get(g.id) ?? { total: 0, shown: 0 };
          const active = sameScope(scope, { kind: "ownerGroup", id: g.id });
          return (
            <div
              key={g.id}
              draggable={!groupBusy}
              onDragStart={() => {
                dragIndex.current = idx;
              }}
              onDragOver={(e) => e.preventDefault()}
              onDrop={(e) => {
                e.preventDefault();
                if (dragIndex.current !== null) moveOwnerGroup(dragIndex.current, idx);
                dragIndex.current = null;
              }}
              className={cn(
                "group flex items-center gap-1.5 rounded-lg px-1.5 py-1.5 transition-colors",
                active ? "bg-primary-subtle text-primary" : "text-fg hover:bg-surface-hover",
              )}
            >
              <GripVertical size={13} className="shrink-0 cursor-grab text-fg-subtle" aria-hidden />
              {renderScopeCheckbox(g.name, stat, (show) => {
                if (selectedApp !== "all") {
                  void onSetChannelsApp({ app: selectedApp, show, ownerGroup: g.id });
                }
              })}
              <button
                type="button"
                onClick={() => {
                  setScope({ kind: "ownerGroup", id: g.id });
                  clearSelection();
                  onPickScope?.();
                }}
                className={cn("min-w-0 flex-1 truncate text-left", active && "font-medium")}
              >
                {g.name}
              </button>
              <span className="hidden shrink-0 items-center gap-0.5 group-hover:flex group-focus-within:flex">
                <button
                  type="button"
                  aria-label={t("Edit {name}", { name: g.name })}
                  onClick={() => {
                    setGroupsOpen(false);
                    setGroupDrawer({ open: true, group: g });
                  }}
                  className="rounded p-0.5 text-fg-subtle hover:bg-surface hover:text-fg"
                >
                  <Pencil size={12} />
                </button>
                <button
                  type="button"
                  aria-label={t("Delete {name}", { name: g.name })}
                  onClick={() => void handleDeleteGroup(g)}
                  className="rounded p-0.5 text-fg-subtle hover:bg-surface hover:text-danger"
                >
                  <Trash2 size={12} />
                </button>
              </span>
              <span className="shrink-0 text-xs tabular-nums text-fg-muted">
                {renderCount(stat)}
              </span>
            </div>
          );
        })}
      </div>

      {/* Virtual channels */}
      {index.virtualCounts.total > 0 ? (
        <>
          <div className="mt-3 mb-1 px-2 text-[11px] font-semibold uppercase tracking-wider text-fg-subtle">
            {t("Your channels")}
          </div>
          <div
            className={cn(
              "flex items-center gap-2 rounded-lg px-2 py-1.5 transition-colors",
              scope.kind === "virtual"
                ? "bg-primary-subtle text-primary"
                : "text-fg hover:bg-surface-hover",
            )}
          >
            {renderScopeCheckbox(t("Virtual channels"), index.virtualCounts, (show) => {
              if (selectedApp !== "all") {
                void onSetChannelsApp({ app: selectedApp, show, source: "virtual" });
              }
            })}
            <button
              type="button"
              onClick={() => {
                setScope({ kind: "virtual" });
                clearSelection();
                onPickScope?.();
              }}
              className={cn(
                "min-w-0 flex-1 truncate text-left",
                scope.kind === "virtual" && "font-medium",
              )}
            >
              {t("Virtual channels")}
            </button>
            <span className="shrink-0 text-xs tabular-nums text-fg-muted">
              {renderCount(index.virtualCounts)}
            </span>
          </div>
        </>
      ) : null}

      {/* Channel sources & provider groups */}
      {activeSourceEntries.length > 0 ? (
        <>
          <div className="mt-3 mb-1 px-2 text-[11px] font-semibold uppercase tracking-wider text-fg-subtle">
            {t("Providers")}
          </div>
          <div className="space-y-1.5">
            {activeSourceEntries.map(([sid, entry]) => {
              const sname = sourceNameById.get(sid) || sid || "IPTV";
              const sourceActive = sameScope(scope, { kind: "source", sourceId: sid });
              const canDragSource = Boolean(
                onReorderSources && sid && activeSourceEntries.length > 1,
              );
              return (
                <div key={sid || "__default__"} className="space-y-0.5">
                  <div
                    draggable={canDragSource || undefined}
                    aria-label={canDragSource ? t("Provider {name}", { name: sname }) : undefined}
                    onDragStart={
                      canDragSource
                        ? () => {
                            sourceDragId.current = sid;
                          }
                        : undefined
                    }
                    onDragOver={canDragSource ? (e) => e.preventDefault() : undefined}
                    onDrop={
                      canDragSource
                        ? (e) => {
                            e.preventDefault();
                            const fromId = sourceDragId.current;
                            sourceDragId.current = null;
                            if (!fromId || fromId === sid || !onReorderSources) return;
                            const orderedIds = sources.map((s) => s.id);
                            const fromIdx = orderedIds.indexOf(fromId);
                            const toIdx = orderedIds.indexOf(sid);
                            if (fromIdx < 0 || toIdx < 0) return;
                            const [picked] = orderedIds.splice(fromIdx, 1);
                            if (!picked) return;
                            orderedIds.splice(toIdx, 0, picked);
                            void onReorderSources(orderedIds);
                          }
                        : undefined
                    }
                    className={cn(
                      "flex items-center gap-2 rounded-lg px-2 py-1.5 transition-colors",
                      sourceActive
                        ? "bg-primary-subtle text-primary"
                        : "text-fg hover:bg-surface-hover",
                    )}
                  >
                    {canDragSource ? (
                      <GripVertical
                        size={13}
                        className="shrink-0 cursor-grab text-fg-subtle"
                        aria-hidden
                      />
                    ) : null}
                    {renderScopeCheckbox(sname, entry.counts, (show) => {
                      if (selectedApp !== "all") {
                        void onSetChannelsApp({ app: selectedApp, show, source: sid });
                      }
                    })}
                    <button
                      type="button"
                      onClick={() => {
                        setScope({ kind: "source", sourceId: sid });
                        clearSelection();
                        onPickScope?.();
                      }}
                      className="min-w-0 flex-1 truncate text-left font-semibold"
                    >
                      {sname}
                    </button>
                    <span className="shrink-0 text-xs tabular-nums text-fg-muted">
                      {renderCount(entry.counts)}
                    </span>
                  </div>
                  {sources.find((source) => source.id === sid)?.autoAddGuideTabs ? (
                    <p className="pl-6 text-xs text-fg-muted">
                      {t("Automatically adds new guide tabs")}
                    </p>
                  ) : null}
                  {[...entry.groups.entries()].map(([gname, gstat]) => {
                    const label = gname || t("Ungrouped");
                    const groupActive = sameScope(scope, {
                      kind: "providerGroup",
                      sourceId: sid,
                      group: gname,
                    });
                    return (
                      <div
                        key={`${sid}\u0000${gname}`}
                        className={cn(
                          "flex items-center gap-2 rounded-lg py-1.5 pr-2 pl-6 transition-colors",
                          groupActive
                            ? "bg-primary-subtle text-primary"
                            : "text-fg hover:bg-surface-hover",
                        )}
                      >
                        {renderScopeCheckbox(label, gstat, (show) => {
                          if (selectedApp !== "all") {
                            void onSetChannelsApp({
                              app: selectedApp,
                              show,
                              source: sid,
                              group: gname,
                            });
                          }
                        })}
                        <button
                          type="button"
                          onClick={() => {
                            setScope({ kind: "providerGroup", sourceId: sid, group: gname });
                            clearSelection();
                            onPickScope?.();
                          }}
                          className={cn(
                            "min-w-0 flex-1 truncate text-left",
                            groupActive && "font-medium",
                          )}
                        >
                          {label}
                        </button>
                        <span className="shrink-0 text-xs tabular-nums text-fg-muted">
                          {renderCount(gstat)}
                        </span>
                      </div>
                    );
                  })}
                </div>
              );
            })}
          </div>
        </>
      ) : null}
    </>
  );

  return (
    <div
      className={cn("flex min-h-0 flex-1 flex-col bg-bg", !isCompactScroll && "overflow-hidden")}
    >
      <div
        role="toolbar"
        aria-label={t("Channels")}
        className="flex shrink-0 flex-wrap items-center gap-2 border-b border-border bg-surface px-3 py-2 sm:px-4 lg:flex-nowrap"
      >
        <Checkbox
          aria-label={t("Select all matches")}
          checked={rows.length > 0 && checked.size === rows.length}
          disabled={busy || rows.length === 0}
          ref={(el) => {
            if (el) el.indeterminate = checked.size > 0 && checked.size < rows.length;
          }}
          onChange={() => {
            if (checked.size === rows.length) clearSelection();
            else selectAllMatches();
          }}
        />
        {compactGroups ? (
          <button
            type="button"
            aria-label={t("Channel groups")}
            aria-expanded={groupsOpen}
            onClick={() => setGroupsOpen(true)}
            className="inline-flex h-8 max-w-[13rem] items-center gap-1.5 rounded-lg border border-border bg-bg px-2.5 text-sm font-semibold text-fg transition-colors hover:bg-surface-hover max-md:max-w-[9.5rem]"
          >
            <span className="min-w-0 truncate">{scopeTitle}</span>
            <ChevronDown size={14} className="shrink-0 text-fg-subtle" aria-hidden />
          </button>
        ) : (
          <h2
            className="min-w-0 max-w-44 truncate text-sm font-semibold text-fg"
            title={scopeTitle}
          >
            {scopeTitle}
          </h2>
        )}
        <span className="shrink-0 text-xs tabular-nums text-fg-muted">
          {tn(rows.length, "{count} channel", "{count} channels")}
          {statusCounts.disabled > 0 ? (
            <>
              {" · "}
              {tn(statusCounts.disabled, "{count} disabled", "{count} disabled")}
            </>
          ) : null}
        </span>
        <div className="ms-auto flex shrink-0 flex-wrap items-center gap-1.5">
          <Popover
            open={filtersOpen}
            onOpenChange={(open) => {
              setFiltersOpen(open);
              if (!open) filtersTrigger.current?.focus();
            }}
            align={filterPanel.align}
            className="w-max min-w-0 p-3"
            trigger={
              <Button
                ref={filtersTrigger}
                type="button"
                size="sm"
                variant="outline"
                aria-haspopup="dialog"
                aria-expanded={filtersOpen}
                className={cn(
                  (filtersOpen ||
                    selectedApp !== "all" ||
                    statusFilter !== "all" ||
                    filter !== "all") &&
                    "border-primary/40 bg-primary-subtle",
                )}
                onClick={(event) => {
                  const { left, right } = event.currentTarget.getBoundingClientRect();
                  const before = right - 8;
                  const after = window.innerWidth - left - 8;
                  setFilterPanel({
                    align: after >= 288 || after >= before ? "start" : "end",
                    width: Math.min(288, Math.max(before, after)),
                  });
                  setFiltersOpen(!filtersOpen);
                }}
              >
                <SlidersHorizontal size={14} aria-hidden />
                {t("Filter")}
                <ChevronDown size={13} className="text-fg-subtle" aria-hidden />
              </Button>
            }
          >
            <div
              ref={focusFirstFilter}
              className="space-y-3"
              style={{ width: filterPanel.width - 24 }}
            >
              <div className="space-y-1">
                <div className="text-xs font-medium text-fg-muted">{t("Showing for")}</div>
                <ToolbarPicker
                  ariaLabel={t("Showing for")}
                  value={selectedApp}
                  onChange={(next) => {
                    setSelectedApp(next);
                    clearSelection();
                  }}
                  options={[
                    { value: "all", label: t("All apps"), meta: formatNumber(totalChannels) },
                    ...LIVE_APPS.map((app) => ({
                      value: app,
                      label: liveAppChipLabel(app),
                      meta: `${formatNumber(index.appTotals[app])} / ${formatNumber(totalChannels)}`,
                      hint: liveAppNote(app),
                    })),
                  ]}
                  searchable={false}
                />
              </div>
              <div className="space-y-1">
                <div className="text-xs font-medium text-fg-muted">{t("Status")}</div>
                <Segmented
                  ariaLabel={t("Status")}
                  size="sm"
                  value={statusFilter}
                  onChange={(next) => {
                    setStatusFilter(next);
                    clearSelection();
                  }}
                  options={statusOptions}
                />
              </div>
              <div className="space-y-1">
                <div className="text-xs font-medium text-fg-muted">{t("Show")}</div>
                <ToolbarPicker
                  ariaLabel={t("Show")}
                  value={filter}
                  onChange={onFilterChange}
                  options={CHANNEL_FILTERS.map((f) => ({
                    ...f,
                    hint:
                      f.value === "missing" && missingCount !== null
                        ? tn(missingCount, "{count} channel", "{count} channels")
                        : undefined,
                  }))}
                  menuClassName="w-48"
                />
              </div>
              {isPhone ? (
                <div className="space-y-1">
                  <div className="text-xs font-medium text-fg-muted">{t("Sort channels")}</div>
                  <ToolbarPicker
                    ariaLabel={t("Sort channels")}
                    value={sort}
                    onChange={onSortChange}
                    options={[
                      { value: "number", label: t("Channel #") },
                      { value: "name", label: t("Channel Name") },
                      { value: "id", label: t("Channel ID") },
                      { value: "source", label: t("Source") },
                    ]}
                    menuClassName="w-40"
                  />
                </div>
              ) : null}
            </div>
          </Popover>
          {!isPhone ? (
            <ToolbarPicker
              ariaLabel={t("Sort channels")}
              value={sort}
              onChange={onSortChange}
              options={[
                { value: "number", label: t("Channel #") },
                { value: "name", label: t("Channel Name") },
                { value: "id", label: t("Channel ID") },
                { value: "source", label: t("Source") },
              ]}
              menuClassName="w-40"
            />
          ) : null}
        </div>
        <div className="flex min-w-0 basis-full items-center gap-2 md:contents">
          {toolbarActions}
          {activeOwnerGroup ? (
            <ActionMenu
              variant="outline"
              className="size-8 shrink-0"
              scrollable
              items={[
                ...(onOpenSettings
                  ? [
                      {
                        key: "settings",
                        label: t("Settings"),
                        icon: Settings,
                        onSelect: onOpenSettings,
                      },
                    ]
                  : []),
                {
                  key: "edit-group",
                  label: t("Edit group"),
                  icon: Pencil,
                  onSelect: () => setGroupDrawer({ open: true, group: activeOwnerGroup }),
                },
              ]}
            />
          ) : onOpenSettings ? (
            <Tooltip
              content={t("Settings")}
              className="top-full right-0 bottom-auto left-auto mt-2 mb-0 translate-x-0"
            >
              <Button
                variant="outline"
                size="icon"
                className="size-8 shrink-0"
                aria-label={t("Settings")}
                aria-haspopup="dialog"
                onClick={onOpenSettings}
              >
                <Settings size={16} aria-hidden />
              </Button>
            </Tooltip>
          ) : null}
        </div>
      </div>

      {/* Main workspace split: Left group tree + Right virtualised channel list */}
      <div
        className={cn(
          "flex min-h-0 flex-1 flex-col lg:grid lg:grid-cols-[272px_minmax(0,1fr)]",
          !isCompactScroll && "overflow-hidden",
        )}
      >
        {/* Left group tree (desktop) */}
        {compactGroups ? null : (
          <nav
            aria-label={t("Channel groups")}
            className="app-scroll flex min-h-0 shrink-0 flex-col overflow-y-auto border-r border-border bg-surface p-2.5 text-sm"
          >
            {renderGroupsTree()}
          </nav>
        )}

        {/* Right virtualised channel list */}
        <section
          aria-label={t("Channels")}
          className={cn(
            "flex min-h-0 min-w-0 flex-1 flex-col bg-bg",
            !isCompactScroll && "overflow-hidden",
          )}
        >
          {/* Live drag / keyboard reorder preview banner */}
          {drag?.activated && draggedChannel ? (
            <div
              role="status"
              data-testid="channel-reorder-preview"
              className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-primary/30 bg-primary-subtle/75 px-3 py-2 text-xs"
            >
              <div className="flex min-w-0 flex-wrap items-center gap-2">
                <span className="font-semibold text-fg">{draggedChannel.name}</span>
                {activePlan ? (
                  <>
                    <span className="inline-flex items-center gap-1 rounded-md border border-primary/30 bg-surface px-1.5 py-0.5 font-mono tabular-nums">
                      <span className="text-fg-subtle line-through">{activePlan.fromNumber}</span>
                      <ArrowRight size={11} className="text-primary" aria-hidden />
                      <span className="font-semibold text-primary">{activePlan.toNumber}</span>
                    </span>
                    {activePlan.shifted.length > 0 ? (
                      <span className="text-fg-muted">
                        {(() => {
                          const first = activePlan.shifted[0];
                          const last = activePlan.shifted[activePlan.shifted.length - 1];
                          const range =
                            first && last && first !== last
                              ? `#${first.fromNumber}–#${last.fromNumber} → #${first.toNumber}–#${last.toNumber}`
                              : first
                                ? `#${first.fromNumber} → #${first.toNumber}`
                                : "";
                          return tn(
                            activePlan.shifted.length,
                            "{count} following channel shifts ({range})",
                            "{count} following channels shift ({range})",
                            { range },
                          );
                        })()}
                      </span>
                    ) : (
                      <span className="text-fg-muted">
                        {t("Fits in the gap — no other channels shift")}
                      </span>
                    )}
                  </>
                ) : (
                  <span className="text-fg-muted">
                    {t("Drag up or down to choose a new position")}
                  </span>
                )}
              </div>
              <span className="shrink-0 text-[11px] text-fg-muted">
                {drag.mode === "keyboard"
                  ? t("↑/↓ move · Enter apply · Esc cancel")
                  : t("Release to apply · Esc to cancel")}
              </span>
            </div>
          ) : null}

          {/* Virtualised rows */}
          <div
            ref={listRef}
            onScroll={isCompactScroll ? undefined : (e) => setScrollTop(e.currentTarget.scrollTop)}
            className={cn("app-scroll min-h-0 flex-1", !isCompactScroll && "overflow-y-auto")}
          >
            {channels === null ? (
              <div className="flex h-48 items-center justify-center p-6">
                <p className="text-xs text-fg-muted">{t("Loading channels…")}</p>
              </div>
            ) : rows.length === 0 ? (
              <div className="flex h-56 flex-col items-center justify-center gap-2 p-6 text-center">
                <Tv size={24} className="text-fg-subtle" aria-hidden />
                <p className="text-xs text-fg-muted">{t("No channels match.")}</p>
              </div>
            ) : (
              <div
                style={
                  variablePhoneRows
                    ? undefined
                    : { height: rows.length * rowHeight, position: "relative" }
                }
              >
                <div
                  style={
                    variablePhoneRows
                      ? undefined
                      : {
                          position: "absolute",
                          top: startRow * rowHeight,
                          left: 0,
                          right: 0,
                        }
                  }
                >
                  {visibleRows.map((c, offsetIdx) => {
                    const rowIndex = startRow + offsetIdx;
                    const memberGroups = index.memberGroupsByChannel.get(c.id);
                    const isDraggingSource = Boolean(drag?.activated && drag.channelId === c.id);
                    return (
                      <ChannelListRow
                        key={c.id}
                        channel={c}
                        rowIndex={rowIndex}
                        rowHeight={variablePhoneRows ? undefined : rowHeight}
                        memberGroups={memberGroups}
                        selectedApp={selectedApp}
                        checked={checked.has(c.id)}
                        active={selectedChannelId === c.id}
                        covered={hasCoverage(c)}
                        busy={busy}
                        showReorderControls={Boolean(onRenumberChannels) && fullLineup.length > 1}
                        canDragReorder={canDragReorder}
                        dragDisabledReason={dragDisabledReason}
                        isDraggingSource={isDraggingSource}
                        isKeyboardGrabbed={isDraggingSource && drag?.mode === "keyboard"}
                        previewChange={isDraggingSource ? undefined : previewById?.get(c.id)}
                        onToggleChecked={toggleRowChecked}
                        onOpen={onOpenChannel}
                        onToggleApp={toggleSingleChannelApp}
                        onStartPointerDrag={handleStartPointerDrag}
                        onHandleKeyDown={handleHandleKeyDown}
                        onRowKeyDown={handleRowKeyDown}
                        onMoveToPosition={setMoveChannel}
                      />
                    );
                  })}
                </div>

                {/* Drop insertion line with resulting number pill */}
                {drag?.activated && drag.targetIndex !== drag.fromIndex && activePlan ? (
                  <div
                    aria-hidden
                    data-testid="channel-drop-indicator"
                    style={{
                      position: "absolute",
                      top: targetIndexToSlot(drag.targetIndex, drag.fromIndex) * ROW_HEIGHT - 1,
                      left: 0,
                      right: 0,
                    }}
                    className="pointer-events-none z-20 flex items-center"
                  >
                    <span className="-ml-0.5 size-2.5 shrink-0 rounded-full bg-primary ring-2 ring-surface" />
                    <span className="h-0.5 flex-1 bg-primary shadow-[0_0_8px_color-mix(in_srgb,var(--color-primary)_50%,transparent)]" />
                    <span className="mr-3 inline-flex shrink-0 items-center gap-1 rounded-full bg-primary px-2 py-0.5 font-mono text-[11px] font-semibold tabular-nums text-primary-fg shadow-sm">
                      #{activePlan.toNumber} · {activePlan.channelName}
                    </span>
                  </div>
                ) : null}
              </div>
            )}
          </div>
        </section>
      </div>

      {/* Screen-reader live region for drag & keyboard reorder announcements */}
      <div className="sr-only" aria-live="assertive" aria-atomic="true">
        {announcement}
      </div>

      {/* Floating pointer drag ghost */}
      {drag?.mode === "pointer" &&
      drag.activated &&
      draggedChannel &&
      drag.clientY !== undefined &&
      typeof document !== "undefined"
        ? createPortal(
            <div
              aria-hidden
              data-testid="channel-drag-ghost"
              style={{
                position: "fixed",
                top: Math.max(
                  8,
                  Math.min(window.innerHeight - ROW_HEIGHT - 8, drag.clientY - ROW_HEIGHT / 2),
                ),
                left: drag.ghostLeft ?? 16,
                width: drag.ghostWidth ?? 480,
                height: ROW_HEIGHT,
              }}
              className="pointer-events-none z-50 flex items-center gap-3 rounded-xl border border-primary/50 bg-elevated/95 px-3 shadow-xl backdrop-blur-sm"
            >
              <GripVertical size={15} className="shrink-0 text-primary" />
              <ChannelLogo
                name={draggedChannel.name}
                logo={draggedChannel.logo}
                seed={draggedChannel.id}
                channelId={draggedChannel.id}
                size={34}
              />
              <span className="min-w-0 flex-1">
                <span className="block truncate text-sm font-semibold text-fg">
                  {draggedChannel.name}
                </span>
                <span className="block truncate text-xs text-fg-muted">
                  {draggedChannel.group || (draggedChannel.kind === "virtual" ? t("Virtual") : "")}
                </span>
              </span>
              <span className="inline-flex shrink-0 items-center gap-1 rounded-md border border-primary/35 bg-primary-subtle px-2 py-0.5 font-mono text-xs tabular-nums">
                {activePlan ? (
                  <>
                    <span className="text-fg-subtle line-through">{activePlan.fromNumber}</span>
                    <ArrowRight size={11} className="text-primary" />
                    <span className="font-semibold text-primary">{activePlan.toNumber}</span>
                  </>
                ) : (
                  <span className="font-semibold text-primary">#{draggedChannel.number}</span>
                )}
              </span>
            </div>,
            document.body,
          )
        : null}

      {compactGroups ? (
        <Drawer
          open={groupsOpen}
          onClose={() => {
            setGroupMenuOpen(false);
            setGroupsOpen(false);
          }}
          title={t("Channel groups")}
          size="sm"
        >
          <nav aria-label={t("Channel groups")} className="text-sm">
            {renderGroupsTree(() => setGroupsOpen(false))}
          </nav>
        </Drawer>
      ) : null}

      {checked.size > 0 ? (
        <ChannelBulkBar
          count={checked.size}
          total={rows.length}
          busy={busy}
          groups={providerGroups}
          apps={selectedAppsState}
          selectedApp={selectedApp}
          ownerGroups={ownerGroups}
          floating
          onAll={selectAllMatches}
          onClear={clearSelection}
          onApply={handleBulkApply}
          onSetApp={handleBulkSetApp}
          onAddToOwnerGroup={handleAddToOwnerGroup}
        />
      ) : null}

      <MoveChannelDialog
        channel={moveChannel}
        lineup={fullLineup}
        busy={busy}
        onClose={() => setMoveChannel(null)}
        onApply={(plan) => commitPlan(plan, plan.channelId)}
      />

      {tabSource ? (
        <GuideTabsDrawer
          key={tabSource.id}
          source={tabSource}
          sources={guideTabSources}
          linked={linkedBySource.get(tabSource.id) ?? new Set()}
          newGroups={newTabsBySource.get(tabSource.id) ?? new Set()}
          onDismiss={(names) => dismissGuideTabs(tabSource.id, names)}
          ownerGroupCount={ownerGroups.length}
          busy={groupBusy}
          onSource={setTabSourceId}
          onClose={() => setTabSourceId("")}
          onAdd={applyGuideTabs}
        />
      ) : null}
      {manageGroups && onUpdateOwnerGroups ? (
        <ManageOwnerGroupsDrawer
          groups={ownerGroups}
          busy={groupBusy}
          onClose={() => setManageGroups(false)}
          onApply={async (batch) => {
            if (groupBusy) return false;
            setGroupBusy(true);
            try {
              return await onUpdateOwnerGroups(batch);
            } finally {
              setGroupBusy(false);
            }
          }}
        />
      ) : null}
      <OwnerGroupDrawer
        open={groupDrawer.open}
        group={groupDrawer.group}
        ownerGroups={ownerGroups}
        sources={sources}
        channels={all}
        onClose={() => setGroupDrawer({ open: false, group: null })}
        onSave={async (nextGroups, saved) => {
          const ok = await onSaveOwnerGroups(nextGroups);
          if (ok && !groupDrawer.group) {
            setScope({ kind: "ownerGroup", id: saved.id });
          }
          return ok;
        }}
        onDelete={handleDeleteGroup}
      />
    </div>
  );
}

const ChannelListRow = memo(function ChannelListRow({
  channel: c,
  rowIndex,
  rowHeight,
  memberGroups,
  selectedApp,
  checked,
  active,
  covered,
  busy,
  showReorderControls,
  canDragReorder,
  dragDisabledReason,
  isDraggingSource,
  isKeyboardGrabbed,
  previewChange,
  onToggleChecked,
  onOpen,
  onToggleApp,
  onStartPointerDrag,
  onHandleKeyDown,
  onRowKeyDown,
  onMoveToPosition,
}: {
  channel: ChannelSummary;
  rowIndex: number;
  rowHeight?: number;
  memberGroups?: readonly OwnerGroup[];
  selectedApp: "all" | LiveApp;
  checked: boolean;
  active: boolean;
  covered: boolean;
  busy: boolean;
  showReorderControls: boolean;
  canDragReorder: boolean;
  dragDisabledReason?: string;
  isDraggingSource: boolean;
  isKeyboardGrabbed: boolean;
  previewChange?: ChannelNumberChange;
  onToggleChecked: (id: string, range?: boolean) => void;
  onOpen: (id: string) => void;
  onToggleApp: (id: string, show: boolean) => void;
  onStartPointerDrag: (
    channelId: string,
    rowIndex: number,
    e: React.PointerEvent<HTMLButtonElement>,
  ) => void;
  onHandleKeyDown: (
    channel: ChannelSummary,
    rowIndex: number,
    e: React.KeyboardEvent<HTMLButtonElement>,
  ) => void;
  onRowKeyDown: (
    channel: ChannelSummary,
    rowIndex: number,
    e: React.KeyboardEvent<HTMLDivElement>,
  ) => void;
  onMoveToPosition: (channel: ChannelSummary) => void;
}) {
  const providerLabel = c.group || (c.kind === "virtual" ? t("Virtual") : "");
  const ownerGroupNames = memberGroups?.map((g) => g.name).join(", ") ?? "";
  const archiveDays = c.archiveDays ?? 0;
  const visibleInSelected =
    selectedApp === "all" ? true : channelVisibleInApp(c, selectedApp, memberGroups);

  return (
    <div
      style={rowHeight ? { height: rowHeight } : undefined}
      data-channel-row={c.id}
      onKeyDown={(e) => onRowKeyDown(c, rowIndex, e)}
      className={cn(
        "group flex items-center gap-2.5 border-b border-border px-3 transition-colors max-md:min-h-14 max-md:gap-2 max-md:py-2",
        isDraggingSource
          ? "border-dashed bg-bg-subtle/60 opacity-45"
          : previewChange
            ? "bg-primary-subtle/30"
            : active
              ? "bg-primary-subtle/60"
              : "hover:bg-surface-hover/60",
        isKeyboardGrabbed && "ring-2 ring-inset ring-primary/70",
      )}
    >
      {showReorderControls ? (
        <button
          type="button"
          data-channel-drag-handle={c.id}
          disabled={!canDragReorder}
          aria-pressed={isKeyboardGrabbed || undefined}
          title={
            canDragReorder ? t("Drag to reorder (or Space + arrows / Alt+↑↓)") : dragDisabledReason
          }
          aria-label={
            canDragReorder
              ? t(
                  "Reorder {name}, channel #{number}. Press Space to pick up, or Alt+Up and Alt+Down to move.",
                  { name: c.name, number: c.number },
                )
              : (dragDisabledReason ?? t("Drag to reorder"))
          }
          onPointerDown={(e) => onStartPointerDrag(c.id, rowIndex, e)}
          onKeyDown={(e) => onHandleKeyDown(c, rowIndex, e)}
          className={cn(
            "hidden size-7 shrink-0 items-center justify-center rounded-md transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 md:inline-flex",
            canDragReorder
              ? "touch-none select-none cursor-grab text-fg-subtle hover:bg-surface-hover hover:text-fg active:cursor-grabbing"
              : "cursor-not-allowed text-fg-subtle/35",
          )}
        >
          <GripVertical size={15} aria-hidden />
        </button>
      ) : null}
      <Checkbox
        checked={checked}
        disabled={busy}
        aria-label={t("Select {name}", { name: c.name })}
        onClick={(e) => {
          e.stopPropagation();
        }}
        onChange={(e) => {
          const shift = e.nativeEvent instanceof MouseEvent ? e.nativeEvent.shiftKey : false;
          onToggleChecked(c.id, shift);
        }}
      />
      <button
        type="button"
        aria-label={`${c.number} ${c.name}`}
        aria-describedby={archiveDays > 0 ? `archive-days-${c.id}` : undefined}
        onClick={() => onOpen(c.id)}
        className="flex min-w-0 flex-1 items-center gap-3 py-1.5 text-left focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
      >
        {previewChange ? (
          <span
            data-testid={`channel-number-preview-${c.id}`}
            className="inline-flex min-w-11 shrink-0 items-center gap-1 font-mono text-xs tabular-nums"
          >
            <span className="text-fg-subtle line-through">{previewChange.fromNumber}</span>
            <ArrowRight size={10} className="text-primary" aria-hidden />
            <span className="rounded bg-primary-subtle px-1.5 py-0.5 font-semibold text-primary">
              {previewChange.toNumber}
            </span>
          </span>
        ) : (
          <span className="w-11 shrink-0 truncate text-xs tabular-nums text-fg-muted max-md:w-auto max-md:min-w-6">
            {c.number}
          </span>
        )}
        <ChannelLogo name={c.name} logo={c.logo} seed={c.id} channelId={c.id} size={34} />
        <span className="min-w-0 flex-1">
          <span className="flex items-center gap-2 max-md:flex-wrap max-md:gap-y-1">
            <span className="text-sm font-medium text-fg max-md:whitespace-normal max-md:break-words md:truncate">
              {c.name}
            </span>
            {!c.enabled ? <Badge>{t("Off air")}</Badge> : null}
            {c.enabled && c.health === "unavailable" ? (
              <Badge variant="secondary">{t("Unavailable")}</Badge>
            ) : null}
          </span>
          <span className="flex items-center gap-x-2 gap-y-1 text-xs text-fg-muted max-md:mt-0.5 max-md:flex-wrap">
            {archiveDays > 0 ? (
              <Badge
                id={`archive-days-${c.id}`}
                className="shrink-0 whitespace-nowrap max-md:order-2"
              >
                {tn(archiveDays, "Catch-up: {count} day", "Catch-up: {count} days")}
              </Badge>
            ) : null}
            <span className="max-md:order-1 max-md:min-w-0 max-md:whitespace-normal max-md:break-words md:truncate">
              {providerLabel}
              {providerLabel && ownerGroupNames ? " · " : ""}
              {ownerGroupNames ? <span className="text-fg">{ownerGroupNames}</span> : null}
              {!covered ? (
                <>
                  {providerLabel || ownerGroupNames ? " · " : ""}
                  <span className="font-medium text-warning">{t("needs a guide")}</span>
                </>
              ) : null}
            </span>
          </span>
        </span>
      </button>
      <div className="flex shrink-0 items-center gap-1.5">
        {showReorderControls ? (
          <button
            type="button"
            disabled={busy}
            title={t("Move to position…")}
            aria-label={t("Move {name} to position", { name: c.name })}
            onClick={(e) => {
              e.stopPropagation();
              onMoveToPosition(c);
            }}
            className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-fg-subtle opacity-60 transition-all hover:bg-surface-hover hover:text-fg hover:opacity-100 focus-visible:opacity-100 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 disabled:opacity-30 sm:opacity-0 sm:group-hover:opacity-100 sm:group-focus-within:opacity-100"
          >
            <ArrowUpDown size={13} aria-hidden />
          </button>
        ) : null}
        {selectedApp === "all" ? (
          <div className="hidden flex-wrap items-center justify-end gap-1 sm:flex">
            {LIVE_APPS.map((app) => {
              const on = channelVisibleInApp(c, app, memberGroups);
              return (
                <span
                  key={app}
                  className={cn(
                    "rounded-full border px-2 py-0.5 text-[11px] leading-tight",
                    on
                      ? "border-primary/35 bg-primary-subtle text-primary"
                      : "border-border bg-bg-subtle text-fg-subtle opacity-60",
                  )}
                >
                  {liveAppChipLabel(app)}
                </span>
              );
            })}
          </div>
        ) : (
          <Switch
            checked={visibleInSelected}
            disabled={busy}
            aria-label={t("Show {channel} in {app}", {
              channel: c.name,
              app: liveAppChipLabel(selectedApp),
            })}
            onChange={(e) => onToggleApp(c.id, e.currentTarget.checked)}
          />
        )}
      </div>
    </div>
  );
});
