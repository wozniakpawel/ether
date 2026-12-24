import { PluginConnections } from "../../components/ProxyRules";
import {
  Button,
  Dialog,
  Popover,
  SubtabNav,
  Switch,
  Tooltip,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import {
  ArrowUpCircle,
  Code2,
  ExternalLink,
  FlaskConical,
  Globe,
  Info,
  MoreHorizontal,
  Network,
  PowerOff,
  RefreshCw,
  RotateCcw,
  Trash2,
  Undo2,
  Upload,
} from "lucide-react";
import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { IntegrationPanel } from "../../components/IntegrationPanel";
import { ErrorPanel, LoadingRows, MutationError } from "../../components/feedback";
import { StatusDot } from "../../components/status";
import { t, tn } from "../../i18n";
import { ApiError, apiFetch } from "../../lib/api";
import { invalidateRegistry, setPluginEnabled } from "../../lib/extend";
import { relativeTime } from "../../lib/format";
import { applyPluginUpdate } from "./applyPluginUpdate";
import { confirmLibraryRebuild } from "./rebuildLibrary";
import { PluginActivity } from "./drawer/PluginActivity";
import { usePluginCalls } from "./drawer/calls";
import { operatorPolicyReason, healthSummary } from "./drawer/health";
import { contributionTab, primaryContribution } from "./drawer/kinds";
import { isIndexerSource, useIndexerActivity } from "./drawer/IndexerActivity";
import { PluginContributions } from "./drawer/PluginContributions";
import { PluginOverview } from "./drawer/PluginOverview";
import { PluginSetup } from "./drawer/PluginSetup";
import { PluginCatalogueSettings } from "./drawer/PluginCatalogueSettings";
import { SetupWizard } from "../libraries/SetupWizard";
import { librariesApi } from "../libraries/api";
import { useAsync } from "../../lib/hooks";
import { MenuItem } from "./MenuItem";
import { openInStudio } from "./openInStudio";
import {
  isAddon,
  kindLabel,
  translatePermissionLine,
  type JournalEntry,
  type PluginDetail,
  type PluginFeedOverview,
  type PluginSummary,
} from "./types";

type DrawerTab = "overview" | "adds" | "setup" | "activity";

/**
 * One installed plugin. The header carries what you reach for every time
 * (health, on/off, and the ⋯ menu for Studio, updates, undo and removal);
 * the tabs are Overview, what it adds, Settings and Activity.
 */
export function InstalledPluginDrawer({
  pluginId,
  initialTab,
  inline = false,
  inlineTitle,
  enableControl,
  logRevision = 0,
  liveLogLines = [],
  onClose,
  onChanged,
  onRemoved,
}: {
  pluginId: string | null;
  initialTab?: DrawerTab;
  inline?: boolean;
  inlineTitle?: string;
  enableControl?: ReactNode;
  logRevision?: number;
  liveLogLines?: string[];
  onClose: () => void;
  onChanged: () => void;
  onRemoved: () => void;
}) {
  const navigate = useNavigate();
  const [params, setParams] = useSearchParams();
  const [tab, setTab] = useState<DrawerTab>(initialTab ?? "overview");
  const [setupFooter, setSetupFooter] = useState<HTMLDivElement | null>(null);
  const [detail, setDetail] = useState<PluginDetail | null>(null);
  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState<unknown>(null);
  const [mutationError, setMutationError] = useState<unknown>(null);
  const [journal, setJournal] = useState<JournalEntry[]>([]);
  const [pendingPerms, setPendingPerms] = useState<string[]>([]);
  const [busy, setBusy] = useState<string | null>(null);
  const [menu, setMenu] = useState(false);
  const [removeOpen, setRemoveOpen] = useState(false);
  const [undoFirst, setUndoFirst] = useState(true);
  const [liveFeeds, setLiveFeeds] = useState<PluginFeedOverview[] | undefined>(undefined);
  const fileInputRef = useRef<HTMLInputElement>(null);
  const { calls, reload: reloadCalls } = usePluginCalls(pluginId, logRevision);
  const hasSetup =
    detail?.id === pluginId && Boolean(detail?.manifest.ether?.contributes?.setup?.steps?.length);
  const setup = useAsync(
    (signal) =>
      hasSetup && pluginId ? librariesApi.setup(pluginId, signal) : Promise.resolve(undefined),
    [pluginId, hasSetup],
  );
  const setupPluginParam = inline ? "setupPlugin" : "plugin";
  const setupStep = params.get(setupPluginParam) === pluginId ? params.get("setupStep") : null;
  const setupOffer = params.get("plugin") === pluginId && params.has("setupOffer");
  const setupPending =
    setup.data?.pluginId === pluginId &&
    setup.data.steps.some((step) => step.status !== "ok" && step.status !== "skipped");

  function setWizardStep(step: string | null) {
    if (!pluginId) return;
    setParams(
      (current) => {
        const next = new URLSearchParams(current);
        if (step !== null) {
          next.set(setupPluginParam, pluginId);
          next.set("setupStep", step);
        } else {
          next.delete("setupStep");
          if (inline) next.delete(setupPluginParam);
        }
        next.delete("setupOffer");
        return next;
      },
      { replace: true },
    );
  }

  function openSetup() {
    setWizardStep("");
  }

  const tabParam = params.get("tab");
  useEffect(
    () => setTab(initialTab ?? (tabParam === "setup" ? "setup" : "overview")),
    [pluginId, initialTab, tabParam],
  );
  useEffect(() => {
    setBusy(null);
    setLiveFeeds(undefined);
  }, [pluginId]);

  const loadDetail = useCallback(async (id: string, quiet = false) => {
    if (!quiet) setLoading(true);
    setLoadError(null);
    try {
      const d = await apiFetch<PluginDetail>(`/plugins/${encodeURIComponent(id)}`);
      setDetail(d);
      setPendingPerms(d.addedPermissions ?? []);
    } catch (e) {
      setLoadError(e);
    } finally {
      if (!quiet) setLoading(false);
    }
  }, []);

  const loadJournal = useCallback(async (id: string) => {
    try {
      const r = await apiFetch<{ entries: JournalEntry[] }>(
        `/plugins/${encodeURIComponent(id)}/journal`,
      );
      setJournal((r.entries ?? []).filter((e) => !e.shadow));
    } catch {
      setJournal([]);
    }
  }, []);

  useEffect(() => {
    if (!pluginId) {
      setDetail(null);
      return;
    }
    setMutationError(null);
    void loadDetail(pluginId);
    void loadJournal(pluginId);
  }, [pluginId, loadDetail, loadJournal]);

  useEffect(() => {
    if (pluginId && logRevision) void loadDetail(pluginId, true);
  }, [pluginId, logRevision, loadDetail]);

  useEffect(() => {
    if (pluginId && tab === "activity") {
      void reloadCalls();
      void loadDetail(pluginId, true);
    }
  }, [pluginId, tab, reloadCalls, loadDetail]);

  const run = async (key: string, fn: () => Promise<void>) => {
    setBusy(key);
    setMutationError(null);
    try {
      await fn();
    } catch (e) {
      setMutationError(e);
    } finally {
      setBusy(null);
    }
  };

  const reload = async (registryChanged = true) => {
    if (!detail) return;
    if (registryChanged) invalidateRegistry();
    await loadDetail(detail.id, true);
    onChanged();
  };

  const toggleEnabled = (next: boolean) =>
    run("enable", async () => {
      await setPluginEnabled(detail!.id, next);
      await reload(false);
    });

  const retry = () =>
    run("retry", async () => {
      const res = await apiFetch<{ ok: boolean; message?: string }>(
        `/plugins/${encodeURIComponent(detail!.id)}/test`,
        { method: "POST" },
      );
      await reload();
      await reloadCalls();
      if (res.ok && res.message) {
        toast.success(res.message);
      } else if (!res.ok && res.message) {
        setMutationError(new Error(res.message));
      }
    });

  const allowLocalHost = (host: string) =>
    run(`allow:${host}`, async () => {
      const cur = detail!.permissions.grants ?? {};
      const existing = cur.localHosts ?? [];
      const localHosts = existing.includes(host) ? existing : [...existing, host];
      await apiFetch(`/plugins/${encodeURIComponent(detail!.id)}/grants`, {
        method: "PUT",
        body: JSON.stringify({ ...cur, localHosts }),
      });
      await reload();
      toast.success(t("Access updated"));
    });

  const approveOperatorHost = (host: string) =>
    run(`approve-host:${host}`, async () => {
      const cur = detail!.permissions.grants ?? {};
      const existing = cur.operatorHosts ?? [];
      const operatorHosts = existing.includes(host) ? existing : [...existing, host];
      await apiFetch(`/plugins/${encodeURIComponent(detail!.id)}/grants`, {
        method: "PUT",
        body: JSON.stringify({ ...cur, operatorHosts }),
      });
      await reload();
      toast.success(t("Access updated"));
    });

  const makeLive = () =>
    run("live", async () => {
      await apiFetch(`/plugins/${encodeURIComponent(detail!.id)}/shadow`, {
        method: "POST",
        body: JSON.stringify({ shadow: false }),
      });
      await reload();
      toast.success(t("{name} is live", { name: detail!.name }));
    });

  const checkForUpdates = () =>
    run("check", async () => {
      const res = await apiFetch<{
        updateAvailable: boolean;
        version: string;
        addedPermissions?: string[];
        cachedCatalogueAt?: string | null;
      }>(`/plugins/${encodeURIComponent(detail!.id)}/update/check`, { method: "POST" });
      if (res.addedPermissions) setPendingPerms(res.addedPermissions);
      await loadDetail(detail!.id, true);
      if (res.cachedCatalogueAt) {
        const cached = t("Cached results from {when}", {
          when: relativeTime(res.cachedCatalogueAt),
        });
        toast.warning(t("Could not refresh marketplace"), {
          description: res.updateAvailable
            ? `${cached} · ${t("Version {version} is available", { version: res.version })}`
            : cached,
        });
        return;
      }
      toast.success(
        res.updateAvailable
          ? t("Version {version} is available", { version: res.version })
          : t("{name} is up to date", { name: detail!.name }),
      );
    });

  const applyUpdate = () =>
    run("update", async () => {
      if (!detail?.updateVersion) return;
      const updated = await applyPluginUpdate(
        { id: detail.id, name: detail.name, version: detail.updateVersion },
        pendingPerms,
      );
      if (!updated) return;
      setPendingPerms([]);
      await reload();
      toast.success(t("Updated {name}", { name: detail.name }));
    });

  const updateFromFile = (file: File) => {
    if (!detail) return;
    void run("update-file", async () => {
      const send = (permissionConfirmation?: string, rebuildConfirmation?: string) => {
        const form = new FormData();
        form.append("package", file);
        form.append(
          "options",
          JSON.stringify({
            acceptAddedPermissions: Boolean(permissionConfirmation),
            permissionConfirmation,
            replaceLibraries: rebuildConfirmation ? true : undefined,
            rebuildConfirmation,
          }),
        );
        return apiFetch<PluginSummary>(`/plugins/${encodeURIComponent(detail.id)}/update`, {
          method: "POST",
          body: form,
        });
      };

      let permissionConfirmation: string | undefined;
      let rebuildConfirmation: string | undefined;
      for (;;) {
        try {
          await send(permissionConfirmation, rebuildConfirmation);
          break;
        } catch (e) {
          if (
            !permissionConfirmation &&
            e instanceof ApiError &&
            e.code === "permission_increase" &&
            e.fields?.length
          ) {
            const confirmation = (e.body as { error?: { confirmation?: unknown } } | undefined)
              ?.error?.confirmation;
            if (typeof confirmation !== "string" || !confirmation) throw e;
            const ok = await confirmDialog({
              title: t("Update {name}?", { name: detail.name }),
              message: t("This package asks for new access: {access}", {
                access: e.fields.map((f) => translatePermissionLine(f.message)).join(", "),
              }),
              confirmLabel: t("Allow and update"),
            });
            if (!ok) return;
            permissionConfirmation = confirmation;
            continue;
          }
          if (
            !rebuildConfirmation &&
            e instanceof ApiError &&
            e.code === "library_levels_changed"
          ) {
            const confirmation = await confirmLibraryRebuild(e);
            if (confirmation) {
              rebuildConfirmation = confirmation;
              continue;
            }
            return;
          }
          throw e;
        }
      }
      setPendingPerms([]);
      await reload();
      toast.success(t("Updated {name}", { name: detail.name }));
    });
  };

  const rollBack = () =>
    run("rollback", async () => {
      await apiFetch<PluginSummary>(`/plugins/${encodeURIComponent(detail!.id)}/rollback`, {
        method: "POST",
      });
      await reload();
      toast.success(t("Rolled back {name}", { name: detail!.name }));
    });

  const undoAll = async () => {
    if (!detail) return;
    const ok = await confirmDialog({
      title: t("Undo everything this plugin did?"),
      message: t(
        "Reverses recorded changes for {name} (kept for up to 30 days, 10,000 changes, or 256 MiB).",
        {
          name: detail.name,
        },
      ),
      confirmLabel: t("Undo changes"),
      tone: "danger",
    });
    if (!ok) return;
    await run("undo", async () => {
      const res = await apiFetch<{ undone: number }>(
        `/plugins/${encodeURIComponent(detail.id)}/undo`,
        { method: "POST" },
      );
      toast.success(tn(res.undone, "Undid {count} change", "Undid {count} changes"));
      await loadJournal(detail.id);
      await reload();
    });
  };

  const remove = () =>
    run("remove", async () => {
      const query = undoFirst && applied > 0 ? "?undo=1" : "";
      await apiFetch(`/plugins/${encodeURIComponent(detail!.id)}${query}`, { method: "DELETE" });
      invalidateRegistry();
      setRemoveOpen(false);
      toast.success(t("Removed {name}", { name: detail!.name }));
      onRemoved();
    });

  const applied = journal.filter((j) => !j.undone).length;
  const primary = detail ? primaryContribution(detail) : undefined;
  // A kind may be declared without a library; the server then leaves the field out.
  const libraryNames = (detail?.manifest.ether?.contributes?.mediaKinds ?? []).flatMap((k) =>
    k.library ? [k.library.name] : [],
  );
  const tabs: { key: DrawerTab; label: string }[] = [
    { key: "overview", label: t("Overview") },
    ...(primary ? [{ key: "adds" as const, label: contributionTab(primary) }] : []),
    { key: "setup", label: t("Settings") },
    { key: "activity", label: t("Activity") },
  ];
  const active = tabs.some((x) => x.key === tab) ? tab : "overview";
  const indexerActivity = useIndexerActivity(
    detail &&
      detail.id === pluginId &&
      setupStep === null &&
      isIndexerSource(detail) &&
      ((active === "overview" && primary === "stream_source") ||
        (active === "adds" && detail.enabled))
      ? detail.id
      : undefined,
  );

  if (setupStep !== null && detail?.id === pluginId && pluginId)
    return (
      <SetupWizard
        pluginId={pluginId}
        initialStep={setupStep || undefined}
        onStep={setWizardStep}
        onClose={() => {
          setWizardStep(null);
          void setup.reload();
        }}
      />
    );
  const Container = inline ? IntegrationPanel : Drawer;
  return (
    <Container
      open={Boolean(pluginId)}
      onClose={onClose}
      size="xl"
      title={inlineTitle ?? detail?.name ?? t("Plugin")}
      documentTitle={detail?.id === pluginId ? detail.name : t("Plugin")}
      description={detail ? <HeaderLine detail={detail} liveFeeds={liveFeeds} /> : undefined}
      footer={
        !inline && active === "setup" && detail ? (
          <div ref={setSetupFooter} className="w-full" />
        ) : undefined
      }
      headerActions={
        detail ? (
          <div className="flex flex-wrap items-center gap-2">
            <input
              ref={fileInputRef}
              type="file"
              accept=".etherpkg,.zip,application/zip,application/octet-stream"
              className="hidden"
              onChange={(e) => {
                const file = e.currentTarget.files?.[0];
                e.currentTarget.value = "";
                if (file) updateFromFile(file);
              }}
            />
            {enableControl ?? (
              <>
                <label
                  className="ml-1 hidden text-xs font-medium text-fg-muted sm:inline"
                  htmlFor="drawer-plugin-enabled"
                >
                  {detail.enabled ? t("On") : t("Off")}
                </label>
                <Switch
                  id="drawer-plugin-enabled"
                  checked={detail.enabled}
                  disabled={
                    busy === "enable" || detail.healthDetail.reason === operatorPolicyReason
                  }
                  onChange={(e) => void toggleEnabled(e.currentTarget.checked)}
                  aria-label={t("Enable {name}", { name: detail.name })}
                />
              </>
            )}
            <Popover
              open={menu}
              onOpenChange={setMenu}
              align="end"
              className="w-64 max-w-[calc(100vw-2rem)] p-1"
              trigger={
                <Button
                  variant="ghost"
                  size="sm"
                  aria-label={t("More actions")}
                  aria-haspopup="menu"
                  aria-expanded={menu}
                  onClick={() => setMenu((m) => !m)}
                >
                  <MoreHorizontal size={16} />
                </Button>
              }
            >
              <div role="menu" aria-label={t("More actions")}>
                <MenuItem
                  icon={<Code2 size={14} />}
                  label={busy === "studio" ? t("Opening…") : t("Open in Studio")}
                  disabled={busy === "studio"}
                  onClick={() => {
                    setMenu(false);
                    setBusy("studio");
                    void openInStudio(detail.id)
                      .then((to) => navigate(to))
                      .catch((e) => {
                        setMutationError(e);
                        setBusy(null);
                      });
                  }}
                />
                {detail.sourceKind !== "studio" && !detail.stremioOnly ? (
                  <MenuItem
                    icon={<RefreshCw size={14} />}
                    label={busy === "check" ? t("Checking…") : t("Check for updates")}
                    onClick={() => {
                      setMenu(false);
                      void checkForUpdates();
                    }}
                  />
                ) : null}
                {!detail.stremioOnly ? (
                  <MenuItem
                    icon={<Upload size={14} />}
                    label={busy === "update-file" ? t("Updating…") : t("Update from file…")}
                    disabled={busy !== null}
                    onClick={() => {
                      setMenu(false);
                      fileInputRef.current?.click();
                    }}
                  />
                ) : null}
                {detail.prevVersion ? (
                  <MenuItem
                    icon={<RotateCcw size={14} />}
                    label={t("Roll back to v{version}", { version: detail.prevVersion })}
                    onClick={() => {
                      setMenu(false);
                      void rollBack();
                    }}
                  />
                ) : null}
                <MenuItem
                  icon={<Undo2 size={14} />}
                  label={t("Undo everything it changed")}
                  disabled={applied === 0}
                  hint={applied === 0 ? t("It hasn't changed anything") : undefined}
                  onClick={() => {
                    setMenu(false);
                    void undoAll();
                  }}
                />
                <div className="my-1 border-t border-border" />
                <MenuItem
                  icon={<Trash2 size={14} />}
                  label={t("Remove…")}
                  danger
                  onClick={() => {
                    setMenu(false);
                    setUndoFirst(true);
                    setRemoveOpen(true);
                  }}
                />
              </div>
            </Popover>
          </div>
        ) : undefined
      }
      subtabs={
        detail ? (
          <SubtabNav
            ariaLabel={t("Plugin sections")}
            tabs={tabs}
            active={active}
            onSelect={(k) => {
              setMutationError(null);
              setTab(k as DrawerTab);
            }}
          />
        ) : undefined
      }
    >
      {loading && !detail ? (
        <LoadingRows rows={5} />
      ) : loadError ? (
        <ErrorPanel error={loadError} onRetry={() => pluginId && void loadDetail(pluginId)} />
      ) : detail ? (
        <div className="space-y-5">
          {active !== "setup" && detail.pendingOperatorHosts?.length
            ? detail.pendingOperatorHosts.map((host) => (
                <Banner
                  key={`op:${host}`}
                  icon={<Globe size={16} className="text-warning" />}
                  text={t("Needs approval to connect to {host}", { host })}
                  action={
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={busy === `approve-host:${host}`}
                      onClick={() => void approveOperatorHost(host)}
                    >
                      {t("Approve")}
                    </Button>
                  }
                />
              ))
            : null}
          {active !== "setup" && detail.blockedLocalHosts?.length
            ? detail.blockedLocalHosts.map((host) => (
                <Banner
                  key={host}
                  icon={<Network size={16} className="text-warning" />}
                  text={t("Blocked {host} (on your network)", { host })}
                  action={
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={busy === `allow:${host}`}
                      onClick={() => void allowLocalHost(host)}
                    >
                      {t("Allow")}
                    </Button>
                  }
                />
              ))
            : null}
          {detail.updateVersion ? (
            <Banner
              icon={<ArrowUpCircle size={16} className="text-primary" />}
              text={
                pendingPerms.length
                  ? t("Version {version} is available and asks for new access.", {
                      version: detail.updateVersion,
                    })
                  : t("Version {version} is available.", { version: detail.updateVersion })
              }
              action={
                <Button size="sm" disabled={busy === "update"} onClick={() => void applyUpdate()}>
                  {busy === "update" ? t("Updating…") : t("Update")}
                </Button>
              }
            />
          ) : null}
          {libraryNames.length ? (
            <Banner
              icon={<Info size={16} className="text-primary" />}
              text={t("Adds libraries: {names}", {
                names: libraryNames.join(", "),
              })}
              action={
                <span className="flex gap-2">
                  <Button size="sm" onClick={() => navigate("/libraries")}>
                    {t("Open Libraries")}
                  </Button>
                </span>
              }
            />
          ) : null}
          {!detail.enabled && detail.healthDetail.reason !== operatorPolicyReason ? (
            <Banner
              icon={<PowerOff size={16} className="text-fg-subtle" />}
              text={t("It's off, so Ether doesn't use it.")}
              action={
                <Button
                  size="sm"
                  disabled={busy === "enable"}
                  onClick={() => void toggleEnabled(true)}
                >
                  {t("Turn on")}
                </Button>
              }
            />
          ) : null}
          {detail.shadow ? (
            <Banner
              icon={<FlaskConical size={16} className="text-info" />}
              text={t("Trying out: its changes are recorded, not applied.")}
              action={
                <Button
                  size="sm"
                  variant="outline"
                  disabled={busy === "live"}
                  onClick={() => void makeLive()}
                >
                  {t("Make it live")}
                </Button>
              }
            />
          ) : null}
          <MutationError error={mutationError} />

          {active === "overview" && hasSetup ? (
            <div className="flex items-center justify-between gap-3 rounded-lg border border-border px-3 py-2">
              <span className="text-sm font-medium">
                {setupPending && !setupOffer ? t("Continue setup") : t("Plugin setup")}
              </span>
              <Button size="sm" variant={setupOffer ? undefined : "outline"} onClick={openSetup}>
                {setupOffer ? t("Run setup") : t("Open")}
              </Button>
            </div>
          ) : null}
          {active === "overview" ? (
            <>
              <PluginOverview
                detail={detail}
                calls={calls}
                indexerActivity={indexerActivity}
                onClose={onClose}
                onRetry={retry}
                onLiveFeeds={setLiveFeeds}
                onFresh={() => {
                  void loadDetail(detail.id, true);
                  void reloadCalls();
                }}
                onActivity={() => setTab("activity")}
              />
              <PluginConnections pluginId={detail.id} detail={detail} />
              {!primary && !!detail.roles?.length && (
                <PluginContributions
                  detail={detail}
                  calls={calls}
                  indexerActivity={indexerActivity}
                  onClose={onClose}
                  onChanged={() => void reload()}
                />
              )}
            </>
          ) : active === "adds" ? (
            <PluginContributions
              detail={detail}
              calls={calls}
              indexerActivity={indexerActivity}
              onClose={onClose}
              onChanged={() => void reload()}
            />
          ) : active === "setup" ? (
            <>
              <PluginCatalogueSettings
                pluginId={detail.id}
                onSetup={openSetup}
                onSyncActivity={() => {
                  void loadDetail(detail.id, true);
                  void reloadCalls();
                }}
              />{" "}
              {detail.capabilities?.includes("sign_in") && (
                <Link
                  to="/viewers/access"
                  className="text-sm font-medium text-accent hover:underline"
                >
                  {t("Manage group access")}
                </Link>
              )}
              <PluginSetup
                detail={detail}
                drawerFooter={inline ? undefined : { target: setupFooter, onClose }}
                onDetail={() => loadDetail(detail.id, true)}
                onChanged={onChanged}
                onError={setMutationError}
              />
            </>
          ) : (
            <PluginActivity
              detail={detail}
              calls={calls}
              liveFeeds={liveFeeds}
              onReloadCalls={reloadCalls}
              journal={journal}
              onReloadJournal={async () => {
                await loadJournal(detail.id);
                await loadDetail(detail.id, true);
              }}
              liveLogLines={liveLogLines}
              onError={setMutationError}
              onChanged={onChanged}
            />
          )}

          <Dialog
            open={removeOpen}
            onClose={() => setRemoveOpen(false)}
            title={t("Remove {name}?", { name: detail.name })}
            size="sm"
            footer={
              <>
                <Button variant="ghost" onClick={() => setRemoveOpen(false)}>
                  {t("Cancel")}
                </Button>
                <Button
                  variant="destructive"
                  disabled={busy === "remove"}
                  onClick={() => void remove()}
                >
                  <Trash2 size={14} /> {busy === "remove" ? t("Removing…") : t("Remove")}
                </Button>
              </>
            }
          >
            <div className="space-y-4">
              <p className="text-sm text-fg-muted">
                {t("Its settings, storage and logs are deleted.")}
              </p>
              {applied > 0 ? (
                <label className="flex items-center justify-between gap-3 rounded-lg border border-border p-3 text-sm">
                  <span>
                    {t("Undo its changes first")}
                    <span className="block text-xs text-fg-muted">
                      {tn(
                        applied,
                        "{count} change to collections or watch state",
                        "{count} changes to collections or watch state",
                      )}
                    </span>
                  </span>
                  <Switch
                    checked={undoFirst}
                    onChange={(e) => setUndoFirst(e.currentTarget.checked)}
                    aria-label={t("Undo its changes first")}
                  />
                </label>
              ) : null}
            </div>
          </Dialog>
        </div>
      ) : null}
    </Container>
  );
}

/** Type, version and author, then health in one word, then About behind ⓘ. */
function HeaderLine({
  detail,
  liveFeeds,
}: {
  detail: PluginDetail;
  liveFeeds?: PluginFeedOverview[];
}) {
  const health = healthSummary(detail, liveFeeds);
  const ether = detail.manifest.ether;
  const author = ether?.author?.name;
  const edited = detail.sourceKind === "studio";
  // Who it comes from: an add-on names its server, never the owner as its
  // author; a Studio copy of an add-on says it was edited here.
  const origin = detail.host
    ? [edited ? t("Edited by you") : "", t("from {host}", { host: detail.host })]
    : edited
      ? [t("Made by you")]
      : [author ? t("by {author}", { author }) : ""];
  return (
    <span className="flex flex-wrap items-center gap-x-3 gap-y-1">
      <span>
        {[kindLabel(detail.kind, isAddon(detail)), `v${detail.version}`, ...origin]
          .filter(Boolean)
          .join(" · ")}
      </span>
      <span className="inline-flex items-center gap-1.5 text-fg">
        <StatusDot level={health.level} pulse />
        {health.word}
      </span>
      <Tooltip
        content={
          <span className="block space-y-1 text-xs">
            <span className="block">
              {detail.summary || ether?.summary || detail.manifest.description}
            </span>
            <span className="block font-mono">{detail.id}</span>
            {ether?.license ? (
              <span className="block">{t("Licence: {licence}", { licence: ether.license })}</span>
            ) : null}
            {detail.host ? (
              <span className="block">{t("Plugin at {host}", { host: detail.host })}</span>
            ) : null}
            {!detail.verified ? <span className="block">{t("Not verified by Ether")}</span> : null}
          </span>
        }
      >
        <span className="inline-flex items-center gap-1 text-fg-subtle">
          <Info size={13} aria-label={t("About this plugin")} />
          {ether?.repo ? (
            <a
              href={ether.repo}
              target="_blank"
              rel="noreferrer"
              className="inline-flex items-center gap-0.5 text-xs text-primary hover:underline"
            >
              {t("Source")} <ExternalLink size={11} aria-hidden />
            </a>
          ) : null}
        </span>
      </Tooltip>
    </span>
  );
}

function Banner({ icon, text, action }: { icon: ReactNode; text: string; action: ReactNode }) {
  return (
    <div className="flex flex-wrap items-center gap-3 rounded-xl border border-border bg-bg-subtle px-4 py-3">
      {icon}
      <p className="min-w-0 flex-1 text-sm text-fg">{text}</p>
      {action}
    </div>
  );
}
