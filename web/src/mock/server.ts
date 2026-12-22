import { createMetadataEpisodeOrders, mockEpisodeGroups } from "./metadataEpisodeOrders";
import type { DatabaseAttempt } from "../lib/database";
import type { ViewerContact } from "../lib/contact";
import qrcode from "qrcode-generator";
import { ADMIN_ROUTES, type AdminsMember, type AdminsRole } from "../lib/admins";
import { t } from "../i18n";
import collectionSourceDescriptors from "./extend/descriptors/collections.json";
import type { TraktProgress, TraktStatus } from "../pages/viewers/sections/ViewerTrakt";
import {
  recommendationPerformance,
  recommendationPerformanceDetail,
} from "./recommendation-performance";
import type {
  EpisodeOrder,
  EpisodeOrderDetails,
  MetadataEndpoints,
  MetadataSource,
} from "../lib/metadataSources";
import { interpretDemo } from "./catalogInterpret";
import { indexerUsage, infrastructure, saveCost, sourceHistory } from "./source-stats";
import type { SeasonInput, EpisodeInput } from "../pages/libraries/browser/ManualEpisodes";
import type { AttachedSource } from "../pages/libraries/browser/CreateTitleDrawer";
import {
  initialFields,
  type Fields,
  type ManualType,
} from "../pages/libraries/browser/ManualTitleFields";
import { matchesCatalogFilter } from "./catalogFilter";
import { createOnAirMock } from "./onair";
import { createVelaSkinsMock } from "./velaSkins";
import type { OwnerAPIToken } from "../pages/viewers/OwnerAPITokens";
/**
 * In-memory fake of the Ether admin API. Used by `vite --mode mock` and by the
 * tests; never shipped. It evaluates collection rules against a generated
 * catalogue and builds context-aware Home rows so every screen behaves
 * realistically offline.
 */
import { createPrerollsMock } from "./prerolls";
import { createVelaBrandingMock, VELA_SETTINGS_SCHEMA } from "./velaBranding";
import type {
  ActivityDay,
  AddonCatalogImportRequest,
  AddonCatalogPreview,
  AddonCatalogPreviewItem,
  AddonCatalogSubscription,
  AddonImportNameMode,
  CollectionSpec,
  CollectionOrder,
  CollectionUsage,
  Rule,
  Source,
  TasteOverride,
  TasteProfile,
  TitleCard,
  Viewer,
} from "../lib/contract";
import { createLibraryTabsMock } from "./libraryTabs";
import { createPagesMock } from "./pages";
import { normalizeSpec } from "../lib/rules";
import { resolutionGroups } from "../lib/qualityRanking";
import type {
  Bootstrap,
  LLMProvider,
  LoadSample,
  SystemLoad,
  ClusterLiveTV,
  ClusterNode,
  ClusterControl,
  ClusterControlRequest,
  ClusterStatus,
  EtherConfig,
  EtherUser,
  JoinTokenInfo,
  LogEntry,
  Indexer,
  IndexerOrder,
  PluginIndexerRow,
} from "../lib/types";
import {
  COLLECTIONS,
  GENRES,
  KEYWORDS,
  NETWORKS,
  PEOPLE,
  PROVIDERS,
  STUDIOS,
  avatarFor,
  buildCatalog,
  card,
  hash,
  posterFor,
  collectionPosterFor,
  type FakeTitle,
} from "./data";
import { createMediuxMock } from "./mediux";
import { createMetadataMock } from "./metadata";
import { createExperienceMock, mockViewerConnectionFallback } from "./experience";
import { createMaintenance } from "./maintenance";
import { createProblemsMock, windowsMappedCacheError } from "./problems";
import { createOpsMock, UNREACHABLE } from "./ops";
import { createReleaseConsoleMock } from "./releases";
import { createQualityMock } from "./quality";
import { createSitesMock } from "./sites";
import { createTrashMock } from "./trash";
import { createCacheMock } from "./cache";
import { createKeptCopyMock, type KeptCopyScene } from "./keptCopy";
import { createKeptRequestsMock } from "./keptRequests";
import type { KeptProfileUse } from "../lib/keptProfiles";
import { KEPT_LIST_COLLECTION, createKeptListsMock, type KeptListScene } from "./keptLists";
import { createCalendarMock } from "./calendar";
import { createFlowsMock } from "./flows";
import { createLiveTVMock } from "./livetv";
import configDefaults from "../test/fixtures/config-defaults.json";
import { createExtendMock } from "./extend";
import { bookSetupCopy, bookSetupSteps } from "./plugin-setup";
import { createLocalFoldersMock } from "./localFolders";
import { TEMPLATE_BUNDLES, TEMPLATES } from "./templates";
import { NOT_RATED, RATING_LEVELS, canonicalRating } from "../lib/contentRatings";

/** A few other boards' labels per level, as the server lists them. */
const MOCK_EQUIVALENTS: Record<string, string[]> = {
  G: ["gb/U", "ca/G", "de/0", "br/L"],
  PG: ["gb/PG", "ca/PG", "de/6", "se/7", "br/10"],
  "PG-13": ["gb/12A", "ca/14A", "de/12"],
  R: ["gb/15", "ca/18A", "de/16"],
  "NC-17": ["gb/18", "de/18"],
};

const NOW = () => new Date();

export interface FakeOptions {
  viewerPortal?: boolean;
  watchTogether?: "open" | "empty" | "off";
  household?: string;
  ownerContact?: boolean;
  arrDemo?: boolean;
  manualTitles?: boolean;
  /** Owner-installed Vela client; absent by default. */
  velaInstalled?: boolean;
  velaDistribution?: "installing" | "rollback";
  liveTVEmpty?: boolean;
  onAirLayout?: string;
  capabilityOverrides?: Array<Record<string, unknown>>;
  /** Override /status/hwaccel and dashboard.sections.hwaccel for OS/GPU tests. */
  hwaccel?: Record<string, unknown>;
  bootstrap?: Partial<Bootstrap>;
  collectionBulkDemo?: boolean;
  collectionRowsDemo?: boolean;
  collectionBuildDemo?: boolean;
  /** Lists whose titles are kept, with a collection to keep. */
  keptLists?: KeptListScene;
  /** The copy of a kept film or episode. */
  keptCopy?: KeptCopyScene;
  /** What is kept with each profile. Without it nothing is kept. */
  keptProfiles?: KeptProfileUse[];
  collectionMemberDemo?: boolean;
  /** Preview the one-time release notes drawer after an update. */
  whatsNew?: boolean;
  /** Preview an update status in the header and Maintenance › Updates. */
  updateState?: "available" | "none" | "downloading" | "applying" | "waiting-for-idle";
  /** Artificial latency for realism in the browser; 0 in tests. */
  latencyMs?: number;
  fastUsenetSpeed?: boolean;
  /** Serve as a node of a three-node PostgreSQL cluster instead of a standalone server. */
  cluster?: boolean;
  clusterFollower?: boolean;
  liveTVWorker?: string | null;
  clusterSetupFailed?: boolean;
  databaseMove?: string;
  /** Pin the server in a startup state (see mock/ops.ts), e.g. "migrating" or "failed:database_corrupt". */
  startup?: string;
  /** Milliseconds per step of a simulated restart or restore. */
  opsPace?: number;
  /** Viewers watching, for the restart and restore drawers. */
  viewers?: number;
  /** The cache storage changed and needs a restart. */
  cacheRestart?: boolean;
  windowsCache?: boolean;
  nasError?: string;
  cacheFolderFallback?: boolean;
  /** Report a damaged SQLite database in the health checklist. */
  damagedDatabase?: boolean;
  /** Report an update that is still finishing in the background. */
  upgradingDatabase?: boolean;
  /** With upgradingDatabase: a step of that update did not work and is being tried again. */
  upgradeStepFailed?: boolean;
  upgradeProgress?: boolean;
  /** With upgradingDatabase: an index waits until nobody is watching. */
  upgradeWaits?: boolean;
  /** Why an old database file is larger than what is in it: waiting, disk, temp or busy. */
  databaseShrink?: string;
  /** `?dbcheck=running` keeps a database check running; "failed" previews one that could not run. */
  databaseCheck?: string;
  /** Start with a restore report ("restored", "failed") or a scheduled restore ("pending"). */
  restore?: string;
  /** Household audio and subtitle choices, for the Playback screen in the browser mock. */
  householdAudio?: boolean;
  /** Preview the optional Blu-ray Java runtime row. */
  bdjState?: "off" | "downloading" | "installed" | "failed" | "host" | "unavailable";
  /** Preview the global disc-menu switch. */
  discMenus?: "on" | "off" | "locked";
  /** Include a remote stream capped by the shared upload budget (browser mock preview). */
  remoteBudgetDemo?: boolean;
  encodeSpeedDemo?: boolean;
  pausedSessionDemo?: boolean;
  viewerConnectionDemo?: boolean;
  liveProviderDemo?: boolean;
  /** Seed pre-rolls, their recent plays and a video still converting. */
  prerolls?: boolean;
  /** Simulate a port conflict on Jellyfin (true / "named" / "unknown"). */
  portConflict?: boolean | string;
  /** A reverse proxy forwarding visitor addresses without being trusted. */
  untrustedProxy?: boolean;
  /** Simulates ETHER_TRUSTED_PROXIES with these entries. */
  envTrustedProxies?: string[];
  /** Simulates ETHER_PUBLIC_URL with this URL (or an invalid value when "invalid"). */
  envPublicUrl?: string;
  envMetadataKeys?: ("tmdb" | "tvdb" | "fanart")[];
  envMetadataEndpoints?: MetadataEndpoints;
  /** Simulates a read-only ETHER_CLIENTS_DIR ("ro" = pre-seeded, "ro-missing" = missing clients). */
  clientsDir?: "ro" | "ro-missing";
  /** Simulates ETHER_AI_BASE_URL + ETHER_AI_MODEL applied once on an untouched instance. */
  envBuiltInAI?: boolean;
  llmHealth?: "healthy" | "failing";
  hostedHealth?: boolean;
  /** Starts with no problems (the "All healthy" state). */
  problemsEmpty?: boolean;
  recording?: "finished" | "expired";
  sourceCooldown?: boolean;
  sharedDatabaseFolder?: boolean;
  viewerReports?: boolean;
  problemsConsolidated?: boolean;
}

function json(body: unknown, status = 200): Response {
  return new Response(body === null ? null : JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}
function err(status: number, code: string, message: string): Response {
  return json({ error: { code, message } }, status);
}

/** Mirrors internal/config/clientid.go DefaultUserAgent(). */
const DEFAULT_USER_AGENT =
  "Ether/dev (+https://github.com/braedonsaunders/ether/blob/main/docs/indexer-operators.md)";

function defaultConfig(remoteBudgetDemo = false): EtherConfig {
  return {
    mediux: { disabled: false },
    liveTV: {
      latencyProfile: "auto",
      dvr: {
        path: "/media/recordings",
        prePadSeconds: 60,
        postPadSeconds: 120,
        maxGb: 100,
        minFreeGb: 10,
      },
    },
    posters: {
      version: 1,
      assetFolder: "/media/posters",
      enabled: false,
      source: "tmdb",
      baseUrl: "",
      apiKey: "",
      urlTemplate: "",
      accounts: {
        rpdb: {
          enabled: true,
          source: "rpdb",
          baseUrl: "",
          apiKey: "[configured]",
          urlTemplate: "",
        },
      },
    },
    availability: {
      mode: "playable",
      monitor: true,
      verify: false,
      preferVerified: true,
      newlyAvailable: true,
      indexerIds: [],
      debrid: true,
      pollMinutes: 30,
      maxPages: 3,
      feedRequests: 100,
      checkRequests: 100,
      grabs: 20,
      checks: 20,
      pluginUsenetChecks: 20,
      checkBytes: 536870912,
      reservePercent: 80,
    },
    server: {
      mediaDelivery: "auto",
      startupAnimation: true,
      port: 32400,
      bindAddress: "0.0.0.0",
      friendlyName: "Living Room Ether",
      machineIdentifier: "mock-machine",
      logLevel: "info",
      defaultStreamLimit: 2,
      maxStreams: 0,
    },
    plex: {
      token: "••••",
      clientIdentifier: "mock-client",
      ownerPlexId: 1,
      ownerUsername: "Morgan",
      claimed: true,
      remoteAccess: true,
      useUpnp: true,
      publicPort: 32400,
      publicHost: "",
      customUrls: null,
      certFile: "",
      keyFile: "",
      certHash: "abc",
      secureConnections: "preferred",
    },
    usenet: {
      providers: [
        {
          id: "p1",
          name: "Primary news",
          host: "news.example.com",
          port: 563,
          tls: true,
          username: "me",
          password: "••••",
          connections: 20,
          priority: 0,
          backfill: false,
          enabled: true,
        },
        {
          id: "p2",
          name: "Block account",
          host: "block.example.net",
          port: 563,
          tls: true,
          username: "me",
          password: "••••",
          connections: 8,
          priority: 1,
          backfill: true,
          enabled: true,
        },
      ],
    },
    indexers: [
      {
        id: "i1",
        name: "Indexer One",
        url: "https://indexer-one.example.com",
        apiKey: "••••",
        dailyLimit: 300,
        dailyGrabs: 50,
        priority: 0,
        enabled: true,
        movieCategories: null,
        tvCategories: null,
      },
      {
        id: "i2",
        name: "Indexer Two",
        url: "https://indexer-two.example.com",
        apiKey: "••••",
        dailyLimit: 25,
        dailyGrabs: 10,
        priority: 1,
        enabled: true,
        movieCategories: null,
        tvCategories: null,
      },
      {
        id: "i3",
        name: "Torrent Tracker",
        url: "https://tracker.example.org/api/v2.0/indexers/example/results/torznab",
        apiKey: "••••",
        dailyLimit: 0,
        dailyGrabs: 0,
        priority: 2,
        enabled: true,
        movieCategories: [5070],
        tvCategories: [5070],
        protocol: "torrent",
      },
      {
        id: "i4",
        name: "Stream Addon",
        url: "https://addon.example (saved)",
        apiKey: "",
        dailyLimit: 0,
        dailyGrabs: 0,
        priority: 3,
        enabled: true,
        movieCategories: null,
        tvCategories: null,
        protocol: "torrent",
        kind: "stremio",
      },
    ],
    clientIdentity: { rules: [] },
    debrid: {
      providers: [
        {
          id: "rd-1",
          name: "Real-Debrid",
          kind: "realdebrid",
          apiKey: "••••",
          priority: 0,
          enabled: true,
        },
        {
          id: "tb-1",
          name: "TorBox backup",
          kind: "torbox",
          apiKey: "••••",
          priority: 1,
          enabled: true,
        },
      ],
      cachedOnly: true,
      removeUncached: true,
    },
    cache: {
      dir: "/var/lib/ether/cache",
      budgetBytes: 200 * 1024 ** 3,
      prefetchNextEpisode: true,
      prefetchBytes: 64 * 1024 ** 2,
      keepInProgressWarm: true,
      nextEpisodeAt: 0.8,
    },
    catalog: {
      tmdbKey: "",
      tvdbKey: "",
      language: "en-US",
      region: "US",
      minPopularity: 5,
      minVotes: 100,
      includeAdult: false,
      refreshInterval: "24h0m0s",
    },
    resolver: {
      healthSamples: 12,
      searchCacheTtl: "6h0m0s",
      unavailableCooloff: "24h0m0s",
      maxCandidates: 3,
      oneVersionPerResolution: false,
      sameQualityAlternatives: 1,
      offerHigherVersions: false,
      languageVersions: false,
      preferDirectVersions: "prefer",
      blockedGroups: null,
      blockedTerms: null,
    },
    quality: {
      profiles: [
        {
          name: "4K",
          maxHeight: 2160,
          minHeight: 1080,
          allowHdr: true,
          allowDolbyVision: true,
          qualityOrder: resolutionGroups(2160, 1080),
          customFormatScores: {
            "ether:viewer-language": 20000,
            "ether:viewer-subtitles": 15,
            "ether:remux": 6000,
            "ether:bluray": 4000,
            "ether:webdl": 2000,
            "ether:dolby-vision": 500,
            "ether:hdr": 500,
            "ether:codec-hevc": 12,
            "ether:codec-av1": 6,
            "ether:audio-truehd": 8,
            "ether:audio-eac3": 4,
            "ether:atmos": 3,
            "ether:chapters": 3,
            "ether:audio-direct": 10,
            "ether:audio-transcode": -15,
            "ether:tone-mapping": -15,
          },
          minSizeMbPerMin: 15,
          maxSizeMbPerMin: 1000,
          episodeMinSizeMbPerMin: 0,
          episodeMaxSizeMbPerMin: 0,
          preferredLanguages: null,
          audioLanguageMode: "preferred",
          allowCam: false,
        },
        {
          name: "1080p",
          maxHeight: 1080,
          minHeight: 720,
          allowHdr: false,
          allowDolbyVision: false,
          qualityOrder: resolutionGroups(1080, 720),
          customFormatScores: {
            "ether:viewer-language": 10000,
            "ether:viewer-subtitles": 15,
            "ether:series-year-differs": -5000,
            "ether:webdl": 2000,
            "ether:bluray": 1000,
            "ether:codec-h264": 12,
            "ether:codec-hevc": 6,
            "ether:audio-eac3": 12,
            "ether:audio-ac3": 8,
            "ether:audio-aac": 4,
            "ether:audio-direct": 10,
            "ether:audio-transcode": -15,
          },
          minSizeMbPerMin: 5,
          maxSizeMbPerMin: 150,
          episodeMinSizeMbPerMin: 0,
          episodeMaxSizeMbPerMin: 0,
          preferredLanguages: null,
          audioLanguageMode: "preferred",
          allowCam: false,
        },
      ],
      rules: [
        {
          id: "r_appletv1",
          name: "Living room Apple TV",
          devices: [{ app: "plex:Plex for Apple TV", label: "Plex for Apple TV" }],
          profile: "4K",
        },
      ],
      default: "1080p",
      defaultAway: "",
      sync: { enabled: false, interval: "24h0m0s" },
    },
    transcode: {
      videoTranscoding: "on",
      ffmpegPath: "",
      ffprobePath: "",
      hwAccel: "auto",
      vaapiDevice: "",
      tempDir: "/tmp/ether-transcode",
      maxTranscodes: 2,
      seekPreviews: true,
      seekPreviewsAhead: true,
      pauseReleaseMinutes: 15,
      throttleSeconds: 0,
      remoteMaxBitrateKbps: 8000,
      remoteUploadBudgetKbps: remoteBudgetDemo ? 40_000 : 0,
      rtxVideo: {
        mode: "off",
        executablePath: "",
        sourceMaxHeight: 720,
        targetMaxHeight: 1080,
        quality: 2,
        maxConcurrent: 1,
      },
    },
    trakt: { enabled: false, clientId: "", clientSecret: "" },
    plexServers: { enabled: true },
    subtitles: { translateMissing: false },
    openSubtitles: {
      enabled: false,
      apiKey: "",
      username: "",
      password: "",
      automaticPreferred: false,
    },
    subdl: { enabled: false, apiKey: "" },
    subsource: { enabled: false, apiKey: "" },
    napisy24: { enabled: false },
    napiprojekt: { enabled: false },
    llm: { enabled: true, provider: "ollama", baseUrl: "", apiKey: "", model: "llama3" },
    database: {
      deferMigrations: false,
    },
    updates: {
      enabled: true,
      channel: "stable",
      autoUpdate: true,
      feedUrl: "",
      maintenanceStart: "03:00",
      maintenanceEnd: "06:00",
    },
    spike: { enabled: false, localFiles: null },
    downloads: {
      enabled: true,
      allowFriends: false,
      maxConcurrent: 2,
      maxConcurrentPerUser: 1,
      diskBudgetBytes: 20 * 1024 ** 3,
      expiry: "24h0m0s",
      maxHeight: 1080,
    },
    personalize: {
      postPlay: true,
      postPlayPrebuffer: true,
      microReasons: true,
      sessionIntent: true,
      clockFormat: "",
    },
    extras: {
      themeMusic: true,
      enabled: true,
      resolverTimeout: "20s",
      prewarmBytes: 48 * 1024 ** 2,
    },
    markers: { theIntroDb: true, apiKey: "" },
    remuxdb: { enabled: false, baseUrl: "" },
    telemetry: { enabled: false, endpoint: "" },
    setupComplete: true,
  };
}

const VIEWERS: Viewer[] = [
  {
    id: 1,
    plexId: 1001,
    username: "owner",
    title: "Alex Rivera",
    isOwner: true,
    lastActive: "",
    plays30d: 42,
    hoursWatched30d: 61.5,
    lifecycle: {
      source: "owner",
      paused: false,
      plexShared: false,
      canRemove: false,
      canMerge: false,
      canPause: false,
      managedBy: "",
    },
  },
  {
    id: 2,
    plexId: 1002,
    username: "sam",
    title: "Sam Rivera",
    isOwner: false,
    lastActive: "",
    plays30d: 27,
    hoursWatched30d: 33.2,
    lifecycle: {
      source: "local",
      paused: false,
      plexShared: false,
      canRemove: true,
      canMerge: true,
      canPause: true,
      managedBy: "",
    },
  },
  {
    id: 3,
    plexId: 1003,
    username: "kids",
    title: "The Kids",
    isOwner: false,
    lastActive: "",
    ageLimit: "PG",
    plays30d: 58,
    hoursWatched30d: 24.8,
    lifecycle: {
      source: "plexHome",
      paused: false,
      plexShared: true,
      canRemove: false,
      canMerge: false,
      canPause: true,
      managedBy: "plex",
    },
  },
  {
    id: 4,
    plexId: 1004,
    username: "jordan",
    title: "Jordan Lee",
    isOwner: false,
    lastActive: "",
    plays30d: 6,
    hoursWatched30d: 9.1,
    lifecycle: {
      source: "plex",
      paused: false,
      plexShared: true,
      canRemove: false,
      canMerge: false,
      canPause: true,
      managedBy: "plex",
    },
  },
  ...(import.meta.env.MODE === "mock"
    ? [
        {
          id: 37,
          plexId: 0,
          username: "nora",
          title: "Nora Chen",
          isOwner: false,
          lastActive: "",
          plays30d: 12,
          hoursWatched30d: 18,
        },
        {
          id: 5,
          plexId: 0,
          username: "maya",
          title: "Maya Patel",
          isOwner: false,
          lastActive: "",
          plays30d: 8,
          hoursWatched30d: 11,
          lifecycle: {
            source: "signInProvider" as const,
            paused: false,
            plexShared: false,
            canRemove: true,
            canMerge: false,
            canPause: true,
            managedBy: "" as const,
          },
        },
      ]
    : []),
];

/** Lifecycle as the real API reports it: Plex accounts can be paused, while remove/merge stay on plex.tv. */
function mockLifecycle(
  v: Pick<Viewer, "isOwner" | "plexId" | "title" | "username" | "accessStatus" | "lifecycle">,
) {
  if (v.lifecycle) return v.lifecycle;
  if (v.isOwner) {
    return {
      source: "owner" as const,
      paused: false,
      managedBy: "" as const,
      canPause: false,
      canRemove: false,
      canMerge: false,
    };
  }
  if (v.title === "Living-room guest" && v.plexId === 0 && !v.username) {
    return {
      source: "dlnaGuest" as const,
      paused: false,
      managedBy: "" as const,
      canPause: true,
      canRemove: true,
      canMerge: true,
    };
  }
  if (v.plexId > 0) {
    return {
      source: "plex" as const,
      paused: false,
      plexShared: v.accessStatus !== "inactive",
      managedBy: "plex" as const,
      canPause: true,
      canRemove: false,
      canMerge: false,
    };
  }
  return {
    source: "local" as const,
    paused: v.accessStatus === "inactive",
    managedBy: "" as const,
    canPause: true,
    canRemove: true,
    canMerge: true,
  };
}

const TASTE_SEEDS: Record<number, string[]> = {
  1: ["Science Fiction", "Thriller", "Mystery", "Crime"],
  2: ["Romance", "Comedy", "Drama", "Music"],
  3: ["Animation", "Family", "Adventure", "Fantasy"],
  4: ["Documentary", "History", "War"],
};

function decadeOf(year?: number): string {
  return year ? String(Math.floor(year / 10) * 10) : "";
}

function durationMs(w: string): number {
  const m = /^(\d+)([dwmy])$/.exec(w);
  if (!m) return 0;
  const n = Number(m[1]);
  return n * { d: 1, w: 7, m: 30, y: 365 }[m[2] as "d" | "w" | "m" | "y"] * 86400000;
}

/** The "upgrade" of the database status section: an update finishing in the background. */
function databaseUpgrade(opts: FakeOptions) {
  if (!opts.upgradingDatabase) return undefined;
  if (opts.upgradeWaits) {
    const until = new Date();
    until.setHours(4, 10, 0, 0);
    if (until < new Date()) until.setDate(until.getDate() + 1);
    return {
      steps: 14,
      done: 3,
      step: {
        activity: "index",
        index: "catalog_titles_children",
        waitingViewersUntil: until.toISOString(),
      },
    };
  }
  if (opts.upgradeProgress) {
    return {
      steps: 57,
      done: 36,
      step: {
        activity: "index",
        migration: "catalog_search_identity/1",
        index: "catalog_search_imdb_identity",
      },
      longestEstimate: {
        activity: "backfill",
        migration: "catalog_search_rank/2",
        progress: { rowsDone: 182400, estimatedRows: 405000, etaSeconds: 1380 },
      },
    };
  }
  const step = {
    activity: "index",
    migration: "catalog_stored_search_lexicon/1",
    index: "catalog_search_root_release_scope",
  };
  if (!opts.upgradeStepFailed) return { steps: 12, done: 3, step };
  return {
    steps: 12,
    done: 3,
    step,
    failed: [
      "catalog_person_credit_order/1: index catalog_person_title_rank_order already exists and is not the index this migration creates",
    ],
  };
}

/** Mirrors describeLiveTVPlacement in internal/app/livetv_placement.go. */
function mockLiveTVPlacement(nodes: ClusterNode[], nodeId: string): ClusterLiveTV {
  const chosen = nodes.find((node) => node.id === nodeId);
  const available = !!chosen?.live && !chosen.draining && !!chosen.caps.roles?.includes("livetv");
  const heartbeatAgeMs = chosen ? Date.now() - Date.parse(chosen.lastSeen) : undefined;
  if (nodeId && available)
    return {
      nodeId,
      available,
      sessions: 2,
      recordings: 1,
      heartbeatAgeMs,
      servedBy: [nodeId],
      state: "dedicated",
    };
  const servedBy = nodes
    .filter((node) => node.live && !node.caps.roles?.length)
    .map((node) => node.id);
  if (!nodeId)
    return { nodeId, available: false, sessions: 1, recordings: 0, servedBy, state: "serverNodes" };
  return {
    nodeId,
    available: false,
    sessions: 1,
    recordings: 0,
    heartbeatAgeMs,
    servedBy,
    state: "failover",
    reason: !chosen ? "missing" : !chosen.live ? "offline" : "draining",
  };
}

export function createFakeServer(opts: FakeOptions = {}) {
  const dayMs = 24 * 60 * 60 * 1000;
  const ownerAPITokens: OwnerAPIToken[] = [
    {
      id: "mock-status",
      name: "Home dashboard",
      scope: "read",
      createdAt: Date.now() - 10 * dayMs,
      lastUsed: Date.now() - 3600000,
      expiresAt: Date.now() + 20 * dayMs,
    },
    {
      id: "mock-sync",
      name: "Nightly library refresh",
      scope: "full",
      createdAt: Date.now() - 3 * dayMs,
      lastUsed: 0,
      expiresAt: Date.now() + 27 * dayMs,
    },
  ];
  let portalLogin: { username: string; password: string } | undefined;
  let nextMediaServer = 4;
  let mediaServers = [
    {
      id: 1,
      protocol: "jellyfin",
      name: "Living room",
      url: "http://jellyfin.home:8096",
      stepAside: false,
      checkedAt: 1796641200,
      problem: "",
    },
    {
      id: 2,
      protocol: "emby",
      name: "Family room",
      url: "http://emby.home:8096",
      stepAside: false,
      checkedAt: 1796641200,
      problem: "",
    },
    {
      id: 3,
      protocol: "silo",
      name: "Home server",
      url: "http://silo.home:8000",
      stepAside: false,
      checkedAt: 1796641200,
      problem: "",
    },
  ];

  const discMenusScenario =
    opts.discMenus ??
    (new URL(window.location.href).searchParams.get("discMenus") as
      "on" | "off" | "locked" | null) ??
    "on";
  let discMenusEnabled = discMenusScenario === "on";
  let bdjOverride: Record<string, unknown> | null = null;
  let bdjFilesInstalled = opts.bdjState === "installed";
  const readOnlyClients = opts.clientsDir === "ro" || opts.clientsDir === "ro-missing";
  const preseededClients = opts.clientsDir === "ro";
  const velaStatus = {
    installed: readOnlyClients ? preseededClients : opts.velaInstalled === true,
    installedVersion: readOnlyClients
      ? preseededClients
        ? "0.1.42"
        : ""
      : opts.velaInstalled
        ? "0.1.41"
        : "",
    availableVersion: readOnlyClients ? "" : "0.1.42",
    rollbackAvailable: readOnlyClients ? false : opts.velaDistribution === "rollback",
    ...(readOnlyClients
      ? { managedByEnvironment: true, environmentVariable: "ETHER_CLIENTS_DIR" }
      : {}),
    busy: readOnlyClients ? false : opts.velaDistribution === "installing",
    phase: readOnlyClients ? "" : opts.velaDistribution === "installing" ? "downloading" : "",
    downloaded: readOnlyClients ? 0 : opts.velaDistribution === "installing" ? 82_000_000 : 0,
    total: readOnlyClients ? 0 : opts.velaDistribution === "installing" ? 193_700_293 : 0,
  };
  function clientsStatus() {
    const velaEnabled = state.config.frontends?.vela?.enabled !== false;
    const jellyfinEnabled = state.config.frontends?.jellyfin?.enabled !== false;
    const velaReady = velaStatus.installed;
    const jfReady = readOnlyClients ? preseededClients : true;
    return {
      fromEnvironment: readOnlyClients,
      readOnly: readOnlyClients,
      ...(readOnlyClients ? { variable: "ETHER_CLIENTS_DIR" } : {}),
      vela: {
        enabled: velaEnabled,
        ready: velaReady,
        missing: readOnlyClients && velaEnabled && !velaReady,
        ...(velaReady && velaStatus.installedVersion
          ? { version: velaStatus.installedVersion }
          : {}),
        expected: "vela/index.html",
      },
      jellyfinWeb: {
        enabled: jellyfinEnabled,
        ready: jfReady,
        missing: readOnlyClients && jellyfinEnabled && !jfReady,
        ...(jfReady ? { version: "10.10.7" } : {}),
        expected: "jellyfin-web/10.10.7",
      },
    };
  }
  const velaSkins = createVelaSkinsMock((removedId) => {
    const velaSettings = state.config.frontends?.vela?.settings as
      Record<string, unknown> | undefined;
    if (velaSettings && velaSettings.defaultSkinId === removedId) {
      velaSettings.defaultSkinId = "cinematic";
    }
  });
  // Keep the fixture stable when a setup link changes the page's query string.
  const previewParams = new URL(window.location.href).searchParams;
  const setupAdapterPairing = previewParams.has("setup-adapter-pairing");
  let adapterPairingPending = previewParams.has("adapter-pairing") || setupAdapterPairing;
  const pairedAdapterViewers = new Set<string>();
  const metadataMode = previewParams.get("metadata");
  const bundledTMDB =
    metadataMode !== "none" && metadataMode !== "tvdb" && !previewParams.has("catalogKey");
  function metadataSources(): MetadataSource[] {
    const envTMDB = opts.envMetadataKeys?.includes("tmdb");
    const envTVDB = opts.envMetadataKeys?.includes("tvdb");
    const tmdbKeySource = envTMDB
      ? "environment"
      : state.config.catalog.tmdbKey
        ? "owner"
        : bundledTMDB
          ? "built-in"
          : "none";
    const tmdbEnabled = !state.config.catalog.tmdbDisabled;
    const tvdbDefault = previewParams.get("tvdbDefault") === "1";
    // A build that carries a TheTVDB key: available, off until turned on.
    const tvdbBundled = previewParams.get("tvdbBundled") === "1";
    const tvdbConfigured = Boolean(
      envTVDB ||
      (!state.config.catalog.tvdbDisabled &&
        (state.config.catalog.tvdbKey ||
          tvdbDefault ||
          (tvdbBundled && state.config.catalog.tvdbBuiltIn))),
    );
    return [
      {
        id: "tmdb",
        name: "TMDB",
        configured: tmdbEnabled && tmdbKeySource !== "none",
        enabled: tmdbEnabled,
        keySource: tmdbKeySource,
        movies: true,
        shows: true,
        mediaTypes: ["movie", "show"],
      },
      {
        id: "tvdb",
        name: "TheTVDB",
        configured: tvdbConfigured,
        enabled: tvdbConfigured,
        hasDefault: tvdbDefault,
        bundled: tvdbBundled,
        keySource: envTVDB
          ? "environment"
          : state.config.catalog.tvdbKey
            ? "owner"
            : tvdbDefault || tvdbBundled
              ? "built-in"
              : "none",
        movies: true,
        shows: true,
        mediaTypes: ["movie", "show"],
      },
      {
        id: "fanart",
        name: "Fanart.tv",
        configured: Boolean(
          opts.envMetadataKeys?.includes("fanart") ||
          (!state.config.catalog.fanartDisabled && state.config.catalog.fanartKey),
        ),
        enabled: Boolean(
          opts.envMetadataKeys?.includes("fanart") ||
          (!state.config.catalog.fanartDisabled && state.config.catalog.fanartKey),
        ),
        keySource: opts.envMetadataKeys?.includes("fanart")
          ? "environment"
          : state.config.catalog.fanartKey
            ? "owner"
            : "none",
        movies: false,
        shows: false,
        mediaTypes: [],
      },
      ...(() => {
        const installed = extendMock.metadataSourcePlugins();
        const extra =
          previewParams.get("metadataPlugin") === "1" &&
          !installed.some((entry) => entry.id === "community.anidb")
            ? [
                {
                  id: "community.anidb",
                  name: "AniDB",
                  enabled: previewParams.get("metadataPluginDisabled") !== "1",
                  mediaTypes: ["show", "movie"],
                  episodeOrders: ["aired", "absolute"],
                },
              ]
            : [];
        return [...installed, ...extra].map((plugin): MetadataSource => ({
          id: `plugin:${plugin.id}`,
          name: plugin.name,
          configured: plugin.enabled,
          enabled: plugin.enabled,
          keySource: "none",
          movies: plugin.mediaTypes.includes("movie"),
          shows: plugin.mediaTypes.includes("show"),
          mediaTypes: plugin.mediaTypes,
        }));
      })(),
    ];
  }

  function setupSteps() {
    const cfg = state.config;
    const indexers = (cfg.indexers ?? []).filter((ix) => ix.enabled);
    return [
      {
        id: "plex",
        title: "Owner account",
        complete: Boolean(state.boot.ownerConfigured || (cfg.plex.claimed && cfg.plex.token)),
        required: true,
      },
      {
        id: "sources",
        title: "Sources",
        complete: Boolean(
          cfg.usenet.providers?.some((p) => p.enabled) ||
          cfg.debrid?.providers?.some((p) => p.enabled && p.apiKey.trim()) ||
          indexers.some((ix) => ix.kind === "stremio" && ix.url.trim()),
        ),
        required: true,
      },
      { id: "indexers", title: "Indexers", complete: indexers.length > 0, required: true },
      {
        id: "cache",
        title: "Cache",
        complete: !!cfg.cache.dir.trim() && cfg.cache.budgetBytes >= 0,
        required: true,
      },
      {
        id: "catalog",
        title: "Metadata sources",
        complete: metadataSources().some((source) => source.configured),
        required: false,
      },
    ];
  }
  const xtreamGrants = new Map<
    string,
    {
      hash: string;
      surface: string;
      lastUsed: number;
      xtreamUsername?: string;
      revealAvailable?: boolean;
      xtreamStreamLimit?: number;
    }[]
  >();
  const catalog = buildCatalog();
  const popularity = catalog
    .map((item) => item.popularity)
    .filter((score) => score > 0)
    .sort((a, b) => a - b);
  const popularityRange = {
    low: popularity[Math.floor((popularity.length - 1) / 10)] ?? 0,
    high: popularity[Math.floor(((popularity.length - 1) * 9) / 10)] ?? 0,
  };
  const byKey = new Map(catalog.map((t) => [t.key, t]));
  const spendingNow = Math.floor(Date.now() / 1000);
  const singlePageSpendingKey = catalog.find((title) => title.title !== "Midnight Verdict")?.key;
  const collectionBooks: FakeTitle[] = [
    {
      key: "8000000001000001",
      type: "movie",
      contentKind: "plugin:demo:book",
      mediaClass: "book",
      kindLabel: "Books",
      itemRef: "pk:demo:book:wind-in-the-willows",
      title: "The Wind in the Willows",
      year: 1908,
      popularity: 0,
      votes: 0,
      released: "1908-10-08",
      addedAt: "2026-01-01",
      country: "GB",
      language: "en",
      people: [],
      keywords: [],
      studio: 0,
      providers: [],
    },
  ];
  const collectionBookByRef = new Map(
    collectionBooks.flatMap(
      (book) =>
        [
          [book.itemRef!, book],
          [book.key, book],
        ] as const,
    ),
  );
  const overrides = new Map<string, Partial<Fields>>();
  const sources = new Map<string, Fields>();
  let nextManualKey = 1900000000000000;
  const manualSeasons = new Map<
    string,
    { number: number; title: string; key: string; episodes: FakeTitle[] }[]
  >();
  const ingestShow = {
    ...initialFields,
    type: "show" as const,
    title: "The Coast Road",
    year: 2019,
    releaseDate: "2019-05-11",
    summary: "A family travels the coast, recording the people and places they meet along the way.",
    contentRating: "TV-PG",
    genres: ["Documentary", "Travel"],
    cast: ["Maya Chen", "Jules Laurent"],
    studios: ["Harbour Workshop"],
    ids: {},
  };
  function manualTitle(fields: Partial<Fields> & { type?: ManualType; seasons?: SeasonInput[] }) {
    const key = String(++nextManualKey);
    const year =
      fields.year || (fields.releaseDate ? Number(fields.releaseDate.slice(0, 4)) : undefined);
    const title = fields.title?.trim() || "";
    const row: FakeTitle = {
      key,
      year,
      title,
      type: fields.type === "show" ? "show" : "movie",
      manualType: fields.type ?? "movie",
      summary: fields.summary,
      poster: posterFor(key, title, year),
      popularity: 1,
      votes: 0,
      contentRating: fields.contentRating || "Unrated",
      genres: fields.genres || [],
      runtimeMinutes: fields.runtimeMinutes,
      released: fields.releaseDate || "",
      addedAt: new Date().toISOString(),
      country: "",
      language: fields.language || "",
      people: [],
      keywords: [],
      studio: 0,
      providers: [],
    };
    sources.set(key, {
      ...initialFields,
      ...fields,
      title,
      year: year ?? 0,
      contentRating: row.contentRating!,
    });
    catalog.push(row);
    byKey.set(key, row);
    if (row.type === "show") {
      manualSeasons.set(
        key,
        (fields.seasons ?? []).map((season) => ({
          number: season.number,
          title: season.title,
          key: String(++nextManualKey),
          episodes: season.episodes.map((episode) => {
            const item: FakeTitle = {
              ...row,
              key: String(++nextManualKey),
              type: "episode",
              manualType: "episode",
              season: season.number,
              episode: episode.number,
              poster: undefined,
              title: episode.title,
              summary: episode.summary,
              released: episode.airDate,
              runtimeMinutes: episode.runtimeMinutes,
            };
            byKey.set(item.key, item);
            return item;
          }),
        })),
      );
    }
    return row;
  }
  const titleSuggestions = new Map<string, FakeTitle>();
  if (opts.manualTitles) {
    manualTitle({
      ...ingestShow,
      seasons: [
        {
          number: 1,
          title: "The Northern Coast",
          episodes: [
            {
              number: 1,
              title: "First Light",
              airDate: "2019-05-11",
              summary: "Maya and Jules take the early ferry out of the harbour.",
              runtimeMinutes: 28,
            },
            {
              number: 2,
              title: "The Tide Pool",
              airDate: "2019-05-18",
              summary: "A local guide takes them down to the shore at low tide.",
              runtimeMinutes: 31,
            },
          ],
        },
      ],
    });
    const title = manualTitle({
      type: "other",
      title: "North Shore Sessions",
      year: 1998,
      runtimeMinutes: 52,
      summary: "A restored recording of an evening concert on the north shore.",
      originalTitle: "North Shore Sessions",
      genres: ["Music"],
    });
    overrides.set(title.key, { summary: title.summary });
    manualTitle({
      title: "The Cypress Cut",
      year: 2016,
      summary: "An independently recut feature preserved from the director’s archive.",
    });
    const match = catalog.find((item) => item.type === "movie");
    if (match) {
      const candidate = manualTitle({ title: `${match.title} (Archive Cut)`, year: match.year });
      titleSuggestions.set(candidate.key, match);
    }
  }
  const ownerTags = new Map<string, string[]>();
  const ownerIncludes = new Set<string>();
  const watchlistChanges = new Map<string, boolean>();
  const savedForViewer = (viewerId: number, key: string) =>
    watchlistChanges.get(`${viewerId}:${key}`) ?? Number(key.slice(-2)) % 4 === 0;
  const releaseConsole = createReleaseConsoleMock(catalog);
  const trash = createTrashMock();
  const maintenance = createMaintenance(opts.hostedHealth);
  const experience = createExperienceMock(
    undefined,
    releaseConsole.samplePlay(),
    opts.sourceCooldown,
    opts.viewerConnectionDemo,
  );
  const sites = createSitesMock();
  const preloadPreview = previewParams.get("preloadPreview");
  const keptListsMock = createKeptListsMock(opts.keptLists);
  const keptCopyMock = createKeptCopyMock(opts.keptCopy);
  const keptRequestsMock = createKeptRequestsMock(opts.keptLists === "requests");
  const cacheMock = createCacheMock(
    opts.cacheRestart,
    (key) => byKey.get(String(key))?.title,
    preloadPreview,
  );
  const liveTV = createLiveTVMock(catalog, opts.liveTVEmpty);
  const onAir = createOnAirMock(liveTV, opts.onAirLayout);
  const calendar = createCalendarMock();
  const flowsMock = createFlowsMock({
    llmEnabled: () =>
      Boolean(state.config.llm.enabled && (state.config.llm.model || state.config.llm.builtIn)),
    channels: maintenance.channels,
  });
  const problemsMock = createProblemsMock({
    empty: opts.problemsEmpty,
    recording: opts.recording,
    sharedDatabaseFolder: opts.sharedDatabaseFolder,
    cacheFolderFallback: opts.cacheFolderFallback,
    viewerReports: opts.viewerReports,
    sourceCooldown: opts.sourceCooldown,
    consolidated: opts.problemsConsolidated,
  });
  const qualityMock = createQualityMock();
  const reportedPlays = new Set<string>();
  const revokedPortalDevices = new Set<string>();
  const safetyPolicies = new Map<number, Record<string, unknown>>();
  const profileEdits = new Map<number, { name: string; photo: string }>();
  const clearedProfileHistory = new Set<number>();
  const householdParents = new Map<number, number[]>();
  const householdParentGroups = new Map<number, string[]>();
  const householdBonus = new Map<number, number>();
  const householdPolicy = {
    kidProfile: true,
    kidsAge: "family",
    dailyMinutesSchoolDay: 60,
    dailyMinutesWeekend: 90,
    episodesInARow: 3,
    bedtime: {
      time: "20:30",
      weekendTime: "21:30",
      wakeTime: "06:00",
      timezone: "America/Toronto",
    },
    stopAtBedtime: true,
    timezone: "America/Toronto",
  };
  if (["kid", "limit", "parent"].includes(opts.household ?? "")) {
    safetyPolicies.set(3, householdPolicy);
    householdParents.set(3, [2]);
    householdParentGroups.set(3, ["group-2"]);
  }
  function householdDetail(id: number) {
    const policy = safetyPolicies.get(id) ?? {};
    const bonusMinutes = householdBonus.get(id) ?? 0;
    const limitMinutes = Number(policy.dailyMinutesSchoolDay ?? 0);
    const usedSeconds = (opts.household === "limit" ? limitMinutes : 28) * 60;
    const resets = new Date();
    resets.setHours(24, 0, 0, 0);
    return {
      kids: { state: policy.kidProfile ? "kids" : "off", age: policy.kidsAge ?? "family" },
      parents: policy.kidProfile
        ? (householdParents.get(id) ?? []).map((id) => ({
            id,
            name:
              profileEdits.get(id)?.name ?? VIEWERS.find((v) => v.id === id)?.title ?? String(id),
          }))
        : [],
      parentGroupIds: householdParentGroups.get(id) ?? [],
      parentChoices: VIEWERS.filter(
        (v) => v.id !== id && !v.isOwner && !safetyPolicies.get(v.id)?.kidProfile,
      ).map((v) => ({ id: v.id, name: v.title })),
      contentGuideAvailable: opts.household === "kid",
      ...(policy.kidProfile
        ? {
            watch: {
              day: NOW().toISOString().slice(0, 10),
              timezone: "America/Toronto",
              resetsAt: resets.toISOString(),
              limitMinutes,
              bonusMinutes,
              usedSeconds,
              leftSeconds: Math.max(0, (limitMinutes + bonusMinutes) * 60 - usedSeconds),
              limited: limitMinutes > 0,
              exhausted: limitMinutes > 0 && usedSeconds >= (limitMinutes + bonusMinutes) * 60,
              episodesInARow: policy.episodesInARow ?? 0,
              sittingItems: 1,
              inARowReached: false,
            },
          }
        : {}),
    };
  }
  const simklAccounts = new Map<number, { connected: boolean; lastSync?: string }>();
  const mdblistAccounts = new Map<number, { connected: boolean; lastSync?: string }>();
  const traktAccounts = new Map<number, Omit<TraktStatus, "configured">>();
  const extendMock = createExtendMock();
  const bookSetupStatus = new Map<
    string,
    { status: "ok" | "failed" | "skipped"; detail?: string }
  >();
  const bookScanJob = "/ether/job/scan-books";
  let bookScanState: "running" | "done" | "cancelled" | undefined;
  /** The one indexer search order (internal/app/indexer_order.go). */
  const indexerOrder = (): IndexerOrder => {
    const placed = new Map((state.config.pluginIndexers ?? []).map((p) => [p.plugin, p.priority]));
    const plugins: PluginIndexerRow[] = extendMock.sourcePlugins().map((p) => ({
      id: `plugin:${p.id}`,
      plugin: p.id,
      name: p.name,
      enabled: p.enabled && p.streamsOn,
      pluginEnabled: p.enabled,
      placed: placed.has(p.id),
      priority: placed.get(p.id) ?? 1 << 20,
      class: p.source?.class,
      abilities: p.source?.abilities,
      limits: p.source?.limits,
      rolesOff: p.rolesOff,
      version: p.version,
    }));
    const rows = [
      ...(state.config.indexers ?? []).map((ix) => ({ id: ix.id, priority: ix.priority })),
      ...plugins.map((p) => ({ id: p.id, priority: p.priority })),
    ].sort((a, b) => a.priority - b.priority);
    const animeOnly = (state.config.indexers ?? [])
      .filter(
        (ix) =>
          ix.id === "i3" &&
          ix.movieCategories?.length &&
          ix.tvCategories?.length &&
          [...ix.movieCategories, ...ix.tvCategories].every((id) => id === 5070 || id === 5000),
      )
      .map((ix) => ix.id);
    return { order: rows.map((r) => r.id), plugins, animeOnly };
  };
  const velaBranding = createVelaBrandingMock();
  const prerolls = createPrerollsMock({
    seed: opts.prerolls,
    title: (key) => byKey.get(key),
    viewerName: (id) => VIEWERS.find((v) => v.id === id)?.title ?? `Viewer ${id}`,
  });
  const administratorRoles: AdminsRole[] = [
    {
      id: 1,
      name: "Activity viewer",
      color: "#5865f2",
      permissions: ["activity.view", "logs.view"],
      members: 1,
    },
    {
      id: 2,
      name: "Library manager",
      color: "#0d9488",
      permissions: ["library.manage", "library.view"],
      members: 0,
    },
    { id: 3, name: "Server manager", fullAccess: true, permissions: [], members: 0 },
  ];
  const administratorMembers: AdminsMember[] = [
    { userId: 2, roleId: 1, name: "Sam Rivera", addedAt: "2026-12-07T10:00:00Z" },
  ];
  const initialConfig = defaultConfig(opts.remoteBudgetDemo);
  if (opts.ownerContact) {
    initialConfig.server.contact = {
      email: "owner@example.com",
      discord: "livingroom.owner",
      telegram: "@livingroomether",
      otherUrl: "https://status.example.com/",
      otherLabel: "Server status",
      note: "Message me if you need help signing in.",
    };
  }
  let plexWAN = opts.clusterFollower
    ? {
        state: "reachable",
        reason: "outside_client",
        address: "http://203.0.113.7:32401",
        checkedAt: new Date().toISOString(),
        complete: true,
      }
    : undefined;
  let plexCheck: Promise<NonNullable<typeof plexWAN>> | undefined;
  const plexWANStatus = () =>
    plexWAN && {
      wan: plexWAN.state,
      wanReason: plexWAN.reason,
      wanAddress: plexWAN.address,
      wanCheckedAt: plexWAN.checkedAt,
    };

  const viewerContacts = new Map<number, ViewerContact>([
    [
      2,
      {
        email: "sam@example.com",
        discord: "sam.rivera",
        whatsapp: "+14165550138",
        telegram: "@samrivera",
        note: "Email works best.",
      },
    ],
  ]);
  const emptyContact: ViewerContact = {
    email: "",
    discord: "",
    whatsapp: "",
    telegram: "",
    note: "",
  };
  const state = {
    boot: {
      ok: true,
      version: "0.9.0-mock",
      setupComplete: true,
      authenticated: true,
      authRequired: false,
      serverName: "Living Room Ether",
      signInMethods: ["local", "plex"],
      ownerApiTokens: true,
      ...opts.bootstrap,
    } as Bootstrap,
    config: {
      ...initialConfig,
      ...(preloadPreview
        ? {
            cache: {
              ...initialConfig.cache,
              preloadEnabled: preloadPreview !== "disabled",
              preloadBudgetBytes: 100 * 1024 ** 3,
            },
          }
        : {}),
      ...(opts.envBuiltInAI
        ? {
            llm: {
              enabled: true,
              builtIn: true,
              provider: "",
              baseUrl: "",
              apiKey: "",
              model: "",
              speechBaseUrl: "",
              speechApiKey: "",
              speechModel: "",
            },
          }
        : {}),
      ...(opts.capabilityOverrides
        ? {
            clients: {
              overrides: opts.capabilityOverrides as NonNullable<
                ReturnType<typeof defaultConfig>["clients"]
              >["overrides"],
            },
          }
        : {}),
    },
    // Null until a caller opts in (the browser mock does). Viewer tests still
    // overlay these routes on a 404 from the shared fake.
    streamDefaults: (opts.householdAudio
      ? {
          audioLanguages: ["en"],
          subtitleLanguages: ["en"],
          preferOriginal: true,
          subtitleMode: "foreign-only",
          subtitleStyle: "normal",
          loudness: false,
          nightMode: false,
          dialogueBoost: false,
          plexBoostDialog: "dialogue",
        }
      : null) as null | {
      audioLanguages: string[];
      subtitleLanguages: string[];
      preferOriginal: boolean;
      subtitleMode: string;
      subtitleStyle: string;
      loudness: boolean;
      nightMode: boolean;
      dialogueBoost: boolean;
      plexBoostDialog: string;
    },
    pausedViewers: new Set<number>(),
    removedViewers: new Set<number>(),
    users: VIEWERS.map<EtherUser>((v) => ({
      id: v.id,
      plexId: v.plexId,
      username: v.username,
      title: v.title,
      thumb: avatarFor(v.title),
      isOwner: v.isOwner,
      lifecycle: v.lifecycle,
      streamLimit: 0,
      maxContentRating: v.id === 3 ? "PG" : "",
      allowedLibraries: [],
    })),
    favoritesMirror: new Map<number, boolean>(),
    heartWatchlist: new Map<number, boolean>(),
    traktWatchlistFull: new Set<number>(),
    dlnaGuests: [] as Viewer[],
    addedViewers: [] as Viewer[],
    frontendApiKeys: {
      jellyfin: [
        {
          id: 1,
          appName: "Wizarr",
          createdAt: "2026-11-18T14:20:00Z",
          lastUsed: "2026-11-22T17:45:00Z",
        },
        {
          id: 2,
          appName: "Jellyseerr",
          createdAt: "2026-11-20T09:10:00Z",
        },
      ],
      emby: [],
    } as Record<string, { id: number; appName: string; createdAt: string; lastUsed?: string }[]>,
    directoryAccountChanges: [] as { viewer: string; linked: boolean; at: string }[],
    directoryAccounts: new Map<number, { pluginId: string; display: string }>(),
    signInProviders: [
      {
        pluginId: "ether.ldap",
        createViewers: true,
        groups: [
          { group: "Media administrators", viewerId: 2, roleId: 1 },
          { group: "Family viewers", viewerId: 3 },
        ],
      },
    ] as unknown,
    lockouts: [
      {
        key: "lock-firetv-jordan",
        namespace: "login",
        scope: "identity-ip",
        remoteIp: "192.168.1.48",
        identity: "jordan",
        app: "Jellyfin Android TV",
        attempts: 9,
        limit: 8,
        remainingMs: 742000,
        expiresAt: new Date(Date.now() + 742000).toISOString(),
      },
      {
        key: "lock-ip-203",
        namespace: "login",
        scope: "ip",
        remoteIp: "203.0.113.19",
        app: "Ether viewer portal",
        attempts: 31,
        limit: 30,
        remainingMs: 265000,
        expiresAt: new Date(Date.now() + 265000).toISOString(),
      },
      {
        key: "lock-poll-192",
        namespace: "poll",
        scope: "identity-ip",
        remoteIp: "192.168.1.48",
        app: "Jellyfin Android TV",
        attempts: 61,
        limit: 60,
        remainingMs: 38000,
        expiresAt: new Date(Date.now() + 38000).toISOString(),
      },
    ] as {
      key: string;
      namespace: string;
      scope: string;
      remoteIp?: string;
      identity?: string;
      app?: string;
      attempts: number;
      limit: number;
      remainingMs: number;
      expiresAt: string;
    }[],
    collections: [] as CollectionSpec[],
    addonImports: [] as AddonCatalogSubscription[],
    overrides: new Map<number, TasteOverride[]>(),
    logs: [] as LogEntry[],
    calls: [] as { method: string; path: string; body: unknown }[],
    plexDefaults: {} as Record<number, Record<string, unknown>>,
    clustered: opts.cluster ?? false,
    joinTokens: [] as JoinTokenInfo[],
    backupSettings: {
      intervalHours: 24,
      retain: 7,
      lastRun: 0,
      sharedDir: "",
      skipOnAirMedia: false,
    },
    backups: [] as {
      name: string;
      size: number;
      created: string;
      node?: string;
      nodeId?: string;
      shared?: boolean;
      remote?: boolean;
    }[],
  };
  {
    const ago = (h: number) => new Date(Date.now() - h * 3600_000).toISOString();
    const stamp = (h: number) => `ether-${ago(h).slice(0, 19).replace(/[-:]/g, "")}.tar.gz`;
    state.backups = state.clustered
      ? [
          { name: stamp(2), size: 6_200_000, created: ago(2), node: "den", nodeId: "n-den" },
          {
            name: stamp(26),
            size: 6_100_000,
            created: ago(26),
            node: "attic",
            nodeId: "n-attic",
            remote: true,
          },
        ]
      : [
          {
            name: stamp(2),
            size: 222_034 + 65_564, // Archive and one vault companion pack.
            created: ago(2),
          },
        ];
    state.joinTokens = state.clustered
      ? [
          {
            id: "t7k2",
            createdAt: ago(30),
            expiresAt: ago(29),
            usedAt: ago(29.5),
            usedBy: "attic",
          },
          {
            id: "expired-example",
            createdAt: ago(2),
            expiresAt: ago(1),
          },
          {
            id: "q9wd",
            createdAt: ago(0.2),
            expiresAt: new Date(Date.now() + 40 * 60_000).toISOString(),
          },
        ]
      : [];
  }
  let seq = 1;

  // Seed collections from templates so the gallery isn't empty.
  for (const id of ["mood-edge-of-your-seat", "recently-added", "family-night", "short-under-90"]) {
    const t = TEMPLATES.find((x) => x.id === id)!;
    const spec = normalizeSpec({
      ...t.spec,
      // One seeded collection is only a row (not browseable in apps), renamed
      // so it does not share a name with the built-in Short on Time source.
      ...(id === "short-under-90" ? { name: "Weeknight wind-down" } : {}),
      id: `c${seq++}`,
      browseInApps: id !== "family-night" && id !== "short-under-90",
      updatedAt: NOW().toISOString(),
      lastBuiltAt: NOW().toISOString(),
    });
    spec.itemCount = evaluate(spec).total;
    Object.assign(spec, { ratingKey: String(20000 + seq) });
    state.collections.push(spec);
  }

  if (opts.collectionMemberDemo) {
    const spec = normalizeSpec({
      id: "31",
      name: "Weekend collection",
      mediaType: "movie",
      sources: [{ kind: "catalog" }],
      sort: "popularity",
      sortDesc: true,
      limit: 30,
      excludeKeys: catalog
        .filter(({ type }) => type === "movie")
        .slice(0, 2)
        .map(({ key }) => key),
    });
    state.collections.push({ ...spec, itemCount: evaluate(spec).total });
  }

  const collectionFavorites = new Set<string>();
  let collectionOrder: CollectionOrder = "existing";
  let collectionPositions = new Map<string, number>();
  const orderedCollections = () =>
    state.collections.toSorted((a, b) => {
      switch (collectionOrder) {
        case "alphabetical":
          return (a.sortTitle?.trim() || a.name).localeCompare(b.sortTitle?.trim() || b.name);
        case "newest":
          return state.collections.indexOf(b) - state.collections.indexOf(a);
        case "updated":
          return (b.updatedAt ?? "").localeCompare(a.updatedAt ?? "");
        case "size":
          return (b.itemCount ?? 0) - (a.itemCount ?? 0);
        case "custom":
          return (
            (collectionPositions.get(a.id!) ?? Infinity) -
            (collectionPositions.get(b.id!) ?? Infinity)
          );
        default:
          return 0;
      }
    });
  const demoBuildItems = new Map<string, TitleCard[]>();
  if (opts.keptLists) {
    const spec = normalizeSpec({
      id: KEPT_LIST_COLLECTION,
      name: "Westerns",
      sources: [{ kind: "mdblist", url: "https://mdblist.com/lists/demo/westerns" }],
      refresh: "daily",
      sort: "source",
      lastBuiltAt: new Date(Date.now() - 3 * 3600_000).toISOString(),
    });
    const { items } = evaluate(spec);
    demoBuildItems.set(KEPT_LIST_COLLECTION, items);
    state.collections.push({ ...spec, itemCount: items.length });
  }
  if (opts.collectionBuildDemo) {
    for (const [id, name] of [
      ["festival-picks", "Festival Picks"],
      ["weekend-watchlist", "Weekend Watchlist"],
    ] as const) {
      const spec = normalizeSpec({
        id,
        name,
        sources: [{ kind: "mdblist", url: `https://mdblist.com/lists/demo/${id}` }],
        refresh: "hourly",
        sort: "source",
        limit: id === "festival-picks" ? 5 : 6,
        lastBuiltAt: new Date(Date.now() - 3 * 3600_000).toISOString(),
      });
      const { items } = evaluate(spec);
      const savedItems =
        id === "festival-picks"
          ? [
              items[2]!,
              card(
                catalog.find(
                  (title) =>
                    title.type === "movie" && !items.some((item) => item.key === title.key),
                )!,
              ),
              items[0]!,
              items[3]!,
            ]
          : items;
      demoBuildItems.set(id, savedItems);
      state.collections.push({ ...spec, itemCount: savedItems.length });
    }
  }

  if (opts.collectionRowsDemo) {
    for (const [kind, name, description, updates] of [
      ["top-rated", "Top Rated", "TMDB’s top rated titles.", "live"],
      ["trending", "Trending", t("Titles trending on TMDB today or this week."), "live"],
      ["recently-added", "Recently Added", "Newest additions to a library", "live"],
      [
        "acclaimed-unseen",
        "Acclaimed & Unseen",
        "Highly rated films each viewer hasn't seen, ordered by their taste.",
        "viewer",
      ],
      [
        "genre-showcase",
        "Acclaimed in a Genre",
        "Well-rated, popular titles grouped by genre, with a fresh selection each day.",
        "viewer",
      ],
      [
        "newly-available-episodes",
        "Newly available episodes",
        t(
          "Episodes that became playable on this server in the time you choose, newest first, if any are still available.",
        ),
        "live",
      ],
      [
        "because-you-watched",
        "Because You Watched",
        "Titles similar to recent favourites, with a fresh selection each day.",
        "viewer",
      ],
    ] as const) {
      state.collections.push(
        normalizeSpec({
          id: `ether-row-${kind}`,
          name,
          description,
          mediaType: "mixed",
          updates,
          builtIn: true,
          sources: [{ kind: `ether-row:${kind}` }],
          itemCount: 0,
        }),
      );
    }
    for (const name of [
      "Featured movies",
      "Featured series",
      "New movies",
      "New series",
      "Popular movies",
      "Popular series",
    ]) {
      const shelf = name.toLowerCase().replace(" ", "-");
      state.collections.push(
        normalizeSpec({
          id: `ether-row-shelf--${shelf}`,
          name,
          description: "Titles chosen by this plugin.",
          mediaType: "mixed",
          builtIn: true,
          rowPluginId: "org.ether.cinema",
          rowPluginName: "Cinemeta",
          sources: [{ kind: "ether-row:shelf", params: { shelf } }],
          updates: "live",
          itemCount: 0,
        }),
      );
    }
  }

  if (opts.collectionBulkDemo) {
    const base = state.collections[0]!;
    state.collections.push({
      ...base,
      id: `c${seq++}`,
      name: "Saturday movie picks",
      ownerUserId: VIEWERS[1]!.id,
    });
    for (const [catalogId, name] of [
      ["spotlight", "Festival Spotlight"],
      ["indies", "Independent Cinema"],
    ]) {
      state.collections.push({
        ...base,
        id: `c${seq++}`,
        name: name!,
        folder: "Cinema Guide",
        addonSync: {
          addonId: "cinema-guide",
          addonName: "Cinema Guide",
          catalogId: catalogId!,
          catalogType: "movie",
          catalogKey: `movie/${catalogId}`,
        },
      });
    }
    state.collections.push({
      ...base,
      id: "builtin-weekend",
      name: "Weekend Picks",
      builtIn: true,
    });
  }

  const logSeverity: Record<string, number> = { DEBUG: -4, INFO: 0, WARN: 4, ERROR: 8 };
  const levels = ["DEBUG", "INFO", "INFO", "INFO", "WARN", "ERROR"];
  const logExamples = [
    { category: "server", component: "ether", message: "server status checked" },
    { category: "apps", component: "plex", message: "served hubs" },
    { category: "library", component: "metadata", message: "library details refreshed" },
    { category: "playback", component: "stream", message: "stream started" },
    { category: "sources", component: "resolver", message: "indexer budget low" },
    { category: "playback", component: "stream", message: "segment fetch failed" },
  ];
  let lastLogId = 0;
  for (let i = 0; i < 80; i++) {
    const example = logExamples[i % logExamples.length]!;
    state.logs.push({
      id: ++lastLogId,
      time: new Date(Date.now() - (80 - i) * 45000).toISOString(),
      level: levels[i % levels.length]!,
      severity: logSeverity[levels[i % levels.length]!],
      category: example.category,
      message: example.message,
      attrs: { component: example.component, user: "owner" },
    });
  }

  // ---- Collection evaluation ---------------------------------------------------

  function candidates(spec: CollectionSpec): FakeTitle[] {
    if (spec.watchOrder) {
      const source = spec.sources[0];
      return source?.kind === "titles"
        ? (source.keys ?? []).flatMap((key) => {
            const item = byKey.get(key);
            return item ? [item] : [];
          })
        : [];
    }
    const scope = spec.contentScope ?? [spec.mediaType];
    const allowed = (title: FakeTitle) =>
      scope.some((choice) => matchesCollectionScope(title, choice));
    const out = new Map<string, FakeTitle>();
    for (const s of spec.sources) {
      for (const t of sourceTitles(s)) if (allowed(t)) out.set(t.key, t);
    }
    return [...out.values()];
  }

  function sourceTitles(s: Source): FakeTitle[] {
    switch (s.kind) {
      case "catalog":
        return [...catalog, ...collectionBooks];
      case "ether-row:top-rated":
        return catalog
          .filter((t) => t.rating && t.votes > 0)
          .sort((a, b) => (b.rating ?? 0) - (a.rating ?? 0));
      case "ether-row:acclaimed-unseen":
        return catalog.filter((t) => t.type === "movie" && (t.rating ?? 0) >= 7.3);
      case "ether-row:genre-showcase":
        return catalog.filter((t) => (t.rating ?? 0) >= 7 && t.genres?.includes("Drama"));
      case "titles":
        return s.keys
          .map((k) => byKey.get(k) ?? collectionBookByRef.get(k))
          .filter((t): t is FakeTitle => Boolean(t));
      case "tmdbPerson":
        return catalog.filter((t) => t.people.includes(s.id));
      case "tmdbKeyword":
        return catalog.filter((t) => t.keywords.includes(s.id));
      case "tmdbCompany":
        return catalog.filter((t) => t.studio === s.id);
      case "tmdbNetwork":
        return catalog.filter((t) => t.network === s.id);
      case "tmdbCollection":
        return catalog.filter((t) => t.collectionId === s.id);
      case "watchProvider":
        return catalog.filter((t) => t.providers.includes(s.id));
      case "tmdbList":
        return [...catalog]
          .sort((a, b) => (hash(s.list + a.key) % 1000) - (hash(s.list + b.key) % 1000))
          .slice(0, 40);
      default:
        return catalog.filter((t) => hash(JSON.stringify(s) + t.key) % 5 === 0);
    }
  }

  function fieldValues(t: FakeTitle, field: string): (string | number | boolean)[] {
    switch (field) {
      case "tag":
        return ownerTags.get(t.key) ?? [];
      case "title":
        return t.itemRef ? [t.key, t.itemRef] : [t.key];
      case "genre":
        return t.genres ?? [];
      case "keyword":
        return t.keywords;
      case "person":
        return t.people;
      case "studio":
        return [t.studio];
      case "network":
        return t.network ? [t.network] : [];
      case "country":
        return [t.country];
      case "language":
        return [t.language];
      case "year":
        return t.year ? [t.year] : [];
      case "decade":
        return t.year ? [decadeOf(t.year)] : [];
      case "rating":
        return t.rating ? [t.rating] : [];
      case "votes":
        return t.votes > 0 ? [t.votes] : [];
      case "popularity":
        return t.popularity > 0 ? [t.popularity] : [];
      case "runtime":
        return t.runtimeMinutes ? [t.runtimeMinutes] : [];
      case "contentRating":
        return [t.contentRating ? canonicalRating(t.contentRating) : NOT_RATED];
      case "released":
        return [t.released];
      case "latestSeasonPremiere":
        return t.type === "show" && t.latestSeasonPremiere ? [t.latestSeasonPremiere] : [];
      case "latestEpisode":
        return t.type === "show" && t.latestEpisode ? [t.latestEpisode] : [];
      case "addedAt":
      case "etherAdded":
        return [t.addedAt.slice(0, 10)];
      case "displayAddedAt":
        return [t.type === "show" ? t.latestEpisode || t.released : t.released];
      case "watchProvider":
        return t.providers;
      case "collection":
        return t.collectionId ? [t.collectionId] : [];
      case "watched":
        return [hash("w" + t.key) % 4 === 0];
      case "inProgress":
        return [hash("p" + t.key) % 9 === 0];
      default:
        return [];
    }
  }

  type VisibilityGroup = { action?: string; mediaType: string; match: string; rules: Rule[] };
  function hiddenByRules(title: FakeTitle, groups: VisibilityGroup[], fallback: string) {
    const first = groups.find(
      (g) =>
        (g.mediaType === "mixed" || g.mediaType === title.type) &&
        (g.match === "any"
          ? g.rules.some((r) => matches(title, r))
          : g.rules.every((r) => matches(title, r))),
    );
    return first ? first.action !== "show" : fallback === "hide";
  }

  function matches(t: FakeTitle, r: Rule): boolean {
    if (r.field === "titleText")
      return typeof r.value === "string" && t.title.toLowerCase().includes(r.value.toLowerCase());
    if (r.field === "library") {
      if (r.value !== 10 || !arrDemoTitle) return false;
      return (t.key === arrDemoTitle.key) === (r.op === "is");
    }
    if (r.field === "group") {
      const children = r.value as Rule[];
      if (!children.length) return r.op !== "isNot";
      const hit =
        r.op === "in"
          ? children.some((child) => matches(t, child))
          : children.every((child) => matches(t, child));
      return r.op === "isNot" ? !hit : hit;
    }

    if (r.field === "viewer" && r.value && typeof r.value === "object") {
      const v = r.value as Record<string, unknown>;
      if (v.unwatched) return hash("w" + t.key) % 4 !== 0;
      if (v.inProgress) return hash("p" + t.key) % 9 === 0;
      if (v.onWatchlist) return hash("wl" + t.key) % 6 === 0;
      return hash("rt" + t.key) % 5 === 0;
    }
    if (r.field.startsWith("browse:")) {
      const bk = r.field.slice("browse:".length);
      if (bk === "playable") return true;
      if (bk === "debridCached") return hash("dc" + t.key) % 2 === 0;
      if (bk === "minRating") return (t.rating ?? 0) >= Number(r.value);
      if (bk === "maxRating") return (t.rating ?? 0) <= Number(r.value);
      if (bk === "yearFrom") return (t.year ?? 0) >= Number(r.value);
      if (bk === "yearTo") return (t.year ?? 0) <= Number(r.value);
      if (bk === "anime") return Boolean(t.genres?.includes("Animation")) === Boolean(r.value);
      if (bk === "kids") return Boolean(t.genres?.includes("Family")) === Boolean(r.value);
      return hash(bk + t.key) % 3 === 0;
    }
    if (r.field === "contentRating") return ratingMatches(t, r);
    const vals = fieldValues(t, r.field);
    if (!vals.length && ["rating", "votes", "popularity", "runtime"].includes(r.field))
      return false;
    const norm = (v: unknown) =>
      typeof v === "object" && v !== null && "key" in v ? (v as { key: unknown }).key : v;
    const eq = (a: unknown, b: unknown) =>
      String(norm(a)).toLowerCase() === String(norm(b)).toLowerCase();
    switch (r.op) {
      case "in":
        return Array.isArray(r.value) && r.value.some((v) => vals.some((x) => eq(x, v)));
      case "notIn":
        return !(Array.isArray(r.value) && r.value.some((v) => vals.some((x) => eq(x, v))));
      case "is":
        return vals.some((x) => eq(x, r.value));
      case "isNot":
        return !vals.some((x) => eq(x, r.value));
      case "gte":
        return vals.some((x) =>
          typeof x === "number" ? x >= Number(r.value) : String(x) >= String(r.value),
        );
      case "lte":
        return vals.some((x) =>
          typeof x === "number" ? x <= Number(r.value) : String(x) <= String(r.value),
        );
      case "between": {
        const [lo, hi] = Array.isArray(r.value) ? r.value : [];
        return vals.some((x) =>
          typeof x === "number"
            ? x >= Number(lo) && x <= Number(hi)
            : String(x) >= String(lo) && String(x) <= String(hi),
        );
      }
      case "within": {
        const since = new Date(Date.now() - durationMs(String(r.value))).toISOString().slice(0, 10);
        return vals.some((x) => String(x) >= since);
      }
      case "unknown":
        return vals.length === 0 || vals.every((x) => x === "" || x == null);
      case "known":
        return vals.some((x) => x !== "" && x != null);
    }
  }

  /** Content ratings compare by level, as on the server. */
  function ratingMatches(t: FakeTitle, r: Rule): boolean {
    const have = fieldValues(t, "contentRating")[0] as string;
    const want = (Array.isArray(r.value) ? r.value : [r.value]).map((v) =>
      canonicalRating(String(v)),
    );
    const bound = want[0] ?? "";
    const order = RATING_LEVELS.map((l) => l.value);
    switch (r.op) {
      case "in":
      case "is":
        return want.includes(have);
      case "notIn":
      case "isNot":
        return !want.includes(have);
      case "gte":
        return have !== NOT_RATED && order.indexOf(have) >= order.indexOf(bound);
      case "lte":
        return have !== NOT_RATED && order.indexOf(have) <= order.indexOf(bound);
    }
    return false;
  }

  function evaluate(spec: CollectionSpec, compareBuild = false) {
    const started = performance.now();
    const warnings: string[] = [];
    let items = candidates(spec).filter(({ key }) => !spec.excludeKeys?.includes(key));
    if (spec.rules.length)
      items = items.filter((t) =>
        spec.match === "any"
          ? spec.rules.some((r) => matches(t, r))
          : spec.rules.every((r) => matches(t, r)),
      );
    if (spec.exclude.length) items = items.filter((t) => !spec.exclude.some((r) => matches(t, r)));
    const dir = spec.sortDesc ? -1 : 1;
    const sorters: Record<string, (a: FakeTitle, b: FakeTitle) => number> = {
      popularity: (a, b) => (a.popularity - b.popularity) * dir,
      rating: (a, b) => ((a.rating ?? 0) - (b.rating ?? 0)) * dir,
      released: (a, b) => a.released.localeCompare(b.released) * dir,
      latestEpisode: (a, b) => {
        if (!a.latestEpisode && !b.latestEpisode) return 0;
        if (!a.latestEpisode) return 1;
        if (!b.latestEpisode) return -1;
        return a.latestEpisode.localeCompare(b.latestEpisode) * dir;
      },
      latestSeasonPremiere: (a, b) => {
        if (!a.latestSeasonPremiere && !b.latestSeasonPremiere) return 0;
        if (!a.latestSeasonPremiere) return 1;
        if (!b.latestSeasonPremiere) return -1;
        return a.latestSeasonPremiere.localeCompare(b.latestSeasonPremiere) * dir;
      },
      added: (a, b) => a.addedAt.localeCompare(b.addedAt) * dir,
      title: (a, b) => a.title.localeCompare(b.title) * dir,
      random: (a, b) =>
        (hash(a.key + new Date().toDateString()) % 997) -
        (hash(b.key + new Date().toDateString()) % 997),
      personal: (a, b) => (hash("me" + b.key) % 100) - (hash("me" + a.key) % 100),
    };
    const sorter = sorters[spec.sort];
    if (sorter) items.sort(sorter);
    if (
      spec.sources.some((s) =>
        [
          "traktList",
          "letterboxdList",
          "mdblist",
          "anilistList",
          "tmdbUserList",
          "stevenlu",
        ].includes(s.kind),
      )
    )
      warnings.push(
        "External lists are refreshed on the schedule; the preview shows the last fetched copy.",
      );
    if (items.length === 0 && spec.rules.length)
      warnings.push("No titles match every rule. Try “any” instead of “all”, or loosen a rule.");
    const total = spec.limit > 0 ? Math.min(spec.limit, items.length) : items.length;
    const limited = spec.limit > 0 ? items.slice(0, spec.limit) : items;
    const shown =
      spec.rotate && spec.rotate.size > 0 ? limited.slice(0, spec.rotate.size) : limited;
    const titleCard = (title: FakeTitle) => ({
      ...card(title),
      voteCount: title.votes || undefined,
      popularity: title.popularity || undefined,
    });
    return {
      total,
      ...(compareBuild ? { buildItems: limited.slice(0, 5000).map(titleCard) } : {}),
      matchedTotal: items.length,
      popularityRange,
      items: shown.slice(0, 60).map(titleCard),
      warnings,
      tookMs: Math.max(1, Math.round(performance.now() - started)) + 9,
    };
  }

  // ---- Personalization ---------------------------------------------------------------

  function taste(userId: number): TasteProfile {
    const seeds = TASTE_SEEDS[userId] ?? ["Drama"];
    const overrides = state.overrides.get(userId) ?? [];
    const genres = GENRES.map((g) => {
      const i = seeds.indexOf(g);
      let w = i >= 0 ? 0.9 - i * 0.18 : ((hash(g + userId) % 100) / 100) * 0.6 - 0.35;
      const o = overrides.find((x) => x.kind === "genre" && x.value === g);
      if (o) w = o.weight;
      return { name: g, weight: Math.round(w * 100) / 100 };
    }).sort((a, b) => b.weight - a.weight);
    return {
      userId,
      updatedAt: new Date(Date.now() - 3600_000).toISOString(),
      confidence: userId === 4 ? 0.22 : 0.55 + (userId % 3) * 0.12,
      genres,
      people: PEOPLE.slice(userId, userId + 5).map((p, i) => ({
        id: p.id,
        name: p.name,
        role: p.role,
        weight: Math.round((0.8 - i * 0.15) * 100) / 100,
        image: avatarFor(p.name),
      })),
      keywords: KEYWORDS.slice(0, 6).map((k, i) => ({
        name: k.name,
        weight: Math.round((0.7 - i * 0.22) * 100) / 100,
      })),
      decades: ["1970", "1980", "1990", "2000", "2010", "2020"].map((d, i) => ({
        decade: Number(d),
        weight: Math.round(Math.max(0, Math.sin((i + userId) / 2)) * 100) / 100,
      })),
      languages: [
        { code: "en", weight: 0.92 },
        { code: userId === 1 ? "ko" : "fr", weight: 0.31 },
        { code: "ja", weight: userId === 3 ? 0.4 : -0.1 },
      ],
      habits: {
        weeknightMinutes: userId === 3 ? 45 : 95,
        weekendMinutes: userId === 3 ? 120 : 170,
        preferredDevice: userId === 2 ? "mobile" : userId === 3 ? "tv" : "tv",
        bingeScore: userId === 1 ? 0.72 : 0.38,
        rewatchScore: userId === 3 ? 0.81 : 0.24,
        peakHours: userId === 3 ? [16, 17, 18] : [20, 21, 22],
      },
      overrides,
    };
  }

  function pickTitles(seed: string, n: number, filter?: (t: FakeTitle) => boolean): FakeTitle[] {
    const pool = filter ? catalog.filter(filter) : catalog;
    return [...pool]
      .sort((a, b) => (hash(seed + a.key) % 10007) - (hash(seed + b.key) % 10007))
      .slice(0, n);
  }

  // ---- Homes (layered Home Designer) ---------------------------------------------------

  function activity(): ActivityDay[] {
    const out: ActivityDay[] = [];
    for (let i = 29; i >= 0; i--) {
      const d = new Date(Date.now() - i * 86400000);
      const dow = d.getDay();
      const base = dow === 0 || dow === 6 ? 9 : 5;
      const plays = base + (hash(d.toDateString()) % 6);
      out.push({
        date: d.toISOString().slice(0, 10),
        plays,
        hours: Math.round(plays * 1.4 * 10) / 10,
        uniqueViewers: 1 + (hash("u" + d.toDateString()) % 4),
      });
    }
    return out;
  }

  function debridStatus() {
    const debrid = state.config.debrid;
    const providers = debrid?.providers ?? [];
    return {
      enabled: providers.some((p) => p.enabled && p.apiKey),
      cachedOnly: debrid?.cachedOnly ?? true,
      kinds: [
        {
          kind: "realdebrid",
          defaultBaseUrl: "https://api.real-debrid.com",
          label: "Real-Debrid",
          tokenUrl: "https://real-debrid.com/apitoken",
          blurb: "Stream torrents Real-Debrid already has.",
          capabilities: { deliveryChoice: true, bulkCacheCheck: false, torrentList: true },
          allowed: true,
        },
        {
          kind: "torbox",
          defaultBaseUrl: "https://api.torbox.app",
          label: "TorBox",
          tokenUrl: "https://torbox.app/settings",
          blurb: "Stream torrents TorBox already has.",
          capabilities: { bulkCacheCheck: true, torrentList: true },
          allowed: true,
        },
        {
          kind: "torrin",
          defaultBaseUrl: "https://api.torrin.app",
          label: "Torrin",
          tokenUrl: "https://torrin.app/app/settings",
          blurb: "Stream torrents Torrin already has.",
          capabilities: { bulkCacheCheck: true, torrentList: true },
          allowed: true,
        },
        {
          kind: "alldebrid",
          defaultBaseUrl: "https://api.alldebrid.com",
          label: "AllDebrid",
          tokenUrl: "https://alldebrid.com/apikeys",
          blurb: "Stream torrents AllDebrid already has.",
          capabilities: { deliveryChoice: true, bulkCacheCheck: false, torrentList: true },
          allowed: true,
        },
        {
          kind: "premiumize",
          defaultBaseUrl: "https://www.premiumize.me",
          label: "Premiumize",
          tokenUrl: "https://www.premiumize.me/account",
          blurb: "Stream torrents Premiumize already has.",
          capabilities: { deliveryChoice: true, bulkCacheCheck: true, torrentList: false },
          allowed: true,
        },
        {
          kind: "debridlink",
          defaultBaseUrl: "https://debrid-link.com",
          label: "Debrid-Link",
          tokenUrl: "https://debrid-link.com/webapp/apikey",
          blurb: "Stream torrents Debrid-Link already has.",
          capabilities: { bulkCacheCheck: false, torrentList: true },
          allowed: true,
        },
        {
          kind: "offcloud",
          defaultBaseUrl: "https://offcloud.com",
          label: "Offcloud",
          tokenUrl: "https://offcloud.com/#/account",
          blurb: "Stream torrents Offcloud already has.",
          capabilities: { bulkCacheCheck: true, torrentList: true },
          allowed: true,
        },
        {
          kind: "debridge",
          label: "Debridge",
          blurb: "Stream torrents Debridge already has.",
          capabilities: {
            deliveryChoice: true,
            bulkCacheCheck: true,
            torrentList: false,
            cacheVerdicts: true,
          },
          needsBaseUrl: true,
          allowed: true,
        },
        {
          kind: "easydebrid",
          label: "EasyDebrid",
          tokenUrl: "https://easydebrid.com/dashboard",
          capabilities: { bulkCacheCheck: true, cacheVerdicts: true, cachedPlaybackOnly: true },
          allowed: true,
        },
        {
          kind: "debrider",
          label: "Debrider",
          tokenUrl: "https://debrider.app/auth/login",
          capabilities: { bulkCacheCheck: true, cacheVerdicts: true, cachedPlaybackOnly: true },
          allowed: true,
        },
      ],
      engine: {
        openFiles: 1,
        blockBytes: 524288,
        memoryHits: 10,
        diskHits: 40,
        blocksFetched: 120,
        bytesFetched: 62914560,
        hedges: 2,
        hedgeWins: 1,
        linkRefreshes: 3,
        errors: 0,
      },
      providers: providers.map((p) => {
        const base = {
          id: p.id,
          name: p.name,
          kind: p.kind,
          enabled: p.enabled,
          priority: p.priority,
          accountSlots: 6,
          slots: state.clustered ? 2 : 6,
          requests: 0,
          failures: 0,
          cached: 0,
          notCached: 0,
          reused: 0,
          latency: {
            resolveMs: 0,
            linkMs: 0,
            connectMs: 0,
            ttfbMs: 0,
            throughputBps: 0,
            samples: 0,
          },
        };
        if (!p.enabled || !p.apiKey) return { ...base, state: "disabled" };
        if (p.id === "rd-1")
          return {
            ...base,
            state: "ok",
            lastError: "",
            requests: 48,
            failures: 1,
            cached: 17,
            notCached: 6,
            linksRefreshed: 3,
            reused: 5,
            api: {
              attempts: 156,
              endpoints: { add: 22, list: 9, info: 71, select: 20, link: 24, delete: 10 },
              retries: 2,
              limited: 2,
              http429: 2,
              listHits: 7,
              reuseHits: 5,
              rememberedHits: 18,
              firstPlays: 17,
              firstPlayCalls: 73,
            },
            latency: {
              resolveMs: 812.5,
              linkMs: 140.2,
              connectMs: 35.1,
              ttfbMs: 92.4,
              throughputBps: 48_000_000,
              samples: 12,
            },
            lastSuccess: new Date(Date.now() - 4 * 60_000).toISOString(),
          };
        if (p.id === "tb-1")
          return {
            ...base,
            state: "backoff",
            lastError: "rate limited by the service; retrying shortly",
            backoffUntil: new Date(Date.now() + 5 * 60_000).toISOString(),
            requests: 9,
            failures: 3,
            cached: 2,
            notCached: 4,
            linksRefreshed: 0,
            lastSuccess: new Date(Date.now() - 3 * 3600_000).toISOString(),
          };
        return { ...base, state: "ok" };
      }),
    };
  }

  // The database check the owner started (POST status/database/check): it
  // runs until databaseCheckEnds, then its result is the integrity line.
  let databaseCheckEnds: number | undefined;
  let databaseCheckFailed = opts.databaseCheck === "failed";
  let databaseCheckedAt: number | undefined;
  function databaseCheck(): { check?: { state?: string; error?: string; deferred?: boolean } } {
    if (opts.upgradingDatabase) return { check: { deferred: true } };
    if (opts.databaseCheck === "running") return { check: { state: "running" } };
    if (databaseCheckEnds !== undefined && Date.now() < databaseCheckEnds)
      return { check: { state: "running" } };
    if (databaseCheckEnds !== undefined && !databaseCheckFailed)
      databaseCheckedAt = databaseCheckEnds;
    if (databaseCheckFailed)
      return { check: { state: "failed", error: "sql: database is closed" } };
    return {};
  }

  function dashboard() {
    const session = catalog[3]!;
    const remoteTitle = catalog[1] ?? session;
    const overrideKbps = Math.max(0, Number(state.config.transcode.remoteUploadBudgetKbps) || 0);
    const measuredKbps = 42_000;
    const effectiveKbps = overrideKbps;
    const usableKbps = Math.round(effectiveKbps * 0.85);
    const uploadBudget = {
      enabled: overrideKbps > 0,
      source: overrideKbps > 0 ? "override" : "learning",
      overrideKbps,
      measuredKbps,
      measuredSamples: 18,
      effectiveKbps,
      usableKbps,
      etherRemoteKbps: 16_000,
      etherRemoteStreams: 2,
      budgetCappedStreams: Number(Boolean(overrideKbps && opts.remoteBudgetDemo)),
      otherPmsKbps: 6_500,
      otherPmsStreams: 1,
      totalUsedKbps: 22_500,
      otherServers: [
        {
          machineId: "pms-home",
          name: "Home Plex Server",
          source: "linked_pms",
          remoteStreams: 1,
          bandwidthKbps: 6_500,
          reachable: true,
          lastChecked: NOW().toISOString(),
        },
      ],
    };
    const pausedSession = { liveness: "paused", encoder: { phase: "released" } };
    const remoteSession = {
      ID: "s2",
      UserID: 3,
      Key: remoteTitle.key,
      ratingKey: Number(remoteTitle.key) || 0,
      TitleName: `${remoteTitle.title} (${remoteTitle.year})`,
      Username: "Jordan Lee",
      Client: {
        product: "Plex for iOS",
        deviceName: "iPad Pro",
        platform: "iOS",
        remote: true,
      },
      ip: "198.51.100.24",
      Decision: "transcode",
      decisionReason: opts.encodeSpeedDemo
        ? "Playing at a lower quality so the server can keep up."
        : overrideKbps
          ? "upload budget 8.0 Mbps (configured)"
          : "",
      decisionVideoCopy: false,
      decisionAudioCopy: false,
      bitrateKbps: 8000,
      bitrateCapKbps: 8000,
      bitrateCapSource: overrideKbps ? "upload_budget" : undefined,
      sourceVideo: "HEVC 2160p HDR10",
      outputVideo: "H.264 1080p SDR",
      sourceAudio: "TrueHD 7.1",
      outputAudio: "AAC 2.0",
      container: "mpegts",
      BytesServed: 1.4 * 1024 ** 3,
      sourceServedBytes: 1.4 * 1024 ** 3,
      sourceCachedBytes: 0.9 * 1024 ** 3,
      BufferedBytes: 92 * 1024 ** 2,
      BufferedUntil: 2250e9,
      SpeedBps: 1.05e6,
      StartedAt: new Date(Date.now() - 24 * 60000).toISOString(),
      Info: { size: 22.8 * 1024 ** 3, duration: 132 * 60 * 1e9, bitrateKbps: 23_400 },
      viewOffset: 34 * 60 * 1000,
      playbackSource: {
        sourceOrigin: "Usenet",
        releaseId: `mock-active-${remoteTitle.key}`,
        releaseName: `${remoteTitle.title.replace(/ /g, ".")}.${remoteTitle.year}.2160p.REMUX.HEVC.TrueHD`,
      },
      experience: {
        requested: true,
        pictured: true,
        startTime: 2.3e9,
        bufferEvents: 0,
        buffering: 0,
      },
      Resolution: {
        release: {
          name: `${remoteTitle.title.replace(/ /g, ".")}.${remoteTitle.year}.2160p.REMUX.HEVC.TrueHD`,
        },
      },
    };
    return {
      setupSteps: setupSteps(),
      names: [
        "cache",
        "catalog",
        "clients",
        "database",
        "debrid",
        "hwaccel",
        "indexers",
        "providers",
        "remote",
        "sessions",
        "updates",
        "upload-budget",
      ],
      setupComplete: state.config.setupComplete,
      version: state.boot.version,
      sections: {
        clients: clientsStatus(),
        updates: updateStatus(),
        "upload-budget": uploadBudget,
        cache: { used: 87 * 1024 ** 3, budget: state.config.cache.budgetBytes },
        database: state.clustered
          ? {
              clustered: true,
              state: "ok",
              reachable: true,
              held: 0,
              upgrade: databaseUpgrade(opts),
            }
          : {
              clustered: false,
              state: "ok",
              reachable: true,
              upgrade: databaseUpgrade(opts),
              ...databaseCheck(),
              shrink: opts.databaseShrink
                ? {
                    state: opts.databaseShrink,
                    reclaimableBytes: 1.5 * 2 ** 30,
                    needBytes: 2.3 * 2 ** 30,
                    days: 3,
                  }
                : undefined,
              integrity: opts.damagedDatabase
                ? {
                    ok: false,
                    findings: [
                      "*** in database main ***",
                      "Page 4127: btreeInitPage() returns error code 11",
                    ],
                    checked: new Date(Date.now() - 20 * 60_000).toISOString(),
                    tookSeconds: 1.2,
                  }
                : {
                    ok: true,
                    checked: new Date(databaseCheckedAt ?? Date.now() - 3 * 3600_000).toISOString(),
                    tookSeconds: databaseCheckedAt ? 4.2 : 0.9,
                  },
            },
        catalog: {
          movies: 24929,
          shows: 24298,
          browsableMovies: 24928,
          homeReleaseChecked: 24680,
          homeReleasePending: 248,
          browsableShows: 24298,
          lastSync: new Date(Date.now() - 5 * 3600_000).toISOString(),
          sync: { running: false, titlesSeen: 63500, titlesAdded: 284 },
          trending: ["movie", "show"].flatMap((mediaType) =>
            ["day", "week"].map((window) => ({
              mediaType,
              window,
              source: "TMDB",
              scope: "Global",
              titles: 200,
              state: "fresh",
              fetchedAt: new Date(Date.now() - 1800000).toISOString(),
            })),
          ),
        },
        debrid: debridStatus(),
        sources: {
          startup: [
            { protocol: "usenet", average: 2_140_000_000, last: 1_980_000_000, samples: 37 },
            { protocol: "torrent", average: 410_000_000, last: 380_000_000, samples: 22 },
          ],
        },
        hwaccel: opts.hwaccel ?? {
          os: "darwin",
          arch: "arm64",
          ffmpeg: "8.0.1",
          videoEncoderLimit:
            state.config.transcode?.maxTranscodes === -1
              ? 2
              : (state.config.transcode?.maxTranscodes ?? 2),
          videoEncoderLimitAutomatic: state.config.transcode?.maxTranscodes === -1,
          filtersProbed: true,
          toneMap: ["videotoolbox"],
          colour: ["zscale", "colorspace", "scale"],
          hwaccel: { name: "videotoolbox", encoders: ["h264_videotoolbox", "hevc_videotoolbox"] },
          enhancement: {
            backend: "nvenc-ngx",
            available: false,
            reason: "An NVIDIA RTX GPU and NVEnc are required on this server.",
            active: 0,
          },
        },
        indexers: (state.config.indexers ?? []).map((ix, i) => ({
          id: ix.id,
          indexer: ix.name,
          day: new Date().toISOString().slice(0, 10),
          hitsUsed: 6 + i * 15,
          hitsLimit: ix.unlimitedDailyLimit ? 0 : ix.dailyLimit,
          hitsRemaining:
            ix.unlimitedDailyLimit || ix.dailyLimit <= 0
              ? -1
              : Math.max(0, ix.dailyLimit - 6 - i * 15),
          ...(ix.unlimitedDailyLimit ? { unlimitedDailyLimit: true } : {}),
          grabsUsed: 3,
          grabsLimit: ix.dailyGrabs,
          grabsRemaining: ix.dailyGrabs > 0 ? Math.max(0, ix.dailyGrabs - 3) : -1,
          enabled: ix.enabled,
          torrent: ix.protocol === "torrent" || ix.kind === "stremio",
        })),
        providers: (state.config.usenet.providers ?? []).map((p, i) => ({
          id: p.id,
          name: p.name,
          host: p.host,
          backfill: p.backfill,
          state: "ok",
          configuredConnections: p.connections,
          activeConnections: i === 0 ? 6 : 0,
          ...(state.clustered ? { nodeShare: Math.ceil(p.connections / 3) } : {}),
        })),
        remote: {
          claimed: true,
          ownerUsername: "Morgan",
          publicAddress: opts.clusterFollower ? "http://203.0.113.7:32401" : "203.0.113.7",
          ...(opts.clusterFollower
            ? {
                clusterStatus: "ready",
                nodeWan: plexWAN,
                lastPublish: new Date(Date.now() - 60_000).toISOString(),
                plexReachable: true,
                plexReachableCheckedAt: new Date(Date.now() - 60_000).toISOString(),
              }
            : {}),
          remoteAccess: state.config.plex.remoteAccess,
          listed: true,
          presence: { connected: true },
          upnp: { active: true },
          plexDirectCertNotNeeded: opts.hostedHealth,
          cert: {
            present: true,
            verified: true,
            subject: "*.abc.plex.direct",
            reissueRequired: opts.hostedHealth,
            notBefore: new Date(Date.now() - 30 * 86400000).toISOString(),
            notAfter: new Date(Date.now() + 80 * 86400000).toISOString(),
          },
        },
        sessions: opts.liveProviderDemo
          ? [
              {
                ID: "live-sports",
                UserID: 2,
                Key: 0,
                TitleName: "Saturday Football",
                Username: "Sam Rivera",
                Client: {
                  product: "Plex for Apple TV",
                  deviceName: "Living Room",
                  platform: "tvOS",
                },
                Decision: "copy",
                decisionVideoCopy: true,
                decisionAudioCopy: true,
                BytesServed: 54 * 1024 ** 2,
                StartedAt: new Date(Date.now() - 4 * 60_000).toISOString(),
                Info: { bitrateKbps: 6900 },
                Failovers: 1,
                origin: "Live TV",
                liveChannel: {
                  id: "mock-sports",
                  name: "Sports Live",
                  number: "24",
                  provider: {
                    sourceName: "Northstar TV",
                    loginId: "primary",
                    loginLabel: "jo***",
                    loginSlot: 2,
                    loginLimit: 3,
                    localInUse: 2,
                  },
                  previousProvider: { sourceName: "Weekend Sports" },
                },
              },
            ]
          : [
              {
                ID: "s1",
                UserID: 2,
                Key: session.key,
                ratingKey: Number(session.key) || 0,
                TitleName: `${session.title} (${session.year})`,
                Username: "Sam Rivera",
                Client: {
                  product: opts.household ? "Jellyfin" : "Plex for Apple TV",
                  protocol: opts.household ? "jellyfin" : "plex",
                  deviceName: "Living Room",
                  platform: "tvOS",
                  remote: false,
                },
                ip: "192.168.1.42",
                Decision:
                  opts.pausedSessionDemo || opts.viewerConnectionDemo ? "transcode" : "directplay",
                decisionVideoCopy: !opts.pausedSessionDemo && !opts.viewerConnectionDemo,
                ...(opts.viewerConnectionDemo
                  ? { qualityFallback: mockViewerConnectionFallback }
                  : {}),
                ...(opts.pausedSessionDemo && !opts.viewerConnectionDemo ? pausedSession : {}),
                decisionAudioCopy: true,
                bitrateKbps: 6540,
                sourceVideo: "H.264 1080p SDR",
                outputVideo: "H.264 1080p SDR",
                sourceAudio: "EAC3 5.1",
                outputAudio: "EAC3 5.1",
                container: "mkv",
                BytesServed: 2.1 * 1024 ** 3,
                BufferedBytes: 183 * 1024 ** 2,
                BufferedUntil: 3000e9,
                SpeedBps: 3.2e6,
                StartedAt: new Date(Date.now() - 40 * 60000).toISOString(),
                Info: { size: 5.4 * 1024 ** 3, duration: 118 * 60 * 1e9, bitrateKbps: 6540 },
                viewOffset: 46 * 60 * 1000,
                origin: "Real-Debrid",
                experience: {
                  requested: true,
                  pictured: true,
                  startTime: 1.8e9,
                  bufferEvents: opts.viewerConnectionDemo ? 3 : 0,
                  buffering: opts.viewerConnectionDemo ? 8e9 : 0,
                },
                Resolution: {
                  release: {
                    id: `mock-active-${session.key}`,
                    name: `${session.title.replace(/ /g, ".")}.${session.year}.1080p.WEB-DL.H264`,
                  },
                },
              },
              ...(opts.pausedSessionDemo && opts.viewerConnectionDemo
                ? [{ ...remoteSession, ...pausedSession }]
                : opts.remoteBudgetDemo || opts.encodeSpeedDemo
                  ? [remoteSession]
                  : []),
            ],
      },
    };
  }

  const currentNotes = `## Console
- Release notes open in Ether after an update and can be reopened from Maintenance.
- Updates shows the last and next checks. Use **Check now** whenever you want to check manually.

## Playback
- Continue watching keeps your latest position when switching between apps.
- The activity page shows whether a stream plays directly or uses transcoding.`;
  const availableNotes = `## Libraries
- Library scans show which folder Ether is indexing.
- Search includes season and episode matches.

## Playback
- Subtitle changes keep the current release playing.`;
  let notesUnseen = opts.whatsNew === true;
  const availableVersion = "0.9.1";
  const notesUrl = "https://github.com/braedonsaunders/ether/releases";
  let lastUpdateCheck = Date.now() - 3600_000;
  let updateRequested = opts.updateState === "applying" || opts.updateState === "waiting-for-idle";
  let updateForced = opts.updateState === "applying";
  function updateStatus() {
    const mode = opts.updateState ?? "available";
    const hasUpdate = mode !== "none";
    const channel = state.config.updates.channel;
    const updatePhase = !hasUpdate
      ? "idle"
      : updateForced
        ? "applying"
        : mode === "downloading" && !updateRequested
          ? "downloading"
          : updateRequested || channel === "beta"
            ? "waiting-for-idle"
            : "waiting-for-window";
    return {
      enabled: true,
      current: state.boot.version,
      ...(hasUpdate
        ? {
            available: {
              version: availableVersion,
              kind: "binary",
              notes: availableNotes,
              notesUrl,
              staged: mode !== "downloading",
            },
          }
        : {}),
      capability: "self-apply",
      state: updatePhase,
      autoUpdate: state.config.updates.autoUpdate,
      channel,
      requested: hasUpdate && updateRequested,
      force: hasUpdate && updateForced,
      lastCheck: new Date(lastUpdateCheck).toISOString(),
      nextCheck: new Date(lastUpdateCheck + 6 * 3600_000).toISOString(),
      window: {
        start: state.config.updates.maintenanceStart ?? "03:00",
        end: state.config.updates.maintenanceEnd ?? "06:00",
        open: false,
      },
      activeSessions: 1,
      quietPeriodSeconds: 600,
      confirming: false,
    };
  }

  // ---- Cluster -----------------------------------------------------------------------

  // Transferable tables in the v0.4 SQLite schema, measured after all migrations.
  const moveTableTotal = 547;
  const moveCopyStarts = 1200;
  const moveVerifyStarts = 4300;
  let standalonePostgres =
    opts.databaseMove === "success" ||
    opts.databaseMove === "cleaned" ||
    opts.databaseMove === "standalone";
  let databaseAttempt: DatabaseAttempt =
    opts.databaseMove === "progress"
      ? {
          kind: "move",
          state: "running",
          stage: "copy",
          tables: Math.floor(moveTableTotal * 0.625),
          total: moveTableTotal,
          rows: 48500,
        }
      : opts.databaseMove === "failure"
        ? {
            kind: "move",
            state: "failed",
            stage: "copy",
            message:
              "The connection to PostgreSQL dropped while copying. Check the connection and use a fresh empty database to try again.",
          }
        : opts.databaseMove === "value"
          ? {
              kind: "move",
              state: "failed",
              stage: "copy",
              message:
                "PostgreSQL could not store a value from the {table} table ({column} column, {row}). Your server is still running on SQLite and nothing was changed. Report this message on GitHub so the next update can move it, then try again with a fresh empty database.",
              params: { table: "problem_playback_attempts", column: "id", row: 'id="a81f…"' },
            }
          : opts.databaseMove === "success"
            ? { kind: "move", state: "complete", stage: "restart" }
            : opts.databaseMove === "cleaned"
              ? { kind: "move", state: "complete", stage: "restart", cleaned: 3, merged: 1 }
              : { state: "idle" };
  let mockMoveStarted = 0;
  // `?databaseMove=environment` previews a server whose ETHER_DATABASE_URL opens PostgreSQL.
  const environmentDatabase = opts.databaseMove === "environment";
  // A switch started before setup finished has no backup stage, as on the server.
  let mockMoveFirstRun = false;
  let clusterSetupState = opts.clusterSetupFailed ? "failed" : "idle";
  let nodePaused = false;
  let mockLeaderId: string | undefined;
  const removedClusterNodes = new Set<string>();
  const nodeOverrides = new Map<
    string,
    {
      name?: string;
      roles?: string[];
      weight?: number;
      draining?: boolean;
      acceptRemoteTranscodes?: boolean;
      updateState?: string;
    }
  >();
  const nodeControls = new Map<
    string,
    { control: ClusterControl; patch?: ClusterControlRequest["patch"]; due?: number }
  >();
  // ?liveTVWorker=1 chooses the Live TV node; =offline also takes it offline;
  // =idle keeps Live TV on the server nodes so the node sits idle.
  let liveTVNode = opts.liveTVWorker && opts.liveTVWorker !== "idle" ? "n-tv" : "";
  function clusterNodes(): ClusterNode[] {
    const ago = (s: number) => new Date(Date.now() - s * 1000).toISOString();
    const nowIso = new Date().toISOString();
    const node = (n: Partial<ClusterNode> & { id: string; name: string }): ClusterNode => {
      const ov = nodeOverrides.get(n.id);
      const base: ClusterNode = {
        incarnation: `boot-${n.id}`,
        version: state.boot.version,
        addrs: [`http://${n.id}.test:32400`],
        caps: {
          transcode: true,
          hwAccel: "videotoolbox",
          egressIp: "203.0.113.7",
          egressDirectIp: "203.0.113.7",
          egressRoutes: {},
        },
        load: 0,
        startedAt: ago(86400),
        lastSeen: ago(3),
        leader: false,
        live: true,
        ...n,
      };
      const draining = ov?.draining ?? base.draining;
      const roles = ov?.roles !== undefined ? ov.roles : base.caps.roles;
      const weight = ov?.weight ?? base.caps.weight;
      const acceptRemoteTranscodes = ov?.acceptRemoteTranscodes ?? base.caps.acceptRemoteTranscodes;
      const leader = mockLeaderId ? base.id === mockLeaderId : base.leader;
      return {
        ...base,
        name: ov?.name ?? base.name,
        leader,
        draining,
        caps: {
          ...base.caps,
          roles,
          weight,
          acceptRemoteTranscodes,
          diagnostics: base.caps.diagnostics
            ? {
                ...base.caps.diagnostics,
                draining: !!draining,
                acceptingNew: !draining,
              }
            : undefined,
        },
      };
    };
    if (!state.clustered)
      return [node({ id: "n-solo", name: state.boot.serverName, leader: true, load: 1 })];
    const all: ClusterNode[] = [
      node({
        id: "n-den",
        name: "den",
        leader: true,
        load: 1,
        draining: nodePaused,
        caps: {
          transcode: true,
          hwAccel: "videotoolbox",
          hardwareDevices: [
            {
              name: "videotoolbox",
              device: "Apple M5 Max",
              encoder: "VideoToolbox",
              encoders: ["h264_videotoolbox", "hevc_videotoolbox"],
              available: true,
            },
          ],
          hardwareEncoderWorking: true,
          acceptRemoteTranscodes: false,
          weight: state.config.server.clusterWeight || 1,
          egressIp: "198.51.100.20",
          egressDirectIp: "203.0.113.7",
          egressRoutes: { livetv: "198.51.100.20", debrid: "198.51.100.20" },
          diagnostics: {
            sampledAt: nowIso,
            readyExisting: true,
            acceptingNew: !nodePaused,
            draining: nodePaused,
            cpuPercent: 18,
            memoryUsedBytes: Math.round(1.4 * 1024 ** 3),
            memoryTotalBytes: 64 * 1024 ** 3,
            transcodes: 1,
            transcodeCapacity: 4,
            sourceConnections: 4,
            sourceConnectionCapacity: 20,
          },
        },
      }),
      ...(opts.liveTVWorker
        ? [
            node({
              id: "n-tv",
              name: "tv-box",
              live: opts.liveTVWorker !== "offline",
              ...(opts.liveTVWorker === "offline" ? { lastSeen: ago(720) } : {}),
              addrs: [],
              caps: {
                roles: ["livetv"],
                transcode: true,
                liveTVWorker: liveTVNode === "n-tv",
                diagnostics: {
                  sampledAt: nowIso,
                  readyExisting: true,
                  acceptingNew: true,
                  draining: false,
                  ...(liveTVNode === "n-tv"
                    ? {}
                    : {
                        inactive: true,
                        inactiveReason: liveTVNode
                          ? ("liveTVOtherNode" as const)
                          : ("liveTVServerNodes" as const),
                      }),
                },
              },
            }),
          ]
        : []),
      ...(opts.clusterFollower
        ? [node({ id: "n-living-room", name: "living-room", addrs: ["http://203.0.113.7:32401"] })]
        : []),
      node({
        id: "n-attic",
        name: "attic",
        draining: true,
        load: 2,
        caps: {
          transcode: true,
          hwAccel: "nvenc",
          hardwareDevices: [
            {
              name: "nvenc",
              device: "RTX 4080",
              encoder: "NVENC",
              encoders: ["h264_nvenc", "hevc_nvenc"],
              available: true,
            },
          ],
          hardwareEncoderWorking: true,
          weight: 2,
          egressIp: "203.0.113.7",
          egressDirectIp: "203.0.113.7",
          egressRoutes: {},
          diagnostics: {
            sampledAt: nowIso,
            readyExisting: true,
            acceptingNew: false,
            draining: true,
            cpuPercent: 42,
            memoryUsedBytes: Math.round(6.2 * 1024 ** 3),
            memoryTotalBytes: 32 * 1024 ** 3,
            transcodes: 2,
            transcodeCapacity: 6,
          },
        },
      }),
      node({
        id: "n-source",
        name: "source-02",
        load: 3,
        caps: {
          roles: ["source"],
          transcode: false,
          weight: 2,
          diagnostics: {
            sampledAt: nowIso,
            readyExisting: true,
            acceptingNew: true,
            draining: false,
            cpuPercent: 12,
            memoryUsedBytes: Math.round(2.1 * 1024 ** 3),
            memoryTotalBytes: 16 * 1024 ** 3,
            sourceConnections: 8,
            sourceConnectionCapacity: 30,
          },
        },
      }),
      node({
        id: "n-edge",
        name: "edge-01",
        load: 4,
        caps: {
          roles: ["delivery"],
          transcode: false,
          weight: 1,
          diagnostics: {
            sampledAt: nowIso,
            readyExisting: true,
            acceptingNew: true,
            draining: false,
            cpuPercent: 9,
            memoryUsedBytes: Math.round(1.2 * 1024 ** 3),
            memoryTotalBytes: 8 * 1024 ** 3,
          },
        },
      }),
      node({
        id: "n-garage",
        name: "garage",
        version: "0.8.4",
        live: false,
        lastSeen: ago(3 * 3600),
        caps: {
          transcode: true,
          egressIp: "198.51.100.20",
          egressDirectIp: "",
          egressRoutes: null,
        },
      }),
    ];
    return all.filter((n) => !removedClusterNodes.has(n.id));
  }

  function clusterStatus(): ClusterStatus {
    const nodes = clusterNodes();
    const self = nodes[opts.clusterFollower ? 1 : 0] ?? nodes[0]!;
    const leader = nodes.find((n) => n.leader)?.id ?? nodes[0]!.id;
    // Mirrors internal/app egressWarning: live nodes' effective Debrid address.
    const byIP = new Map<string, string[]>();
    for (const n of nodes) {
      if (!n.live || (n.caps.roles?.length && !n.caps.roles.includes("source"))) continue;
      const routed = n.caps.egressRoutes?.debrid;
      const ip = routed !== undefined ? routed : n.caps.egressDirectIp;
      if (ip) byIP.set(ip, [...(byIP.get(ip) ?? []), n.name]);
    }
    const warnings =
      byIP.size > 1
        ? [
            `nodes use different public addresses for debrid (${[...byIP]
              .sort()
              .map(([ip, names]) => `${ip}: ${names.sort().join(", ")}`)
              .join(
                "; ",
              )}); a debrid account can be limited when it is used from more than one address`,
          ]
        : undefined;
    const versions: Record<string, string[]> = {};
    for (const n of nodes) {
      if (!n.live) continue;
      versions[n.version] = [...(versions[n.version] ?? []), n.name];
    }
    const versionKeys = Object.keys(versions).sort();
    const latestVersion = versionKeys[versionKeys.length - 1] ?? self.version;
    const behindNodes = nodes
      .filter((n) => n.live && n.version !== latestVersion)
      .map((n) => n.name);
    const selfDraining = Boolean(self.draining);
    return {
      mockConsole: {
        // Explicit synthetic diagnostic evidence, independent of heartbeat liveness.
        // An idle node reports itself inactive in its own diagnostics, which
        // the page reads as Idle; an observation here would override that.
        health: Object.fromEntries(
          nodes
            .filter((n) => !n.caps?.diagnostics?.inactive)
            .map((n) => [
              n.id,
              {
                nodeId: n.id,
                boot: n.incarnation!,
                sampledAt: new Date().toISOString(),
                level: n.id === "n-garage" ? ("error" as const) : ("ok" as const),
              },
            ]),
        ),
        metrics: Object.fromEntries(
          nodes.map((n, i) => [
            n.id,
            { transcodes: i === 1 ? 2 : 0, capacity: i === 1 ? 8 : 4, load: i === 1 ? 63 : 18 },
          ]),
        ),
        events: [
          { node: "attic", kind: "drain", at: new Date(Date.now() - 60000).toISOString() },
          { node: "den", kind: "failover", at: new Date(Date.now() - 180000).toISOString() },
          { node: "source-02", kind: "join", at: new Date(Date.now() - 600000).toISOString() },
        ],
        transition: { node: "n-attic", role: "transcode", phase: "drain" },
      },
      selfRuntime: {
        nodeId: self.id,
        boot: self.incarnation!,
        runtimeSampledAt: new Date().toISOString(),
        protocol: 1,
        started: true,
        readyExisting: true,
        acceptingNew: !selfDraining,
        draining: selfDraining,
      },
      warnings,
      liveTV: state.clustered ? mockLiveTVPlacement(nodes, liveTVNode) : undefined,
      mode: state.clustered ? "postgres" : "solo",
      engine: state.clustered || standalonePostgres ? "postgres" : "sqlite",
      self,
      leader,
      epoch: state.clustered ? 4 : 1,
      nodes,
      deploymentManaged: false,
      selfUpdateSupported: true,
      upgrade: {
        latestVersion,
        skewed: versionKeys.length > 1,
        versions,
        behindNodes,
        schemaAhead: false,
      },
      ...(state.clustered
        ? {
            health: {
              channel: "ether_cluster",
              busConnected: true,
              lastHeartbeat: new Date(Date.now() - 2000).toISOString(),
              clockSkewNs: 12_000_000,
            },
          }
        : {}),
    };
  }

  const metadata = createMetadataMock(
    () => state.config.posters,
    () => !!metadataSources().find((source) => source.id === "fanart")?.configured,
  );
  const mediux = createMediuxMock((key) => {
    const title = byKey.get(key);
    if (!title) return null;
    const seasons = manualSeasons.get(title.key)?.map((row) => row.number);
    return { key: title.key, title: title.title, type: title.type, seasons };
  });
  const plexWatch = new Map<
    number,
    {
      connected: boolean;
      direction: number;
      importInterval: number;
      lastImport: number;
      lastFullImport: number;
      lastSend: number;
      nextImport: number;
      problem: string;
      needsReconnect: boolean;
      pending: number;
      failed: number;
      restricted: boolean;
      pinCode?: string;
      pinUrl?: string;
      accountMatch: boolean;
      username?: string;
      plexId?: number;
    }
  >();

  const ops = createOpsMock({
    startup: opts.startup,
    pace: opts.opsPace,
    viewers: opts.viewers,
    restore: opts.restore,
    clustered: () => state.clustered,
    backups: () => state.backups,
  });

  const viewerStreamRules = new Map<string, unknown>();
  const restoredHidden = new Set<string>();
  let nextMockPlexViewerId = 200;
  const mockPlexCandidateServers = [
    {
      serverId: 1,
      serverName: "Living room PMS",
      plexDirectoryTotal: 42,
      filteredOutCount: 19,
      accounts: [
        {
          serverId: 1,
          serverName: "Living room PMS",
          accountId: 1,
          accountName: "Alex Rivera",
          isOwner: true,
          matchedViewerId: 1,
          matchedViewerName: "Alex Rivera",
          matchedViewerUsername: "owner",
          plexRelation: "owner",
          plexSources: ["owner"],
        },
        {
          serverId: 1,
          serverName: "Living room PMS",
          accountId: 1003,
          accountName: "The Kids",
          isOwner: false,
          matchedViewerId: 3,
          matchedViewerName: "The Kids",
          matchedViewerUsername: "kids",
          plexUsername: "kids",
          plexRelation: "home",
          plexSources: ["home", "ether_share"],
        },
        {
          serverId: 1,
          serverName: "Living room PMS",
          accountId: 10421011,
          accountName: "Morgan Rivera",
          isOwner: false,
          matchedViewerId: 0,
          plexUsername: "morganr",
          plexRelation: "home",
          plexSources: ["home", "managed_home", "pms_share"],
        },
        {
          serverId: 1,
          serverName: "Living room PMS",
          accountId: 1004,
          accountName: "Jordan Lee",
          isOwner: false,
          matchedViewerId: 4,
          matchedViewerName: "Jordan Lee",
          matchedViewerUsername: "jordan",
          plexUsername: "jordan",
          plexRelation: "shared",
          plexSources: ["ether_share", "pms_share"],
        },
        {
          serverId: 1,
          serverName: "Living room PMS",
          accountId: 25815033,
          accountName: "Sam Rivera",
          isOwner: false,
          matchedViewerId: 0,
          suggestedViewerId: 2,
          suggestedViewerName: "Sam Rivera",
          plexUsername: "samr",
          plexRelation: "shared",
          plexSources: ["pms_share", "friend"],
        },
        {
          serverId: 1,
          serverName: "Living room PMS",
          accountId: 703916194,
          accountName: "Alice Chen",
          isOwner: false,
          matchedViewerId: 0,
          plexUsername: "alice99",
          plexRelation: "shared",
          plexSources: ["ether_share", "pms_share"],
        },
        {
          serverId: 1,
          serverName: "Living room PMS",
          accountId: 99002211,
          accountName: "Devon Patel",
          isOwner: false,
          matchedViewerId: 0,
          plexUsername: "dpatel",
          plexRelation: "pending",
          plexSources: ["pending_invite"],
        },
        {
          serverId: 1,
          serverName: "Living room PMS",
          accountId: 88123456,
          accountName: "Taylor Brooks",
          isOwner: false,
          matchedViewerId: 0,
          plexUsername: "tbrooks",
          plexRelation: "friend",
          plexSources: ["community_friend", "friend"],
        },
        {
          serverId: 1,
          serverName: "Living room PMS",
          accountId: 143639010,
          accountName: "Patricson Poliard",
          isOwner: false,
          matchedViewerId: 0,
          plexRelation: "historical",
          plexSources: ["pms_history"],
        },
      ] as Array<{
        serverId: number;
        serverName: string;
        accountId: number;
        accountName: string;
        isOwner: boolean;
        matchedViewerId: number;
        matchedViewerName?: string;
        matchedViewerUsername?: string;
        suggestedViewerId?: number;
        suggestedViewerName?: string;
        plexUsername?: string;
        plexRelation?: string;
        plexSources?: string[];
      }>,
    },
  ];

  // ---- Router ------------------------------------------------------------------------

  const viewerRecommendationLanguages = new Map<number, string[]>();
  const viewerMetadataLanguages = new Map<number, string>();
  const viewerCatalogRules = new Map<number, unknown>();

  const booksIcon = `data:image/svg+xml,${encodeURIComponent(
    '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" rx="14" fill="#6d28d9"/><path d="M14 17h9a9 9 0 0 1 9 9v23a9 9 0 0 0-9-9h-9zm36 0h-9a9 9 0 0 0-9 9v23a9 9 0 0 1 9-9h9z" fill="none" stroke="#f5f3ff" stroke-width="3.5" stroke-linejoin="round"/></svg>',
  )}`;
  const audiobookshelfIcon = `data:image/svg+xml,${encodeURIComponent(
    '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect width="64" height="64" rx="14" fill="#92400e"/><path d="M18 34a14 14 0 0 1 28 0v10a4 4 0 0 1-4 4h-3V35h7M18 35h7v13h-3a4 4 0 0 1-4-4z" fill="none" stroke="#fef3c7" stroke-width="3.5" stroke-linecap="round" stroke-linejoin="round"/></svg>',
  )}`;
  const mockAudiobookshelf = {
    enabled: true,
    configured: true,
    values: {
      serverUrl: "https://audio.home.example",
      apiToken: "Saved",
    } as Record<string, unknown>,
  };
  const mockArrTitles = new Set<string>();
  /** How far Keep is with the titles of a connection; each question brings it on. */
  const mockArrKeep = new Map<string, "reading" | "ready" | "running">();
  function arrKeep(row: { id: string; kind: string }, method: string, to?: string) {
    const { config } = state;
    const was = mockArrKeep.get(row.id);
    if (method === "DELETE") mockArrKeep.delete(row.id);
    else if (method === "POST") mockArrKeep.set(row.id, to === "confirm" ? "running" : "reading");
    else if (was === "reading") mockArrKeep.set(row.id, "ready");
    else if (was === "running") mockArrKeep.delete(row.id);
    const step = (method === "GET" && was) || mockArrKeep.get(row.id) || "none";
    const show = row.kind === "sonarr";
    const answer = { state: step, titles: 0, read: 0, films: 0, shows: 0, episodes: 0, files: 0 };
    const rest = {
      disk: 0,
      unwanted: 0,
      kept: 0,
      unmonitored: 0,
      idle: 0,
      unrecognized: 0,
      unknown: 0,
    };
    if (step === "none") return { ...answer, ...rest };
    const noAdds = (config.debrid?.providers ?? []).every((d) => !d.enabled);
    if (step === "running")
      return {
        ...answer,
        ...rest,
        titles: 420,
        read: 420,
        waits: 3,
        waitsFor: ["Real-Debrid"],
        noAdds,
      };
    if (step !== "ready") return { ...answer, ...rest, titles: 420, read: 180 };
    return {
      ...answer,
      titles: 420,
      read: 420,
      ...(show ? { shows: 390, episodes: 4210 } : { films: 390 }),
      unmonitored: 8,
      idle: 9,
      unrecognized: 1,
      files: 371,
      disk: 6,
      unwanted: 8,
      kept: 12,
      noAdds,
      profiles: [
        { id: 1, name: "HD-1080p", titles: 300, profile: "1080p" },
        { id: 2, name: "Ultra-HD", titles: 98 },
      ],
      choices: (config.quality.profiles ?? []).map((p) => p.name),
      unknown: 1,
      leftOut: [
        show
          ? { name: "Harbour Lights", year: 2019, why: "unknown", episodes: ["S01E09"], of: 3 }
          : { name: "Glass Harbour", year: 2019, why: "unknown" },
      ],
      cut: ["Offcloud"],
    };
  }
  const arrDemoTitle = opts.arrDemo ? catalog.find((title) => title.type === "movie") : undefined;
  const mockArr: {
    id: string;
    kind: string;
    name: string;
    url: string;
    apiKey: string;
    disabled?: boolean;
    mode?: "readonly" | "full";
    handleDownloads?: boolean;
    downloadClient?: Record<string, unknown>;
    downloadStatus?: {
      registered: boolean;
      lastGrab?: number;
      lastSuccessfulGrabAt?: number;
      lastGrabErrorAt?: number;
      grabError?: string;
      grabErrorAction?: "retry" | "failed_history";
      etherUrl?: string;
      folderPath?: string;
      folderState?: "visible" | "missing";
    };
    defaultCompletedFolder?: string;
    live?: boolean;
    lastEvent?: number;
    webhookBaseUrl?: string;
    arrPath?: string;
    etherPath?: string;
    mountPairs?: { arrPath: string; etherPath: string }[];
    folderError?: string;
    rootFolder?: string;
    qualityProfileId?: number;
    tagIds?: number[];
    monitor?: string;
    seasonFolder?: boolean;
  }[] = [
    {
      id: "demo-radarr",
      kind: "radarr",
      name: "Home server",
      url: "http://radarr.example:7878",
      apiKey: "••••",
      mode: "full",
      handleDownloads: true,
      defaultCompletedFolder: "/data/arr-completed",
      downloadStatus: {
        registered: true,
        lastGrab: Date.parse("2026-12-15T00:05:00Z") / 1000,
        lastSuccessfulGrabAt: 1796317200 * 1_000_000,
        lastGrabErrorAt: Date.parse("2026-12-15T00:05:00Z") * 1000,
        grabError: "The download has too many missing pieces",
        grabErrorAction: "failed_history",
        etherUrl: "http://ether.example:32400",
        folderPath: "/downloads/ether",
        folderState: "visible",
      },
      live: true,
      lastEvent: Math.floor(Date.now() / 1000),
      webhookBaseUrl: "https://ether.example",
      arrPath: "/media",
      etherPath: "/mnt/media",
      mountPairs: [{ arrPath: "/debrid", etherPath: "/mnt/zurg" }],
      rootFolder: "/media",
      qualityProfileId: 1,
    },
    {
      id: "demo-sonarr",
      kind: "sonarr",
      monitor: "future",
      seasonFolder: true,
      name: "Home server",
      url: "http://sonarr.example:8989",
      apiKey: "••••",
      mode: "full",
      defaultCompletedFolder: "/data/arr-completed",
      downloadStatus: {
        registered: false,
        etherUrl: "http://ether.example:32400",
        folderState: "missing",
      },
      live: true,
      lastEvent: Math.floor(Date.now() / 1000),
      webhookBaseUrl: "https://ether.example",
      arrPath: "/media",
      etherPath: "/mnt/media",
      mountPairs: [{ arrPath: "/debrid", etherPath: "/mnt/zurg" }],
      rootFolder: "/media",
      qualityProfileId: 1,
    },
  ];
  const mockListSources = collectionSourceDescriptors
    .filter((descriptor) => descriptor.id !== "catalog" && descriptor.id !== "friendsWatchlist")
    .map((descriptor) => ({
      id: descriptor.id,
      name: descriptor.label.source,
      owner: "",
      group: "list",
      pluginId: undefined,
      descriptor,
      mediaTypes:
        descriptor.id === "tmdbNetwork"
          ? ["show"]
          : ["tmdbCollection", "letterboxdList", "stevenlu"].includes(descriptor.id)
            ? ["movie"]
            : ["movie", "show"],
      enabled: true,
      health: "unknown",
      libraries: [],
    }));
  const subsonicId = "plugin:ether.music:subsonic";
  const subsonicEnabled = () =>
    state.config.setupComplete && (state.config.frontends?.[subsonicId]?.enabled ?? true);
  const pickedTitles = new Map<number, Set<string>>();
  const removedPickedTitles = new Map<number, Set<string>>();
  const isPickable = (lib: Record<string, unknown>) =>
    !lib.pluginId &&
    ((lib.source === "collection" && !!lib.collectionId) ||
      (lib.source === "catalogue" && Array.isArray(lib.sources) && lib.sources.includes("manual")));
  const pickableMembers = (lib: Record<string, unknown>): Set<string> => {
    const out = new Set<string>(pickedTitles.get(Number(lib.id)) ?? []);
    if (lib.source === "collection" && lib.collectionId) {
      const col = state.collections.find((c) => c.id === String(lib.collectionId));
      if (col) {
        for (const item of evaluate(col).items) out.add(item.key);
      }
    }
    const removed = removedPickedTitles.get(Number(lib.id));
    if (removed) {
      for (const key of removed) out.delete(key);
    }
    return out;
  };
  const mockLibs: Record<string, unknown>[] = [
    {
      id: 1,
      key: "movies",
      name: "Movies",
      source: "builtin",
      mediaType: "movie",
      sort: 1,
      hidden: false,
      createdAt: "2026-01-01T00:00:00Z",
      updatedAt: "2026-01-01T00:00:00Z",
      itemCount: 1200,
    },
    {
      id: 2,
      key: "shows",
      name: "TV Shows",
      source: "builtin",
      mediaType: "show",
      sort: 2,
      hidden: false,
      createdAt: "2026-01-01T00:00:00Z",
      updatedAt: "2026-01-01T00:00:00Z",
      itemCount: 800,
    },
    {
      id: 3,
      key: "pk-demo-book",
      name: "Books",
      source: "plugin",
      pluginId: "demo",
      kindKey: "book",
      present: {
        vela: { type: "movies" },
        mediaBrowser: { collectionType: "books", itemTypes: { book: "Book" } },
      },
      sort: 3,
      hidden: false,
      createdAt: "2026-01-01T00:00:00Z",
      updatedAt: "2026-01-01T00:00:00Z",
      itemCount: 2,
      pluginName: "Demo books",
      logo: booksIcon,
      kind: {
        key: "book",
        label: "Books",
        media: "book",
        library: { name: "Books", icon: "assets/books.svg" },
        levels: [{ key: "book", label: "Book", role: "book", playable: true }],
        fields: [
          { key: "author", type: "people", label: "Author", indexed: true },
          {
            key: "subject",
            type: "strings",
            label: "Subject",
            indexed: true,
            values: [
              "Science Fiction",
              "Space Opera",
              "Cyberpunk",
              "Classic Literature",
              "Solarpunk",
              "Historical Fiction",
            ],
          },
          { key: "series", type: "string", label: "Series", indexed: true },
          { key: "publisher", type: "string", label: "Publisher", indexed: true },
          {
            key: "format",
            type: "enum",
            label: "Format",
            indexed: true,
            enum: ["Hardcover", "EPUB", "Audiobook", "Paperback"],
          },
          { key: "pages", type: "int", label: "Page count", indexed: true },
          { key: "duration", type: "duration", label: "Audio length", indexed: true },
          { key: "published", type: "date", label: "Published", indexed: true },
          { key: "abridged", type: "bool", label: "Abridged", indexed: true },
          { key: "language", type: "string", label: "Book language", indexed: true },
        ],
        present: {},
        browse: {
          sorts: ["title", "added", "year", "rating"],
          facets: ["author", "subject", "series"],
          search: true,
        },
        sync: { mode: "push" },
      },
      sync: { pluginId: "demo", kindKey: "book", generation: 1, items: 2 },
    },
  ];
  if (arrDemoTitle) {
    mockLibs.push({
      id: 10,
      key: "radarr-movies",
      name: "Radarr movies",
      source: "catalogue",
      sources: ["arr:demo-radarr"],
      rules: [],
      mediaType: "movie",
      sort: 10,
      hidden: false,
      createdAt: "2026-01-01T00:00:00Z",
      updatedAt: "2026-01-01T00:00:00Z",
    });
  }
  mockLibs.push({
    id: 4,
    key: "weekend",
    name: "Weekend movies",
    source: "catalogue",
    sources: [
      "stremio:cinemeta:popular",
      "stremio:cinemeta:classics",
      'list:movie:{"kind":"mdblist","url":"https://mdblist.com/lists/demo/weekend-movies"}',
    ],
    rules: [],
    sort: 4,
    hidden: true,
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
  });
  mockLibs.push({
    id: 5,
    key: "weekend-collection",
    name: "Weekend collection",
    source: "collection",
    sources: ["collection:31"],
    collectionId: 31,
    mediaType: "movie",
    sort: 5,
    hidden: true,
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
  });
  mockLibs.push({
    id: 6,
    key: "family-films",
    name: "Family films",
    source: "catalogue",
    sources: ["tmdb-movies"],
    rules: [
      {
        name: "",
        action: "show",
        mediaType: "movie",
        match: "all",
        rules: [{ field: "genre", op: "in", value: ["Family"] }],
      },
    ],
    visibilityDefault: "hide",
    sort: 6,
    hidden: true,
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
  });
  mockLibs.push({
    id: 7,
    key: "anime-shows",
    name: "Anime Shows",
    source: "catalogue",
    sources: ["tmdb-tv"],
    mediaType: "show",
    rules: [
      {
        name: "",
        action: "show",
        mediaType: "show",
        match: "all",
        rules: [{ field: "genre", op: "in", value: ["Animation"] }],
      },
    ],
    visibilityDefault: "hide",
    sort: 7,
    hidden: false,
    itemCount: 4500,
  });
  mockLibs.push({
    id: 8,
    key: "pk-demo-clips",
    name: "Studio Clips",
    source: "plugin",
    pluginId: "demo-clips",
    kindKey: "clip",
    present: {
      vela: { type: "movies" },
      plex: { base: "movie" },
      mediaBrowser: { collectionType: "movies", itemTypes: { clip: "Movie" } },
      stremio: { type: "movie" },
      xtream: { category: "movie" },
      silo: { type: "movies" },
    },
    sort: 8,
    hidden: false,
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
    itemCount: 24,
    pluginName: "Studio Clips",
    kind: {
      key: "clip",
      label: "Clips",
      media: "video",
      library: { name: "Studio Clips", card: "landscape" },
      levels: [{ key: "clip", label: "Clip", role: "item", playable: true }],
      present: { vela: { type: "movies" } },
      browse: { sorts: ["added", "title"], search: true },
      sync: { mode: "push" },
    },
    sync: { pluginId: "demo-clips", kindKey: "clip", generation: 1, items: 24 },
  });
  mockLibs.push({
    id: 9,
    key: "pk-ether.music",
    name: "Music",
    source: "plugin",
    pluginId: "ether.music",
    kindKey: "recording",
    present: {
      vela: { type: "shows" },
      plex: { base: "artist" },
      mediaBrowser: {
        collectionType: "music",
        itemTypes: { album: "MusicAlbum", track: "Audio" },
      },
    },
    sort: 9,
    hidden: false,
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
    itemCount: 18,
    pluginName: "Ether Music",
    kind: {
      key: "recording",
      label: "Field recordings",
      media: "music",
      library: { name: "Music", card: "square" },
      levels: [
        { key: "album", label: "Album", role: "album", container: true },
        { key: "track", label: "Track", role: "track", playable: true },
      ],
      present: {
        mediaBrowser: {
          collectionType: "music",
          itemTypes: { album: "MusicAlbum", track: "Audio" },
        },
      },
      browse: { sorts: ["title", "added"], search: true },
      sync: { mode: "push" },
    },
    sync: { pluginId: "ether.music", kindKey: "recording", generation: 1, items: 18 },
  });
  const moviesLibrary = mockLibs.find((lib) => lib.id === 1);
  if (moviesLibrary) moviesLibrary.sources = ["tmdb-movies", "folder:101", "folder:102"];
  const localFolders = createLocalFoldersMock({
    onSourcesChanged: (libraryId, sources) => {
      const library = mockLibs.find((lib) => lib.id === libraryId);
      if (library)
        library.sources = [
          ...((library.sources as string[] | undefined) ?? []).filter(
            (id) => !id.startsWith("folder:"),
          ),
          ...sources,
        ];
    },
  });
  function matchesCollectionScope(title: FakeTitle, scope: string): boolean {
    if (title.contentKind)
      return scope === "all" || scope === title.contentKind || scope === "library:3";
    if (scope === "all" || scope === "mixed" || scope === title.type) return true;
    if (!scope.startsWith("library:")) return false;
    const library = mockLibs.find((lib) => `library:${lib.id}` === scope);
    if (
      !library ||
      library.source === "plugin" ||
      library.source === "local-folders" ||
      library.mediaType !== title.type
    )
      return false;
    return !hiddenByRules(
      title,
      (library.rules ?? []) as VisibilityGroup[],
      String(library.visibilityDefault ?? "show"),
    );
  }
  const pagesMock = createPagesMock({
    metadataListsAvailable: () =>
      metadataSources().some((source) => source.id === "tmdb" && source.configured),
    catalog,
    card,
    libraries: () =>
      mockLibs
        .filter((l) => !l.hidden && l.source !== "local-folders")
        .map((l) => {
          const kind = l.kind as { media?: string } | undefined;
          const media = kind?.media;
          const plugin = l.source === "plugin" ? String(l.pluginName ?? l.name) : undefined;
          const pluginId = l.source === "plugin" ? String(l.pluginId ?? "") : undefined;
          return {
            id: Number(l.id),
            name: String(l.name),
            experience:
              media === "music" ? "listen" : media === "book" ? "read" : ("watch" as const),
            mediaType:
              l.source === "plugin" ? undefined : l.mediaType === "show" ? "show" : "movie",
            plugin,
            pluginId,
          };
        }),
    viewers: () => VIEWERS.map((v) => ({ id: v.id, title: v.title })),
    collections: () => state.collections,
    matchesCollectionScope,
    collectionMembers: (index) => {
      const collection = state.collections[index];
      if (!collection) return [];
      const members = new Set(evaluate(collection).items.map((item) => item.key));
      return catalog.filter((item) => members.has(item.key));
    },
  });
  const libraryTabs = createLibraryTabsMock({
    catalog,
    getCollections: () => state.collections,
    matchesRule: matches,
    toCard: card,
  });
  const mockMatches: Record<string, unknown>[] = [];
  function mockResolvePresentations(lib: Record<string, unknown>) {
    const present = (lib.present && typeof lib.present === "object" ? lib.present : {}) as Record<
      string,
      unknown
    >;
    const adapterOnly = Boolean(present.adapterOnly);
    if (lib.source !== "plugin") {
      const isMixed = !lib.mediaType;
      const isShow = lib.mediaType === "show";
      const avail: Record<string, unknown> = isMixed
        ? {
            vela: { type: "mixed" },
            plex: { base: "movie" },
            mediaBrowser: { collectionType: "mixed" },
            stremio: { type: "movie" },
            xtream: { category: "movie" },
            silo: { type: "movies" },
          }
        : {
            vela: { type: isShow ? "shows" : "movies" },
            plex: { base: isShow ? "show" : "movie" },
            mediaBrowser: { collectionType: isShow ? "tvshows" : "movies" },
            stremio: { type: isShow ? "series" : "movie" },
            xtream: { category: isShow ? "series" : "movie" },
            silo: { type: isShow ? "tvshows" : "movies" },
          };
      const hints: Record<string, string> = isMixed
        ? {
            vela: "mixed",
            plex: "movie",
            mediaBrowser: "mixed",
            stremio: "movie",
            xtream: "movie",
            silo: "movies",
          }
        : {
            vela: isShow ? "shows" : "movies",
            plex: isShow ? "show" : "movie",
            mediaBrowser: isShow ? "tvshows" : "movies",
            stremio: isShow ? "series" : "movie",
            xtream: isShow ? "series" : "movie",
            silo: isShow ? "tvshows" : "movies",
          };
      const isBuiltin = lib.source === "builtin";
      return {
        mediaClass: "video",
        adapterOnly: !isBuiltin && adapterOnly,
        effective: present,
        available: avail,
        apps: ["vela", "plex", "mediaBrowser", "stremio", "xtream", "silo"].map((app) => ({
          app,
          available: true,
          enabled: isBuiltin ? true : !adapterOnly && Boolean(present[app]),
          defaultOn: isMixed
            ? app === "vela" || app === "plex" || app === "mediaBrowser"
            : isBuiltin,
          source: "inferred",
          hintValue: hints[app],
        })),
      };
    }
    const kind = (lib.kind && typeof lib.kind === "object" ? lib.kind : {}) as {
      media?: string;
      levels?: { key: string; role?: string }[];
      present?: Record<string, Record<string, unknown>>;
    };
    const kp = kind.present ?? {};
    const levels = kind.levels ?? [];
    const multi = levels.length >= 2;
    const mediaClass =
      kind.media ||
      (levels.some((l) => l.key === "book")
        ? "book"
        : levels.some((l) => l.key === "album" || l.key === "track")
          ? "music"
          : "video");
    const avail: Record<string, unknown> = {};
    const apps: Record<string, unknown>[] = [];
    const velaHint = String(kp.vela?.type ?? (multi ? "shows" : "movies"));
    avail.vela = { type: velaHint };
    apps.push({
      app: "vela",
      available: true,
      enabled: !adapterOnly && Boolean(present.vela),
      defaultOn: true,
      source: kp.vela?.type ? "plugin" : "inferred",
      hintValue: velaHint,
    });
    if (
      kp.plex?.base ||
      mediaClass === "video" ||
      mediaClass === "music" ||
      mediaClass === "photo"
    ) {
      const plexBase = String(
        kp.plex?.base ??
          (mediaClass === "music"
            ? "artist"
            : mediaClass === "photo"
              ? "photo"
              : multi
                ? "show"
                : "movie"),
      );
      avail.plex = { base: plexBase };
      apps.push({
        app: "plex",
        available: true,
        enabled: !adapterOnly && Boolean(present.plex),
        defaultOn: true,
        source: kp.plex?.base ? "plugin" : "inferred",
        hintValue: plexBase,
      });
    } else {
      apps.push({
        app: "plex",
        available: false,
        enabled: false,
        defaultOn: false,
        source: "unavailable",
        reason:
          mediaClass === "book"
            ? "Plex does not have a book library type."
            : mediaClass === "audiobook"
              ? "Plex does not have an audiobook library type."
              : "Plex does not have a podcast library type.",
      });
    }
    const mbType = String(
      kp.mediaBrowser?.collectionType ??
        (mediaClass === "music"
          ? "music"
          : mediaClass === "book"
            ? "books"
            : mediaClass === "audiobook"
              ? "audiobooks"
              : mediaClass === "photo"
                ? "photos"
                : multi
                  ? "tvshows"
                  : "movies"),
    );
    avail.mediaBrowser = { collectionType: mbType };
    apps.push({
      app: "mediaBrowser",
      available: true,
      enabled: !adapterOnly && Boolean(present.mediaBrowser),
      defaultOn: true,
      source: kp.mediaBrowser?.collectionType ? "plugin" : "inferred",
      hintValue: mbType,
    });
    for (const [app, field, val, reason] of [
      [
        "stremio",
        "type",
        multi ? "series" : "movie",
        "Stremio only supports movies, shows, and channels.",
      ],
      [
        "xtream",
        "category",
        multi ? "series" : "movie",
        "Xtream only supports movies, series, and live TV.",
      ],
      [
        "silo",
        "type",
        multi ? "tvshows" : "movies",
        "Silo only supports movie and TV show libraries.",
      ],
    ] as const) {
      const declared = kp[app]?.[field];
      if (declared || mediaClass === "video") {
        const hint = String(declared ?? val);
        avail[app] = { [field]: hint };
        apps.push({
          app,
          available: true,
          enabled: !adapterOnly && Boolean(present[app]),
          defaultOn: true,
          source: declared ? "plugin" : "inferred",
          hintValue: hint,
        });
      } else {
        apps.push({
          app,
          available: false,
          enabled: false,
          defaultOn: false,
          source: "unavailable",
          reason,
        });
      }
    }
    return { mediaClass, adapterOnly, effective: present, available: avail, apps };
  }

  if (metadataMode === "both" || metadataMode === "tvdb") state.config.catalog.tvdbKey = "••••";
  if (metadataMode === "both") mockLibs[1]!.metadataSource = "tmdb";

  const episodeOverrides = new Map<string, EpisodeOrder>();
  const metadataEpisodePreview = previewParams.has("metadataEpisodeOrders");
  const metadataEpisodeOrders = createMetadataEpisodeOrders();
  if (metadataEpisodePreview) {
    const [, dvd, absolute, story] = catalog.filter((title) => title.type === "show");
    if (dvd && metadataMode === "both")
      episodeOverrides.set(dvd.key, { source: "tvdb", kind: "dvd" });
    if (absolute && previewParams.get("metadataPlugin") === "1") {
      episodeOverrides.set(absolute.key, { source: "plugin:community.anidb", kind: "absolute" });
    }
    if (story)
      episodeOverrides.set(story.key, {
        source: "tmdb",
        kind: "group:mock-story",
        label: "Story arcs",
      });
  }
  const tmdbAired = { source: "tmdb", kind: "aired" };
  const tvdbAired = { source: "tvdb", kind: "aired" };
  function episodeOrder(key: string): EpisodeOrderDetails | undefined {
    const orderOptions = metadataSources().filter((source) => source.configured && source.shows);
    const library = mockLibs.find((item) => item.id === 2)!;
    const defaultSource =
      orderOptions.find((source) => source.id === library.metadataSource) ?? orderOptions[0];
    if (!defaultSource) return;
    const libraryDefault =
      defaultSource.id === "tvdb"
        ? tvdbAired
        : defaultSource.id === "tmdb"
          ? tmdbAired
          : { source: defaultSource.id, kind: "aired" };
    const override = episodeOverrides.get(key);
    const effective = override ?? libraryDefault;
    const pluginSources = extendMock.metadataSourcePlugins();
    const options = orderOptions.flatMap((source): EpisodeOrder[] => {
      if (source.id === "tvdb") {
        return [tvdbAired, { source: "tvdb", kind: "dvd" }, { source: "tvdb", kind: "absolute" }];
      }
      if (source.id === "tmdb") {
        return [
          tmdbAired,
          ...mockEpisodeGroups.map((group) => ({
            source: "tmdb",
            kind: `group:${group.id}`,
            label: group.name,
          })),
        ];
      }
      const pluginId = source.id.startsWith("plugin:") ? source.id.slice("plugin:".length) : "";
      const kinds =
        pluginSources.find((entry) => entry.id === pluginId)?.episodeOrders ??
        (pluginId === "community.anidb" ? ["aired", "absolute"] : ["aired"]);
      return kinds.map((kind) => ({ source: source.id, kind }));
    });
    return {
      effective,
      override,
      libraryDefault,
      libraryName: String(library.name),
      options,
      gap:
        effective.source === "tmdb" && orderOptions.some((source) => source.id === "tvdb")
          ? { order: tvdbAired, count: 4120 }
          : undefined,
    };
  }

  function matchProviderId(key: string, source: string) {
    return String((Number(key) % 1e15) + (source === "tvdb" ? 100000 : 0));
  }

  let mockRetier: { scanned: number; total: number } | undefined;
  const mockCatalogSync = {
    attemptId: "",
    running: false,
    titlesSeen: 0,
    failed: false,
    finished: false,
    lastProgressAt: "",
    phase: "",
    result: "",
  };

  function hydrateLib(lib: Record<string, unknown>) {
    if (lib.id === 9) {
      const overrides = lib.presentOverrides as { adapters?: Record<string, boolean> } | undefined;
      lib.adapterApps = subsonicEnabled()
        ? [
            {
              id: subsonicId,
              label: "Subsonic",
              visible: overrides?.adapters?.[subsonicId] ?? true,
            },
          ]
        : [];
    }
    if (lib.source === "local-folders") {
      lib.sources = Array.isArray(lib.sources) ? lib.sources : [];
    } else if (!lib.sources)
      lib.sources = [
        lib.source === "plugin"
          ? `plugin:${lib.pluginId}:${lib.kindKey}`
          : lib.mediaType === "show"
            ? metadataSources().find((source) => source.configured && source.shows)?.id === "tvdb"
              ? "tvdb"
              : "tmdb-tv"
            : "tmdb-movies",
      ];
    if (lib.source !== "plugin" && lib.rules === undefined) {
      const cat = state.config.catalog as { exclusions?: unknown[]; visibilityDefault?: string };
      lib.rules = structuredClone(cat.exclusions ?? []);
      lib.visibilityDefault = cat.visibilityDefault ?? "show";
    }
    lib.showSpecials ??=
      (lib.mediaType === "show" || !lib.mediaType) &&
      lib.source !== "local-folders" &&
      lib.source !== "plugin" &&
      !(lib.source === "collection" && lib.pluginId && lib.kindKey);
    const rules = (lib.rules ?? []) as VisibilityGroup[];
    const fallback = String(lib.visibilityDefault ?? "show");
    if (lib.source === "local-folders") {
      lib.noVisibleTitles = false;
    } else if (lib.source !== "plugin" && (rules.length || fallback === "hide")) {
      lib.noVisibleTitles = !catalog.some(
        (title) =>
          (!lib.mediaType || title.type === lib.mediaType) &&
          !hiddenByRules(title, rules, fallback),
      );
    } else {
      lib.noVisibleTitles =
        lib.itemCount === 0 ||
        (fallback === "hide" && !rules.some((rule) => rule.action === "show"));
    }
    const tabsDto = libraryTabs.getTabs(lib);
    lib.tabsCustomized = tabsDto.customized;
    lib.tabs = tabsDto.tabs;
    lib.effectiveTabs = tabsDto.effectiveTabs;
    const presentations = mockResolvePresentations(lib);
    lib.presentations = presentations;
    const kind = lib.kind as { levels?: { playable?: boolean; media?: string }[] } | undefined;
    lib.hasVideo =
      lib.source !== "plugin" ||
      Boolean(
        kind?.levels?.some(
          (level) => level.playable && (level.media || presentations.mediaClass) === "video",
        ),
      );
    return lib.noVisibleTitles && lib.source !== "plugin" ? { ...lib, itemCount: 0 } : lib;
  }
  function mockLibraries(method: string, seg: string[], url: URL, body: unknown): Response {
    const b = (body && typeof body === "object" ? body : {}) as Record<string, unknown>;
    if (seg[0] === "plugins" && seg[2] === "content-integrations") {
      if (method === "POST" && seg[4] === "test") return json({ ok: true });
      if (seg[1] === "audiobookshelf" && seg[3] === "audiobookshelf") {
        if (method === "PUT") {
          if (typeof b.enabled === "boolean") mockAudiobookshelf.enabled = b.enabled;
          if (b.settings && typeof b.settings === "object") {
            const next = {
              ...mockAudiobookshelf.values,
              ...(b.settings as Record<string, unknown>),
            };
            if (next.apiToken && next.apiToken !== "Saved") next.apiToken = "Saved";
            mockAudiobookshelf.values = next;
            mockAudiobookshelf.configured = Boolean(next.serverUrl && next.apiToken);
          }
          return json({ ok: true });
        }
        if (method === "DELETE") {
          mockAudiobookshelf.enabled = false;
          mockAudiobookshelf.configured = false;
          mockAudiobookshelf.values = { serverUrl: "", apiToken: "" };
          return json({ ok: true });
        }
      }
      return json({ ok: true });
    }
    if (seg[0] === "plugins-setup") {
      if (!seg[1] && method === "GET") {
        const demoLibs = mockLibs.filter((l) => l.pluginId === "demo");
        return json({
          plugins: [
            {
              pluginId: "demo",
              pluginName: "Demo books",
              summary: "EPUB and audiobook library",
              kinds: demoLibs.map((l) => l.kind).filter(Boolean),
              libraries: demoLibs,
            },
          ],
        });
      }
      const steps =
        seg[1] === "demo"
          ? [
              ...bookSetupSteps,
              ...(setupAdapterPairing
                ? [
                    {
                      key: "connect-device",
                      title: "Connect a device",
                      pairing: { adapter: "reader" },
                      required: true,
                    },
                  ]
                : []),
            ].map((step) => ({
              status: "pending",
              ...step,
              ...bookSetupStatus.get(step.key),
            }))
          : [];
      if (method === "GET" || (method === "POST" && seg[2] === "ensure"))
        return json({
          pluginId: seg[1],
          pluginName: "Demo books",
          ...(seg[1] === "demo" ? bookSetupCopy : {}),
          steps,
          blockers: steps
            .filter((step) => step.required && step.status !== "ok" && step.status !== "skipped")
            .map((step) => step.key),
          settings: {},
          schema: {},
          kinds: mockLibs
            .filter((l) => l.pluginId === seg[1])
            .map((l) => l.kind)
            .filter(Boolean),
          libraries: mockLibs.filter((l) => l.pluginId === seg[1]),
        });
      if (seg[2] === "settings") return json({ fieldErrors: null });
      if (seg[1] === "demo" && seg[2] && method === "POST") {
        if (
          setupAdapterPairing &&
          seg[2] === "connect-device" &&
          seg[3] === "pairing" &&
          seg[4] === "complete"
        ) {
          const paired = pairedAdapterViewers.has(String(b.viewerId));
          if (paired) bookSetupStatus.set(seg[2], { status: "ok" });
          return json({ paired });
        }
        if (seg[2] === "pair-device" && seg[3] === "pairing") {
          if (seg[4] === "start") {
            const verificationUrl = "https://reader.example.com/pair";
            const code = qrcode(0, "M");
            code.addData(verificationUrl);
            code.make();
            return json({
              code: "JK7M-PQ3R",
              verificationUrl,
              expiresInMs: 5 * 60 * 1000,
              intervalSeconds: 5,
              qr: code.createDataURL(5, 20),
              ticket: String(Date.now()),
            });
          }
          if (seg[4] === "poll") {
            if (Date.now() - Number(b.ticket) < 30_000) return json({ status: "pending" });
            bookSetupStatus.set(seg[2], { status: "ok" });
            return json({ status: "paired" });
          }
        }
        if (seg[3] === "action" && seg[2] === "scan") {
          const detail = "The scan has started.";
          bookScanState = "running";
          bookSetupStatus.set(seg[2], { status: "ok", detail });
          return json({ detail, job: bookScanJob });
        }
        if (seg[3] === "skip") bookSetupStatus.set(seg[2], { status: "skipped" });
        if (seg[3] === "test") {
          const ok = seg[2] !== "first-book";
          const detail =
            seg[2] === "first-book"
              ? "No book has been opened yet."
              : seg[2] === "sources"
                ? "Your sources are ready."
                : undefined;
          bookSetupStatus.set(seg[2], { status: ok ? "ok" : "failed", detail });
          return json({ ok, detail });
        }
      }
      return json({ ok: true });
    }
    if (seg[1] === "child-setup" && method === "GET") {
      const rating = url.searchParams.get("rating");
      return json(
        Object.fromEntries(
          mockLibs.map((library) => [
            library.id,
            !rating || library.source === "builtin"
              ? "fits"
              : library.source === "plugin"
                ? "unknown"
                : "above",
          ]),
        ),
      );
    }
    if (seg[1] === "collection-sources" && method === "POST") {
      const kinds = [
        { key: "movie", label: "Movies" },
        { key: "show", label: "TV shows" },
        { key: "plugin:demo:book", label: "Books" },
      ];
      // The "From a collection" picker: the owner's collections, never their
      // members, plus the content kinds actually present in each collection.
      return json({
        kinds,
        collections: state.collections
          .filter((c) => typeof c.id === "string")
          .map((c, i) => {
            const present = new Set<string>(
              (evaluate(c, true).buildItems ?? []).map((item) => item.contentKind || item.type),
            );
            if (c.mediaType === "movie" || c.mediaType === "show") present.add(c.mediaType);
            const mediaTypes = kinds.map((k) => k.key).filter((k) => present.has(k));
            return {
              // Seeded collections are addressed by slug (c1, c2, builtin-
              // recent); the owner one the picker offers is a number.
              id: /^\d+$/.test(c.id ?? "") ? Number(c.id) : 31 + i,
              name: c.name,
              mediaType: c.mediaType,
              mediaTypes,
              itemCount: c.itemCount ?? 0,
            };
          }),
      });
    }
    if (seg[0] === "arr-integrations") {
      const id = seg[1];
      const stored = mockArr.find((row) => row.id === id);
      if (stored && seg[2] === "keep") return json(arrKeep(stored, method, seg[3]));
      if (method === "GET") return json(mockArr);
      if (method === "POST" && id === "options") {
        return json({
          roots: [
            { id: 1, path: "/media" },
            { id: 2, path: "/archive" },
          ],
          profiles: [
            { id: 1, name: "HD-1080p" },
            { id: 2, name: "Ultra-HD" },
          ],
          tags: [
            { id: 1, label: "family" },
            { id: 2, label: "ether" },
          ],
        });
      }
      if (method === "POST" && id === "title") {
        const key = String(b.titleKey);
        if (seg[2] === "state") {
          return json(
            mockArr
              .filter((row) => row.mode === "full" && !row.disabled)
              .map((row) => {
                const libraries = mockLibs
                  .filter(
                    (lib) => JSON.stringify(lib.sources) === JSON.stringify([`arr:${row.id}`]),
                  )
                  .map((lib) => lib.name);
                const downloaded = libraries.length > 0 && key === arrDemoTitle?.key;
                const member = downloaded || mockArrTitles.has(`${row.id}:${key}`);
                return {
                  connection: row.id,
                  name: row.name,
                  kind: row.kind,
                  member,
                  writable: true,
                  canAdd: !member,
                  monitored: member,
                  downloaded,
                  libraries,
                  fileIssue: downloaded ? "mapping" : undefined,
                  profile: member ? "HD-1080p" : undefined,
                  tags: member ? ["ether"] : [],
                };
              }),
          );
        }
        mockArrTitles.add(`${String(b.connection)}:${key}`);
        return new Response(null, { status: 204 });
      }
      if (method === "PUT" && id === "kind") {
        for (const row of mockArr) {
          if (row.kind === seg[2]) row.disabled = b.enabled === false;
        }
        return json(mockArr);
      }
      if (stored && (method === "DELETE" || (method === "POST" && seg[2] === "remove"))) {
        mockArr.splice(mockArr.indexOf(stored), 1);
        const cleanup = stored.url.includes("unreachable") ? "manual" : "done";
        return json({
          webhook: stored.mode === "full" ? cleanup : "not_configured",
          downloadClient:
            stored.mode === "full" && stored.handleDownloads !== false ? cleanup : "not_configured",
        });
      }
      const kind = b.kind === "sonarr" ? "sonarr" : "radarr";
      const brand = kind === "sonarr" ? "Sonarr" : "Radarr";
      if (id === "test") {
        if (b.apiKey === "bad-key")
          return err(502, "library", `${brand} didn't accept that API key`);
        if (String(b.url).includes("unreachable"))
          return err(502, "library", `Couldn't reach ${brand} at that address`);
        return json({ count: kind === "sonarr" ? 187 : 1204 });
      }
      if (method === "POST" || stored) {
        const row: (typeof mockArr)[number] = {
          ...stored,
          id: stored?.id ?? globalThis.crypto.randomUUID(),
          mode: b.mode === "full" ? "full" : "readonly",
          live: b.mode === "full",
          webhookBaseUrl: String(b.webhookBaseUrl ?? ""),
          arrPath: String(b.arrPath ?? ""),
          etherPath: String(b.etherPath ?? ""),
          mountPairs: Array.isArray(b.mountPairs)
            ? b.mountPairs.filter((pair) => pair.arrPath.trim() || pair.etherPath.trim())
            : [],
          rootFolder: String(b.rootFolder ?? ""),
          qualityProfileId: Number(b.qualityProfileId ?? 0),
          tagIds: Array.isArray(b.tagIds) ? b.tagIds.map(Number) : [],
          monitor: String(b.monitor ?? ""),
          seasonFolder: b.seasonFolder === true,
          kind,
          name: String(b.name),
          url: String(b.url),
          apiKey: "••••",
          handleDownloads: b.handleDownloads !== false,
          downloadClient: b.downloadClient as Record<string, unknown> | undefined,
          downloadStatus: {
            ...stored?.downloadStatus,
            registered:
              b.mode === "full" &&
              b.handleDownloads !== false &&
              stored?.downloadStatus?.folderState !== "missing",
          },
        };
        if (stored) Object.assign(stored, row);
        else mockArr.push(row);
        return json(row);
      }
      return err(404, "not_found", "Connection not found");
    }
    if (
      seg[1] === "catalogue-sources" &&
      seg[3] === "sync" &&
      (decodeURIComponent(seg[2] ?? "").startsWith("arr:") ||
        decodeURIComponent(seg[2] ?? "").startsWith("iptv:") ||
        decodeURIComponent(seg[2] ?? "").startsWith("kept"))
    )
      return json({ running: true }, 202);
    if (seg[1] === "catalogue-sources")
      return json({
        kinds: [
          { key: "movie", label: "Movies" },
          { key: "show", label: "TV shows" },
          { key: "home-video", label: "Home videos" },
        ],
        sources: [
          ...localFolders.roots().map((root) => ({
            id: `folder:${root.id}`,
            name: root.path,
            owner: "",
            group: "folder",
            mediaTypes: ["movie", "show", "home-video"],
            enabled: true,
            health: "ok",
            libraries: [],
            pluginId: undefined,
          })),
          ...[
            ...new Set(mockLibs.flatMap((lib) => (lib.sources as string[] | undefined) ?? [])),
          ].flatMap((id) => {
            if (!id.startsWith("list:")) return [];
            const [, mediaType] = id.split(":", 2);
            const parameters: Source = JSON.parse(id.slice(id.indexOf(":", 5) + 1));
            const entry = mockListSources.find((source) => source.id === parameters.kind);
            return entry
              ? [{ ...entry, id, mediaTypes: [mediaType ?? "movie"], parameters, health: "ok" }]
              : [];
          }),
          ...mockArr
            .filter((row) => !row.disabled || url.searchParams.get("includeDisabled") === "true")
            .map((row) => {
              const show = row.kind === "sonarr";
              const owner = show ? "Sonarr" : "Radarr";
              return {
                id: `arr:${row.id}`,
                integrationId: row.id,
                enabled: !row.disabled,
                name: `${owner} — ${row.name}`,
                owner,
                group: "arr",
                mediaTypes: [show ? "show" : "movie"],
                health: "ok",
                itemCount: show ? 187 : 1204,
                pluginId: undefined,
                libraries: [],
              };
            }),
          ...liveTV.vodSources(url.searchParams.get("includeDisabled") === "true").map((src) => {
            const moviesListed = src.vodStatus?.movies ?? 0;
            const showsListed = src.vodStatus?.series ?? 0;
            const moviesUnmatched =
              moviesListed > 0 ? Math.min(48, Math.max(1, Math.round(moviesListed * 0.0005))) : 0;
            const showsUnmatched =
              showsListed > 0 ? Math.min(19, Math.max(1, Math.round(showsListed * 0.001))) : 0;
            const moviesMatched = Math.max(0, moviesListed - moviesUnmatched);
            const showsMatched = Math.max(0, showsListed - showsUnmatched);
            const totalMatched = moviesMatched + showsMatched;
            const totalUnmatched = moviesUnmatched + showsUnmatched;
            const totalListed = moviesListed + showsListed;
            const synced = Boolean(src.vodStatus?.updated || totalListed > 0);
            const id = `iptv:${src.id}`;
            return {
              id,
              integrationId: src.id,
              enabled: src.enabled,
              name: src.name,
              owner: "IPTV",
              group: "iptv",
              pluginId: undefined,
              mediaTypes: ["movie", "show"],
              health: src.vodStatus?.error ? "error" : synced ? "ok" : "unknown",
              lastError: src.vodStatus?.error || undefined,
              itemCount: synced ? totalMatched : undefined,
              listed: totalListed || undefined,
              unmatched: totalUnmatched || undefined,
              kindCounts: synced
                ? {
                    movie: {
                      titles: moviesMatched,
                      matched: moviesMatched,
                      unmatched: moviesUnmatched,
                      listed: moviesListed,
                    },
                    show: {
                      titles: showsMatched,
                      matched: showsMatched,
                      unmatched: showsUnmatched,
                      listed: showsListed,
                    },
                  }
                : undefined,
              libraries: mockLibs
                .filter((lib) => ((lib.sources as string[] | undefined) ?? []).includes(id))
                .map((lib) => ({ id: lib.id, name: lib.name })),
            };
          }),
          ...(
            [
              ["kept-here:movie", "Kept movies that are here", 214],
              ["kept-here:show", "Kept TV shows that are here", 37],
              ["kept:movie", "Kept movies", 231],
              ["kept:show", "Kept TV shows", 41],
            ] as const
          ).map(([id, name, itemCount]) => {
            const libraries = mockLibs
              .filter((lib) => ((lib.sources as string[] | undefined) ?? []).includes(id))
              .map((lib) => ({ id: lib.id, name: lib.name }));
            return {
              id,
              name,
              owner: "Keep",
              group: "kept",
              pluginId: undefined,
              mediaTypes: [id.endsWith("show") ? "show" : "movie"],
              enabled: true,
              health: libraries.length ? "ok" : "unknown",
              itemCount: libraries.length ? itemCount : undefined,
              libraries,
            };
          }),
          {
            id: "tmdb-movies",
            name: "TMDB Movies",
            owner: "Built in",
            group: "builtin",
            mediaTypes: ["movie"],
            health: "ok",
            itemCount: 48260,
            libraries: [{ id: 1, name: "Movies" }],
          },
          {
            id: "tmdb-tv",
            name: "TMDB TV shows",
            owner: "Built in",
            group: "builtin",
            mediaTypes: ["show"],
            health: "ok",
            itemCount: 12480,
            libraries: [{ id: 2, name: "TV Shows" }],
          },
          {
            id: "tvdb",
            name: "TheTVDB",
            owner: "TheTVDB",
            group: "builtin",
            mediaTypes: ["show"],
            health: "unknown",
            libraries: [],
          },
          {
            id: "manual",
            name: "Manual titles",
            owner: "Built in",
            group: "builtin",
            mediaTypes: ["movie"],
            health: "ok",
            enabled: true,
            libraries: [],
          },
          ...(url.searchParams.get("includeDisabled") === "true"
            ? (
                [
                  { kindKey: "audiobook", kindLabel: "Audiobooks", itemCount: 142 },
                  { kindKey: "podcast", kindLabel: "Podcasts", itemCount: 38 },
                ] as const
              ).map(({ kindKey, kindLabel, itemCount }) => ({
                id: `plugin:audiobookshelf:${kindKey}:audiobookshelf`,
                name: "Audiobookshelf",
                owner: "Audiobookshelf",
                group: "plugin" as const,
                pluginId: "audiobookshelf",
                kindKey,
                kindLabel,
                mediaTypes: [kindKey],
                health: mockAudiobookshelf.configured ? "ok" : "unknown",
                enabled: mockAudiobookshelf.enabled,
                logo: audiobookshelfIcon,
                itemCount: mockAudiobookshelf.configured ? itemCount : undefined,
                libraries: [{ id: 3, name: "Books" }],
                service: {
                  key: "audiobookshelf",
                  role: "catalog" as const,
                  description: "Sync audiobooks and podcasts from your Audiobookshelf server.",
                  configured: mockAudiobookshelf.configured,
                  lastSync: mockAudiobookshelf.configured
                    ? new Date(Date.now() - 2 * 3600_000).toISOString()
                    : undefined,
                  testRoute: "/ether/v1/setup/test",
                  requiredFields: ["serverUrl", "apiToken"],
                  fields: [
                    {
                      key: "serverUrl",
                      type: "string",
                      title: "Server URL",
                      description: "Base URL of your Audiobookshelf server.",
                    },
                    {
                      key: "apiToken",
                      type: "string",
                      kind: "secret",
                      title: "API token",
                    },
                  ],
                  values: { ...mockAudiobookshelf.values },
                },
              }))
            : []),
          {
            id: "plugin:demo:qobuz",
            name: "Qobuz",
            owner: "Music",
            group: "plugin",
            pluginId: "demo",
            mediaTypes: ["music"],
            health: "ok",
            enabled: true,
            libraries: [],
            service: {
              key: "qobuz",
              role: "source",
              description: "Play music with your Qobuz subscription.",
              configured: true,
              requiredFields: [],
              // Plugin settings schema shape: title and description, not label and help.
              fields: [
                {
                  key: "qobuzToken",
                  type: "string",
                  kind: "secret",
                  title: "Qobuz sign-in token",
                  description: "Use this if you sign in with Google.",
                },
                { key: "qobuzEmail", type: "string", kind: "secret", title: "Qobuz email" },
                { key: "qobuzPassword", type: "string", kind: "secret", title: "Qobuz password" },
                {
                  key: "qobuzQuality",
                  type: "string",
                  kind: "select",
                  title: "Qobuz sound quality",
                  enum: ["best", "cd", "mp3"],
                  options: [
                    { value: "best", label: "Best available (up to 24-bit hi-res)" },
                    { value: "cd", label: "CD quality (16-bit FLAC)" },
                    { value: "mp3", label: "MP3 320 kbps" },
                  ],
                },
              ],
              values: { qobuzToken: "", qobuzEmail: "", qobuzPassword: "", qobuzQuality: "best" },
            },
          },
          ...(url.searchParams.get("picker") === "true"
            ? [
                {
                  id: "collection",
                  group: "collection",
                  name: "From a collection",
                  owner: "",
                  mediaTypes: [],
                  enabled: true,
                  health: "ok",
                  libraries: [],
                },
                ...mockListSources,
              ]
            : []),
          {
            id: "plugin:demo:book",
            name: "Books",
            owner: "Open Library",
            group: "plugin",
            mediaTypes: ["book"],
            health: "ok",
            pluginId: "demo",
            kindKey: "book",
            enabled: true,
            logo: booksIcon,
            libraries: [{ id: 3, name: "Books" }],
          },
          {
            id: "plugin:demo-clips:clip",
            name: "Clips",
            owner: "Studio Clips",
            group: "plugin",
            mediaTypes: ["movie"],
            health: "ok",
            pluginId: "demo-clips",
            kindKey: "clip",
            libraries: [],
          },
          {
            id: "stremio:cinemeta:popular",
            name: "Popular",
            owner: "Cinemeta",
            group: "stremio",
            mediaTypes: ["movie"],
            health: "ok",
            // Cut off at the default 500 titles per list.
            itemCount: 468,
            listed: 500,
            limit: 500,
            pluginId: "cinemeta",
            libraries: [],
          },
          {
            id: "stremio:cinemeta:classics",
            name: "Classics",
            owner: "Cinemeta",
            group: "stremio",
            mediaTypes: ["movie"],
            health: "error",
            itemCount: 0,
            pluginId: "cinemeta",
            libraries: [{ id: 4, name: "Weekend movies" }],
          },
          ...[
            {
              id: "popular-series",
              name: "Popular",
              type: "series",
              extraRequired: [] as string[],
              extra: [] as { isRequired: boolean }[],
            },
            {
              id: "last-videos",
              name: "Last videos",
              type: "movie",
              extraRequired: ["ids"],
              extra: [],
            },
            {
              id: "calendar-videos",
              name: "Calendar videos",
              type: "series",
              extraRequired: [],
              extra: [{ isRequired: true }],
            },
          ]
            .filter(
              (cat) => !cat.extraRequired.length && !cat.extra.some((extra) => extra.isRequired),
            )
            .map((cat) => ({
              id: `stremio:cinemeta:${cat.id}`,
              name: cat.name,
              owner: "Cinemeta",
              group: "stremio",
              pluginId: "cinemeta",
              mediaTypes: [cat.type === "series" ? "show" : "movie"],
              health: "unknown",
              libraries: [],
            })),
        ]
          .filter((source) => {
            if ("service" in source && source.service) {
              return !source.pluginId || extendMock.pluginEnabled(source.pluginId) !== false;
            }
            if (source.pluginId) {
              const enabled = extendMock.pluginEnabled(source.pluginId);
              return (
                enabled === true ||
                (enabled === false && url.searchParams.get("includeDisabled") === "true")
              );
            }
            if (url.searchParams.get("picker") === "true") return true;
            if (source.id === "tvdb")
              return metadataSources().some((entry) => entry.id === "tvdb" && entry.configured);
            if (source.id.startsWith("tmdb-"))
              return metadataSources().some((entry) => entry.id === "tmdb" && entry.configured);
            return true;
          })
          .map((source) => ({
            ...source,
            enabled:
              "service" in source && source.service
                ? source.enabled
                : source.pluginId
                  ? extendMock.pluginEnabled(source.pluginId) === true
                  : source.id === "tvdb"
                    ? metadataSources().some((entry) => entry.id === "tvdb" && entry.configured)
                    : true,
            libraries:
              "service" in source && source.service && source.libraries.length > 0
                ? source.libraries
                : mockLibs
                    .filter(
                      (lib) =>
                        (source.group === "plugin" &&
                          "kindKey" in source &&
                          lib.pluginId === source.pluginId &&
                          lib.kindKey === source.kindKey) ||
                        ((hydrateLib(lib).sources ?? []) as string[]).includes(source.id),
                    )
                    .map((lib) => ({ id: lib.id, name: lib.name })),
          })),
      });
    if (seg[1] === "pickable" && method === "GET") {
      const checkTitle = url.searchParams.get("title") ?? "";
      return json(
        mockLibs.filter(isPickable).map((lib) => {
          const members = pickableMembers(lib);
          const itemCount =
            members.size > 0 || lib.itemCount === undefined ? members.size : Number(lib.itemCount);
          return {
            id: lib.id,
            name: lib.name,
            mediaType: lib.mediaType,
            itemCount,
            ...(checkTitle ? { included: members.has(checkTitle) } : {}),
          };
        }),
      );
    }
    if (seg[1] === "list" && method === "POST") {
      return json({
        libraries: [...mockLibs].map(hydrateLib).sort((a, z) => Number(a.sort) - Number(z.sort)),
      });
    }
    if (!seg[1]) {
      if (method === "POST") {
        const id = Math.max(0, ...mockLibs.map((l) => Number(l.id))) + 1;
        const mediaType = b.mediaType === "mixed" ? "" : b.mediaType;
        const defaultPresent = !mediaType
          ? {
              vela: { type: "mixed" },
              plex: { base: "movie" },
              mediaBrowser: { collectionType: "mixed" },
            }
          : mockResolvePresentations({ source: "catalogue", mediaType, present: {} }).available;
        const lib = {
          id,
          key: `lib-${id}`,
          name: String(b.name ?? "Library"),
          sources: b.sources,
          metadataSource: b.metadataSource,
          source: b.collectionId ? "collection" : "catalogue",
          collectionId: b.collectionId,
          mediaType,
          rules: Array.isArray(b.rules) ? b.rules : [],
          visibilityDefault: String(b.visibilityDefault ?? "show"),
          present: b.present ?? defaultPresent,
          sort: id,
          hidden: false,
          createdAt: "2026-01-01T00:00:00Z",
          updatedAt: "2026-01-01T00:00:00Z",
        };
        mockLibs.push(lib);
        if (Array.isArray(b.folderPaths)) {
          for (const path of b.folderPaths)
            localFolders.handle("POST", ["local-folders", "roots"], url, { libraryId: id, path });
        }
        return json(hydrateLib(lib), 201);
      }
      return err(405, "method_not_allowed", "method not allowed");
    }
    if (seg[1] === "cache" && !seg[2] && method === "GET") {
      const GB = 1024 ** 3;
      const rows = mockLibs
        .filter((l) => !hydrateLib(l).ownFiles)
        .map((l, n) => ({
          id: Number(l.id),
          name: l.name,
          used: Math.round((l.source === "plugin" ? 1.4 : 61.5 / (n + 1)) * GB),
          ...(l.source === "plugin" ? { files: { maxBytes: 2 * GB, ttlSeconds: 30 * 86400 } } : {}),
        }));
      const other = Math.round(2.2 * GB);
      return json({
        used: rows.reduce((sum, row) => sum + row.used, 0) + other,
        budget: state.config.cache.budgetBytes,
        other,
        libraries: rows,
      });
    }
    const lib = mockLibs.find((l) => l.id === Number(seg[1]));
    if (!lib) return err(404, "not_found", "Library not found");
    hydrateLib(lib);
    if (!seg[2]) {
      if (method === "PATCH") {
        const previousSources = (lib.sources as string[] | undefined) ?? [];
        if (b.presentApps && typeof b.presentApps === "object") {
          const resolved = mockResolvePresentations(lib);
          const { adapters, ...patch } = b.presentApps as Record<string, boolean | undefined> & {
            adapters?: Record<string, boolean>;
          };
          const curPresent = (
            lib.present && typeof lib.present === "object"
              ? { ...(lib.present as Record<string, unknown>) }
              : {}
          ) as Record<string, unknown>;
          const wasAdapter = Boolean(curPresent.adapterOnly);
          const nextAdapter = patch.adapterOnly !== undefined ? patch.adapterOnly : wasAdapter;
          if (nextAdapter) {
            lib.present = { adapterOnly: true };
          } else {
            delete curPresent.adapterOnly;
            for (const app of resolved.apps as {
              app: string;
              available: boolean;
              defaultOn: boolean;
              reason?: string;
            }[]) {
              const val = patch[app.app];
              if (val === undefined) {
                if (wasAdapter && app.available && app.defaultOn) {
                  curPresent[app.app] = resolved.available[app.app];
                }
                continue;
              }
              if (!app.available) {
                if (val) return err(400, "validation", app.reason ?? "Unavailable");
                continue;
              }
              if (val) curPresent[app.app] = resolved.available[app.app];
              else delete curPresent[app.app];
            }
            lib.present = curPresent;
          }
          if (adapters) {
            const overrides = lib.presentOverrides as
              { adapters?: Record<string, boolean> } | undefined;
            lib.presentOverrides = {
              ...overrides,
              adapters: { ...overrides?.adapters, ...adapters },
            };
          }
          const rest = { ...b };
          delete rest.presentApps;
          Object.assign(lib, rest);
        } else {
          Object.assign(lib, b);
        }
        if (b.cardShape === "") delete lib.cardShape;
        if (lib.source === "collection" && typeof b.collectionId === "number") {
          lib.sources = [`collection:${b.collectionId}`];
        } else if (Array.isArray(b.sources)) {
          // Folder declarations come from the root routes.
          lib.sources = [
            ...b.sources.filter((id: string) => !id.startsWith("folder:")),
            ...previousSources.filter((id) => id.startsWith("folder:")),
          ];
        }
        delete lib.folderPaths;
        if (Array.isArray(b.folderPaths)) {
          for (const path of b.folderPaths)
            localFolders.handle("POST", ["local-folders", "roots"], url, {
              libraryId: lib.id,
              path,
            });
        }
        return json(hydrateLib(lib));
      }
      if (method === "DELETE") {
        if (lib.source === "plugin") return err(409, "conflict", "Cannot delete");
        mockLibs.splice(mockLibs.indexOf(lib), 1);
        return new Response(null, { status: 204 });
      }
      if (method === "POST") return json(hydrateLib(lib));
      return err(405, "method_not_allowed", "method not allowed");
    }
    if (seg[2] === "titles" && seg[3] === "membership" && method === "POST") {
      const members = pickableMembers(lib);
      const keys = Array.isArray(b.keys) ? (b.keys as string[]) : [];
      const result: Record<string, boolean> = {};
      for (const key of keys) {
        if (members.has(key)) result[key] = true;
      }
      return json(result);
    }
    if (seg[2] === "titles" && seg[3] && method === "PUT" && isPickable(lib)) {
      const key = decodeURIComponent(seg[3]);
      if (!catalog.some((title) => title.key === key && title.type === lib.mediaType)) {
        return err(404, "not_found", "Title not found");
      }
      const picks = pickedTitles.get(Number(lib.id)) ?? new Set<string>();
      picks.add(key);
      pickedTitles.set(Number(lib.id), picks);
      removedPickedTitles.get(Number(lib.id))?.delete(key);
      return new Response(null, { status: 204 });
    }
    if (seg[2] === "titles" && seg[3] && method === "DELETE" && isPickable(lib)) {
      const key = decodeURIComponent(seg[3]);
      pickedTitles.get(Number(lib.id))?.delete(key);
      const removed = removedPickedTitles.get(Number(lib.id)) ?? new Set<string>();
      removed.add(key);
      removedPickedTitles.set(Number(lib.id), removed);
      return new Response(null, { status: 204 });
    }
    if (seg[2] === "items" && method === "POST") {
      const items =
        lib.source === "plugin"
          ? [
              {
                ref: "pk:demo:book:b1",
                key: 1,
                id: "b1",
                level: "book",
                title: "Dune",
                playable: true,
                fields: { author: "Herbert" },
              },
            ]
          : [];
      const q = (url.searchParams.get("q") || "").toLowerCase();
      const shown = q ? items.filter((i) => i.title.toLowerCase().includes(q)) : items;
      return json({ items: shown, total: shown.length });
    }
    if (seg[2] === "tabs") {
      if (seg[3] === "preview" && method === "POST") {
        const res = libraryTabs.previewTab(lib, body);
        return res.ok ? json(res.data) : err(400, "validation", res.message);
      }
      if (!seg[3] && method === "GET") return json(libraryTabs.getTabs(lib));
      if (!seg[3] && method === "PUT") {
        const res = libraryTabs.putTabs(lib, body);
        return res.ok ? json(res.data) : err(400, "validation", res.message);
      }
      if (!seg[3] && method === "DELETE") return json(libraryTabs.resetTabs(lib));
      return err(405, "method_not_allowed", "method not allowed");
    }
    if (seg[2] === "facets") {
      const q = url.searchParams.get("q") ?? undefined;
      const offsetRaw = url.searchParams.get("offset");
      const limitRaw = url.searchParams.get("limit");
      const orderRaw = url.searchParams.get("order");
      const declaredRaw = url.searchParams.get("declared");
      const hasOpts =
        q !== undefined ||
        offsetRaw !== null ||
        limitRaw !== null ||
        orderRaw !== null ||
        declaredRaw !== null;
      return json(
        libraryTabs.facetValuesFor(
          lib,
          decodeURIComponent(seg[3] ?? ""),
          hasOpts
            ? {
                q,
                offset: offsetRaw ? Number(offsetRaw) : undefined,
                limit: limitRaw ? Number(limitRaw) : undefined,
                order: orderRaw === "name" ? "name" : "count",
                declared: declaredRaw === "1" || declaredRaw === "true",
              }
            : undefined,
        ),
      );
    }
    if (seg[2] === "sync") {
      if (
        (lib.sources as string[] | undefined)?.some(
          (id) => id.startsWith("arr:") || id.startsWith("iptv:"),
        )
      )
        return json({ running: true }, 202);
      return json({ upserted: 1, deleted: 0, skipped: 0 });
    }
    if (seg[2] === "cache") {
      if (seg[3])
        return json({ libraryId: lib.id, used: 0, blobs: 0, maxBytes: 2147483648, ttlSeconds: 0 });
      return json({
        libraryId: lib.id,
        used: Math.round(1.4 * 1024 ** 3),
        blobs: 12,
        maxBytes: 2147483648,
        ttlSeconds: 30 * 86400,
        sharedUsed: 0,
        sharedBlobs: 0,
        sharedCap: 10737418240,
      });
    }
    if (seg[2] === "setup")
      return json({
        pluginId: lib.pluginId,
        pluginName: lib.pluginName ?? "",
        steps: [],
        blockers: [],
        settings: {},
        schema: {},
        kinds: [],
        libraries: [lib],
      });
    if (seg[2] === "item") {
      const ref = decodeURIComponent(seg[3] ?? "");
      if (seg[4] === "match") {
        if (method === "PUT") {
          mockMatches.length = 0;
          mockMatches.push({
            itemRef: ref,
            candidateRef: String(b.candidateRef ?? ""),
            score: 1,
            source: "manual",
            chosen: true,
            updatedAt: 1,
          });
        }
        if (method === "DELETE") mockMatches.length = 0;
        return json({ matches: mockMatches });
      }
      return json({
        item: {
          ref,
          key: 1,
          id: "b1",
          level: "book",
          title: "Dune",
          playable: true,
          fields: { author: "Herbert" },
        },
        children: [],
        matches: mockMatches,
        kind: lib.kind,
      });
    }
    return err(404, "not_found", "not found");
  }

  let nextViewerGroup = 3;
  const viewerGroups = [
    {
      id: "group-1",
      name: "Downstairs",
      viewerIds: [2, 3],
      revision: 1,
      updatedAt: Date.now() - 86400_000,
    },
    {
      id: "group-2",
      name: "Weekend movies",
      viewerIds: [2],
      revision: 1,
      updatedAt: Date.now() - 3 * 86400_000,
    },
  ];
  const profilePINs = new Set([3]);
  const defaultVelaSkins = new Map<number, string>();

  let uploadedPosters = 24;
  async function handle(method: string, url: URL, body: unknown): Promise<Response> {
    const p = url.pathname.replace(/^\/ether\/api/, "");
    const orderResponse = metadataEpisodeOrders(method, p, body);
    if (orderResponse) return orderResponse;
    const groupMatch = /^\/viewer-groups(?:\/([^/]+))?$/.exec(p);
    if (groupMatch) {
      if (method === "GET") {
        const parentOf = (groupId: string) =>
          [...householdParentGroups]
            .filter(
              ([id, groups]) => safetyPolicies.get(id)?.kidProfile && groups.includes(groupId),
            )
            .map(([id]) => id);
        return json({
          groups: viewerGroups.map((group) => ({ ...group, parentOf: parentOf(group.id) })),
        });
      }
      const index = viewerGroups.findIndex((group) => group.id === groupMatch[1]);
      const existing = viewerGroups[index];
      if (method === "DELETE" && existing) {
        viewerGroups.splice(index, 1);
        for (const [id, groups] of householdParentGroups) {
          householdParentGroups.set(
            id,
            groups.filter((group) => group !== existing.id),
          );
        }
        return json({ deleted: true });
      }
      if (method === "POST" || method === "PUT") {
        const input = body as { name: string; viewerIds: number[]; revision?: number };
        if (method === "PUT" && (!existing || input.revision !== existing.revision))
          return err(409, "revision_conflict", "This group changed. Open it again.");
        if (input.viewerIds.some((id) => (id === 1 || id === 3) && !profilePINs.has(id)))
          return err(409, "pin_required_for_group", "Set a PIN before adding this profile.");
        const saved = {
          id: existing?.id ?? `group-${nextViewerGroup++}`,
          name: input.name.trim(),
          viewerIds: input.viewerIds,
          revision: (existing?.revision ?? 0) + 1,
          updatedAt: Date.now(),
        };
        if (existing) viewerGroups[index] = saved;
        else viewerGroups.push(saved);
        return json(saved, existing ? 200 : 201);
      }
    }
    const profileMatch = /^\/users\/(\d+)\/(profile|history)$/.exec(p);
    if ((profileMatch?.[2] === "profile" || p === "/me/profile") && method === "PUT") {
      const id = profileMatch
        ? Number(profileMatch[1])
        : opts.household === "parent" || opts.viewerPortal
          ? 2
          : 1;
      const previous = profileEdits.get(id);
      const input = body as { name?: string; avatar?: string; photo?: string };
      const name = input.name ?? previous?.name ?? VIEWERS.find((v) => v.id === id)?.title ?? "";
      const photo = input.avatar
        ? avatarFor(input.avatar)
        : input.photo
          ? `data:image/png;base64,${input.photo}`
          : input.photo === ""
            ? ""
            : (previous?.photo ?? avatarFor(name));
      const result = { name, photo };
      profileEdits.set(id, result);
      return json(result);
    }
    if (profileMatch?.[2] === "history" && method === "DELETE") {
      clearedProfileHistory.add(Number(profileMatch[1]));
      return json({ cleared: true });
    }
    if (/^\/stats\/sessions\/[^/]+\/message$/.test(p) && method === "POST") {
      return json({
        streams: 1,
        shown: 1,
        plex: 0,
        stopped: Number(!!(body as { stop?: boolean }).stop),
      });
    }
    if (p === "/me/kids" && method === "GET" && opts.household === "parent") {
      return json({
        kids: [
          {
            id: 3,
            name: "The Kids",
            age: "family",
            rating: "PG",
            watch: householdDetail(3).watch,
            playing: [
              { title: "The Red Turtle", state: "playing", app: "jellyfin", device: "Living Room" },
            ],
          },
        ],
      });
    }
    if (opts.household === "parent" && p.startsWith("/me/kids/3/")) {
      if (p.endsWith("/policy")) {
        if (method === "PUT")
          safetyPolicies.set(3, { ...safetyPolicies.get(3), ...(body as object) });
        return json({
          id: 3,
          name: "The Kids",
          policy: { ...safetyPolicies.get(3), maxContentRating: "PG" },
          timezone: "America/Toronto",
        });
      }
      if (p.endsWith("/bonus")) {
        householdBonus.set(
          3,
          (householdBonus.get(3) ?? 0) + Number((body as { minutes: number }).minutes),
        );
        return json(householdDetail(3).watch);
      }
      if (p.endsWith("/message"))
        return json({
          streams: 1,
          shown: 1,
          plex: 0,
          stopped: Number(!!(body as { stop?: boolean }).stop),
        });
    }
    const kidMatch = /^\/safety\/viewers\/(\d+)(?:\/(kids|parents|bonus))?$/.exec(p);
    if (kidMatch) {
      const id = Number(kidMatch[1]);
      if (method === "POST" && kidMatch[2] === "kids") {
        const input = body as { enabled: boolean; age: string };
        safetyPolicies.set(id, {
          ...safetyPolicies.get(id),
          ...(input.enabled ? householdPolicy : {}),
          kidProfile: input.enabled,
          kidsAge: input.age,
        });
        const user = state.users.find((user) => user.id === id);
        if (user && input.enabled)
          user.maxContentRating =
            input.age === "teens" ? "PG-13" : input.age === "preschool" ? "G" : "PG";
      }
      if (method === "PUT" && kidMatch[2] === "parents") {
        const { parents, groupIds } = body as { parents: number[]; groupIds?: string[] };
        householdParents.set(id, parents);
        if (groupIds) householdParentGroups.set(id, groupIds);
      }
      if (method === "POST" && kidMatch[2] === "bonus") {
        householdBonus.set(
          id,
          (householdBonus.get(id) ?? 0) + Number((body as { minutes: number }).minutes),
        );
        return json(householdDetail(id).watch);
      }
      return json(householdDetail(id));
    }
    const profilePINMatch = /^\/users\/(\d+)\/profile-pin$/.exec(p);
    if (profilePINMatch && method === "PUT") {
      const id = Number(profilePINMatch[1]);
      const { pin } = body as { pin: string | null };
      if (
        pin === null &&
        (id === 1 || id === 3) &&
        viewerGroups.some((group) => group.viewerIds.includes(id))
      )
        return err(409, "pin_required_for_group", "Set a PIN before adding this profile.");
      if (pin === null) profilePINs.delete(id);
      else profilePINs.add(id);
      return json({ pinRequired: pin !== null });
    }

    if (method === "GET" && p === "/openapi.json") {
      const paths = {
        config: ["get", "put"],
        "config/{section}": ["get", "patch", "put"],
        dashboard: ["get"],
        frontends: ["get"],
        "openapi.json": ["get"],
        "plugins/": ["get"],
        "plugins/studio/projects": ["get", "post"],
        "setup/status": ["get"],
      };
      return json({
        openapi: "3.1.0",
        info: { title: "Ether Owner API", version: "mock" },
        paths: Object.fromEntries(
          Object.entries(paths).map(([path, methods]) => [
            `/ether/api/${path}`,
            Object.fromEntries(
              methods.map((method) => [
                method,
                { responses: { "2XX": { description: "Success" } } },
              ]),
            ),
          ]),
        ),
      });
    }
    if (method === "POST" && p === "/image/remote") {
      return new Response(
        '<svg xmlns="http://www.w3.org/2000/svg" width="64" height="96"><rect width="64" height="96" fill="#52525b"/></svg>',
        { headers: { "Content-Type": "image/svg+xml" } },
      );
    }
    if (method === "POST" && p === "/metadata/manual-titles/link-preview") {
      const link = (body as { url?: string }).url ?? "";
      if (!/^https?:\/\//i.test(link)) return err(400, "invalid_title_link", "Invalid URL");
      return json({
        fields: {
          title: "The Red Turtle",
          originalTitle: "La Tortue rouge",
          year: 2016,
          releaseDate: "2016-05-18",
          summary:
            "A shipwrecked man struggles to escape a tropical island until he encounters a mysterious red turtle.",
          genres: ["Animation", "Fantasy"],
          runtimeMinutes: 81,
          ids: { imdb: "tt3666024" },
        },
        artworkUrl: "https://example.com/posters/the-red-turtle.jpg",
        ai: "unconfigured",
      });
    }
    if (p === "/metadata/manual-titles") {
      if (method === "POST") return json(card(manualTitle(body as Fields)), 201);
      if (method !== "GET") return err(405, "method_not_allowed", "method not allowed");
      const list = url.searchParams.get("list");
      if (list === "suggestions") {
        return json({
          items: [...titleSuggestions].flatMap(([key, match]) => {
            const title = byKey.get(key);
            if (!title) return [];
            return [
              {
                ...card(title),
                match: {
                  ...card(match),
                  source: "tmdb",
                  providerId: matchProviderId(match.key, "tmdb"),
                },
              },
            ];
          }),
        });
      }
      const rows =
        list === "edited"
          ? [...overrides.keys()].map((key) => byKey.get(key)!)
          : catalog.filter((item) => item.manualType);
      return json({
        items: rows.map((row) => ({
          ...card(row),
          locked: Object.keys(overrides.get(row.key) ?? {}),
        })),
      });
    }
    if (method === "GET" && p === "/metadata/manual-nfo") return json({ fields: ingestShow });
    if (p === "/metadata/manual-episodes/preview" && method === "POST") {
      return json(
        (body as AttachedSource[]).map((source): EpisodeInput & { season: number } => {
          const title =
            source.ref
              .split("/")
              .at(-1)
              ?.replace(/\.[^.]+$/, "") ?? "";
          const match = /S(\d+)E(\d+)/i.exec(title);
          const date = /\d{4}-\d{2}-\d{2}/.exec(title);
          return {
            season: Number(match?.[1] ?? 1),
            number: Number(match?.[2] ?? 0),
            title,
            airDate: date?.[0] ?? "",
            summary: "",
            runtimeMinutes: 0,
            source,
          };
        }),
      );
    }
    if (method === "GET" && p === "/metadata/manual-files/matches") return json([]);
    if (method === "POST" && p === "/metadata/manual-files") {
      const plugin = "community.studio.localfiles";
      const root = "/media/home-video";
      if (!url.searchParams.has("plugin")) return json([{ plugin, root, name: "Local folders" }]);
      return json({
        items:
          url.searchParams.get("path") === "The Coast Road"
            ? [
                "First Light S01E01.mp4",
                "The Tide Pool S01E02.mp4",
                "The Coast Road 2019-05-25.mp4",
              ].map((name) => ({
                name,
                path: "The Coast Road/" + name,
                directory: false,
                source: { plugin, kind: "file", ref: root + "/The Coast Road/" + name },
              }))
            : [
                { name: "The Coast Road", path: "The Coast Road", directory: true },
                {
                  name: "Winter Concert.mov",
                  path: "Winter Concert.mov",
                  directory: false,
                  source: { plugin, kind: "file", ref: root + "/Winter Concert.mov" },
                },
              ],
      });
    }
    if (p === "/vela/status" && method === "GET") return json(velaStatus);
    if (
      readOnlyClients &&
      method === "POST" &&
      (p === "/vela/check" || p === "/vela/install" || p === "/vela/rollback")
    ) {
      return err(
        403,
        "managed_by_environment",
        "Vela is provided by the read-only ETHER_CLIENTS_DIR directory.",
      );
    }
    if (p === "/vela/check" && method === "POST") return json(velaStatus);
    if (p === "/vela/install" && method === "POST") {
      velaStatus.busy = true;
      velaStatus.phase = "downloading";
      velaStatus.downloaded = 82_000_000;
      velaStatus.total = 193_700_293;
      await new Promise((resolve) => setTimeout(resolve, 3000));
      velaStatus.busy = false;
      velaStatus.phase = "";
      velaStatus.rollbackAvailable = velaStatus.installed;
      velaStatus.installed = true;
      opts.velaInstalled = true;
      velaStatus.installedVersion = "0.1.42";
      velaStatus.availableVersion = "";
      return json(velaStatus);
    }
    if (p === "/vela/rollback" && method === "POST") {
      velaStatus.installedVersion = "0.1.41";
      velaStatus.availableVersion = "0.1.42";
      return json(velaStatus);
    }
    if (p === "/vela/notes" && method === "POST") {
      const version = (body as { version?: string } | null)?.version?.trim().replace(/^v/, "");
      if (
        !version ||
        (version !== velaStatus.installedVersion && version !== velaStatus.availableVersion)
      )
        return err(404, "release_not_found", "Release notes not found for this version.");
      const available = version === velaStatus.availableVersion;
      return json({
        version,
        markdown: [
          `## What's new in Vela ${version}`,
          "",
          "### Playback",
          "",
          available
            ? "- Faster startup when resuming a partially watched episode."
            : "- Resume from where you left off in Continue Watching.",
          "",
          "### Interface",
          "",
          "- Library rows keep their place after a refresh.",
          "- Search now matches titles with accents.",
        ].join("\n"),
        notesUrl: `https://github.com/braedonsaunders/vela/releases/tag/v${version}`,
        published: available ? "2026-11-01T12:00:00Z" : "2026-10-25T12:00:00Z",
      });
    }
    const vs = velaSkins.handle(method, p, body);
    if (vs) return json(vs.body, vs.status);
    if (method === "GET" && p.startsWith("/viewer-plex-defaults/")) {
      const id = Number(p.split("/").pop());
      return json({
        hasProfile: true,
        hasSettings: false,
        audioLanguage: "en",
        autoSelectAudio: true,
        subtitleLanguage: "en",
        subtitleMode: "off",
        filterMovies: "",
        filterTelevision: "",
        allowSync: null,
        ...(state.plexDefaults[id] ?? {}),
      });
    }
    if (
      state.streamDefaults &&
      p === "/stream-preferences/0" &&
      (method === "GET" || method === "PUT")
    ) {
      if (method === "PUT" && body && typeof body === "object") {
        state.streamDefaults = {
          ...state.streamDefaults,
          ...(body as NonNullable<typeof state.streamDefaults>),
        };
      }
      return json(state.streamDefaults);
    }
    const q = url.searchParams;
    const seg = p.split("/").filter(Boolean);
    if (seg[0] === "owner-api-tokens") {
      if (method === "GET") return json({ tokens: ownerAPITokens });
      if (method === "POST") {
        const input = body as Pick<OwnerAPIToken, "name" | "scope" | "expiresAt">;
        const record = { ...input, id: crypto.randomUUID(), createdAt: Date.now(), lastUsed: 0 };
        ownerAPITokens.unshift(record);
        return json({ record, token: "eg1_owner.example-token-for-mock-preview" }, 201);
      }
      if (method === "DELETE") {
        const index = ownerAPITokens.findIndex((token) => token.id === seg[1]);
        if (index < 0) return json({ code: "owner_api_not_found" }, 404);
        ownerAPITokens.splice(index, 1);
        return new Response(null, { status: 204 });
      }
    }
    if (seg[0] === "posters" && seg[1] === "status")
      return json({
        uploaded: uploadedPosters,
        lastUpload: uploadedPosters ? "2026-11-12T20:00:00Z" : null,
        limited: false,
        folder: state.config.posters?.assetFolder ?? "",
        found: state.config.posters?.assetFolder ? 12 : 0,
        folderLimited: false,
      });
    if (seg[0] === "posters" && seg[1] === "clear" && method === "POST") {
      uploadedPosters = 0;
      return json({ ok: true });
    }
    if (seg[0] === "poster-folders") {
      const path = url.searchParams.get("path") || "/media/posters";
      return json({
        path,
        parent: path === "/" ? "/" : path.slice(0, path.lastIndexOf("/")) || "/",
        breadcrumbs: [
          { name: "/", path: "/" },
          ...path
            .split("/")
            .filter(Boolean)
            .map((name, i, parts) => ({ name, path: "/" + parts.slice(0, i + 1).join("/") })),
        ],
        directoryPosters: { "Dune (2021)": 1, "Arrival (2016)": 1, Movies: 0, TV: 0 },
        directories:
          path === "/media/posters" ? ["Dune (2021)", "Arrival (2016)", "Movies", "TV"] : [],
        posters: 12,
        limited: false,
      });
    }

    if (seg[0] === "local-folders") {
      const lfRes = localFolders.handle(
        method,
        seg,
        url,
        (body && typeof body === "object" ? body : {}) as Record<string, unknown>,
      );
      if (lfRes) return lfRes;
    }
    const route = `${method} /${seg.join("/")}`;
    if (
      (seg[0] === "libraries" && seg[1] !== "preview") ||
      (seg[0] === "plugins" && seg[2] === "content-integrations") ||
      seg[0] === "plugins-setup" ||
      seg[0] === "arr-integrations"
    ) {
      return mockLibraries(method, seg, url, body);
    }
    if (seg[0] === "cluster" && seg[1] === "nodes" && seg[2] && !seg[3] && method === "DELETE") {
      const nodes = clusterNodes();
      const node = nodes.find((n) => n.id === seg[2]);
      if (!node) return err(404, "node_not_found", "Node not found");
      const selfNode = nodes[opts.clusterFollower ? 1 : 0] ?? nodes[0];
      if (selfNode && node.id === selfNode.id)
        return err(409, "cannot_remove_self", "Cannot remove this node");
      if (node.live) return err(409, "node_still_live", "Node is still live");
      removedClusterNodes.add(node.id);
      nodeControls.delete(node.id);
      return new Response(null, { status: 204 });
    }
    if (seg[0] === "cluster" && seg[1] === "nodes" && seg[3] === "role-preflight") {
      const nodes = clusterNodes();
      const node = nodes.find((n) => n.id === seg[2]);
      if (!node || q.get("boot") !== node.incarnation)
        return err(409, "stale_boot", "Refresh the node");
      const requestedRole = q.get("roles") ?? "";
      const reasons: string[] = [];
      if (!node.live) reasons.push("not_live");
      const isServing = (n: ClusterNode) =>
        !n.caps.roles?.length || n.caps.roles.includes("server");
      const liveServingOthers = nodes.filter((n) => n.id !== node.id && n.live && isServing(n));
      if (
        requestedRole &&
        requestedRole !== "full" &&
        requestedRole !== "server" &&
        isServing(node) &&
        liveServingOthers.length === 0
      ) {
        reasons.push("last_serving_node");
      }
      return json({
        nodeId: node.id,
        boot: node.incarnation,
        observedAt: new Date().toISOString(),
        membershipSampledAt: node.lastSeen,
        eligible: reasons.length === 0,
        executor: node.live ? "nodecontrol" : "none",
        restartSupported: node.live,
        reasons,
      });
    }
    if (seg[0] === "cluster" && seg[1] === "nodes" && seg[3] === "control") {
      const nodes = clusterNodes();
      const node = nodes.find((n) => n.id === seg[2]);
      if (!node) return err(404, "unavailable", "Unknown node");
      const liveCount = nodes.filter((n) => n.live).length;
      const isFull =
        !node.caps.roles?.length ||
        (node.caps.roles.includes("server") && node.caps.roles.includes("transcode"));
      let saved = nodeControls.get(node.id);
      if (!saved) {
        saved = {
          control: {
            nodeId: node.id,
            boot: node.incarnation!,
            requestedVersion: 0,
            appliedVersion: 0,
            state: "idle",
            updatedAt: new Date().toISOString(),
            observed: {
              weight: node.caps.weight || 1,
              draining: !!node.draining,
              acceptRemoteTranscodes: !!node.caps.acceptRemoteTranscodes,
              hardwareEncoderWorking: !!node.caps.hardwareEncoderWorking,
              name: node.name,
              roles: node.caps.roles ? [...node.caps.roles] : [],
              drainingReason: node.draining ? "manual_maintenance" : "",
              roleRestartPending: false,
              selfUpdateSupported: true,
              updateState: "idle",
            },
            capabilities: [
              { key: "weight", scope: "node", supported: node.live, reason: "" },
              {
                key: "draining",
                scope: "node",
                supported: node.live,
                reason: node.live ? "manual_maintenance" : "not_live",
              },
              {
                key: "acceptRemoteTranscodes",
                scope: "node",
                supported:
                  node.live &&
                  isFull &&
                  (!!node.caps.hardwareEncoderWorking || !!node.caps.acceptRemoteTranscodes),
                reason: "",
              },
              { key: "name", scope: "node", supported: node.live, reason: "" },
              {
                key: "stepDown",
                scope: "node",
                supported: node.live && node.leader && liveCount > 1,
                reason: "",
              },
              {
                key: "roles",
                scope: "node",
                supported: node.live,
                reason: node.live ? "auto_cluster_role" : "not_live",
              },
              { key: "triggerUpdate", scope: "node", supported: node.live, reason: "" },
              ...["maxStreams", "defaultStreamLimit"].map((key) => ({
                key,
                scope: "fleet" as const,
                supported: false,
                reason: "fleet_setting",
              })),
              ...["videoTranscoding"].map((key) => ({
                key,
                scope: "node" as const,
                supported: false,
                reason: "not_allowlisted",
              })),
              ...["maxTranscodes", "hwAccel"].map((key) => ({
                key,
                scope: "node" as const,
                supported: false,
                reason: "restart_required",
              })),
            ],
          },
        };
        nodeControls.set(node.id, saved);
      }
      if (saved.due && Date.now() >= saved.due && node.live) {
        const patch = saved.patch ?? {};
        const ov = { ...(nodeOverrides.get(node.id) ?? {}) };
        if (patch.weight !== undefined) {
          saved.control.observed.weight = patch.weight;
          ov.weight = patch.weight;
          if (node.id === "n-den") state.config.server.clusterWeight = patch.weight;
        }
        if (patch.draining !== undefined) {
          saved.control.observed.draining = patch.draining;
          saved.control.observed.drainingReason = patch.draining ? "manual_maintenance" : "";
          ov.draining = patch.draining;
          if (node.id === "n-den") nodePaused = patch.draining;
        }
        if (patch.acceptRemoteTranscodes !== undefined) {
          saved.control.observed.acceptRemoteTranscodes = patch.acceptRemoteTranscodes;
          ov.acceptRemoteTranscodes = patch.acceptRemoteTranscodes;
        }
        if (patch.name !== undefined) {
          saved.control.observed.name = patch.name;
          ov.name = patch.name;
        }
        if (patch.roles !== undefined) {
          saved.control.observed.roles = [...patch.roles];
          ov.roles = [...patch.roles];
        }
        if (patch.stepDown) {
          const nextLeader = nodes.find((n) => n.id !== node.id && n.live);
          if (nextLeader) mockLeaderId = nextLeader.id;
        }
        if (patch.triggerUpdate) {
          saved.control.observed.updateState = "idle";
        }
        nodeOverrides.set(node.id, ov);
        saved.control.appliedVersion = saved.control.requestedVersion;
        saved.control.state = "applied";
        saved.due = undefined;
      }
      if (node.live) saved.control.updatedAt = new Date().toISOString();
      else saved.control.updatedAt = node.lastSeen;
      if (method === "GET") {
        if (q.get("boot") !== node.incarnation) return err(409, "stale_boot", "Stale boot");
        return json(saved.control);
      }
      if (method === "POST") {
        const request = body as ClusterControlRequest;
        if (
          request.boot !== node.incarnation ||
          request.expectedVersion !== saved.control.requestedVersion ||
          saved.control.state === "pending"
        )
          return err(409, "conflict", "Refresh the node");
        saved.control.requestedVersion++;
        saved.control.state = "pending";
        saved.control.requestId = request.requestId;
        saved.patch = request.patch;
        saved.due = Date.now() + 5000;
        return json(saved.control, 202);
      }
    }
    if (seg[0] === "stream-preferences") {
      if (seg[2] === "shows") return json([]);
      const id = seg[1] ?? "0";
      if (method === "PUT") viewerStreamRules.set(id, body);
      if (method === "DELETE") viewerStreamRules.delete(id);
      return json(
        viewerStreamRules.get(id) ??
          viewerStreamRules.get("0") ??
          state.streamDefaults ?? {
            audioLanguages: ["en"],
            subtitleLanguages: ["en"],
            preferOriginal: true,
            subtitleMode: "foreign-only",
            subtitleStyle: "normal",
            loudness: false,
            nightMode: false,
            dialogueBoost: false,
            plexBoostDialog: "dialogue",
          },
      );
    }
    if (seg[0] === "media-servers") {
      if (!seg[1] && method === "GET") return json(mediaServers);
      const server = mediaServers.find((entry) => entry.id === Number(seg[1]));
      const input = body as { protocol: string; name: string; url: string; stepAside: boolean };
      if (!seg[1] && method === "POST") {
        const saved = {
          id: nextMediaServer++,
          protocol: input.protocol,
          name: input.name || input.url,
          url: input.url,
          stepAside: false,
          checkedAt: 0,
          problem: "",
        };
        mediaServers.push(saved);
        return json(saved);
      }
      if (!server) return json({ error: "not_found" }, 404);
      if (seg[2] === "explain") return json({ cause: "held", held: 0, aired: 0 });
      if (seg[2] === "step-aside") server.stepAside = input.stepAside;
      else if (seg[2] === "sync") server.checkedAt = Math.floor(Date.now() / 1000);
      else if (method === "PUT")
        Object.assign(server, { name: input.name || input.url, url: input.url });
      else if (method === "DELETE") {
        mediaServers = mediaServers.filter((entry) => entry !== server);
        return new Response(null, { status: 204 });
      }
      return json(server);
    }
    if (seg[0] === "plex-servers") {
      // Demo: one owner-run Plex Media Server with the owner mapped.
      const servers = (state as { plexServers?: unknown[] }).plexServers ?? [
        {
          id: 1,
          name: "Living room PMS",
          url: "http://192.168.1.10:32400",
          machineId: "demo-pms",
          version: "1.43.4.10903",
          owner: "owner",
          stepAside: false,
          checkedAt: Math.floor(Date.now() / 1000),
          problem: "",
          viewers: [
            {
              accountId: 1,
              accountName: "owner",
              owner: true,
              userId: 1,
              direction: 3,
              interval: 10,
              canSend: true,
              lastImport: Math.floor(Date.now() / 1000) - 240,
              lastSend: Math.floor(Date.now() / 1000) - 240,
              nextSync: Math.floor(Date.now() / 1000) + 360,
              problem: "",
              unmatched: 1,
            },
          ],
        },
      ];
      (state as { plexServers?: unknown[] }).plexServers = servers;
      if (seg[2] === "accounts" && !seg[3] && method === "GET")
        return json([
          { id: 1, name: "owner", owner: true, userId: 1 },
          { id: 2, name: "family", owner: false, userId: 0 },
        ]);
      if (seg[2] === "accounts" && seg[4] === "backfill" && method === "GET")
        return json({ remoteViews: 128, remoteKnown: true, localWatched: 64, localInProgress: 4 });
      if (
        seg[2] === "accounts" &&
        (seg[4] === "backfill-in" || seg[4] === "backfill-out") &&
        method === "POST"
      ) {
        const srv = servers[0] as { viewers?: Array<Record<string, unknown>> };
        const acctId = Number(seg[3]);
        const nowSec = Math.floor(Date.now() / 1000);
        srv.viewers = (srv.viewers ?? []).map((m) =>
          m.accountId === acctId
            ? {
                ...m,
                ...(seg[4] === "backfill-in"
                  ? { inBackfill: { running: false, processed: 128, total: 128, doneAt: nowSec } }
                  : { outBackfill: { running: false, processed: 68, total: 68, doneAt: nowSec } }),
              }
            : m,
        );
        return json(srv);
      }
      if (seg[2] === "unmatched")
        return json([
          { direction: "in", ref: "9001", title: "Home Video", reason: "no_match", seenAt: 0 },
        ]);
      if (seg[1] && seg[2] === "shared-uplink" && method === "PUT") {
        const srv = servers.find((x) => (x as { id?: number }).id === Number(seg[1])) as
          { sharesUplink?: boolean } | undefined;
        if (!srv) return json({ error: "not_found" }, 404);
        srv.sharesUplink = Boolean((body as { sharesUplink?: boolean }).sharesUplink);
        return json(srv);
      }
      if (seg[1] && seg[2] === "step-aside" && method === "PUT") {
        const next = Boolean((body as { stepAside?: boolean }).stepAside);
        const srv = servers.find((x) => (x as { id?: number }).id === Number(seg[1])) as
          { stepAside?: boolean } | undefined;
        if (srv) srv.stepAside = next;
        return json(srv ?? servers[0]);
      }
      if (seg[1] && method === "DELETE") {
        (state as { plexServers?: unknown[] }).plexServers = [];
        return new Response(null, { status: 204 });
      }
      if (seg[1]) return json(servers[0]);
      return json(servers);
    }
    if (seg[0] === "discovery" && seg[1] === "users") {
      const viewer = Number(seg[2]);
      if (seg[3] === "sync" && seg[4] === "jobs") {
        return json({ id: 1, state: "completed", plex: "synced", count: 0 });
      }
      if (seg[3] === "check") {
        return json({
          state: "completed",
          done: 0,
          total: 0,
          enabled: true,
          nextCheck: new Date(Date.now() + 30 * 60_000).toISOString(),
          ...(state.traktWatchlistFull.has(viewer) ? { traktFull: true } : {}),
        });
      }
      if (seg[3] === "membership" && method === "POST") {
        const keys = (body as { keys?: string[] }).keys || [];
        return json(Object.fromEntries(keys.map((key) => [key, savedForViewer(viewer, key)])));
      }
      if (seg[3] === "catalog" && seg[4] && (method === "PUT" || method === "DELETE")) {
        watchlistChanges.set(`${viewer}:${decodeURIComponent(seg[4])}`, method === "PUT");
        return json({ traktFailed: false, traktPending: false });
      }
      return json([]);
    }
    if (seg[0] === "viewers" && seg[2] === "favorite-episode-alert") return json({ enabled: true });

    if (p === "/users/local" && method === "POST") {
      const b = body as { name?: string; username?: string; password?: string };
      if (!b.username || (b.password ?? "").length < 12)
        return err(
          400,
          "invalid",
          "a username and a password of at least 12 characters are required",
        );
      const id = 200 + state.addedViewers.length;
      const viewer: Viewer = {
        id,
        plexId: 0,
        username: b.username,
        title: b.name?.trim() || b.username,
        isOwner: false,
        accessStatus: "active",
        plays30d: 0,
        hoursWatched30d: 0,
        lifecycle: {
          source: "local",
          paused: false,
          managedBy: "",
          canPause: true,
          canRemove: true,
          canMerge: true,
        },
      };
      state.addedViewers.push(viewer);
      state.users.push({
        id,
        plexId: 0,
        username: viewer.username,
        title: viewer.title,
        thumb: avatarFor(viewer.title),
        isOwner: false,
        lifecycle: viewer.lifecycle,
        streamLimit: 0,
        maxContentRating: "",
        allowedLibraries: [],
      });
      return json({ id }, 201);
    }

    if (p === "/users/invite" && method === "POST") {
      const b = body as { display?: string };
      const id = 200 + state.addedViewers.length;
      const viewer: Viewer = {
        id,
        plexId: 0,
        username: "",
        title: b.display ?? "",
        isOwner: false,
        accessStatus: "active",
        plays30d: 0,
        hoursWatched30d: 0,
        lifecycle: {
          source: "invite",
          paused: false,
          managedBy: "",
          canPause: true,
          canRemove: true,
          canMerge: true,
        },
      };
      state.addedViewers.push(viewer);
      state.users.push({
        id,
        plexId: 0,
        username: viewer.username,
        title: viewer.title,
        thumb: avatarFor(viewer.title),
        isOwner: false,
        lifecycle: viewer.lifecycle,
        streamLimit: 0,
        maxContentRating: "",
        allowedLibraries: [],
      });
      return json({ id, url: "/ether/me#invite=mock-secret" }, 201);
    }

    if (p === "/frontends/dlna/guest" && method === "POST") {
      const viewer: Viewer = {
        id: 100 + state.dlnaGuests.length,
        plexId: 0,
        username: "",
        title: "Living-room guest",
        isOwner: false,
        accessStatus: "active",
        plays30d: 0,
        hoursWatched30d: 0,
        lifecycle: {
          source: "dlnaGuest",
          paused: false,
          managedBy: "",
          canPause: true,
          canRemove: true,
          canMerge: true,
        },
      };
      state.dlnaGuests.push(viewer);
      return json(viewer, 201);
    }

    if (p === "/me/owner-contact" && method === "GET") {
      return json({ contact: state.config.server.contact ?? {} });
    }
    if (p === "/me/watch-together" && method === "GET" && opts.watchTogether) {
      const jellyfin = state.config.frontends?.jellyfin;
      if (!jellyfin?.enabled) return json({ available: false, rooms: [] });
      return json({
        available: true,
        webUrl: `${jellyfin.publishedAddresses?.[0] ?? "http://ether.local/jellyfin"}/web/`,
        rooms:
          opts.watchTogether === "open"
            ? [
                { name: "Friday movie night", state: "playing", members: 4 },
                { name: "After dinner", state: "paused", members: 2 },
                { name: "Weekend watch", state: "waiting", members: 1 },
              ]
            : [],
      });
    }
    if (opts.ownerContact && p === "/me/invite/redeem" && method === "POST") {
      if ((body as { secret?: string }).secret === "mock-secret") {
        return json({ token: "mock-contact-viewer" });
      }
      return err(401, "invite_unavailable", "invalid invite");
    }
    const viewerContact = /^\/viewers\/(\d+)\/contact-info$/.exec(p);
    if (p === "/me/contact-info" || viewerContact) {
      const id = viewerContact ? Number(viewerContact[1]) : 2;
      if (viewerContact && state.boot.admins) return err(403, "forbidden", "Owner required");
      if (!VIEWERS.some((viewer) => viewer.id === id && !viewer.isOwner))
        return err(404, "not_found", "Viewer unavailable");
      if (method === "PUT") {
        const value = body as ViewerContact;
        const saved = { ...emptyContact };
        for (const key of Object.keys(saved) as (keyof ViewerContact)[]) {
          saved[key] = value[key]?.trim() ?? "";
        }
        viewerContacts.set(id, saved);
      }
      return json(viewerContacts.get(id) ?? emptyContact);
    }
    if (
      (opts.viewerPortal || opts.ownerContact || opts.viewerReports) &&
      p === "/me" &&
      method === "GET"
    ) {
      return json({
        id: 2,
        username: "sam",
        title: profileEdits.get(2)?.name ?? "Sam Rivera",
        needsSignInSetup: false,
        hasSeasons: opts.viewerPortal,
      });
    }
    if (opts.viewerPortal) {
      switch (`${method} ${p}`) {
        case "POST /login":
        case "POST /me/login":
          return json({ token: "mock-portal-viewer" });
        case "GET /me/identities":
          return json({
            identities: [
              { id: 1, provider: "local", display: "sam" },
              { id: 2, provider: "plex", display: "samrivera" },
            ],
            hasPassword: true,
          });
        case "GET /me/devices":
          return json({
            devices: [
              {
                hash: "mock-tv",
                surface: "Jellyfin",
                client: "Living Room TV",
                lastUsed: new Date(Date.now() - 86400000).toISOString(),
              },
            ].filter((d) => !revokedPortalDevices.has(d.hash)),
          });
        case "POST /me/devices/revoke": {
          const hash = (body as { hash?: string } | null)?.hash;
          if (hash) revokedPortalDevices.add(hash);
          return json({ ok: true });
        }
        case "POST /me/trakt":
          return json({
            configured: true,
            connected: true,
            username: "samrivera",
            ...(state.traktWatchlistFull.has(2) ? { watchlistFull: true } : {}),
          });
        case "GET /me/season":
          return json(null);
        case "GET /me/season/prefs":
          return json({
            allOff: false,
            off: [],
            choices: [
              { key: "seasons:birthdays", name: "Birthdays", active: false },
              { key: "seasons:halloween", name: "Halloween", active: false },
            ],
          });
      }
    }
    if (opts.viewerReports && p === "/me/reports") {
      if (method === "POST") {
        const report = body as { playId: string };
        if (reportedPlays.has(report.playId))
          return err(409, "already_reported", "You already reported this copy.");
        reportedPlays.add(report.playId);
        return json(null, 204);
      }
      return json({
        plays: [
          {
            playId: "mock-report-1",
            title: "Arrival",
            releaseName: "Arrival.2016.1080p.WEB-DL",
            started: Math.floor(Date.now() / 1000) - 1800,
            reported: reportedPlays.has("mock-report-1"),
          },
          {
            playId: "mock-report-2",
            title: "Dune",
            releaseName: "Dune.2021.2160p.BluRay",
            started: Math.floor(Date.now() / 1000) - 86400,
            reported: reportedPlays.has("mock-report-2"),
          },
        ],
      });
    }
    if (p === "/me/heart-watchlist") {
      if (method === "POST") state.heartWatchlist.set(1, (body as { enabled: boolean }).enabled);
      return json({ enabled: state.heartWatchlist.get(1) ?? false });
    }
    if (p === "/me/metadata-language") {
      if (method === "PUT") viewerMetadataLanguages.set(1, (body as { language: string }).language);
      return json({ language: viewerMetadataLanguages.get(1) ?? "", serverLanguage: "en-US" });
    }
    if (p === "/me/favorites-mirror") {
      if (method === "POST") state.favoritesMirror.set(1, (body as { enabled: boolean }).enabled);
      return json({ enabled: state.favoritesMirror.get(1) ?? true });
    }

    const appsOffset = seg[0] === "me" ? 1 : seg[0] === "viewers" && seg[1] ? 2 : -1;
    if (appsOffset >= 0 && seg[appsOffset] === "apps") {
      const enabled = [
        "plex",
        "jellyfin",
        "emby",
        "silo",
        "stremio",
        "webdav",
        "m3u",
        "xtream",
      ].filter((id) => state.config.frontends?.[id]?.enabled);
      const adapters: Record<
        string,
        {
          name: string;
          logo?: string;
          auth?: string;
          protocolHint?: string;
          pairing?: boolean;
          paired?: boolean;
          pending?: { code: string; deviceName: string; client: string; expiresAt: string }[];
        }
      > = {};
      for (const [id, entry] of Object.entries(state.config.frontends ?? {})) {
        if (!id.startsWith("plugin:") || !entry?.enabled) continue;
        enabled.push(id);
        adapters[id] = {
          name: id.split(":").at(-1) || id,
          auth: "ether_token",
          protocolHint: id.endsWith(":subsonic") ? "subsonic" : undefined,
        };
      }
      const pairingAdapter = setupAdapterPairing
        ? "plugin:demo:reader"
        : "plugin:example.reader:reader";
      const pairingViewer = seg[0] === "viewers" ? (seg[1] ?? "1") : "1";
      if (previewParams.has("adapter-pairing") || setupAdapterPairing) {
        enabled.push(pairingAdapter);
        adapters[pairingAdapter] = {
          name: "Pocket Reader",
          auth: "ether_token",
          pairing: true,
          paired: pairedAdapterViewers.has(pairingViewer),
          pending: adapterPairingPending
            ? [
                {
                  code: "KMR2QW",
                  deviceName: "Living Room Tablet",
                  client: "Pocket Reader",
                  expiresAt: new Date(Date.now() + 300000).toISOString(),
                },
              ]
            : [],
        };
      }
      if (method === "GET" && seg.length === appsOffset + 1)
        return json(Object.keys(adapters).length ? { apps: enabled, adapters } : { apps: enabled });
      const surface = seg[appsOffset + 1] ? decodeURIComponent(seg[appsOffset + 1]!) : undefined;
      if (method === "POST" && surface === "plugin:demo:opds")
        return json({ url: "http://ether.local/books", token: "mock-grant" });
      if (method === "POST" && surface && enabled.includes(surface)) {
        const action = url.searchParams.get("pairing");
        if (action === "approve" || action === "deny") {
          if (
            !adapters[surface]?.pairing ||
            !adapterPairingPending ||
            (body as { code?: string } | null)?.code !== "KMR2QW"
          ) {
            return err(400, "invalid", "invalid code");
          }
          adapterPairingPending = false;
          // The preview's sample reader redeems its approved request immediately.
          if (setupAdapterPairing && action === "approve") pairedAdapterViewers.add(pairingViewer);
          return json({ ok: true });
        }
        if (action === "code" && adapters[surface]?.pairing) {
          const address = "http://ether.local/reader";
          const qr = qrcode(0, "M");
          qr.addData(address);
          qr.make();
          return json({
            code: "7KMR2QW4TX",
            expiresAt: new Date(Date.now() + 300000).toISOString(),
            url: address,
            qr: qr.createDataURL(5, 20),
          });
        }
        const qr =
          "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII=";
        const id = seg[0] === "viewers" ? seg[1] : "1";
        if (surface === "xtream") {
          const grants = xtreamGrants.get(id ?? "1") ?? [];
          grants.push({
            hash: `mock-xtream-${grants.length + 1}`,
            surface: "xtream",
            xtreamUsername: "alice42",
            revealAvailable: true,
            xtreamStreamLimit: 0,
            lastUsed: Date.now(),
          });
          xtreamGrants.set(id ?? "1", grants);
          return json({
            surface,
            url: "http://ether.local/xtream",
            username: "alice42",
            password: "k7m2-9qxr-4t",
            qr: "",
          });
        }
        if (surface === "webdav")
          return json({
            surface,
            url: "http://ether.local/webdav/",
            username: id,
            password: "mock-app-password-7f3a9c2e8b1d6f4a0c9e2b7d5a1f8c3e",
            // Scannable fixture for the modal preview; encodes the mock WebDAV URL.
            qr: "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAMAAAADAAQMAAABoEv5EAAAABlBMVEX///8AAABVwtN+AAABJklEQVR42uzWMa6rMBCF4R+5oPQSvBR2BsnOvJRZAiWFlfPkASV5UaorBbvgNAh9zQgP4+HKlR9FNUGSLTJ/uXUABUgwSbfR/OVMSNoSUBhkJar0A0GZdO8PFGzpCYAUVoAvZ94K9m5fp2Dz+OU3+C0AEJQd+EwrKAxbUgVIkt4+YkOAQUaUdPdnMDqAIEkFqF1fmAo9gPTwLpfN3vWyHgDmUVoJNni5b7/B70E2bJS4X2zE/DzBpgBeJn7XhvV1gm3BLxSmYMtGWCdZDyBbtkTMskE6Gr89AHiZteuJ+VQ4VrVcUt2WougCCpD2Lh/3oXnrAY69BBglvT5ieyCqpEedW9P/5TaGLJvBpyk9wHG0viLso/Q8OHa4ZzWfy10buHLlj/k3ACp8cxu0+Cr1AAAAAElFTkSuQmCC",
          });
        if (surface === "jellyfin" || surface === "emby" || surface === "silo") {
          const viewer = state.users.find((u) => String(u.id) === id) ?? state.users[0];
          const published = state.config.frontends?.[surface]?.publishedAddresses?.[0];
          return json({
            surface,
            url: published || `http://ether.local/${surface}`,
            username: viewer?.username || id,
            password: "mock-app-password",
            qr,
          });
        }
        if (surface.startsWith("plugin:")) {
          const key = surface.split(":").at(-1) || "adapter";
          const url = `http://ether.local/${key}`;
          const token = "mock-grant";
          const code = qrcode(0, "M");
          code.addData(JSON.stringify({ url, token }));
          code.make();
          return json({
            surface,
            url,
            token,
            qr: code.createDataURL(6),
          });
        }
        const published = state.config.frontends?.[surface]?.publishedAddresses?.[0];
        if (published) {
          const trimmed = published.replace(/\/+$/, "");
          const suffix =
            surface === "m3u" ? "/mock-grant/playlist.m3u" : "/mock-grant/manifest.json";
          return json({ surface, url: `${trimmed}${suffix}`, qr });
        }
        const path =
          surface === "m3u" ? "m3u/mock-grant/playlist.m3u" : "stremio/mock-grant/manifest.json";
        return json({ surface, url: `http://ether.local/${path}`, qr });
      }
      return err(404, "not_found", "app unavailable");
    }

    const cached = cacheMock(
      method,
      seg,
      body,
      state.config,
      state.clustered,
      url.searchParams.get("files") === "1",
      url.searchParams,
    );
    if (cached) return json(cached.body, cached.status);

    if (method === "GET" && seg[0] === "kept" && seg[1] === "profiles")
      return json({ profiles: opts.keptProfiles ?? [] });
    const kept = keptListsMock(method, "/" + seg.join("/"), body, url.searchParams);
    if (kept) return json(kept.body, kept.status);
    const copy = keptCopyMock(method, seg, url.searchParams.has("details"));
    if (copy) return json(copy.body, copy.status);
    const asked = keptRequestsMock(method, "/" + seg.join("/"), body, url.searchParams);
    if (asked) return json(asked.body, asked.status);

    const site = sites.handle(method, seg, body, state.config);
    if (site) return json(site.body, site.status);

    if (seg[0] === "plugins" && seg[1] === "demo" && seg[2] === "jobs" && bookScanState) {
      if (method === "POST" && seg[3] === "cancel") {
        bookScanState = "cancelled";
        return json({ ok: true });
      }
      if (method === "GET") {
        const current = bookScanState;
        if (current === "running") bookScanState = "done";
        return json([
          { path: bookScanJob, label: "Scan books", state: current, progress: "24 books found" },
        ]);
      }
    }
    const ext = await extendMock.handle(method, seg, q, body);
    if (ext) return ext;

    const cal = calendar.handle(method, seg, q);
    if (cal) return json(cal.body, cal.status);

    const flw = flowsMock.handle(method, seg, q, body);
    if (flw) return json(flw.body, flw.status);

    const oar = onAir.handle(method, seg, q, body);
    if (oar) return json(oar.body, oar.status);
    if (seg[0] === "livetv" && seg[1] === "dvr") {
      const dvr = liveTV.handleDVR(method, seg.slice(2), q, body, state.config.liveTV?.dvr);
      return json(dvr.body, dvr.status);
    }
    const tvr = liveTV.handle(method, seg, q, body);
    if (tvr) return json(tvr.body, tvr.status);

    const tr = trash.handle(method, seg, body, state.config, q, mockArr);
    if (tr) return json(tr.body, tr.status);

    const qm = qualityMock.handle(
      method,
      seg,
      q,
      body,
      state.config,
      mockLibs.map((l) => ({
        id: Number(l.id),
        name: String(l.name ?? ""),
        source: String(l.source ?? "builtin"),
        mediaType: l.mediaType ? String(l.mediaType) : undefined,
        pluginId: l.pluginId ? String(l.pluginId) : undefined,
        pluginName: l.pluginName ? String(l.pluginName) : undefined,
        sort: Number(l.sort ?? 0),
        hidden: Boolean(l.hidden),
      })),
      (id) => safetyPolicies.get(id),
      (key) => {
        const hit = byKey.get(key);
        if (!hit) return null;
        const isEpisode = hit.type === "episode" || hit.type === "show";
        return {
          kind: isEpisode ? "episode" : "movie",
          libraryIds: isEpisode ? [2] : [1, 4],
        };
      },
    );
    if (qm) return json(qm.body, qm.status);

    const rc = await releaseConsole.handle(method, seg, q, body);
    if (rc)
      return rc.status === 204 ? new Response(null, { status: 204 }) : json(rc.body, rc.status);

    const mx = mediux.handle(method, p, q, body);
    if (mx) return json(mx.body, mx.status);

    const md = metadata(method, p, body, q);
    if (md && p.startsWith("/discovery/overlays/explain/")) {
      const skipped = mediux.skippedLayers(decodeURIComponent(p.split("/").pop() ?? ""));
      if (skipped.length) {
        const report = (await md.json()) as { labels: string[]; layers: unknown[] };
        return json({
          ...report,
          labels: ["MediUX", ...report.labels],
          layers: [
            ...report.layers,
            ...skipped.map((key) => ({
              key,
              state: "skipped",
              labels: [],
              reason: "custom_artwork",
            })),
          ],
        });
      }
    }
    if (md) return md;

    const mr = maintenance.handle(method, seg, body);
    if (mr) return json(mr.body, mr.status);

    const pr = problemsMock.handle(method, seg, q, body);
    if (pr?.download)
      return new Response(pr.download.text, {
        status: pr.status,
        headers: {
          "Content-Type": "application/zip",
          "Content-Disposition": `attachment; filename="${pr.download.name}"`,
        },
      });
    if (pr) return json(pr.body, pr.status);

    if (
      method === "GET" &&
      seg[0] === "stats" &&
      seg[1] === "plays" &&
      seg[2] &&
      seg.length === 3
    ) {
      const targetId = decodeURIComponent(seg[2]);
      const exPlay = experience.handle(method, seg, q);
      if (exPlay && exPlay.status === 200) return json(exPlay.body, exPlay.status);
      const liveSession = (dashboard().sections.sessions as Array<Record<string, unknown>>).find(
        (s) => s.ID === targetId || s.id === targetId,
      );
      if (liveSession) {
        const started = liveSession.StartedAt
          ? Math.floor(new Date(String(liveSession.StartedAt)).getTime() / 1000)
          : Math.floor(Date.now() / 1000);
        const nowSec = Math.floor(Date.now() / 1000);
        const info = (liveSession.Info ?? {}) as Record<string, unknown>;
        const client = (liveSession.Client ?? {}) as Record<string, unknown>;
        const exp = (liveSession.experience ?? {}) as Record<string, unknown>;
        const res = (liveSession.Resolution ?? {}) as Record<string, unknown>;
        const rel = (res.release ?? {}) as Record<string, unknown>;
        const source = liveSession.playbackSource as Record<string, unknown> | undefined;
        const durationMs = Math.round(Number(info.duration || 0) / 1e6);
        const watchedMs = Math.max(0, (nowSec - started) * 1000);
        const bytes = Number(liveSession.BytesServed || 0);
        return json({
          id: targetId,
          userId: Number(liveSession.UserID || 0),
          username: String(liveSession.Username || ""),
          ratingKey: Number(liveSession.ratingKey || liveSession.Key || 0),
          title: String(liveSession.TitleName || ""),
          platform: String(client.platform || client.product || ""),
          device: String(client.deviceName || client.product || ""),
          decision: String(liveSession.Decision || ""),
          started,
          updated: nowSec,
          ended: 0,
          watchedMs,
          durationMs,
          bytes,
          completed: false,
          failovers: Number(liveSession.Failovers || 0),
          switches: Number(liveSession.Failovers || 0),
          origin: String((source ? source.sourceOrigin : liveSession.origin) ?? ""),
          release: String((source ? source.releaseName : rel.name) ?? ""),
          ip: String(liveSession.ip || ""),
          remote: Boolean(client.remote),
          measured: Boolean(exp.requested),
          startMs: exp.pictured ? Math.round(Number(exp.startTime || 0) / 1e6) : null,
          bufferEvents: exp.requested ? Number(exp.bufferEvents || 0) : null,
          bufferMs: exp.requested ? Math.round(Number(exp.buffering || 0) / 1e6) : null,
          failed: false,
          error: "",
          reasonKind: "",
          reasonDetail: "",
          sourceKbps: Number(info.bitrateKbps || liveSession.bitrateKbps || 0),
          avgBitrateKbps: watchedMs > 0 && bytes > 0 ? Math.round((bytes * 8) / watchedMs) : 0,
          uhd: /2160p|4k/i.test(String(liveSession.sourceVideo || "")),
          hdr: /hdr|dolby vision|hlg/i.test(String(liveSession.sourceVideo || "")),
        });
      }
      if (exPlay) return json(exPlay.body, exPlay.status);
    }
    const ex = experience.handle(method, seg, q);
    if (ex) return json(ex.body, ex.status);

    if (seg[0] === "frontends" && seg[1] === "qr" && seg.length === 2 && method === "GET") {
      const target = q.get("url") ?? "";
      if (!target || /:\/\/[^/]*@/.test(target)) {
        return err(400, "invalid_url", "Invalid URL");
      }
      const b64 =
        "iVBORw0KGgoAAAANSUhEUgAAAMAAAADAAQMAAABoEv5EAAAABlBMVEX///8AAABVwtN+AAABJklEQVR42uzWMa6rMBCF4R+5oPQSvBR2BsnOvJRZAiWFlfPkASV5UaorBbvgNAh9zQgP4+HKlR9FNUGSLTJ/uXUABUgwSbfR/OVMSNoSUBhkJar0A0GZdO8PFGzpCYAUVoAvZ94K9m5fp2Dz+OU3+C0AEJQd+EwrKAxbUgVIkt4+YkOAQUaUdPdnMDqAIEkFqF1fmAo9gPTwLpfN3vWyHgDmUVoJNni5b7/B70E2bJS4X2zE/DzBpgBeJn7XhvV1gm3BLxSmYMtGWCdZDyBbtkTMskE6Gr89AHiZteuJ+VQ4VrVcUt2WougCCpD2Lh/3oXnrAY69BBglvT5ieyCqpEedW9P/5TaGLJvBpyk9wHG0viLso/Q8OHa4ZzWfy10buHLlj/k3ACp8cxu0+Cr1AAAAAElFTkSuQmCC";
      const bin = atob(b64);
      const bytes = new Uint8Array(bin.length);
      for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
      return new Response(bytes, { status: 200, headers: { "Content-Type": "image/png" } });
    }
    const mockRuntimePort = (id: string, configuredPort?: number) => {
      if (
        opts.portConflict &&
        id === "jellyfin" &&
        state.config.frontendPorts?.jellyfin == null &&
        configuredPort
      ) {
        return {
          actualPort: 8098,
          busyPort: configuredPort,
          busyPortHolder: opts.portConflict === "unknown" ? undefined : "Jellyfin Server",
        };
      }
      return { actualPort: configuredPort, busyPort: undefined, busyPortHolder: undefined };
    };
    const mockConnectUrls = (id: string, port?: number) => {
      if (id === "plex" && port) {
        return [
          `http://192.168.1.20:${port}`,
          `http://100.64.0.20:${port}`,
          `https://203-0-113-7.abc.plex.direct:${port}`,
        ];
      }
      if ((id === "jellyfin" || id === "emby" || id === "silo") && port) {
        return [
          `http://192.168.1.20:${port}`,
          `http://100.64.0.20:${port}`,
          `http://[fd00::20]:${port}`,
          `http://192.168.1.20:${state.config.server.port}/${id}`,
        ];
      }
      if (id === "vela") {
        if (opts.velaInstalled !== true) return [];
        const serveMain = state.config.frontends?.vela?.settings?.serveOnMainPort !== false;
        const urls: string[] = [];
        if (port) {
          urls.push(`http://192.168.1.20:${port}`, `http://100.64.0.20:${port}`);
        }
        if (!port || serveMain) {
          urls.push(
            `http://192.168.1.20:${state.config.server.port}/vela`,
            `http://100.64.0.20:${state.config.server.port}/vela`,
          );
        }
        return urls;
      }
      if (id === "stremio" || id === "webdav" || id === "dlna" || id === "m3u" || id === "xtream") {
        return [`http://192.168.1.20:${state.config.server.port}/${id}`];
      }
      return [];
    };
    const mockObservedAddresses = (id: string, enabled: boolean): string[] => {
      if (!enabled) return [];
      if (id === "jellyfin") {
        return ["https://jellyfin.example.com", "https://media.example.com/jellyfin"];
      }
      return [];
    };
    const mockPublishedAddresses = (id: string): string[] => {
      if (id === "plex") {
        return [...(state.config.plex?.customUrls ?? [])];
      }
      const entry = state.config.frontends?.[id];
      if (entry?.publishedAddresses?.length) return [...entry.publishedAddresses];
      if (entry?.publicUrl) return [entry.publicUrl];
      return [];
    };
    // Settings schemas mirror internal/frontend (WS1d): keep beside the
    // descriptors so the Apps page renders from the same shape.
    const mediaBrowserSchema = (quickConnect: boolean) => ({
      signInHelp: true,
      sections: [
        {
          key: "find",
          fields: [
            { key: "serverName", kind: "serverName" },
            { key: "port", kind: "port", min: 1, max: 65535 },
            { key: "discovery", kind: "bool", more: true },
            ...(quickConnect ? [{ key: "quickConnect", kind: "bool", more: true }] : []),
            { key: "publicViewerPicker", kind: "bool", more: true },
          ],
        },
        ...(quickConnect
          ? [
              {
                key: "look",
                fields: [
                  { key: "webTheme", kind: "string", max: 40 },
                  { key: "customCss", kind: "string", max: 65536 },
                ],
              },
            ]
          : []),
      ],
    });
    const accountSchema = (note: string) => ({
      accountConnect: true,
      sections: [{ key: "connect", fields: [{ key: note, kind: "note" }] }],
    });
    const protocolDefs = [
      { id: "vela", name: "Vela", defaultPort: 8098, settingsSchema: VELA_SETTINGS_SCHEMA },
      {
        id: "plex",
        name: "Plex",
        defaultPort: 32400,
        settingsSchema: {
          sections: [{ key: "find", fields: [{ key: "port", kind: "port", min: 1, max: 65535 }] }],
        },
      },
      {
        id: "jellyfin",
        name: "Jellyfin",
        defaultPort: 8096,
        settingsSchema: mediaBrowserSchema(true),
      },
      { id: "emby", name: "Emby", defaultPort: 8097, settingsSchema: mediaBrowserSchema(false) },
      { id: "stremio", name: "Stremio", settingsSchema: accountSchema("addon") },
      {
        id: "silo",
        name: "Silo",
        defaultPort: 8090,
        settingsSchema: {
          signInHelp: true,
          sections: [
            {
              key: "find",
              fields: [
                { key: "serverName", kind: "serverName" },
                { key: "port", kind: "port", min: 1, max: 65535 },
                { key: "discovery", kind: "bool", more: true },
              ],
            },
          ],
        },
      },
      {
        id: "dlna",
        name: "DLNA",
        settingsSchema: {
          sections: [
            {
              key: "tv",
              fields: [
                { key: "serverName", kind: "serverName" },
                { key: "viewerId", kind: "viewer" },
                { key: "discovery", kind: "bool", more: true },
              ],
            },
          ],
        },
      },
      { id: "webdav", name: "Files (WebDAV)", settingsSchema: accountSchema("files") },
      { id: "m3u", name: "M3U & XMLTV", settingsSchema: accountSchema("playlist") },
      { id: "xtream", name: "IPTV apps (Xtream)", settingsSchema: accountSchema("xtream") },
      // A plugin adapter (ether.music) that has not shipped its own icon yet.
      // Plugins install after first-run setup, so the setup chooser never lists it.
      ...(state.config.setupComplete
        ? [
            {
              id: subsonicId,
              name: "Subsonic",
              auth: "query_credentials",
              protocolHint: "subsonic",
              pathPrefix: "/subsonic",
            },
          ]
        : []),
    ];
    if (seg[0] === "frontends" && seg.length === 1 && method === "GET") {
      return json(
        protocolDefs.map((descriptor) => {
          const entry = state.config.frontends?.[descriptor.id];
          const enabled =
            descriptor.id === subsonicId
              ? subsonicEnabled()
              : (entry?.enabled ??
                (descriptor.id === "vela" ||
                  (state.config.frontends == null && descriptor.id === "plex")));
          const configuredPort =
            descriptor.id === "plex"
              ? (state.config.frontendPorts?.plex ??
                state.config.server.port ??
                descriptor.defaultPort)
              : descriptor.id === "vela"
                ? state.config.frontendPorts?.vela
                : (state.config.frontendPorts?.[descriptor.id] ?? descriptor.defaultPort);
          const runtime = mockRuntimePort(descriptor.id, configuredPort);
          const port = runtime.actualPort;
          const observed = mockObservedAddresses(descriptor.id, enabled);
          const published = mockPublishedAddresses(descriptor.id);
          return {
            descriptor,
            enabled,
            status: {
              webPlayerReady:
                descriptor.id === "vela"
                  ? velaStatus.installed
                  : descriptor.id === "jellyfin"
                    ? clientsStatus().jellyfinWeb.ready
                    : false,
              addresses: enabled && port ? [`127.0.0.1:${port}`] : [],
              connectUrls: enabled ? mockConnectUrls(descriptor.id, port) : [],
              ...(observed.length ? { observedAddresses: observed } : {}),
              ...(published.length ? { publishedAddresses: published } : {}),
              ...(enabled && runtime.busyPort
                ? {
                    busyPort: runtime.busyPort,
                    actualPort: runtime.actualPort,
                    ...(runtime.busyPortHolder ? { busyPortHolder: runtime.busyPortHolder } : {}),
                    warnings: [
                      `Another server on this computer is using port ${runtime.busyPort}; Ether still works at 127.0.0.1:${runtime.actualPort}`,
                    ],
                  }
                : {}),
              lan: "unknown",
              wan: "unknown",
              ...(descriptor.id === "plex" ? plexWANStatus() : undefined),
              clients24h: 0,
              clients24hKnown: true,
              liveStreams: 0,
              liveStreamsKnown: true,
              targetVersion: "",
              conformance: "unknown",
            },
          };
        }),
      );
    }
    if (seg[0] === "frontends" && seg.length === 3) {
      const [, id, action] = seg;
      const descriptor = protocolDefs.find((item) => item.id === id);
      if (!descriptor) return err(404, "not_found", "Front end not found");
      if (action === "status" && method === "GET") {
        const enabled =
          state.config.frontends?.[id!]?.enabled ??
          (id === "vela" || (state.config.frontends == null && id === "plex"));
        const configuredPort =
          id === "plex"
            ? (state.config.frontendPorts?.plex ??
              state.config.server.port ??
              descriptor.defaultPort)
            : id === "vela"
              ? state.config.frontendPorts?.vela
              : (state.config.frontendPorts?.[id!] ?? descriptor.defaultPort);
        const runtime = mockRuntimePort(id ?? "", configuredPort);
        const port = runtime.actualPort;
        const observed = mockObservedAddresses(id ?? "", enabled);
        const published = mockPublishedAddresses(id ?? "");
        return json({
          webPlayerReady:
            id === "vela"
              ? velaStatus.installed
              : id === "jellyfin"
                ? clientsStatus().jellyfinWeb.ready
                : false,
          addresses: enabled && port ? [`127.0.0.1:${port}`] : [],
          connectUrls: enabled ? mockConnectUrls(id ?? "", port) : [],
          ...(observed.length ? { observedAddresses: observed } : {}),
          ...(published.length ? { publishedAddresses: published } : {}),
          ...(enabled && runtime.busyPort
            ? {
                busyPort: runtime.busyPort,
                actualPort: runtime.actualPort,
                ...(runtime.busyPortHolder ? { busyPortHolder: runtime.busyPortHolder } : {}),
                warnings: [
                  `Another server on this computer is using port ${runtime.busyPort}; Ether still works at 127.0.0.1:${runtime.actualPort}`,
                ],
              }
            : {}),
          lan: "unknown",
          wan: "unknown",
          ...(id === "plex" ? plexWANStatus() : undefined),
          clients24h: 0,
          clients24hKnown: true,
          liveStreams: 0,
          liveStreamsKnown: true,
          targetVersion: "",
          conformance: "unknown",
        });
      }
      if (action === "settings" && method === "GET") {
        const published = mockPublishedAddresses(id!);
        const storedPort =
          id === "vela"
            ? state.config.frontendPorts?.vela
            : (state.config.frontendPorts?.[id!] ?? descriptor.defaultPort);
        return json({
          ...state.config.frontends?.[id!]?.settings,
          ...(id !== "plex" && published.length ? { publishedAddresses: published } : {}),
          ...(storedPort ? { port: storedPort } : {}),
        });
      }
      const entries =
        state.config.frontends ?? (state.config.frontends = { plex: { enabled: true } });
      const entry = entries[id!] ?? (entries[id!] = { enabled: id === "vela" });
      if (id === "vela" && action === "wordmark" && method === "POST") {
        const uploaded = await velaBranding.upload(body);
        return json(uploaded.body, uploaded.status);
      }
      if (id === "vela" && action === "icon" && method === "POST") {
        const uploaded = await velaBranding.uploadIcon(body);
        return json(uploaded.body, uploaded.status);
      }
      if (action === "settings" && method === "PUT") {
        const { port, publishedAddresses, publicUrl, ...settings } = body as Record<
          string,
          unknown
        >;
        if (publishedAddresses !== undefined) {
          if (id === "plex") {
            return err(400, "invalid", "configure Plex published addresses under Plex settings");
          }
          if (!Array.isArray(publishedAddresses)) {
            return err(400, "invalid", "publishedAddresses must be a list of URLs");
          }
          const clean = publishedAddresses
            .map((v) => String(v).trim().replace(/\/+$/, ""))
            .filter(Boolean);
          if (clean.length) entry.publishedAddresses = clean;
          else delete entry.publishedAddresses;
          delete entry.publicUrl;
        } else if (typeof publicUrl === "string") {
          const clean = publicUrl.trim().replace(/\/+$/, "");
          if (clean) entry.publishedAddresses = [clean];
          else delete entry.publishedAddresses;
          delete entry.publicUrl;
        }
        if (id === "vela") {
          if (typeof settings.appName === "string") {
            const trimmed = settings.appName.trim();
            if (trimmed) settings.appName = trimmed;
            else delete settings.appName;
          }
          if (settings.wordmark == null) delete settings.wordmark;
          if (
            settings.trailerPlayback !== undefined &&
            settings.trailerPlayback !== "server" &&
            settings.trailerPlayback !== "clientWhenPossible"
          ) {
            return json({ error: { message: "invalid Vela setting" } }, 400);
          }
          if (
            settings.livePreview !== undefined &&
            settings.livePreview !== "auto" &&
            settings.livePreview !== "on-click" &&
            settings.livePreview !== "off"
          ) {
            return json({ error: { message: "invalid livePreview" } }, 400);
          }
          if (settings.appIcon == null) delete settings.appIcon;
        }
        if (id === "vela" && typeof port !== "number") {
          delete settings.serveOnMainPort;
        }
        entry.settings = settings;
        if (typeof port === "number") {
          (state.config.frontendPorts ??= {})[id!] = port;
          if (id === "plex") state.config.server.port = port;
        } else if (state.config.frontendPorts) {
          delete state.config.frontendPorts[id!];
        }
        return json({ ok: true });
      }
      if (
        action === "enabled" &&
        method === "PUT" &&
        typeof (body as { enabled?: unknown }).enabled === "boolean"
      ) {
        entry.enabled = (body as { enabled: boolean }).enabled;
        return json({ ok: true });
      }
      if (action === "api-keys" && (id === "jellyfin" || id === "emby")) {
        if (method === "GET") {
          return json(state.frontendApiKeys[id] ?? []);
        }
        if (method === "POST") {
          const rawName =
            typeof (body as { appName?: unknown } | undefined)?.appName === "string"
              ? (body as { appName: string }).appName.trim()
              : "";
          const appName = rawName || "Console";
          if (appName.length > 128) {
            return err(400, "invalid_app_name", "Application name must be 128 characters or fewer");
          }
          const list = (state.frontendApiKeys[id] ??= []);
          const nextId = list.reduce((max, k) => Math.max(max, k.id), 0) + 1;
          const item = { id: nextId, appName, createdAt: new Date().toISOString() };
          list.push(item);
          const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_";
          const secret =
            "ek1_" +
            Array.from(
              { length: 43 },
              (_, idx) => alphabet[(nextId * 31 + idx * 17 + appName.length * 7) % alphabet.length],
            ).join("");
          return json({ ...item, secret }, 201);
        }
      }
    }
    if (
      seg[0] === "frontends" &&
      seg.length === 4 &&
      seg[2] === "api-keys" &&
      method === "DELETE" &&
      (seg[1] === "jellyfin" || seg[1] === "emby")
    ) {
      const keyId = Number(seg[3]);
      const list = state.frontendApiKeys[seg[1]] ?? [];
      const idx = list.findIndex((k) => k.id === keyId);
      if (idx < 0) return err(404, "not_found", "API key not found");
      list.splice(idx, 1);
      return json({ ok: true });
    }

    if (
      method === "POST" &&
      seg.length === 4 &&
      seg[0] === "test" &&
      seg[3] === "speed" &&
      (seg[1] === "usenet" || seg[1] === "debrid")
    ) {
      const usenet = seg[1] === "usenet";
      const providers = usenet ? state.config.usenet.providers : state.config.debrid?.providers;
      if (
        !providers?.some(
          (provider) => provider.id === decodeURIComponent(seg[2]!) && provider.enabled,
        )
      ) {
        return json({ status: "unavailable" });
      }
      const slow = usenet && !opts.fastUsenetSpeed;
      const mbps = slow ? 0.65 : 6.4;
      const connections = usenet ? 4 : 1;
      return json({
        status: "ok",
        at: new Date().toISOString(),
        seconds: 10,
        mbps,
        mbpsPerConnection: mbps / connections,
        streamMbps: mbps * 8 * 0.8,
        typicalMbps: 10.16,
        connections,
        opened: usenet ? 2 : 1,
        refused: 0,
        misses: slow ? 3 : 0,
        spareOnly: slow,
        streamsPlaying: slow ? 2 : 0,
      });
    }

    if (
      method === "GET" &&
      seg[0] === "availability" &&
      seg[1] === "title" &&
      seg.length === 3 &&
      q.get("view") === "spending"
    ) {
      const title = byKey.get(decodeURIComponent(seg[2]!));
      const paged = title?.title === "Midnight Verdict";
      if (!title || (!paged && title.key !== singlePageSpendingKey)) {
        return json({ entries: [], more: false });
      }
      const release = title.title.replaceAll(" ", ".");
      const entries = [
        {
          id: "check-1",
          started: spendingNow - 3800,
          kind: "check",
          source: "Example Indexer",
          release: `${release}.1080p.WEB-DL`,
          result: "verified",
          costs: [
            { resource: "check", amount: 1 },
            { resource: "grab", amount: 1 },
            { resource: "bytes", amount: 4_285_600 },
          ],
        },
        {
          id: "cache-1",
          started: spendingNow - 7200,
          kind: "cache",
          shared: 3,
          release: `${release}.2160p.WEB-DL`,
          result: "uncached",
          costs: [{ resource: "debrid", amount: 1, source: "Example Download Service" }],
        },
        {
          id: "search-1",
          started: spendingNow - 90_000,
          kind: "search",
          source: "Example Indexer",
          result: "found",
          costs: [{ resource: "hit", amount: 1 }],
        },
      ];
      const before = q.get("before");
      const remaining = before
        ? entries.filter((entry) => entry.started < Number(before))
        : entries;
      const limit = paged ? 2 : entries.length;
      return json({ entries: remaining.slice(0, limit), more: remaining.length > limit });
    }

    // Static routes
    const administratorMember = ("/" + seg.join("/")).match(/^\/admins\/members\/(\d+)$/);
    if (administratorMember && (method === "PUT" || method === "DELETE")) {
      const userId = Number(administratorMember[1]);
      const index = administratorMembers.findIndex((entry) => entry.userId === userId);
      if (index >= 0) administratorMembers.splice(index, 1);
      if (method === "PUT") {
        const viewer = [...VIEWERS, ...state.addedViewers].find((entry) => entry.id === userId);
        administratorMembers.push({
          userId,
          roleId: (body as { roleId: number }).roleId,
          name: viewer?.title || viewer?.username || String(userId),
          addedAt: new Date().toISOString(),
        });
      }
      return json({ ok: true });
    }
    switch (route) {
      case "GET /availability/title/1":
        return json({ code: "playable" });
      case "GET /availability/summary":
        return json({
          ready: 12,
          waiting: 34,
          lastChecked: Math.floor(Date.now() / 1000) - 300,
        });
      case "GET /web-player":
      case "POST /web-player":
      case "GET /me/web-player":
      case "POST /me/web-player": {
        const players = [
          ...(opts.velaInstalled ? [{ id: "vela", url: `${window.location.origin}/vela/` }] : []),
          { id: "jellyfin", url: `${window.location.origin}/jellyfin/web/ether-signin` },
        ];
        const target =
          players.find((player) => player.id === q.get("app")) ??
          players.find((player) => player.id === "jellyfin")!;
        return json({ available: true, players, url: target.url });
      }
      case "POST /auth/owner-reset/request":
        return json({ ok: true });
      case "POST /auth/owner-reset/verify":
        return json({ token: "mock-owner-reset", username: "owner" });
      case "POST /auth/owner-reset/complete":
        state.boot.authenticated = true;
        return json({ token: "mock-owner-session" });
      case "GET /bootstrap":
      case "GET /health":
        return json(state.boot);
      case "GET /season":
        return json({ season: null });
      case "GET /server/proxy-hint": {
        const trusted = state.config.server.trustedProxyCIDRs ?? [];
        const proxies =
          opts.untrustedProxy && !trusted.includes("172.18.0.2") && !trusted.includes("npm")
            ? [
                {
                  address: "172.18.0.2",
                  name: "npm",
                  requests: 42,
                  lastSeen: new Date().toISOString(),
                },
              ]
            : [];
        return json({
          proxies,
          ...(opts.envPublicUrl
            ? {
                publicUrl:
                  opts.envPublicUrl === "invalid"
                    ? { variable: "ETHER_PUBLIC_URL", invalid: true }
                    : { variable: "ETHER_PUBLIC_URL", url: opts.envPublicUrl },
              }
            : {}),
          ...(opts.envTrustedProxies
            ? {
                environment: {
                  variable: "ETHER_TRUSTED_PROXIES",
                  entries: opts.envTrustedProxies,
                },
              }
            : {}),
        });
      }
      case "GET /server/console-listener": {
        const mainPort = state.config.server.port ?? 32400;
        const configuredPort = state.config.server.consolePort ?? 0;
        const disableOnMain = Boolean(state.config.server.disableConsoleOnMainPort);
        return json({
          configuredPort,
          activePort: configuredPort > 0 && configuredPort !== mainPort ? configuredPort : 0,
          mainPort,
          onMainPort: configuredPort <= 0 || !disableOnMain,
          fallback: false,
        });
      }
      case "GET /dashboard":
        return json(dashboard());
      case "GET /indexer-usage":
        return json(indexerUsage(state.config.indexers));
      case "GET /indexer-order":
        return json(indexerOrder());
      case "PUT /indexer-order": {
        const order = (body as { order?: unknown })?.order;
        if (!Array.isArray(order) || order.some((id) => typeof id !== "string")) {
          return json(
            { error: { code: "bad_json", message: "Send the order as {order: [ids]}." } },
            400,
          );
        }
        const owner = new Set((state.config.indexers ?? []).map((ix) => ix.id));
        const sources = new Set(extendMock.sourcePlugins().map((p) => `plugin:${p.id}`));
        if (
          new Set(order).size !== order.length ||
          order.some((id) => !owner.has(id) && !sources.has(id))
        ) {
          return json(
            {
              error: {
                code: "invalid_order",
                message:
                  "The list names an indexer that is no longer installed. Reload and try again.",
              },
            },
            400,
          );
        }
        const pos = new Map(order.map((id, i) => [id, i] as const));
        const rest = (state.config.indexers ?? [])
          .filter((ix) => !pos.has(ix.id))
          .sort((a, b) => a.priority - b.priority);
        state.config.indexers = (state.config.indexers ?? []).map((ix) => ({
          ...ix,
          priority: pos.get(ix.id) ?? order.length + rest.indexOf(ix),
        }));
        state.config.pluginIndexers = order
          .map((id, i) => ({ id, i }))
          .filter(({ id }) => id.startsWith("plugin:") && !owner.has(id))
          .map(({ id, i }) => ({ plugin: id.slice("plugin:".length), priority: i }));
        return json(indexerOrder());
      }
      case "GET /stats/sources":
        return json(sourceHistory(Math.min(90, Math.max(1, Number(q.get("days")) || 30))));
      case "GET /stats/infrastructure":
        return json(infrastructure());
      case "PUT /stats/costs":
        saveCost(body as { kind: string; id: string; monthly: number; currency: string });
        return json({ ok: true });
      case "GET /config": {
        if (q.getAll("include").includes("defaults")) {
          return json({
            config: state.config,
            defaults: {
              ...configDefaults.config,
              server: {
                ...configDefaults.config.server,
                machineIdentifier: state.config.server.machineIdentifier,
              },
              plex: {
                ...configDefaults.config.plex,
                clientIdentifier: state.config.plex.clientIdentifier,
              },
            },
          });
        }
        if (q.get("include") !== "streamLimit") return json({ config: state.config });
        const usenetConnections = (state.config.usenet.providers ?? [])
          .filter((provider) => provider.enabled && !provider.backfill)
          .reduce((total, provider) => total + Math.max(0, provider.connections), 0);
        return json({
          config: state.config,
          streamLimit: {
            effective: state.config.server.maxStreams || Math.ceil(usenetConnections / 8),
            usenetConnections,
          },
        });
      }
      case "PUT /config":
        state.config = body as EtherConfig;
        for (const key of ["tmdbKey", "tvdbKey", "fanartKey"] as const) {
          if (state.config.catalog[key]) state.config.catalog[key] = "••••";
        }
        return json({ config: state.config });
      case "GET /metadata/sources":
        return json({
          sources: metadataSources(),
          ...(opts.envMetadataEndpoints && Object.keys(opts.envMetadataEndpoints).length > 0
            ? { endpoints: opts.envMetadataEndpoints }
            : {}),
        });
      case "GET /setup/presets/torrentio":
        return json({ name: "Torrentio", url: "https://torrentio.strem.fun/manifest.json" });
      case "GET /setup/status": {
        const steps = setupSteps();
        return json({
          setupComplete: state.config.setupComplete,
          requiredComplete: steps.every((s) => !s.required || s.complete),
          steps,
        });
      }
      case "POST /setup/complete": {
        const steps = setupSteps();
        const request = body as { skippedSteps?: string[]; force?: boolean } | undefined;
        const skipped = request?.skippedSteps ?? [];
        if (skipped.some((id) => id !== "sources" && id !== "indexers"))
          return err(400, "invalid_request", "Only Sources and Indexers can be skipped");
        const missing = steps.find(
          (s) =>
            s.required &&
            !s.complete &&
            !(
              (s.id === "sources" || s.id === "indexers") &&
              (request?.force || skipped.includes(s.id))
            ),
        );
        if (missing)
          return err(
            409,
            missing.id === "plex" ? "plex_required" : "setup_incomplete",
            missing.title + " is incomplete",
          );
        state.config.setupComplete = true;
        state.boot.setupComplete = true;
        return json({
          setupComplete: true,
          requiredComplete: steps.every((s) => !s.required || s.complete),
          steps,
        });
      }
      case "POST /setup/reopen":
        return json({
          setupComplete: state.config.setupComplete,
          requiredComplete: true,
          steps: [],
        });
      case "GET /plex/status":
        return json({
          webhooks: state.config.plex.disableWebhooks
            ? "disabled"
            : state.config.plex.claimed
              ? "ready"
              : "unclaimed",
        });
      case "POST /plex/pin":
        return json({ id: "pin1", code: "WXYZ", authUrl: "https://app.plex.tv/auth#?code=WXYZ" });
      case "POST /plex/claim":
        state.config.plex.claimed = true;
        if (!state.config.plex.token) state.config.plex.token = "••••";
        if (!state.config.plex.ownerUsername) state.config.plex.ownerUsername = "Morgan";
        return json({ ok: true });
      case "POST /plex/remote/check": {
        plexCheck ??= new Promise<NonNullable<typeof plexWAN>>((resolve) => {
          setTimeout(() => {
            plexWAN = {
              state: "reachable",
              reason: opts.clusterFollower ? "outside_client" : "plex_tv",
              address:
                opts.envPublicUrl ?? `http://203.0.113.7:${opts.clusterFollower ? 32401 : 32400}`,
              checkedAt: new Date().toISOString(),
              complete: true,
            };
            resolve(plexWAN);
          }, 700);
        }).finally(() => {
          plexCheck = undefined;
        });
        return json(await plexCheck);
      }
      case "POST /plex/friends/sync":
        return json({ ok: true });
      case "POST /auth/pin":
        return json({ handle: "h1", code: "ABCD", authUrl: "https://app.plex.tv/auth#?code=ABCD" });
      case "POST /auth/session":
        return json({ done: true, token: "ether-admin-mock", expiresAt: 0 });
      case "DELETE /auth/session":
        return json({ ok: true });
      case "GET /viewers/sign-in-providers":
        return json({
          plugins: [{ id: "ether.ldap", name: "LDAP and Active Directory" }],
          viewers: [
            { id: 2, name: "Sam Rivera" },
            { id: 3, name: "The Kids" },
          ],
          roles: [{ id: 1, name: "Administrator" }],
          providers: state.signInProviders,
          locked: false,
        });
      case "PUT /viewers/sign-in-providers":
        state.signInProviders = body;
        return json({ ok: true });
      case "GET /auth/lockouts":
        return json({ lockouts: state.lockouts });
      case "DELETE /auth/lockouts": {
        const cleared = state.lockouts.length;
        state.lockouts = [];
        return json({ ok: true, cleared });
      }
      case "GET /llm/health": {
        const configured =
          state.config.llm.enabled && Boolean(state.config.llm.model || state.config.llm.builtIn);
        const scenario = configured ? opts.llmHealth : undefined;
        return json({
          configured,
          lastSuccessAt: scenario ? "2026-12-06T18:20:00Z" : undefined,
          lastError: scenario === "failing" ? "unavailable" : undefined,
          consecutiveFailures: scenario === "failing" ? 3 : 0,
        });
      }
      case "GET /llm/providers":
        return json({ providers: MOCK_LLM_PROVIDERS });
      case "POST /llm/models": {
        const req = body as { provider?: string; apiKey?: string };
        const p = MOCK_LLM_PROVIDERS.find((x) => x.id === (req.provider || "custom"));
        if (p?.needsKey && req.apiKey === "bad")
          return json({ models: [], error: "401: invalid key" });
        return json({
          models: MOCK_LLM_MODELS[p?.id ?? ""] ?? [{ id: "llama3" }, { id: "qwen3:8b" }],
        });
      }
      case "GET /system/load":
        return json(mockSystemLoad(Date.now()));
      case "GET /outbound/connection": {
        const outbound = state.config.outbound;
        const host = q.get("host") ?? "";
        const route = q.get("route") ?? "";
        const rule =
          outbound?.rules?.find((r) => r.host === host) ??
          outbound?.rules
            ?.filter(
              (r) => r.host.startsWith(".") && (host === r.host.slice(1) || host.endsWith(r.host)),
            )
            .sort((a, b) => b.host.length - a.host.length)[0];
        const cap = ["plugins", "remotePlugin", "remoteStremio"].includes(route)
          ? "stremio"
          : route;
        const selected =
          rule?.proxy ??
          (outbound?.enabled && outbound[cap as keyof typeof outbound] ? outbound.url : "");
        return json({
          proxy: selected === "direct" ? "" : selected.replace(/(:\/\/)[^/]*@/, "$1"),
          rule: rule?.host ?? "",
          locked: state.boot.environmentLocks?.[`outbound.rules.${rule?.host ?? host}`] ?? "",
          unavailable: false,
        });
      }
      case "PUT /outbound/rules": {
        const edit = body as import("../lib/types").ProxyRuleEdit;
        const outbound = (state.config.outbound ??= {
          enabled: false,
          url: "",
          indexers: true,
          stremio: true,
          liveTV: true,
          debrid: true,
          usenet: true,
          metadata: false,
        });
        const current = outbound.rules ?? [];
        const host = edit.host.trim().toLowerCase().replace(/\.$/, "");
        const valid = (field: string, message: string) =>
          json(
            {
              error: {
                code: "validation",
                message: "configuration is invalid",
                fields: [{ field, message }],
              },
            },
            400,
          );
        if (
          !/^\.?[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*$/.test(
            host,
          ) &&
          !(/^[0-9a-f:]+$/.test(host) && host.includes(":"))
        ) {
          return valid("host", "enter a hostname or a domain starting with a dot");
        }
        for (const pattern of [host, edit.previousHost]) {
          const path = `outbound.rules.${pattern}`;
          if (state.boot.locked?.includes(path)) return valid(path, "set by environment");
        }
        if (!edit.remove && edit.previousHost !== host && current.some((r) => r.host === host)) {
          return valid("host", "a rule already exists for this host");
        }
        const proxy =
          (edit.fromRule
            ? current.find((r) => r.host === edit.fromRule)?.proxy
            : edit.fromRoute
              ? outbound.url
              : edit.proxy
          )?.trim() ?? "";
        if (!edit.remove && proxy !== "direct") {
          try {
            const url = new URL(proxy);
            if (
              !["http:", "https:", "socks5:"].includes(url.protocol) ||
              !/^.*:\d+\/?$/.test(proxy) ||
              !url.hostname ||
              (url.pathname && url.pathname !== "/") ||
              url.search ||
              url.hash
            )
              throw new Error();
          } catch {
            return valid(
              "proxy",
              "enter direct or an http://, https://, or socks5:// proxy with a host and port",
            );
          }
        }
        outbound.rules = current.filter(
          (rule) => rule.host !== host && rule.host !== edit.previousHost,
        );
        if (!edit.remove)
          outbound.rules.push({ host, proxy: proxy.replace(/(:\/\/[^/@:]*:)[^/@]*@/, "$1%00@") });
        return json({ config: state.config });
      }
      case "POST /outbound/check": {
        const posted = body as {
          enabled?: boolean;
          url?: string;
          indexers?: boolean;
          stremio?: boolean;
          liveTV?: boolean;
          debrid?: boolean;
          usenet?: boolean;
          plextv?: boolean;
        };
        if (posted?.enabled && posted.url === "http://down") {
          return json({
            sourceError: "proxy did not answer",
            publishedIp: "203.0.113.7",
            remoteAccess: true,
            proxyEnabled: true,
          });
        }
        if (posted?.enabled) {
          const sourcesRouted = [
            posted.indexers,
            posted.stremio,
            posted.liveTV,
            posted.debrid,
            posted.usenet,
          ].some((v) => v !== false);
          return json({
            sourceIp: sourcesRouted ? "198.51.100.20" : "203.0.113.7",
            ...(posted.plextv ? { plexTvIp: "198.51.100.20" } : {}),
            publishedIp: "203.0.113.7",
            remoteAccess: true,
            proxyEnabled: true,
          });
        }
        return json({
          sourceIp: "203.0.113.7",
          publishedIp: "203.0.113.7",
          remoteAccess: true,
          proxyEnabled: false,
        });
      }
      case "POST /indexer/preview": {
        type MockKV = { name: string; value?: string; remove?: boolean };
        type MockRule = {
          id?: string;
          target: string;
          indexerId?: string;
          host?: string;
          scope?: string;
          mediaType?: string;
          profile?: string;
          headers?: MockKV[] | null;
          params?: MockKV[] | null;
        };
        const req = (body ?? {}) as {
          rule?: MockRule;
          rules?: MockRule[];
          indexer?: { id?: string; url?: string; protocol?: string };
          url?: string;
        };
        const arrAccept = "application/rss+xml, text/rss+xml, application/xml, text/xml";
        const profiles: Record<string, { name: string; value: string }[]> = {
          ether: [{ name: "User-Agent", value: DEFAULT_USER_AGENT }],
          sonarr: [
            { name: "User-Agent", value: "Sonarr/4.0.20.3014 (alpine 3.24.4)" },
            { name: "Accept", value: arrAccept },
            { name: "Accept-Encoding", value: "gzip" },
          ],
          radarr: [
            { name: "User-Agent", value: "Radarr/7.0.3.10918 (alpine 3.24.4)" },
            { name: "Accept", value: arrAccept },
            { name: "Accept-Encoding", value: "gzip" },
          ],
          prowlarr: [
            { name: "User-Agent", value: "Prowlarr/2.7.0.5723 (alpine 3.24.4)" },
            { name: "Accept", value: arrAccept },
            { name: "Accept-Encoding", value: "gzip" },
          ],
          nzbhydra2: [
            { name: "User-Agent", value: "NZBHydra2 9.3.1" },
            { name: "Accept", value: "application/xml" },
            { name: "Accept-Encoding", value: "gzip" },
          ],
          sabnzbd: [
            { name: "User-Agent", value: "SABnzbd/5.1.3" },
            { name: "Accept-Encoding", value: "gzip" },
            { name: "Connection", value: "close" },
          ],
          nzbget: [
            { name: "User-Agent", value: "nzbget/26.3" },
            { name: "Accept", value: "*/*" },
            { name: "Accept-Encoding", value: "gzip" },
            { name: "Connection", value: "close" },
          ],
          browser: [
            {
              name: "User-Agent",
              value:
                "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36",
            },
            {
              name: "Accept",
              value:
                "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8",
            },
            { name: "Accept-Encoding", value: "gzip, deflate" },
          ],
          custom: [{ name: "User-Agent", value: DEFAULT_USER_AGENT }],
        };
        const sensitiveHeader = (name: string) => {
          const n = name.toLowerCase();
          return (
            n === "authorization" ||
            n === "proxy-authorization" ||
            n === "cookie" ||
            n === "x-api-key" ||
            n.includes("token") ||
            n.includes("secret") ||
            n.includes("auth") ||
            n.includes("key")
          );
        };
        const sensitiveParam = (name: string) => {
          const n = name.toLowerCase();
          return (
            n === "apikey" ||
            n === "api_key" ||
            n === "key" ||
            n === "token" ||
            n === "passkey" ||
            n === "password" ||
            n === "secret" ||
            n === "auth" ||
            n.includes("token") ||
            n.includes("secret") ||
            n.includes("key")
          );
        };
        const applyHeaders = (profileId: string, overrides?: MockKV[] | null) => {
          const base = (profiles[profileId] ?? profiles.ether!).map((h) => ({ ...h }));
          for (const ov of overrides ?? []) {
            const name = ov.name.trim();
            if (!name) continue;
            const idx = base.findIndex((h) => h.name.toLowerCase() === name.toLowerCase());
            if (ov.remove) {
              if (idx >= 0) base.splice(idx, 1);
              continue;
            }
            const val = sensitiveHeader(name) && ov.value ? "••••" : (ov.value ?? "");
            if (idx >= 0) base[idx] = { name: base[idx]!.name, value: val };
            else base.push({ name, value: val });
          }
          return base;
        };
        const applyParams = (base: [string, string][], overrides?: MockKV[] | null) => {
          const map = new Map<string, string>(base);
          for (const ov of overrides ?? []) {
            const name = ov.name.trim();
            if (!name) continue;
            if (ov.remove) {
              if (name !== "apikey" && name !== "t") map.delete(name);
              continue;
            }
            map.set(name, sensitiveParam(name) ? "••••" : (ov.value ?? ""));
          }
          const keys = [...map.keys()].sort();
          return keys
            .map((k) => {
              const v = map.get(k) ?? "";
              return `${encodeURIComponent(k)}=${v === "••••" ? "••••" : encodeURIComponent(v)}`;
            })
            .join("&");
        };
        const matchHost = (pattern: string, host: string) => {
          const p = pattern.trim().toLowerCase();
          const h = host.trim().toLowerCase().replace(/:\d+$/, "");
          if (!p || !h) return false;
          if (p.startsWith("*.")) {
            const suf = p.slice(1);
            return h.length > suf.length && h.endsWith(suf);
          }
          return h === p;
        };
        const activeRules: MockRule[] =
          req.rules ?? (state.config.clientIdentity?.rules as MockRule[] | null | undefined) ?? [];
        const resolve = (
          rules: MockRule[],
          kind: "search" | "nzb_download" | "torrent_download",
          indexerId: string,
          host: string,
          mediaType = "",
        ): { profile: string; ruleId: string; headers: MockKV[]; params: MockKV[] } => {
          let bestSpec = 0;
          let best: MockRule | null = null;
          const isDownload = kind !== "search";
          const reqMedia = mediaType.trim().toLowerCase();
          for (const r of rules) {
            const ruleMedia = (r.mediaType ?? "").trim().toLowerCase();
            if (ruleMedia && ruleMedia !== reqMedia) continue;
            let targetRank = 0;
            if (r.target === "indexer") {
              if (r.indexerId !== indexerId) continue;
              if (r.scope === "search" && isDownload) continue;
              if (r.scope === "download" && !isDownload) continue;
              targetRank = 4;
            } else if (r.target === "host") {
              if (!matchHost(r.host ?? "", host)) continue;
              if (r.scope === "search" && isDownload) continue;
              if (r.scope === "download" && !isDownload) continue;
              targetRank = (r.host ?? "").trim().startsWith("*.") ? 2 : 3;
            } else if (r.target === "nzb_downloads") {
              if (kind !== "nzb_download") continue;
              targetRank = 1;
            } else if (r.target === "torrent_downloads") {
              if (kind !== "torrent_download") continue;
              targetRank = 1;
            } else if (r.target === "all_searches") {
              if (kind !== "search") continue;
              targetRank = 1;
            }
            if (targetRank === 0) continue;
            const spec = targetRank * 2 + (ruleMedia ? 1 : 0);
            if (spec > bestSpec) {
              bestSpec = spec;
              best = r;
            }
          }
          if (!best) return { profile: "ether", ruleId: "", headers: [], params: [] };
          return {
            profile: best.profile || "ether",
            ruleId: best.id || "",
            headers: best.headers ?? [],
            params: best.params ?? [],
          };
        };

        const indexers = state.config.indexers ?? [];
        const rule = req.rule;
        const previewMedia = (rule?.mediaType ?? "").trim().toLowerCase();
        let sampleHost = "indexer.example.com";
        let sampleIndexerId = "";
        let downloadKind: "nzb" | "torrent" = "nzb";
        const isShadowed = (id: string) =>
          activeRules.some((r) => {
            if (r.target !== "indexer" || r.indexerId !== id) return false;
            const rm = (r.mediaType ?? "").trim().toLowerCase();
            return !rm || rm === previewMedia;
          });
        const pickUnshadowed = (wantTorrent: boolean) =>
          indexers.find(
            (x) =>
              (!x.kind || x.kind === "newznab") &&
              (x.protocol === "torrent") === wantTorrent &&
              x.url &&
              !isShadowed(x.id),
          );
        if (rule) {
          if (rule.target === "indexer" && rule.indexerId) {
            sampleIndexerId = rule.indexerId;
            const ix = indexers.find((x) => x.id === rule.indexerId);
            if (ix?.url) {
              try {
                sampleHost = new URL(ix.url).host || sampleHost;
              } catch {
                /* keep default */
              }
            }
            if (ix?.protocol === "torrent") downloadKind = "torrent";
          } else if (rule.target === "host" && rule.host?.trim()) {
            const h = rule.host.trim();
            sampleHost = h.startsWith("*.") ? `api.${h.slice(2)}` : h;
          } else if (rule.target === "torrent_downloads") {
            downloadKind = "torrent";
            const ix = pickUnshadowed(true);
            if (ix) {
              sampleIndexerId = ix.id;
              try {
                sampleHost = new URL(ix.url).host || "tracker.example.org";
              } catch {
                sampleHost = "tracker.example.org";
              }
            } else {
              sampleHost = "tracker.example.org";
            }
          } else if (rule.target === "nzb_downloads" || rule.target === "all_searches") {
            const ix = pickUnshadowed(false);
            if (ix) {
              sampleIndexerId = ix.id;
              try {
                sampleHost = new URL(ix.url).host || sampleHost;
              } catch {
                /* keep default */
              }
            }
          }
        } else {
          const ix = req.indexer ?? (req.url ? { url: req.url } : undefined);
          if (ix?.id) sampleIndexerId = ix.id;
          if (ix?.url) {
            try {
              sampleHost = new URL(ix.url).host || sampleHost;
            } catch {
              /* keep default */
            }
          }
          if (ix?.protocol === "torrent") downloadKind = "torrent";
        }
        const evalRules = rule ? (req.rules ? req.rules : [rule]) : activeRules;
        let searchId = resolve(evalRules, "search", sampleIndexerId, sampleHost, previewMedia);
        const dlKind = downloadKind === "torrent" ? "torrent_download" : "nzb_download";
        let dlId = resolve(evalRules, dlKind, sampleIndexerId, sampleHost, previewMedia);
        if (rule) {
          const direct = {
            profile: rule.profile || "ether",
            ruleId: rule.id || "",
            headers: rule.headers ?? [],
            params: rule.params ?? [],
          };
          if (rule.target === "all_searches") {
            searchId = direct;
          } else if (rule.target === "nzb_downloads" || rule.target === "torrent_downloads") {
            dlId = direct;
          } else if (rule.target === "indexer" || rule.target === "host") {
            if (rule.scope !== "download") searchId = direct;
            if (rule.scope !== "search") dlId = direct;
          }
        }
        const sampleSearchBase: [string, string][] =
          previewMedia === "movie"
            ? [
                ["apikey", "••••"],
                ["cat", "2000"],
                ["extended", "1"],
                ["imdbid", "0133093"],
                ["limit", "100"],
                ["t", "movie"],
              ]
            : previewMedia === "music"
              ? [
                  ["apikey", "••••"],
                  ["cat", "3000"],
                  ["extended", "1"],
                  ["limit", "100"],
                  ["q", "Example Album"],
                  ["t", "search"],
                ]
              : previewMedia === "books"
                ? [
                    ["apikey", "••••"],
                    ["cat", "7000"],
                    ["extended", "1"],
                    ["limit", "100"],
                    ["q", "Example Book"],
                    ["t", "search"],
                  ]
                : [
                    ["apikey", "••••"],
                    ["cat", "5000"],
                    ["ep", "1"],
                    ["extended", "1"],
                    ["limit", "100"],
                    ["q", "Example Show"],
                    ["season", "1"],
                    ["t", "tvsearch"],
                  ];
        const searchQuery = applyParams(sampleSearchBase, searchId.params);
        const downloadPath =
          downloadKind === "torrent"
            ? `/download/example.torrent${
                dlId.params.length ? `?${applyParams([], dlId.params)}` : ""
              }`
            : `/api?${applyParams(
                [
                  ["apikey", "••••"],
                  ["id", "example-guid"],
                  ["t", "get"],
                ],
                dlId.params,
              )}`;
        const primary =
          rule &&
          (rule.target === "nzb_downloads" ||
            rule.target === "torrent_downloads" ||
            rule.scope === "download")
            ? dlId
            : searchId;
        return json({
          profile: primary.profile,
          matchedRuleId: primary.ruleId || undefined,
          downloadKind,
          search: {
            requestLine: `GET /api?${searchQuery} HTTP/1.1\nHost: ${sampleHost}`,
            headers: applyHeaders(searchId.profile, searchId.headers),
            profile: searchId.profile,
            matchedRuleId: searchId.ruleId || undefined,
          },
          download: {
            requestLine: `GET ${downloadPath} HTTP/1.1\nHost: ${sampleHost}`,
            headers: applyHeaders(dlId.profile, dlId.headers),
            profile: dlId.profile,
            matchedRuleId: dlId.ruleId || undefined,
          },
          profiles: Object.entries(profiles).map(([id, hs]) => ({
            id,
            userAgent: hs[0]?.value ?? DEFAULT_USER_AGENT,
          })),
        });
      }
      case "POST /test/indexer-identity": {
        const payload = (body ?? {}) as {
          indexerId?: string;
          rules?: Array<{
            id?: string;
            target: string;
            indexerId?: string;
            host?: string;
            scope?: string;
            mediaType?: string;
            profile?: string;
            headers?: Array<{ name: string; value?: string; remove?: boolean }> | null;
          }>;
        };
        const ix = (state.config.indexers ?? []).find((x) => x.id === payload.indexerId);
        if (!ix) return err(404, "not_found", "indexer not found");
        const rules = payload.rules ?? state.config.clientIdentity?.rules ?? [];
        let host = "";
        try {
          host = new URL(ix.url).hostname.toLowerCase();
        } catch {
          host = "";
        }
        let bestSpec = 0;
        let matched: (typeof rules)[number] | null = null;
        for (const r of rules) {
          if ((r.mediaType ?? "").trim()) continue;
          let spec = 0;
          if (r.target === "indexer" && r.indexerId === ix.id && r.scope !== "download") spec = 4;
          else if (r.target === "host" && r.scope !== "download") {
            const p = (r.host ?? "").trim().toLowerCase();
            if (p.startsWith("*.")) {
              const suf = p.slice(1);
              if (host.length > suf.length && host.endsWith(suf)) spec = 2;
            } else if (p && host === p) spec = 3;
          } else if (r.target === "all_searches") spec = 1;
          if (spec > bestSpec) {
            bestSpec = spec;
            matched = r;
          }
        }
        const profile = matched?.profile || "ether";
        const routeName = ix.id.startsWith("prowlarr-") ? "prowlarr" : "direct";
        return json({
          ok: true,
          durationMs: 48 + (hash(ix.id) % 120),
          profile,
          ruleId: matched?.id || undefined,
          requestType: "caps",
          route: routeName,
          userAgent:
            matched?.headers?.find((h) => h.name.toLowerCase() === "user-agent" && !h.remove)
              ?.value || DEFAULT_USER_AGENT,
        });
      }
      case "POST /test/tvdb":
      case "POST /test/fanart":
      case "POST /test/tmdb": {
        const key = (body as { key?: string } | null)?.key?.trim();
        const source = route.endsWith("/tmdb")
          ? "tmdb"
          : route.endsWith("/fanart")
            ? "fanart"
            : "tvdb";
        const configured = metadataSources().some(
          (entry) => entry.id === source && entry.configured,
        );
        return json({ ok: Boolean(key && key !== "••••") || configured, durationMs: 73 });
      }
      case "POST /test/indexer": {
        const ix = (body ?? {}) as Partial<Indexer>;
        const durationMs = 40 + (hash(ix.id || route) % 200);
        if (ix.kind === "stremio" || ix.kind === "cardigann") {
          return json({ ok: true, durationMs });
        }
        const rules = state.config.clientIdentity?.rules ?? [];
        let host = "";
        try {
          host = new URL(ix.url ?? "").hostname.toLowerCase();
        } catch {
          host = "";
        }
        let bestSpec = 0;
        let matched: (typeof rules)[number] | null = null;
        for (const r of rules) {
          if ((r.mediaType ?? "").trim()) continue;
          let spec = 0;
          if (r.target === "indexer" && r.indexerId === ix.id && r.scope !== "download") spec = 4;
          else if (r.target === "host" && r.scope !== "download") {
            const p = (r.host ?? "").trim().toLowerCase();
            if (p.startsWith("*.")) {
              const suf = p.slice(1);
              if (host.length > suf.length && host.endsWith(suf)) spec = 2;
            } else if (p && host === p) spec = 3;
          } else if (r.target === "all_searches") spec = 1;
          if (spec > bestSpec) {
            bestSpec = spec;
            matched = r;
          }
        }
        const usage = indexerUsage(state.config.indexers).indexers.find((row) => row.id === ix.id);
        const cap = ix.unlimitedDailyLimit ? 0 : (ix.dailyLimit ?? 0);
        const note =
          usage && cap > 0 && usage.today.hits + usage.today.grabs >= cap
            ? { dailyCapResetAt: usage.resetAt }
            : undefined;
        return json({
          ok: true,
          durationMs,
          profile: matched?.profile || "ether",
          ruleId: matched?.id || undefined,
          requestType: "test",
          route: (ix.id ?? "").startsWith("prowlarr-") ? "prowlarr" : "direct",
          note,
        });
      }
      case "POST /test/usenet":
      case "POST /test/debrid":
      case "POST /test/introdb":
      case "POST /test/llm":
      case "POST /test/trakt":
      case "POST /test/opensubtitles":
      case "POST /test/subdl":
      case "POST /test/subsource":
      case "POST /test/napisy24":
      case "POST /test/napiprojekt":
        return json({ ok: true, durationMs: 40 + (hash(route) % 200) });
      case "GET /playback/policy": {
        const activeOverrides =
          (
            (state.config as unknown as Record<string, unknown>).clients as
              { overrides?: Array<Record<string, unknown>> } | undefined
          )?.overrides ??
          opts.capabilityOverrides ??
          [];
        return json({
          overrides: activeOverrides,
          apps: [
            {
              protocol: "plex",
              name: "Plezy",
              devices: ["Home theater PC", "Apple TV", "iOS", "Android TV", "Android"],
              maxHeight: 2160,
              videoCodecs: ["h264", "hevc", "vp9", "av1", "mpeg2video", "vc1", "mpeg4"],
              audioCodecs: [
                "aac",
                "ac3",
                "eac3",
                "truehd",
                "dts",
                "dtshd",
                "mp3",
                "flac",
                "opus",
                "vorbis",
                "pcm",
              ],
              containers: ["mp4", "mkv", "mov", "avi", "mpegts", "webm"],
              subtitles: ["srt", "subrip", "webvtt", "vtt", "ass", "ssa", "pgs", "vobsub"],
              dolbyVisionProfiles: [5, 7, 8],
              hdr10: true,
              dolbyVision: false,
              directPlay: "builtin",
              note: "",
              certification: "builtin",
            },
            {
              protocol: "plex",
              name: "Plex for Apple TV",
              devices: ["Apple TV"],
              maxHeight: 2160,
              videoCodecs: ["h264", "hevc"],
              audioCodecs: ["aac", "ac3", "eac3", "mp3", "flac", "alac", "opus"],
              containers: ["mp4", "mov", "mkv", "mpegts"],
              subtitles: ["srt", "ass", "vtt"],
              dolbyVisionProfiles: [5, 8],
              hdr10: true,
              dolbyVision: true,
              directPlay: "reported",
              note: "",
              certification: "builtin",
            },
            {
              protocol: "plex",
              name: "Plex for iOS",
              devices: ["iOS"],
              maxHeight: 2160,
              videoCodecs: ["h264", "hevc"],
              audioCodecs: ["aac", "ac3", "eac3", "mp3", "flac", "alac", "opus"],
              containers: ["mp4", "mov", "mkv", "mpegts"],
              subtitles: ["srt", "ass", "vtt"],
              dolbyVisionProfiles: [5, 8],
              hdr10: true,
              dolbyVision: true,
              directPlay: "reported",
              note: "",
              certification: "builtin",
            },
            {
              protocol: "plex",
              name: "Plex for Android phones",
              product: "Plex for Android (Mobile)",
              devices: ["Android"],
              maxHeight: 1080,
              videoCodecs: ["h264", "hevc", "vp9"],
              audioCodecs: ["aac", "ac3", "eac3", "mp3", "flac", "opus", "vorbis"],
              containers: ["mp4", "mkv", "mpegts", "webm"],
              subtitles: ["srt", "ass", "vtt"],
              directPlay: "reported",
              note: "",
              certification: "builtin",
            },
            {
              protocol: "plex",
              name: "Plex for Meta Quest",
              devices: ["Meta Quest"],
              maxHeight: 2160,
              videoCodecs: ["h264", "hevc"],
              audioCodecs: ["aac"],
              containers: ["mp4", "mkv"],
              subtitles: ["srt", "ass", "vtt"],
              directPlay: "reported",
              note: "",
              certification: "builtin",
            },
            {
              protocol: "plex",
              name: "Plex for Android TV",
              product: "Plex for Android (TV)",
              devices: ["Android TV", "Google TV", "NVIDIA Shield"],
              maxHeight: 2160,
              videoCodecs: ["h264", "hevc", "vp9", "av1"],
              audioCodecs: ["aac", "ac3", "eac3", "mp3", "flac", "opus", "vorbis"],
              containers: ["mp4", "mkv", "mpegts", "webm"],
              subtitles: ["srt", "ass", "vtt"],
              hdr10: true,
              directPlay: "reported",
              note: "",
              certification: "builtin",
            },
            {
              protocol: "plex",
              name: "Plex HTPC",
              devices: ["Home theater PC"],
              maxHeight: 2160,
              videoCodecs: ["h264", "hevc", "vp9", "av1", "mpeg2video", "vc1", "mpeg4"],
              audioCodecs: ["aac", "ac3", "eac3", "truehd", "dts", "dtshd", "mp3", "flac", "opus"],
              containers: ["mp4", "mkv", "mov", "avi", "mpegts", "webm"],
              subtitles: ["srt", "ass", "pgs", "vobsub"],
              dolbyVisionProfiles: [5, 7, 8],
              hdr10: true,
              directPlay: "reported",
              note: "",
              certification: "builtin",
            },
            {
              protocol: "plex",
              name: "Plex for Roku",
              devices: ["Roku"],
              maxHeight: 2160,
              videoCodecs: ["h264", "hevc"],
              audioCodecs: ["aac", "ac3", "eac3", "mp3", "flac"],
              containers: ["mp4", "mkv", "mpegts"],
              subtitles: ["srt", "vtt"],
              hdr10: true,
              directPlay: "reported",
              note: "",
              certification: "builtin",
            },
            {
              protocol: "plex",
              name: "Plex Web",
              devices: ["Browser"],
              maxHeight: 2160,
              videoCodecs: ["h264"],
              subtitles: ["srt", "vtt", "ass"],
              directPlay: "browser",
              note: "",
              certification: "builtin",
            },
            {
              protocol: "jellyfin",
              name: "Swiftfin",
              devices: ["Apple TV", "iOS"],
              maxHeight: 2160,
              videoCodecs: ["h264", "hevc"],
              audioCodecs: ["aac", "ac3", "eac3", "mp3", "flac", "alac", "opus"],
              containers: ["mp4", "mov", "mkv", "mpegts"],
              subtitles: ["srt", "ass", "vtt"],
              dolbyVisionProfiles: [5, 8],
              hdr10: true,
              dolbyVision: true,
              directPlay: "reported",
              note: "",
              certification: "pending",
            },
            {
              protocol: "jellyfin",
              name: "Infuse",
              devices: ["Apple TV", "iOS"],
              maxHeight: 2160,
              videoCodecs: ["h264", "hevc", "vp9", "mpeg2video", "vc1", "mpeg4"],
              subtitles: ["srt", "ass", "pgs", "vobsub"],
              dolbyVisionProfiles: [5, 7, 8],
              hdr10: true,
              directPlay: "reported",
              note: "capture",
              certification: "pending",
            },
            {
              protocol: "jellyfin",
              name: "Streamyfin",
              devices: ["Android"],
              videoCodecs: ["h264", "hevc", "vp8", "vp9", "av1"],
              subtitles: ["srt", "vtt", "ttml"],
              directPlay: "listed",
              note: "no-dv5",
              certification: "pending",
            },
            {
              protocol: "jellyfin",
              name: "Findroid",
              devices: ["Android"],
              videoCodecs: [],
              subtitles: ["srt", "ass"],
              directPlay: "findroid",
              note: "",
              certification: "pending",
            },
            {
              protocol: "jellyfin",
              name: "Jellyfin TV",
              devices: ["Android TV"],
              videoCodecs: [],
              subtitles: ["srt"],
              directPlay: "reported",
              note: "",
              certification: "pending",
            },
            {
              protocol: "vela",
              name: "Vela",
              devices: ["Browser"],
              videoCodecs: null,
              subtitles: null,
              directPlay: "reported",
              note: "",
              certification: "builtin",
            },
            {
              protocol: "webdav",
              name: "Kodi",
              devices: ["Kodi", "Home theater PC", "Android TV"],
              maxHeight: 2160,
              videoCodecs: ["h264", "hevc", "vp9", "av1", "mpeg2video", "vc1", "mpeg4"],
              subtitles: ["srt", "ass", "pgs", "vobsub"],
              dolbyVisionProfiles: [5, 7, 8],
              hdr10: true,
              directPlay: "player",
              note: "",
              certification: "builtin",
            },
            {
              protocol: "webdav",
              name: "VLC",
              devices: ["Home theater PC", "Mac", "Apple TV", "iOS", "Android"],
              maxHeight: 2160,
              videoCodecs: ["h264", "hevc", "vp9", "av1", "mpeg2video", "vc1", "mpeg4"],
              subtitles: ["srt", "ass", "pgs", "vobsub"],
              dolbyVisionProfiles: [5, 7, 8],
              hdr10: true,
              directPlay: "player",
              note: "",
              certification: "builtin",
            },
            {
              protocol: "stremio",
              name: "Stremio TV",
              devices: ["Android TV"],
              maxHeight: 2160,
              videoCodecs: ["h264", "hevc", "vp9", "av1"],
              subtitles: ["srt", "ass", "pgs"],
              dolbyVisionProfiles: [8],
              hdr10: true,
              directPlay: "stream",
              note: "",
              certification: "builtin",
            },
          ],
          devices: [
            {
              name: "Apple TV",
              id: "apple-tv",
              dolbyVisionProfiles: [5, 8],
              subtitleCodecs: ["srt"],
              videoCodecs: ["h264", "hevc"],
              maxHeight: 2160,
              hdr10: true,
              dolbyVision: true,
              builtinAudioCodecs: ["aac", "ac3", "eac3", "mp3", "flac", "alac", "opus"],
              builtinContainers: ["mp4", "mov", "mkv", "mpegts"],
              builtinMaxHeight: 2160,
              builtinHdr10: true,
              builtinDolbyVision: true,
              notes:
                "Dolby Vision profile 7 uses a compatible HDR base layer; TrueHD requires an audio transcode unless declared supported.",
            },
            {
              name: "NVIDIA Shield",
              id: "shield",
              dolbyVisionProfiles: [5, 8],
              subtitleCodecs: ["srt", "ass", "pgs", "vobsub"],
              videoCodecs: ["h264", "hevc", "vp9"],
              maxHeight: 2160,
              hdr10: true,
              dolbyVision: false,
              builtinAudioCodecs: ["aac", "ac3", "eac3", "mp3", "flac", "opus", "vorbis"],
              builtinContainers: ["mp4", "mkv", "mpegts", "webm"],
              builtinMaxHeight: 2160,
              builtinHdr10: true,
              builtinDolbyVision: false,
              notes: "Text is served separately; image subtitles require explicit client support.",
            },
            {
              name: "Android TV",
              id: "android-tv",
              dolbyVisionProfiles: [],
              subtitleCodecs: ["srt"],
              videoCodecs: ["h264", "hevc", "vp9", "av1"],
              maxHeight: 2160,
              hdr10: true,
              dolbyVision: false,
              builtinMaxHeight: 2160,
              builtinHdr10: true,
              builtinDolbyVision: false,
              notes: "Text is served separately; image subtitles require explicit client support.",
            },
            {
              name: "iOS",
              id: "ios",
              dolbyVisionProfiles: [5, 8],
              subtitleCodecs: ["srt", "ass", "vtt"],
              videoCodecs: ["h264", "hevc"],
              maxHeight: 2160,
              hdr10: true,
              dolbyVision: true,
              builtinMaxHeight: 2160,
              builtinHdr10: true,
              builtinDolbyVision: true,
              notes: "Text is served separately; image subtitles require explicit client support.",
            },
            {
              name: "Home theater PC",
              id: "htpc",
              dolbyVisionProfiles: [5, 7, 8],
              subtitleCodecs: ["srt", "ass", "pgs", "vobsub"],
              videoCodecs: ["h264", "hevc", "vp9", "av1", "mpeg2video", "vc1", "mpeg4"],
              maxHeight: 2160,
              hdr10: true,
              dolbyVision: false,
              builtinMaxHeight: 2160,
              builtinHdr10: true,
              builtinDolbyVision: false,
              notes: "Text is served separately; image subtitles require explicit client support.",
            },
            {
              name: "Roku",
              id: "roku",
              dolbyVisionProfiles: [],
              subtitleCodecs: ["srt", "vtt"],
              videoCodecs: ["h264", "hevc"],
              maxHeight: 2160,
              hdr10: true,
              dolbyVision: false,
              builtinMaxHeight: 2160,
              builtinHdr10: true,
              builtinDolbyVision: false,
              notes: "Text is served separately; image subtitles require explicit client support.",
            },
            {
              name: "LG webOS",
              id: "webos",
              dolbyVisionProfiles: [],
              subtitleCodecs: ["srt"],
              videoCodecs: ["h264", "hevc"],
              maxHeight: 2160,
              hdr10: true,
              dolbyVision: false,
              builtinMaxHeight: 2160,
              builtinHdr10: true,
              builtinDolbyVision: false,
              notes: "Text is served separately; image subtitles require explicit client support.",
            },
            {
              name: "Samsung Tizen",
              id: "tizen",
              dolbyVisionProfiles: [],
              subtitleCodecs: ["srt"],
              videoCodecs: ["h264", "hevc"],
              maxHeight: 2160,
              hdr10: true,
              dolbyVision: false,
              builtinMaxHeight: 2160,
              builtinHdr10: true,
              builtinDolbyVision: false,
              notes: "Text is served separately; image subtitles require explicit client support.",
            },
            {
              name: "Browser",
              id: "browser",
              dolbyVisionProfiles: [],
              subtitleCodecs: ["srt"],
              videoCodecs: ["h264"],
              maxHeight: 2160,
              hdr10: false,
              dolbyVision: false,
              builtinMaxHeight: 2160,
              builtinHdr10: false,
              builtinDolbyVision: false,
              notes: "Browser codec declarations govern playback; text subtitles remain sidecars.",
            },
            {
              name: "DLNA TV or receiver",
              dolbyVisionProfiles: [],
              subtitleCodecs: ["srt", "subrip"],
              notes: "The TV or receiver advertises what it can play.",
            },
          ],
          seenDevices: [
            {
              clientIdentifier: "mock-tv",
              name: "Living room TV",
              platform: "Android",
              device: "Xiaomi TV Box",
              app: "Plex for Android (TV)",
              viewer: "Alex",
              lastSeen: new Date().toISOString(),
            },
            {
              clientIdentifier: "mock-plezy",
              name: "Desk Linux PC",
              platform: "Linux",
              device: "Arch Workstation",
              app: "Plezy",
              viewer: "You",
              lastSeen: new Date(Date.now() - 1200000).toISOString(),
            },
            {
              clientIdentifier: "mock-appletv",
              name: "Bedroom Apple TV",
              platform: "tvOS",
              device: "Apple TV",
              app: "Swiftfin",
              viewer: "You",
              lastSeen: new Date(Date.now() - 2400000).toISOString(),
            },
            {
              clientIdentifier: "mock-phone",
              name: "Alex’s phone",
              platform: "iOS",
              device: "iPhone",
              app: "Plex for iOS",
              viewer: "Alex",
              lastSeen: new Date(Date.now() - 3600000).toISOString(),
            },
          ].map((row) => {
            const index = activeOverrides.findLastIndex(
              (o) =>
                o.device &&
                (row.device.toLowerCase().includes(String(o.device).toLowerCase()) ||
                  row.name.toLowerCase().includes(String(o.device).toLowerCase())) &&
                (!o.platform ||
                  row.platform.toLowerCase().includes(String(o.platform).toLowerCase())) &&
                (!o.product || row.app.toLowerCase().includes(String(o.product).toLowerCase())),
            );
            return { ...row, ...(index >= 0 ? { overrideIndex: index } : {}) };
          }),
          observed: [
            {
              protocol: "plex",
              name: "Plezy",
              lastSeen: new Date(Date.now() - 1200000).toISOString(),
            },
            {
              protocol: "jellyfin",
              name: "Swiftfin",
              lastSeen: new Date(Date.now() - 2400000).toISOString(),
            },
            { protocol: "jellyfin", name: "Jellyfin TV", lastSeen: "2026-10-31T12:00:00Z" },
          ],
        });
      }
      case "GET /playback/disc-menus":
        return json(
          discMenusScenario === "locked"
            ? { enabled: false, locked: true, lockReason: "operator-policy" }
            : { enabled: discMenusEnabled, locked: false },
        );
      case "POST /playback/disc-menus":
        if (discMenusScenario === "locked") return json({ error: "disabled" }, 403);
        discMenusEnabled = (body as { enabled?: boolean } | null)?.enabled === true;
        return json({ enabled: discMenusEnabled, locked: false });
      case "GET /playback/disc-menus/java": {
        if (bdjOverride) return json(bdjOverride);
        const scenario =
          opts.bdjState ?? new URL(window.location.href).searchParams.get("bdj") ?? "off";
        const base = { platform: "darwin-arm64", downloadSize: 43_143_168 };
        if (scenario === "downloading")
          return json({
            ...base,
            state: "downloading",
            enabled: true,
            locked: false,
            downloaded: 18_481_152,
          });
        if (scenario === "installed") {
          bdjFilesInstalled = true;
          return json({
            ...base,
            state: "installed",
            enabled: true,
            locked: false,
            version: "1.3.4-ether.1",
            size: 65_011_712,
            canRemove: true,
          });
        }
        if (scenario === "failed")
          return json({
            ...base,
            state: "failed",
            enabled: true,
            locked: false,
            error: "The download did not match its SHA-256 checksum.",
          });
        if (scenario === "host")
          return json({
            ...base,
            state: "installed",
            enabled: false,
            locked: false,
            hostProvided: true,
            size: 65_011_712,
          });
        if (scenario === "unavailable")
          return json({
            ...base,
            state: "unavailable",
            enabled: false,
            locked: true,
            lockReason: "platform",
          });
        return json({ ...base, state: "off", enabled: false, locked: false });
      }
      case "POST /playback/disc-menus/java": {
        const enabled = (body as { enabled?: boolean } | null)?.enabled === true;
        const scenario =
          opts.bdjState ?? new URL(window.location.href).searchParams.get("bdj") ?? "off";
        bdjOverride =
          scenario === "host"
            ? {
                state: "installed",
                enabled,
                locked: false,
                hostProvided: true,
                platform: "darwin-arm64",
                size: 65_011_712,
              }
            : enabled
              ? {
                  state: "downloading",
                  enabled: true,
                  locked: false,
                  platform: "darwin-arm64",
                  downloaded: 0,
                  downloadSize: 43_143_168,
                }
              : bdjFilesInstalled
                ? {
                    state: "installed",
                    enabled: false,
                    locked: false,
                    platform: "darwin-arm64",
                    version: "1.3.4-ether.1",
                    size: 65_011_712,
                    canRemove: true,
                  }
                : {
                    state: "off",
                    enabled: false,
                    locked: false,
                    platform: "darwin-arm64",
                    downloadSize: 43_143_168,
                  };
        return json(bdjOverride);
      }
      case "POST /playback/disc-menus/java/retry":
        bdjOverride = {
          state: "downloading",
          enabled: true,
          locked: false,
          platform: "darwin-arm64",
          downloaded: 0,
          downloadSize: 43_143_168,
        };
        return json(bdjOverride);
      case "DELETE /playback/disc-menus/java":
        bdjFilesInstalled = false;
        bdjOverride = {
          state: "off",
          enabled: false,
          locked: false,
          platform: "darwin-arm64",
          downloadSize: 43_143_168,
        };
        return json(bdjOverride);
      case "GET /playback/prowlarr":
        return json({
          config: (state.config as Record<string, unknown>).prowlarr ?? {},
          status: "",
        });
      case "POST /playback/prowlarr/tags":
        return json({
          tags: [
            { id: 1, label: "ether" },
            { id: 2, label: "anime" },
          ],
        });
      case "POST /playback/prowlarr": {
        const req = body as {
          config?: {
            url?: string;
            apiKey?: string;
            disabled?: boolean;
            tags?: number[];
            dailyLimit?: number;
            unlimitedDailyLimit?: boolean;
            dailyGrabs?: number;
            priority?: number;
          };
          import?: boolean;
        };
        const unlimited = Boolean(req.config?.unlimitedDailyLimit);
        const dailyLimit = unlimited ? 0 : (req.config?.dailyLimit ?? 0);
        const dailyGrabs = req.config?.dailyGrabs ?? 0;
        const found = [
          { id: "prowlarr-1", name: "Prowlarr Usenet", protocol: "usenet" as const },
          { id: "prowlarr-2", name: "Prowlarr Torrents", protocol: "torrent" as const },
        ].map((ix, i) => {
          const priority = (state.config.indexers ?? []).length + i;
          return {
            ...ix,
            url: `http://localhost:9696/${i + 1}/`,
            apiKey: "••••",
            dailyLimit,
            ...(unlimited ? { unlimitedDailyLimit: true } : {}),
            dailyGrabs,
            priority,
            enabled: true,
            prowlarrImport: {
              dailyLimit,
              ...(unlimited ? { unlimitedDailyLimit: true } : {}),
              dailyGrabs,
              priority,
              enabled: true,
            },
            movieCategories: null,
            tvCategories: null,
          };
        });
        if (req.import) {
          (state.config as Record<string, unknown>).prowlarr = {
            ...req.config,
            apiKey: req.config?.apiKey ? "••••" : "",
          };
          const byId = new Map(found.map((ix) => [ix.id, ix]));
          const updated = (state.config.indexers ?? []).map((old) =>
            byId.has(old.id) ? byId.get(old.id)! : old,
          );
          const have = new Set(updated.map((ix) => ix.id));
          state.config.indexers = [...updated, ...found.filter((ix) => !have.has(ix.id))];
        }
        return json({ indexers: found, imported: Boolean(req.import), status: "ok" });
      }
      case "GET /subtitle-sync":
        return json([
          {
            id: "abc123",
            language: "pt-br",
            release: "Some.Show.S01E02.720p.WEB-DL-GROUP",
            fetchedAt: new Date(Date.now() - 3 * 3600_000).toISOString(),
            title: "The Episode",
            showTitle: "Some Show",
            season: 1,
            episode: 2,
          },
          {
            id: "orphan99",
            language: "en",
            release: "Other.Movie.2023.720p",
            fetchedAt: new Date(Date.now() - 26 * 3600_000).toISOString(),
            title: "",
          },
        ]);
      case "GET /disk":
        return json({
          path: q.get("path") ?? "",
          probedPath: "/",
          totalBytes: 2e12,
          freeBytes: 1.2e12,
          usedBytes: 0.8e12,
          cacheBudgetBytes: state.config.cache.budgetBytes,
        });
      case "GET /updates":
        return json(updateStatus());
      case "GET /updates/notes": {
        const version = q.get("version");
        if (version === availableVersion)
          return json({ version, markdown: availableNotes, notesUrl });
        if (version && version !== state.boot.version)
          return err(404, "release_not_found", "Release notes not found for this version.");
        return json({ version: state.boot.version, markdown: currentNotes, unseen: notesUnseen });
      }
      case "POST /updates/notes/dismiss":
        notesUnseen = false;
        return new Response(null, { status: 204 });
      case "POST /updates/check":
        lastUpdateCheck = Date.now();
        return json(updateStatus(), 202);
      case "POST /updates/apply":
        updateRequested = true;
        updateForced = Boolean((body as { force?: boolean } | null)?.force);
        return json(updateStatus(), 202);
      case "GET /users":
        return json({
          users: state.users
            .filter((u) => !state.removedViewers.has(u.id))
            .map((u) => {
              const lifecycle = u.lifecycle ?? mockLifecycle(u);
              return { ...u, lifecycle: { ...lifecycle, paused: state.pausedViewers.has(u.id) } };
            }),
        });
      case "GET /database": {
        if (mockMoveStarted && databaseAttempt.state === "running") {
          const elapsed = Date.now() - mockMoveStarted;
          const firstRun = mockMoveFirstRun ? { firstRun: true } : {};
          if (elapsed >= 7000) {
            standalonePostgres = true;
            databaseAttempt = {
              ...firstRun,
              kind: "move",
              state: "complete",
              stage: "restart",
              tables: moveTableTotal,
              total: moveTableTotal,
            };
          } else if (elapsed >= 5500) {
            databaseAttempt = {
              ...firstRun,
              kind: "move",
              state: "running",
              stage: "restart",
              tables: moveTableTotal,
              total: moveTableTotal,
            };
          } else if (elapsed >= moveVerifyStarts) {
            databaseAttempt = {
              ...firstRun,
              kind: "move",
              state: "running",
              stage: "verify",
              tables: moveTableTotal,
              total: moveTableTotal,
            };
          } else if (elapsed >= moveCopyStarts) {
            databaseAttempt = {
              ...firstRun,
              kind: "move",
              state: "running",
              stage: "copy",
              tables: Math.floor(
                ((elapsed - moveCopyStarts) * moveTableTotal) / (moveVerifyStarts - moveCopyStarts),
              ),
              total: moveTableTotal,
            };
          }
        }
        const postgres = standalonePostgres || state.clustered || environmentDatabase;
        return json({
          engine: postgres ? "postgres" : "sqlite",
          sizeBytes: postgres ? 2_900_000_000 : 2_600_000_000,
          health: opts.damagedDatabase ? "degraded" : "ok",
          ...(environmentDatabase
            ? { environmentUrl: "postgres://ether:xxxxx@db.lan:5432/ether?sslmode=verify-full" }
            : {}),
          moveAvailable: !postgres,
          move: databaseAttempt,
        });
      }
      case "POST /database/check": {
        // A host containing "unreachable" previews a failed connection test.
        const url = (body as { databaseUrl?: string } | undefined)?.databaseUrl ?? "";
        if (url.includes("unreachable"))
          return err(
            400,
            "database_move",
            "Ether could not reach PostgreSQL. Check the host, port, and database encryption settings from the machine running Ether.",
          );
        return json({ ok: true });
      }
      case "POST /database/move":
        mockMoveStarted = Date.now();
        mockMoveFirstRun = !state.config.setupComplete;
        databaseAttempt = mockMoveFirstRun
          ? { kind: "move", state: "running", stage: "prepare", firstRun: true }
          : { kind: "move", state: "running", stage: "prepare" };
        return json(databaseAttempt, 202);
      case "POST /database/promote":
        state.clustered = true;
        standalonePostgres = false;
        databaseAttempt = { kind: "promote", state: "complete", stage: "restart" };
        return json(databaseAttempt, 202);
      case "GET /cluster":
        return json(clusterStatus());
      case "GET /cluster/console":
        return json({
          sampledAt: new Date().toISOString(),
          truncated: false,
          assignments: [],
          events: [],
        });
      case "GET /cluster/setup":
        return json({
          available: true,
          state: clusterSetupState,
          canPromote: standalonePostgres,
          message:
            clusterSetupState === "failed"
              ? "Copying data to PostgreSQL took too long. Check for slow storage or another connection blocking writes, then try with a fresh empty database."
              : undefined,
        });
      case "POST /cluster/setup/check": {
        const req = body as { mode: string; token: string; replace: boolean };
        if (req.mode === "join" && state.boot.setupComplete && !req.replace)
          return err(409, "replace_required", "Confirm replacement of this server’s identity.");
        if (req.mode === "join" && !req.token.startsWith("ether-join-v1:"))
          return err(400, "invalid_token", "The join token is not valid.");
        return json({ ok: true });
      }
      case "POST /cluster/setup/apply":
        state.clustered = true;
        clusterSetupState = "complete";
        return json({ state: "restarting" }, 202);
      case "PATCH /cluster/live-tv": {
        liveTVNode = (body as { nodeId: string }).nodeId;
        return json({});
      }
      case "GET /cluster/settings":
        return json(
          state.clustered
            ? {
                clustered: true,
                keyFingerprint: "3f9c2a71d04be6a8",
                sharedVersion: 42,
                // Match the active-only owner token list; retain historical fixtures
                // in state so UI filtering can also be exercised independently.
                joinTokens: state.joinTokens.filter(
                  (token) => !token.usedAt && Date.parse(token.expiresAt) > Date.now(),
                ),
              }
            : { clustered: false, keyFingerprint: "3f9c2a71d04be6a8" },
        );
      case "POST /cluster/join-tokens": {
        if (!state.clustered)
          return err(409, "not_clustered", "clustering is not enabled: this server uses SQLite.");
        const ttl = Number((body as { ttlMinutes?: number } | null)?.ttlMinutes ?? 0);
        const minutes = ttl > 0 && ttl < 60 ? ttl : 60;
        const id = `m${seq++}x`;
        const info: JoinTokenInfo = {
          id,
          createdAt: new Date().toISOString(),
          expiresAt: new Date(Date.now() + minutes * 60_000).toISOString(),
        };
        state.joinTokens.unshift(info);
        return json(
          {
            token: `ether-join-v1:mock-${id}-c2VjcmV0LWRvLW5vdC1zaGFyZQ`,
            id,
            expiresAt: info.expiresAt,
            command: "ether cluster join <token>",
            warning:
              "This token is a secret: it contains the cluster database password and the credential key that decrypts every stored credential. Use it once, within the hour, and do not paste it into chats or tickets.",
          },
          201,
        );
      }
      case "GET /adoption/backups":
        return json({
          snapshots: state.backups,
          settings: state.backupSettings,
          warning: "",
        });
      case "POST /adoption/backups/settings": {
        const next = body as {
          intervalHours: number;
          retain: number;
          sharedDir?: string;
          skipOnAirMedia?: boolean;
        };
        if (next.sharedDir && !state.clustered)
          return err(
            400,
            "invalid_request",
            "a shared backup directory applies only to clustered servers",
          );
        state.backupSettings = {
          ...state.backupSettings,
          intervalHours: next.intervalHours,
          retain: next.retain,
          skipOnAirMedia: !!next.skipOnAirMedia,
          ...(next.sharedDir !== undefined ? { sharedDir: next.sharedDir } : {}),
        };
        return json({ ok: true });
      }
      case "POST /adoption/backups": {
        const created = new Date().toISOString();
        const snap = {
          name: `ether-${created.slice(0, 19).replace(/[-:]/g, "")}.tar.gz`,
          size: 4_300_000,
          created,
          ...(state.clustered
            ? state.backupSettings.sharedDir
              ? { node: "den", nodeId: "n-den", shared: true }
              : { node: "den", nodeId: "n-den" }
            : {}),
        };
        state.backups.unshift(snap);
        return json(snap);
      }
      case "GET /logs":
      case "GET /logs/stream": {
        const lvl = q.get("level")?.toUpperCase();
        const needle = (q.get("q") ?? "").trim().toLowerCase();
        const values = (key: string) =>
          q.getAll(key).flatMap((value) =>
            value
              .split(",")
              .map((part) => part.trim())
              .filter(Boolean),
          );
        const categories = values("category").map((value) => value.toLowerCase());
        const components = values("component");
        const matching = state.logs.filter(
          (e) =>
            (!lvl ||
              (e.severity ?? logSeverity[e.level.toUpperCase()] ?? 0) >= (logSeverity[lvl] ?? 0)) &&
            (!needle ||
              e.message.toLowerCase().includes(needle) ||
              Object.entries(e.attrs ?? {}).some(([key, value]) =>
                `${key}=${value}`.toLowerCase().includes(needle),
              )),
        );
        const categoryCounts: Record<string, number> = {};
        const componentCounts: Record<string, number> = {};
        const entries = matching.filter((entry) => {
          const category = entry.category ?? "";
          const component = entry.attrs?.component ?? "";
          const categoryMatches = !categories.length || categories.includes(category);
          const componentMatches = !components.length || components.includes(component);
          if (category && componentMatches)
            categoryCounts[category] = (categoryCounts[category] ?? 0) + 1;
          if (component && categoryMatches)
            componentCounts[component] = (componentCounts[component] ?? 0) + 1;
          return categoryMatches && componentMatches;
        });
        const result = {
          entries: entries.slice(-Number(q.get("limit") ?? 1000)),
          total: state.logs.length,
          oldestId: state.logs[0]?.id ?? lastLogId + 1,
          newestId: state.logs.at(-1)?.id ?? lastLogId,
          components: [...new Set(state.logs.flatMap((e) => e.attrs?.component || []))].sort(),
          categoryCounts,
          componentCounts,
        };
        if (url.pathname.endsWith("/stream")) {
          return new Response(`event: snapshot\ndata: ${JSON.stringify(result)}\n\n`, {
            headers: { "Content-Type": "text/event-stream" },
          });
        }
        return json(result);
      }
      case "DELETE /logs":
        lastLogId = Math.max(lastLogId, state.logs.at(-1)?.id ?? 0);
        state.logs = [];
        return json({ ok: true, oldestId: lastLogId + 1 });
      case "GET /admins":
        return json({
          roles: administratorRoles.map((role) => ({
            ...role,
            members: administratorMembers.filter((member) => member.roleId === role.id).length,
          })),
          members: administratorMembers,
          viewers: VIEWERS.filter((viewer) => !viewer.isOwner).map((viewer) => ({
            id: viewer.id,
            name: viewer.title || viewer.username,
          })),
          catalog: ADMIN_ROUTES,
          self: { owner: true },
        });
      case "POST /admins/roles": {
        const role = {
          ...(body as AdminsRole),
          id: Math.max(0, ...administratorRoles.map((entry) => entry.id)) + 1,
          members: 0,
        };
        administratorRoles.push(role);
        return json(role);
      }
      case "GET /audit-log": {
        const all = [
          ...state.directoryAccountChanges
            .map(({ viewer, linked, at }, i) => ({
              id: 1000 + i,
              at,
              category: "console",
              action: linked ? "PUT viewers/directory-account" : "DELETE viewers/directory-account",
              label: linked ? "Linked a directory account" : "Unlinked a directory account",
              actor: "owner",
              target: viewer,
              status: 200,
            }))
            .reverse(),
          {
            id: 13,
            at: new Date(Date.now() - 60_000).toISOString(),
            category: "console",
            action: "PUT config",
            label: "Config",
            actor: "owner",
            target: "server",
            status: 200,
          },
          {
            id: 12,
            at: new Date(Date.now() - 600_000).toISOString(),
            category: "plugin",
            action: "plugin.package.installed",
            label: "Plugin installed",
            target: "Seasonal Themes",
            details: { pluginId: "community.october.halloween", version: "2.0.2" },
          },
          {
            id: 11,
            at: new Date(Date.now() - 3_600_000).toISOString(),
            category: "auth",
            action: "auth.login.failed",
            label: "Sign-in failed",
            actor: "Sam",
          },
          {
            id: 14,
            at: new Date(Date.now() - 5_400_000).toISOString(),
            category: "library",
            action: "library.collection.rebuilt",
            label: "Trending rebuilt: 4 added, 2 removed",
            target: "Trending",
            details: { collectionName: "Trending", added: 4, removed: 2, itemCount: 25 },
          },
          {
            id: 15,
            at: new Date(Date.now() - 6_000_000).toISOString(),
            category: "playback",
            action: "playback.session.stopped",
            label: "Playback didn't start",
            actor: "Sam",
            target: "Dune: Part Two",
            details: { stopReason: "failed_start" },
          },
          {
            id: 16,
            at: new Date(Date.now() - 6_600_000).toISOString(),
            category: "system",
            action: "system.server.started",
            label: "Server started",
          },
          ...(
            [
              ["auth", "auth.login", "Signed in", "owner", ""],
              ["playback", "playback.session.failed", "Playback failed", "Sam", "Dune: Part Two"],
              ["system", "system.backup.done", "Backup finished", "", "Nightly backup"],
              ["library", "library.scan.done", "Library scanned", "", "Movies"],
              ["viewer", "viewer.created", "Viewer added", "owner", "Riley"],
              ["livetv", "livetv.channel.added", "Channel added", "owner", "CBC News"],
              ["console", "PUT /libraries/movies", "Library settings", "owner", "Movies"],
              ["playback", "playback.source.failover", "Playback source changed", "Riley", "Bluey"],
            ] as const
          ).map(([category, action, label, actor, target], i) => ({
            id: 10 - i,
            at: new Date(Date.now() - 7_200_000 - i * 1_800_000).toISOString(),
            category,
            action,
            label,
            ...(actor ? { actor } : {}),
            ...(target ? { target } : {}),
          })),
        ];
        const needle = (q.get("q") ?? "").toLowerCase();
        const cats = (q.get("category") ?? "").split(",").filter(Boolean);
        const counts = new Map<string, number>();
        for (const e of all) counts.set(e.category, (counts.get(e.category) ?? 0) + 1);
        return json({
          entries: all.filter(
            (e) =>
              (cats.length === 0 || cats.includes(e.category)) &&
              (!needle || JSON.stringify(e).toLowerCase().includes(needle)),
          ),
          categories: [...counts].map(([category, count]) => ({ category, count })),
        });
      }
      case "GET /logs/download":
        return new Response(
          "# Ether mock logs\n" +
            state.logs.map((e) => `${e.time} ${e.level} ${e.message}`).join("\n"),
          { status: 200, headers: { "Content-Type": "text/plain; charset=utf-8" } },
        );
      case "GET /collections/order":
        return json({ mode: collectionOrder });
      case "PUT /collections/order": {
        const request = body as { mode: CollectionOrder; ids?: string[] };
        const ids =
          request.ids ??
          (request.mode === "custom" && collectionPositions.size === 0
            ? orderedCollections().map((c) => c.id!)
            : undefined);
        collectionOrder = request.mode;
        if (ids) collectionPositions = new Map(ids.map((id, index) => [id, index]));
        return json({ mode: collectionOrder });
      }
      case "POST /collections/list":
        return json({
          collections: orderedCollections().map((c) => ({
            ...c,
            favorite: collectionFavorites.has(c.id!),
          })),
        });
      case "POST /collections/bulk": {
        const req = body as { ids?: unknown; action?: string } | null;
        if (!req?.action || !["delete", "rebuild"].includes(req.action)) {
          return err(400, "invalid_action", "unknown collection action");
        }
        const { ids, action } = req;
        if (
          !Array.isArray(ids) ||
          ids.length < 1 ||
          ids.length > 500 ||
          ids.some((id) => typeof id !== "string" || !id.trim())
        ) {
          return err(400, "invalid_ids", "supply between 1 and 500 collection IDs");
        }
        return json({
          results: ids.map((id: string) => {
            const index = state.collections.findIndex((c) => c.id === id.trim());
            const current = state.collections[index];
            if (!current)
              return action === "delete"
                ? { id, ok: true }
                : { id, ok: false, reason: "not_found" };
            if (action === "delete") {
              if (current.builtIn) return { id, ok: false, reason: "conflict" };
              pagesMock.removeCollectionRows(id.trim());
              collectionFavorites.delete(id.trim());
              state.collections.splice(index, 1);
            }
            return { id, ok: true };
          }),
        });
      }
      case "POST /collections": {
        const spec = normalizeSpec(body as CollectionSpec);
        const saved = {
          ...spec,
          id: `c${seq++}`,
          updatedAt: new Date().toISOString(),
          lastBuiltAt: new Date().toISOString(),
          itemCount:
            spec.limit > 0 ? Math.min(evaluate(spec).total, spec.limit) : evaluate(spec).total,
        };
        state.collections.push(saved);
        return json(saved);
      }
      case "POST /collections/preview": {
        const spec = normalizeSpec(body as CollectionSpec);
        if (
          spec.sources.some(
            (source) =>
              source.kind === "mdblist" &&
              source.url === "https://mdblist.com/lists/share/expired-demo-link",
          )
        ) {
          return json({
            total: 0,
            items: [],
            warnings: ["Couldn't read this MDBList link. Private lists need an MDBList API key."],
            tookMs: 0,
          });
        }
        return json(evaluate(spec, q.get("compareBuild") === "true"));
      }
      case "GET /collections/templates":
        return json({ templates: TEMPLATES });
      case "GET /collections/template-bundles":
        return json({ bundles: TEMPLATE_BUNDLES });
      case "GET /collections/addon-imports": {
        const availableAddons = [
          {
            addonId: "cinemeta",
            name: "Cinemeta",
            host: "catalogue.example",
            enabled: true,
            catalogCount: 4,
            hasImport: state.addonImports.some((s) => s.addonId === "cinemeta"),
          },
        ];
        return json({
          imports: state.addonImports.map((sub) => {
            const linked = state.collections.filter((c) => c.addonSync?.addonId === sub.addonId);
            return {
              ...sub,
              managedCount: linked.length,
              removedCount: linked.filter((c) => c.addonSync?.removed).length,
            };
          }),
          availableAddons,
        });
      }
      case "POST /collections/addon-imports/preview": {
        const req = (body ?? {}) as { addonId?: string; url?: string };
        const addonId = req.addonId?.trim() || "addon.aiometadata";
        const isCinemeta = addonId === "cinemeta" || (req.url ?? "").includes("cinemeta");
        const resolvedId = isCinemeta ? "cinemeta" : addonId;
        const addonName = isCinemeta ? "Cinemeta" : "AIOMetadata";
        let host = isCinemeta ? "catalogue.example" : "aiometadata.example";
        if (req.url) {
          try {
            host = new URL(req.url.replace(/^stremio:\/\//i, "https://")).host || host;
          } catch {
            // keep default host
          }
        }
        const rawCatalogs: Omit<
          AddonCatalogPreviewItem,
          | "order"
          | "hasDuplicateName"
          | "imported"
          | "existingCollectionId"
          | "existingCollectionName"
          | "existingParams"
        >[] = isCinemeta
          ? [
              {
                key: "movie/popular",
                type: "movie",
                id: "popular",
                name: "Popular",
                mediaType: "movie",
                supportsSkip: true,
                standalone: true,
              },
              {
                key: "series/popular",
                type: "series",
                id: "popular",
                name: "Popular",
                mediaType: "show",
                supportsSkip: true,
                standalone: true,
              },
              {
                key: "movie/classics",
                type: "movie",
                id: "classics",
                name: "Classics",
                mediaType: "movie",
                supportsSkip: true,
                standalone: true,
              },
              {
                key: "movie/search",
                type: "movie",
                id: "search",
                name: "Search",
                mediaType: "movie",
                standalone: false,
                requiredExtras: ["search"],
                extras: [{ name: "search", label: "Search", required: true }],
              },
            ]
          : [
              {
                key: "movie/popular",
                type: "movie",
                id: "popular",
                name: "Popular",
                mediaType: "movie",
                supportsSkip: true,
                standalone: true,
              },
              {
                key: "series/popular",
                type: "series",
                id: "popular",
                name: "Popular",
                mediaType: "show",
                supportsSkip: true,
                standalone: true,
              },
              {
                key: "movie/trakt-trending",
                type: "movie",
                id: "trakt-trending",
                name: "Trending Now",
                mediaType: "movie",
                supportsSkip: true,
                standalone: true,
              },
              {
                key: "series/mdblist-acclaimed",
                type: "series",
                id: "mdblist-acclaimed",
                name: "Critically Acclaimed",
                mediaType: "show",
                supportsSkip: true,
                standalone: true,
              },
              {
                key: "movie/by-genre",
                type: "movie",
                id: "by-genre",
                name: "By Genre",
                mediaType: "movie",
                supportsSkip: true,
                standalone: false,
                requiredExtras: ["genre"],
                extras: [
                  {
                    name: "genre",
                    label: "Genre",
                    required: true,
                    options: ["Sci-Fi", "Horror", "Documentary", "Animation"],
                  },
                ],
              },
              {
                key: "movie/search",
                type: "movie",
                id: "search",
                name: "Search",
                mediaType: "movie",
                standalone: false,
                requiredExtras: ["search"],
                extras: [{ name: "search", label: "Search", required: true }],
              },
            ];
        const nameCounts = new Map<string, number>();
        for (const c of rawCatalogs) {
          const k = c.name.toLowerCase();
          nameCounts.set(k, (nameCounts.get(k) ?? 0) + 1);
        }
        const catalogs: AddonCatalogPreviewItem[] = rawCatalogs.map((c, idx) => {
          const existing = state.collections.find(
            (col) => col.addonSync?.addonId === resolvedId && col.addonSync?.catalogKey === c.key,
          );
          const dup = (nameCounts.get(c.name.toLowerCase()) ?? 0) > 1;
          return {
            ...c,
            order: idx + 1,
            hasDuplicateName: dup,
            imported: Boolean(existing?.id),
            ...(existing?.id
              ? { existingCollectionId: existing.id, existingCollectionName: existing.name }
              : {}),
          };
        });
        const preview: AddonCatalogPreview = {
          addonId: resolvedId,
          installed:
            resolvedId === "cinemeta" || state.addonImports.some((s) => s.addonId === resolvedId),
          addonName,
          addonVersion: "2.4.0",
          host,
          addonDescription: isCinemeta
            ? "Official Stremio movie and series catalogues"
            : "Unified Trakt, MDBList, and TMDB catalogue add-on",
          catalogs,
          subscription: state.addonImports.find((s) => s.addonId === resolvedId),
        };
        return json(preview);
      }
      case "POST /collections/addon-imports": {
        const req = (body ?? {}) as AddonCatalogImportRequest;
        const addonId = req.addonId?.trim() || "addon.aiometadata";
        const addonName = addonId === "cinemeta" ? "Cinemeta" : "AIOMetadata";
        const folder = (req.folder ?? addonName).trim() || addonName;
        const nameMode: AddonImportNameMode = req.nameMode ?? "autoType";
        const nameAffix = (req.nameAffix ?? "").trim();
        const now = new Date().toISOString();
        const createdIds: string[] = [];
        let createdCount = 0;
        let updatedCount = 0;
        const selections = req.items ?? [];
        const baseNameOf = (sel: (typeof selections)[number]) => {
          const keyParts = sel.key.split("/");
          const raw = (keyParts[1] ?? sel.key).replace(/[-_]+/g, " ");
          return raw.replace(/\b\w/g, (ch: string) => ch.toUpperCase());
        };
        const dupCounts = new Map<string, number>();
        for (const s of selections) {
          const n = (s.name?.trim() || baseNameOf(s)).toLowerCase();
          dupCounts.set(n, (dupCounts.get(n) ?? 0) + 1);
        }
        selections.forEach((sel, idx) => {
          const mediaType = sel.key.startsWith("series/") ? "show" : "movie";
          const base = sel.name?.trim() || baseNameOf(sel);
          const dup = (dupCounts.get(base.toLowerCase()) ?? 0) > 1;
          let resolvedName = base;
          if (!sel.name?.trim()) {
            const typeLabel = mediaType === "show" ? "Series" : "Movies";
            if (nameMode === "appendType" || (nameMode === "autoType" && dup)) {
              resolvedName = `${base} (${typeLabel})`;
            } else if (nameMode === "prefix" && nameAffix) {
              resolvedName = `${nameAffix} ${base}`;
            } else if (nameMode === "suffix" && nameAffix) {
              resolvedName = `${base} ${nameAffix}`;
            }
          }
          const existingIdx = state.collections.findIndex(
            (c) => c.addonSync?.addonId === addonId && c.addonSync?.catalogKey === sel.key,
          );
          const pluginSource = {
            kind: `plugin:${addonId}/${sel.key}`,
            ...(sel.params ? { params: sel.params } : {}),
          } as unknown as Source;
          const spec = normalizeSpec({
            name: resolvedName,
            mediaType,
            sources: [pluginSource],
            rules: [],
            limit: sel.maxItems ?? req.maxItems ?? 100,
            refresh: req.refresh ?? "daily",
            browseInApps: true,
            folder,
            sortOrder: idx + 1,
            addonSync: {
              addonId,
              addonName,
              catalogType: sel.key.split("/")[0] ?? "movie",
              catalogId: sel.key.split("/")[1] ?? sel.key,
              catalogKey: sel.key,
              managedName: resolvedName,
            },
          });
          if (existingIdx >= 0) {
            const existing = state.collections[existingIdx]!;
            const saved: CollectionSpec = {
              ...existing,
              ...spec,
              browseInApps: existing.browseInApps,
              id: existing.id,
              updatedAt: now,
            };
            state.collections[existingIdx] = saved;
            updatedCount++;
            if (saved.id) createdIds.push(saved.id);
          } else {
            const id = `c${seq++}`;
            const saved: CollectionSpec = {
              ...spec,
              id,
              updatedAt: now,
              lastBuiltAt: now,
              itemCount: Math.min(req.maxItems || 100, evaluate(spec).total || 18),
            };
            state.collections.push(saved);
            createdCount++;
            createdIds.push(id);
          }
        });
        const sub: AddonCatalogSubscription = {
          addonId,
          addonName,
          host: addonId === "cinemeta" ? "catalogue.example" : "aiometadata.example",
          addonEnabled: true,
          folder,
          nameMode,
          nameAffix,
          followManifest: Boolean(req.followManifest),
          refresh: req.refresh ?? "daily",
          maxItems: req.maxItems ?? 100,
          catalogCount: addonId === "cinemeta" ? 4 : 6,
          managedCount: state.collections.filter((c) => c.addonSync?.addonId === addonId).length,
          removedCount: 0,
          lastSyncedAt: now,
          lastSummary: { created: createdCount, updated: updatedCount, removed: 0, restored: 0 },
        };
        const subIdx = state.addonImports.findIndex((s) => s.addonId === addonId);
        if (subIdx >= 0) state.addonImports[subIdx] = sub;
        else state.addonImports.push(sub);
        return json({
          addonId,
          addonName,
          created: createdCount,
          updated: updatedCount,
          removed: 0,
          restored: 0,
          collectionIds: createdIds,
          subscription: sub,
        });
      }
      case "GET /status/keep":
        return json({
          name: "keep",
          value: { ready: { built: true }, adds: { available: true, kinds: ["realdebrid"] } },
        });
      case "GET /status/catalog-jobs": {
        if (mockRetier) {
          mockRetier.scanned += 1600;
          if (mockRetier.scanned >= mockRetier.total) mockRetier = undefined;
        }
        if (mockCatalogSync.running) {
          mockCatalogSync.titlesSeen += 8400;
          mockCatalogSync.lastProgressAt = new Date().toISOString();
          if (mockCatalogSync.titlesSeen >= 135000) {
            mockCatalogSync.running = false;
            mockCatalogSync.finished = true;
            mockCatalogSync.phase = "saving";
            mockCatalogSync.result = "completed";
          }
        }
        return json({
          value: {
            sync: mockCatalogSync,
            retier: mockRetier && { ...mockRetier, pending: true, running: true, planned: true },
          },
        });
      }
      case "POST /catalog/sync":
        if (mockCatalogSync.running)
          return err(409, "catalog_sync_running", "Sync already running");
        Object.assign(mockCatalogSync, {
          attemptId: crypto.randomUUID(),
          running: true,
          titlesSeen: 0,
          finished: false,
          phase: "movie/fill",
          result: "",
        });
        return new Response(null, { status: 202 });
      case "POST /catalog/retier":
        return new Response(null, { status: 202 });
      case "POST /libraries/preview":
      case "POST /catalog/visibility/preview": {
        const reqLibId = Number((body as { libraryId?: number }).libraryId ?? 0);
        const reqLib = reqLibId ? mockLibs.find((l) => l.id === reqLibId) : undefined;
        const reqType = reqLib
          ? String(reqLib.mediaType ?? "")
          : String((body as { mediaType?: string }).mediaType ?? "");
        const scopedCatalog = reqType ? catalog.filter((t) => t.type === reqType) : catalog;
        const groups =
          (body as { exclusions: { mediaType: string; match: string; rules: Rule[] }[] })
            .exclusions ??
          (body as { rules?: { mediaType: string; match: string; rules: Rule[] }[] }).rules ??
          [];
        const hits = (g: (typeof groups)[number]) =>
          scopedCatalog.filter(
            (t) =>
              (g.mediaType === "mixed" || g.mediaType === t.type) &&
              (g.match === "any"
                ? g.rules.some(
                    (r) =>
                      (r.field === "group" ||
                        r.field === "viewer" ||
                        r.field === "library" ||
                        r.field.startsWith("browse:") ||
                        fieldValues(t, r.field).length > 0) &&
                      matches(t, r),
                  )
                : g.rules.every(
                    (r) =>
                      (r.field === "group" ||
                        r.field === "viewer" ||
                        r.field === "library" ||
                        r.field.startsWith("browse:") ||
                        fieldValues(t, r.field).length > 0) &&
                      matches(t, r),
                  )),
          );
        const items = scopedCatalog.filter((t) =>
          hiddenByRules(
            t,
            groups,
            String((body as { visibilityDefault?: string }).visibilityDefault ?? "show"),
          ),
        );
        const shown = scopedCatalog.filter((t) => !items.includes(t));
        return json({
          total: scopedCatalog.length,
          hidden: items.length,
          visible: shown.length,
          movies: items.filter((t) => t.type === "movie").length,
          shows: items.filter((t) => t.type === "show").length,
          rules: groups.map((g) => {
            const hit = hits(g);
            return {
              movies: hit.filter((t) => t.type === "movie").length,
              shows: hit.filter((t) => t.type === "show").length,
            };
          }),
          unknownCountry: scopedCatalog.filter((t) => !fieldValues(t, "country").length).length,
          items: items.slice(0, 48).map(card),
          shown: shown.slice(0, 48).map(card),
        });
      }
      case "GET /catalog/tags": {
        const counts = new Map<string, number>();
        for (const tags of ownerTags.values()) {
          for (const tag of tags) counts.set(tag, (counts.get(tag) ?? 0) + 1);
        }
        return json({
          tags: [...counts]
            .sort(([left, a], [right, b]) => b - a || left.localeCompare(right))
            .map(([tag, count]) => ({ tag, count })),
        });
      }
      case "POST /catalog/tags/bulk": {
        const input = body as { keys: string[]; add?: string[]; remove?: string[] };
        const clean = (list?: string[]) => (list ?? []).map((tag) => tag.trim().toLowerCase());
        const add = clean(input.add);
        const remove = new Set(clean(input.remove));
        const skipped: string[] = [];
        let changed = 0;
        for (const key of new Set(input.keys)) {
          const old = ownerTags.get(key) ?? [];
          const next = [...new Set([...old.filter((tag) => !remove.has(tag)), ...add])].sort();
          if (next.length > 16 || !catalog.some((title) => title.key === key)) {
            skipped.push(key);
          } else if (old.length !== next.length || next.some((tag) => !old.includes(tag))) {
            ownerTags.set(key, next);
            changed++;
          }
        }
        return json({ changed, skipped });
      }
      case "GET /catalog/interpret":
        return json({
          enabled: Boolean(
            state.config.llm.enabled && (state.config.llm.model || state.config.llm.builtIn),
          ),
        });
      case "POST /catalog/interpret":
        return state.config.llm.enabled
          ? json({ chips: interpretDemo((body as { text: string }).text || "") })
          : err(501, "not_configured", "AI filters are unavailable");
      case "POST /catalog/browse": {
        const needle = (q.get("q") ?? "").toLowerCase();
        const advanced = JSON.parse(q.get("filter") || "{}");
        const type = q.get("type");
        const genre = q.get("genre");
        const decade = q.get("decade");
        const waiting = q.get("waiting") === "1";
        const sort = q.get("sort");
        const ruleVisibility = q.get("ruleVisibility");
        const ruleGroups = JSON.parse(q.get("rules") || "[]") as VisibilityGroup[];
        const libraryId = q.get("libraryId");
        const memberCollection =
          opts.collectionMemberDemo && libraryId === "5"
            ? state.collections.find(({ id }) => id === "31")
            : undefined;
        const members = memberCollection
          ? new Set(evaluate(memberCollection).items.map(({ key }) => key))
          : undefined;
        const browseLib = mockLibs.find((lib) => lib.id === Number(libraryId));
        const manualOnly =
          browseLib?.source === "catalogue" &&
          Array.isArray(browseLib.sources) &&
          browseLib.sources.length === 1 &&
          browseLib.sources[0] === "manual";
        const picks = pickedTitles.get(Number(browseLib?.id));
        const removed = removedPickedTitles.get(Number(browseLib?.id));
        const pool = manualOnly
          ? catalog.filter((title) => picks?.has(title.key) && !removed?.has(title.key))
          : members
            ? catalog.filter(
                ({ key }) => (members.has(key) || picks?.has(key)) && !removed?.has(key),
              )
            : arrDemoTitle && libraryId === "10"
              ? [arrDemoTitle]
              : catalog;
        const items = pool.filter(
          (t) =>
            (!ruleVisibility ||
              hiddenByRules(t, ruleGroups, q.get("ruleFallback") ?? "show") ===
                (ruleVisibility === "hidden")) &&
            matchesCatalogFilter(t, advanced, ownerTags, savedForViewer) &&
            t.title.toLowerCase().includes(needle) &&
            (!type || t.type === type) &&
            (!waiting || t.type === "movie") &&
            (!genre || t.genres?.includes(genre)) &&
            (!decade || decadeOf(t.year) === decade),
        );
        const compare = (a: FakeTitle, b: FakeTitle, field: string) =>
          field === "title"
            ? a.title.localeCompare(b.title)
            : field === "year"
              ? (a.year || 0) - (b.year || 0)
              : field === "duration"
                ? (a.runtimeMinutes || 0) - (b.runtimeMinutes || 0)
                : field === "rating"
                  ? (a.rating || 0) - (b.rating || 0)
                  : field === "released"
                    ? a.released.localeCompare(b.released)
                    : field === "added"
                      ? a.addedAt.localeCompare(b.addedAt)
                      : a.popularity - b.popularity;
        const desc = q.has("desc") ? q.get("desc") === "1" : sort !== "title";
        const secondary = q.get("secondarySort");
        items.sort(
          (a, b) =>
            compare(a, b, sort || "popularity") * (desc ? -1 : 1) ||
            (secondary
              ? compare(a, b, secondary) * (q.get("secondaryDesc") === "1" ? -1 : 1)
              : 0) ||
            a.key.localeCompare(b.key),
        );
        const after = q.get("after");
        const offset = after
          ? Math.max(0, items.findIndex((item) => item.key === after) + 1)
          : Number(q.get("offset") ?? 0);
        const limit = Number(q.get("limit") ?? 48);
        const page = items.slice(offset, offset + limit);
        const hasMore = offset + limit < items.length;
        return json({
          items: page.map(card),
          total: items.length,
          totalExact: true,
          hasMore,
          nextCursor: hasMore ? page.at(-1)?.key : "",
        });
      }
      case "POST /catalog/search": {
        const needle = (q.get("q") ?? "").toLowerCase();
        const type = q.get("type");
        const includeOrder = type === "show" && q.get("episodeOrder") === "1";
        const limit = Number(q.get("limit") ?? 24);
        return json({
          items: [...catalog, ...collectionBooks]
            .filter(
              (t) =>
                t.title.toLowerCase().includes(needle) &&
                (!type || type === "mixed" || (t.contentKind || t.type) === type),
            )
            .slice(0, includeOrder ? Math.min(15, limit) : limit)
            .map((title) => {
              const item = card(title);
              if (!includeOrder) return item;
              const order = episodeOrder(title.key);
              return {
                ...item,
                episodeOrder: order && {
                  effective: order.effective,
                  override: order.override,
                  libraryDefault: order.libraryDefault,
                  libraryName: order.libraryName,
                },
              };
            }),
        });
      }
      case "POST /catalog/facets": {
        const facet = q.get("facet");
        const type = q.get("type");
        const pool = catalog.filter((t) => !type || type === "mixed" || t.type === type);
        if (facet === "contentRating") {
          const level = (t: FakeTitle) => fieldValues(t, "contentRating")[0];
          return json({
            values: [
              ...RATING_LEVELS.map((l) => ({
                key: l.value,
                title: l.labels,
                count: pool.filter((t) => level(t) === l.value).length,
                labels: [...l.labels.split(" · "), ...(MOCK_EQUIVALENTS[l.value] ?? [])],
              })),
              {
                key: NOT_RATED,
                title: NOT_RATED,
                count: pool.filter((t) => level(t) === NOT_RATED).length,
                labels: [NOT_RATED],
              },
            ],
          });
        }
        const counts = new Map<string, number>();
        for (const t of pool) {
          const vals =
            facet === "tag"
              ? ownerTags.get(t.key) || []
              : facet === "genre"
                ? (t.genres ?? [])
                : facet === "decade"
                  ? [decadeOf(t.year)]
                  : facet === "contentRating"
                    ? [t.contentRating ?? ""]
                    : facet === "country"
                      ? [t.country]
                      : facet === "language"
                        ? [t.language]
                        : facet === "studio"
                          ? [String(t.studio)]
                          : [];
          for (const v of vals) if (v) counts.set(v, (counts.get(v) ?? 0) + 1);
        }
        const title = (k: string) =>
          facet === "decade"
            ? `${k}s`
            : facet === "studio"
              ? (STUDIOS.find((s) => String(s.id) === k)?.name ?? k)
              : facet === "language"
                ? (new Intl.DisplayNames(["en"], { type: "language" }).of(k) ?? k)
                : facet === "country"
                  ? (new Intl.DisplayNames(["en"], { type: "region" }).of(k) ?? k)
                  : k;
        return json({
          values: [...counts.entries()]
            .sort((a, b) => (facet === "decade" ? a[0].localeCompare(b[0]) : b[1] - a[1]))
            .map(([key, count]) => ({ key, title: title(key), count })),
        });
      }
      case "GET /catalog/lookup": {
        const kind = q.get("kind");
        const needle = (q.get("q") ?? "").toLowerCase();
        const pool =
          kind === "person"
            ? PEOPLE.map((x) => ({
                id: x.id,
                name: x.name,
                subtitle: x.role,
                image: avatarFor(x.name),
              }))
            : kind === "keyword"
              ? KEYWORDS
              : kind === "company"
                ? STUDIOS
                : kind === "network"
                  ? NETWORKS
                  : kind === "collection"
                    ? COLLECTIONS
                    : kind === "watchProvider"
                      ? PROVIDERS.map((x) => ({ ...x, subtitle: q.get("region") ?? "US" }))
                      : [];
        return json({
          results: pool.filter((x) => x.name.toLowerCase().includes(needle)).slice(0, 10),
        });
      }
      case "GET /viewers":
        return json({
          viewers: [...VIEWERS, ...state.dlnaGuests, ...state.addedViewers]
            .filter((v) => !state.removedViewers.has(v.id))
            .map((v, i) => {
              const lifecycle = {
                ...(v.lifecycle ?? mockLifecycle(v)),
                paused: state.pausedViewers.has(v.id),
              };
              const accessStatus = v.isOwner
                ? "owner"
                : lifecycle.paused ||
                    (lifecycle.managedBy === "plex" && lifecycle.plexShared === false)
                  ? "inactive"
                  : (v.accessStatus ?? "active");
              return {
                ...v,
                title: profileEdits.get(v.id)?.name ?? v.title,
                kidProfile: safetyPolicies.get(v.id)?.kidProfile === true,
                accessStatus,
                thumb: profileEdits.get(v.id)?.photo ?? avatarFor(v.title),
                lastActive: new Date(Date.now() - (i * 7 + 1) * 3600_000).toISOString(),
                lifecycle,
              };
            }),
        });
      case "GET /insights/ranker":
        return json({
          trainedAt: new Date(Date.now() - 3 * 3600e3).toISOString(),
          examples: 18420,
          positives: 612,
          auc: 0.78,
          baselineAuc: 0.69,
          active: true,
          features: [
            { name: "fit", label: "Taste fit", weight: 1.42 },
            { name: "session", label: "Matches what they're in the mood for", weight: 0.88 },
            { name: "recency", label: "Newly released", weight: 0.51 },
            { name: "fatigue", label: "Shown before without a play", weight: -0.94 },
            { name: "kind.top-10", label: "In Top 10 for You", weight: 0.47 },
            { name: "runtime", label: "Longer than they usually watch", weight: -0.33 },
          ],
        });
      case "GET /insights/rows":
        return json({
          rows: recommendationPerformance(7, "").rows.map((row) => ({
            hubId: row.kind,
            title: row.title,
            impressions7d: row.impressions,
            plays7d: row.plays,
            playRate: row.plays / row.impressions,
            lowSample: row.lowSample,
          })),
        });
      case "GET /insights/recommendations":
        return json(recommendationPerformance(Number(q.get("days") ?? 30), q.get("viewer") ?? ""));
      case "GET /insights/recommendations/row":
        return json(
          recommendationPerformanceDetail(
            Number(q.get("days") ?? 30),
            q.get("kind") ?? "",
            q.get("viewer") ?? "",
          ),
        );
      case "GET /insights/activity":
        return json({ days: activity() });
    }

    if (seg[0] === "collections" && seg[1] === "addon-imports" && seg[2]) {
      const addonId = decodeURIComponent(seg[2]);
      if (seg[3] === "sync" && method === "POST") {
        const sub = state.addonImports.find((s) => s.addonId === addonId);
        if (!sub) return err(404, "not_found", "no such add-on import");
        sub.lastSyncedAt = new Date().toISOString();
        return json({
          addonId,
          addonName: sub.addonName ?? addonId,
          manifestChanged: false,
          created: 0,
          updated: 0,
          removed: 0,
          restored: 0,
          subscription: sub,
        });
      }
      if (!seg[3] && method === "DELETE") {
        const idx = state.addonImports.findIndex((s) => s.addonId === addonId);
        if (idx >= 0) state.addonImports.splice(idx, 1);
        return json({ ok: true });
      }
    }

    if (
      seg[0] === "collections" &&
      seg[1] === "stremio" &&
      seg[2] === "manifest" &&
      method === "POST"
    ) {
      return json({
        id: "example.catalog",
        name: "Example catalog",
        catalogs: [{ id: "top", type: "movie", name: "Top movies" }],
      });
    }

    if (
      seg[0] === "collections" &&
      seg[1] === "template-bundles" &&
      seg[2] &&
      (seg[3] === "preview" || seg[3] === "apply") &&
      method === "POST"
    ) {
      const bundleId = decodeURIComponent(seg[2]);
      const bundle = TEMPLATE_BUNDLES.find((b) => b.id === bundleId);
      if (!bundle) return err(404, "not_found", "no such template bundle");
      const selection =
        seg[3] === "apply"
          ? (body as { templateIds?: string[] } | undefined)?.templateIds
          : undefined;
      const items = bundle.templateIds
        .filter((id) => selection === undefined || selection.includes(id))
        .map((tid) => {
          const tpl = TEMPLATES.find((t) => t.id === tid);
          if (!tpl) return null;
          const existing = state.collections.find(
            (c) => c.templateId === tid || c.name.toLowerCase() === tpl.name.toLowerCase(),
          );
          return {
            templateId: tid,
            name: tpl.name,
            category: tpl.category,
            action: existing ? ("skip_existing" as const) : ("create" as const),
            ...(existing?.id ? { existingId: existing.id } : {}),
          };
        })
        .filter((x): x is NonNullable<typeof x> => Boolean(x));
      if (seg[3] === "preview") {
        return json({
          bundle,
          items,
          willCreate: items.filter((i) => i.action === "create").length,
          willSkip: items.filter((i) => i.action === "skip_existing").length,
        });
      }
      const created: CollectionSpec[] = [];
      const skipped = items.filter((i) => i.action === "skip_existing");
      for (const item of items) {
        if (item.action !== "create") continue;
        const tpl = TEMPLATES.find((t) => t.id === item.templateId);
        if (!tpl) continue;
        const spec = normalizeSpec({
          ...tpl.spec,
          name: tpl.name,
          description: tpl.description,
          templateId: tpl.id,
          browseInApps: true,
        });
        const saved: CollectionSpec = {
          ...spec,
          id: `c${seq++}`,
          updatedAt: new Date().toISOString(),
          lastBuiltAt: new Date().toISOString(),
          itemCount: evaluate(spec).total,
        };
        state.collections.push(saved);
        created.push(saved);
      }
      return json({
        bundleId,
        bundle,
        items,
        created,
        skipped,
        createdCount: created.length,
        skippedCount: skipped.length,
      });
    }

    // Parameterised routes
    if (seg[0] === "collections" && seg[1]) {
      const id = decodeURIComponent(seg[1]);
      const idx = state.collections.findIndex((c) => c.id === id);
      if (seg[2] === "artwork" && method === "GET") {
        const c = state.collections[idx];
        const members = c?.builtIn
          ? evaluate(c)
              .items.slice(0, 4)
              .map((title) => title.title)
          : [];
        const svg = collectionPosterFor(id, c?.name ?? "Collection", members);
        return new Response(svg, { status: 200, headers: { "Content-Type": "image/svg+xml" } });
      }
      if (idx < 0) return err(404, "not_found", "no such collection");
      const current = state.collections[idx]!;
      if (seg[2] === "members" && method === "POST") {
        const { remove = [], restore = [] } = body as { remove?: string[]; restore?: string[] };
        const excluded = new Set([...(current.excludeKeys ?? []), ...remove]);
        for (const key of restore) excluded.delete(key);
        const updated = { ...current, excludeKeys: [...excluded] };
        state.collections[idx] = { ...updated, itemCount: evaluate(updated).items.length };
        demoBuildItems.delete(id);
        return json({
          collection: state.collections[idx],
          added: 0,
          removed: remove.length,
          restored: restore.length,
          skipped: 0,
        });
      }
      if (seg[2] === "favorite" && method === "PUT") {
        const request = body as { favorite?: boolean } | null;
        if (typeof request?.favorite !== "boolean") {
          return err(
            400,
            "invalid_favorite",
            "Choose whether to save this collection as a favorite.",
          );
        }
        if (request.favorite) collectionFavorites.add(id);
        else collectionFavorites.delete(id);
        return new Response(null, { status: 204 });
      }
      if (seg[2] === "usage" && method === "GET") {
        return json({
          uses: pagesMock.collectionUsage(id),
          pickedOn: pagesMock.collectionPickedOn(id),
        } satisfies CollectionUsage);
      }
      if (seg[2] === "saved-build" && method === "GET") {
        return json({
          items: demoBuildItems.get(id) ?? evaluate(current, true).buildItems,
          lastBuiltAt: current.lastBuiltAt,
        });
      }
      if (seg[2] === "rebuild" && method === "POST") {
        const r = evaluate(current, true);
        demoBuildItems.delete(id);
        current.itemCount = r.total;
        current.lastBuiltAt = new Date().toISOString();
        return json({ job: id, id });
      }
      if (seg[2] === "rebuild" && method === "GET") {
        return json({ itemCount: current.itemCount, lastBuiltAt: current.lastBuiltAt });
      }
      if (method === "GET") return json(current);
      if (method === "PUT") {
        const spec = normalizeSpec(body as CollectionSpec);
        const saved = {
          ...spec,
          id,
          updatedAt: new Date().toISOString(),
          itemCount: evaluate(spec).total,
          lastBuiltAt: new Date().toISOString(),
        };
        demoBuildItems.delete(id);
        state.collections[idx] = saved;
        return json(saved);
      }
      if (method === "DELETE") {
        pagesMock.removeCollectionRows(id);
        collectionFavorites.delete(id);
        state.collections.splice(idx, 1);
        return new Response(null, { status: 204 });
      }
    }
    if (seg[0] === "catalog" && seg[1] === "title" && seg[2]) {
      const t = byKey.get(decodeURIComponent(seg[2]));
      const titleRequest = method === "POST" && seg.length === 3;
      const decodedKey = decodeURIComponent(seg[2]);
      if (titleRequest && collectionBookByRef.has(decodedKey)) {
        return json(card(collectionBookByRef.get(decodedKey)!));
      }
      const followed =
        !t && titleRequest ? (calendar.title(decodedKey) ?? localFolders.title(decodedKey)) : null;
      if (followed) return json(followed);
      if (!t) return err(404, "not_found", "no such title");
      const children = manualSeasons.get(t.key);
      if (children && seg[3] === "manual-hierarchy" && method === "GET") {
        return json(
          children.flatMap((row) => [
            { key: row.key, season: row.number },
            ...row.episodes.map((ep) => ({ key: ep.key, season: row.number, episode: ep.episode })),
          ]),
        );
      }
      if (t.type === "show" && seg[3] === "schedule" && method === "POST") {
        return json({
          seasons: (children ?? []).map((row) => ({
            key: row.key,
            season: row.number,
            title: row.title,
            episodes: row.episodes.length,
            aired: row.episodes.length,
          })),
          episodes: [],
        });
      }
      if (t.type === "show" && seg[3] === "season" && method === "POST" && seg[4]) {
        const season = Number(seg[4]);
        return json({
          season,
          episodes: (children?.find((row) => row.number === season)?.episodes ?? []).map((ep) => ({
            key: ep.key,
            season: ep.season,
            episode: ep.episode,
            title: ep.title,
            overview: ep.summary,
            runtimeMinutes: ep.runtimeMinutes,
            airDate: ep.released,
            aired: true,
          })),
        });
      }
      if (t.type === "movie" && seg[3] === "releases" && method === "GET") {
        return json({ region: state.config.catalog.region, dates: [] });
      }
      if (seg[3] === "edits" && (method === "GET" || method === "PATCH")) {
        let source = sources.get(t.key);
        if (!source) {
          source = {
            ...initialFields,
            title: t.title,
            year: t.year ?? 0,
            summary: t.summary ?? "",
            runtimeMinutes: t.runtimeMinutes ?? 0,
            contentRating: t.contentRating ?? "",
            language: t.language,
            genres: t.genres ?? [],
            releaseDate: t.released,
            season: t.season,
            episode: t.episode,
          };
          sources.set(t.key, source);
        }
        let locked = overrides.get(t.key) ?? {};
        if (method === "PATCH") {
          const edit = body as { fields?: Partial<Fields>; reset?: string[]; resetAll?: boolean };
          locked = Object.fromEntries(
            Object.entries(locked).filter(
              ([field]) => !edit.resetAll && !edit.reset?.includes(field),
            ),
          );
          Object.assign(locked, edit.fields);
          if (Object.keys(locked).length) overrides.set(t.key, locked);
          else overrides.delete(t.key);
          const effective = { ...source, ...locked };
          Object.assign(t, {
            title: effective.title,
            year: effective.year,
            summary: effective.summary,
            genres: effective.genres,
            language: effective.language,
            contentRating: effective.contentRating,
            released: effective.releaseDate,
            runtimeMinutes: effective.runtimeMinutes,
          });
        }
        return json({
          fields: { ...source, ...locked },
          locked: Object.keys(locked),
          manualType: t.manualType,
          type: t.type,
        });
      }
      if (seg[3] === "manual-artwork" && method === "POST")
        return new Response(null, { status: 204 });
      if (seg[3] === "refresh" && method === "POST") return new Response(null, { status: 204 });
      if (seg[3] === "episode-order" && method === "PUT") {
        const order = (body as { order: EpisodeOrder | null }).order;
        const details = t.type === "show" ? episodeOrder(t.key) : undefined;
        if (
          !details ||
          (order &&
            !details.options.some(
              (option) => option.source === order.source && option.kind === order.kind,
            ))
        )
          return err(400, "bad_input", "Episode order unavailable");
        if (order) episodeOverrides.set(t.key, order);
        else episodeOverrides.delete(t.key);
        return new Response(null, { status: 204 });
      }
      if ((seg[3] === "matches" && method === "GET") || (seg[3] === "match" && method === "PUT")) {
        const provider = body as { source: string; providerId: string } | null;
        const source = method === "GET" ? q.get("source") : provider?.source;
        if (
          !metadataSources().some(
            (entry) =>
              entry.id === source &&
              entry.configured &&
              (t.type === "show" ? entry.shows : entry.movies),
          )
        )
          return err(400, "bad_input", "Metadata source unavailable");
        if (method === "PUT") {
          const next = [...byKey.values()].find(
            (item) =>
              item.type === t.type && matchProviderId(item.key, source!) === provider?.providerId,
          );
          if (!next) return err(404, "not_found", "no such title");
          if (titleSuggestions.get(t.key)?.key === next.key) {
            titleSuggestions.delete(t.key);
            overrides.delete(t.key);
            const index = catalog.indexOf(t);
            if (index >= 0) catalog.splice(index, 1);
          }
          return json({ key: next.key });
        }
        const search = (q.get("q") ?? "").toLowerCase();
        const year = Number(q.get("year"));
        return json(
          [...byKey.values()]
            .filter(
              (item) =>
                item.type === t.type &&
                item.title.toLowerCase().includes(search) &&
                (!year || item.year === year),
            )
            .slice(0, 20)
            .map((item) => ({
              ...card(item),
              source,
              providerId: matchProviderId(item.key, source!),
            })),
        );
      }
      if (seg[3] === "tags" && (method === "GET" || method === "PUT")) {
        if (method === "PUT")
          ownerTags.set(t.key, [
            ...new Set(
              ((body as { tags: string[] }).tags || [])
                .map((tag) => tag.trim().toLowerCase())
                .filter(Boolean),
            ),
          ]);
        return json({ tags: ownerTags.get(t.key) || [] });
      }
      if (seg[3] === "library" && (method === "GET" || method === "PUT" || method === "DELETE")) {
        if (method === "PUT") ownerIncludes.add(t.key);
        else if (method === "DELETE") ownerIncludes.delete(t.key);
        const included = ownerIncludes.has(t.key);
        return json({
          browsable: true,
          included,
          inLibraryTier: true,
          canInclude: false,
          releaseGated: false,
          reasons: [],
          items: [],
        });
      }
      if (!titleRequest) return err(404, "not_found", "no such API endpoint");
      return json({
        ...card(t),
        releaseDate: t.released,
        isReleased: t.released ? Date.parse(t.released) <= Date.now() : Boolean(t.manualType),
        episodeOrder: t.type === "show" ? episodeOrder(t.key) : undefined,
        tmdbId: t.manualType ? undefined : Number(t.key) % 1e15,
        tvdbId: t.manualType ? undefined : 70_000 + (Number(t.key) % 1e6),
        imdbId: t.manualType ? undefined : `tt${String(Number(t.key) % 1e7).padStart(7, "0")}`,
        cast: t.people.map((id) => PEOPLE.find((p) => p.id === id)).filter(Boolean),
        directors: [],
        keywords: t.keywords.map((id) => KEYWORDS.find((k) => k.id === id)).filter(Boolean),
        collection: null,
      });
    }
    if (seg[0] === "viewers" && seg[1] === "plex-candidates" && method === "GET") {
      return json(mockPlexCandidateServers);
    }
    if (seg[0] === "viewers" && seg[1] === "import-plex" && !seg[2] && method === "POST") {
      const req = (body as { serverId?: number; accountId?: number; name?: string } | null) ?? {};
      const srv = mockPlexCandidateServers.find((s) => s.serverId === req.serverId);
      const acct = srv?.accounts.find((a) => a.accountId === req.accountId);
      if (!acct) return err(404, "not_found", "account not found on server");
      const newId = ++nextMockPlexViewerId;
      const name = req.name?.trim() || acct.accountName;
      acct.matchedViewerId = newId;
      acct.matchedViewerName = name;
      acct.matchedViewerUsername = acct.plexUsername;
      return json(
        {
          id: newId,
          name,
          inviteUrl: "",
          serverId: acct.serverId,
          accountId: acct.accountId,
          status: "imported",
          sharedPlex: true,
        },
        201,
      );
    }
    if (seg[0] === "viewers" && seg[1] === "match-plex" && method === "POST") {
      const req =
        (body as { serverId?: number; accountId?: number; viewerId?: number } | null) ?? {};
      const srv = mockPlexCandidateServers.find((s) => s.serverId === req.serverId);
      const acct = srv?.accounts.find((a) => a.accountId === req.accountId);
      const v = [...VIEWERS, ...state.dlnaGuests, ...state.addedViewers].find(
        (x) => x.id === req.viewerId,
      );
      if (!acct || !v) return err(404, "not_found", "account or viewer not found");
      acct.matchedViewerId = v.id;
      acct.matchedViewerName = v.title || v.username;
      acct.matchedViewerUsername = v.username;
      return json({
        ok: true,
        viewerId: v.id,
        serverId: acct.serverId,
        accountId: acct.accountId,
        sharedPlex: true,
      });
    }
    if (seg[0] === "viewers" && seg[1] === "import-plex" && seg[2] === "all" && method === "POST") {
      const results = mockPlexCandidateServers.flatMap((srv) =>
        srv.accounts.map((acct) => {
          if (acct.matchedViewerId || acct.plexSources?.includes("managed_home")) {
            return {
              id: acct.matchedViewerId,
              name: acct.accountName,
              serverId: acct.serverId,
              accountId: acct.accountId,
              status: "skipped",
              reason: acct.matchedViewerId ? "already_mapped" : "ineligible_plex_account",
              sharedPlex: false,
            };
          }
          const newId = ++nextMockPlexViewerId;
          acct.matchedViewerId = newId;
          acct.matchedViewerName = acct.accountName;
          acct.matchedViewerUsername = acct.plexUsername;
          return {
            id: newId,
            name: acct.accountName,
            serverId: acct.serverId,
            accountId: acct.accountId,
            status: "imported",
            sharedPlex: true,
          };
        }),
      );
      return json(results);
    }
    if (seg[0] === "viewers" && seg[1]) {
      const id = Number(seg[1]);
      const v = [...VIEWERS, ...state.dlnaGuests, ...state.addedViewers].find((x) => x.id === id);
      if (!v || state.removedViewers.has(id)) return err(404, "not_found", "no such viewer");
      if (seg[2] === "directory-account") {
        const link = state.directoryAccounts.get(id);
        const canLink = id === 37 && !link;
        if (method === "GET") {
          return json({
            canLink,
            link,
            providers: [{ id: "ether.ldap", name: "LDAP and Active Directory" }],
          });
        }
        if (method === "POST" && canLink) {
          const { username } = body as { username: string };
          return json(
            username.toLowerCase() === "nora"
              ? {
                  active: true,
                  externalId: "nora-directory-id",
                  displayName: "Nora Chen",
                  email: "nora.chen@example.com",
                }
              : { active: false },
          );
        }
        if (method === "PUT" && canLink) {
          const account = body as { pluginId: string; externalId: string };
          if (account.pluginId === "ether.ldap" && account.externalId === "nora-directory-id") {
            state.directoryAccounts.set(id, { pluginId: account.pluginId, display: "Nora Chen" });
            state.directoryAccountChanges.push({
              viewer: v.title,
              linked: true,
              at: new Date().toISOString(),
            });
            return json({ ok: true });
          }
        }
        if (method === "DELETE" && link) {
          state.directoryAccounts.delete(id);
          state.directoryAccountChanges.push({
            viewer: v.title,
            linked: false,
            at: new Date().toISOString(),
          });
          return json({ ok: true });
        }
        return err(409, "directory_link_conflict", "Could not change the directory account.");
      }
      if (seg[2] === "default-vela-skin" && (method === "GET" || method === "PUT")) {
        if (v.lifecycle?.source === "dlnaGuest")
          return err(404, "not_found", "This is no longer available.");
        if (method === "PUT")
          defaultVelaSkins.set(id, (body as { defaultVelaSkinId: string }).defaultVelaSkinId);
        return json({ defaultVelaSkinId: defaultVelaSkins.get(id) ?? "" });
      }
      if (seg[2] === "recommendation-languages") {
        if (method === "PUT") {
          viewerRecommendationLanguages.set(id, (body as { languages: string[] }).languages);
        }
        return json({ languages: viewerRecommendationLanguages.get(id) ?? [] });
      }
      if (seg[2] === "metadata-language") {
        if (method === "PUT")
          viewerMetadataLanguages.set(id, (body as { language: string }).language);
        return json({ language: viewerMetadataLanguages.get(id) ?? "", serverLanguage: "en-US" });
      }
      if (seg[2] === "catalog-rules") {
        if (method === "PUT") viewerCatalogRules.set(id, body);
        const globalRules = [
          {
            name: "French films",
            action: "hide",
            mediaType: "movie",
            match: "all",
            scope: "discovery",
            rules: [{ field: "language", op: "is", value: "fr" }],
          },
        ];
        return json({
          policy: viewerCatalogRules.get(id) ?? {
            mode: "inherit",
            exclusions: [],
            visibilityDefault: "show",
            exemptions: [],
          },
          globalRules,
          globalDefault: "show",
          globalIDs: globalRules.map((_, i) => `mock-rule-${i}`),
        });
      }
      if (seg[2] === "quickconnect" && method === "POST") {
        const code = String((body as { code?: string } | null)?.code ?? "");
        if (code === "EXPIRED") return err(400, "expired", "code expired");
        if (code === "USEDUP") return err(400, "used", "code already used");
        if (!/^[A-HJ-NP-Z2-9]{6}$/.test(code)) return err(400, "invalid", "invalid code");
        return json({ ok: true, device: "Living Room Apple TV", app: "Jellyfin" });
      }
      if (seg[2] === "heart-watchlist") {
        if (method === "POST") state.heartWatchlist.set(id, (body as { enabled: boolean }).enabled);
        return json({ enabled: state.heartWatchlist.get(id) ?? false });
      }
      if (seg[2] === "favorites-mirror") {
        if (method === "POST")
          state.favoritesMirror.set(id, (body as { enabled: boolean }).enabled);
        return json({ enabled: state.favoritesMirror.get(id) ?? true });
      }
      if (!seg[2] && method === "GET") {
        const recent = pickTitles(`recent${id}`, 8).map((t, i) => ({
          title: card(t),
          at: new Date(Date.now() - (i * 19 + 2) * 3600_000).toISOString(),
          completed: i % 3 !== 1,
          progress: i % 3 === 1 ? 0.35 + (i % 4) * 0.1 : 1,
        }));
        const lifecycle = {
          ...(v.lifecycle ?? mockLifecycle(v)),
          ...(state.directoryAccounts.has(id) ? { source: "signInProvider", canMerge: false } : {}),
          paused: state.pausedViewers.has(id),
        };
        const accessStatus = v.isOwner
          ? "owner"
          : lifecycle.paused || (lifecycle.managedBy === "plex" && lifecycle.plexShared === false)
            ? "inactive"
            : (v.accessStatus ?? "active");
        return json({
          ...v,
          title: profileEdits.get(id)?.name ?? v.title,
          kidProfile: safetyPolicies.get(id)?.kidProfile === true,
          ageLimit: state.users.find((user) => user.id === id)?.maxContentRating || v.ageLimit,
          accessStatus,
          thumb: profileEdits.get(id)?.photo ?? avatarFor(v.title),
          lastActive: new Date(Date.now() - 3600_000).toISOString(),
          lifecycle,
          ...(v.lifecycle?.source === "dlnaGuest"
            ? {}
            : {
                profilePinRequired: profilePINs.has(id),
                defaultVelaSkinId: defaultVelaSkins.get(id) ?? "",
              }),
          recent: clearedProfileHistory.has(id) ? [] : recent,
        });
      }
      if (seg[2] === "taste" && !seg[3] && method === "GET") return json(taste(id));
      if (seg[2] === "taste" && seg[3] === "overrides" && method === "PUT") {
        state.overrides.set(id, (body as { overrides: TasteOverride[] }).overrides ?? []);
        return json(taste(id));
      }
      if (seg[2] === "refresh" && method === "POST") return new Response(null, { status: 204 });
      if (seg[2] === "plex-servers" && method === "GET") {
        const servers = (
          state as {
            plexServers?: {
              id: number;
              name: string;
              problem?: string;
              viewers?: {
                accountId: number;
                accountName: string;
                owner: boolean;
                userId: number;
                direction: number;
                interval: number;
                lastImport: number;
                lastSend: number;
                nextSync: number;
                problem: string;
                unmatched: number;
              }[];
            }[];
          }
        ).plexServers ?? [
          {
            id: 1,
            name: "Living room PMS",
            problem: "",
            viewers: [
              {
                accountId: 1,
                accountName: "owner",
                owner: true,
                userId: 1,
                direction: 3,
                interval: 10,
                lastImport: Math.floor(Date.now() / 1000) - 240,
                lastSend: Math.floor(Date.now() / 1000) - 240,
                nextSync: Math.floor(Date.now() / 1000) + 360,
                problem: "",
                unmatched: 1,
              },
            ],
          },
        ];
        return json(
          servers.flatMap((srv) =>
            (srv.viewers ?? [])
              .filter((m) => m.userId === id)
              .map((m) => ({
                serverId: srv.id,
                serverName: srv.name,
                accountId: m.accountId,
                accountName: m.accountName,
                owner: m.owner,
                direction: m.direction,
                interval: m.interval,
                lastImport: m.lastImport,
                lastSend: m.lastSend,
                nextSync: m.direction ? m.nextSync : 0,
                problem: m.problem || srv.problem || "",
                unmatched: m.unmatched,
              })),
          ),
        );
      }
      if (seg[2] === "trakt") {
        const configured = Boolean(
          state.config.trakt.enabled && state.config.trakt.clientId.trim(),
        );
        const cur = traktAccounts.get(id) ?? { connected: false };
        const portalUrl = "https://ether.example/ether/me";
        if (!seg[3] && method === "POST") {
          return json({ configured, ...cur, portalUrl });
        }
        if (seg[3] === "unmatched" && method === "GET") {
          return json((cur.progress?.unmatched ?? []).slice(Number(q.get("offset"))));
        }
        if (seg[3] === "device" && method === "POST") {
          if (!configured) return err(409, "not_configured", "Trakt is not configured");
          return json({
            configured: true,
            ...cur,
            status: "pending",
            portalUrl,
            device: {
              userCode: "TRKT-1234",
              verificationUrl: "https://trakt.tv/activate",
              expiresAt: new Date(Date.now() + 10 * 60_000).toISOString(),
              interval: 5,
            },
          });
        }
        if (seg[3] === "poll" && method === "POST") {
          if (!configured) return err(409, "not_configured", "Trakt is not configured");
          const progress: TraktProgress = {
            direction: "both",
            imported: 0,
            unmatchedCount: 0,
            checking: false,
            failed: false,
          };
          const next = { connected: true, username: v.username || "viewer", progress };
          traktAccounts.set(id, next);
          return json({ configured: true, ...next, status: "authorized", portalUrl });
        }
        if (cur.progress && seg[3] === "direction" && method === "PUT") {
          const direction = (body as { direction?: unknown })?.direction;
          if (direction !== "send" && direction !== "receive" && direction !== "both") {
            return err(400, "bad_request", "invalid sync direction");
          }
          cur.progress.direction = direction;
          return json({ configured, ...cur, portalUrl });
        }
        if (cur.progress && seg[3] === "check" && method === "POST") {
          if (cur.progress.direction !== "send") {
            cur.progress.lastCheck = new Date().toISOString();
            cur.progress.imported = 4;
            cur.progress.unmatchedCount = 2;
            cur.progress.unmatched = ["The Last Observatory", "Harbor Lights · S02E03"];
          }
          return json({ configured, ...cur, portalUrl });
        }
        if (seg[3] === "disconnect" && method === "POST") {
          traktAccounts.delete(id);
          return json({ configured, connected: false, portalUrl });
        }
      }
      if (seg[2] === "plex-watch") {
        const cur = plexWatch.get(id) ?? {
          connected: false,
          direction: 0,
          importInterval: 10,
          lastImport: 0,
          lastFullImport: 0,
          lastSend: 0,
          nextImport: 0,
          problem: "",
          needsReconnect: false,
          pending: 0,
          failed: 0,
          restricted: false,
          accountMatch: true,
        };
        const action = seg[3];
        const nowSec = Math.floor(Date.now() / 1000);
        if (!action && method === "GET") return json(cur);
        if (action === "pin" && !seg[4] && method === "POST") {
          const next = {
            ...cur,
            pinCode: "MOCK",
            pinUrl: "https://app.plex.tv/auth#?code=MOCK",
            accountMatch: true,
          };
          plexWatch.set(id, next);
          return json(next);
        }
        if (action === "pin" && seg[4] === "finish" && method === "POST") {
          if (v.plexId <= 0) {
            return err(
              409,
              "account_mismatch",
              "the Plex account that approved the code is not this viewer",
            );
          }
          const next = {
            ...cur,
            connected: true,
            username: v.username,
            plexId: v.plexId,
            pinCode: undefined,
            pinUrl: undefined,
            needsReconnect: false,
            problem: "",
            accountMatch: true,
          };
          plexWatch.set(id, next);
          return json(next);
        }
        if (!action && method === "PUT") {
          const b = body as { direction?: number; interval?: number };
          const next = {
            ...cur,
            direction: b?.direction ?? cur.direction,
            importInterval: b?.interval ?? cur.importInterval,
          };
          plexWatch.set(id, next);
          return json(next);
        }
        if (action === "disconnect" && method === "POST") {
          const next = {
            ...cur,
            connected: false,
            direction: 0,
            needsReconnect: false,
            problem: "",
            username: undefined,
          };
          plexWatch.set(id, next);
          return json(next);
        }
        if (action === "import" && method === "POST") {
          const next = { ...cur, lastImport: nowSec, lastFullImport: nowSec };
          plexWatch.set(id, next);
          return json(next);
        }
        if ((action === "retry" || action === "export") && method === "POST") {
          const next = { ...cur, pending: 0, failed: 0, lastSend: nowSec };
          plexWatch.set(id, next);
          return json(next);
        }
      }
    }
    // Per-viewer safety policy (Viewer › Limits). The preset's rating limit
    // is for the user record; the rest is the policy.
    if (seg[0] === "safety" && seg[1] === "policies") {
      if (seg[2] === "presets" && seg[3] === "kids" && method === "GET") {
        const age = url.searchParams.get("age");
        const rating = age === "preschool" ? "TV-Y" : age === "teens" ? "PG-13" : "PG";
        return json({
          maxContentRating: rating,
          bedtime: {
            time: age === "preschool" ? "19:00" : age === "teens" ? "22:00" : "20:00",
            wakeTime: "06:00",
            timezone: "",
          },
          blockedGenres: null,
          blockedKeywords: ["pornography", "erotic movie"],
          remoteDisabled: false,
          maxBitrateKbps: 0,
          allowedHours: null,
          timezone: "",
        });
      }
      const id = Number(seg[2]);
      if (Number.isFinite(id) && method === "GET") return json(safetyPolicies.get(id) ?? {});
      if (Number.isFinite(id) && method === "PUT") {
        safetyPolicies.set(id, (body ?? {}) as Record<string, unknown>);
        return json(safetyPolicies.get(id));
      }
    }
    if (seg[0] === "users" && seg[1] && /^\d+$/.test(seg[1])) {
      const id = Number(seg[1]);
      const target = VIEWERS.find((x) => x.id === id);
      const managed = target?.lifecycle?.managedBy === "plex";
      const plexManaged = () => err(409, "managed_by_plex", "This viewer is managed on plex.tv.");
      if (seg[2] === "pause" && method === "POST") {
        if (!target || state.removedViewers.has(id)) return err(404, "not_found", "no such viewer");
        if (target.isOwner) return err(403, "forbidden", "The owner cannot be paused.");
        state.pausedViewers.add(id);
        return json({ paused: true });
      }
      if (seg[2] === "resume" && method === "POST") {
        if (!target || state.removedViewers.has(id)) return err(404, "not_found", "no such viewer");
        if (target.isOwner) return err(403, "forbidden", "The owner cannot be paused.");
        state.pausedViewers.delete(id);
        return json({ paused: false });
      }
      if (seg[2] === "signout" && method === "POST") {
        if (!target || state.removedViewers.has(id)) return err(404, "not_found", "no such viewer");
        return json({ revoked: 2 });
      }
      if (seg[2] === "merge" && method === "POST") {
        const into = Number((body as { into?: number } | null)?.into ?? 0);
        const dest = VIEWERS.find((x) => x.id === into);
        if (!target || !dest || state.removedViewers.has(id) || into === id)
          return err(400, "invalid", "invalid merge");
        if (target.isOwner || dest.isOwner)
          return err(403, "forbidden", "The owner cannot be merged.");
        if (managed && dest.lifecycle?.managedBy === "plex")
          return err(409, "conflict", "Two Plex viewers cannot be merged.");
        if (managed) return plexManaged();
        state.pausedViewers.delete(id);
        state.removedViewers.add(id);
        return json({ merged: true, into });
      }
      if (seg[2] === "invite" && method === "POST") {
        if (!target || state.removedViewers.has(id)) return err(404, "not_found", "no such viewer");
        if (target.isOwner) return err(403, "forbidden", "The owner needs no invite.");
        return json({ url: "/ether/me#invite=mock-secret" });
      }
      if (!seg[2] && method === "GET") {
        const user = state.users.find((u) => u.id === id);
        if (!user || state.removedViewers.has(id)) return err(404, "not_found", "no such user");
        return json({
          user: {
            ...user,
            lifecycle: user.lifecycle
              ? { ...user.lifecycle, paused: state.pausedViewers.has(id) }
              : user.lifecycle,
          },
        });
      }
      if (!seg[2] && method === "DELETE") {
        if (!target || state.removedViewers.has(id)) return err(404, "not_found", "no such viewer");
        if (target.isOwner) return err(403, "forbidden", "The owner cannot be removed.");
        if (managed) return plexManaged();
        state.pausedViewers.delete(id);
        state.removedViewers.add(id);
        return json({ removed: true });
      }
    }
    // One viewer's Simkl account (Viewer › Limits).
    if (seg[0] === "simkl" && seg[1] && /^\d+$/.test(seg[1])) {
      const id = Number(seg[1]);
      const cur = simklAccounts.get(id) ?? { connected: false };
      if (seg[2] === "status" && method === "GET") return json(cur);
      if (seg[2] === "start" && method === "POST")
        return json({
          userCode: "ABCD-EFGH",
          verificationUri: "https://simkl.com/pin",
          verificationUriComplete: "https://simkl.com/pin?user_code=ABCD-EFGH",
          expiresAt: new Date(Date.now() + 15 * 60_000).toISOString(),
          interval: 5,
        });
      if (seg[2] === "poll" && method === "POST") {
        simklAccounts.set(id, { connected: true });
        return json({ status: "authorized" });
      }
      if (seg[2] === "sync" && method === "POST") {
        simklAccounts.set(id, { ...cur, lastSync: new Date().toISOString() });
        return json({ imported: 3, skipped: 0 });
      }
      if (seg[2] === "disconnect" && method === "POST") {
        simklAccounts.delete(id);
        return json({ ok: true });
      }
    }
    // One viewer's MDBList account (Viewer › Limits).
    if (seg[0] === "mdblist" && seg[1] && /^\d+$/.test(seg[1])) {
      const id = Number(seg[1]);
      const cur = mdblistAccounts.get(id) ?? { connected: false };
      if (seg[2] === "status" && method === "GET") return json(cur);
      if (seg[2] === "connect" && method === "POST") {
        mdblistAccounts.set(id, { connected: true });
        return json({ connected: true });
      }
      if (seg[2] === "sync" && method === "POST") {
        mdblistAccounts.set(id, { ...cur, lastSync: "cursor-1" });
        return json({ imported: 3, skipped: 0 });
      }
      if (seg[2] === "disconnect" && method === "POST") {
        mdblistAccounts.delete(id);
        return json({ ok: true });
      }
    }
    if (seg[0] === "users" && seg[1] && (method === "PATCH" || method === "PUT")) {
      const id = Number(seg[1]);
      const i = state.users.findIndex((u) => u.id === id);
      if (i < 0) return err(404, "not_found", "no such user");
      state.users[i] = { ...state.users[i]!, ...(body as Partial<EtherUser>) };
      return json({ user: state.users[i] });
    }
    if (seg[0] === "config" && seg[1] && method === "GET") {
      const key =
        seg[1] === "opensubtitles"
          ? "openSubtitles"
          : seg[1] === "plexservers"
            ? "plexServers"
            : seg[1] === "livetv"
              ? "liveTV"
              : seg[1];
      return json({
        section: key,
        value: (state.config as unknown as Record<string, unknown>)[key],
        ...(key === "usenet" && opts.hostedHealth
          ? {
              environment: {
                operatorReleaseHealthDefaults: { lookup: true, report: true, playEvents: false },
              },
            }
          : {}),
        ...(key === "clientIdentity" ? { defaultUserAgent: DEFAULT_USER_AGENT } : {}),
      });
    }
    if (seg[0] === "config" && seg[1] && (method === "PUT" || method === "PATCH")) {
      const key =
        seg[1] === "opensubtitles"
          ? "openSubtitles"
          : seg[1] === "plexservers"
            ? "plexServers"
            : seg[1] === "livetv"
              ? "liveTV"
              : seg[1];
      // Like the server: the body is merged onto the stored section.
      const prev = (state.config as unknown as Record<string, unknown>)[key];
      let value =
        prev &&
        typeof prev === "object" &&
        !Array.isArray(prev) &&
        body &&
        typeof body === "object" &&
        !Array.isArray(body)
          ? { ...(prev as Record<string, unknown>), ...(body as Record<string, unknown>) }
          : body;
      if (key === "cache" && (value as EtherConfig["cache"]).nasShare) {
        const cache = value as EtherConfig["cache"];
        const message =
          opts.nasError === "password"
            ? "The NAS rejected that username or password."
            : opts.nasError === "unreachable"
              ? "Can't reach the NAS at nas."
              : "";
        if (message) {
          return json(
            {
              error: {
                code: "validation",
                message: "configuration is invalid",
                fields: [{ field: "cache.nasShare", message }],
              },
            },
            400,
          );
        }
        if (cache.password) cache.password = "••••";
      }
      if (
        key === "cache" &&
        opts.windowsCache &&
        /^[zZ]:/.test((value as EtherConfig["cache"]).dir)
      ) {
        return json(
          {
            error: {
              code: "validation",
              message: "configuration is invalid",
              fields: [{ field: "cache.dir", message: windowsMappedCacheError }],
            },
          },
          400,
        );
      }
      if (
        key === "plex" &&
        body !== null &&
        typeof body === "object" &&
        !Array.isArray(body) &&
        (body as { claimed?: boolean }).claimed === false
      ) {
        value = { ...(value as Record<string, unknown>), token: "" };
      }
      if (key === "usenet") {
        const releaseHealth = (body as EtherConfig["usenet"] | null)?.releaseHealth;
        if (releaseHealth) {
          (value as EtherConfig["usenet"]).releaseHealth = {
            ...state.config.usenet.releaseHealth,
            ...releaseHealth,
          };
        }
      }
      if (key === "catalog" && value && typeof value === "object") {
        const catalog = value as Record<string, unknown>;
        const before = (prev ?? {}) as Record<string, unknown>;
        if (
          Number(catalog.minPopularity ?? 0) > Number(before.minPopularity ?? 0) ||
          Number(catalog.minVotes ?? 0) > Number(before.minVotes ?? 0)
        ) {
          mockRetier = { scanned: 0, total: 49000 };
        }
        for (const field of ["tmdbKey", "tvdbKey", "fanartKey"]) {
          if (catalog[field] && (body as Record<string, unknown>)?.[field]) catalog[field] = "••••";
        }
      }
      if (key === "llm" && value && typeof value === "object" && !Array.isArray(value)) {
        const llm = value as Record<string, unknown>;
        const wasBuiltIn = Boolean((prev as { builtIn?: boolean } | undefined)?.builtIn);
        const hasOwnerChat = [llm.provider, llm.baseUrl, llm.apiKey, llm.model].some(
          (v) => typeof v === "string" && v.trim() !== "",
        );
        if (wasBuiltIn && llm.enabled === true && !hasOwnerChat) {
          llm.builtIn = true;
        } else {
          delete llm.builtIn;
        }
      }
      if (key === "quality" && value && typeof value === "object" && !Array.isArray(value)) {
        const q = value as { rules?: { id?: string }[] | null };
        if (Array.isArray(q.rules)) {
          let seq = q.rules.length;
          q.rules = q.rules.map((r) =>
            r.id ? r : { ...r, id: `r_${(++seq).toString(36).padStart(8, "0")}` },
          );
        }
      }
      (state.config as unknown as Record<string, unknown>)[key] = value;
      return json({ section: key, value });
    }
    if (seg[0] === "cluster" && seg[1] === "join-tokens" && seg[2] && method === "DELETE") {
      if (!state.clustered) return err(409, "not_clustered", "clustering is not enabled");
      const id = decodeURIComponent(seg[2]);
      const i = state.joinTokens.findIndex((t) => t.id === id && !t.usedAt);
      if (i < 0) return err(404, "not_found", "no unused token with that id");
      state.joinTokens.splice(i, 1);
      return new Response(null, { status: 204 });
    }
    if (method === "POST" && seg[0] === "auth" && seg[1] === "pin" && seg.length === 3)
      return json({ done: true, token: "mock-owner-token" });
    if (method === "POST" && seg[0] === "plex" && seg[1] === "pin" && seg.length === 3)
      return json({ done: true });
    if (seg[0] === "maintenance") {
      if (method === "POST") {
        return json({ queued: true });
      }
      const day = 24 * 60 * 60 * 1000;
      const next = new Date();
      next.setHours(3, 0, 0, 0);
      if (+next <= Date.now()) next.setDate(next.getDate() + 1);
      return json({
        canRun: true,
        tasks: [
          "retention",
          "database",
          "media-cache",
          "collections",
          "catalogue",
          "backup",
          "vault",
          "ratings",
          "recommendations",
          "plugin-updates",
        ].map((id) => ({
          id,
          running: false,
          lastRun: new Date(+next - day + 60000).toISOString(),
          nextRun: next.toISOString(),
        })),
      });
    }
    if (seg.join("/") === "status/database/compact") {
      return json({
        value: {
          supported: true,
          incremental: false,
          databaseBytes: 1_103_679_488,
          reclaimableBytes: 0,
          needBytes: 1_372_114_944,
          diskFreeBytes: 58_090_143_744,
          tempNeedBytes: 1_372_114_944,
          tempFreeBytes: 58_090_143_744,
          estimateSeconds: 48,
          ready: true,
          running: method === "POST",
          ...(method === "POST" ? { started: new Date().toISOString() } : {}),
        },
      });
    }
    if (method === "POST" && seg.join("/") === "status/database/check") {
      // The check runs in the background; a click while it runs joins it.
      if (
        !opts.upgradingDatabase &&
        (databaseCheckEnds === undefined || Date.now() >= databaseCheckEnds)
      ) {
        databaseCheckEnds = Date.now() + 4_000;
        databaseCheckFailed = false;
      }
      return json({ value: dashboard().sections.database });
    }
    if (seg[0] === "status" && seg[1])
      return json({
        name: seg[1],
        value: (dashboard().sections as Record<string, unknown>)[seg[1]] ?? null,
      });
    if (seg[0] === "me") {
      const sub = seg.slice(1).join("/");
      if (method === "POST" && sub === "login") return json({ token: "viewer-grant" });
      if (method === "POST" && sub === "pin")
        return json({ handle: "pin1", code: "ABCD", authUrl: "https://plex.example/auth" });
      if (method === "POST" && sub === "pin/pin1")
        return json({ done: true, token: "viewer-grant" });
      if (method === "POST" && sub === "link/plex")
        return json({ handle: "link1", code: "ABCD", authUrl: "https://plex.example/auth" });
      if (method === "POST" && sub === "link/plex/link1") return json({ done: true });
      if (method === "GET" && sub === "") {
        const id = opts.household === "parent" ? 2 : 1;
        return json({
          id,
          username: "alice",
          title: profileEdits.get(id)?.name ?? (id === 2 ? "Sam Rivera" : "Alice"),
        });
      }
      if (method === "POST" && sub === "quickconnect") {
        const code = String((body as { code?: string } | null)?.code ?? "");
        if (code === "EXPIRED") return err(400, "expired", "code expired");
        if (code === "USEDUP") return err(400, "used", "code already used");
        if (!/^[A-HJ-NP-Z2-9]{6}$/.test(code)) return err(400, "invalid", "invalid code");
        return json({ ok: true, device: "Living Room Apple TV", app: "Jellyfin" });
      }
      if (method === "GET" && sub === "identities")
        return json({
          hasPassword: Boolean(portalLogin),
          identities: [
            { id: 1, provider: "plex", display: "alice" },
            ...(portalLogin ? [{ id: 2, provider: "local", display: portalLogin.username }] : []),
          ],
        });
      if (method === "GET" && sub === "devices")
        return json({
          devices: [
            {
              hash: "abc",
              surface: "jellyfin",
              client: "Apple TV",
              product: "Jellyfin",
              version: "1",
              lastUsed: Date.now(),
            },
          ],
        });
      if (sub === "favorite-episode-alert") return json({ enabled: false });
      if (method === "POST" && sub === "invite/redeem") return json({ token: "viewer-grant" });
      if (method === "POST" && sub === "password") {
        const { username, password, currentPassword } = body as {
          username: string;
          password: string;
          currentPassword?: string;
        };
        if (portalLogin && currentPassword !== portalLogin.password)
          return err(400, "current_password", "enter your current password");
        portalLogin = { username, password };
        return json({ ok: true });
      }
      if (method === "POST" && sub === "devices/revoke") return json({ ok: true });
    }
    if (seg[0] === "users" && seg[1] && seg[2] === "identities" && method === "GET") {
      const who = VIEWERS.find((x) => x.id === Number(seg[1]));
      const provider = who?.lifecycle?.managedBy === "plex" ? "plex" : "local";
      return json({
        identities: [{ id: 1, provider, display: who?.username ?? "owner" }],
      });
    }
    if (
      seg[0] === "users" &&
      seg[1] &&
      seg[2] === "devices" &&
      seg.length === 3 &&
      method === "GET"
    )
      return json({ devices: xtreamGrants.get(seg[1]!) ?? [] });
    if (seg[0] === "auth" && seg[1] === "lockouts" && seg[2] && method === "DELETE") {
      const key = decodeURIComponent(seg[2]);
      const before = state.lockouts.length;
      state.lockouts = state.lockouts.filter((item) => item.key !== key);
      return json({ ok: true, cleared: state.lockouts.length < before });
    }
    if (seg[0] === "users" && seg[2] === "devices" && seg[3] === "xtream" && method === "POST") {
      if (seg[4] === "reveal")
        return json({ available: true, username: "alice42", password: "k7m2-9qxr-4t" });
      return json({ ok: true });
    }
    if (seg[0] === "users" && seg[1] && seg[2] === "password" && method === "POST")
      return json({ ok: true });
    if (seg[0] === "users" && seg[1] && seg[2] === "devices" && seg[3] === "revoke") {
      const hash = (body as { hash?: string })?.hash;
      xtreamGrants.set(
        seg[1],
        (xtreamGrants.get(seg[1]) ?? []).filter((g) => g.hash !== hash),
      );
      return json({ ok: true });
    }
    const viewerHidden = /^\/viewers\/(\d+)\/not-interested(?:\/restore)?$/.exec(p);
    if (viewerHidden && (method === "GET" || method === "POST")) {
      if (method === "GET")
        return json({
          items: catalog
            .slice(3, 9)
            .filter((title) => !restoredHidden.has(`${viewerHidden[1]}:${title.key}`))
            .map((title) => ({
              handle: String(title.key),
              title: title.title,
              year: title.year,
              posterPath: undefined,
              poster: title.poster,
            })),
        });
      restoredHidden.add(`${viewerHidden[1]}:${(body as { handle: string }).handle}`);
      return json({ restored: true });
    }
    return err(404, "not_found", "no such API endpoint");
  }

  async function fetchImpl(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
    const req = input instanceof Request ? input : null;
    const url = new URL(req ? req.url : String(input), "http://localhost");
    const method = (init?.method ?? req?.method ?? "GET").toUpperCase();
    let body: unknown = undefined;
    const raw = init?.body ?? null;
    if (raw instanceof FormData) body = raw;
    if (typeof raw === "string" && raw) {
      try {
        body = JSON.parse(raw);
      } catch {
        body = raw;
      }
    }
    state.calls.push({
      method,
      path: url.pathname.replace(/^\/ether\/api/, "") + url.search,
      body,
    });
    if (opts.latencyMs)
      await new Promise((r) => setTimeout(r, opts.latencyMs! * (0.5 + Math.random())));
    if (init?.signal?.aborted) throw new DOMException("Aborted", "AbortError");
    const seg = url.pathname
      .replace(/^\/ether\/api/, "")
      .split("/")
      .filter(Boolean);
    const gate = ops.handle(
      method,
      seg,
      body,
      new Headers(init?.headers ?? req?.headers),
      url.searchParams,
    );
    if (gate === UNREACHABLE) throw new TypeError("Failed to fetch");
    if (gate) return json(gate.body, gate.status);
    if (seg[0] === "admin" && seg[1] === "prerolls") return prerolls(url, init);
    const page = pagesMock.handle(method, seg, body, new Headers(init?.headers ?? req?.headers));
    if (page) return json(page.body, page.status);
    return handle(method, url, body);
  }

  return {
    fetch: fetchImpl,
    state,
    catalog,
    evaluate,
    releaseConsole,
    sites,
    velaBranding,
  };
}

export type FakeServer = ReturnType<typeof createFakeServer>;
export type { TitleCard };

const MOCK_LLM_PROVIDERS: LLMProvider[] = [
  {
    id: "anthropic",
    label: "Anthropic — Claude",
    api: "anthropic",
    baseUrl: "https://api.anthropic.com/v1",
    needsKey: true,
    local: false,
    requiresBaseUrl: false,
    keyHint: "sk-ant-…",
  },
  {
    id: "openai",
    label: "OpenAI — GPT",
    api: "openai",
    baseUrl: "https://api.openai.com/v1",
    needsKey: true,
    local: false,
    requiresBaseUrl: false,
    keyHint: "sk-…",
  },
  {
    id: "openrouter",
    label: "OpenRouter — any model, one key",
    api: "openai",
    baseUrl: "https://openrouter.ai/api/v1",
    needsKey: true,
    local: false,
    requiresBaseUrl: false,
    keyHint: "sk-or-…",
    modelHint: "Models are vendor/model slugs, e.g. openai/gpt-4o.",
  },
  {
    id: "aimlapi",
    label: "AI/ML API",
    api: "openai",
    baseUrl: "https://api.aimlapi.com/v1",
    needsKey: true,
    local: false,
    requiresBaseUrl: false,
  },
  {
    id: "ollama",
    label: "Ollama — on your network",
    api: "openai",
    baseUrl: "http://localhost:11434/v1",
    needsKey: false,
    local: true,
    requiresBaseUrl: false,
    keyHint: "Not needed",
  },
  {
    id: "custom",
    label: "Custom (OpenAI-compatible)",
    api: "openai",
    baseUrl: "",
    needsKey: false,
    local: true,
    requiresBaseUrl: true,
    keyHint: "Your provider API key",
  },
];

const MOCK_LLM_MODELS: Record<string, { id: string; label?: string }[]> = {
  aimlapi: [
    { id: "openai/gpt-5-2025-08-07", label: "GPT-5" },
    { id: "openai/gpt-5-mini-2025-08-07", label: "GPT-5 Mini" },
  ],
  anthropic: [
    { id: "claude-haiku-5-5", label: "Claude Haiku 5.5" },
    { id: "claude-opus-5-5", label: "Claude Opus 5.5" },
    { id: "claude-sonnet-5-5", label: "Claude Sonnet 5.5" },
  ],
  openai: [{ id: "gpt-4o" }, { id: "gpt-4o-mini" }, { id: "o4-mini" }],
  openrouter: [
    { id: "anthropic/claude-sonnet-5-5", label: "Anthropic: Claude Sonnet 5.5" },
    { id: "openai/gpt-4o", label: "OpenAI: GPT-4o" },
  ],
};
/** Plausible, gently moving machine load for the Overview. */
function mockSystemLoad(now: number): SystemLoad {
  const step = 2_000;
  const wave = (t: number, period: number, lo: number, hi: number) =>
    lo + ((Math.sin((t / period) * Math.PI * 2) + 1) / 2) * (hi - lo);
  const history: LoadSample[] = Array.from({ length: 150 }, (_, i) => {
    const t = now - (149 - i) * step;
    return {
      at: new Date(t).toISOString(),
      cpu: wave(t, 90_000, 8, 42),
      memTotal: 24 * 2 ** 30,
      memUsed: wave(t, 240_000, 9.1, 10.4) * 2 ** 30,
      netRxBps: wave(t, 60_000, 1.5e6, 9e6),
      netTxBps: wave(t, 75_000, 0.8e6, 4.5e6),
      procCpu: wave(t, 90_000, 2, 14),
      procRss: 412 * 2 ** 20,
      gpu: wave(t, 50_000, 5, 38),
    };
  });
  return {
    cores: 12,
    memTotal: 24 * 2 ** 30,
    swapUsed: 0,
    swapTotal: 0,
    load: [1.84, 1.62, 1.4],
    intervalSeconds: 2,
    current: history.at(-1),
    history,
    gpus: [
      {
        name: "NVIDIA GeForce RTX 4080",
        util: history.at(-1)!.gpu,
        encoder: 18,
        decoder: 11,
        memUsed: 2.1 * 2 ** 30,
        memTotal: 16 * 2 ** 30,
      },
    ],
  };
}
