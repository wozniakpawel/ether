import { ConsoleAvatar } from "../../components/ConsoleImage";
import { useSlots } from "../../viewspec/slots/Slots";
import { PluginView } from "../../viewspec/PluginView";
import { textOf } from "../../lib/extend";
import { usePageTitle } from "../../lib/document-title";
import { PageSections } from "../../components/PageHeader";
import { Badge, Button, EmptyState, Spinner, toast } from "@braedonsaunders/appkit-ui";
import { ArrowLeft, CheckCircle2, History } from "lucide-react";
import { useCallback, useState } from "react";
import { Link, useNavigate, useParams, useSearchParams } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { Workspace } from "../../components/workspace";
import { Artwork } from "../../components/Artwork";
import { Meter } from "../../components/charts";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { titleSubtitle } from "../../components/Poster";
import { viewerName } from "../../components/pickers";
import { t } from "../../i18n";
import SignInMethods from "../me/SignInMethods";
import { FavoritesMirror } from "../me/FavoritesMirror";
import { ConnectApps } from "../me/ConnectApps";
import { FavoriteEpisodeAlerts } from "../me/FavoriteEpisodeAlerts";
import { NotInterested, type NotInterestedEntry } from "../me/NotInterested";
import { getToken } from "../../lib/api";
import { api, apiFetch, errorMessage } from "../../lib/api";
import type { Viewer, ViewerDetail } from "../../lib/contract";
import { formatDateTime, formatPercent, relativeTime } from "../../lib/format";
import { useAsync, useMediaQuery } from "../../lib/hooks";
import { titlePosterURL } from "../../lib/titles";
import { PAGE_HOME } from "../../lib/pages";
import { RowBody } from "../recommendations/RowVisuals";
import type { HubFrontendInfo } from "../apps/ConnectionHub";
import { XtreamLogins } from "../apps/XtreamLogins";
import { ViewerWatchlist } from "./sections/ViewerWatchlist";
import { HeartWatchlist } from "../me/HeartWatchlist";
import { TasteView } from "./TasteView";
import { ViewerDashboard } from "./ViewerDashboard";
import { CreateOwnerAPITokenButton, OwnerAPITokens } from "./OwnerAPITokens";
import { ViewerAccess, ViewerAccountSync } from "./ViewerAccess";
import { ViewerActions, TvCodeForm } from "./ViewerActions";
import { ViewerDetailsDrawer } from "./ViewerDetailsDrawer";
import { ViewerProfilePIN } from "./ViewerProfilePIN";
import { ViewerPlayback } from "./ViewerPlayback";
import { ViewerStatus, viewerLifecycle, viewerStatus } from "./ViewerStatus";

import { ViewerImports } from "./ViewerImports";

const TABS = [
  "overview",
  "home",
  "taste",
  "activity",
  "import",
  "playback",
  "limits",
  "sign-in",
  "lists",
] as const;
type Tab = (typeof TABS)[number];
function asTab(raw: string | undefined): Tab | undefined {
  return raw && (TABS as readonly string[]).includes(raw) ? (raw as Tab) : undefined;
}

export default function ViewerProfile() {
  const { id: raw, tab: routeTab } = useParams();
  const id = Number(raw);
  const slots = useSlots("viewer.tab");
  const pluginTab = slots.find((d) => `plugin:${d.owner}:${d.meta?.key}` === routeTab);
  const tab = pluginTab ? routeTab! : (asTab(routeTab) ?? "overview");
  const navigate = useNavigate();
  const [search, setSearch] = useSearchParams();
  const listTab = ["alerts", "hidden"].includes(search.get("list") ?? "")
    ? search.get("list")!
    : "watchlist";
  const signIn = search.get("signin");
  const signInOpen = tab === "sign-in";
  const loginApps = useAsync(
    (signal) =>
      signInOpen ? apiFetch<HubFrontendInfo[]>("/frontends", { signal }) : Promise.resolve([]),
    [signInOpen],
  );
  const loginTabs = (loginApps.data ?? [])
    .filter(
      ({ descriptor, enabled }) =>
        enabled &&
        (descriptor.id === "xtream" ||
          (descriptor.id.startsWith("plugin:") && descriptor.auth === "query_credentials")),
    )
    .map(({ descriptor }) => ({
      key: descriptor.id,
      label: t("{app} logins", {
        app: descriptor.id === "xtream" ? t("IPTV") : descriptor.name || descriptor.id,
      }),
    }));
  const activeLogin = loginTabs.find(({ key }) => key === signIn);

  const viewer = useAsync<ViewerDetail | null>(() => api.viewer(id), [id]);
  const taste = useAsync(() => api.taste(id), [id]);
  const [refreshing, setRefreshing] = useState(false);
  const [settingsRev, setSettingsRev] = useState(0);
  const [detailsViewer, setDetailsViewer] = useState<number>();
  const setProfilePINRequired = (required: boolean) =>
    viewer.setData((current) =>
      current?.id === id ? { ...current, profilePinRequired: required } : (current ?? null),
    );
  const [tokenRevision, setTokenRevision] = useState(0);
  const loadFavorites = useCallback(
    () => apiFetch<{ enabled: boolean }>(`/viewers/${id}/favorites-mirror`),
    [id],
  );
  const saveFavorites = useCallback(
    (enabled: boolean) =>
      apiFetch(`/viewers/${id}/favorites-mirror`, {
        method: "POST",
        body: JSON.stringify({ enabled }),
      }),
    [id],
  );
  const loadHeart = useCallback(
    () => apiFetch<{ enabled: boolean }>(`/viewers/${id}/heart-watchlist`),
    [id],
  );
  const saveHeart = useCallback(
    (enabled: boolean) =>
      apiFetch(`/viewers/${id}/heart-watchlist`, {
        method: "POST",
        body: JSON.stringify({ enabled }),
      }),
    [id],
  );
  const loadAlerts = useCallback(
    () => apiFetch<{ enabled: boolean }>(`/viewers/${id}/favorite-episode-alert`),
    [id],
  );
  const loadHidden = useCallback(async (): Promise<NotInterestedEntry[]> => {
    const result = await apiFetch<{
      items: {
        handle: string;
        key?: string;
        title?: string;
        year?: number;
        poster?: string;
        posterPath?: string;
      }[];
    }>(`/viewers/${id}/not-interested`);
    return (result.items ?? []).map((item) => ({
      handle: item.handle,
      title: item.title,
      year: item.year,
      poster: item.poster ?? titlePosterURL(item, 92),
      unavailable: !item.title,
    }));
  }, [id]);
  const restoreHidden = useCallback(
    async (handle: string) => {
      const result = await apiFetch<{ restored: boolean }>(
        `/viewers/${id}/not-interested/restore`,
        { method: "POST", body: JSON.stringify({ handle }) },
      );
      if (!result.restored) throw new Error("restore failed");
    },
    [id],
  );

  const v = viewer.data;
  const activeViewer = v && v.id === id ? v : null;
  const boot = useAppOptional()?.boot;
  const canManageTokens =
    activeViewer?.isOwner && boot?.authenticated && boot.ownerApiTokens && !boot.admins;
  const signInTab =
    activeLogin?.key ??
    (signIn === "sync" || (signIn === "api-tokens" && canManageTokens) ? signIn : "access");
  const signInTabs = [
    { key: "access", label: t("Access & devices") },
    ...(canManageTokens ? [{ key: "api-tokens", label: t("API tokens") }] : []),
    { key: "sync", label: t("Connected accounts") },
    ...loginTabs,
  ];
  const tabTitle = pluginTab
    ? textOf(pluginTab.label) || pluginTab.meta?.key || null
    : tab === "import"
      ? t("Import & export")
      : tab === "home"
        ? t("Home")
        : tab === "taste"
          ? t("Taste")
          : tab === "activity"
            ? t("Recent activity")
            : tab === "playback"
              ? t("Audio & subtitles")
              : tab === "limits"
                ? t("Limits")
                : tab === "sign-in"
                  ? t("Sign-in & devices")
                  : tab === "lists"
                    ? t("Lists & alerts")
                    : null;
  const subTitle =
    tab === "sign-in"
      ? (signInTabs.find(({ key }) => key === signInTab && key !== "access")?.label ?? null)
      : tab === "lists" && listTab === "alerts"
        ? t("Alerts")
        : tab === "lists" && listTab === "hidden"
          ? t("Not interested")
          : null;
  usePageTitle(activeViewer ? [t("Viewers"), viewerName(activeViewer), tabTitle, subTitle] : null);
  const setTab = (next: string) => navigate(`/viewers/${id}/${next}`);
  const plexConnected = boot?.plexEnabled !== false;
  const isPhone = useMediaQuery("(max-width: 767px)");

  const refresh = async () => {
    setRefreshing(true);
    try {
      await api.refreshViewer(id);
      toast.success(t("Rows rebuilt"), { description: t("Their Home is up to date.") });
    } catch (e) {
      toast.error(t("Couldn't rebuild rows"), { description: errorMessage(e) });
    } finally {
      setRefreshing(false);
    }
  };

  if (viewer.error)
    return (
      <div className="p-6">
        <BackLink />
        <ErrorPanel error={viewer.error} onRetry={() => void viewer.reload()} />
      </div>
    );
  if (!v)
    return (
      <div className="grid flex-1 place-items-center">
        <Spinner size={22} label={t("Loading viewer")} />
      </div>
    );
  const name = viewerName(v);
  const hasDetails = v.profilePinRequired !== undefined || v.defaultVelaSkinId !== undefined;
  const life = viewerLifecycle(v);
  // Watchlist, alerts and connected apps need server access; a viewer kept
  // for imported history (or paused / unshared) has none of them.
  const serverAccess =
    v.isOwner ||
    (!life.paused &&
      !(life.managedBy === "plex" && life.plexShared === false) &&
      viewerStatus(v) === "active");

  return (
    <Workspace
      title={name}
      leading={<BackLink />}
      titleIcon={<ConsoleAvatar src={v.thumb} name={name} size={32} />}
      subtitle={
        <>
          {v.username} · {t("Active {time}", { time: relativeTime(v.lastActive) })}
        </>
      }
      titleBadges={
        <>
          {life.managedBy === "plex" && plexConnected ? (
            <>
              {life.paused ? <Badge variant="warning">{t("Paused by owner")}</Badge> : null}
              {life.plexShared === false ? (
                <Badge variant="outline">{t("Not shared on plex.tv")}</Badge>
              ) : (
                <>
                  {!life.paused ? <ViewerStatus viewer={v} /> : null}
                  <Badge variant="secondary">{t("Managed on plex.tv")}</Badge>
                </>
              )}
            </>
          ) : life.paused ? (
            <Badge variant="warning">{t("Paused")}</Badge>
          ) : (
            <ViewerStatus viewer={v} />
          )}
        </>
      }
      actions={
        <>
          {!isPhone && hasDetails && (
            <Button size="sm" variant="outline" onClick={() => setDetailsViewer(id)}>
              {t("Details")}
            </Button>
          )}
          <ViewerActions
            key={v.id}
            viewer={v}
            onChange={() => {
              void viewer.reload();
              setSettingsRev((n) => n + 1);
            }}
            onPluginRefresh={() => void viewer.reload()}
            onRebuild={() => void refresh()}
            rebuilding={refreshing}
            onPreviewHome={() => setTab("home")}
            onOpenDetails={() => setDetailsViewer(id)}
            showDetailsInMenu={isPhone && hasDetails}
          />
        </>
      }
      tabs={{
        ariaLabel: t("Viewer sections"),
        active: tab,
        onSelect: setTab,
        tabs: [
          { key: "overview", label: t("Overview") },
          { key: "home", label: t("Home") },
          { key: "taste", label: t("Taste") },
          { key: "activity", label: t("Recent activity") },
          { key: "import", label: t("Import & export") },
          { key: "playback", label: t("Audio & subtitles") },
          { key: "limits", label: t("Limits") },
          { key: "sign-in", label: t("Sign-in & devices") },
          ...(serverAccess ? [{ key: "lists", label: t("Lists & alerts") }] : []),
          // Plugin tabs follow Ether's own sections.
          ...slots.map((d) => ({
            key: `plugin:${d.owner}:${d.meta!.key}`,
            label: textOf(d.label),
          })),
        ],
      }}
      contentClassName={tab === "limits" ? "viewer-limits-content" : ""}
    >
      {pluginTab ? (
        <PluginView
          plugin={pluginTab.owner}
          page={pluginTab.meta!.key}
          params={{ recordType: "viewer", recordId: String(id) }}
        />
      ) : tab === "overview" ? (
        <ViewerDashboard viewer={v} taste={taste.data} />
      ) : tab === "limits" ? (
        <ViewerAccess key={`${id}:${settingsRev}`} viewer={v} />
      ) : tab === "playback" ? (
        <ViewerPlayback key={`${id}:${settingsRev}`} viewer={v} />
      ) : tab === "sign-in" ? (
        <div className="space-y-6">
          <PageSections
            ariaLabel={t("Sign-in and devices sections")}
            active={signInTab}
            onSelect={(next) =>
              setSearch(
                (previous) => {
                  if (next === "access") previous.delete("signin");
                  else previous.set("signin", next);
                  return previous;
                },
                { preventScrollReset: true },
              )
            }
            tabs={signInTabs}
            actions={
              signInTab === "api-tokens" ? (
                <CreateOwnerAPITokenButton
                  key={id}
                  onCreated={() => setTokenRevision((revision) => revision + 1)}
                />
              ) : null
            }
          />
          {loginApps.error && signInTab !== "api-tokens" ? (
            <ErrorPanel error={loginApps.error} onRetry={() => void loginApps.reload()} />
          ) : null}
          {signInTab === "api-tokens" ? (
            <OwnerAPITokens key={id} revision={tokenRevision} />
          ) : signInTab === "sync" ? (
            <ViewerAccountSync key={id} viewer={v} />
          ) : activeLogin ? (
            <XtreamLogins
              key={`${id}:${activeLogin.key}`}
              viewer={id}
              surface={activeLogin.key}
              title={activeLogin.label}
            />
          ) : (
            <>
              <SignInMethods
                base={`/users/${id}`}
                token={getToken()}
                owner
                self={v.isOwner}
                quickConnect={
                  <section className="rounded-xl border border-border bg-surface p-5 space-y-4">
                    <h2 className="font-semibold">{t("Approve a TV code")}</h2>
                    <TvCodeForm key={id} viewer={v} />
                  </section>
                }
                beforeDevices={
                  serverAccess ? (
                    <ConnectApps base={`/viewers/${id}`} token={getToken()} manageLogins />
                  ) : null
                }
              />
              {v.profilePinRequired !== undefined && (
                <ViewerProfilePIN
                  key={id}
                  id={id}
                  pinRequired={v.profilePinRequired}
                  onChange={setProfilePINRequired}
                />
              )}
            </>
          )}
        </div>
      ) : tab === "home" ? (
        <TheirHome key={v.id} viewer={v} />
      ) : tab === "import" ? (
        <ViewerImports viewer={id} username={v.username} />
      ) : tab === "activity" ? (
        <Activity viewer={v} />
      ) : tab === "taste" ? (
        <div className="space-y-8">
          {taste.error ? (
            <ErrorPanel error={taste.error} onRetry={() => void taste.reload()} />
          ) : !taste.data ? (
            <LoadingRows rows={4} />
          ) : (
            <TasteView userId={id} taste={taste.data} onChange={(next) => taste.setData(next)} />
          )}
        </div>
      ) : (
        <div className="space-y-6">
          {serverAccess ? (
            <>
              <PageSections
                ariaLabel={t("Lists and alerts sections")}
                active={listTab}
                onSelect={(next) =>
                  setSearch(
                    (previous) => {
                      previous.set("list", next);
                      return previous;
                    },
                    { preventScrollReset: true },
                  )
                }
                tabs={[
                  { key: "watchlist", label: t("Watchlist") },
                  { key: "alerts", label: t("Alerts") },
                  { key: "hidden", label: t("Not interested") },
                ]}
              />
              {listTab === "watchlist" ? (
                <>
                  <ViewerWatchlist viewerId={id} />
                  <FavoritesMirror load={loadFavorites} save={saveFavorites} />
                  <HeartWatchlist load={loadHeart} save={saveHeart} />
                </>
              ) : listTab === "alerts" ? (
                <FavoriteEpisodeAlerts load={loadAlerts} />
              ) : (
                <NotInterested load={loadHidden} restore={restoreHidden} />
              )}
            </>
          ) : null}
        </div>
      )}
      {detailsViewer === id && hasDetails && (
        <ViewerDetailsDrawer
          key={id}
          id={id}
          name={name}
          isOwner={v.isOwner}
          photo={v.thumb}
          rating={v.ageLimit ?? ""}
          defaultVelaSkinId={v.defaultVelaSkinId}
          onChanged={async () => {
            await viewer.reload();
            setSettingsRev((n) => n + 1);
          }}
          pinRequired={v.profilePinRequired}
          onPINChange={setProfilePINRequired}
          onClose={() => setDetailsViewer(undefined)}
        />
      )}
    </Workspace>
  );
}

function BackLink() {
  return (
    <Link
      to="/viewers"
      aria-label={t("Viewers")}
      className="inline-flex items-center gap-1 text-sm text-fg-muted hover:text-fg max-md:-ms-2 max-md:min-h-10 max-md:min-w-10 max-md:justify-center"
    >
      <ArrowLeft size={16} className="md:hidden" aria-hidden />
      <ArrowLeft size={14} className="hidden md:inline" aria-hidden />
      <span className="hidden md:inline">{t("Viewers")}</span>
    </Link>
  );
}

function Activity({ viewer }: { viewer: ViewerDetail }) {
  const isPhone = useMediaQuery("(max-width: 767px)");
  const recent = viewer.recent ?? [];
  if (recent.length === 0)
    return <EmptyState icon={<History />} title={t("Nothing watched recently")} />;
  if (isPhone) {
    return (
      <ul className="divide-y divide-border overflow-hidden rounded-xl border border-border bg-surface">
        {recent.map((r, i) => (
          <li key={`${r.title.key}-${i}`} className="space-y-2.5 p-3">
            <div className="flex items-start gap-3">
              <Artwork
                src={r.title.poster}
                alt=""
                title={r.title.title}
                className="aspect-[2/3] w-12 shrink-0 rounded"
              />
              <div className="min-w-0 flex-1">
                <p className="truncate text-sm font-medium text-fg">{r.title.title}</p>
                <p className="truncate text-xs text-fg-muted">{titleSubtitle(r.title)}</p>
                <div className="mt-1.5 flex flex-wrap items-center gap-x-2 gap-y-1">
                  {r.completed ? (
                    <Badge variant="success">
                      <CheckCircle2 size={11} /> {t("Finished")}
                    </Badge>
                  ) : (
                    <Badge variant="warning">{t("In progress")}</Badge>
                  )}
                  <span className="text-xs text-fg-subtle" title={formatDateTime(r.at)}>
                    {relativeTime(r.at)}
                  </span>
                </div>
              </div>
            </div>
            {!r.completed ? (
              <Meter
                value={r.progress}
                valueLabel={formatPercent(r.progress)}
                label={t("Stopped at")}
              />
            ) : null}
          </li>
        ))}
      </ul>
    );
  }
  return (
    <div className="overflow-auto rounded-xl border border-border bg-surface">
      <table className="w-full text-left">
        <thead className="bg-bg-subtle text-xs text-fg-muted">
          <tr>
            <th className="p-3">{t("Title")}</th>
            <th className="p-3">{t("Progress")}</th>
            <th className="p-3 text-right">{t("Last watched")}</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-border">
          {recent.map((r, i) => (
            <tr key={`${r.title.key}-${i}`}>
              <td className="p-3">
                <div className="flex items-center gap-3">
                  <Artwork
                    src={r.title.poster}
                    alt=""
                    title={r.title.title}
                    className="aspect-[2/3] w-12 shrink-0 rounded"
                  />
                  <div className="min-w-0 flex-1">
                    <p className="truncate text-sm font-medium text-fg">{r.title.title}</p>
                    <p className="truncate text-xs text-fg-muted">{titleSubtitle(r.title)}</p>
                  </div>
                </div>
              </td>
              <td className="p-3">
                {!r.completed ? (
                  <div className="mt-1.5 max-w-xs">
                    <Meter
                      value={r.progress}
                      valueLabel={formatPercent(r.progress)}
                      label={t("Stopped at")}
                    />
                  </div>
                ) : null}
              </td>
              <td className="p-3 text-right">
                {r.completed ? (
                  <Badge variant="success">
                    <CheckCircle2 size={11} /> {t("Finished")}
                  </Badge>
                ) : (
                  <Badge variant="warning">{t("In progress")}</Badge>
                )}
                <p className="mt-1 text-xs text-fg-subtle" title={formatDateTime(r.at)}>
                  {relativeTime(r.at)}
                </p>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function TheirHome({ viewer }: { viewer: Viewer }) {
  const home = useAsync(
    (signal) =>
      api.previewPage(PAGE_HOME, { viewer: viewer.id, at: new Date().toISOString() }, signal),
    [viewer.id],
  );
  const current = home.data;

  return (
    <div className="space-y-4">
      <div className="flex justify-end">
        <Link
          to={`/recommendations?page=home&editing=${viewer.id}`}
          className="inline-flex items-center text-sm font-medium text-primary hover:underline max-md:min-h-10"
        >
          {t("Shape it in Home Screens →")}
        </Link>
      </div>
      {home.error ? (
        <ErrorPanel error={home.error} onRetry={() => void home.reload()} />
      ) : !current ? (
        <Spinner size={20} label={t("Building their Home")} />
      ) : (
        <div className="space-y-5">
          {(current.rows ?? [])
            .filter((r) => !r.ghost)
            .map((r) => (
              <section key={r.hubId} aria-label={r.title} className="space-y-2">
                <h3 className="text-sm font-semibold text-fg">{r.title}</h3>
                <RowBody row={r} showRating={Boolean(current.access)} />
              </section>
            ))}
        </div>
      )}
    </div>
  );
}
