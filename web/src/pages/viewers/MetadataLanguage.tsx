import { SearchSelect, SettingsSection } from "@braedonsaunders/appkit-ui";
import { useCallback, useEffect, useState } from "react";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import { useLocale } from "../../i18n/react";
import { apiFetch } from "../../lib/api";
import { LANGUAGE_TAGS, languageName } from "../libraries/browser/CatalogPickers";

export interface MetadataLanguageChoice {
  /** The viewer's language, or "" while they follow the server. */
  language: string;
  serverLanguage: string;
}

/** The picker needs a value for "follow the server"; the API uses "". */
const SERVER = "server";

/** The language one viewer reads titles and descriptions in. Saves on change. */
export function MetadataLanguage({
  load,
  save,
}: {
  load: () => Promise<MetadataLanguageChoice>;
  save: (language: string) => Promise<MetadataLanguageChoice>;
}) {
  const { locale } = useLocale();
  const [choice, setChoice] = useState<MetadataLanguageChoice | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState(false);
  useEffect(() => {
    let active = true;
    setChoice(null);
    setError(false);
    void load()
      .then((next) => active && setChoice(next))
      .catch(() => active && setError(true));
    return () => {
      active = false;
    };
  }, [load]);
  async function change(value: string) {
    setBusy(true);
    setError(false);
    try {
      setChoice(await save(value === SERVER ? "" : value));
    } catch {
      setError(true);
    } finally {
      setBusy(false);
    }
  }
  const current = choice?.language ?? "";
  const tags =
    current && !LANGUAGE_TAGS.includes(current) ? [current, ...LANGUAGE_TAGS] : LANGUAGE_TAGS;
  const options = [
    {
      value: SERVER,
      label: choice?.serverLanguage
        ? t("Server default: {language}", { language: languageName(locale, choice.serverLanguage) })
        : t("Server default"),
    },
    ...tags
      .map((tag) => ({ value: tag, label: languageName(locale, tag) }))
      .sort((a, b) => a.label.localeCompare(b.label, locale)),
  ];
  const label = t("Titles and descriptions in");
  return (
    <>
      <SettingsRow
        setting="viewer-metadata-language"
        title={label}
        control={
          <div className="w-full sm:w-72">
            <SearchSelect
              {...searchSelectLabels()}
              ariaLabel={label}
              value={current || SERVER}
              options={options}
              searchable
              disabled={!choice || busy}
              onChange={(value) => value && void change(value)}
            />
          </div>
        }
      />
      {error ? (
        <p role="alert" className="px-5 py-3 text-sm">
          {t("The request could not be completed. Try again.")}
        </p>
      ) : null}
    </>
  );
}

/** The owner's control for one viewer. */
export function ViewerMetadataLanguage({ id }: { id: number }) {
  const path = `/viewers/${id}/metadata-language`;
  const load = useCallback(() => apiFetch<MetadataLanguageChoice>(path), [path]);
  const save = useCallback(
    (language: string) =>
      apiFetch<MetadataLanguageChoice>(path, {
        method: "PUT",
        body: JSON.stringify({ language }),
      }),
    [path],
  );
  return <MetadataLanguage load={load} save={save} />;
}

/** The viewer's own control on /ether/me. */
export function PortalMetadataLanguage({ token }: { token: string }) {
  const call = useCallback(
    async (language?: string): Promise<MetadataLanguageChoice> => {
      const res = await fetch("/ether/api/me/metadata-language", {
        method: language === undefined ? "GET" : "PUT",
        headers: {
          Authorization: `Bearer ${token}`,
          "X-Ether-Request": "1",
          ...(language === undefined ? {} : { "Content-Type": "application/json" }),
        },
        body: language === undefined ? undefined : JSON.stringify({ language }),
      });
      if (!res.ok) throw new Error(String(res.status));
      return (await res.json()) as MetadataLanguageChoice;
    },
    [token],
  );
  const load = useCallback(() => call(), [call]);
  return (
    <SettingsSection title={t("Language")}>
      <MetadataLanguage load={load} save={call} />
    </SettingsSection>
  );
}
