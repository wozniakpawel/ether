import { configFieldMessage, configFieldTarget } from "./config-fields";
import { settingsIndex } from "./settings-index";
import type { FieldError } from "./types";
import { getLocale, t, tn } from "../i18n";
import {
  formatBytes,
  formatClockTime,
  formatDate,
  formatDateTime,
  formatNumber,
  formatPercent,
  isPlainObject,
  parseTime,
  relativeTime,
} from "./format";

/** "unknown" means unreported or unverified, not necessarily still loading. */
export type HealthLevel = "ok" | "warn" | "error" | "off" | "unknown";

export interface HealthItem {
  id:
    | "configuration"
    | "debrid"
    | "iptv"
    | "usenet"
    | "indexers"
    | "cache"
    | "catalog"
    | "database"
    | "remote"
    | "plexdirect"
    | "storage"
    | "clients"
    | "artwork"
    | "transcode";
  label: string;
  level: HealthLevel;
  summary: string;
  details: string[];
  /** What an update finishing in the background is doing now. */
  step?: HealthStep;
  /** Explain a known limitation without presenting it as a running check. */
  statusLabel?: string;
  /** Distinguishes rows that share an id, such as one row per cluster node. */
  key?: string;
  note?: string;
  /** Where the owner fixes this, for "Needs attention" and health links. */
  href: string;
  /** 0..1 gauge when the item has a natural fill level. */
  fill?: number;
  /**
   * Unverified diagnostics set this false. Failures still count, and an
   * unreported "unknown" still keeps the server Incomplete. This never means
   * the row was checked and found healthy.
   */
  countsOverall?: boolean;
  /** Expected on a new server: something to set up, not a failure. */
  setupGap?: boolean;
}

/** One step of work: plain words, and the technical name it has, if any. */
export interface HealthStep {
  label: string;
  name?: string;
  percent?: string;
  progress?: string;
  timing?: string;
}

const RANK: Record<HealthLevel, number> = { error: 4, warn: 3, unknown: 2, ok: 1, off: 0 };

export function worstLevel(levels: HealthLevel[]): HealthLevel {
  let worst: HealthLevel = "ok";
  for (const l of levels) if (RANK[l] > RANK[worst]) worst = l;
  return worst;
}

/** Warn and error always count. Only an explicit unverified unknown may opt out. */
export function countsOverall(item: HealthItem): boolean {
  if (item.level !== "unknown") return true;
  return item.countsOverall !== false;
}

/** Overall rank after unverified diagnostics have opted out. */
export function overallLevel(items: HealthItem[]): HealthLevel {
  return worstLevel(items.filter(countsOverall).map((item) => item.level));
}

/** An installed certificate opted out because trust was not checked. */
export function hasExemptDiagnostic(items: HealthItem[]): boolean {
  return items.some((item) => item.countsOverall === false);
}

const num = (v: unknown): number =>
  typeof v === "number" && Number.isFinite(v) ? v : Number(v) || 0;
const str = (v: unknown): string => (typeof v === "string" ? v : "");

function errorOf(v: unknown): string {
  return isPlainObject(v) && typeof v.error === "string" ? v.error : "";
}

/** A missing first-run choice. It stays visible and does not raise an alarm. */
function toSetUp(item: HealthItem): HealthItem {
  return {
    ...item,
    level: "unknown",
    countsOverall: false,
    setupGap: true,
    statusLabel: t("To set up"),
  };
}

function torrentioReady(indexers: unknown): boolean {
  if (!Array.isArray(indexers)) return false;
  return indexers.some((row) => {
    if (!isPlainObject(row) || row.enabled === false) return false;
    const name = `${str(row.indexer)} ${str(row.name)}`.toLowerCase();
    const url = str(row.url).toLowerCase();
    return name.includes("torrentio") || url.includes("torrentio.strem.fun");
  });
}

/** Plain-language reason a Usenet provider is failing, or null when it is fine. */
export function usenetProblem(state: unknown, lastError?: unknown): string | null {
  const s = str(state);
  const err = str(lastError);
  if (!s || s === "ok") return null;
  const lower = err.toLowerCase();
  if (s !== "auth_failed" && lower.includes("ip address")) {
    return t("Account in use from another IP address.");
  }
  if (
    s !== "auth_failed" &&
    (lower.includes("simultaneous") ||
      lower.includes("too many") ||
      lower.includes("connection limit") ||
      lower.includes("already logged in") ||
      lower.includes("in use"))
  ) {
    return t("Account connection limit reached.");
  }
  if (
    s === "auth_failed" ||
    lower.includes("authentication failed") ||
    lower.includes("481") ||
    lower.includes("482") ||
    lower.includes("rejected")
  ) {
    return t("Login rejected. Check the username and password.");
  }
  if (
    lower.includes("no such host") ||
    lower.includes("lookup ") ||
    lower.includes("name resolution") ||
    lower.includes("nodename nor servname") ||
    lower.includes("getaddrinfo") ||
    lower.includes("nxdomain") ||
    lower.includes("server misbehaving")
  ) {
    return t("Host not found (DNS lookup failed). Check the hostname.");
  }
  if (lower.includes("connection refused")) {
    return t("Connection refused. Check the host and port.");
  }
  if (
    lower.includes("tls") ||
    lower.includes("certificate") ||
    lower.includes("x509") ||
    lower.includes("handshake")
  ) {
    return t("TLS connection failed. Check the port and TLS setting.");
  }
  if (
    lower.includes("timeout") ||
    lower.includes("deadline exceeded") ||
    lower.includes("timed out")
  ) {
    if (
      !lower.includes("dial tcp") &&
      (lower.includes("nntp:") || lower.includes("stat pipeline") || lower.includes("read tcp"))
    ) {
      return t("Provider timed out responding to NNTP commands.");
    }
    return t("Connection timed out. Check the host and port.");
  }
  return t("Could not connect to this provider. Check the host and port.");
}

/** The server plays folders of the owner's or Live TV and needs no account. */
export function hasOwnMedia(v: unknown): boolean {
  return isPlainObject(v) && (v.folders === true || v.liveTV === true);
}

function noneEnabled(rows: unknown): boolean {
  return !Array.isArray(rows) || !rows.some((row) => isPlainObject(row) && row.enabled !== false);
}

export function usenetHealth(
  v: unknown,
  debrid?: unknown,
  indexers?: unknown,
  own?: unknown,
): HealthItem {
  const base = {
    id: "usenet" as const,
    label: "Usenet",
    href: "/sources/usenet",
  };
  const err = errorOf(v);
  if (err) return { ...base, level: "error", summary: err, details: [] };
  if (!Array.isArray(v))
    return { ...base, level: "unknown", summary: t("Not reported"), details: [] };
  const providers = v.filter(isPlainObject);
  if (providers.length === 0 && !debridOn(debrid) && hasOwnMedia(own) && noneEnabled(indexers))
    return {
      ...base,
      label: t("Sources"),
      href: "/sources",
      level: "off",
      summary: t("No debrid account or Usenet provider yet"),
      details: [],
    };
  if (providers.length === 0)
    return debridOn(debrid)
      ? { ...base, level: "off", summary: t("Not used · streaming through debrid"), details: [] }
      : toSetUp({
          ...base,
          label: t("Sources"),
          href: "/sources",
          level: "error",
          summary: torrentioReady(indexers)
            ? t("Torrentio finds releases; add a debrid or Usenet account to play.")
            : t("No debrid account or Usenet provider yet"),
          details: [],
        });
  const primary = providers.filter((p) => !p.backfill);
  const bad = providers.filter((p) => str(p.state) && str(p.state) !== "ok");
  const primaryBad = primary.filter((p) => str(p.state) && str(p.state) !== "ok");
  const active = providers.reduce((n, p) => n + num(p.activeConnections), 0);
  const configured = providers.reduce(
    (n, p) => n + num(p.configuredConnections ?? p.maxConnections),
    0,
  );
  const details = providers.map((p) => {
    const problem = usenetProblem(p.state, p.lastError);
    const values = {
      name: str(p.name) || str(p.host) || str(p.id),
      state: problem ?? (str(p.state) || t("unknown")),
      active: num(p.activeConnections),
      max: num(p.configuredConnections ?? p.maxConnections),
    };
    return p.backfill
      ? t("{name}: {state} (backfill) · {active}/{max} connections", values)
      : t("{name}: {state} · {active}/{max} connections", values);
  });
  let level: HealthLevel = "ok";
  if (primary.length > 0 && primaryBad.length === primary.length) level = "error";
  else if (bad.length > 0) level = "warn";
  const firstProblem = bad.length > 0 ? usenetProblem(bad[0]!.state, bad[0]!.lastError) : null;
  const degradedCount = tn(
    providers.length,
    "{bad} of {count} provider degraded",
    "{bad} of {count} providers degraded",
    { bad: bad.length },
  );
  const summary =
    level === "ok"
      ? tn(
          providers.length,
          "{count} provider healthy · {active}/{configured} connections busy",
          "{count} providers healthy · {active}/{configured} connections busy",
          { active, configured },
        )
      : providers.length === 1 && firstProblem
        ? firstProblem
        : firstProblem
          ? `${degradedCount} · ${firstProblem}`
          : degradedCount;
  return {
    ...base,
    level,
    summary,
    details,
    statusLabel: level === "ok" ? undefined : t("Needs attention"),
    fill: configured > 0 ? active / configured : undefined,
  };
}

/**
 * Debrid accounts from the "debrid" status section. Null when no account is
 * configured, so pages show only the sources the owner uses.
 */
export function debridHealth(v: unknown): HealthItem | null {
  const base = { id: "debrid" as const, label: t("Debrid"), href: "/sources/debrid" };
  const err = errorOf(v);
  if (err) return { ...base, level: "error", summary: err, details: [] };
  if (!isPlainObject(v) || !Array.isArray(v.providers)) return null;
  const accounts = v.providers.filter(isPlainObject).filter((p) => str(p.state) !== "disabled");
  if (accounts.length === 0) return null;
  const bad = accounts.filter((p) => str(p.state) !== "ok");
  const details = accounts.map((p) =>
    t("{name}: {state}", {
      name: str(p.name) || str(p.id),
      state: str(p.state) === "ok" ? t("healthy") : str(p.lastError) || str(p.state),
    }),
  );
  if (bad.length === 0)
    return {
      ...base,
      level: "ok",
      summary: tn(accounts.length, "{count} account healthy", "{count} accounts healthy"),
      details,
    };
  return {
    ...base,
    level: bad.length === accounts.length ? "error" : "warn",
    summary:
      accounts.length === 1
        ? str(bad[0]!.lastError) || t("Account needs attention")
        : tn(
            accounts.length,
            "{bad} of {count} account needs attention",
            "{bad} of {count} accounts need attention",
            {
              bad: bad.length,
            },
          ),
    details,
    statusLabel: t("Needs attention"),
  };
}

/**
 * IPTV channel sources (Live TV sources list). Null when none is configured.
 */
export function iptvHealth(
  sources: { name?: string; lastError?: string }[] | null,
): HealthItem | null {
  if (!sources || sources.length === 0) return null;
  const base = { id: "iptv" as const, label: t("IPTV"), href: "/sources/iptv" };
  const bad = sources.filter((s) => !!s.lastError);
  const details = sources.map((s) =>
    t("{name}: {state}", { name: s.name ?? "", state: s.lastError || t("healthy") }),
  );
  if (bad.length === 0)
    return {
      ...base,
      level: "ok",
      summary: tn(sources.length, "{count} source healthy", "{count} sources healthy"),
      details,
    };
  return {
    ...base,
    level: bad.length === sources.length ? "error" : "warn",
    summary: tn(
      sources.length,
      "{bad} of {count} source failing to refresh",
      "{bad} of {count} sources failing to refresh",
      {
        bad: bad.length,
      },
    ),
    details,
    statusLabel: t("Needs attention"),
  };
}

/** A debrid account is enabled (from the "debrid" status section). */
function debridOn(v: unknown): boolean {
  return isPlainObject(v) && v.enabled === true;
}

/**
 * Indexer budgets from the "indexers" status section. With the "debrid"
 * section it also warns when debrid is on but no enabled indexer returns
 * torrents: every play would then fail with nothing to stream.
 */
export function indexersHealth(
  v: unknown,
  debrid?: unknown,
  now = new Date(),
  unneeded = false,
): HealthItem {
  const base = {
    id: "indexers" as const,
    label: t("Indexers"),
    href: "/sources/indexers",
  };
  const err = errorOf(v);
  if (err) return { ...base, level: "error", summary: err, details: [] };
  if (!Array.isArray(v))
    return { ...base, level: "unknown", summary: t("Not reported"), details: [] };
  const rows = v.filter(isPlainObject);
  if (rows.length === 0 && unneeded)
    return { ...base, level: "off", summary: t("No indexers configured"), details: [] };
  if (rows.length === 0)
    return toSetUp({ ...base, level: "error", summary: t("No indexers configured"), details: [] });
  const enabled = rows.filter((r) => r.enabled !== false);
  if (enabled.length === 0)
    return {
      ...base,
      level: "warn",
      summary: t("No indexers enabled"),
      details: [t("Ether has nothing to search until an indexer is enabled.")],
    };
  const nowSec = now.getTime() / 1000;
  const isMissing = (r: Record<string, unknown>) => r.missingDefinition === true;
  const isPaused = (r: Record<string, unknown>) => !isMissing(r) && num(r.pausedUntil) > nowSec;
  const missing = enabled.filter(isMissing).length;
  const paused = enabled.filter(isPaused).length;
  const noTorrent = debridOn(debrid) && !enabled.some((r) => r.torrent === true && !isMissing(r));
  let exhausted = 0;
  let remaining = 0;
  let limited = 0;
  let used = 0;
  let limit = 0;
  const details = rows.map((r) => {
    const rowEnabled = r.enabled !== false;
    const rowMissing = isMissing(r);
    const rowPaused = isPaused(r);
    const hl = num(r.hitsLimit);
    const hr = num(r.hitsRemaining);
    if (hl > 0 && rowEnabled && !rowMissing) {
      limited++;
      remaining += hr;
      used += num(r.hitsUsed);
      limit += hl;
      if (hr <= 0 && !rowPaused) exhausted++;
    }
    const parts: string[] = [];
    if (rowMissing) {
      parts.push(t("definition missing"));
    } else {
      parts.push(
        hl > 0
          ? t("{left}/{limit} searches left", { left: hr, limit: hl })
          : t("unlimited searches"),
      );
      if (num(r.grabsLimit) > 0)
        parts.push(
          t("{left}/{limit} grabs left", { left: num(r.grabsRemaining), limit: num(r.grabsLimit) }),
        );
      if (rowPaused) parts.push(t("paused after failures"));
    }
    return `${str(r.indexer) || str(r.name)}: ${parts.join(" · ")}`;
  });
  const broken = missing + paused + exhausted;
  let level: HealthLevel = "ok";
  if (broken >= enabled.length) level = "error";
  else if (broken > 0) level = "warn";
  let summary =
    missing > 0
      ? enabled.length === 1 && missing === 1
        ? t("Definition missing")
        : tn(
            enabled.length,
            "{missing} of {count} indexer missing its definition",
            "{missing} of {count} indexers missing their definition",
            { missing },
          )
      : paused > 0
        ? tn(
            enabled.length,
            "{paused} of {count} indexer paused after failures",
            "{paused} of {count} indexers paused after failures",
            { paused },
          )
        : limited === 0
          ? tn(
              rows.length,
              "{count} indexer · no daily limits",
              "{count} indexers · no daily limits",
            )
          : exhausted > 0
            ? tn(
                rows.length,
                "{exhausted} of {count} indexer out of searches today",
                "{exhausted} of {count} indexers out of searches today",
                { exhausted },
              )
            : tn(
                rows.length,
                "{count} indexer · {remaining} searches left today",
                "{count} indexers · {remaining} searches left today",
                { remaining },
              );
  if (noTorrent) {
    details.unshift(
      t(
        "Debrid streams torrents, but no enabled indexer returns them. Add a Stremio addon or Torznab indexer.",
      ),
    );
    if (level === "ok") {
      level = "warn";
      summary = t("No torrent indexer for debrid");
    }
  }
  return { ...base, level, summary, details, fill: limit > 0 ? used / limit : undefined };
}

export function cacheHealth(v: unknown): HealthItem {
  const base = { id: "cache" as const, label: t("Cache"), href: "/cache" };
  if (!isPlainObject(v))
    return { ...base, level: "unknown", summary: t("Not reported"), details: [] };
  const used = num(v.used);
  const budget = num(v.budget);
  if (v.mode === "off")
    return { ...base, level: "off", summary: t("Persistent media bypassed"), details: [] };
  if (budget <= 0)
    return {
      ...base,
      level: "ok",
      summary: t("{used} · unlimited budget", { used: formatBytes(used) }),
      details: [],
    };
  const fill = Math.min(1, used / budget);
  return {
    ...base,
    level: "ok",
    fill,
    summary: t("{used} of {budget}", { used: formatBytes(used), budget: formatBytes(budget) }),
    details: [t("Older segments are evicted automatically when the budget is reached.")],
  };
}

function yearCorrectionDetail(v: unknown): string {
  if (!isPlainObject(v)) return "";
  const pending = num(v.pending);
  const done = num(v.stored) + num(v.refreshed);
  if (v.running === true || pending > 0) {
    return t("Correcting movie years · {done} done · {pending} left", {
      done: formatNumber(done),
      pending: formatNumber(pending),
    });
  }
  return "";
}

/** The library-tier migration's progress (catalog status tierMigration). */
export type TierMigration = {
  state?: string;
  paused?: boolean;
  remove?: number;
  removed?: number;
  finishedAt?: string;
  lastError?: string;
};

/**
 * One line for the tier migration, or "" when there is nothing to show
 * (never armed, or finished more than a week ago).
 */
export function tierMigrationLine(v: unknown, now = new Date()): string {
  if (!isPlainObject(v)) return "";
  const m = v as TierMigration;
  const state = typeof m.state === "string" ? m.state : "";
  if (!state) return "";
  const done = num(m.removed);
  if (state === "done") {
    const at = parseTime(m.finishedAt);
    if (!at || now.getTime() - at.getTime() > 7 * 86400000) return "";
    return t("Library tidied: {count} long-tail titles moved to search-only", {
      count: formatNumber(done),
    });
  }
  if (state === "waiting_backup") {
    return t("Waiting for a backup before tidying the library: {error}", {
      error: typeof m.lastError === "string" ? m.lastError : "",
    });
  }
  if (state === "error" && typeof m.lastError === "string" && m.lastError) {
    return t("Tidying the library stopped: {error}", { error: m.lastError });
  }
  const line = t("Tidying the library: {done} of {total} long-tail titles moved to search-only", {
    done: formatNumber(done),
    total: formatNumber(Math.max(done, num(m.remove))),
  });
  return m.paused ? `${line} · ${t("Paused")}` : line;
}

export function catalogHealth(v: unknown, now = new Date()): HealthItem {
  const base = {
    id: "catalog" as const,
    label: t("Catalog"),
    href: "/libraries",
  };
  const err = errorOf(v);
  if (err) return { ...base, level: "error", summary: err, details: [] };
  if (!isPlainObject(v))
    return { ...base, level: "unknown", summary: t("Not reported"), details: [] };
  const movies = num(v.browsableMovies ?? v.movies);
  const shows = num(v.browsableShows ?? v.shows);
  const sync = isPlainObject(v.sync) ? v.sync : {};
  const last = parseTime(v.lastSync);
  const details = [
    t("{movies} movies · {shows} shows browsable", {
      movies: formatNumber(movies),
      shows: formatNumber(shows),
    }),
    t("Last sync {when}", { when: relativeTime(last, now) }),
  ];
  const yearLine = yearCorrectionDetail(v.yearCorrection);
  if (yearLine) details.push(yearLine);
  const tierLine = tierMigrationLine(v.tierMigration, now);
  if (tierLine) details.push(tierLine);
  const lastError =
    typeof sync.lastError === "string" && sync.lastError
      ? t("Last sync error: {error}", { error: sync.lastError })
      : "";
  // While a retry is running the previous attempt's error is history,
  // not a state to fix: show the sync in progress (the error stays in
  // the details) and let the retry's own result decide. A transient
  // failure right after startup must not alarm anyone (#407).
  if (sync.running !== true && lastError) {
    details.push(lastError);
    return { ...base, level: "warn", summary: lastError, details };
  }
  if (lastError) details.push(lastError);
  if (sync.running === true) {
    const total = movies + shows;
    const checked = formatNumber(num(sync.titlesSeen));
    return {
      ...base,
      level: "ok",
      summary:
        total > 0
          ? t("{count} titles · syncing ({checked} checked)", {
              count: formatNumber(total),
              checked,
            })
          : t("Syncing… {checked} checked", { checked }),
      details,
    };
  }
  if (!last) {
    // Titles arrive while the first sync still runs. A catalogue that has
    // some is in use, and nothing is left for the owner to set up.
    if (movies + shows > 0) return { ...base, level: "ok", summary: details[0]!, details };
    return toSetUp({ ...base, level: "warn", summary: t("Not synced yet"), details });
  }
  const ageDays = (now.getTime() - last.getTime()) / 86400000;
  const level: HealthLevel = ageDays > 3 ? "warn" : "ok";
  return {
    ...base,
    level,
    summary: t("{count} titles · synced {when}", {
      count: formatNumber(movies + shows),
      when: relativeTime(last, now),
    }),
    details,
  };
}

function describeRemoteCheck(
  check: Record<string, unknown> | undefined,
): Pick<HealthItem, "level" | "summary" | "statusLabel"> | undefined {
  if (check?.state === "reachable") {
    if (check.reason === "self_check") {
      const label = t("Responding");
      return { level: "ok", summary: label, statusLabel: label };
    }
    return { level: "ok", summary: t("Reachable away from home."), statusLabel: t("Reachable") };
  }
  if (check?.state === "unreachable") {
    const label = t("Not reachable away from home.");
    return { level: "warn", summary: label, statusLabel: label };
  }
  if (str(check?.address)) {
    const label = t("Not confirmed");
    return { level: "off", summary: label, statusLabel: label };
  }
}

export function remoteHealth(v: unknown): HealthItem {
  const base = {
    id: "remote" as const,
    label: t("Remote access"),
    href: "/apps/plex/remote",
  };
  if (!isPlainObject(v))
    return { ...base, level: "unknown", summary: t("Not reported"), details: [] };
  if (v.claimed === false)
    return {
      ...base,
      href: "/apps/plex/account",
      level: "error",
      summary: t("Server is not claimed"),
      details: [t("Sign in and claim this server on the Plex page.")],
    };
  const presence = isPlainObject(v.presence) ? v.presence : {};
  const details: string[] = [];
  if (str(v.ownerUsername)) details.push(t("Claimed by {name}", { name: str(v.ownerUsername) }));
  if (str(v.publicAddress))
    details.push(t("Public address {address}", { address: str(v.publicAddress) }));
  const clustered = typeof v.clusterStatus === "string";
  const leaderReady = v.clusterStatus === "ready";
  const presenceKnown =
    !clustered || (leaderReady && Boolean(presence.connected || presence.lastError));
  if (presenceKnown)
    details.push(presence.connected ? t("Connected to plex.tv") : t("Not connected to plex.tv"));
  if (v.listed === false && (!clustered || (leaderReady && parseTime(v.lastPublish))))
    details.push(t("Not yet published to plex.tv"));
  if (v.serverTokenRequired === true) {
    const diagnostic = isPlainObject(v.tokenDiagnostics) ? v.tokenDiagnostics : {};
    const registrationDetails: string[] = [];
    if (Number(diagnostic.sameNameServers) > 0 || Number(diagnostic.matchingDevices) > 1)
      registrationDetails.push(
        t(
          "plex.tv lists duplicate servers. Remove the duplicate devices in Authorized Devices, then sign out and claim this server again.",
        ),
      );
    else if (diagnostic.resourcesStatus === 401 || diagnostic.resourcesStatus === 403)
      registrationDetails.push(t("plex.tv rejects this server's sign-in"));
    else if (diagnostic.resourcesStatus === 200 && diagnostic.matchingDevices === 0)
      registrationDetails.push(t("Not yet published to plex.tv"));
    return {
      ...base,
      level: "warn",
      summary: t("Shared users can't sync: plex.tv needs this server's own token"),
      details: [
        ...details,
        ...registrationDetails,
        t(
          "Ether will retry repairing the server token automatically. If this continues, sign in again on the Plex page with the account that owns this server.",
        ),
      ],
    };
  }
  if (v.tokenRejected === true)
    return {
      ...base,
      level: "error",
      summary: t("plex.tv rejects this server's sign-in"),
      details: [
        ...details,
        t(
          "If this server was claimed by another Plex account before, remove it from that account under Authorized Devices on plex.tv, then sign out and claim it again here.",
        ),
      ],
    };
  if (v.containerOnly === true)
    return {
      ...base,
      level: "warn",
      summary: t("Plex apps can't reach this server"),
      details: [...details, containerAddressNote(v)],
    };
  if (str(v.lastPublishError))
    return {
      ...base,
      level: "warn",
      summary: t("Publishing to plex.tv is failing"),
      details: [...details, str(v.lastPublishError)],
    };
  if (str(v.friendSyncError))
    return {
      ...base,
      level: "warn",
      summary: t("Shared users are not syncing"),
      details: [...details, str(v.friendSyncError)],
    };
  if (presenceKnown && presence.connected === false)
    return { ...base, level: "warn", summary: t("plex.tv connection lost"), details };
  const healthCheck = isPlainObject(v.healthWan) ? v.healthWan : undefined;
  const health = describeRemoteCheck(healthCheck);
  if (clustered) {
    const node = healthCheck ?? (isPlainObject(v.nodeWan) ? v.nodeWan : {});
    const checked = parseTime(node.checkedAt);
    if (checked) details.push(t("Last checked {when}", { when: formatDateTime(checked) }));
    if (health) return { ...base, ...health, details };
    if (node.state === "unreachable")
      return { ...base, level: "warn", summary: t("Not reachable away from home."), details };
    if (!presenceKnown) return { ...base, level: "unknown", summary: t("Not reported"), details };
    if (node.state === "reachable")
      return {
        ...base,
        level: "ok",
        summary:
          node.reason === "self_check" ? t("Connected to plex.tv") : t("Reachable away from home."),
        details,
      };
    if (v.remoteAccess === false && !str(node.address))
      return { ...base, level: "off", summary: t("Local network only"), details };
    return {
      ...base,
      level: "ok",
      summary: t("Connected to plex.tv"),
      details: node.reason === "self_check_failed" ? [...details, t("Not confirmed")] : details,
    };
  }
  // remoteAccess is the saved setting (registrar refreshConfigStatus), not a
  // reachability result. plexReachable is only plex.tv's last notifyConnectivity
  // verdict and is not tied to a particular published route.
  const customPublished = publishedCustomURIs(v);
  for (const address of customPublished) {
    details.push(t("Published custom connection {address}", { address }));
  }
  const publicationNote = t(
    "A published address is not proof that clients outside your network can connect.",
  );
  if (customPublished.length > 0) details.push(publicationNote);
  const lastCheck =
    v.plexReachable === true
      ? t("plex.tv's last connectivity check reported the server reachable.")
      : v.plexReachable === false
        ? t("plex.tv's last connectivity check reported the server unreachable.")
        : "";
  if (health) {
    if (lastCheck) details.push(lastCheck);
    return {
      ...base,
      ...health,
      details,
      note: health.level === "off" && customPublished.length > 0 ? publicationNote : undefined,
    };
  }
  if (!healthCheck && v.remoteClientReachable === true) {
    if (lastCheck) details.push(lastCheck);
    return {
      ...base,
      level: "ok",
      summary: t("Reachable away from home."),
      details,
      statusLabel: t("Reachable"),
    };
  }
  // plex.tv's verdict is not tied to the published proxy URL. Keep it as
  // diagnostic detail rather than declaring every custom route broken.
  if (customPublished.length > 0) {
    if (lastCheck) details.push(lastCheck);
    return {
      ...base,
      level: "off",
      summary: t("Custom connection published"),
      details,
      statusLabel: healthCheck ? t("Not confirmed") : t("Published"),
      note: publicationNote,
    };
  }
  if (v.remoteAccess === true) {
    const upnp = isPlainObject(v.upnp) ? v.upnp : {};
    if (upnp.active === true) details.push(t("Port mapped with UPnP"));
    const clientSeen = parseTime(v.remoteClientLastSeen);
    const plexChecked = parseTime(v.plexReachableCheckedAt);
    const superseded = clientSeen && (!plexChecked || clientSeen > plexChecked);
    if (!healthCheck && v.plexReachable === false && !superseded) {
      return {
        ...base,
        level: "warn",
        summary: lastCheck,
        details: [t("Direct remote access enabled"), ...details],
      };
    }
    if (lastCheck) details.push(lastCheck);
    return {
      ...base,
      level: "ok",
      summary: t("Direct remote access enabled"),
      details,
      statusLabel: t("Configured"),
    };
  }
  if (lastCheck) details.push(lastCheck);
  return { ...base, level: "off", summary: t("Local network only"), details };
}

/** Why nothing on the home network finds a server that knows only its container's address. */
export function containerAddressNote(v: Record<string, unknown>): string {
  const lan = Array.isArray(v.lanAddresses)
    ? v.lanAddresses.filter((a) => typeof a === "string")
    : [];
  return t(
    "Ether runs in a container and only knows its address there, {address}. Add the address of the computer it runs on under Custom server URLs, for example {example}.",
    { address: lan.join(", "), example: "http://192.168.1.10:32400" },
  );
}

/** Custom routes plex.tv was actually given: Connection.Custom whose URI was published. */
function publishedCustomURIs(v: Record<string, unknown>): string[] {
  if (!Array.isArray(v.publishedUris) || !Array.isArray(v.connections)) return [];
  const published = new Set(
    v.publishedUris.filter((uri): uri is string => typeof uri === "string" && uri !== ""),
  );
  const out: string[] = [];
  for (const connection of v.connections) {
    if (!isPlainObject(connection) || connection.custom !== true) continue;
    const uri = typeof connection.uri === "string" ? connection.uri : "";
    if (uri && published.has(uri) && !out.includes(uri)) out.push(uri);
  }
  return out;
}

export function plexDirectHealth(v: unknown, now = new Date()): HealthItem {
  const base = {
    id: "plexdirect" as const,
    label: "plex.direct",
    href: "/apps/plex/remote",
  };
  if (!isPlainObject(v))
    return { ...base, level: "unknown", summary: t("Not reported"), details: [] };
  if (v.plexDirectCertNotNeeded === true) {
    const label = t("Not needed");
    return { ...base, level: "ok", summary: label, statusLabel: label, details: [] };
  }
  const cert = isPlainObject(v.cert) ? v.cert : null;
  if (!cert || cert.present !== true) {
    return {
      ...base,
      level: "warn",
      summary: t("No certificate yet"),
      details: [
        t("Secure connections fall back to plain HTTP until a plex.direct certificate is issued."),
      ],
    };
  }
  const starts = parseTime(cert.notBefore);
  const expires = parseTime(cert.notAfter);
  const details = [str(cert.subject)].filter(Boolean);
  if (cert.custom === true) details.push(t("Custom certificate"));
  if (str(v.certError)) {
    details.push(str(v.certError));
    return { ...base, level: "warn", summary: t("Certificate check failed"), details };
  }
  if (cert.reissueRequired === true) {
    return { ...base, level: "warn", summary: t("Certificate reissue pending"), details };
  }
  if (cert.selfSigned === true) {
    details.push(t("Plex apps do not normally trust a self-signed certificate."));
    return { ...base, level: "warn", summary: t("Self-signed certificate"), details };
  }
  if (expires) details.push(t("Expires {date}", { date: formatDate(expires) }));
  if (expires && (expires.getTime() - now.getTime()) / 86400000 < 0)
    return { ...base, level: "error", summary: t("Certificate expired"), details };
  if (starts && starts.getTime() > now.getTime())
    return { ...base, level: "warn", summary: t("Certificate is not valid yet"), details };
  const trusted = t("Trusted by Plex apps");
  if (expires && (expires.getTime() - now.getTime()) / 86400000 < 14) {
    if (cert.verified === true) details.push(trusted);
    return {
      ...base,
      level: "warn",
      summary: t("Certificate renews {when}", { when: relativeTime(expires, now) }),
      details,
    };
  }
  if (!expires || !starts) {
    details.push(t("Both a start and an expiry have to be reported."));
    return { ...base, level: "unknown", summary: t("Certificate dates are incomplete"), details };
  }
  if (cert.verified === true) {
    details.push(trusted);
    return {
      ...base,
      level: "ok",
      summary: t("Expires {date}", { date: formatDate(expires) }),
      details,
      statusLabel: t("Valid"),
      note: trusted,
    };
  }
  const reason = str(cert.verifyReason);
  if (reason === "chain" || reason === "identity" || reason === "handshake") {
    return certificateTrustProblem(base, reason, details);
  }
  return {
    ...base,
    level: "unknown",
    summary: t("Expires {date}", { date: formatDate(expires) }),
    details,
    statusLabel: t("Checking certificate"),
    countsOverall: false,
    note: t("Ether checks this certificate on a schedule, not on every refresh."),
  };
}

function certificateTrustProblem(
  base: { id: "plexdirect"; label: string; href: string },
  reason: string,
  details: string[],
): HealthItem {
  const summary =
    reason === "identity"
      ? t("Doesn't match this server")
      : reason === "handshake"
        ? t("This server did not accept a secure connection")
        : t("Chain not trusted");
  const hint =
    reason === "identity"
      ? t(
          "The certificate names a different server. Let Ether request a new plex.direct certificate.",
        )
      : reason === "handshake"
        ? t("Check that Ether is running, then look again after the next certificate check.")
        : t("Let Ether request a new plex.direct certificate. Plex apps trust that one.");
  return {
    ...base,
    level: "warn",
    summary,
    details: [...details, hint],
    statusLabel: summary,
    note: hint,
  };
}

/** Shown only when this ffmpeg cannot convert or tone-map, or a playback just failed for that reason. */
export function transcodeHealth(v: unknown): HealthItem | null {
  if (!isPlainObject(v)) return null;
  const playback = str(v.playbackError);
  const notice = str(v.notice);
  const text = playback || notice;
  if (!text) return null;
  const details = playback && notice && playback !== notice ? [notice] : [];
  const informational = v.noticeInformational === true && !playback;
  return {
    id: "transcode",
    label: t("Transcoding"),
    href: "/playback/transcoding",
    level: informational ? "off" : "warn",
    summary: text,
    details,
  };
}

/**
 * The database from the "database" status section: a SQLite file's
 * integrity (checked during maintenance, on demand, or after a restore) or, on a cluster, the shared
 * database's reachability. Damage links to Backups to restore. Null until
 * there is something to report.
 *
 * While an update finishes in the background the line says how far it is.
 * It never replaces a line that reports a problem.
 *
 * A step of the update that did not work is a warning. The server keeps
 * trying it, and "failed" lists what it reported at the last attempt. Only a
 * line that reports a problem of its own is shown instead.
 */
export function databaseHealth(v: unknown, now = new Date()): HealthItem | null {
  if (!isPlainObject(v)) return null;
  const lastCheck = databaseState(v, now);
  const item = withIndexRepair(lastCheck, v);
  const upgrade = isPlainObject(v.upgrade) ? v.upgrade : null;
  if (!upgrade) return item;
  const steps = num(upgrade.steps);
  const done = Math.min(num(upgrade.done), steps);
  const counts = { done: formatNumber(done, 0), steps: formatNumber(steps, 0) };
  // An index that waits until nobody is watching is what the update is about now.
  const waits = isPlainObject(upgrade.step) && str(upgrade.step.waitingViewersUntil) !== "";
  const longest = waits ? null : upgradeStep(upgrade.longestEstimate);
  const step = longest
    ? { ...longest, label: t("Longest estimated step") }
    : upgradeStep(upgrade.step);
  const base = {
    id: "database" as const,
    label: t("Database"),
    href: item?.href ?? "/maintenance/database",
    ...(step ? { step } : {}),
  };
  const state = item ? [item.summary, ...item.details].filter(Boolean) : [];
  const failed = Array.isArray(upgrade.failed)
    ? upgrade.failed.filter((line): line is string => typeof line === "string" && line !== "")
    : [];
  const indexMismatch = str(upgrade.indexMismatch);
  if (failed.length > 0 && (indexMismatch || !item || RANK[item.level] < RANK.warn)) {
    const failures = indexMismatch
      ? [indexMismatch, ...failed.filter((line) => line !== indexMismatch).slice(0, 2)]
      : failed.slice(0, 3);
    const details = indexMismatch
      ? lastCheck?.level === "error"
        ? [lastCheck.summary, ...lastCheck.details].filter(Boolean)
        : []
      : state;
    return {
      ...base,
      level: indexMismatch && lastCheck?.level === "error" ? "error" : "warn",
      statusLabel:
        steps > 0 ? t("Update not finished · {done} of {steps}", counts) : t("Update not finished"),
      summary: t(
        "A step of the update did not work. Ether keeps trying it, and everything keeps working meanwhile.",
      ),
      details: [...failures, ...details],
      note: t("If this does not clear up, report it with the details shown here."),
    };
  }
  if (item && item.level !== "ok") return item;
  return {
    ...base,
    level: "ok",
    statusLabel:
      steps > 0 ? t("Finishing update · {done} of {steps}", counts) : t("Finishing update"),
    summary:
      steps > 0
        ? t(
            "Finishing the update in the background: {done} of {steps} steps done. Everything keeps working.",
            counts,
          )
        : t("Finishing the update in the background. Everything keeps working."),
    details: state,
  };
}

/**
 * What the update finishing in the background is doing now, from the
 * "step" of the database status: plain words, with the index or table (or,
 * without one, the step) it works on as the technical name.
 */
export function upgradeStep(v: unknown): HealthStep | null {
  if (!isPlainObject(v)) return null;
  const viewersUntil = parseTime(v.waitingViewersUntil);
  if (viewersUntil) {
    const time = formatClockTime(viewersUntil);
    return { label: t("Waits until nobody is watching, {time} at the latest", { time }) };
  }
  const label = upgradeActivityLabel(str(v.activity));
  if (!label) return null;
  const name = str(v.index) || str(v.table) || str(v.migration);
  const step: HealthStep = name ? { label, name } : { label };
  const progress = isPlainObject(v.progress) ? v.progress : {};
  const rows = num(progress.rowsDone);
  const total = num(progress.estimatedRows);
  const chunks = num(progress.chunks);
  if (rows > 0) {
    const done = formatNumber(rows, 0);
    if (progress.sinceOpen === true)
      step.progress = t("{done} rows processed since startup", { done });
    else if (total > rows) {
      const fraction = Math.floor((rows / total) * 100) / 100;
      step.percent = t("About {percent} complete", { percent: formatPercent(fraction) });
      step.progress = t("{done} of about {total} rows processed", {
        done,
        total: formatNumber(total, 0),
      });
    } else step.progress = t("{done} rows processed", { done });
  } else if (chunks > 0) {
    step.progress = tn(chunks, "{count} batch committed", "{count} batches committed");
  }
  const eta = num(progress.etaSeconds);
  const last = parseTime(progress.lastCommit);
  const elapsed = num(v.elapsedSeconds);
  if (v.waitingWAL === true) step.timing = t("Waiting for database writes to settle");
  else if (eta > 0)
    step.timing = t("About {time} left for this step", { time: upgradeDuration(eta) });
  else if (last) step.timing = t("Last advanced {time}", { time: relativeTime(last) });
  else if (elapsed >= 60)
    step.timing = t("Current work started {time} ago", { time: upgradeDuration(elapsed) });
  return step;
}

/** Why an old SQLite file is larger than what is in it, from "shrink" of the database status. */
export function databaseShrink(v: unknown): string {
  const shrink = isPlainObject(v) && isPlainObject(v.shrink) ? v.shrink : {};
  const size = formatBytes(shrink.reclaimableBytes);
  const need = formatBytes(shrink.needBytes);
  switch (shrink.state) {
    case "waiting":
      return t(
        "This file could be {size} smaller. Ether shrinks it by itself at night when nobody uses the server.",
        { size },
      );
    case "disk":
      return t(
        "This file could be {size} smaller. Ether needs {need} free on this drive for that, and then does it by itself.",
        { size, need },
      );
    case "temp":
      return t(
        "This file could be {size} smaller. Ether needs {need} free in the temporary folder for that, and then does it by itself.",
        { size, need },
      );
    case "busy":
      return t(
        "This file could be {size} smaller. Ether has tried on {days} nights, but the server was in use each time. It keeps trying.",
        { size, days: formatNumber(num(shrink.days), 0) },
      );
  }
  return "";
}

function upgradeDuration(seconds: number): string {
  const value = (unit: Intl.NumberFormatOptions["unit"], count: number) =>
    new Intl.NumberFormat(getLocale(), { style: "unit", unit, unitDisplay: "short" }).format(count);
  if (seconds >= 86400) return value("day", Math.round(seconds / 86400));
  if (seconds >= 3600) return value("hour", Math.round(seconds / 3600));
  if (seconds >= 60) return value("minute", Math.round(seconds / 60));
  return value("second", Math.round(seconds));
}

function upgradeActivityLabel(activity: string): string {
  switch (activity) {
    case "snapshot":
      return t("Saving a copy of the database from before the update");
    case "waiting_backup":
      return t("Waiting for the backup to finish");
    case "waiting_read":
      return t("Waiting for the database");
    case "index":
      return t("Building a lookup index");
    case "index_drop":
      return t("Removing a lookup index that is no longer used");
    case "table_rebuild":
      return t("Rebuilding a large table");
    case "backfill":
      return t("Updating stored data");
    case "migration":
      return t("Changing how data is stored");
    case "repair":
      return t("Tidying up after the update");
    default:
      return "";
  }
}

/**
 * While Ether rebuilds database indexes of its own that went missing (an
 * owner may have dropped them as unused), the line says which one, or that
 * the rebuild waits for other index or schema work on the database. A build
 * that failed is a warning: Ether tries it again at the next database check
 * (the scheduled one, or Check again on the Database page), on either
 * engine. A clustered server shows no Check again and only the leader runs
 * the scheduled check, so its line says that instead. Neither replaces a
 * line that reports a problem of its own.
 */
function withIndexRepair(item: HealthItem | null, v: Record<string, unknown>): HealthItem | null {
  const repair = isPlainObject(v.indexRepair) ? v.indexRepair : null;
  if (!repair || (item && RANK[item.level] >= RANK.warn)) return item;
  const missing = num(repair.missing);
  const name = str(repair.rebuilding);
  const failed = str(repair.failed);
  const base = {
    id: "database" as const,
    label: t("Database"),
    href: item?.href ?? "/maintenance/database",
  };
  const state = item ? [item.summary, ...item.details].filter(Boolean) : [];
  if (failed)
    return {
      ...base,
      level: "warn",
      statusLabel: t("Could not rebuild a missing index"),
      summary:
        v.clustered === true
          ? t(
              "Ether could not rebuild a missing database index. The cluster leader tries again at its next scheduled database check. Everything keeps working meanwhile.",
            )
          : t(
              "Ether could not rebuild a missing database index. It tries again at the next database check, or when you choose Check again on the Database page. Everything keeps working meanwhile.",
            ),
      details: [failed, ...state],
      note: t("If this does not clear up, report it with the details shown here."),
    };
  if (!name && repair.queued === true)
    return {
      ...base,
      level: "ok",
      statusLabel: t("Waiting to rebuild missing indexes"),
      summary: tn(
        missing,
        "{count} database index is missing. Ether waits for other index or schema work on the database to finish before rebuilding it, and the next database check tries again too. Some things may be slower until then.",
        "{count} database indexes are missing. Ether waits for other index or schema work on the database to finish before rebuilding them, and the next database check tries again too. Some things may be slower until then.",
      ),
      details: state,
    };
  return {
    ...base,
    level: "ok",
    statusLabel: name
      ? t("Rebuilding a missing index ({name})", { name })
      : t("Rebuilding missing indexes"),
    summary: tn(
      missing,
      "{count} database index was missing. Ether is rebuilding it in the background, and some things may be slower until it finishes.",
      "{count} database indexes were missing. Ether is rebuilding them in the background, and some things may be slower until it finishes.",
    ),
    details: state,
  };
}

function databaseState(v: Record<string, unknown>, now: Date): HealthItem | null {
  const base = { id: "database" as const, label: t("Database"), href: "/maintenance/database" };
  if (v.clustered === true) {
    const held = num(v.held);
    if (v.state === "degraded")
      return {
        ...base,
        href: "/cluster",
        level: "error",
        summary: t("Shared database unreachable"),
        details: [str(v.message), str(v.lastError)].filter(Boolean),
      };
    if (v.state === "recovering")
      return {
        ...base,
        href: "/cluster",
        level: "warn",
        summary: tn(held, "Writing {count} held update", "Writing {count} held updates"),
        details: [],
      };
    return {
      ...base,
      href: "/cluster",
      level: v.state === "ok" && v.reachable === true ? "ok" : "unknown",
      summary:
        v.state === "ok" && v.reachable === true
          ? t("Shared PostgreSQL database reachable")
          : t("Not reported"),
      details: [],
    };
  }
  if (v.engine === "postgres") {
    const reachable = v.reachable === true;
    return {
      ...base,
      level: !reachable ? "error" : v.state === "recovering" ? "warn" : "ok",
      summary: !reachable ? t("Database unavailable") : t("PostgreSQL is reachable"),
      details: [str(v.message)].filter(Boolean),
    };
  }
  // Wait for an integrity observation before adding a health item.
  const integrity = isPlainObject(v.integrity) ? v.integrity : null;
  if (!integrity) return null;
  const checked = parseTime(integrity.checked);
  if (integrity.skipped === true || !checked || typeof integrity.ok !== "boolean")
    return { ...base, level: "unknown", summary: t("Not checked"), details: [] };
  if (integrity.ok === true)
    return {
      ...base,
      level: "ok",
      summary: t("No damage found · checked {when}", { when: relativeTime(checked, now) }),
      details: [],
    };
  const findings = Array.isArray(integrity.findings)
    ? integrity.findings.filter((f): f is string => typeof f === "string").slice(0, 3)
    : [];
  return {
    ...base,
    level: "error",
    summary: t("The last database check found an issue"),
    details: findings,
  };
}

/**
 * The data folder's filesystem from the "storage" status section (#305).
 * Only safe mode is a row: a filesystem Ether trusts has nothing to say.
 */
export function storageHealth(v: unknown): HealthItem | null {
  if (!isPlainObject(v) || v.trust !== "safe-mode") return null;
  const type = str(v.type);
  const path = str(v.path);
  const why =
    v.reasonKind === "network"
      ? t("It is a network share, so Ether can't tell when a crashed run has let go of its files.")
      : t(
          "It failed Ether's startup check, so Ether can't tell when a crashed run has let go of its files.",
        );
  const fixes: Record<string, string> = {
    unraid: t(
      "Map /config to the pool or disk path, for example /mnt/cache/appdata/ether, not /mnt/user.",
    ),
    "docker-desktop": t(
      "Use a Docker named volume for /config instead of a folder from your computer.",
    ),
    network: t("Move the data folder to a disk in this machine."),
    fuse: t("Move the data folder to a disk in this machine."),
  };
  return {
    id: "storage",
    label: t("Data folder"),
    href: "/cache",
    level: "warn",
    summary: t("Cache cleanup is in safe mode: {path} is on {type}", { path, type }),
    note:
      fixes[str(v.fixKind)] ??
      t("Move the data folder to a local disk (ext4, XFS, Btrfs, ZFS, f2fs, bcachefs or NTFS)."),
    details: [
      why,
      t(
        "Files left by a crash are kept for 10 minutes before they are cleaned up. Everything else works normally.",
      ),
      str(v.reason),
    ].filter(Boolean),
  };
}

/** One Plex row until the server is claimed. The certificate check is the same missing sign-in. */
function plexConnectionHealth(remote: unknown, now: Date): HealthItem[] {
  if (isPlainObject(remote) && remote.claimed === false) {
    return [
      toSetUp({
        id: "remote",
        label: t("Plex"),
        href: "/apps/plex/account",
        level: "error",
        summary: t("Sign in to finish connecting"),
        details: [t("Plex is on, and this server is not claimed yet.")],
      }),
    ];
  }
  return [remoteHealth(remote), plexDirectHealth(remote, now)];
}

/**
 * Image hosts whose recent fetches all failed. Cached artwork keeps showing,
 * so a blocked host otherwise only shows as new posters staying blank.
 */
export function artworkHealth(v: unknown): HealthItem | null {
  if (!isPlainObject(v) || !Array.isArray(v.failing)) return null;
  const hosts = v.failing.filter(isPlainObject).filter((h) => str(h.host));
  if (hosts.length === 0) return null;
  const hostLabel = (h: Record<string, unknown>) =>
    str(h.plugin)
      ? t("{name}: {reason}", { name: str(h.plugin), reason: str(h.host) })
      : str(h.host);
  const reason = t("Images can't be fetched from {hosts}", {
    hosts: hosts.map(hostLabel).join(", "),
  });
  const name = str(v.node);
  return {
    id: "artwork",
    label: t("Artwork"),
    href: "/metadata",
    level: "warn",
    summary: name ? t("{name}: {reason}", { name, reason }) : reason,
    note: t("New posters stay blank until Ether can reach the host. Cached images still show."),
    details: hosts.map((h) =>
      str(h.loopback) && !str(h.plugin)
        ? t(
            "{host} resolves to {address}, this server itself. Check the DNS this server uses (a VPN, an ad blocker or a DNS filter).",
            { host: str(h.host), address: str(h.loopback) },
          )
        : t("{host}: {error}", { host: hostLabel(h), error: str(h.lastError) }),
    ),
  };
}

/** Missing pre-seeded web clients when ETHER_CLIENTS_DIR is read-only. */
export function clientsHealth(v: unknown): HealthItem | null {
  if (!isPlainObject(v) || v.readOnly !== true) return null;
  const vela = isPlainObject(v.vela) ? v.vela : null;
  const jf = isPlainObject(v.jellyfinWeb) ? v.jellyfinWeb : null;
  const velaMissing = vela?.missing === true;
  const jfMissing = jf?.missing === true;
  if (!velaMissing && !jfMissing) return null;
  const envVar = str(v.variable) || "ETHER_CLIENTS_DIR";
  const details: string[] = [];
  if (velaMissing) {
    details.push(
      t("Expected {path} in the read-only {name} directory. Automatic downloads are disabled.", {
        path: str(vela?.expected) || "vela/index.html",
        name: envVar,
      }),
    );
  }
  if (jfMissing) {
    details.push(
      t("Expected {path} in the read-only {name} directory. Automatic downloads are disabled.", {
        path: str(jf?.expected) || "jellyfin-web",
        name: envVar,
      }),
    );
  }
  const summary =
    velaMissing && jfMissing
      ? t("Vela and Jellyfin Web are missing from {name}", { name: envVar })
      : velaMissing
        ? t("Vela is missing from {name}", { name: envVar })
        : t("Jellyfin Web is missing from {name}", { name: envVar });
  return {
    id: "clients",
    label: t("Web clients"),
    level: "warn",
    statusLabel: t("Needs attention"),
    summary,
    details,
    href:
      velaMissing && !jfMissing
        ? "/apps/vela"
        : jfMissing && !velaMissing
          ? "/apps/jellyfin"
          : "/apps",
  };
}

export function computeHealth(
  sections: Record<string, unknown> | undefined,
  now = new Date(),
  opts?: { plexEnabled?: boolean; configWarnings?: FieldError[] | null },
): HealthItem[] {
  const s = sections ?? {};
  const plexOn = opts?.plexEnabled !== false;
  const items: HealthItem[] = [
    usenetHealth(s.providers, s.debrid, s.indexers, s["own-media"]),
    indexersHealth(
      s.indexers,
      s.debrid,
      now,
      hasOwnMedia(s["own-media"]) && noneEnabled(s.providers) && !debridOn(s.debrid),
    ),
    cacheHealth(s.cache),
    catalogHealth(s.catalog, now),
    databaseHealth(s.database, now),
    storageHealth(s.storage),
    clientsHealth(s.clients),
    artworkHealth(s.artwork),
    ...(plexOn ? plexConnectionHealth(s.remote, now) : []),
  ].filter((item): item is HealthItem => item !== null);
  const transcode = transcodeHealth(s.hwaccel);
  if (transcode) items.push(transcode);
  if (opts?.configWarnings?.length) {
    const index = settingsIndex();
    const problems = opts.configWarnings.map((problem) => ({
      ...configFieldTarget(problem.field, index, problem.item),
      message: configFieldMessage(problem),
    }));
    items.push({
      id: "configuration",
      label: t("Settings"),
      level: "warn",
      summary: t("Saved settings need attention"),
      details: problems.map(({ label, message }) => `${label} — ${message}`),
      href: problems.find(({ href }) => href)?.href ?? "/server",
    });
  }
  return items;
}

// ---- Now playing --------------------------------------------------------------

export interface NowPlaying {
  node?: string;
  processor?: string;
  cluster?: {
    source: string;
    encoder: string;
    delivery: string;
    recovery?: string;
    recovering: boolean;
  };
  protocol: string;
  id: string;
  key: string;
  title: string;
  isLive: boolean;
  channelId: string;
  channelName: string;
  channelNumber: string;
  liveProvider?: LiveProviderInfo;
  previousLiveProvider?: LiveProviderIdentity;
  userId?: number;
  user: string;
  device: string;
  product: string;
  platform?: string;
  decision: string;
  decisionReason: string;
  qualityFallback?: string;
  /** Whether the current decision copies each stream; a remux with audioCopy false is transcoding only the audio. */
  videoCopy: boolean;
  audioCopy: boolean;
  audioEffects?: number;
  remote: boolean;
  bytesServed: number;
  size: number;
  /** 0..1 of the file downloaded ahead of the reader. */
  buffered: number;
  speedBps: number;
  startedAt: Date | null;
  pausedAt?: Date | null;
  durationMs: number;
  /** 0..1 when the server reports a playback position, else null. */
  progress: number | null;
  release: string;
  releaseId?: string;
  /** Where the release streams from: "Usenet" or a debrid service such as "Real-Debrid". */
  origin: string;
  /** Media bytes the source has served this session. */
  sourceServedBytes?: number;
  /** Of sourceServedBytes, the bytes that came from the cache instead of the origin. */
  sourceCachedBytes?: number;
  failovers: number;
  /** The client's address, when the server reports it. */
  ip: string;
  /** Server-computed explanation for local-vs-remote classification, e.g. "Home network (source 192.168.3.10)". */
  networkReason?: string;
  /** Delivered bitrate now (or the encode's target), kbps; 0 when unknown. */
  bitrateKbps: number;
  /** Dynamic bitrate cap applied to this stream in kbps, when constrained by a shared budget. */
  bitrateCapKbps?: number;
  /** Source of the bitrate cap, e.g. "upload_budget". */
  bitrateCapSource?: string;
  /** Overall bitrate of the source media in kbps, when probed or derivable. */
  sourceKbps?: number;
  /** Short human descriptions, e.g. "HEVC 2160p HDR10" → "H.264 1080p SDR". */
  sourceVideo: string;
  outputVideo: string;
  sourceAudio: string;
  outputAudio: string;
  container: string;
  /** Catalogue key for artwork, when known. */
  ratingKey: number;
  /** Selected subtitle, e.g. "English SRT" or "English PGS (burned)". */
  subtitle: string;
  /** Shared server liveness classification: "playing", "paused", or "away". */
  liveness?: string;
  /** Last client-reported timeline state: "playing", "paused", or "stopped". */
  viewerState?: string;
  /** True only when the client explicitly reported paused. */
  paused?: boolean;
  /** True when a long pause released conversion resources. */
  resourcesReleased?: boolean;
  /** Active encoder lifecycle phase when transcoding (e.g. "starting", "running", "finished"). */
  encoderPhase?: string;
  /** True when the server reports a stalled or recovering transcode. */
  transcodeStalled?: boolean;
  /** Viewer-experience accounting on the live session, when playback was requested. */
  startMs?: number | null;
  bufferEvents?: number | null;
  bufferMs?: number | null;
}

function pick(o: Record<string, unknown>, ...keys: string[]): unknown {
  for (const k of keys) if (o[k] !== undefined && o[k] !== null) return o[k];
  return undefined;
}

export function playbackOriginLabel(origin: string): string {
  switch (origin) {
    case "Local file":
      return t("Local file");
    case "Usenet":
      return t("Usenet");
    case "Debrid":
      return t("Debrid");
    default:
      return origin;
  }
}

/** The session's source, with the share of what it has read so far that came
 * from the cache (stored earlier, or downloaded for another viewer of the same
 * file) instead of from the source itself. */
export function playbackSourceLabel(origin: string, servedBytes = 0, cachedBytes = 0): string {
  const name = playbackOriginLabel(origin);
  if (!name || servedBytes <= 0 || cachedBytes <= 0) return name;
  const percent = Math.min(100, Math.round((cachedBytes / servedBytes) * 100));
  if (percent < 1) return name;
  return t("{source} · {percent}% from cache", { source: name, percent });
}

/** Sessions come from playback.Sessions() (Go field names, no JSON tags); accept camelCase too. */
export function normalizeSessions(v: unknown): NowPlaying[] {
  if (!Array.isArray(v)) return [];
  return v.filter(isPlainObject).map((s) => {
    const info = (pick(s, "Info", "info") ?? {}) as Record<string, unknown>;
    const client = (pick(s, "Client", "client") ?? {}) as Record<string, unknown>;
    const channel = pick(s, "liveChannel", "LiveChannel");
    const liveChannel = isPlainObject(channel) ? channel : null;
    const resolution = (pick(s, "Resolution", "resolution") ?? {}) as Record<string, unknown>;
    const releaseObj = pick(resolution, "release", "Release");
    const release = isPlainObject(releaseObj) ? releaseObj : {};
    const source = isPlainObject(s.playbackSource) ? s.playbackSource : null;
    const expObj = pick(s, "experience", "Experience");
    const exp =
      isPlainObject(expObj) && pick(expObj, "requested", "Requested") === true ? expObj : null;
    const expPictured = exp ? pick(exp, "pictured", "Pictured") === true : false;
    const expStartNs = exp ? num(pick(exp, "startTime", "StartTime")) : -1;
    const startMs = exp
      ? expPictured && expStartNs >= 0
        ? Math.round(expStartNs / 1e6)
        : null
      : undefined;
    const bufferEvents = exp ? num(pick(exp, "bufferEvents", "BufferEvents")) : undefined;
    const bufferMs = exp ? Math.round(num(pick(exp, "buffering", "Buffering")) / 1e6) : undefined;
    const durationNs = num(pick(info, "duration", "Duration"));
    const offsetMs = pick(s, "viewOffset", "ViewOffset", "positionMs", "PositionMs");
    const durationMs = durationNs / 1e6;
    const explicit = pick(s, "progress", "Progress");
    let progress: number | null = null;
    if (typeof explicit === "number" && Number.isFinite(explicit))
      progress = Math.max(0, Math.min(1, explicit));
    else if (typeof offsetMs === "number" && Number.isFinite(offsetMs) && durationMs > 0)
      progress = Math.max(0, Math.min(1, offsetMs / durationMs));
    const size = num(pick(info, "size", "Size"));
    const infoBitrateKbps = num(pick(info, "bitrateKbps", "BitrateKbps"));
    const sourceKbps =
      infoBitrateKbps > 0
        ? infoBitrateKbps
        : size > 0 && durationMs > 0
          ? Math.round((size * 8) / durationMs)
          : 0;
    const bufferedBytes = num(pick(s, "BufferedBytes", "bufferedBytes"));
    const bufferedUntilNs = num(pick(s, "BufferedUntil", "bufferedUntil"));
    let buffered = 0;
    if (bufferedUntilNs > 0 && durationMs > 0)
      buffered = Math.min(1, bufferedUntilNs / 1e6 / durationMs);
    else if (size > 0 && bufferedBytes > 0)
      buffered = Math.min(1, (progress ?? 0) + bufferedBytes / size);
    const userId = num(pick(s, "UserID", "userId"));
    const platform = str(pick(client, "platform", "Platform"));
    const liveness = str(pick(s, "liveness", "Liveness"));
    const viewerState = str(pick(s, "viewerState", "ViewerState"));
    const paused = liveness === "paused" || (!liveness && viewerState === "paused");
    const encoder = isPlainObject(s.encoder) ? s.encoder : null;
    const encoderPhase = encoder
      ? str(pick(encoder, "phase", "Phase"))
          .trim()
          .toLowerCase()
      : "";
    const encoderRecoveryReason = encoder
      ? str(pick(encoder, "recoveryReason", "RecoveryReason")).trim()
      : "";
    const encoderRunwayRaw = encoder ? pick(encoder, "runway", "Runway") : undefined;
    const encoderRunway =
      typeof encoderRunwayRaw === "number" && Number.isFinite(encoderRunwayRaw)
        ? encoderRunwayRaw
        : undefined;
    const transcodeStalled = Boolean(
      encoderRecoveryReason ||
      (encoderPhase && encoderPhase !== "running" && encoderPhase !== "finished") ||
      (encoderRunway !== undefined && encoderRunway <= 0 && encoderPhase !== "finished"),
    );
    return {
      node: str(s.node),
      processor: isPlainObject(s.encoder) ? str(s.encoder.processor) : undefined,
      protocol: str(pick(client, "protocol", "Protocol")) || "plex",
      id: str(pick(s, "ID", "id")),
      key: String(pick(s, "Key", "key") ?? ""),
      title: str(pick(s, "TitleName", "titleName", "title")) || t("Untitled"),
      isLive: liveChannel !== null,
      channelId: liveChannel ? str(pick(liveChannel, "id", "ID")).trim() : "",
      channelName: liveChannel ? str(pick(liveChannel, "name", "Name")).trim() : "",
      channelNumber: liveChannel ? str(pick(liveChannel, "number", "Number")).trim() : "",
      liveProvider: readLiveProvider(liveChannel?.provider),
      previousLiveProvider: readLiveProvider(liveChannel?.previousProvider),
      ...(userId ? { userId } : {}),
      user: str(pick(s, "Username", "username")) || t("Someone"),
      device:
        str(pick(client, "deviceName", "device")) ||
        str(pick(client, "product")) ||
        t("Unknown device"),
      product: str(pick(client, "product")),
      ...(platform ? { platform } : {}),
      decision: str(pick(s, "Decision", "decision")),
      decisionReason: str(pick(s, "decisionReason", "DecisionReason")),
      qualityFallback: str(pick(s, "qualityFallback", "QualityFallback")),
      videoCopy: pick(s, "decisionVideoCopy", "DecisionVideoCopy") === true,
      audioCopy: pick(s, "decisionAudioCopy", "DecisionAudioCopy") === true,
      audioEffects: num(s.audioEffects),
      remote: pick(client, "remote", "Remote") === true,
      bytesServed: num(pick(s, "BytesServed", "bytesServed")),
      size,
      buffered,
      speedBps: num(pick(s, "SpeedBps", "speedBps")),
      startedAt: parseTime(pick(s, "StartedAt", "startedAt")),
      pausedAt: parseTime(pick(s, "pausedAt", "PausedAt", "lastActionAt", "LastActionAt")),
      durationMs,
      progress,
      releaseId: str(source?.releaseId) || str(pick(release, "id", "ID")) || undefined,
      release: source
        ? str(source.releaseName)
        : str(pick(release, "name", "Name")) || str(pick(s, "release", "Release")),
      origin: source ? str(source.sourceOrigin) : str(pick(s, "origin", "Origin")),
      sourceServedBytes: num(pick(s, "sourceServedBytes", "SourceServedBytes")),
      sourceCachedBytes: num(pick(s, "sourceCachedBytes", "SourceCachedBytes")),
      failovers: num(pick(s, "Failovers", "failovers")),
      ip:
        str(pick(s, "ip", "IP", "Ip")) ||
        str(pick(client, "clientIp", "ClientIP", "ip", "address")),
      ...(str(pick(s, "networkReason", "NetworkReason"))
        ? { networkReason: str(pick(s, "networkReason", "NetworkReason")) }
        : {}),
      bitrateKbps: num(pick(s, "bitrateKbps", "BitrateKbps")),
      ...(num(pick(s, "bitrateCapKbps", "BitrateCapKbps")) > 0
        ? { bitrateCapKbps: num(pick(s, "bitrateCapKbps", "BitrateCapKbps")) }
        : {}),
      ...(str(pick(s, "bitrateCapSource", "BitrateCapSource"))
        ? { bitrateCapSource: str(pick(s, "bitrateCapSource", "BitrateCapSource")) }
        : {}),
      ...(sourceKbps ? { sourceKbps } : {}),
      sourceVideo: str(pick(s, "sourceVideo", "SourceVideo")),
      outputVideo: str(pick(s, "outputVideo", "OutputVideo")),
      sourceAudio: str(pick(s, "sourceAudio", "SourceAudio")),
      outputAudio: str(pick(s, "outputAudio", "OutputAudio")),
      container: str(pick(s, "container", "Container")),
      ratingKey: num(pick(s, "ratingKey", "RatingKey")),
      subtitle: str(pick(s, "subtitle", "Subtitle")),
      ...(liveness ? { liveness } : {}),
      ...(viewerState ? { viewerState } : {}),
      ...(paused ? { paused } : {}),
      ...(encoderPhase === "released" ? { resourcesReleased: true } : {}),
      ...(encoderPhase ? { encoderPhase } : {}),
      ...(transcodeStalled ? { transcodeStalled: true } : {}),
      ...(exp ? { startMs, bufferEvents, bufferMs } : {}),
    };
  });
}

/** True when a paused session has had no viewer action for 10 minutes ("away"). */
export function isAwaySession(s: Pick<NowPlaying, "liveness">): boolean {
  return s.liveness === "away";
}

/** True only when the session is explicitly paused under the shared server liveness rule. */
export function isPausedSession(
  s: Pick<NowPlaying, "paused" | "liveness" | "viewerState">,
): boolean {
  return (
    s.paused === true || s.liveness === "paused" || (!s.liveness && s.viewerState === "paused")
  );
}

export function isPlayingSession(
  s: Pick<NowPlaying, "paused" | "liveness" | "viewerState">,
): boolean {
  return s.liveness ? s.liveness === "playing" : !isPausedSession(s);
}

export function reservationLabel(s: Pick<NowPlaying, "liveness" | "protocol">): string {
  if (s.liveness === "starting") return t("Starting");
  if (s.liveness !== "open") return "";
  return s.protocol === "webdav" ? t("Files (WebDAV)") : t("Open");
}

/** Selected channel, independent of the programme title. */
export type LiveProviderIdentity = {
  sourceName: string;
  loginLabel?: string;
  loginNumber?: number;
};
export type LiveProviderInfo = LiveProviderIdentity & { localInUse?: number; loginLimit?: number };

function readLiveProvider(value: unknown): LiveProviderInfo | undefined {
  if (!isPlainObject(value) || typeof value.sourceName !== "string" || !value.sourceName) return;
  return {
    sourceName: value.sourceName,
    loginLabel: str(value.loginLabel),
    loginNumber: num(value.loginNumber),
    localInUse: typeof value.localInUse === "number" ? value.localInUse : undefined,
    loginLimit: num(value.loginLimit),
  };
}

export function channelLabel(s: Pick<NowPlaying, "channelName" | "channelNumber">): string {
  return [s.channelNumber, s.channelName].filter(Boolean).join(" · ");
}

/**
 * Chip label for a now-playing decision. The server reports the delivery
 * that is actually running: "directplay" (original file), "copy" (remux /
 * direct stream) or "transcode". A remux that copies the video but
 * re-encodes the audio is transcoding only the audio. Anything else,
 * including no decision yet, is still starting.
 */
export function decisionLabel(s: Pick<NowPlaying, "decision" | "videoCopy" | "audioCopy">): string {
  const audioOnly = s.videoCopy && !s.audioCopy;
  switch (s.decision) {
    case "directplay":
      return t("Direct play");
    case "copy":
      return audioOnly ? t("Transcoding (audio)") : t("Direct stream");
    case "transcode":
      return audioOnly ? t("Transcoding (audio)") : t("Transcoding");
    default:
      return t("Starting");
  }
}
