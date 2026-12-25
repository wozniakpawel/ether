import { t } from "../../i18n";
import type { Explain } from "./index";

/** Playback pages. Sources: orchestration/artifacts/console-redesign/build/sources-stage1.md */
export const entries: Record<string, Explain> = {
  // ---- Playback > Audio ------------------------------------------------------
  "audio-languages": {
    tier: "essential",
    get label() {
      return t("Audio languages");
    },
    aliases: ["dub", "dubbed", "wrong language", "language", "audio track"],
    get summary() {
      return t("The languages you want to hear, in order.");
    },
    get what() {
      return t("Ether starts the first language in this list that a file has a sound track for.");
    },
    get impact() {
      return t(
        "Changes which sound track starts and which release Ether prefers, so a different release can win. A viewer who sets their own list uses that instead of this one.",
      );
    },
    get bestFor() {
      return t(
        "A household that watches in a language other than the one your library is set up in.",
      );
    },
    get avoidWhen() {
      return t("Everyone watches in the library's language; the empty default already does that.");
    },
    get suggestion() {
      return t(
        "List the languages people actually watch in, most wanted first (for example English, then Japanese).",
      );
    },
    get default() {
      return t("Empty: Ether uses your library's language, English unless you changed it.");
    },
    related: ["prefer-the-original-language"],
  },
  "prefer-the-original-language": {
    tier: "more",
    get label() {
      return t("Prefer the original language");
    },
    aliases: ["original audio", "subbed", "anime", "foreign film", "dub"],
    get summary() {
      return t(
        "Plays a title's original spoken language first, so a Japanese film stays Japanese.",
      );
    },
    get what() {
      return t(
        "When a title has its original language as a sound track, Ether starts that one first. Your audio languages come next, as the fallback. It also affects which release ranks higher.",
      );
    },
    get bestFor() {
      return t("Viewers who would rather hear the original with subtitles than a dub.");
    },
    get avoidWhen() {
      return t(
        "The household watches dubs, or a title's original language is one nobody understands and subtitles are off.",
      );
    },
    get suggestion() {
      return t("Turn it on if you use subtitles anyway; leave it off if you rely on dubs.");
    },
    get default() {
      return t("Off.");
    },
    related: ["audio-languages"],
  },
  "normalize-loudness": {
    tier: "more",
    get label() {
      return t("Normalize loudness");
    },
    aliases: ["volume", "too quiet", "too loud", "loudnorm", "lufs", "volume jumps"],
    get summary() {
      return t(
        "Evens out volume between titles, so a quiet film and a loud one play at a similar level.",
      );
    },
    get what() {
      return t(
        "Ether runs the sound through a loudness filter aimed at -16 LUFS (a standard loudness level), with peaks held to -1.5 dB. The result is a steadier volume from one title to the next.",
      );
    },
    get impact() {
      return t(
        "The server has to re-encode the sound instead of passing it on untouched, which uses more server power.",
      );
    },
    get bestFor() {
      return t("When you keep reaching for the volume control between titles.");
    },
    get avoidWhen() {
      return t(
        "You pass sound to a receiver that should get the original track (for example lossless or Atmos).",
      );
    },
    get suggestion() {
      return t("Leave off unless volume jumps bother you; turn on for a bedroom or desk setup.");
    },
    get default() {
      return t("Off.");
    },
    related: ["night-mode-compression"],
  },
  "night-mode-compression": {
    tier: "more",
    get label() {
      return t("Night mode compression");
    },
    aliases: ["night mode", "quiet dialogue", "dynamic range", "drc", "volume at night"],
    get summary() {
      return t(
        "Narrows the gap between quiet and loud moments, so speech stays clear and explosions are less jarring.",
      );
    },
    get what() {
      return t(
        "Ether applies a compressor to the sound (ratio 4 to 1, with make-up gain) that lifts quiet passages relative to loud ones.",
      );
    },
    get impact() {
      return t("The server has to re-encode the sound instead of passing it on untouched.");
    },
    get bestFor() {
      return t("Late-night viewing, or when dialogue is hard to hear.");
    },
    get avoidWhen() {
      return t("You want the film's full dynamic range, for example on a home cinema system.");
    },
    get suggestion() {
      return t("Turn on for viewers who watch at night; most people leave it off.");
    },
    get default() {
      return t("Off.");
    },
    related: ["normalize-loudness", "boost-centre-channel-dialogue"],
  },
  "boost-centre-channel-dialogue": {
    tier: "more",
    get label() {
      return t("Boost centre-channel dialogue");
    },
    aliases: ["dialog", "cant hear speech", "surround downmix", "mumbling", "center channel"],
    get summary() {
      return t(
        "Makes speech louder on surround tracks by mixing the centre speaker into left and right.",
      );
    },
    get what() {
      return t(
        "On tracks with six or more channels, Ether mixes the centre channel (where speech sits) into the left and right channels. The result is a two-channel stereo sound.",
      );
    },
    get impact() {
      return t(
        "Only tracks with six or more channels are affected. Surround sound is lost for those tracks, and the server re-encodes the sound.",
      );
    },
    get bestFor() {
      return t("Playing surround films on stereo speakers or a TV where voices are faint.");
    },
    get avoidWhen() {
      return t("You have a surround system: you would lose the surround sound.");
    },
    get suggestion() {
      return t("Turn on only for viewers on stereo speakers or TV speakers.");
    },
    get default() {
      return t("Off.");
    },
    related: ["night-mode-compression"],
  },

  // ---- Playback > Subtitles (household record, not server config) -------------
  "subtitle-languages": {
    get label() {
      return t("Subtitle languages");
    },
    aliases: ["subs", "captions", "cc", "wrong subtitle language"],
    get summary() {
      return t("The languages you want subtitles in, in order.");
    },
    tier: "essential",
    get what() {
      return t(
        "When Ether picks a subtitle track, it takes the first language in this list that the file has. The same list also decides which languages Ether looks for when it downloads or translates a missing subtitle.",
      );
    },
    get impact() {
      return t(
        "Nothing is converted. A viewer who sets their own list uses that one instead of this one.",
      );
    },
    get bestFor() {
      return t("A household that wants subtitles in a language other than the library's.");
    },
    get avoidWhen() {
      return t("Nobody uses subtitles; the setting has no effect while subtitles stay off.");
    },
    get suggestion() {
      return t("List the languages people actually read, most wanted first.");
    },
    related: ["show-subtitles", "subtitle-style", "translateMissing"],
  },
  "show-subtitles": {
    get label() {
      return t("Show subtitles");
    },
    aliases: ["subs on", "forced subtitles", "captions", "auto subtitles", "foreign parts"],
    get summary() {
      return t("When subtitles turn on by themselves.");
    },
    tier: "essential",
    get what() {
      return t(
        "Sets when Ether turns a subtitle track on without being asked. Off unless I turn them on shows only forced subtitles when the audio is in a language you do not use. Forced tracks only shows only forced subtitles for foreign-language parts and signs. Only for foreign audio shows full subtitles when the audio is in another language, and forced ones for foreign parts otherwise. Always on shows subtitles whenever a track in your language is available.",
      );
    },
    get impact() {
      return t(
        "A viewer's manual subtitle choice always wins. Burned-in subtitles make the server re-encode the video, but Ether sends text subtitles alongside the video instead when it can.",
      );
    },
    get bestFor() {
      return t(
        "Always on suits viewers who always read subtitles; Only for foreign audio suits people who watch in a mix of languages.",
      );
    },
    get avoidWhen() {
      return t("Always on is a poor fit for a household that rarely needs subtitles.");
    },
    get default() {
      return t("Off unless I turn them on.");
    },
    related: ["subtitle-languages", "subtitle-style"],
  },
  "subtitle-style": {
    get label() {
      return t("Subtitle style");
    },
    aliases: ["sdh", "hearing impaired", "forced", "captions", "subs"],
    get summary() {
      return t("Which kind of subtitle track Ether prefers when a title has several.");
    },
    tier: "more",
    get what() {
      return t(
        "When a title has more than one subtitle track in your language, Ether prefers the kind chosen here: normal, SDH (for the hearing impaired, with sound descriptions) or forced (only foreign-language parts and signs).",
      );
    },
    get impact() {
      return t("Changes which track starts. No extra server work.");
    },
    get bestFor() {
      return t("SDH for viewers who are deaf or hard of hearing.");
    },
    get avoidWhen() {
      return t(
        "Titles with a single subtitle track per language, where there is nothing to choose between.",
      );
    },
    get default() {
      return t("Normal.");
    },
    related: ["subtitle-languages", "show-subtitles"],
  },
  translateMissing: {
    get label() {
      return t("Translate missing subtitles with AI");
    },
    aliases: ["machine translation", "no subtitles", "missing subs", "auto translate", "llm"],
    config: "subtitles.translateMissing",
    get summary() {
      return t(
        "When no subtitle exists in the viewer's language, translates an existing text track in the background.",
      );
    },
    tier: "essential",
    get what() {
      return t(
        "When playback has started and no subtitle in the viewer's preferred language can be found, Ether translates one of the title's existing text subtitle tracks into that language and attaches it. It runs in the background, so the translated track appears after playback begins.",
      );
    },
    get impact() {
      return t(
        "Uses the AI language service Ether is set up with, which can cost money or quota there. Needs a text subtitle track to translate from. Viewers who picked a subtitle by hand, or turned subtitles off, are skipped.",
      );
    },
    get bestFor() {
      return t(
        "Households that watch foreign titles where providers rarely have subtitles in your language.",
      );
    },
    get avoidWhen() {
      return t(
        "You have no AI language service set up, or do not want machine-translated subtitles.",
      );
    },
    get suggestion() {
      return t(
        "Turn on if viewers regularly hit titles with no subtitles in their language; otherwise leave off.",
      );
    },
    get default() {
      return t("Off.");
    },
    related: ["subtitle-languages", "show-subtitles"],
  },

  // ---- Playback > Streams & transcoding ---------------------------------------
  mediaDelivery: {
    get label() {
      return t("Delivery");
    },
    aliases: ["direct play", "relay", "proxy", "remote playback", "direct stream"],
    config: "server.mediaDelivery",
    get summary() {
      return t("Whether apps may play straight from the source or always go through Ether.");
    },
    tier: "essential",
    get what() {
      return t(
        "Relay through Ether sends every direct-play file through the server. Auto lets an app fetch the file straight from the source for remote viewers and for local starts on a source that has delivered well before. Redirect to the source sends apps to the source whenever it can. Ether falls back to relaying when the link is not a plain public HTTPS address, may carry credentials, or the source host failed recently.",
      );
    },
    get impact() {
      return t(
        "Direct delivery saves the server's upload bandwidth and can start sooner. Ether does not count that traffic in its bandwidth stats. Remote viewers are relayed anyway when you set an upload speed or a remote bitrate limit, so those limits can apply. Applies to every app.",
      );
    },
    get bestFor() {
      return t("Servers with limited upload bandwidth.");
    },
    get avoidWhen() {
      return t(
        "You need every byte to pass through Ether, for example to count it or to apply bandwidth limits.",
      );
    },
    get suggestion() {
      return t("Keep Auto. Choose Relay only if you need all traffic to pass through the server.");
    },
    get default() {
      return t("Auto.");
    },
    related: ["remoteUploadBudgetKbps"],
  },
  defaultStreamLimit: {
    get label() {
      return t("Streams per viewer");
    },
    aliases: [
      "concurrent streams",
      "stream cap",
      "max streams",
      "simultaneous streams",
      "per user limit",
    ],
    config: "server.defaultStreamLimit",
    get summary() {
      return t(
        "Default number of simultaneous streams for each viewer. 0 means unlimited; the default is 2.",
      );
    },
    tier: "essential",
    get what() {
      return t(
        "Sets how many streams one viewer can play at the same time. A viewer who is over the limit cannot start another stream. A limit set on the viewer's own page replaces this number, and a viewer set to unlimited ignores it.",
      );
    },
    get impact() {
      return t(
        "Counts against the server-wide limit too. A low number protects the server from one account running many streams, for example a shared login.",
      );
    },
    get bestFor() {
      return t(
        "Households that share logins with friends, to keep one account from using every slot.",
      );
    },
    get avoidWhen() {
      return t("One viewer legitimately watches on several screens at once.");
    },
    get suggestion() {
      return t(
        "The default of 2 streams per viewer suits most homes; raise it for a viewer who often watches on three or more screens, or set that viewer's own limit on their page.",
      );
    },
    get default() {
      return t("2 streams per viewer.");
    },
    related: ["maxStreams"],
  },
  maxStreams: {
    get label() {
      return t("Server-wide limit");
    },
    aliases: [
      "concurrent streams",
      "server cap",
      "stream cap",
      "too many streams",
      "usenet connections",
    ],
    config: "server.maxStreams",
    get summary() {
      return t(
        "Most streams the whole server plays at once. 0 sets it from your Usenet connections.",
      );
    },
    tier: "essential",
    get what() {
      return t(
        "Caps how many streams the whole server plays at once, across all viewers. With 0, streams that use Usenet are limited to one per eight connections from your enabled main Usenet providers, rounded up; eight is a planning estimate, not a fixed rule. Streams that do not use Usenet, such as Easynews, debrid or local files, are not counted by this automatic limit. With no Usenet connections, 0 means no limit.",
      );
    },
    get impact() {
      return t(
        "Protects the server and your Usenet connections from overload. A viewer over the limit cannot start another stream. A number you set here counts every stream, whatever its source.",
      );
    },
    get bestFor() {
      return t(
        "Servers whose network, processor or provider connections cannot carry many streams.",
      );
    },
    get avoidWhen() {
      return t("You rarely have more than a few viewers; the automatic limit is already enough.");
    },
    get suggestion() {
      return t(
        "Leave at 0 so the limit follows your Usenet connections; set a number only to hold the server below that.",
      );
    },
    get default() {
      return t("0 (automatic).");
    },
    related: ["defaultStreamLimit", "maxTranscodes"],
  },
  seekPreviews: {
    get label() {
      return t("Seek previews");
    },
    aliases: ["thumbnails", "trickplay", "scrub", "bif", "preview images"],
    config: "transcode.seekPreviews",
    get summary() {
      return t("Shows thumbnails while scrubbing.");
    },
    tier: "more",
    get what() {
      return t(
        "Ether makes small preview pictures from the video as it plays, and apps show them while a viewer drags the seek bar. The pictures fill in as playback progresses and are kept in the data folder.",
      );
    },
    get impact() {
      return t(
        "Uses some processor time while pictures are made and a little disk space. Turning it off removes the thumbnails from the seek bar.",
      );
    },
    get bestFor() {
      return t("Viewers who skip around in long films.");
    },
    get avoidWhen() {
      return t("The server is very low on processor or disk and nobody uses the thumbnails.");
    },
    get suggestion() {
      return t("Leave on.");
    },
    get default() {
      return t("On.");
    },
    related: ["plexMediaDir"],
  },
  plexMediaDir: {
    get label() {
      return t("Plex thumbnail folder");
    },
    aliases: ["plex thumbnails", "bif", "trickplay", "media preview generator", "bundle"],
    config: "transcode.plexMediaDir",
    get summary() {
      return t("Reuses seek thumbnails a Plex server already made.");
    },
    tier: "expert",
    get what() {
      return t(
        "The Media folder inside a Plex Media Server's data folder. Ether shows the thumbnails stored there for the same local files. It only reads the folder, and the Plex server does not have to be running.",
      );
    },
    get impact() {
      return t(
        "Local files get complete thumbnails right away. Files without a match and streamed titles keep using Ether's own. Seek previews must be on.",
      );
    },
    get bestFor() {
      return t("Running Ether beside a Plex server that uses the same files.");
    },
    get avoidWhen() {
      return t("No Plex server has made thumbnails for these files.");
    },
    get suggestion() {
      return t(
        "In Docker, mount the folder read-only and enter its path inside Ether's container, for example /plex/Media.",
      );
    },
    get default() {
      return t("Empty (off).");
    },
    related: ["seekPreviews"],
  },
  videoTranscoding: {
    get label() {
      return t("Video transcoding");
    },
    aliases: ["transcode", "reencode", "convert video", "h264", "never transcode"],
    config: "transcode.videoTranscoding",
    get summary() {
      return t("Turn off to never re-encode video for movies and shows.");
    },
    tier: "essential",
    get what() {
      return t(
        "With Off, Ether never re-encodes video for movies and shows. Direct play, repackaging (remux), and audio or subtitle conversion still work. A title whose video the app cannot play as it is then fails to play, and Ether looks for another version instead. Live TV is not affected.",
      );
    },
    get impact() {
      return t(
        "Removes the heaviest load on the server. Apps that cannot play a file's video get an error or a different version. Also makes Ether prefer releases the device can play directly.",
      );
    },
    get bestFor() {
      return t(
        "A weak server with no hardware acceleration, or a household whose devices play everything directly.",
      );
    },
    get avoidWhen() {
      return t(
        "Some devices cannot play your files' video, or remote viewers need lower bitrates.",
      );
    },
    get suggestion() {
      return t("Leave on unless the server cannot keep up with video conversion.");
    },
    get default() {
      return t("On.");
    },
    related: ["hwAccel", "maxTranscodes", "preferDirectVersions", "remoteUploadBudgetKbps"],
  },
  hwAccel: {
    get label() {
      return t("Hardware acceleration");
    },
    aliases: ["gpu", "nvenc", "quick sync", "qsv", "vaapi", "videotoolbox"],
    config: "transcode.hwAccel",
    get summary() {
      return t("Which graphics chip converts video when an app cannot play the file as it is.");
    },
    tier: "more",
    get what() {
      return t(
        "Automatic uses this computer's graphics chip to convert video when an app cannot play the file as it is. You can pick a specific kind (VideoToolbox, NVENC, Quick Sync, VA-API) or Off to convert with the processor only.",
      );
    },
    get impact() {
      return t(
        "A graphics chip converts video with far less processor use than software does. A wrong choice fails or falls back to the processor.",
      );
    },
    get bestFor() {
      return t("Any server with a graphics chip that supports one of the listed kinds.");
    },
    get avoidWhen() {
      return t("Converted video looks wrong or fails to start; then try Off.");
    },
    get suggestion() {
      return t("Keep Automatic; pick a specific kind only if detection chooses wrongly.");
    },
    get default() {
      return t("Automatic.");
    },
    related: ["vaapiDevice", "maxTranscodes", "videoTranscoding"],
  },
  vaapiDevice: {
    get label() {
      return t("VA-API device");
    },
    aliases: ["intel gpu", "renderd128", "dri", "amd gpu", "va-api"],
    config: "transcode.vaapiDevice",
    get summary() {
      return t(
        "The Linux graphics device to convert video with. Leave empty unless conversion fails.",
      );
    },
    tier: "expert",
    get what() {
      return t(
        "Names the Linux graphics device that VA-API conversion uses, for example /dev/dri/renderD128. Empty lets Ether find one itself.",
      );
    },
    get impact() {
      return t("A wrong path stops hardware conversion from working.");
    },
    get bestFor() {
      return t("Machines with more than one graphics device, where Ether picks the wrong one.");
    },
    get avoidWhen() {
      return t("Conversion already works, and any system that does not use VA-API.");
    },
    get suggestion() {
      return t("Leave empty. Set it only if converted video fails to start.");
    },
    get default() {
      return t("Empty (automatic).");
    },
    related: ["hwAccel"],
  },
  maxTranscodes: {
    get label() {
      return t("Simultaneous transcodes");
    },
    aliases: ["concurrent transcodes", "transcode limit", "cpu load", "gpu sessions"],
    config: "transcode.maxTranscodes",
    get summary() {
      return t("How many videos can be converted at once.");
    },
    tier: "essential",
    get what() {
      return t(
        "Limits how many video conversions run at the same time. When all places are in use, a stream that needs conversion waits for one to free up.",
      );
    },
    get impact() {
      return t(
        "Each conversion uses processor or graphics-chip time. A higher number lets more people convert at once but can make every stream stutter on a weak server.",
      );
    },
    get bestFor() {
      return t(
        "Raising it on a server with a strong graphics chip; keeping it low on a small machine.",
      );
    },
    get avoidWhen() {
      return t("Most devices play your files directly, so conversions are rare.");
    },
    get suggestion() {
      return t("Start with Automatic. Use a manual limit to reserve capacity for other work.");
    },
    get default() {
      return t("Automatic. Uses 2 until there is a reliable hardware test result.");
    },
    related: ["hwAccel", "maxStreams", "pauseReleaseMinutes", "videoTranscoding"],
  },
  pauseReleaseMinutes: {
    get label() {
      return t("Release paused transcodes after");
    },
    aliases: ["paused stream", "idle transcode", "free encoder", "pause timeout"],
    config: "transcode.pauseReleaseMinutes",
    get summary() {
      return t("Minutes before a paused video stream frees its encoder.");
    },
    tier: "more",
    get what() {
      return t(
        "When a viewer pauses a converted stream, Ether holds its place for this many minutes. After that it frees the encoder, and the player can resume from the same place when an encoder is available. 0 uses 15 minutes. The range is 0 to 1440.",
      );
    },
    get impact() {
      return t(
        "A longer time keeps a place reserved for people who step away, which can keep others from converting. A shorter time frees the server sooner but means a short wait to resume.",
      );
    },
    get bestFor() {
      return t("A shorter time on a server with few conversion places.");
    },
    get avoidWhen() {
      return t("Viewers often pause for long breaks and need an instant resume.");
    },
    get suggestion() {
      return t("Keep the 15-minute default.");
    },
    get default() {
      return t("0 (15 minutes).");
    },
    related: ["maxTranscodes"],
  },
  throttleSeconds: {
    get label() {
      return t("Throttle buffer (seconds)");
    },
    aliases: ["buffering", "transcode buffer", "read ahead", "throttling"],
    config: "transcode.throttleSeconds",
    get summary() {
      return t("How far ahead of the viewer Ether prepares video before it pauses the work.");
    },
    tier: "more",
    get what() {
      return t(
        "Sets how far ahead of the player Ether prepares video before it pauses its work, for every app (16 to 600 seconds; Live TV is not affected). 0 uses the built-in distance: 16 seconds when converting, two minutes when copying.",
      );
    },
    get impact() {
      return t(
        "A larger number survives short network drops but uses more processor, disk and download quota for video that may never be watched.",
      );
    },
    get bestFor() {
      return t("Viewers on shaky connections, where a bigger buffer rides out drops.");
    },
    get avoidWhen() {
      return t("The server is short on processor, disk or download quota.");
    },
    get suggestion() {
      return t("Keep 0 unless viewers' streams stall on short network drops; then try 60.");
    },
    get default() {
      return t("0 (built-in distances).");
    },
    related: ["maxTranscodes"],
  },
  remoteUploadBudgetKbps: {
    get label() {
      return t("Internet upload speed");
    },
    aliases: [
      "upload bandwidth",
      "remote streaming",
      "bandwidth limit",
      "isp upload",
      "buffering remote",
    ],
    config: "transcode.remoteUploadBudgetKbps",
    get summary() {
      return t("Total upload speed available to remote streams. 0 turns the shared budget off.");
    },
    tier: "more",
    get what() {
      return t(
        "Tells Ether how much upload speed your connection has for streams to viewers outside your home. Ether keeps about 85% of it for remote streams and shares that between them, lowering a stream's bitrate when needed so they fit. Streams that cannot be converted, and viewers at home, are not capped.",
      );
    },
    get impact() {
      return t(
        "Remote streams may be re-encoded at lower quality so they all fit, which uses server processing power. With a value set, remote viewers are also relayed through Ether instead of going straight to the source.",
      );
    },
    get bestFor() {
      return t("Homes with a modest upload speed and more than one remote viewer.");
    },
    get avoidWhen() {
      return t("You have plenty of upload speed, or video transcoding is off.");
    },
    get suggestion() {
      return t(
        "Enter your real upload speed in kbps (for example 20000 for 20 Mbps) if remote streams buffer; otherwise leave 0.",
      );
    },
    get default() {
      return t("0 (off).");
    },
    related: ["mediaDelivery", "videoTranscoding"],
  },
  sourceMaxHeight: {
    get label() {
      return t("Enhance sources up to");
    },
    aliases: ["upscale", "rtx video", "super resolution", "nvidia enhance", "vsr"],
    config: "transcode.rtxVideo.sourceMaxHeight",
    get summary() {
      return t("Videos taller than this play normally, without enhancement.");
    },
    tier: "more",
    get what() {
      return t(
        "Sets the tallest source video that Ether will enhance (upscale with an NVIDIA RTX graphics card). Anything taller plays as it is. The range is 144 to 2160 pixels of height.",
      );
    },
    get impact() {
      return t("A taller limit lets more titles be enhanced, which uses more graphics-card power.");
    },
    get bestFor() {
      return t("Setting it to the height of your lower-quality videos, such as 720.");
    },
    get avoidWhen() {
      return t("Enhancement is off.");
    },
    get suggestion() {
      return t("Keep 720 so only low-resolution video is enhanced.");
    },
    get default() {
      return t("720 pixels.");
    },
    related: ["targetMaxHeight"],
  },
  targetMaxHeight: {
    get label() {
      return t("Enhanced resolution limit");
    },
    aliases: ["upscale", "4k", "2160p", "rtx video", "super resolution"],
    config: "transcode.rtxVideo.targetMaxHeight",
    get summary() {
      return t("The tallest picture enhancement is allowed to produce.");
    },
    tier: "more",
    get what() {
      return t(
        "Sets the tallest picture that enhancement may produce. The range is 144 to 2160 pixels of height.",
      );
    },
    get impact() {
      return t("A taller result needs more graphics-card power and more bandwidth to the viewer.");
    },
    get bestFor() {
      return t("Matching it to your screens, for example 1080 for a 1080p TV.");
    },
    get avoidWhen() {
      return t("Enhancement is off.");
    },
    get suggestion() {
      return t("Keep 1080 unless your screens are 4K.");
    },
    get default() {
      return t("1080 pixels.");
    },
    related: ["sourceMaxHeight"],
  },
  executablePath: {
    get label() {
      return t("NVEnc executable path");
    },
    aliases: ["nvencc", "nvenc path", "rtx binary"],
    config: "transcode.rtxVideo.executablePath",
    get summary() {
      return t("Leave empty and Ether sets this up itself.");
    },
    tier: "expert",
    get what() {
      return t(
        "The path to the NVEncC program used for RTX enhancement. Empty makes Ether use its own managed copy or one found on the system path. A path you fill in is never replaced.",
      );
    },
    get impact() {
      return t("A wrong path stops enhancement from working.");
    },
    get bestFor() {
      return t("Setups that supply their own NVEncC program.");
    },
    get avoidWhen() {
      return t("Enhancement already works.");
    },
    get suggestion() {
      return t("Leave empty.");
    },
    get default() {
      return t("Empty (Ether manages it).");
    },
  },
  ffmpegPath: {
    get label() {
      return t("ffmpeg path");
    },
    aliases: ["ffmpeg binary", "custom ffmpeg", "encoder path"],
    config: "transcode.ffmpegPath",
    get summary() {
      return t("Leave empty to use the bundled ffmpeg.");
    },
    tier: "expert",
    get what() {
      return t(
        "Names the ffmpeg program Ether uses to convert video. Empty uses the copy Ether includes, then one on the system path.",
      );
    },
    get impact() {
      return t(
        "A different build can change which hardware conversions work. A wrong path stops conversion.",
      );
    },
    get bestFor() {
      return t(
        "Setups that need their own ffmpeg build, for example for a special graphics driver.",
      );
    },
    get avoidWhen() {
      return t("Conversion already works.");
    },
    get suggestion() {
      return t("Leave empty.");
    },
    get default() {
      return t("Empty (bundled ffmpeg).");
    },
    related: ["ffprobePath"],
  },
  ffprobePath: {
    get label() {
      return t("ffprobe path");
    },
    aliases: ["ffprobe binary", "media info", "probe path"],
    config: "transcode.ffprobePath",
    get summary() {
      return t("Leave empty to use the program Ether includes.");
    },
    tier: "expert",
    get what() {
      return t(
        "Names the ffprobe program Ether uses to read a file's video and audio details. Empty uses the copy Ether includes.",
      );
    },
    get impact() {
      return t("A wrong path stops Ether from reading file details.");
    },
    get bestFor() {
      return t("Setups that supply their own ffprobe.");
    },
    get avoidWhen() {
      return t("Everything already works.");
    },
    get suggestion() {
      return t("Leave empty.");
    },
    get default() {
      return t("Empty (included program).");
    },
    related: ["ffmpegPath"],
  },
  tempDir: {
    get label() {
      return t("Temporary folder");
    },
    aliases: ["transcode folder", "scratch", "temp files", "disk full", "transcode cache"],
    config: "transcode.tempDir",
    get summary() {
      return t("Where converted video is written while it plays.");
    },
    tier: "expert",
    get what() {
      return t(
        'The folder where Ether writes converted video while it plays. Empty uses the folder named "transcode" inside Ether\'s data folder.',
      );
    },
    get impact() {
      return t(
        "A slow disk makes converted video start slowly or stutter; a small one can fill up while several streams convert. The user guide advises keeping this on local storage, not a network share.",
      );
    },
    get bestFor() {
      return t(
        "Moving it to a fast local disk, such as an SSD, with room for several converted streams.",
      );
    },
    get avoidWhen() {
      return t("The default folder is already on a fast local disk.");
    },
    get suggestion() {
      return t(
        "Leave it unless the data folder is on slow or small storage; then pick a fast local disk.",
      );
    },
    get default() {
      return t('The "transcode" folder inside the data folder.');
    },
    related: ["maxTranscodes"],
  },
  preferDirectVersions: {
    get label() {
      return t("Prefer versions this device can play directly");
    },
    aliases: ["direct play", "avoid transcoding", "compatible version", "device compatibility"],
    config: "resolver.preferDirectVersions",
    get summary() {
      return t("How strongly Ether favours releases the device can play without conversion.");
    },
    tier: "more",
    get what() {
      return t(
        "When Ether picks a version automatically, it weighs whether the device can play it without converting. Off ignores that. Prefer gives it a mild weight, Strong a heavy one. Only drops versions that need a video conversion whenever one that plays directly exists.",
      );
    },
    get impact() {
      return t(
        "Stronger settings save server processing power and avoid conversions, but can pick a version you would otherwise rank lower. Only affects the automatic choice, not a version a viewer picks.",
      );
    },
    get bestFor() {
      return t("Servers that struggle with video conversion.");
    },
    get avoidWhen() {
      return t("The server converts video easily and you always want the top-ranked release.");
    },
    get suggestion() {
      return t(
        "Keep Prefer; choose Strong or Only if the server is weak or video transcoding is off.",
      );
    },
    get default() {
      return t("Prefer.");
    },
    related: ["videoTranscoding", "maxTranscodes"],
  },
  latencyProfile: {
    get label() {
      return t("Live TV delay");
    },
    aliases: ["live delay", "low latency", "buffering", "live tv lag", "stutter"],
    config: "liveTV.latencyProfile",
    get summary() {
      return t("How close to live everyone watches. Less delay can mean more interruptions.");
    },
    tier: "more",
    get what() {
      return t(
        "Sets how far behind the live broadcast viewers watch. Low aims for about 3 seconds, Automatic about 6 seconds, and Stable about 12 seconds. It applies to every Live TV app.",
      );
    },
    get impact() {
      return t(
        "A shorter delay uses shorter pieces of video, which leaves less room to ride out network slowdowns and can cause more interruptions. A longer delay is smoother but shows the action later.",
      );
    },
    get bestFor() {
      return t("Low for sport on a fast, wired network; Stable for Wi-Fi or remote viewers.");
    },
    get avoidWhen() {
      return t("Low on weak Wi-Fi.");
    },
    get suggestion() {
      return t("Keep Automatic; choose Stable if Live TV buffers.");
    },
    get default() {
      return t("Automatic.");
    },
  },
  "disc-menus": {
    get label() {
      return t("Disc menus");
    },
    aliases: ["dvd", "blu-ray", "bluray", "iso", "bdmv", "disc image"],
    get summary() {
      return t("Lets apps open DVD and Blu-ray menus from full-disc copies.");
    },
    tier: "essential",
    get what() {
      return t(
        "When a title is a full disc copy (a DVD or Blu-ray image), apps can open the disc's own menus instead of going straight to the film. DVD menus and standard Blu-ray menus work without any download.",
      );
    },
    get impact() {
      return t(
        "Menus are drawn by the server, so using them adds some server work for those sessions. An operator can lock this off for the whole server.",
      );
    },
    get bestFor() {
      return t("Libraries with full-disc copies where you want the original menus.");
    },
    get avoidWhen() {
      return t("You have no full-disc copies.");
    },
    get suggestion() {
      return t("Leave on if you keep disc copies.");
    },
    get default() {
      return t("On.");
    },
    related: ["disc-menus-java"],
  },
  "disc-menus-java": {
    get label() {
      return t("Blu-ray Java menus");
    },
    aliases: ["bd-j", "bluray java", "bdj", "interactive menu"],
    get summary() {
      return t("Allows the interactive Java menus some Blu-ray discs use.");
    },
    tier: "more",
    get what() {
      return t(
        "Some Blu-ray discs need Java to run their menus. Turning this on downloads about 41 MB and lets Ether run them. Without it, a disc that needs Java plays its main feature instead.",
      );
    },
    get impact() {
      return t(
        "A one-time download of about 41 MB and some server work while a Java menu runs. It depends on Disc menus being on, and an operator can lock it off.",
      );
    },
    get bestFor() {
      return t("Libraries with Blu-ray disc copies whose menus matter.");
    },
    get avoidWhen() {
      return t("You only watch the main feature, or have no disc copies.");
    },
    get suggestion() {
      return t("Turn on only if a disc you own needs its Java menu.");
    },
    get default() {
      return t("Off.");
    },
    related: ["disc-menus"],
  },

  // ---- Playback > Extras and Pre-rolls ----------------------------------------
  themeMusic: {
    get label() {
      return t("Theme music");
    },
    aliases: ["theme song", "tv theme", "background music", "extras"],
    config: "extras.themeMusic",
    get summary() {
      return t("Plays a title's theme music on its page.");
    },
    tier: "more",
    get what() {
      return t(
        "When extras are on, Ether finds a title's theme music and apps can play it while a viewer is on the title's page.",
      );
    },
    get impact() {
      return t(
        "Uses a little disk and bandwidth to fetch and keep the music. Needs the extras source (a Plex account or a resolver command) to work.",
      );
    },
    get bestFor() {
      return t("Households that enjoy the theme tunes.");
    },
    get avoidWhen() {
      return t("You want quiet title pages.");
    },
    get suggestion() {
      return t("Leave on.");
    },
    get default() {
      return t("On.");
    },
    related: ["resolverCommand"],
  },
  resolverCommand: {
    get label() {
      return t("Resolver command");
    },
    aliases: ["yt-dlp", "youtube", "trailers", "trailer source"],
    config: "extras.resolverCommand",
    get summary() {
      return t("Command that turns a trailer page into a stream.");
    },
    tier: "expert",
    get what() {
      return t(
        "The program (a yt-dlp-compatible tool you install; Ether ships none) that finds a playable video address for a trailer page. Empty turns this source off, and trailers then depend on other sources such as a linked Plex account.",
      );
    },
    get impact() {
      return t(
        "Runs an outside program, without a shell, each time a trailer needs resolving. A missing or wrong command means no trailers from this source.",
      );
    },
    get bestFor() {
      return t("Servers without a linked Plex account that still want trailers.");
    },
    get avoidWhen() {
      return t("You do not want Ether to run outside programs.");
    },
    get suggestion() {
      return t("Enter yt-dlp if it is installed and you want trailers from video sites.");
    },
    get default() {
      return t("Empty (off).");
    },
    related: ["resolverArgs", "resolverTimeout"],
  },
  resolverArgs: {
    get label() {
      return t("Arguments");
    },
    aliases: ["yt-dlp", "trailer arguments", "format selector"],
    config: "extras.resolverArgs",
    get summary() {
      return t("Arguments passed to the resolver command. Empty uses the yt-dlp default.");
    },
    tier: "expert",
    get what() {
      return t(
        "The arguments Ether gives the resolver command. {url}, {site}, {key} and {id} are filled in with the trailer's details. Empty uses a yt-dlp default that asks for a direct MP4 address.",
      );
    },
    get impact() {
      return t("Wrong arguments make the command fail, so trailers stop working.");
    },
    get bestFor() {
      return t("A resolver tool that is not yt-dlp.");
    },
    get avoidWhen() {
      return t("You use yt-dlp.");
    },
    get suggestion() {
      return t("Leave empty for yt-dlp.");
    },
    get default() {
      return t("Empty (yt-dlp default).");
    },
    related: ["resolverCommand"],
  },
  resolverTimeout: {
    get label() {
      return t("Give up after");
    },
    aliases: ["trailer timeout", "yt-dlp timeout", "trailer slow"],
    config: "extras.resolverTimeout",
    get summary() {
      return t("How long to wait for the resolver command before giving up on a trailer.");
    },
    tier: "expert",
    get what() {
      return t(
        "Limits how long Ether waits for one run of the resolver command. When it runs out, that trailer is skipped.",
      );
    },
    get impact() {
      return t(
        "A short time skips slow trailers; a long time makes a stuck command hold up the page.",
      );
    },
    get bestFor() {
      return t("Raising it if your resolver is slow on your connection.");
    },
    get avoidWhen() {
      return t("Trailers already load.");
    },
    get suggestion() {
      return t("Keep 20 seconds.");
    },
    get default() {
      return t("20 seconds.");
    },
    related: ["resolverCommand"],
  },
  trailerCacheMaxBytes: {
    get label() {
      return t("Trailer cache limit");
    },
    aliases: ["trailer disk", "trailer storage", "cached trailers"],
    config: "extras.trailerCacheMaxBytes",
    get summary() {
      return t("How much disk trailers may use once opened. 0 uses 512 MiB.");
    },
    tier: "more",
    get what() {
      return t(
        "Caps the disk space used to keep trailers after they are opened, so they replay without being fetched again. 0 uses 512 MiB. A negative number turns trailer caching off.",
      );
    },
    get impact() {
      return t(
        "Uses disk up to the limit. Without caching, each trailer view fetches the trailer again.",
      );
    },
    get bestFor() {
      return t("A bigger cache for households that browse many trailers.");
    },
    get avoidWhen() {
      return t("Disk is very tight; a negative number turns the cache off.");
    },
    get suggestion() {
      return t("Keep the 512 MiB default.");
    },
    get default() {
      return t("0 (512 MiB).");
    },
    related: ["prewarmBytes"],
  },
  prewarmBytes: {
    get label() {
      return t("Pre-buffer the feature");
    },
    aliases: ["instant start", "trailer preload", "slow start", "start faster"],
    config: "extras.prewarmBytes",
    get summary() {
      return t("How much of the feature is buffered while its trailer plays. 0 uses 48 MiB.");
    },
    tier: "more",
    get what() {
      return t(
        "While a trailer plays, Ether starts loading the beginning of the title so it starts quickly when the viewer chooses Play. The amount is kept between 32 and 64 MiB. 0 uses 48 MiB.",
      );
    },
    get impact() {
      return t(
        "Downloads that much of a title per trailer view, even if the viewer never presses Play.",
      );
    },
    get bestFor() {
      return t("Slow sources, where the start of a title takes a while.");
    },
    get avoidWhen() {
      return t("Your source bandwidth or quota is tight.");
    },
    get suggestion() {
      return t("Keep the 48 MiB default.");
    },
    get default() {
      return t("0 (48 MiB).");
    },
    related: ["trailerCacheMaxBytes"],
  },
  "skip-intro": {
    get label() {
      return t("Skip intro");
    },
    aliases: ["skip recap", "intro skipper", "opening skip", "skip button"],
    config: "markers.skipIntro",
    get summary() {
      return t("Shows a skip button during a title's intro.");
    },
    tier: "essential",
    get what() {
      return t(
        "Apps show a skip button during a title's intro or recap. Turn it off to hide that button.",
      );
    },
    get impact() {
      return t(
        "No extra server load. It needs intro times, which Ether looks up from its marker sources.",
      );
    },
    get bestFor() {
      return t("Viewers who skip openings in series.");
    },
    get avoidWhen() {
      return t("You never want a skip button.");
    },
    get suggestion() {
      return t("Leave on.");
    },
    get default() {
      return t("On.");
    },
    related: ["skip-credits"],
  },
  "skip-credits": {
    get label() {
      return t("Skip credits");
    },
    aliases: ["end credits", "skip ending", "outro", "next episode button"],
    config: "markers.skipCredits",
    get summary() {
      return t("Shows a skip button during the end credits.");
    },
    tier: "essential",
    get what() {
      return t("Apps show a skip button during the end credits. Turn it off to hide that button.");
    },
    get impact() {
      return t(
        "No extra server load. It needs credit times, which Ether looks up from its marker sources.",
      );
    },
    get bestFor() {
      return t("Viewers who go straight to the next episode.");
    },
    get avoidWhen() {
      return t("You never want a skip button.");
    },
    get suggestion() {
      return t("Leave on.");
    },
    get default() {
      return t("On.");
    },
    related: ["skip-intro"],
  },
  postPlay: {
    get label() {
      return t("Personal “up next” picks");
    },
    aliases: ["up next", "autoplay", "recommendations", "what to watch next", "after the movie"],
    config: "personalize.postPlay",
    get summary() {
      return t("After a movie or finale, suggests what this viewer is most likely to watch next.");
    },
    tier: "essential",
    get what() {
      return t(
        "After a movie or a series finale, Ether ranks what to watch next for that viewer instead of showing the same related titles to everyone.",
      );
    },
    get impact() {
      return t(
        "Cheap to run. Turning it off gives the plain related-titles list, and also switches off pre-buffering of the top pick.",
      );
    },
    get bestFor() {
      return t("Households where people have different tastes.");
    },
    get avoidWhen() {
      return t("You prefer the standard behaviour of a plain media server.");
    },
    get suggestion() {
      return t("Leave on.");
    },
    get default() {
      return t("On.");
    },
    related: ["postPlayPrebuffer"],
  },
  postPlayPrebuffer: {
    get label() {
      return t("Pre-buffer the top pick");
    },
    aliases: ["autoplay", "slow start", "instant next", "up next buffering"],
    config: "personalize.postPlayPrebuffer",
    get summary() {
      return t("Warms the first suggestion in the last minutes so it starts instantly.");
    },
    tier: "more",
    get what() {
      return t(
        "In the last minutes of a movie or finale, Ether warms up and pre-buffers the first suggested title so it starts at once if the viewer picks it. It only works while personal picks are on.",
      );
    },
    get impact() {
      return t(
        "Fetches part of a title the viewer may never watch, which uses some source bandwidth and, for some sources, quota.",
      );
    },
    get bestFor() {
      return t("Slow sources, where starting a title takes a while.");
    },
    get avoidWhen() {
      return t("Source bandwidth or quota is tight.");
    },
    get suggestion() {
      return t("Leave on unless quota matters.");
    },
    get default() {
      return t("On.");
    },
    related: ["postPlay"],
  },

  // ---- Playback > App compatibility: one app or device override (object fields) -
  "override-dolby-vision-profiles": {
    get label() {
      return t("Dolby Vision profiles");
    },
    get summary() {
      return t("The Dolby Vision profiles this app or device can play.");
    },
    get what() {
      return t(
        "Replaces the Dolby Vision profiles Ether believes this app or device can play. Ether uses the list when deciding whether a Dolby Vision file can be played as it is or needs converting. An empty list means the device does not play Dolby Vision at all.",
      );
    },
    get impact() {
      return t(
        "A wrong list makes Dolby Vision titles fail to play or be converted when they did not need it. Leaving it unset keeps Ether's built-in list.",
      );
    },
    get bestFor() {
      return t(
        "A device that plays profiles Ether does not know about, or one that cannot show Dolby Vision.",
      );
    },
    get avoidWhen() {
      return t("The app already plays Dolby Vision correctly.");
    },
    get suggestion() {
      return t("Leave unset unless Dolby Vision titles misbehave on this device.");
    },
    get default() {
      return t("Unset: the built-in list for the app.");
    },
    related: ["override-video-codecs", "override-highest-resolution"],
  },
  "override-subtitles": {
    get label() {
      return t("Subtitles");
    },
    get summary() {
      return t("The subtitle formats this app or device can show.");
    },
    get what() {
      return t(
        "Replaces the list of subtitle formats Ether believes this app or device can show. Subtitles in a format outside the list are converted, or sent another way, instead of being passed on as they are.",
      );
    },
    get impact() {
      return t("A wrong list leaves subtitles missing or forces conversion.");
    },
    get bestFor() {
      return t("An app that shows formats Ether does not expect, or fails on one it does.");
    },
    get avoidWhen() {
      return t("Subtitles already show correctly.");
    },
    get suggestion() {
      return t("Leave unset unless subtitles fail on this app.");
    },
    get default() {
      return t("Unset: the built-in list for the app.");
    },
  },
  "override-video-codecs": {
    get label() {
      return t("Video codecs");
    },
    get summary() {
      return t("The video codecs this app or device can play.");
    },
    get what() {
      return t(
        "Replaces the list of video codecs Ether believes this app or device can play. A video in a codec outside the list cannot be played as it is, so Ether converts it (or picks another version).",
      );
    },
    get impact() {
      return t(
        "Adding a codec the device cannot really play makes playback fail. Removing one makes Ether convert video that would have played directly, which costs server processing power.",
      );
    },
    get bestFor() {
      return t(
        "A device that plays a codec Ether does not list (to avoid conversion), or one that fails on a listed codec.",
      );
    },
    get avoidWhen() {
      return t("Playback already works.");
    },
    get suggestion() {
      return t("Leave unset unless you know the device's real codec support.");
    },
    get default() {
      return t("Unset: the built-in list for the app.");
    },
    related: [
      "override-containers",
      "override-audio-codecs",
      "override-highest-resolution",
      "videoTranscoding",
    ],
  },
  "override-audio-codecs": {
    get label() {
      return t("Audio codecs");
    },
    get summary() {
      return t("The audio codecs this app or device can play.");
    },
    get what() {
      return t(
        "Adds audio codecs to what Ether believes this app or device can play, on top of the built-in list. Audio in a listed codec is passed on as it is instead of being converted.",
      );
    },
    get impact() {
      return t(
        "Avoids audio conversion for those codecs. Adding a codec the device cannot play leaves a title silent.",
      );
    },
    get bestFor() {
      return t("A device that plays a codec such as Dolby or DTS that Ether does not list for it.");
    },
    get avoidWhen() {
      return t("Audio already plays correctly.");
    },
    get suggestion() {
      return t("Leave unset unless you know the device plays that codec.");
    },
    get default() {
      return t("Unset: the built-in list for the app.");
    },
    related: ["override-video-codecs", "override-containers"],
  },
  "override-containers": {
    get label() {
      return t("Containers");
    },
    get summary() {
      return t("The file containers this app or device supports. Replaces the built-in list.");
    },
    get what() {
      return t(
        "Replaces the list of file containers (such as MP4 or MKV) the app or device supports. A file in a container outside the list is repackaged or converted instead of played as it is. The list replaces the built-in one, so include every container the app supports.",
      );
    },
    get impact() {
      return t(
        "An incomplete list sends more files through repackaging or conversion, which costs server work. A container the device cannot play makes playback fail.",
      );
    },
    get bestFor() {
      return t("A device that plays containers Ether does not list.");
    },
    get avoidWhen() {
      return t("Playback already works.");
    },
    get suggestion() {
      return t("Leave unset unless you know exactly which containers the device plays.");
    },
    get default() {
      return t("Unset: the built-in list for the app.");
    },
    related: ["override-video-codecs", "override-audio-codecs"],
  },
  "override-highest-resolution": {
    get label() {
      return t("Highest resolution it can show");
    },
    get summary() {
      return t("The tallest picture this app or device can show.");
    },
    get what() {
      return t(
        "Sets the tallest picture this app or device can show. Ether treats it as a firm limit: video taller than this is converted down, and versions taller than it count as not playing directly.",
      );
    },
    get impact() {
      return t(
        "A low limit makes Ether convert any taller video, which costs server processing power. A limit above what the screen can show wastes it.",
      );
    },
    get bestFor() {
      return t(
        "A device or app that cannot decode 4K, or a screen that is lower resolution than its app claims.",
      );
    },
    get avoidWhen() {
      return t("The app reports its own limit correctly.");
    },
    get suggestion() {
      return t(
        "Set it to the device's real screen resolution only if it fails or converts needlessly on taller video.",
      );
    },
    get default() {
      return t("Unset: what the app reports, or the built-in limit.");
    },
    related: ["override-video-codecs", "videoTranscoding"],
  },
};
