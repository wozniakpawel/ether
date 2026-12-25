import { t } from "../../i18n";
import type { SettingHit } from "../settings-index";

/** Integrations and Metadata rows the main index does not list (stage B5). Rows that edit one server or plugin are left out. */
export function rows(): SettingHit[] {
  const llm = `${t("Integrations")} › ${t("Language model")}`;
  const tmdb = "TMDB";
  const subs = `${t("Integrations")} › OpenSubtitles`;
  const ratings = `${t("Metadata")} › ${t("Ratings")}`;
  const hit = (key: string, title: string, where: string, href: string): SettingHit => ({
    key,
    title,
    where,
    href,
  });
  return [
    hit("llm-provider", t("Provider"), llm, "/services/llm"),
    hit("llm-endpoint-url", t("Endpoint URL"), llm, "/services/llm"),
    hit("llm-model", t("Model"), llm, "/services/llm"),
    hit("answerTokens", t("Token limit per answer"), llm, "/services/llm"),
    hit("llm-speech-endpoint", t("Speech-to-text endpoint"), llm, "/services/llm"),
    hit("llm-speech-model", t("Speech-to-text model"), llm, "/services/llm"),
    hit("speechApiKey", t("Speech-to-text API key"), llm, "/services/llm"),
    hit("llm-natural-search", t("Natural-language search"), llm, "/services/llm"),
    hit("llm-recaps", t("Recaps"), llm, "/services/llm"),
    hit("llm-subtitle-translate", t("Translate subtitles"), llm, "/services/llm"),
    hit("llm-speech", t("Subtitles from the audio"), llm, "/services/llm"),
    hit("llm-overview", t("Translate descriptions"), llm, "/services/llm"),
    hit("tmdb-full-resync", t("Full re-sync"), tmdb, "/services/tmdb"),
    hit(
      "automaticPreferred",
      t("Download a subtitle automatically when playback starts"),
      subs,
      "/services/opensubtitles",
    ),
    hit("ratings-provider", t("Provider"), ratings, "/metadata/ratings"),
    hit("ratings-api-key", t("API key"), ratings, "/metadata/ratings"),
    hit("ratings-backup-provider", t("Backup ratings provider"), ratings, "/metadata/ratings"),
    hit("ratings-backup-api-key", t("Backup API key"), ratings, "/metadata/ratings"),
    hit("ratings-plex-rating", t("Plex rating"), ratings, "/metadata/ratings"),
    hit("ratings-plex-audience-rating", t("Plex audience rating"), ratings, "/metadata/ratings"),
    hit("ratings-when-missing", t("When a rating is missing"), ratings, "/metadata/ratings"),
    hit("ratings-keep-scores-for", t("Keep scores for"), ratings, "/metadata/ratings"),
  ];
}
