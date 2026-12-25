import { t } from "../../i18n";
import type { Explain } from "./index";

/** Explanations for Cache settings. */
export const entries: Record<string, Explain> = {
  "warm-detail-pages": {
    get label() {
      return t("Warm detail pages");
    },
    aliases: ["slow start", "instant play", "prefetch", "preload opening", "buffering"],
    config: "cache.detailWarmup",
    get summary() {
      return t(
        "Opening a movie or episode prepares its source and opening bytes. Shows warm their On Deck episode when supported.",
      );
    },
    tier: "more",
    get what() {
      return t(
        "When someone opens a movie or episode page, Ether picks the source it would play and downloads the first part of it, so pressing play starts sooner. For shows it warms the episode they are on.",
      );
    },
    get impact() {
      return t(
        "Each page opened can cost an indexer search and a small download (the opening window). Counts against the background share of indexer limits. Does nothing when the media cache is switched to no disk cache.",
      );
    },
    get bestFor() {
      return t(
        "Households that browse and then play, especially with slow-to-start sources such as Usenet.",
      );
    },
    get avoidWhen() {
      return t("Indexer daily limits are tight, or people browse far more than they play.");
    },
    get suggestion() {
      return t("Leave on.");
    },
    get default() {
      return t("On.");
    },
    related: ["opening-window", "allow-opening-and-resume-warming", "speculative-warming"],
  },
  "prepare-the-next-episode": {
    get label() {
      return t("Prepare the next episode");
    },
    aliases: ["binge", "autoplay", "next ep", "slow next episode", "prefetch"],
    config: "cache.prefetchNextEpisode",
    get summary() {
      return t("Gets the next episode ready while the current one plays.");
    },
    tier: "more",
    get what() {
      return t(
        "Once the current episode passes a set point, Ether finds the next episode and downloads its opening, so the next one starts at once.",
      );
    },
    get impact() {
      return t(
        "One search and one download of the next-episode window per episode watched. Counts against the background share of indexer limits.",
      );
    },
    get bestFor() {
      return t("Binge watching shows.");
    },
    get avoidWhen() {
      return t("Viewers mostly watch single episodes.");
    },
    get suggestion() {
      return t("Leave on.");
    },
    get default() {
      return t("On.");
    },
    related: ["prepare-next-episode-at", "next-episode-resume-window"],
  },
  "keep-resume-points-warm": {
    get label() {
      return t("Keep resume points warm");
    },
    aliases: ["resume slow", "continue watching", "resume playback", "partially watched"],
    config: "cache.keepInProgressWarm",
    get summary() {
      return t("Keeps the place where each started title left off ready to play.");
    },
    tier: "more",
    get what() {
      return t(
        "For each movie or episode a viewer has started and paused, Ether keeps the spot where they stopped downloaded and protected from clearing, so Resume starts quickly. Titles nobody has watched for the protection age stop being protected.",
      );
    },
    get impact() {
      return t(
        "Uses cache disk, up to the resume protection share of the media budget. Least recently watched titles lose protection first.",
      );
    },
    get bestFor() {
      return t("Households that leave films and shows half-finished.");
    },
    get avoidWhen() {
      return t("The media budget is small and you need the space for other things.");
    },
    get suggestion() {
      return t("Leave on.");
    },
    get default() {
      return t("On.");
    },
    related: ["resume-protection-share", "resume-protection-age", "next-episode-resume-window"],
  },
  "warm-up-new-arrivals": {
    get label() {
      return t("Warm up new arrivals");
    },
    aliases: ["watchlist", "new episodes", "prefetch", "new releases"],
    get summary() {
      return t(
        "Fetch the opening minutes as soon as a title becomes available, so it starts quickly.",
      );
    },
    tier: "more",
    get what() {
      return t(
        "When a title on a watchlist becomes playable, or a new episode of a watchlisted show airs, Ether downloads the opening minutes so it starts quickly. It is shared by all viewers following the title.",
      );
    },
    get impact() {
      return t(
        "One small download per new arrival. Counts against the background share of indexer limits.",
      );
    },
    get bestFor() {
      return t("Households that use watchlists and want new releases to start at once.");
    },
    get avoidWhen() {
      return t("You do not use watchlists.");
    },
    related: ["warm-detail-pages"],
  },
  "read-ahead-while-playing": {
    get label() {
      return t("Read ahead while playing");
    },
    aliases: ["buffering", "stutter", "slow usenet", "provider slow", "buffer ahead"],
    config: "cache.playbackReadAheadMinutes",
    get summary() {
      return t(
        "Keeps the next minutes of whatever is playing downloaded to this cache, so a slow Usenet provider does not make viewers buffer.",
      );
    },
    tier: "more",
    get what() {
      return t(
        "While a Usenet title plays, Ether keeps the next minutes downloaded into the cache ahead of the viewer. This smooths over a slow or uneven provider. Zero turns it off; the highest value is 30 minutes.",
      );
    },
    get impact() {
      return t(
        "Uses provider connections and bandwidth ahead of need, and cache disk for the buffered minutes. The user guide says filling the buffer uses at most half of each stream's read-ahead, so raise Usenet read-ahead and buffer fill together.",
      );
    },
    get bestFor() {
      return t("Providers that are slow or uneven, or high-bitrate titles that stall.");
    },
    get avoidWhen() {
      return t("Provider connections are scarce and several people stream at once.");
    },
    get suggestion() {
      return t("Leave at 5 minutes; raise it only if viewers buffer on Usenet titles.");
    },
    get default() {
      return t("5 minutes.");
    },
  },
  "preload-allocation": {
    get label() {
      return t("Preload allocation");
    },
    aliases: ["shelf size", "preload disk", "disk space", "storage share"],
    config: "cache.preloadBudgetBytes",
    get summary() {
      return t("Part of the total budget, not additional storage.");
    },
    tier: "more",
    get what() {
      return t(
        "How much of the media disk budget the preloaded shelf may fill. It is a share of the budget, so it cannot be larger than the media disk budget. If preloading is on, it must be above zero.",
      );
    },
    get impact() {
      return t(
        "Disk set aside here is used by whole titles, and so is unavailable for ordinary streamed segments.",
      );
    },
    get suggestion() {
      return t(
        "Pick a size that fits a few films or a few seasons of episodes, well inside the media budget.",
      );
    },
    get default() {
      return t("Zero (none).");
    },
    related: ["media-disk-budget", "preload-movies-and-tv", "maximum-preloaded-titles"],
  },
  "selection-strategy": {
    get label() {
      return t("Selection strategy");
    },
    aliases: ["popular", "recent", "smart", "shelf ranking", "what to preload"],
    config: "cache.preloadSource",
    get summary() {
      return t("How Ether picks which titles to keep preloaded on the local shelf.");
    },
    tier: "more",
    get what() {
      return t(
        "Ether starts with what your household watches and titles you pin. You can also use the remaining space for popular titles or new releases.",
      );
    },
    get default() {
      return t("Only what your household watches");
    },
    related: ["household-influence", "learn-from", "household-history-window"],
  },

  // ---- Stage B additions: Cache > Preloading ---------------------------------
  "allow-opening-and-resume-warming": {
    get label() {
      return t("Allow opening and resume warming");
    },
    aliases: ["background warming", "prefetch", "prewarm", "cache warming", "slow start"],
    config: "cache.disableSpeculation",
    get summary() {
      return t(
        "Lets Ether prepare openings and resume points in the background before anyone presses play.",
      );
    },
    tier: "essential",
    get what() {
      return t(
        "When on, Ether prepares things in the background before anyone presses play: the opening of titles on detail pages, the next episode, resume points and preloaded titles. When off, none of that background preparation happens and Play does all the work when pressed.",
      );
    },
    get impact() {
      return t(
        "Background work uses indexer searches and downloads, bandwidth and some cache disk. It always yields to active streams, and shares a limited slice of each indexer's daily allowance; Play is never limited by that slice.",
      );
    },
    get bestFor() {
      return t("Most servers: titles start faster when someone presses play.");
    },
    get avoidWhen() {
      return t(
        "Your indexers or provider have tight daily limits, or the connection is slow enough that background downloads compete with streaming.",
      );
    },
    get suggestion() {
      return t(
        "Leave on. Turn off only to stop all background fetching, for example while testing.",
      );
    },
    get default() {
      return t("On.");
    },
    related: [
      "warm-detail-pages",
      "prepare-the-next-episode",
      "keep-resume-points-warm",
      "preload-movies-and-tv",
      "speculative-warming",
    ],
  },
  "opening-window": {
    get label() {
      return t("Opening window");
    },
    aliases: ["warm size", "prefetch size", "mib", "opening bytes"],
    config: "cache.detailBytes",
    get summary() {
      return t("How many MiB of a title's opening Ether warms for detail pages.");
    },
    tier: "more",
    get what() {
      return t(
        "Sets how much of the start of a title is downloaded when a detail page is warmed. Left unset, Ether warms about 25 seconds of the source, up to 256 MiB. You can set 2 to 64 MiB.",
      );
    },
    get impact() {
      return t(
        "Larger windows use more bandwidth and cache disk for every page opened. Startup still depends on the source and the player. A window is never more than a tenth of the media budget.",
      );
    },
    get suggestion() {
      return t("Leave at the automatic value unless starts are slow on a fast connection.");
    },
    get default() {
      return t("Automatic: about 25 seconds of the source, capped at 256 MiB.");
    },
    related: ["warm-detail-pages", "media-disk-budget"],
  },
  "next-episode-resume-window": {
    get label() {
      return t("Next episode / resume window");
    },
    aliases: ["prefetch size", "warm size", "resume bytes", "mib"],
    config: "cache.prefetchBytes",
    get summary() {
      return t("How much of the next episode or resume point Ether warms ahead of time.");
    },
    tier: "more",
    get what() {
      return t(
        "How much of the start of the next episode, or of a resume point, Ether downloads ahead of time. This is the amount pulled each time one of those is prepared.",
      );
    },
    get impact() {
      return t(
        "Larger values use more bandwidth and cache disk per prepared title. A window is never more than a tenth of the media budget. Zero stops next-episode warming.",
      );
    },
    get suggestion() {
      return t("Leave at the default of 64 MiB.");
    },
    get default() {
      return t("64 MiB.");
    },
    related: ["prepare-the-next-episode", "keep-resume-points-warm", "prepare-next-episode-at"],
  },
  "prepare-next-episode-at": {
    get label() {
      return t("Prepare next episode at");
    },
    aliases: ["next episode timing", "80 percent", "autoplay timing", "binge"],
    config: "cache.nextEpisodeAt",
    get summary() {
      return t("How far through the current episode Ether starts getting the next one ready.");
    },
    tier: "more",
    get what() {
      return t(
        "Ether starts getting the next episode ready when playback of the current one passes this fraction of its length. Anything outside 0 to 1 falls back to 80%.",
      );
    },
    get impact() {
      return t(
        "Earlier means the next episode is ready sooner but is fetched even if the viewer stops; later saves downloads but may not finish before the credits end.",
      );
    },
    get suggestion() {
      return t("Leave at 80%.");
    },
    get default() {
      return t("80% through the episode.");
    },
    related: ["prepare-the-next-episode"],
  },
  "preload-movies-and-tv": {
    get label() {
      return t("Preload movies & TV");
    },
    aliases: ["download ahead", "local copy", "offline", "download whole", "shelf"],
    config: "cache.preloadEnabled",
    get summary() {
      return t(
        "Downloads whole movies and episodes to local disk so chosen titles play from there.",
      );
    },
    tier: "essential",
    get what() {
      return t(
        "Ether downloads whole movies and episodes it expects people to watch and keeps them on local disk, so they play from there with no wait. It ranks candidates and fills a shelf up to the preload allocation.",
      );
    },
    get impact() {
      return t(
        "Heavy on bandwidth and disk: whole titles are downloaded in the background, using up to the preload allocation. It pauses while anyone is streaming unless you allow otherwise, and respects the speed cap and free-space reserve. It never writes watch history.",
      );
    },
    get bestFor() {
      return t("Servers with spare disk and a plentiful connection where instant starts matter.");
    },
    get avoidWhen() {
      return t(
        "Disk is tight, the connection is metered, or the media cache is set to no disk cache.",
      );
    },
    get suggestion() {
      return t(
        "Leave off unless you have set aside disk for it. If you turn it on, give it an allocation inside the media budget.",
      );
    },
    get default() {
      return t("Off.");
    },
    related: [
      "preload-allocation",
      "maximum-preloaded-titles",
      "preload-speed",
      "keep-disk-space-free",
      "preload-during-playback",
    ],
  },
  "keep-warm": {
    get label() {
      return t("Pinned titles");
    },
    aliases: ["pin", "pinned titles", "favorites", "always ready"],
    config: "cache.keepWarmTitles",
    get summary() {
      return t("These titles stay ready to start instantly.");
    },
    tier: "more",
    get what() {
      return t(
        "Choose Keep warm on any movie or show to add it. Pinned titles use your cache budget after next episodes.",
      );
    },
    get impact() {
      return t("Uses cache disk and bandwidth for the pinned titles, within the media budget.");
    },
    get bestFor() {
      return t(
        "Titles you know will be watched soon, such as a show the household is part way through.",
      );
    },
    get default() {
      return t("No titles.");
    },
  },
  "speculative-warming": {
    get label() {
      return t("Speculative warming");
    },
    aliases: ["guess", "likely plays", "prefetch", "pinned only"],
    config: "cache.speculativeWarming",
    get summary() {
      return t(
        "Warms other likely plays when cache space is available; off limits it to pins, watchlists and current viewing.",
      );
    },
    tier: "more",
    get what() {
      return t(
        "When on, Ether also warms other titles it thinks are likely to be played. When off, automatic warming is limited to recent viewing, watchlist events and titles you pinned; next-episode warming still works.",
      );
    },
    get impact() {
      return t("Off reduces background downloads and indexer use; on spends more to guess ahead.");
    },
    get suggestion() {
      return t(
        "Leave on if you have spare bandwidth; turn off if background activity is a problem.",
      );
    },
    get default() {
      return t("On.");
    },
    related: ["allow-opening-and-resume-warming", "keep-warm", "preload-movies-and-tv"],
  },
  "include-in-your-shelf": {
    get label() {
      return t("Include in your shelf");
    },
    aliases: ["movies or tv", "shelf content", "episodes only"],
    config: "cache.preloadContent",
    get summary() {
      return t("Whether the preloaded shelf holds movies, TV episodes or both.");
    },
    tier: "more",
    get what() {
      return t("Chooses whether the preloaded shelf holds movies, TV episodes or both.");
    },
    get suggestion() {
      return t(
        "Pick the type your household watches most, so the allocation is not spent on the other.",
      );
    },
    get default() {
      return t("Both movies and TV.");
    },
    related: ["preload-movies-and-tv"],
  },
  "household-influence": {
    get label() {
      return t("Household influence");
    },
    aliases: ["popularity", "what we watch", "personalised", "taste"],
    config: "cache.preloadHouseholdWeight",
    get summary() {
      return t("How much familiar genres influence extra catalogue picks.");
    },
    tier: "more",
    get what() {
      return t(
        "In catalogue modes, a higher number gives more weight to genres your household watches.",
      );
    },
    get default() {
      return t("65.");
    },
    related: ["selection-strategy", "learn-from"],
  },
  "learn-from": {
    get label() {
      return t("Learn from");
    },
    aliases: ["plex home", "shared viewers", "whose history", "viewing history"],
    config: "cache.preloadHouseholdScope",
    get summary() {
      return t(
        "Whose viewing guides the shelf: the owner and Plex Home members, all active shared viewers, or viewers you choose.",
      );
    },
    tier: "more",
    get what() {
      return t(
        "Chooses whose viewing guides the shelf: the owner and Plex Home members, all active shared viewers, or specific viewers you tick. Specific viewers suits a household whose members are shared accounts rather than Plex Home profiles.",
      );
    },
    get default() {
      return t("The owner and Plex Home members.");
    },
    related: ["selection-strategy", "household-influence"],
  },
  "learn-from-viewers": {
    get label() {
      return t("Viewers to learn from");
    },
    aliases: ["specific viewers", "chosen viewers", "household members"],
    config: "cache.preloadHouseholdViewers",
    get summary() {
      return t("The viewers whose watching guides the shelf when Learn from is Specific viewers.");
    },
    tier: "more",
    get what() {
      return t(
        "When Learn from is Specific viewers, only the ticked viewers' history and in-progress shows choose what is preloaded. Inactive viewers are skipped.",
      );
    },
    get default() {
      return t("None: tick at least one viewer.");
    },
    related: ["learn-from", "selection-strategy"],
  },
  "episode-window-per-show": {
    get label() {
      return t("Episode window per show");
    },
    aliases: ["episodes ahead", "binge", "per show", "next episodes"],
    config: "cache.preloadEpisodesAhead",
    get summary() {
      return t("How many episodes ahead of each viewer's position Ether keeps preloaded per show.");
    },
    tier: "more",
    get what() {
      return t(
        "How many episodes ahead of each viewer's position Ether keeps preloaded for each show. You can set up to 24.",
      );
    },
    get impact() {
      return t("Larger windows keep more episodes per show and use the allocation faster.");
    },
    get suggestion() {
      return t("Leave at 3 unless people watch several episodes a night.");
    },
    get default() {
      return t("3 episodes.");
    },
    related: ["preload-allocation", "maximum-preloaded-titles"],
  },
  "household-history-window": {
    get label() {
      return t("Household history window");
    },
    aliases: ["history days", "viewing history", "lookback"],
    config: "cache.preloadHistoryDays",
    get summary() {
      return t("How many days of viewing history the shelf learns from.");
    },
    tier: "more",
    get what() {
      return t(
        "How many days of viewing history the shelf learns from, up to 730. Recent viewing counts more than older viewing.",
      );
    },
    get default() {
      return t("90 days.");
    },
    related: ["selection-strategy", "household-influence"],
  },
  "maximum-preloaded-titles": {
    get label() {
      return t("Maximum preloaded titles");
    },
    aliases: ["shelf limit", "title count", "max titles"],
    config: "cache.preloadMaxTitles",
    get summary() {
      return t("Limits how many titles Ether keeps or tries to preload at a time.");
    },
    tier: "more",
    get what() {
      return t(
        "In household-only mode, this limits the size of the shelf. In catalogue modes, it limits how many new titles Ether can try in one check.",
      );
    },
    get default() {
      return t("200 titles.");
    },
    related: ["preload-allocation"],
  },
  "preload-speed": {
    get label() {
      return t("Preload speed");
    },
    aliases: ["download speed", "bandwidth cap", "throttle", "mib per second"],
    config: "cache.preloadRateMiB",
    get summary() {
      return t("Caps the average preloading download rate; zero removes the cap.");
    },
    tier: "more",
    get what() {
      return t(
        "Caps the average download rate for preloading, in MiB per second. Zero removes the cap.",
      );
    },
    get impact() {
      return t(
        "A cap keeps preloading from using the whole connection. A low cap makes the shelf fill slowly.",
      );
    },
    get suggestion() {
      return t("Set a cap if preloading slows other devices on the network.");
    },
    get default() {
      return t("No cap.");
    },
    related: ["preload-movies-and-tv", "preload-during-playback"],
  },
  "keep-disk-space-free": {
    get label() {
      return t("Keep disk space free");
    },
    aliases: ["disk full", "free space", "reserve", "low disk"],
    config: "cache.preloadMinFreeBytes",
    get summary() {
      return t(
        "Preloading waits when free disk falls below this reserve; zero uses the 5 GiB default.",
      );
    },
    tier: "more",
    get what() {
      return t(
        "Preloading waits whenever free disk space is lower than this reserve. Zero uses the 5 GiB default.",
      );
    },
    get impact() {
      return t(
        "A larger reserve leaves more room for other things on the disk but may stop preloading earlier.",
      );
    },
    get default() {
      return t("5 GiB.");
    },
    related: ["preload-movies-and-tv", "media-disk-budget"],
  },
  "preload-during-playback": {
    get label() {
      return t("Preload during playback");
    },
    aliases: ["bandwidth during streaming", "pause preload", "concurrent downloads", "buffering"],
    config: "cache.preloadDuringPlayback",
    get summary() {
      return t("Lets whole-title preloading continue while viewers are streaming.");
    },
    tier: "more",
    get what() {
      return t(
        "When off, whole-title preloading pauses while anyone is streaming. When on, it continues alongside playback.",
      );
    },
    get impact() {
      return t(
        "On shares bandwidth between preloading and viewers, which can cause buffering on a slow connection.",
      );
    },
    get suggestion() {
      return t("Leave off unless your connection has plenty of spare capacity.");
    },
    get default() {
      return t("Off.");
    },
    related: ["preload-speed", "preload-movies-and-tv"],
  },

  // ---- Cache > Artwork --------------------------------------------------------
  "artwork-budget": {
    get label() {
      return t("Artwork budget");
    },
    aliases: ["image cache", "posters", "thumbnails", "disk space"],
    get summary() {
      return t("Whether the artwork cache sizes itself or stays within a fixed size.");
    },
    tier: "essential",
    get what() {
      return t(
        "Automatic sizes the artwork cache for you: about a tenth of the usable disk space, between 1 GiB and 10 GiB. Fixed size holds it to a size you choose.",
      );
    },
    get impact() {
      return t(
        "Artwork shares disk with the media cache. A small fixed size means posters are fetched again more often.",
      );
    },
    get suggestion() {
      return t("Leave on automatic.");
    },
    get default() {
      return t("Automatic.");
    },
    related: ["artwork-fixed-budget"],
  },
  "artwork-fixed-budget": {
    get label() {
      return t("Fixed size");
    },
    aliases: ["image cache size", "poster cache", "posters", "disk space"],
    get summary() {
      return t("The size limit for the artwork cache when it is not automatic.");
    },
    get what() {
      return t("The size limit for the artwork cache when it is not automatic.");
    },
    get impact() {
      return t("Kept artwork can end up over the limit; the page then warns you.");
    },
    related: ["artwork-budget"],
  },

  // ---- Edit cache policy drawer (global config; drawer has no view bar, so no tier is applied) ----
  "media-disk-budget": {
    get label() {
      return t("Media disk budget");
    },
    aliases: ["cache size", "disk full", "disk space", "storage limit", "cache limit"],
    config: "cache.budgetBytes",
    get summary() {
      return t("How much disk the media cache may use; zero allows unlimited space.");
    },
    get what() {
      return t(
        "The most disk the media cache may use for streamed segments, warmed openings and preloaded titles. At the limit, the oldest unprotected segments are removed first. Zero means no limit. Whatever you set, Ether also keeps at least 10 GiB or 5% of the volume free, whichever is smaller.",
      );
    },
    get impact() {
      return t(
        "A bigger budget keeps more watched content for replays and fewer re-downloads; a smaller one frees disk. Streams in progress and pinned titles are never removed to make room.",
      );
    },
    get suggestion() {
      return t("Leave at 50 GiB unless disk is tight or you want a bigger shelf.");
    },
    get default() {
      return t("50 GiB.");
    },
    related: ["preload-allocation", "retention-strategy", "expire-after-inactivity"],
  },
  "release-library-limit": {
    get label() {
      return t("Release library limit");
    },
    aliases: ["nzb storage", "saved nzbs", "torrent records", "disk space"],
    config: "cache.libraryBudgetBytes",
    get summary() {
      return t("Shared limit for saved NZBs and torrent records; zero means no limit.");
    },
    get what() {
      return t(
        "Limits the disk used by the saved NZBs and torrent records Ether keeps so releases need not be fetched again. When full, releases never replayed leave first. Zero means no limit.",
      );
    },
    get default() {
      return t("No limit.");
    },
    related: ["media-disk-budget"],
  },
  "retention-strategy": {
    get label() {
      return t("Retention strategy");
    },
    aliases: ["cache policy", "disk cache", "replay", "keep streamed", "eviction"],
    config: "cache.mode",
    get summary() {
      return t(
        "Whether streamed media is kept on disk at all, and whether repeat watches are favoured.",
      );
    },
    get what() {
      return t(
        "No disk cache stores no streamed segments on disk. Keep what is streamed holds fetched segments and removes the oldest when space is needed. Favour repeat watches does the same and also keeps repeat plays longer.",
      );
    },
    get impact() {
      return t(
        "No disk cache also stops background warming and preloading; titles are fetched fresh each play.",
      );
    },
    get suggestion() {
      return t(
        "Use Keep what is streamed for most homes; use Favour repeat watches if people rewatch titles.",
      );
    },
    get default() {
      return t("Keep what is streamed.");
    },
    related: ["replay-credit", "expire-after-inactivity", "media-disk-budget"],
  },
  "expire-after-inactivity": {
    get label() {
      return t("Expire after inactivity");
    },
    aliases: ["cache expiry", "ttl", "cleanup", "old cache", "disk full"],
    config: "cache.retentionDays",
    get summary() {
      return t(
        "Days since last use before cached bytes expire; zero keeps them until space is needed.",
      );
    },
    get what() {
      return t(
        "Cached media bytes unused for this many days are removed, up to 3650. Zero keeps them until the space is needed. The same number of days also decides when unused rendered posters are cleared from the artwork cache.",
      );
    },
    get default() {
      return t("Zero: keep until space is needed.");
    },
    related: ["retention-strategy", "media-disk-budget"],
  },
  "replay-credit": {
    get label() {
      return t("Replay credit");
    },
    aliases: ["rewatch", "repeat watches", "adaptive", "retention hours"],
    config: "cache.replayBoostHours",
    get summary() {
      return t("Extra hours of recency that repeat plays earn in adaptive mode.");
    },
    get what() {
      return t(
        "In Favour repeat watches, each replay of a title earns this many hours of extra retention, counting up to eight replays, and only for titles played in the last 30 days. You can set up to 720.",
      );
    },
    get default() {
      return t("Zero: no replay credit.");
    },
    related: ["retention-strategy"],
  },
  "resume-protection-share": {
    get label() {
      return t("Resume protection share");
    },
    aliases: ["continue watching", "protected cache", "partial watches", "eviction"],
    config: "cache.inProgressPinPercent",
    get summary() {
      return t("Largest share of the budget held for releases people are part-way through.");
    },
    get what() {
      return t(
        "The largest share of the media budget that part-watched titles may hold protected from clearing, from 1 to 100. When over, the least recently watched lose protection first.",
      );
    },
    get suggestion() {
      return t("Leave at 50%.");
    },
    get default() {
      return t("50%.");
    },
    related: ["keep-resume-points-warm", "resume-protection-age", "media-disk-budget"],
  },
  "resume-protection-age": {
    get label() {
      return t("Resume protection age");
    },
    aliases: ["abandoned", "stale resume", "protection expiry", "unwatched"],
    config: "cache.inProgressPinMaxAge",
    get summary() {
      return t("How long an abandoned title keeps its resume pin.");
    },
    get what() {
      return t(
        "How long a part-watched title nobody has watched keeps its protection from clearing. Zero uses the default.",
      );
    },
    get suggestion() {
      return t("Leave at 30 days.");
    },
    get default() {
      return t("30 days.");
    },
    related: ["keep-resume-points-warm", "resume-protection-share"],
  },

  // ---- Per-library object fields (Cache > Overview "Library caches") ----------
  "library-cache-space-used": {
    get label() {
      return t("Space used");
    },
    get summary() {
      return t("How much disk this library's cached files use.");
    },
    get what() {
      return t(
        "Shows how many bytes this library's downloaded files use on disk and how many files that is. These are files the plugin downloaded for quick opening, such as disc images, and they are separate from streamed media segments.",
      );
    },
    get impact() {
      return t(
        "Read-only. The files count toward the shared pool for plugin libraries, which is 10 GiB by default. A cap you have set replaces that figure, and the pool also shrinks when the disk is nearly full, so it can be smaller. When the plugin cache shares the media cache, the media cache budget applies instead.",
      );
    },
    related: ["library-cache-keep-at-most", "media-disk-budget"],
  },
  "library-cache-keep-at-most": {
    get label() {
      return t("Keep at most");
    },
    get summary() {
      return t(
        "Most cached files kept for this library; zero uses the plugin's default or the media budget.",
      );
    },
    get what() {
      return t(
        "Sets the most disk this library's downloaded files may use. When it is full, the least recently opened files are removed to make room; files being read and active downloads are never removed for it. Zero uses the built-in 2 GiB per library, or the media cache budget when the plugin cache shares the media volume.",
      );
    },
    get impact() {
      return t(
        "A smaller limit saves disk but means files are downloaded again more often. All libraries also share one pool, so the pool can force removals before this limit is reached.",
      );
    },
    get default() {
      return t("Zero: 2 GiB per library, or the media cache budget when shared with it.");
    },
    related: ["library-cache-forget-after", "media-disk-budget"],
  },
  "library-cache-forget-after": {
    get label() {
      return t("Forget files after");
    },
    get summary() {
      return t(
        "Days before this library's unused cached files are removed; zero keeps them until space is needed.",
      );
    },
    get what() {
      return t(
        "Sets how many days a downloaded file is kept after it was fetched. Once older, it is removed the next time the cache is swept or space is needed. Zero keeps files until space is needed. Unfinished downloads are dropped after at most 24 hours, or sooner if this is shorter.",
      );
    },
    get impact() {
      return t("Shorter times free disk sooner but make Ether fetch the file again.");
    },
    get default() {
      return t("Zero: keep until space is needed.");
    },
    related: ["library-cache-keep-at-most"],
  },
  "library-cache-cached-files": {
    get label() {
      return t("Cached files");
    },
    get summary() {
      return t("Clear this library's old cached files, or delete all of them.");
    },
    get what() {
      return t(
        "Clear old files runs the cleanup now: it removes files past the forget time and the least recently opened files until the library is under its limit, but never files being read. Delete all removes this library's downloaded files after you confirm; files the plugin has marked to keep, or that are in use, may be left in place.",
      );
    },
    get impact() {
      return t(
        "Deleted files are downloaded again the next time they are needed, using bandwidth and slowing that open.",
      );
    },
    get avoidWhen() {
      return t("Someone is using the library's files and you do not want them re-fetched.");
    },
  },
};
