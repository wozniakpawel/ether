import { Plug } from "lucide-react";
import { librariesApi } from "../libraries/api";
import { SourceIcon, catalogueGroups } from "../libraries/CatalogueSources";
import { useStreamEvent } from "../../lib/stream";
import { isPluginDescriptor, setPluginEnabled, textOf, useRegistry } from "../../lib/extend";
import { InstalledPluginDrawer } from "../plugins/InstalledPluginDrawer";
import { ArrIntegrations, ArrRemovalNotice, useArrIntegrations } from "./ArrIntegrations";
import { SubtitleCheck } from "./SubtitleCheck";
import { IntegrationSetupFooter } from "../../components/IntegrationSetupFooter";
import { Badge, Button, SettingsSection, Spinner, Switch, toast } from "@braedonsaunders/appkit-ui";
import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { useNavigate, useParams, useSearchParams } from "react-router-dom";
import { useApp } from "../../app-context";
import { IntegrationTab } from "../../components/IntegrationTab";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, MutationError } from "../../components/feedback";
import { TestButton, type TestState } from "../../components/fields";
import { IntegrationGroup } from "../../components/IntegrationGroup";
import { IntegrationFilter } from "../../components/integrationFilter";
import { IntegrationAppCard } from "../../components/IntegrationAppCard";
import { secretConfigured } from "../../components/IntegrationAccount";
import { IntegrationMark } from "../../components/integration-brands";
import { PluginIcon } from "../../components/PluginIcon";
import type { PluginSummary } from "../plugins/types";
import { useOwnerViewerPath } from "../../components/pickers";
import { SaveBar } from "../../components/SaveBar";
import { localized, t, tn } from "../../i18n";
import { api, apiFetch, ApiError, errorMessage, type TestFn } from "../../lib/api";
import { useAsync, useInterval } from "../../lib/hooks";
import type { EtherConfig, LLMHealth } from "../../lib/types";
import { MetadataAttribution, MetadataCatalogue } from "./MetadataCatalogue";
import {
  builtinMetadataSources,
  metadataSourcesOverview,
  type MetadataEndpoints,
} from "../../lib/metadataSources";
import { TmdbCatalogueSettings } from "./TmdbCatalogueSettings";
import { NewReleasesSettings } from "../libraries/browser/NewReleasesSettings";
import type { AvailabilityConfig } from "../../lib/types";
import { OwnerPosters } from "./OwnerPosters";
import { MediuxIntegration } from "./MediuxIntegration";
import { PosterAccounts } from "./PosterAccounts";
import { RatingSources, type RatingSettings } from "../metadata/Ratings";
import { SimklSettings } from "./SimklIntegration";
import { MDBListSettings } from "./MDBListIntegration";
import { MediaServers, serverTypes, type ServerType } from "./MediaServers";
import { PlexServersManager, PlexServersCard, usePlexServers } from "./PlexServers";
import {
  ContentIntegrationCards,
  ContentIntegrationPanel,
  contentServiceTab,
  groupContentIntegrations,
  type ContentService,
} from "./ContentIntegrations";
import { LanguageFeatures } from "./LanguageFeatures";
import { LanguageModelHealth, languageModelStatus } from "./LanguageModelHealth";
import { languageModelReady, LanguageModelSettings } from "./LanguageModel";
import {
  asObj,
  CollapsibleGroup,
  environmentLockNote,
  GenericFields,
  SchemaField,
  type FieldGroup,
} from "./SchemaForm";
import * as S from "./schema";

type Obj = Record<string, unknown>;

export type ServiceTab =
  | "posterflow"
  | "tvdb"
  | "fanart"
  | "radarr"
  | "sonarr"
  | "postersplus"
  | "xrdb"
  | "betterposters"
  | "rpdb"
  | "custom"
  | "overview"
  | "tmdb"
  | "trakt"
  | "simkl"
  | "mdblist"
  | "plexservers"
  | "llm"
  | "opensubtitles"
  | "subdl"
  | "subsource"
  | "napisy24"
  | "napiprojekt"
  | "ratings"
  | "introdb"
  | "remuxdb";

const BUILTIN_SUBTITLES = [
  "opensubtitles",
  "subdl",
  "subsource",
  "napisy24",
  "napiprojekt",
] as const;

const TAB_ORDER: ServiceTab[] = [
  "overview",
  "postersplus",
  "xrdb",
  "betterposters",
  "rpdb",
  "custom",
  "tmdb",
  "tvdb",
  "fanart",
  "trakt",
  "simkl",
  "mdblist",
  "plexservers",
  "posterflow",
  "radarr",
  "sonarr",
  "llm",
  "opensubtitles",
  "subdl",
  "subsource",
  "napisy24",
  "napiprojekt",
  "ratings",
  "introdb",
  "remuxdb",
];

/** Overview plus every enabled integration. A disabled URL does not grow a tab. */
export function integrationTabs(
  enabled: Partial<Record<ServiceTab, boolean>>,
  plugins: { key: string; label: string }[] = [],
): { key: string; label: string }[] {
  const labels: Record<ServiceTab, string> = {
    posterflow: "PosterFlow",
    tvdb: "TheTVDB",
    fanart: "Fanart.tv",
    radarr: "Radarr",
    sonarr: "Sonarr",
    postersplus: "PostersPlus",
    xrdb: "XRDB",
    betterposters: "BetterPosters",
    rpdb: "RPDB",
    custom: t("Custom posters"),
    overview: t("Overview"),
    tmdb: "TMDB",
    trakt: "Trakt",
    simkl: "Simkl",
    mdblist: "MDBList",
    plexservers: t("Media servers"),
    llm: t("Language model"),
    opensubtitles: "OpenSubtitles",
    subdl: "SubDL",
    subsource: "SubSource",
    napisy24: "Napisy24",
    napiprojekt: "NapiProjekt",
    ratings: t("OMDb and MDBList"),
    introdb: "TheIntroDB",
    remuxdb: "RemuxDB",
  };
  const rest = [
    ...TAB_ORDER.filter((key) => key !== "overview" && (key === "plexservers" || enabled[key])).map(
      (key) => ({
        key,
        label: labels[key],
      }),
    ),
    ...plugins,
  ].sort((a, b) => a.label.localeCompare(b.label, undefined, { sensitivity: "base" }));
  return [{ key: "overview", label: labels.overview }, ...rest];
}

interface Service {
  tab: Exclude<ServiceTab, "overview" | "ratings">;
  configKey:
    | "plexServers"
    | "trakt"
    | "simkl"
    | "mdblist"
    | "llm"
    | "openSubtitles"
    | "subdl"
    | "subsource"
    | "napisy24"
    | "napiprojekt"
    | "markers"
    | "remuxdb";
  endpoint: string;
  /** Boolean this card's switch writes. Omitted fields stay stored. */
  flag: "enabled" | "theIntroDb";
  label: string;
  groups: FieldGroup[];
  form?: (props: {
    value: Obj;
    saved: Obj | undefined;
    onChange: (next: Obj) => void;
    errors: Record<string, string>;
    footer: ReactNode;
    endpoints?: MetadataEndpoints;
  }) => ReactNode;
  testLabel?: string;
  test?: (value: Obj) => ReturnType<TestFn>;
  /** The overview switch is the only setup control; diagnostics live on the enabled tab. */
  switchOnly?: boolean;
  /** Why enabling must wait. The switch stays off and the setup drawer opens. */
  blockEnable?: (value: Obj) => string | null;
  /** Field the server requires before this integration may be enabled. */
  requiredField?: "clientId" | "model";
}

const SERVICES: Service[] = localized(() => [
  {
    tab: "plexservers",
    configKey: "plexServers",
    endpoint: "plexservers",
    flag: "enabled",
    label: t("Plex Media Server Sync"),
    groups: [],
  },
  {
    tab: "trakt",
    configKey: "trakt",
    endpoint: "trakt",
    flag: "enabled",
    label: "Trakt",
    groups: S.TRAKT,
    testLabel: t("Test Trakt"),
    test: (v) => api.testTrakt(v as EtherConfig["trakt"]),
    blockEnable: (v) => (String(v.clientId ?? "").trim() ? null : t("Needs a client ID")),
    requiredField: "clientId",
  },
  {
    tab: "simkl",
    configKey: "simkl",
    endpoint: "simkl",
    flag: "enabled",
    label: "Simkl",
    groups: [],
    form: ({ value, onChange, errors, footer }) => (
      <SimklSettings value={value} onChange={onChange} errors={errors} footer={footer} />
    ),
    blockEnable: (v) => (String(v.clientId ?? "").trim() ? null : t("Needs a client ID")),
    requiredField: "clientId",
  },
  {
    tab: "mdblist",
    configKey: "mdblist",
    endpoint: "mdblist",
    flag: "enabled",
    label: "MDBList",
    groups: [],
    form: ({ footer, endpoints }) => (
      <MDBListSettings footer={footer} customEndpoint={endpoints?.mdblist} />
    ),
  },
  {
    tab: "llm",
    configKey: "llm",
    endpoint: "llm",
    flag: "enabled",
    label: t("Language model"),
    groups: [],
    form: ({ value, saved, onChange, errors, footer }) => (
      <LanguageModelSettings
        value={value as unknown as EtherConfig["llm"]}
        saved={saved as unknown as EtherConfig["llm"] | undefined}
        onChange={(next) => onChange(next as unknown as Obj)}
        errors={errors}
        footer={footer}
      />
    ),
    testLabel: t("Test endpoint"),
    test: (v) => api.testLLM(v as EtherConfig["llm"]),
    blockEnable: (v) =>
      v.builtIn === true || String(v.model ?? "").trim() ? null : t("Needs a model"),
    requiredField: "model",
  },
  {
    tab: "opensubtitles",
    configKey: "openSubtitles",
    endpoint: "opensubtitles",
    flag: "enabled",
    label: "OpenSubtitles",
    groups: S.OPENSUBTITLES,
    testLabel: t("Test OpenSubtitles"),
    test: (v) => api.testOpenSubtitles(v as EtherConfig["openSubtitles"]),
  },
  {
    tab: "subdl",
    configKey: "subdl",
    endpoint: "subdl",
    flag: "enabled",
    label: "SubDL",
    groups: S.SUBDL,
    testLabel: t("Test SubDL"),
    test: (v) => api.testSubDL(v as EtherConfig["subdl"]),
  },
  {
    tab: "subsource",
    configKey: "subsource",
    endpoint: "subsource",
    flag: "enabled",
    label: "SubSource",
    groups: S.SUBSOURCE,
    testLabel: t("Test SubSource"),
    test: (v) => api.testSubSource(v as EtherConfig["subsource"]),
  },
  {
    tab: "napisy24",
    configKey: "napisy24",
    endpoint: "napisy24",
    flag: "enabled",
    label: "Napisy24",
    groups: S.NAPISY24,
    switchOnly: true,
    testLabel: t("Test Napisy24"),
    test: () => api.testNapisy24(),
  },
  {
    tab: "napiprojekt",
    configKey: "napiprojekt",
    endpoint: "napiprojekt",
    flag: "enabled",
    label: "NapiProjekt",
    groups: S.NAPIPROJEKT,
    switchOnly: true,
    testLabel: t("Test NapiProjekt"),
    test: () => api.testNapiProjekt(),
  },
  {
    tab: "introdb",
    configKey: "markers",
    endpoint: "markers",
    flag: "theIntroDb",
    label: "TheIntroDB",
    groups: S.MARKERS,
    testLabel: t("Test TheIntroDB"),
    test: (v) => api.testIntroDB(String(v.apiKey ?? "")),
  },
  {
    tab: "remuxdb",
    configKey: "remuxdb",
    endpoint: "remuxdb",
    flag: "enabled",
    label: "RemuxDB",
    groups: S.REMUXDB,
  },
]);

function sectionBases(stored: Record<string, Obj> | null): Record<string, string> {
  if (!stored) return {};
  return Object.fromEntries(
    Object.entries(stored).map(([key, value]) => [key, JSON.stringify(value)]),
  );
}

/**
 * Per-section draft. A saved update adopts only sections whose draft still
 * matched the previous save, so toggling one integration cannot wipe edits
 * on another. This is not a change to the shared useDraft hook.
 */
function useSectionDrafts(stored: Record<string, Obj> | null) {
  const storedKey = useMemo(() => JSON.stringify(stored ?? null), [stored]);
  const [adopted, setAdopted] = useState(storedKey);
  const [bases, setBases] = useState(() => sectionBases(stored));
  const [draft, setDraft] = useState<Record<string, Obj> | null>(() =>
    stored ? structuredClone(stored) : null,
  );
  if (adopted !== storedKey) {
    const next = (() => {
      if (!stored) return null;
      if (!draft) return structuredClone(stored);
      const reconciled: Record<string, Obj> = {};
      for (const [key, value] of Object.entries(stored)) {
        const now = JSON.stringify(draft[key] ?? null);
        if (bases[key] === undefined || now === bases[key])
          reconciled[key] = structuredClone(value);
        else reconciled[key] = draft[key]!;
      }
      return reconciled;
    })();
    setAdopted(storedKey);
    setBases(sectionBases(stored));
    setDraft(next);
  }
  const dirty = draft !== null && JSON.stringify(draft) !== storedKey;
  const reset = useCallback(() => {
    setDraft(stored ? structuredClone(stored) : null);
    setBases(sectionBases(stored));
    // storedKey stands in for the stored snapshot.
  }, [storedKey]);
  return { draft, setDraft, dirty, reset };
}

function flagOf(value: Obj | undefined, flag: Service["flag"]) {
  return value?.[flag] === true;
}

/** One persistence tail. A save that started first cannot finish over a later toggle. */
function useExclusive() {
  const tail = useRef(Promise.resolve());
  const depth = useRef(0);
  const [locked, setLocked] = useState(false);
  const enqueue = useCallback(<T,>(task: () => Promise<T>): Promise<T> => {
    depth.current += 1;
    setLocked(true);
    const run = tail.current.then(task, task);
    const finish = () => {
      depth.current -= 1;
      if (depth.current === 0) setLocked(false);
    };
    tail.current = run.then(finish, finish);
    return run;
  }, []);
  return { locked, enqueue };
}

function textField(section: Obj, key: string, fallback: string): string {
  const value = section[key];
  return typeof value === "string" ? value : fallback;
}

/** Speech-to-text is a separate endpoint from the chat model. */
function speechToTextReady(section: Obj | undefined): boolean {
  if (!section) return false;
  return (
    textField(section, "speechBaseUrl", "").trim() !== "" &&
    textField(section, "speechModel", "").trim() !== ""
  );
}

function boolField(section: Obj, key: string, fallback: boolean): boolean {
  const value = section[key];
  return typeof value === "boolean" ? value : fallback;
}

/** Overlay a saved section onto the loaded config. Missing fields keep the loaded values. */
function mergeSection(
  base: EtherConfig,
  key: Service["configKey"] | "catalog" | "availability",
  section: Obj,
): EtherConfig {
  switch (key) {
    case "plexServers":
      return {
        ...base,
        plexServers: { enabled: boolField(section, "enabled", base.plexServers?.enabled ?? true) },
      };
    case "trakt":
      return {
        ...base,
        trakt: {
          enabled: boolField(section, "enabled", base.trakt.enabled),
          clientId: textField(section, "clientId", base.trakt.clientId),
          clientSecret: textField(section, "clientSecret", base.trakt.clientSecret),
        },
      };
    case "simkl": {
      const prev = base.simkl ?? {
        enabled: false,
        clientId: "",
        clientSecret: "",
      };
      return {
        ...base,
        simkl: {
          enabled: boolField(section, "enabled", prev.enabled),
          clientId: textField(section, "clientId", prev.clientId),
          clientSecret: textField(section, "clientSecret", prev.clientSecret),
        },
      };
    }
    case "mdblist":
      return {
        ...base,
        mdblist: { enabled: boolField(section, "enabled", base.mdblist?.enabled ?? false) },
      };
    case "llm": {
      const builtIn = section.builtIn === true;
      return {
        ...base,
        llm: {
          enabled: boolField(section, "enabled", base.llm.enabled),
          provider: textField(section, "provider", base.llm.provider),
          baseUrl: textField(section, "baseUrl", base.llm.baseUrl),
          apiKey: textField(section, "apiKey", base.llm.apiKey),
          model: textField(section, "model", base.llm.model),
          answerTokens:
            typeof section.answerTokens === "number"
              ? section.answerTokens
              : (base.llm.answerTokens ?? 0),
          ...(builtIn ? { builtIn: true } : {}),
          speechBaseUrl: textField(section, "speechBaseUrl", base.llm.speechBaseUrl ?? ""),
          speechApiKey: textField(section, "speechApiKey", base.llm.speechApiKey ?? ""),
          speechModel: textField(section, "speechModel", base.llm.speechModel ?? ""),
        },
      };
    }
    case "openSubtitles":
      return {
        ...base,
        openSubtitles: {
          enabled: boolField(section, "enabled", base.openSubtitles.enabled),
          apiKey: textField(section, "apiKey", base.openSubtitles.apiKey),
          username: textField(section, "username", base.openSubtitles.username),
          password: textField(section, "password", base.openSubtitles.password),
          automaticPreferred: boolField(
            section,
            "automaticPreferred",
            base.openSubtitles.automaticPreferred ?? false,
          ),
        },
      };
    case "subdl":
      return {
        ...base,
        subdl: {
          enabled: boolField(section, "enabled", base.subdl?.enabled ?? false),
          apiKey: textField(section, "apiKey", base.subdl?.apiKey ?? ""),
        },
      };
    case "subsource":
      return {
        ...base,
        subsource: {
          enabled: boolField(section, "enabled", base.subsource?.enabled ?? false),
          apiKey: textField(section, "apiKey", base.subsource?.apiKey ?? ""),
        },
      };
    case "napisy24":
      return {
        ...base,
        napisy24: {
          enabled: boolField(section, "enabled", base.napisy24?.enabled ?? false),
        },
      };
    case "napiprojekt":
      return {
        ...base,
        napiprojekt: {
          enabled: boolField(section, "enabled", base.napiprojekt?.enabled ?? false),
        },
      };
    case "markers": {
      const prev = base.markers ?? { theIntroDb: false, apiKey: "" };
      return {
        ...base,
        markers: {
          ...prev,
          theIntroDb: boolField(section, "theIntroDb", prev.theIntroDb),
          apiKey: textField(section, "apiKey", prev.apiKey),
        },
      };
    }
    case "remuxdb": {
      const prev = base.remuxdb ?? { enabled: false, baseUrl: "" };
      return {
        ...base,
        remuxdb: {
          enabled: boolField(section, "enabled", prev.enabled),
          baseUrl: textField(section, "baseUrl", prev.baseUrl ?? ""),
        },
      };
    }
    case "availability":
      return {
        ...base,
        availability: { ...base.availability, ...section } as unknown as AvailabilityConfig,
      };
    case "catalog":
      return {
        ...base,
        catalog: {
          ...base.catalog,
          ...section,
          tmdbKey: textField(section, "tmdbKey", base.catalog.tmdbKey),
        },
      };
  }
}

/** On, off, or switched on but missing what it needs. */
function switchStatus(enabled: boolean, ready: boolean, missing: string) {
  if (!enabled) return <Badge variant="secondary">{t("Off")}</Badge>;
  return ready ? (
    <Badge variant="success">{t("On")}</Badge>
  ) : (
    <Badge variant="warning">{missing}</Badge>
  );
}

/**
 * Integrations overview and one configuration tab per enabled service.
 * Card switches persist the enable flag. A dirty form keeps its other unsaved
 * fields; turning it off stores only the flag. Tabs and card status follow the
 * saved flag. Forms share one draft, reconciled per section.
 */
export function ConnectedServices({
  tab,
  onEnabled,
  query = "",
}: {
  tab: string;
  /** Live filter for the Overview cards. */
  query?: string;
  /** Enabled flags only. The page derives translated labels while rendering. */
  onEnabled: (tabs: ReturnType<typeof integrationTabs>) => void;
}) {
  const { boot, refreshDashboard } = useApp();
  const navigate = useNavigate();
  const ownerPath = useOwnerViewerPath();
  const { tab: requested } = useParams();
  const [serverSearch, setServerSearch] = useSearchParams();
  const requestedServer = serverSearch.get("type");
  const serverType =
    requestedServer && Object.hasOwn(serverTypes, requestedServer)
      ? (requestedServer as ServerType)
      : "plex";
  const config = useAsync(() => api.getConfig(), []);
  const ratings = useAsync(() => apiFetch<RatingSettings>("/discovery/ratings/settings"), []);
  const cfg = config.data;
  const showLLMHealth = Boolean(cfg?.llm?.enabled && (tab === "llm" || tab === "overview"));
  const llmHealth = useAsync(
    async (signal) =>
      showLLMHealth
        ? { config: cfg?.llm, health: await apiFetch<LLMHealth>("/llm/health", { signal }) }
        : undefined,
    [cfg?.llm, showLLMHealth, tab],
  );
  const reloadLLMHealth = llmHealth.reload;
  useInterval(() => void reloadLLMHealth(), showLLMHealth ? 15000 : null);
  const modelHealth =
    !llmHealth.error && llmHealth.data?.config === cfg?.llm ? llmHealth.data?.health : undefined;
  const aiStatus = languageModelStatus(cfg?.llm, modelHealth, Boolean(llmHealth.error));
  const sources = useAsync(metadataSourcesOverview, []);
  const metadataList = sources.data?.sources;
  const metadataEndpoints = sources.data?.endpoints;
  const tmdb = metadataList?.find((source) => source.id === "tmdb");
  const tvdb = metadataList?.find((source) => source.id === "tvdb");
  const fanart = metadataList?.find((source) => source.id === "fanart");
  // i18n: memo holds no copy — only stable config keys and stored values.
  const stored = useMemo(() => {
    if (!cfg) return null;
    const raw = cfg as unknown as Obj;
    return {
      ...Object.fromEntries(SERVICES.map((s) => [s.configKey, asObj(raw[s.configKey])])),
      catalog: asObj(cfg.catalog),
      availability: asObj(cfg.availability),
    } as Record<string, Obj>;
  }, [cfg]);
  const { draft, setDraft, dirty, reset } = useSectionDrafts(stored);
  const [plexSetup, setPlexSetup] = useState(false);
  const [ratingsSetup, setRatingsSetup] = useState(false);
  const [posterFlags, setPosterFlags] = useState<Record<string, boolean>>({});
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [error, setError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const [tests, setTests] = useState<Record<string, TestState>>({});
  const [busyId, setBusyId] = useState<string | null>(null);
  const [visited, setVisited] = useState<Set<string>>(() => new Set([tab]));
  const [sectionSetup, setSectionSetup] = useState<{
    service: Service;
    draft: Obj;
    errors: Record<string, string>;
    failure: unknown;
  } | null>(null);
  const { locked, enqueue } = useExclusive();
  const model = useRef({
    draft: null as Record<string, Obj> | null,
    stored: null as Record<string, Obj> | null,
    ratings: undefined as RatingSettings | undefined,
    tab,
  });
  model.current.draft = draft;
  model.current.stored = stored;
  model.current.ratings = ratings.data;
  model.current.tab = tab;

  useEffect(() => {
    setVisited((current) => (current.has(tab) ? current : new Set(current).add(tab)));
  }, [tab]);

  const catalogue = useAsync(
    (signal) => librariesApi.catalogueSources(signal, { includeDisabled: true }),
    [],
  );
  const installed = useAsync(
    (signal) => apiFetch<{ plugins: PluginSummary[] }>("/plugins", { signal }),
    [],
  );
  const registry = useRegistry("subtitleProvider");
  const arr = useArrIntegrations();
  const plexServers = usePlexServers();
  const [posterFlowEnabled, setPosterFlowEnabled] = useState(false);
  const [pluginBusy, setPluginBusy] = useState<string | null>(null);
  const [checkingSubtitles, setCheckingSubtitles] = useState<{ id: string; name: string } | null>(
    null,
  );
  useEffect(() => setCheckingSubtitles(null), [tab]);
  const reloadPlugins = () => {
    void installed.reload();
    void catalogue.reload();
  };
  useStreamEvent("plugins.changed", reloadPlugins);
  const contentServices = (catalogue.data ?? []).filter(
    (source): source is ContentService => !!source.service,
  );
  useInterval(
    () => void catalogue.reload(),
    contentServices.some((source) => source.enabled && source.health === "loading") ? 5000 : null,
  );
  const { displayedContentServices, plainPluginSources } = groupContentIntegrations(
    catalogue.data ?? [],
  );
  const cataloguePlugins = catalogueGroups(plainPluginSources);
  const descriptors = registry.descriptors.filter(isPluginDescriptor);
  const subtitlePlugins = (installed.data?.plugins ?? []).flatMap((plugin) => {
    const descriptor = descriptors.find((provider) => provider.owner === plugin.id);
    const role = plugin.roles?.find((entry) => entry.role === "subtitles");
    if (!descriptor && !role && !plugin.capabilities?.includes("subtitles")) return [];
    const label = textOf(descriptor?.label) || plugin.name;
    const name = SERVICES.find((service) => service.tab === subtitleBrand(label))?.label ?? label;
    return [
      {
        ...plugin,
        name,
        icon: descriptor?.icon || plugin.icon,
        enabled: plugin.enabled && (role?.on ?? true),
      },
    ];
  });
  const subtitlesByBrand = new Map<string, (typeof subtitlePlugins)[number]>();
  for (const plugin of subtitlePlugins) {
    const key = BUILTIN_SUBTITLES.find((id) => id === subtitleBrand(plugin.name)) ?? plugin.id;
    const existing = subtitlesByBrand.get(key);
    if (!existing || (!existing.enabled && plugin.enabled)) subtitlesByBrand.set(key, plugin);
  }
  const distinctSubtitlePlugins = [...subtitlesByBrand.values()];

  const builtinSubtitles = BUILTIN_SUBTITLES.filter(
    (id) =>
      flagOf(stored?.[SERVICES.find((service) => service.tab === id)!.configKey], "enabled") ||
      !distinctSubtitlePlugins.some((plugin) => subtitleBrand(plugin.name) === id),
  );
  const visibleSubtitlePlugins = distinctSubtitlePlugins.filter(
    (plugin) => !builtinSubtitles.some((id) => id === subtitleBrand(plugin.name)),
  );

  const pluginTabs = [
    ...displayedContentServices
      .filter((source) => source.service.configured)
      .map((source) => ({ key: contentServiceTab(source.id), label: source.name })),
    ...cataloguePlugins
      .filter((plugin) => plugin.enabled)
      .map((plugin) => ({
        key: catalogueTab(plugin.id),
        label: plugin.name,
      })),
    ...visibleSubtitlePlugins
      .filter((plugin) => plugin.enabled)
      .map((plugin) => ({
        key: subtitleTab(plugin.id),
        label: plugin.name,
      })),
  ];
  const enabled: Partial<Record<ServiceTab, boolean>> = {
    ...posterFlags,
    tmdb: !!stored && stored.catalog?.tmdbDisabled !== true,
    tvdb:
      tvdb?.keySource === "environment" ||
      (!!stored &&
        stored.catalog?.tvdbDisabled !== true &&
        (secretConfigured(stored.catalog?.tvdbKey) ||
          !!tvdb?.hasDefault ||
          (!!tvdb?.bundled && stored.catalog?.tvdbBuiltIn === true))),
    fanart:
      fanart?.keySource === "environment" ||
      (!!stored &&
        stored.catalog?.fanartDisabled !== true &&
        secretConfigured(stored.catalog?.fanartKey)),
    ratings: ratings.data?.enabled,
    posterflow: posterFlowEnabled,
    ...arr.enabled,
  };
  for (const service of SERVICES)
    enabled[service.tab] = flagOf(stored?.[service.configKey], service.flag);
  enabled.plexservers = enabled.plexservers && !!plexServers.data?.length;
  for (const id of BUILTIN_SUBTITLES) if (!builtinSubtitles.includes(id)) enabled[id] = false;

  const tabs = integrationTabs(enabled, pluginTabs);
  const tabSignature = JSON.stringify(tabs);
  const requestedEnabled = tabs.some((item) => item.key === requested);
  const lastEnabledRoute = useRef<string | undefined>(undefined);
  useEffect(() => {
    if (requested && !requestedEnabled && lastEnabledRoute.current === requested)
      navigate("/services/overview", { replace: true });
    lastEnabledRoute.current = requestedEnabled ? requested : undefined;
  }, [requested, requestedEnabled, navigate]);
  const reported = useRef("");
  useEffect(() => {
    if (reported.current === tabSignature) return;
    reported.current = tabSignature;
    onEnabled(tabs);
  }, [tabSignature, tabs, onEnabled]);

  const subtitle = visibleSubtitlePlugins.find(
    (plugin) => plugin.enabled && subtitleTab(plugin.id) === tab,
  );
  const activeContent = displayedContentServices.find(
    (source) => contentServiceTab(source.id) === tab,
  );
  const activePlugin =
    subtitle ??
    cataloguePlugins.find((plugin) => plugin.enabled && catalogueTab(plugin.id) === tab);
  async function togglePlugin(id: string, next: boolean, subtitles = false) {
    setPluginBusy(id);
    try {
      const plugin = installed.data?.plugins?.find((entry) => entry.id === id);
      const role = subtitles && plugin?.roles?.find((entry) => entry.role === "subtitles");
      if (role && plugin?.enabled) {
        const off = plugin
          .roles!.filter((entry) => (entry.role === "subtitles" ? !next : !entry.on))
          .map((entry) => entry.role);
        await apiFetch(`/plugins/${encodeURIComponent(id)}/roles`, {
          method: "PUT",
          body: JSON.stringify({ off }),
        });
        registry.reload();
      } else {
        if (role && next && !role.on) {
          await apiFetch(`/plugins/${encodeURIComponent(id)}/roles`, {
            method: "PUT",
            body: JSON.stringify({
              off: plugin!
                .roles!.filter((entry) => entry.role !== "subtitles" && !entry.on)
                .map((entry) => entry.role),
            }),
          });
        }
        await setPluginEnabled(id, next);
      }
      await Promise.all([installed.reload(), catalogue.reload()]);
      if (!next && requested === (subtitles ? subtitleTab(id) : catalogueTab(id)))
        navigate("/services/overview");
    } catch (error) {
      toast.error(t("Couldn't save the change"), { description: errorMessage(error) });
    } finally {
      setPluginBusy(null);
    }
  }

  const runTest = useCallback(
    (s: Service, value: Obj) => {
      if (!s.test) return;
      setTests((prev) => ({ ...prev, [s.configKey]: { status: "running" } }));
      s.test(value)
        .then(
          (r) =>
            setTests((prev) => ({
              ...prev,
              [s.configKey]: r.ok
                ? { status: "ok", durationMs: r.durationMs }
                : { status: "fail", message: r.error ?? t("failed") },
            })),
          (e) =>
            setTests((prev) => ({
              ...prev,
              [s.configKey]: { status: "fail", message: (e as Error).message },
            })),
        )
        .finally(() => {
          if (s.tab === "llm") void reloadLLMHealth();
        });
    },
    [reloadLLMHealth],
  );

  const applySection = (
    key: Service["configKey"] | "catalog" | "availability",
    section: Obj,
    draftNext: Record<string, Obj>,
  ) => {
    const currentConfig = config.data;
    if (!currentConfig) return;
    const storedNext = { ...(model.current.stored ?? {}), [key]: section };
    model.current.stored = storedNext;
    model.current.draft = draftNext;
    config.setData((prev) => mergeSection(prev ?? currentConfig, key, section));
    setDraft(draftNext);
  };

  const openSectionSetup = (service: Service, seed: Obj) => {
    setSectionSetup({
      service,
      draft: { ...seed, [service.flag]: true },
      errors: {},
      failure: null,
    });
  };

  const save = () =>
    enqueue(async () => {
      const draftNow = model.current.draft;
      const storedNow = model.current.stored;
      if (!draftNow || !storedNow) return;
      const changed = SERVICES.filter(
        (s) => JSON.stringify(draftNow[s.configKey]) !== JSON.stringify(storedNow[s.configKey]),
      );
      const catalogChanged = JSON.stringify(draftNow.catalog) !== JSON.stringify(storedNow.catalog);
      const availabilityChanged =
        JSON.stringify(draftNow.availability) !== JSON.stringify(storedNow.availability);
      if (!changed.length && !catalogChanged && !availabilityChanged) return;
      setSaving(true);
      setError(null);
      setErrors({});
      const savedLabels: string[] = [];
      try {
        if (catalogChanged && config.data) {
          const sent = draftNow.catalog ?? {};
          const res = await api.putSection("catalog", { ...config.data.catalog, ...sent });
          const latest = model.current.draft ?? draftNow;
          const section = {
            ...sent,
            ...asObj(res.value),
            tmdbKey: textField(asObj(res.value), "tmdbKey", String(sent.tmdbKey ?? "")),
          };
          const editedSinceSend = JSON.stringify(latest.catalog) !== JSON.stringify(sent);
          const draftNext = editedSinceSend ? latest : { ...latest, catalog: section };
          applySection("catalog", section, draftNext);
          savedLabels.push("TMDB");
        }
        if (availabilityChanged) {
          const sent = draftNow.availability ?? {};
          const res = await api.putSection("availability", sent);
          const section = { ...sent, ...asObj(res.value) };
          const latest = model.current.draft ?? draftNow;
          applySection(
            "availability",
            section,
            JSON.stringify(latest.availability) !== JSON.stringify(sent)
              ? latest
              : { ...latest, availability: section },
          );
        }
        for (const s of changed) {
          const sent = draftNow[s.configKey]!;
          const res = await api.putSection(s.endpoint, sent);
          const latest = model.current.draft ?? draftNow;
          const storedLatest = model.current.stored ?? storedNow;
          const resVal = asObj(res.value);
          const section = { ...asObj(storedLatest[s.configKey]), ...resVal };
          if (s.configKey === "llm" && resVal.builtIn !== true) delete section.builtIn;
          const editedSinceSend = JSON.stringify(latest[s.configKey]) !== JSON.stringify(sent);
          // The server accepted this body. Adopt its normalized document when
          // the user has not typed over it; otherwise keep the newer draft dirty.
          const draftNext = editedSinceSend ? latest : { ...latest, [s.configKey]: section };
          applySection(s.configKey, section, draftNext);
          savedLabels.push(s.label);
        }
        toast.success(t("Settings saved"), { description: savedLabels.join(", ") });
        void refreshDashboard();
      } catch (e) {
        setError(e);
        if (e instanceof ApiError && e.fields) {
          setErrors(Object.fromEntries(e.fields.map((f) => [f.field, f.message])));
          const failed = SERVICES.find((svc) =>
            e.fields!.some((f) => f.field.startsWith(`${svc.configKey}.`)),
          );
          if (failed) navigate(`/services/${failed.tab}`);
        }
      } finally {
        setSaving(false);
      }
    });

  const toggleService = (service: Service, next: boolean, configured = false) =>
    enqueue(async () => {
      const flagPath = `${service.configKey}.${service.flag}`;
      if (boot.environmentLocks?.[flagPath] || boot.locked?.includes(flagPath)) return;
      const draftNow = model.current.draft;
      const storedNow = model.current.stored;
      if (!draftNow || !storedNow) return;
      const current = draftNow[service.configKey] ?? {};

      if (next && !configured && !serviceConfigured(service, storedNow[service.configKey] ?? {})) {
        openSectionSetup(service, current);
        return;
      }
      const saved = storedNow[service.configKey] ?? {};
      const sectionDirty = JSON.stringify(current) !== JSON.stringify(saved);
      // Off persists the flag alone so unsaved fields stay in the draft.
      const sent = { [service.flag]: next };
      setBusyId(service.tab);
      try {
        const res = await api.putSection(service.endpoint, sent);
        const storedLatest = model.current.stored ?? storedNow;
        const draftLatest = model.current.draft ?? draftNow;
        const resVal = asObj(res.value);
        const section = { ...asObj(storedLatest[service.configKey]), ...resVal };
        if (service.configKey === "llm" && resVal.builtIn !== true) delete section.builtIn;
        section[service.flag] = next;
        const baseline = saved;
        const unchanged =
          JSON.stringify(draftLatest[service.configKey] ?? null) === JSON.stringify(baseline);
        const draftNext = sectionDirty
          ? {
              ...draftLatest,
              [service.configKey]: {
                ...asObj(draftLatest[service.configKey]),
                [service.flag]: next,
              },
            }
          : unchanged
            ? { ...draftLatest, [service.configKey]: section }
            : draftLatest;
        applySection(service.configKey, section, draftNext);
        if (!next && model.current.tab === service.tab) navigate("/services/overview");
      } catch (e) {
        if (configured) throw e;
        if (next && !service.switchOnly) {
          const fields =
            e instanceof ApiError && e.fields
              ? Object.fromEntries(e.fields.map((f) => [f.field, f.message]))
              : {};
          setSectionSetup({
            service,
            draft: { ...current, [service.flag]: true },
            errors: fields,
            failure: e,
          });
        } else {
          toast.error(t("Couldn't save the change"), {
            description: (e as Error).message,
          });
        }
      } finally {
        setBusyId(null);
      }
    });

  const saveSectionSetup = () => {
    const setup = sectionSetup;
    if (!setup) return;
    // MDBList credentials belong to each viewer; owner setup only enables it.
    const body =
      setup.service.tab === "mdblist"
        ? { enabled: true }
        : { ...setup.draft, [setup.service.flag]: true };
    const blocked = setup.service.blockEnable?.(body);
    if (blocked) {
      const field = setup.service.requiredField ?? "clientId";
      setSectionSetup({
        ...setup,
        draft: body,
        failure: null,
        errors: { [`${setup.service.configKey}.${field}`]: blocked },
      });
      return;
    }
    void enqueue(async () => {
      setBusyId(setup.service.tab);
      try {
        const res = await api.putSection(setup.service.endpoint, body);
        const storedLatest = model.current.stored ?? {};
        const draftLatest = model.current.draft ?? {};
        const resVal = asObj(res.value);
        const section = {
          ...asObj(storedLatest[setup.service.configKey]),
          ...resVal,
        };
        if (setup.service.configKey === "llm" && resVal.builtIn !== true) delete section.builtIn;
        section[setup.service.flag] = true;
        applySection(setup.service.configKey, section, {
          ...draftLatest,
          [setup.service.configKey]: section,
        });
        setSectionSetup(null);
      } catch (e) {
        const fields =
          e instanceof ApiError && e.fields
            ? Object.fromEntries(e.fields.map((f) => [f.field, f.message]))
            : {};
        setSectionSetup((current) =>
          current && current.service.tab === setup.service.tab
            ? { ...current, errors: fields, failure: e }
            : current,
        );
      } finally {
        setBusyId(null);
      }
    });
  };

  if (config.error) return <ErrorPanel error={config.error} onRetry={() => void config.reload()} />;
  if (!cfg || !draft)
    return (
      <div className="py-10 text-center">
        <Spinner size={20} label={t("Loading settings")} />
      </div>
    );

  const setupService = sectionSetup?.service;
  const plexService = SERVICES.find((service) => service.tab === "plexservers")!;
  const setupPlex = (configured: boolean) => {
    if (!configured) {
      setPlexSetup(true);
      return;
    }
    void toggleService(plexService, true, true).catch((error) => {
      toast.error(t("Couldn't save the change"), { description: errorMessage(error) });
    });
  };
  const serverToolbar = (addServer: ReactNode) => (
    <div className="flex flex-wrap items-center justify-between gap-2">
      <nav className="flex flex-wrap gap-2" aria-label={t("Media servers")}>
        {(["plex", "jellyfin", "emby", "silo"] as const).map((type) => (
          <Button
            key={type}
            size="sm"
            variant={type === serverType ? "outline" : "ghost"}
            aria-pressed={type === serverType}
            onClick={() => setServerSearch(type === "plex" ? {} : { type })}
          >
            {type === "plex" ? "Plex" : serverTypes[type]}
          </Button>
        ))}
      </nav>
      <div className="ms-auto shrink-0">{addServer}</div>
    </div>
  );
  const toggleRatings = (next: boolean) => {
    if (next && !secretConfigured(model.current.ratings?.apiKey)) {
      setRatingsSetup(true);
      return;
    }
    void enqueue(async () => {
      setBusyId("ratings");
      try {
        const current = model.current.ratings ?? ratings.data;
        const res = await apiFetch<RatingSettings>("/discovery/ratings/settings", {
          method: "PUT",
          body: JSON.stringify({ ...current, enabled: next }),
        });
        model.current.ratings = res;
        ratings.setData(res);
        if (!next && tab === "ratings") navigate("/services/overview");
      } catch (e) {
        setError(e);
        toast.error(t("Couldn't save the change"), {
          description: errorMessage(e),
        });
      } finally {
        setBusyId(null);
      }
    });
  };
  const saveMetadata = (patch: Record<string, string | boolean>) =>
    enqueue(async () => {
      const res = await api.putSection("catalog", patch);
      const section = asObj(res.value);
      const latest = model.current.draft;
      if (latest)
        applySection("catalog", section, {
          ...latest,
          catalog: {
            ...section,
            ...latest.catalog,
            ...Object.fromEntries(Object.keys(patch).map((field) => [field, section[field]])),
          },
        });
      await Promise.all([sources.reload(), catalogue.reload()]);
      void refreshDashboard();
    });

  const metadataCatalogue = (source: "tmdb" | "tvdb" | "fanart", manage = false) => {
    const metadata = source === "tmdb" ? tmdb : source === "tvdb" ? tvdb : fanart;
    const provider = builtinMetadataSources[source];
    return (
      <MetadataCatalogue
        key={source}
        source={source}
        identity={{ id: source, name: provider.name }}
        storedKey={String(stored?.catalog?.[provider.key] ?? "")}
        bundled={metadata?.keySource === "built-in"}
        hasDefault={metadata?.hasDefault}
        builtInAvailable={!!metadata?.bundled}
        fromEnvironment={metadata?.keySource === "environment"}
        customEndpoint={metadataEndpoints?.[source]}
        enabled={!!enabled[source]}
        onSetEnabled={async (on) => {
          await saveMetadata(
            source === "tmdb"
              ? { tmdbDisabled: !on }
              : source === "fanart"
                ? { fanartDisabled: !on }
                : { tvdbDisabled: !on, ...(on && tvdb?.bundled ? { tvdbBuiltIn: true } : {}) },
          );
          if (!on && manage) navigate("/services/overview");
        }}
        locked={locked || busyId !== null || sources.loading}
        onSave={(key) =>
          saveMetadata({
            [provider.key]: key,
            ...(source === "tmdb"
              ? { tmdbDisabled: false }
              : source === "fanart"
                ? { fanartDisabled: false }
                : { tvdbDisabled: false, ...(tvdb?.bundled ? { tvdbBuiltIn: true } : {}) }),
          })
        }
        manage={manage}
      />
    );
  };
  const metadataCards = (["tmdb", "tvdb", "fanart"] as const).map((source) =>
    metadataCatalogue(source),
  );
  return (
    <>
      {arr.removal ? (
        <ArrRemovalNotice removal={arr.removal} onDismiss={() => arr.setRemoval(null)} />
      ) : null}
      <Drawer
        open={ratingsSetup}
        onClose={() => setRatingsSetup(false)}
        title={t("Set up {app}", { app: t("OMDb and MDBList") })}
        footer={
          <IntegrationSetupFooter
            disabled={locked}
            onCancel={() => setRatingsSetup(false)}
            form="ratings-integration-setup"
          />
        }
      >
        {ratingsSetup ? (
          <RatingSources
            setup
            keysOnly
            saved={ratings.data ?? null}
            persist={enqueue}
            onPersisted={(next) => {
              model.current.ratings = next;
              ratings.setData(next);
              setRatingsSetup(false);
            }}
          />
        ) : null}
      </Drawer>
      <Drawer
        open={sectionSetup !== null}
        onClose={() => {
          if (busyId) return;
          setSectionSetup(null);
        }}
        title={t("Set up {app}", { app: setupService?.label ?? "" })}
        footer={
          <IntegrationSetupFooter
            disabled={busyId !== null || locked}
            onCancel={() => setSectionSetup(null)}
            onSave={() => void saveSectionSetup()}
          />
        }
      >
        {sectionSetup && setupService ? (
          <div className="space-y-4">
            {sectionSetup.failure ? <MutationError error={sectionSetup.failure} /> : null}
            {setupService.form ? (
              <setupService.form
                value={sectionSetup.draft}
                saved={stored?.[setupService.configKey]}
                onChange={(next) =>
                  setSectionSetup({
                    ...sectionSetup,
                    draft: { ...next, [setupService.flag]: true },
                  })
                }
                errors={sectionSetup.errors}
                footer={null}
              />
            ) : (
              <SchemaGroups
                service={setupService}
                value={sectionSetup.draft}
                set={(next) => setSectionSetup({ ...sectionSetup, draft: next })}
                errors={sectionSetup.errors}
                footer={null}
              />
            )}
          </div>
        ) : null}
      </Drawer>
      {tab === "tvdb" ? metadataCatalogue("tvdb", true) : null}
      {tab === "fanart" ? metadataCatalogue("fanart", true) : null}
      {tab === "tmdb" || visited.has("tmdb") ? (
        <div hidden={tab !== "tmdb"}>
          <IntegrationTab
            id="tmdb"
            name="TMDB"
            enabled={!!enabled.tmdb}
            ready={Boolean(tmdb?.configured)}
            attribution={<MetadataAttribution source="tmdb" />}
          >
            <TmdbCatalogueSettings
              active={tab === "tmdb"}
              configured={Boolean(tmdb?.configured)}
              bundled={tmdb?.keySource === "built-in"}
              fromEnvironment={tmdb?.keySource === "environment"}
              customEndpoint={metadataEndpoints?.tmdb}
              disabled={locked || saving}
              draft={draft.catalog ?? {}}
              onChange={(catalog) => setDraft({ ...draft, catalog })}
              errors={errors}
            />
            <div className="space-y-3">
              <h3 className="font-semibold">{t("Movies")}</h3>
              <NewReleasesSettings
                availability={draft.availability as unknown as AvailabilityConfig}
                onAvailability={(availability) =>
                  setDraft({ ...draft, availability: asObj(availability) })
                }
                mediaType="movie"
              />
            </div>
            <div className="space-y-3">
              <h3 className="font-semibold">{t("TV shows")}</h3>
              <NewReleasesSettings
                availability={draft.availability as unknown as AvailabilityConfig}
                onAvailability={(availability) =>
                  setDraft({ ...draft, availability: asObj(availability) })
                }
                mediaType="show"
              />
            </div>
          </IntegrationTab>
        </div>
      ) : null}
      <OwnerPosters locked={locked} tab={tab} onEnabled={setPosterFlowEnabled}>
        {(ownerPosters) => (
          <PosterAccounts locked={locked} tab={tab} onEnabled={setPosterFlags}>
            {(posterCards, posterSavedNote) => (
              <OverviewFilter hidden={tab !== "overview"} query={query}>
                <ServiceOverview
                  catalogue={catalogue}
                  cataloguePlugins={cataloguePlugins}
                  contentServices={displayedContentServices}
                  reloadContentServices={() => void catalogue.reload()}
                  subtitlePlugins={visibleSubtitlePlugins}
                  builtinSubtitles={builtinSubtitles}
                  pluginBusy={pluginBusy}
                  togglePlugin={togglePlugin}
                  arrCards={
                    <ArrIntegrations
                      tab="overview"
                      {...arr}
                      playbackSources={{
                        services: displayedContentServices.filter(
                          (source) => source.service.role === "source",
                        ),
                        reload: () => void catalogue.reload(),
                      }}
                    />
                  }
                  ownerPosters={ownerPosters}
                  posterCards={posterCards}
                  mediuxCard={
                    boot.authenticated && !boot.admins && cfg ? (
                      <MediuxIntegration
                        enabled={cfg.mediux?.disabled !== true}
                        locked={
                          !!boot.environmentLocks?.["mediux.disabled"] ||
                          !!boot.locked?.includes("mediux.disabled")
                        }
                        onSave={(disabled) =>
                          config.setData((current) => ({
                            ...(current ?? cfg),
                            mediux: { disabled },
                          }))
                        }
                      />
                    ) : null
                  }
                  posterSavedNote={posterSavedNote}
                  metadataCards={metadataCards}
                  metadataEndpoints={metadataEndpoints}
                  onRatingsSetup={toggleRatings}
                  onPlexSetup={setupPlex}
                  plexServers={plexServers}
                  stored={stored}
                  aiStatus={aiStatus}
                  ratings={ratings.data}
                  busyId={busyId}
                  locked={locked}
                  onToggle={(service, next) => void toggleService(service, next)}
                  onSetup={(service) =>
                    openSectionSetup(service, model.current.draft?.[service.configKey] ?? {})
                  }
                />
              </OverviewFilter>
            )}
          </PosterAccounts>
        )}
      </OwnerPosters>
      {SERVICES.map((s) => {
        if (s.tab === "plexservers" || (tab !== s.tab && !visited.has(s.tab))) return null;
        const value = draft[s.configKey] ?? {};
        const flagPath = `${s.configKey}.${s.flag}`;
        const flagEnv = boot.environmentLocks?.[flagPath];
        const flagLocked = boot.locked?.includes(flagPath);
        const set = (next: Obj) => setDraft({ ...draft, [s.configKey]: next });
        const testButton =
          s.test && s.testLabel ? (
            <TestButton
              label={s.testLabel}
              state={tests[s.configKey] ?? { status: "idle" }}
              onTest={() => runTest(s, value)}
            />
          ) : undefined;
        return (
          <div key={s.configKey} hidden={tab !== s.tab}>
            <IntegrationTab
              id={s.tab}
              name={s.label}
              enabled={flagOf(stored?.[s.configKey], s.flag)}
              ready={!s.blockEnable?.(stored?.[s.configKey] ?? {})}
              statusLabel={
                s.tab === "remuxdb" ? t("On") : s.tab === "llm" ? aiStatus.label : undefined
              }
              statusVariant={s.tab === "llm" ? aiStatus.variant : undefined}
              onToggle={(next) => void toggleService(s, next)}
              disabled={locked || !!flagEnv || !!flagLocked}
              toggleHelp={
                flagEnv
                  ? environmentLockNote(flagEnv)
                  : flagLocked
                    ? t("Fixed by operator policy")
                    : undefined
              }
              test={testButton}
              href={
                s.tab === "remuxdb"
                  ? "/releases/profiles"
                  : s.tab === "introdb"
                    ? "/playback/extras"
                    : BUILTIN_SUBTITLES.some((id) => id === s.tab)
                      ? "/playback/subtitles"
                      : s.tab === "llm"
                        ? "/recommendations"
                        : s.tab === "trakt"
                          ? ownerPath === "/viewers"
                            ? "/viewers"
                            : `${ownerPath}/sign-in?signin=sync`
                          : "/viewers"
              }
              usage={
                s.tab === "remuxdb"
                  ? t("Choose offered versions in Releases › Profiles.")
                  : s.tab === "introdb"
                    ? t("Choose intro lookups in Playback › Extras.")
                    : BUILTIN_SUBTITLES.some((id) => id === s.tab)
                      ? t("Supplies subtitles during playback.")
                      : s.tab === "llm"
                        ? t("Powers search, collections and Home recommendations.")
                        : s.tab === "trakt"
                          ? t(
                              "Connect Trakt under each viewer's Sign-in & devices tab, or let viewers connect at /ether/me.",
                            )
                          : t("Connect viewer accounts to sync watch history.")
              }
            >
              {s.tab === "llm" && modelHealth?.configured && stored?.llm?.enabled ? (
                <LanguageModelHealth health={modelHealth} />
              ) : null}
              {s.form ? (
                <s.form
                  value={value}
                  saved={stored?.[s.configKey]}
                  onChange={set}
                  errors={errors}
                  footer={null}
                  endpoints={metadataEndpoints}
                />
              ) : (
                <SchemaGroups
                  service={s}
                  value={value}
                  set={set}
                  errors={errors}
                  footer={null}
                  shared={
                    s.tab !== "opensubtitles" && BUILTIN_SUBTITLES.some((id) => id === s.tab)
                      ? S.AUTOMATIC_SUBTITLES.map((f) => (
                          <SchemaField
                            key={f.key}
                            def={f}
                            value={draft.openSubtitles?.[f.key]}
                            path={`openSubtitles.${f.key}`}
                            error={errors[`openSubtitles.${f.key}`]}
                            onChange={(v) =>
                              setDraft({
                                ...draft,
                                openSubtitles: { ...draft.openSubtitles, [f.key]: v },
                              })
                            }
                          />
                        ))
                      : null
                  }
                />
              )}
            </IntegrationTab>
            {s.tab === "llm" ? (
              <LanguageFeatures
                textModelReady={languageModelReady(stored?.llm)}
                speechReady={speechToTextReady(stored?.llm)}
              />
            ) : null}
          </div>
        );
      })}
      {plexSetup ? (
        <PlexServersManager
          enabled={false}
          servers={plexServers}
          setup={{
            cancel: () => setPlexSetup(false),
            enable: async () => {
              await toggleService(plexService, true, true);
              setPlexSetup(false);
            },
          }}
        />
      ) : null}
      {tab === "plexservers" &&
        (serverType === "plex" ? (
          <PlexServersManager
            inline
            enabled={!!enabled.plexservers}
            servers={plexServers}
            layout={(addServer, content) => (
              <div className="space-y-5">
                {serverToolbar(addServer)}
                <IntegrationTab
                  id="plexservers"
                  name={t("Plex Media Server Sync")}
                  enabled={!!enabled.plexservers}
                  onToggle={(next) => {
                    // Turning on needs a server first; use the same setup as the overview card.
                    if (next) setupPlex(!!plexServers.data?.length);
                    else void toggleService(plexService, next);
                  }}
                  disabled={
                    locked ||
                    // Until the servers are known, setup can't tell the first one from another.
                    !plexServers.data ||
                    !!boot.environmentLocks?.["plexServers.enabled"] ||
                    boot.locked?.includes("plexServers.enabled")
                  }
                >
                  {content}
                </IntegrationTab>
              </div>
            )}
          />
        ) : (
          <MediaServers key={serverType} protocol={serverType} toolbar={serverToolbar} />
        ))}
      {tab === "radarr" || tab === "sonarr" ? <ArrIntegrations tab={tab} {...arr} /> : null}
      {activeContent ? (
        <ContentIntegrationPanel
          key={`${activeContent.id}:${JSON.stringify(activeContent.service.values)}`}
          source={activeContent}
          reload={() => void catalogue.reload()}
        />
      ) : null}
      {activePlugin ? (
        <section className="space-y-4">
          <InstalledPluginDrawer
            key={activePlugin.id}
            pluginId={activePlugin.id}
            inline
            inlineTitle={activePlugin.name}
            enableControl={
              subtitle ? (
                <>
                  <Button
                    variant="outline"
                    size="sm"
                    onClick={() => setCheckingSubtitles(subtitle)}
                  >
                    {t("Check subtitles")}
                  </Button>
                  <Switch
                    aria-label={t("{app} account enabled", { app: subtitle.name })}
                    checked
                    disabled={pluginBusy !== null}
                    onChange={(event) =>
                      void togglePlugin(subtitle.id, event.currentTarget.checked, true)
                    }
                  />
                </>
              ) : undefined
            }
            initialTab="setup"
            onClose={() => navigate("/services/overview")}
            onChanged={reloadPlugins}
            onRemoved={() => {
              navigate("/services/overview");
              reloadPlugins();
            }}
          />
        </section>
      ) : null}
      {checkingSubtitles && subtitle?.id === checkingSubtitles.id ? (
        <SubtitleCheck provider={checkingSubtitles} onClose={() => setCheckingSubtitles(null)} />
      ) : null}
      {tab === "ratings" || visited.has("ratings") ? (
        <div hidden={tab !== "ratings"}>
          <IntegrationTab
            id="ratings"
            name={t("OMDb and MDBList")}
            enabled={!!ratings.data?.enabled}
            onToggle={toggleRatings}
          >
            <RatingSources
              keysOnly
              mdblistEndpoint={metadataEndpoints?.mdblist}
              saved={ratings.data ?? null}
              disabled={locked}
              persist={enqueue}
              onPersisted={(next) => {
                model.current.ratings = next;
                ratings.setData(next);
              }}
            />
          </IntegrationTab>
        </div>
      ) : null}
      <SaveBar
        dirty={dirty}
        saving={saving}
        disabled={locked}
        error={error}
        onSave={save}
        onDiscard={() => {
          reset();
          setErrors({});
          setError(null);
        }}
      />
    </>
  );
}

function SchemaGroups({
  service,
  value,
  set,
  errors,
  footer,
  shared,
}: {
  service: Service;
  value: Obj;
  set: (next: Obj) => void;
  errors: Record<string, string>;
  footer?: ReactNode;
  /** Settings this service has in common with others. */
  shared?: ReactNode;
}) {
  const known = new Set(
    service.groups.flatMap((g) => [...g.fields, ...(g.more ?? [])].map((f) => f.key)),
  );
  const extra =
    service.configKey === "markers"
      ? []
      : Object.keys(value).filter((k) => !known.has(k) && k !== service.flag);
  const main = service.groups.filter((g) => !g.advanced);
  const advanced = service.groups.filter((g) => g.advanced);
  return (
    <>
      {main.map((g, i) => {
        const last = i === main.length - 1;
        return (
          <SettingsSection
            key={`${service.configKey}-${g.title ?? i}`}
            title={g.title && g.title !== service.label ? g.title : undefined}
            description={g.description}
            footer={last && !advanced.length ? footer : undefined}
          >
            {g.fields.map((f) => (
              <SchemaField
                key={f.key}
                def={f}
                value={value[f.key]}
                path={`${service.configKey}.${f.key}`}
                error={errors[`${service.configKey}.${f.key}`]}
                onChange={(v) => set({ ...value, [f.key]: v })}
              />
            ))}
            {last ? shared : null}
            {last && extra.length ? (
              <GenericFields
                value={value}
                keys={extra}
                onChange={set}
                errors={errors}
                prefix={service.configKey}
              />
            ) : null}
          </SettingsSection>
        );
      })}
      {advanced.map((g, i) => (
        <CollapsibleGroup
          key={`${service.configKey}-${g.id ?? g.title ?? i}`}
          group={g}
          value={value}
          onChange={set}
          errors={errors}
          prefix={service.configKey}
        />
      ))}
      {advanced.length && footer ? footer : null}
    </>
  );
}

const catalogueTab = (id: string) => `catalogue-${encodeURIComponent(id)}`;
const subtitleTab = (id: string) => `subtitle-${encodeURIComponent(id)}`;

function subtitleBrand(name: string) {
  return name
    .toLowerCase()
    .replace(/\s+subtitles?$/i, "")
    .replace(/[^a-z0-9]/g, "");
}

function serviceConfigured(service: Service, saved: Obj) {
  if (service.switchOnly) return true;
  switch (service.tab) {
    case "trakt":
    case "simkl":
      return !!saved.clientId;
    case "llm":
      return languageModelReady({ ...saved, enabled: true });
    case "opensubtitles":
    case "subdl":
    case "subsource":
    case "introdb":
      return secretConfigured(saved.apiKey);
    case "remuxdb":
      return true;
    default:
      return false;
  }
}

function OverviewFilter({
  hidden,
  query,
  children,
}: {
  hidden: boolean;
  query: string;
  children: ReactNode;
}) {
  const root = useRef<HTMLDivElement>(null);
  const [empty, setEmpty] = useState(false);
  // Cards that do not match render nothing, so the DOM is the truth here.
  useLayoutEffect(() => {
    const next = !!query.trim() && !root.current?.querySelector("li:not(:empty)");
    if (next !== empty) setEmpty(next);
  });
  return (
    <div
      ref={root}
      hidden={hidden}
      // Groups hidden by the filter must not leave their spacing behind.
      className={query.trim() ? "flex flex-col gap-6 [&>section]:pt-0" : undefined}
    >
      <IntegrationFilter.Provider value={{ query: query.trim() }}>
        {children}
      </IntegrationFilter.Provider>
      {empty ? (
        <p className="text-sm text-fg-muted">{t("No integration matches your search.")}</p>
      ) : null}
    </div>
  );
}

function ServiceOverview({
  catalogue,
  cataloguePlugins,
  contentServices,
  reloadContentServices,
  subtitlePlugins,
  builtinSubtitles,
  pluginBusy,
  togglePlugin,
  arrCards,
  ownerPosters,
  stored,
  aiStatus,
  ratings,
  busyId,
  locked,
  onToggle,
  onSetup,
  posterCards,
  mediuxCard,
  posterSavedNote,
  metadataCards,
  metadataEndpoints,
  onRatingsSetup,
  onPlexSetup,
  plexServers,
}: {
  catalogue: ReturnType<typeof useAsync<Awaited<ReturnType<typeof librariesApi.catalogueSources>>>>;
  cataloguePlugins: ReturnType<typeof catalogueGroups>;
  contentServices: ContentService[];
  reloadContentServices: () => void;
  subtitlePlugins: PluginSummary[];
  builtinSubtitles: string[];
  pluginBusy: string | null;
  togglePlugin: (id: string, enabled: boolean, subtitles?: boolean) => Promise<void>;
  arrCards: ReactNode;
  ownerPosters: ReactNode;
  metadataCards: ReactNode;
  metadataEndpoints?: MetadataEndpoints;
  onRatingsSetup: (next: boolean) => void;
  onPlexSetup: (configured: boolean) => void;
  plexServers: ReturnType<typeof usePlexServers>;
  posterCards: ReactNode;
  mediuxCard: ReactNode;
  posterSavedNote?: ReactNode;
  stored: Record<string, Obj> | null;
  aiStatus: ReturnType<typeof languageModelStatus>;
  ratings: RatingSettings | undefined;
  busyId: string | null;
  locked: boolean;
  onToggle: (service: Service, next: boolean) => void;
  onSetup: (service: Service) => void;
}) {
  const { boot } = useApp();
  const service = (tab: Service["tab"]) => SERVICES.find((s) => s.tab === tab)!;
  const saved = (tab: Service["tab"]) => stored?.[service(tab).configKey] ?? {};
  const on = (tab: Service["tab"]) => flagOf(saved(tab), service(tab).flag);
  const polishSubtitles = t("Polish subtitles. No account needed.");
  const switchesHeld = locked || busyId !== null;
  const envLocks = boot.environmentLocks;
  const lockNote = (path: string) =>
    envLocks?.[path]
      ? environmentLockNote(envLocks[path])
      : boot.locked?.includes(path)
        ? t("Fixed by operator policy")
        : undefined;
  const controls = (id: Service["tab"]) => {
    const { configKey, flag, label, switchOnly } = service(id);
    const path = `${configKey}.${flag}`;
    const fixed = boot.locked?.includes(path) || !!envLocks?.[path];
    return {
      logo: <IntegrationMark id={id} />,
      enabled: on(id),
      busy: busyId === id,
      disabled: switchesHeld || fixed,
      onToggle: (next: boolean) => onToggle(service(id), next),
      configureHref: !switchOnly && on(id) ? `/services/${id}` : undefined,
      onConfigure: switchOnly ? undefined : () => onToggle(service(id), true),
      configureDisabled: switchesHeld || fixed,
      configureLabel: t(on(id) ? "Manage {app}" : "Set up {app}", { app: label }),
    };
  };
  return (
    <>
      <ContentIntegrationCards
        groupTitle={t("Catalogues")}
        services={contentServices.filter((source) => source.service.role === "catalog")}
        reload={reloadContentServices}
      >
        {metadataCards}
        {cataloguePlugins.map((source) => (
          <IntegrationAppCard
            key={source.id}
            identity={{ id: source.id, name: source.name }}
            logo={<SourceIcon source={source} size={40} />}
            description={tn(source.entries.length, "{count} catalogue", "{count} catalogues")}
            enabled={source.enabled}
            busy={pluginBusy === source.id}
            disabled={switchesHeld || pluginBusy !== null}
            configureDisabled={switchesHeld || pluginBusy !== null}
            onToggle={(next) => void togglePlugin(source.id, next)}
            status={switchStatus(source.enabled, !source.lastError, t("Needs attention"))}
            configureLabel={t(source.enabled ? "Manage {app}" : "Set up {app}", {
              app: source.name,
            })}
            configureHref={source.enabled ? `/services/${catalogueTab(source.id)}` : undefined}
            onConfigure={() => void togglePlugin(source.id, true)}
          />
        ))}
      </ContentIntegrationCards>
      {catalogue.error ? (
        <ErrorPanel error={catalogue.error} onRetry={() => void catalogue.reload()} />
      ) : null}
      <IntegrationGroup title={t("Watch tracking")}>
        <IntegrationAppCard
          identity={{ id: "trakt", name: "Trakt" }}
          description={t("Sync watch history and lists with Trakt.")}
          status={switchStatus(
            on("trakt"),
            Boolean(saved("trakt").clientId),
            t("Needs a client ID"),
          )}
          {...controls("trakt")}
          details={
            envLocks?.["trakt.enabled"] ? (
              <p className="text-xs text-fg-muted">
                {environmentLockNote(envLocks["trakt.enabled"])}
              </p>
            ) : null
          }
        />
        <IntegrationAppCard
          identity={{ id: "simkl", name: "Simkl" }}
          description={t(
            "Connect a viewer's Simkl account to import watched history and send completed playback.",
          )}
          status={switchStatus(
            on("simkl"),
            Boolean(saved("simkl").clientId),
            t("Needs a client ID"),
          )}
          {...controls("simkl")}
          details={
            envLocks?.["simkl.enabled"] ? (
              <p className="text-xs text-fg-muted">
                {environmentLockNote(envLocks["simkl.enabled"])}
              </p>
            ) : null
          }
        />
        <IntegrationAppCard
          identity={{ id: "mdblist", name: "MDBList" }}
          description={t("Sync watch history with MDBList. Each viewer pastes their own API key.")}
          status={switchStatus(on("mdblist"), true, "")}
          {...controls("mdblist")}

          details={
            metadataEndpoints?.mdblist ? (
              <p className="[overflow-wrap:anywhere] text-xs text-fg-muted">
                {t("Using custom endpoint ({variable}): {url}", {
                  variable: metadataEndpoints.mdblist.variable,
                  url: metadataEndpoints.mdblist.url,
                })}
              </p>
            ) : null
          }
        />
        <PlexServersCard
          enabled={on("plexservers") && !!plexServers.data?.length}
          servers={plexServers}
          busy={locked || busyId === "plexservers"}
          disabled={
            switchesHeld ||
            !!envLocks?.["plexServers.enabled"] ||
            !!boot.locked?.includes("plexServers.enabled")
          }
          onToggle={(next) => onToggle(service("plexservers"), next)}
          onSetup={onPlexSetup}
        />
      </IntegrationGroup>
      <>
        <ContentIntegrationCards
          groupTitle={t("Metadata")}
          services={contentServices.filter((source) => source.service.role === "enrichment")}
          reload={reloadContentServices}
          footer={posterSavedNote}
        >
          {posterCards}
          {mediuxCard}
          {ownerPosters}
          <IntegrationAppCard
            identity={{ id: "ratings", name: t("OMDb and MDBList") }}
            description={t("IMDb, Rotten Tomatoes and other rating badges.")}
            status={ratingsStatus(ratings)}
            enabled={!!ratings?.enabled}
            busy={locked || busyId === "ratings"}
            disabled={switchesHeld}
            onToggle={onRatingsSetup}
            configureHref={ratings?.enabled ? "/services/ratings" : undefined}
            onConfigure={() => onRatingsSetup(true)}
            configureLabel={t(ratings?.enabled ? "Manage {app}" : "Set up {app}", {
              app: t("OMDb and MDBList"),
            })}
            details={
              metadataEndpoints?.mdblist ? (
                <p className="[overflow-wrap:anywhere] text-xs text-fg-muted">
                  {t("MDBList uses a custom endpoint ({variable}): {url}", {
                    variable: metadataEndpoints.mdblist.variable,
                    url: metadataEndpoints.mdblist.url,
                  })}
                </p>
              ) : null
            }
          />
        </ContentIntegrationCards>
      </>
      <IntegrationGroup title={t("Subtitle providers")} setting="subtitle-providers">
        {builtinSubtitles.includes("opensubtitles") ? (
          <IntegrationAppCard
            identity={{ id: "opensubtitles", name: "OpenSubtitles" }}
            description={t("Fetch subtitles when a release doesn't include them.")}
            status={switchStatus(
              on("opensubtitles"),
              Boolean(saved("opensubtitles").apiKey),
              t("Needs an API key"),
            )}
            {...controls("opensubtitles")}
          />
        ) : null}
        {builtinSubtitles.includes("subdl") ? (
          <IntegrationAppCard
            identity={{ id: "subdl", name: "SubDL" }}
            description={t("Fetch subtitles from SubDL when a release doesn't include them.")}
            status={switchStatus(
              on("subdl"),
              Boolean(saved("subdl").apiKey),
              t("Needs an API key"),
            )}
            {...controls("subdl")}
          />
        ) : null}
        {builtinSubtitles.includes("subsource") ? (
          <IntegrationAppCard
            identity={{ id: "subsource", name: "SubSource" }}
            description={t("Fetch subtitles from SubSource when a release doesn't include them.")}
            status={switchStatus(
              on("subsource"),
              Boolean(saved("subsource").apiKey),
              t("Needs an API key"),
            )}
            {...controls("subsource")}
          />
        ) : null}
        {builtinSubtitles.includes("napisy24") ? (
          <IntegrationAppCard
            identity={{ id: "napisy24", name: "Napisy24" }}
            description={polishSubtitles}
            details={<p>{polishSubtitles}</p>}
            status={switchStatus(on("napisy24"), true, "")}
            {...controls("napisy24")}
          />
        ) : null}
        {builtinSubtitles.includes("napiprojekt") ? (
          <IntegrationAppCard
            identity={{ id: "napiprojekt", name: "NapiProjekt" }}
            description={polishSubtitles}
            details={<p>{polishSubtitles}</p>}
            status={switchStatus(on("napiprojekt"), true, "")}
            {...controls("napiprojekt")}
          />
        ) : null}
        {subtitlePlugins.map((provider) => (
          <IntegrationAppCard
            key={provider.id}
            identity={{ id: provider.id, name: provider.name }}
            logo={
              <PluginIcon
                src={provider.icon}
                fallback={<Plug aria-hidden />}
                className="rounded-md"
              />
            }
            description={t(
              "Offered beside your other subtitle providers; a file downloads only when picked.",
            )}
            enabled={provider.enabled}
            status={switchStatus(provider.enabled, true, "")}
            busy={pluginBusy === provider.id}
            disabled={switchesHeld || pluginBusy !== null}
            configureDisabled={switchesHeld || pluginBusy !== null}
            onToggle={(next) => void togglePlugin(provider.id, next, true)}
            sourceLabel={t("Plugin")}
            configureHref={provider.enabled ? `/services/${subtitleTab(provider.id)}` : undefined}
            onConfigure={() => void togglePlugin(provider.id, true, true)}
            configureLabel={t(provider.enabled ? "Manage {app}" : "Set up {app}", {
              app: provider.name,
            })}
          />
        ))}
      </IntegrationGroup>
      {arrCards}
      <IntegrationGroup title={t("Playback extras")}>
        <IntegrationAppCard
          identity={{ id: "introdb", name: "TheIntroDB" }}
          description={t("Intro and credits markers so viewers can skip them.")}
          status={introStatus(on("introdb"), saved("introdb").apiKey)}
          {...controls("introdb")}
        />
        <IntegrationAppCard
          identity={{ id: "remuxdb", name: "RemuxDB" }}
          description={t(
            "Fills in real video, audio and subtitle tracks before Play, sending only the IMDb ID (with season and episode) and a random ID per start.",
          )}
          status={switchStatus(on("remuxdb"), true, "")}
          {...controls("remuxdb")}
          onConfigure={() => onSetup(service("remuxdb"))}
          details={
            lockNote("remuxdb.enabled") ? (
              <p className="text-xs text-fg-muted">{lockNote("remuxdb.enabled")}</p>
            ) : null
          }
        />
      </IntegrationGroup>
      <IntegrationGroup title={t("Smart features")}>
        <IntegrationAppCard
          identity={{ id: "llm", name: t("Language model") }}
          description={t(
            "Describe-it collections, themed Home rows, natural-language search and recaps.",
          )}
          status={<Badge variant={aiStatus.variant}>{aiStatus.label}</Badge>}
          sourceLabel={saved("llm").builtIn === true ? t("Built in") : undefined}
          {...controls("llm")}
        />
      </IntegrationGroup>
    </>
  );
}

function introStatus(enabled: boolean, apiKey: unknown) {
  if (!enabled) return <Badge variant="secondary">{t("Off")}</Badge>;
  if (secretConfigured(apiKey)) return <Badge variant="success">{t("Key saved")}</Badge>;
  return <Badge variant="secondary">{t("Public lookup")}</Badge>;
}

function ratingsStatus(ratings: RatingSettings | undefined) {
  if (!ratings) return undefined;
  if (!ratings.enabled) return <Badge variant="secondary">{t("Off")}</Badge>;
  if (!ratings.apiKey.trim()) return <Badge variant="warning">{t("Needs an API key")}</Badge>;
  return <Badge variant="success">{t("Configured")}</Badge>;
}
