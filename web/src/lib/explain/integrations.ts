import { t } from "../../i18n";
import type { Explain } from "./index";

/**
 * Integrations pages (Services: TMDB, language model, Plex and media servers,
 * subtitle providers, SkipDB). Stage B: label, summary, tier and config only.
 * Not keyed here: `enabled`, `apiKey`, `clientId`, `clientSecret`, `username`,
 * `password`, `baseUrl` and `language` because several schema groups or pages
 * reuse them; see the stage B report for the list.
 */
export const entries: Record<string, Explain> = {
  // TMDB: names, dates and what is browsable (schema CATALOG group, CatalogPickers)
  region: {
    get label() {
      return t("Region");
    },
    config: "catalog.region",
    get summary() {
      return t("Two-letter region used for release dates and streaming availability.");
    },
    tier: "essential",
    aliases: ["country", "locale", "where to watch", "release date country"],
    get what() {
      return t(
        "Ether uses this region to pick each title's age rating, so a film shows the certificate your country uses when TMDB has one, and to prefer local alternative titles from that country. If your region has none, Ether tries the US, then keeps another country's rating labelled with its country.",
      );
    },
    get impact() {
      return t(
        "Free. A different region can change which rating a title shows, and so which titles a viewer's age limit lets through.",
      );
    },
    get bestFor() {
      return t("Setting it to the country whose age ratings your household follows.");
    },
    get suggestion() {
      return t("Set it to your own country's two-letter code.");
    },
    get default() {
      return t("US.");
    },
  },
  refreshInterval: {
    get label() {
      return t("Refresh every");
    },
    config: "catalog.refreshInterval",
    get summary() {
      return t("How often Ether re-reads title details from TMDB.");
    },
    tier: "more",
    aliases: ["tmdb sync", "update metadata", "stale details", "how often"],
    get what() {
      return t(
        "Sets how often Ether runs its catalogue sync against TMDB, and how old a cached title can get before it is read again. A value of zero or less is treated as 24 hours.",
      );
    },
    get impact() {
      return t(
        "Each sync reads TMDB's exports and changed titles in the background. A shorter interval picks up new releases and corrected details sooner but uses more bandwidth and TMDB requests.",
      );
    },
    get bestFor() {
      return t("Shortening it if new releases or fixes reach your libraries too slowly.");
    },
    get avoidWhen() {
      return t(
        "Setting it very short on a slow connection, because every run re-reads catalogue data.",
      );
    },
    get suggestion() {
      return t("Leave it at 24 hours. Use Full re-sync when you need an update right now.");
    },
    get default() {
      return t("24 hours.");
    },
    related: ["tmdb-full-resync"],
  },
  includeAdult: {
    get label() {
      return t("Include adult titles");
    },
    config: "catalog.includeAdult",
    get summary() {
      return t("Lets adult titles from TMDB appear in browsing and search.");
    },
    tier: "more",
    aliases: ["nsfw", "porn", "18+", "explicit"],
    get what() {
      return t(
        "When on, Ether also pulls TMDB's adult titles into the catalogue; when off they are left out of the sync. Existing viewer age limits still apply to what each person can see.",
      );
    },
    get impact() {
      return t(
        "Adds titles to the catalogue, so syncs download a little more. Turning it on does not remove age-limit filtering for viewers.",
      );
    },
    get bestFor() {
      return t("Households that want adult titles to be findable in Ether.");
    },
    get avoidWhen() {
      return t("A shared server where children browse with no age limit set.");
    },
    get suggestion() {
      return t("Leave it off unless you want adult titles.");
    },
    get default() {
      return t("Off.");
    },
  },
  hideFranchiseCollections: {
    get label() {
      return t("Hide automatic franchise collections");
    },
    config: "catalog.hideFranchiseCollections",
    get summary() {
      return t("Hides the franchise groups Ether builds on its own, such as Zootopia.");
    },
    tier: "more",
    aliases: ["auto collections", "franchise groups", "clutter"],
    get what() {
      return t(
        "Ether builds franchise groups on its own from TMDB, such as the films of one series. When on, those automatic groups are hidden from Plex's Collections tab. Collections you made yourself stay.",
      );
    },
    get impact() {
      return t("No load. Affects only what Plex apps list under Collections.");
    },
    get bestFor() {
      return t("A Collections tab crowded with groups of one or two films.");
    },
    get avoidWhen() {
      return t("You rely on the automatic groups to browse a whole series.");
    },
    get suggestion() {
      return t("Turn on only if the Collections tab feels cluttered.");
    },
    get default() {
      return t("Off, so existing libraries keep their automatic groups.");
    },
  },
  minPopularity: {
    get label() {
      return t("Minimum popularity");
    },
    config: "catalog.minPopularity",
    get summary() {
      return t(
        "Titles below this TMDB popularity score are hidden from libraries but stay searchable.",
      );
    },
    tier: "more",
    aliases: ["obscure", "unknown titles", "low popularity", "junk titles"],
    get what() {
      return t(
        "Sets the lowest TMDB popularity score a title needs to be listed in libraries. A title is hidden only if it falls below both this bar and the vote bar. Hidden titles can still be found by search.",
      );
    },
    get impact() {
      return t(
        "A higher bar means fewer titles to sync and browse, a smaller database and faster syncs. Changing it re-sorts which titles are listed, which runs in the background.",
      );
    },
    get bestFor() {
      return t("Raising it when libraries fill up with unknown titles.");
    },
    get avoidWhen() {
      return t("Raising it so far that films you want vanish from browsing.");
    },
    get suggestion() {
      return t(
        "Leave the Hide obscure titles choice on Some (popularity 5 and 100 votes) unless you have a reason to change it.",
      );
    },
    get default() {
      return t("5.");
    },
    related: ["minVotes", "hide-obscure-titles"],
  },
  minVotes: {
    get label() {
      return t("Minimum votes");
    },
    config: "catalog.minVotes",
    get summary() {
      return t(
        "Titles with fewer TMDB votes than this are hidden from libraries but stay searchable.",
      );
    },
    tier: "more",
    aliases: ["obscure", "few votes", "unknown titles", "junk titles"],
    get what() {
      return t(
        "Sets the fewest TMDB votes a title needs to be listed in libraries. A title is hidden only if it falls below both this bar and the popularity bar. Hidden titles can still be found by search.",
      );
    },
    get impact() {
      return t(
        "A higher bar means fewer titles to sync and browse. Changing it re-sorts which titles are listed, which runs in the background.",
      );
    },
    get bestFor() {
      return t("Raising it to cut out titles almost nobody has rated.");
    },
    get avoidWhen() {
      return t("Setting it high for new or foreign titles, which collect votes slowly.");
    },
    get suggestion() {
      return t("Leave it at 100 unless you have a reason to change it.");
    },
    get default() {
      return t("100 votes.");
    },
    related: ["minPopularity", "hide-obscure-titles"],
  },
  "hide-obscure-titles": {
    get label() {
      return t("Hide obscure titles");
    },
    config: ["catalog.minPopularity", "catalog.minVotes"],
    get summary() {
      return t(
        "Picks how strictly rarely-watched titles are kept out of libraries; hidden titles are still found by search.",
      );
    },
    tier: "more",
    aliases: ["obscure", "unpopular", "junk titles", "rare titles"],
    get what() {
      return t(
        "Chooses how strictly rarely-watched titles are kept out of libraries: Off, Some or Most. Each choice sets both the popularity bar and the vote bar together. Hidden titles are still found by search.",
      );
    },
    get impact() {
      return t(
        "Stricter choices list fewer titles, so syncs and browsing are lighter. Even Off keeps a small floor (popularity 2.5, 10 votes), so no setting lists every TMDB title.",
      );
    },
    get bestFor() {
      return t(
        "Some suits most homes. Most suits a server that should list only well-known titles.",
      );
    },
    get avoidWhen() {
      return t("Choosing Most if you look for niche or very new titles by browsing.");
    },
    get suggestion() {
      return t("Use Some.");
    },
    get default() {
      return t("Some (popularity 5, 100 votes).");
    },
    get example() {
      return t("Off is 0 and 0 (with the floor), Some is 5 and 100, Most is 15 and 500.");
    },
    related: ["minPopularity", "minVotes"],
  },
  "tmdb-full-resync": {
    get label() {
      return t("Full re-sync");
    },
    get summary() {
      return t("Re-reads the whole TMDB catalogue and shows the progress.");
    },
    tier: "more",
    aliases: ["resync", "refresh all", "rebuild metadata", "reload tmdb"],
    get what() {
      return t(
        "Starts a catalogue sync now instead of waiting for the next scheduled one, and shows how many titles it has checked. Only one sync can run at a time, and it needs a TMDB key.",
      );
    },
    get impact() {
      return t(
        "Reads TMDB for the whole catalogue in the background. Uses bandwidth and TMDB requests until it ends; playback is not affected.",
      );
    },
    get bestFor() {
      return t(
        "After changing region, adult titles or the popularity bars, or when new titles are missing.",
      );
    },
    get avoidWhen() {
      return t("Running it repeatedly; the scheduled sync already keeps the catalogue current.");
    },
    get suggestion() {
      return t("Run it only after changing a catalogue setting.");
    },
    related: ["refreshInterval"],
  },

  // Language model
  "llm-provider": {
    get label() {
      return t("Provider");
    },
    config: "llm.provider",
    get summary() {
      return t("Which language model service Ether sends its requests to, or the built-in model.");
    },
    tier: "essential",
    aliases: ["ai", "llm", "openai", "ollama", "chatgpt"],
    get what() {
      return t(
        "Picks the service Ether asks for answers, recaps and translations. Hosted choices are Anthropic, OpenAI, Google, OpenRouter, Groq, xAI, DeepSeek and Mistral, which need an API key. Ollama, LM Studio and Custom run on your own network or any OpenAI-compatible address.",
      );
    },
    get impact() {
      return t(
        "With a hosted service, text Ether sends leaves your network and may be billed by that service. A local server keeps it home but uses that machine's CPU or GPU. Nothing is sent while the language model is off.",
      );
    },
    get bestFor() {
      return t(
        "A local server for privacy and no per-use fees; a hosted service for the best answers on modest hardware.",
      );
    },
    get avoidWhen() {
      return t(
        "Choosing a hosted service if titles or viewing history should never leave your network.",
      );
    },
    get suggestion() {
      return t("Use Ollama if you already run it; otherwise pick one hosted provider.");
    },
    get default() {
      return t("None chosen, and the language model is off.");
    },
    related: ["llm-endpoint-url", "llm-model"],
  },
  "llm-endpoint-url": {
    get label() {
      return t("Endpoint URL");
    },
    config: "llm.baseUrl",
    get summary() {
      return t("Address of a local language model server. Empty uses the provider's own address.");
    },
    tier: "essential",
    aliases: ["ollama", "local ai", "lm studio", "api url", "base url"],
    get what() {
      return t(
        "Where Ether reaches your own language model server, for example Ollama's default http://localhost:11434/v1. Only Ollama, LM Studio and Custom use it, and Custom requires it. Hosted providers ignore it and use their own address.",
      );
    },
    get impact() {
      return t(
        "None until a feature calls the model. If the address is wrong or unreachable, language features return no result.",
      );
    },
    get bestFor() {
      return t("Local servers on another machine, or a custom OpenAI-compatible service.");
    },
    get avoidWhen() {
      return t("Using a hosted provider, where it has no effect.");
    },
    get suggestion() {
      return t(
        "Leave it empty for Ollama or LM Studio on the Ether machine. Otherwise enter the full address including /v1.",
      );
    },
    get default() {
      return t("Empty, which uses the provider's usual address.");
    },
    related: ["llm-provider"],
  },
  "llm-model": {
    get label() {
      return t("Model");
    },
    config: "llm.model",
    get summary() {
      return t("The model Ether asks for answers and translations.");
    },
    tier: "essential",
    aliases: ["gpt", "ai model", "llama", "chat model"],
    get what() {
      return t(
        "Names the model Ether asks for answers and translations. The language model counts as ready only when it is switched on and an address and a model are set. A provider with no built-in address needs the address typed in.",
      );
    },
    get impact() {
      return t(
        "Larger models answer better but are slower, and cost more on hosted services or need more memory on a local server.",
      );
    },
    get bestFor() {
      return t(
        "A model that follows instructions and returns clean JSON, since search and translations depend on it.",
      );
    },
    get avoidWhen() {
      return t("Picking a model that cannot chat, such as an embedding or image-only model.");
    },
    get suggestion() {
      return t(
        "Copy the exact model name from your provider's list (OpenRouter names look like vendor/model).",
      );
    },
    get default() {
      return t("Empty.");
    },
    related: ["llm-provider"],
  },
  answerTokens: {
    get label() {
      return t("Token limit per answer");
    },
    config: "llm.answerTokens",
    get summary() {
      return t("Ends an answer at this many tokens, thinking included.");
    },
    tier: "more",
    aliases: ["cost", "budget", "max tokens", "ai limit"],
    get what() {
      return t(
        "The most tokens the language model may write for one answer. Its thinking counts too. Empty sets no limit, so an answer can be as long as the model allows.",
      );
    },
    get impact() {
      return t(
        "A low limit saves money on a paid service, but can end an answer before it is complete.",
      );
    },
    get bestFor() {
      return t("A paid service with a model that thinks for long.");
    },
    get avoidWhen() {
      return t("The model runs at home and costs nothing per answer.");
    },
    get default() {
      return t("Empty, no limit.");
    },
    related: ["llm-model"],
  },
  "llm-speech-endpoint": {
    get label() {
      return t("Speech-to-text endpoint");
    },
    config: "llm.speechBaseUrl",
    get summary() {
      return t("Address of a Whisper-compatible server that turns audio into subtitles.");
    },
    tier: "more",
    aliases: ["whisper", "transcribe", "speech to text", "stt"],
    get what() {
      return t(
        "Address of a Whisper-compatible transcription server. Subtitles from audio work only when this and the speech model are both set. It does not depend on the main language model.",
      );
    },
    get impact() {
      return t(
        "The audio of a title is sent to this address, so a hosted server sends it off your network.",
      );
    },
    get bestFor() {
      return t("A Whisper server on your own network.");
    },
    get avoidWhen() {
      return t("You do not use Subtitles from the audio.");
    },
    get default() {
      return t("Empty.");
    },
    related: ["llm-speech-model", "speechApiKey", "llm-speech"],
  },
  "llm-speech-model": {
    get label() {
      return t("Speech-to-text model");
    },
    config: "llm.speechModel",
    get summary() {
      return t("The transcription model that server offers, such as whisper-1.");
    },
    tier: "more",
    aliases: ["whisper", "whisper-1", "transcription"],
    get what() {
      return t(
        "The transcription model name on the speech server, such as whisper-1. Subtitles from audio work only when this and the speech address are both set.",
      );
    },
    get bestFor() {
      return t("Matching the exact model name your speech server lists.");
    },
    get default() {
      return t("Empty.");
    },
    related: ["llm-speech-endpoint", "speechApiKey", "llm-speech"],
  },
  speechApiKey: {
    get label() {
      return t("Speech-to-text API key");
    },
    config: "llm.speechApiKey",
    get summary() {
      return t("Key for the speech-to-text server. Leave empty when it does not ask for one.");
    },
    tier: "more",
    aliases: ["whisper key", "stt key", "api token"],
    get what() {
      return t(
        "Key Ether sends to the speech-to-text server. Leave it empty for a server that does not ask for one.",
      );
    },
    get avoidWhen() {
      return t("Your speech server runs on your own network with no login.");
    },
    get default() {
      return t("Empty.");
    },
    related: ["llm-speech-endpoint", "llm-speech-model"],
  },
  "llm-natural-search": {
    get label() {
      return t("Natural-language search");
    },
    get summary() {
      return t("Viewers can search with a sentence, such as 90s heist movies.");
    },
    tier: "essential",
    aliases: ["ai search", "semantic search", "search by sentence", "describe a movie"],
    get what() {
      return t(
        "Lets viewers search with a sentence. Ether asks the language model for matching titles, then looks each one up in the real catalogue so nothing invented is shown. When it is off, fails or finds nothing, ordinary search is used. Adult titles and titles above the viewer's age limit are removed.",
      );
    },
    get impact() {
      return t(
        "Each new phrase costs one model call, then the answer is cached. A hosted provider may charge for it, and a local model uses CPU or GPU while it answers.",
      );
    },
    get bestFor() {
      return t("Households who search by description more than by name.");
    },
    get avoidWhen() {
      return t(
        "No language model is connected, or you do not want search phrases sent to a hosted service.",
      );
    },
    get suggestion() {
      return t("Turn on once a provider and model work.");
    },
    related: ["llm-provider", "llm-model"],
  },
  "llm-recaps": {
    get label() {
      return t("Recaps");
    },
    get summary() {
      return t("Viewers get a short previously-on summary of episodes they have already finished.");
    },
    tier: "essential",
    aliases: ["previously on", "catch up", "episode summary", "ai summary"],
    get what() {
      return t(
        "Gives a viewer a short previously-on summary, up to 150 words. It uses only the overviews of episodes that viewer has already watched, never later episodes, so it should not spoil.",
      );
    },
    get impact() {
      return t(
        "One model call per viewer and episode set, then cached. A hosted provider may charge for it.",
      );
    },
    get bestFor() {
      return t("Shows people return to after a long break.");
    },
    get avoidWhen() {
      return t(
        "Episode overviews are missing for your shows, since there is then nothing to summarise.",
      );
    },
    related: ["llm-provider", "llm-model"],
  },
  "llm-subtitle-translate": {
    get label() {
      return t("Translate subtitles");
    },
    get summary() {
      return t("Turns a subtitle track the title already has into another language.");
    },
    tier: "essential",
    aliases: ["translation", "wrong language", "subs", "translate subs"],
    get what() {
      return t(
        "Adds a translated subtitle choice when a viewer searches subtitles. The translation runs only when a viewer picks it, from a subtitle the title already has, and is then cached for everyone. Nothing runs on a timer.",
      );
    },
    get impact() {
      return t(
        "One model call, or a few, per translated subtitle, then cached. A hosted provider may charge for it, and a local model can take a while on a long film.",
      );
    },
    get bestFor() {
      return t("Households who often lack subtitles in a language.");
    },
    get avoidWhen() {
      return t("A provider and model are not connected yet, since nothing will be offered.");
    },
    related: ["llm-provider", "llm-model", "llm-speech"],
  },
  "llm-speech": {
    get label() {
      return t("Subtitles from the audio");
    },
    get summary() {
      return t("Writes timed subtitles by listening to the audio.");
    },
    tier: "essential",
    aliases: ["whisper", "transcribe", "no subtitles", "generate subs", "speech to text"],
    get what() {
      return t(
        "Adds a from-the-audio subtitle choice when a viewer searches subtitles. Only when a viewer picks it, Ether extracts the title's audio and sends it to the speech server to be written as timed subtitles. Nothing runs on a timer.",
      );
    },
    get impact() {
      return t(
        "Uses server CPU to extract audio, sends the audio to the speech server, and takes time on a long film. A hosted speech server sends the audio off your network.",
      );
    },
    get bestFor() {
      return t("Titles with no subtitles at all.");
    },
    get avoidWhen() {
      return t("No speech server is set; the choice is then not offered.");
    },
    related: ["llm-speech-endpoint", "llm-speech-model", "speechApiKey"],
  },
  "llm-overview": {
    get label() {
      return t("Translate descriptions");
    },
    get summary() {
      return t("Translates a title's overview and tagline into the viewer's language.");
    },
    tier: "essential",
    aliases: ["translate synopsis", "plot translation", "localized description", "tagline"],
    get what() {
      return t(
        "Translates a title's description and tagline into the viewer's language when that differs from the title's own. Title pages translate on first view and then cache the result. Library rows only show translations that already exist and never call the model.",
      );
    },
    get impact() {
      return t(
        "One model call per title and language, then cached. Hosted providers may charge for it.",
      );
    },
    get bestFor() {
      return t("Households whose viewers read a language other than the catalogue's.");
    },
    get avoidWhen() {
      return t("Everyone reads the catalogue language, where it does nothing.");
    },
    related: ["llm-provider", "llm-model"],
  },

  // Subtitle providers and SkipDB
  automaticPreferred: {
    get label() {
      return t("Download a subtitle automatically when playback starts");
    },
    config: "openSubtitles.automaticPreferred",
    get summary() {
      return t(
        "Looks up each missing preferred subtitle language when playback starts. Counts toward the daily quota.",
      );
    },
    tier: "more",
    aliases: ["auto subs", "opensubtitles", "download subs", "missing subtitles"],
    get what() {
      return t(
        "When playback starts, Ether looks for a subtitle in each of the viewer's preferred languages that the title lacks and downloads it from OpenSubtitles. It does this only for real playback and skips viewers who chose a subtitle by hand. Ether downloads at most one per viewer, title and language.",
      );
    },
    get impact() {
      return t(
        "Each download counts toward OpenSubtitles' daily quota, so a busy household can reach it. The lookup runs in the background and does not delay start.",
      );
    },
    get bestFor() {
      return t("Households whose files rarely include their languages.");
    },
    get avoidWhen() {
      return t("You are on a free OpenSubtitles quota with many viewers.");
    },
    get suggestion() {
      return t(
        "Turn on if viewers often start titles with no subtitle in their language; leave off otherwise.",
      );
    },
    get default() {
      return t("Off.");
    },
  },
  skipDb: {
    get label() {
      return t("Look up SkipDB");
    },
    config: "markers.skipDb",
    get summary() {
      return t("Asks SkipDB for intro and credits markers the plugins and TheIntroDB do not have.");
    },
    tier: "essential",
    aliases: ["skip intro", "skip credits", "intro markers", "skip recap"],
    get what() {
      return t(
        "Ether asks SkipDB, by title and episode, for intro and credits time ranges that other sources lack. Found ranges are cached, so skip buttons can appear. Reads need no key.",
      );
    },
    get impact() {
      return t(
        "Small background requests for titles that have an IMDb ID and a known runtime; results are cached, so each title is asked about once per cache period.",
      );
    },
    get bestFor() {
      return t("Titles where TheIntroDB or your plugins have no markers.");
    },
    get avoidWhen() {
      return t("You do not want title IDs sent to an outside service.");
    },
    get suggestion() {
      return t("Turn on if you use skip buttons.");
    },
    get default() {
      return t("Off.");
    },
    related: ["skipDbApiKey"],
  },
  skipDbApiKey: {
    get label() {
      return t("Optional SkipDB key");
    },
    config: "markers.skipDbApiKey",
    get summary() {
      return t("A SkipDB key, if you have one, for lookups beyond the public limit.");
    },
    tier: "more",
    aliases: ["skipdb token", "skip intro key", "rate limit"],
    get what() {
      return t(
        "A SkipDB key Ether sends with its lookups. It is optional because SkipDB reads need no key.",
      );
    },
    get avoidWhen() {
      return t("You have no key.");
    },
    get default() {
      return t("Empty.");
    },
    related: ["skipDb"],
  },

  // Plex and media servers: one row per connected server (object fields)
  "media-server-step-aside": {
    get label() {
      return t("Step aside for titles on this server");
    },
    get summary() {
      return t(
        "Hides movies this server already has from apps; a show stays until the server has every aired episode.",
      );
    },
    get what() {
      return t(
        "When this server already has a movie, Ether hides its copy from the apps of this server type, so people see one copy. A show stays visible until this server has every aired episode. Titles playing on Ether right now stay visible until playback ends.",
      );
    },
    get impact() {
      return t(
        "Ether checks the server's contents regularly. Hidden titles cannot be found in those apps until the server loses them.",
      );
    },
    get bestFor() {
      return t("Running Ether beside a server that holds part of your library.");
    },
    get avoidWhen() {
      return t("You want Ether's copy to show even when the server has the same title.");
    },
  },
  "plex-server-step-aside": {
    get label() {
      return t("Step aside for titles on this server");
    },
    get summary() {
      return t(
        "Hides movies this Plex server already has from Plex apps; a show stays until the server has every aired episode.",
      );
    },
    get what() {
      return t(
        "When this Plex server already has a movie, Ether hides its copy from Plex apps, so people see one copy. A show stays visible until this server has every aired episode. Titles playing on Ether right now stay visible until playback ends.",
      );
    },
    get impact() {
      return t(
        "Ether checks the server's contents regularly. The row shows how many movies, shows and episodes are stepped aside.",
      );
    },
    get bestFor() {
      return t("A household with its own Plex server beside Ether.");
    },
    get avoidWhen() {
      return t("You want Ether's copy to show even when this server has the same title.");
    },
  },
  "plex-server-shares-uplink": {
    get label() {
      return t("Shares this server's internet connection");
    },
    get summary() {
      return t("Counts this Plex server's remote streams against Ether's configured upload speed.");
    },
    get what() {
      return t(
        "Ether polls this Plex server every 15 seconds for its remote streams and counts their bandwidth against your configured upload speed, together with Ether's own streams. Only servers marked this way are polled.",
      );
    },
    get impact() {
      return t(
        "One small request to the server every 15 seconds. If the server cannot be reached, Ether stops counting it rather than blocking streams.",
      );
    },
    get bestFor() {
      return t("A Plex server on the same internet connection as Ether.");
    },
    get avoidWhen() {
      return t(
        "The server is on a different connection, since its streams would use up your allowance wrongly.",
      );
    },
    get suggestion() {
      return t("Turn on for any Plex server behind the same home connection.");
    },
  },
  "plex-server-person": {
    get label() {
      return t("Plex account");
    },
    get summary() {
      return t(
        "One person on this server, with the Ether viewer they sync with and when the last sync ran.",
      );
    },
    get what() {
      return t(
        "Links one account on this Plex server to an Ether viewer and keeps watch history in step: reading it from the server, sending Ether's to it, or both. It repeats every set number of minutes. The row shows the last read, last send and next run.",
      );
    },
  },
};
