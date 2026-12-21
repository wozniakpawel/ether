import { Switch, SettingsSection } from "@braedonsaunders/appkit-ui";
import { useCallback, useEffect, useState } from "react";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";

type Props = {
  load: () => Promise<{ enabled: boolean }>;
  save: (enabled: boolean) => Promise<unknown>;
};

/**
 * One viewer's "My heart is my watchlist" switch for Jellyfin and Emby apps.
 * Shown to the viewer on /me and to the owner on the viewer's Watchlist tab.
 */
export function HeartWatchlist({ load, save }: Props) {
  const [enabled, setEnabled] = useState<boolean>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState(false);
  useEffect(() => {
    let active = true;
    void load()
      .then((v) => {
        if (active) setEnabled(v.enabled);
      })
      .catch(() => {
        if (active) setError(true);
      });
    return () => {
      active = false;
    };
  }, [load]);
  async function change() {
    if (enabled === undefined) return;
    setBusy(true);
    setError(false);
    try {
      await save(!enabled);
      setEnabled(!enabled);
    } catch {
      setError(true);
    } finally {
      setBusy(false);
    }
  }
  return (
    <SettingsSection title={t("My heart is my watchlist")}>
      <SettingsRow
        setting="heart-is-watchlist"
        title={t("My heart is my watchlist")}
        description={t(
          "In Infuse, Jellyfin and Emby apps, the heart on a film or series adds it to the watchlist, and on an episode or season it adds the series. Favourites are kept and come back when this is off.",
        )}
        control={
          <Switch
            aria-label={t("My heart is my watchlist")}
            checked={enabled ?? false}
            disabled={enabled === undefined || busy}
            onChange={() => void change()}
          />
        }
      />
      {error && <p role="alert">{t("The request could not be completed. Try again.")}</p>}
    </SettingsSection>
  );
}

async function portalCall(token: string, enabled?: boolean): Promise<{ enabled: boolean }> {
  const res = await fetch("/ether/api/me/heart-watchlist", {
    method: enabled === undefined ? "GET" : "POST",
    headers: {
      Authorization: `Bearer ${token}`,
      "X-Ether-Request": "1",
      ...(enabled === undefined ? {} : { "Content-Type": "application/json" }),
    },
    body: enabled === undefined ? undefined : JSON.stringify({ enabled }),
  });
  if (!res.ok) throw new Error(String(res.status));
  const data = (await res.json()) as { enabled?: unknown } | null;
  return { enabled: data?.enabled === true };
}

/** The viewer's own switch on /ether/me. */
export function PortalHeartWatchlist({ token }: { token: string }) {
  const load = useCallback(() => portalCall(token), [token]);
  const save = useCallback((enabled: boolean) => portalCall(token, enabled), [token]);
  return <HeartWatchlist load={load} save={save} />;
}
