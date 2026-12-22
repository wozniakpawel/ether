import { t } from "../../i18n";
import type { Explain } from "./index";

/**
 * Viewers pages (stage B8). Every row except the three "Personal touches"
 * fields edits one viewer (or one indexer / one child profile), so those are
 * object fields: a key and a summary, no tier, no index row, no config path.
 * The subtitle-appearance rows are the household record, not server config.
 */
export const entries: Record<string, Explain> = {
  // ---- Viewers > Personal touches (server-wide, config `personalize`) ---------
  microReasons: {
    get label() {
      return t("Match and finish time on details");
    },
    config: "personalize.microReasons",
    get summary() {
      return t("Shows “96% Match · Ends at 10:45 PM” on a title's detail page.");
    },
    tier: "essential",
    aliases: ["match percent", "ends at", "finish time", "eta", "percentage match"],
    get what() {
      return t(
        "Adds a short line to the top of a movie or episode's description in Plex, such as “96% Match · Ends at 10:45 PM”. It can include how well the title fits that viewer's taste, a reason it was picked, and the time it would finish if started now. It appears only on a single title's detail page, never in lists.",
      );
    },
    get impact() {
      return t(
        "Cheap: it adds one line of text to a detail page. It changes what viewers read, not what plays.",
      );
    },
    get bestFor() {
      return t("Households whose viewers pick a title by whether it fits the evening.");
    },
    get avoidWhen() {
      return t("You want Plex's own plain descriptions, with nothing added to them.");
    },
    get suggestion() {
      return t("Leave on.");
    },
    get default() {
      return t("On.");
    },
    related: ["clockFormat", "sessionIntent"],
    get example() {
      return t(
        "A viewer opens a two-hour film at 8:45 PM and sees “Ends at 10:45 PM” above the description.",
      );
    },
  },
  sessionIntent: {
    get label() {
      return t("Adapt Home to tonight's browsing");
    },
    config: "personalize.sessionIntent",
    get summary() {
      return t("Titles a viewer opened but didn't play steer the rows they see next.");
    },
    tier: "essential",
    aliases: ["recommendations", "personalised home", "browsing history", "for you"],
    get what() {
      return t(
        "Ether notes which titles a viewer opened tonight without playing them, and uses that to change the rows on that viewer's Home. Lists and Home pages never count as an open; only a single title's detail page does.",
      );
    },
    get impact() {
      return t(
        "Changes the order and choice of Home rows for each viewer as they browse. No extra transcoding or downloads.",
      );
    },
    get bestFor() {
      return t("Viewers who browse a lot before choosing.");
    },
    get avoidWhen() {
      return t("You want Home to stay the same all evening, however much a viewer browses.");
    },
    get suggestion() {
      return t("Leave on.");
    },
    get default() {
      return t("On.");
    },
    related: ["microReasons"],
  },
  clockFormat: {
    get label() {
      return t("Finish time format");
    },
    config: "personalize.clockFormat",
    get summary() {
      return t("Whether finish times show in 12-hour or 24-hour form, or follow the language.");
    },
    tier: "more",
    aliases: ["12 hour", "24 hour", "am pm", "time format", "ends at"],
    get what() {
      return t(
        "Sets how the finish time on a title's detail page is written: 12-hour (10:45 PM) or 24-hour (22:45). Left on the language setting, Ether follows the catalogue language: a plain language such as en-US gives 12-hour, and regional languages such as en-GB or de-DE give 24-hour, except in regions that conventionally use a 12-hour clock (for example US, Canada, Australia, India).",
      );
    },
    get impact() {
      return t("Display only.");
    },
    get bestFor() {
      return t(
        "Setting it by hand when the catalogue language does not match how your household reads the clock.",
      );
    },
    get suggestion() {
      return t(
        "Leave on the language setting unless the finish time is written in the wrong style.",
      );
    },
    get default() {
      return t("Follows the catalogue language.");
    },
    related: ["microReasons"],
  },

  // ---- Subtitle appearance (household record; the fields file renders it) ------
  size: {
    get label() {
      return t("Size");
    },
    get summary() {
      return t("How large subtitles are drawn.");
    },
    tier: "more",
    aliases: ["font size", "text size", "subs", "caption size"],
    get what() {
      return t(
        "Sets how large subtitles are drawn in Silo apps: small, medium or large. Stored with the viewer's other track preferences and passed to Silo apps; the server never draws subtitles with it. An empty record leaves each app's own subtitle styling.",
      );
    },
    get impact() {
      return t("Display only; no server load.");
    },
    get default() {
      return t(
        "Large when you first set it in the console; until a style is saved, each app uses its own.",
      );
    },
    related: ["text-colour", "background", "position"],
  },
  "text-colour": {
    get label() {
      return t("Text colour");
    },
    get summary() {
      return t("The subtitle text colour, as a hex value such as #ffffff.");
    },
    tier: "more",
    aliases: ["font colour", "subs", "caption colour", "hex", "color"],
    get what() {
      return t(
        "Sets the colour of subtitle text in Silo apps, as a hex value such as #ffffff. Only #rgb and #rrggbb forms are accepted. Stored with the viewer's other track preferences and passed to Silo apps; the server never draws subtitles with it. An empty record leaves each app's own subtitle styling.",
      );
    },
    get impact() {
      return t("Display only; no server load.");
    },
    get default() {
      return t(
        "White (#ffffff) when you first set it in the console; until a style is saved, each app uses its own.",
      );
    },
    related: ["size", "background", "position"],
  },
  background: {
    get label() {
      return t("Background");
    },
    get summary() {
      return t("The backdrop behind subtitle text.");
    },
    tier: "more",
    aliases: ["subtitle box", "caption backdrop", "subs", "readability"],
    get what() {
      return t(
        "Sets the backdrop behind subtitle text in Silo apps: none, shadow, box or outline, with its own colour (black by default) and opacity (75% by default). Stored with the viewer's other track preferences and passed to Silo apps; the server never draws subtitles with it. An empty record leaves each app's own subtitle styling.",
      );
    },
    get impact() {
      return t("Display only; no server load.");
    },
    get default() {
      return t(
        "A black box at 75% opacity when you first set it in the console; until a style is saved, each app uses its own.",
      );
    },
    related: ["size", "text-colour", "position"],
  },
  position: {
    get label() {
      return t("Position");
    },
    get summary() {
      return t("Where subtitles sit on the screen.");
    },
    tier: "more",
    aliases: ["subs", "caption placement", "top", "bottom", "move subtitles"],
    get what() {
      return t(
        "Sets where subtitles sit on the screen in Silo apps: top, center or bottom. Stored with the viewer's other track preferences and passed to Silo apps; the server never draws subtitles with it. An empty record leaves each app's own subtitle styling.",
      );
    },
    get impact() {
      return t("Display only; no server load.");
    },
    get default() {
      return t(
        "Bottom when you first set it in the console; until a style is saved, each app uses its own.",
      );
    },
    related: ["size", "text-colour", "background"],
  },

  // ---- One viewer: access (object fields) --------------------------------------
  "viewer-all-libraries": {
    get label() {
      return t("All libraries");
    },
    get summary() {
      return t("Lets this viewer open every library, including ones added later.");
    },
    get what() {
      return t(
        "When on, this viewer can open every library on the server, including libraries you add later. When off, you pick the libraries they can see, and new libraries stay hidden from them until you add them.",
      );
    },
    get impact() {
      return t("Controls what this viewer sees; no effect on server load.");
    },
    get bestFor() {
      return t("Adults who may see everything.");
    },
    get avoidWhen() {
      return t("A child or guest should only see a fixed set of libraries.");
    },
    get suggestion() {
      return t(
        "Turn off for children and guests, then choose their libraries by hand, so a library added later stays hidden.",
      );
    },
    get default() {
      return t("On: all libraries.");
    },
    related: ["viewer-content-rating-limit"],
  },
  "viewer-access-preset": {
    get label() {
      return t("Start from a preset");
    },
    get summary() {
      return t("Fills this viewer's limits from a ready-made profile you can then adjust.");
    },
    get what() {
      return t(
        "Fills in this viewer's parental controls, playback restrictions and allowed times with a ready-made kids profile (preschool, kids or teens). Each sets a rating limit (TV-Y, PG or PG-13), a bedtime (7 PM, 8 PM or 10 PM, waking at 6 AM) and blocked keywords for adult content. You can change any value afterwards; nothing is saved until you save.",
      );
    },
    get impact() {
      return t("Replaces the values you already set for this viewer, so check before you save.");
    },
    get bestFor() {
      return t("Setting up a child's account quickly.");
    },
    get avoidWhen() {
      return t("The viewer already has limits you want to keep.");
    },
    get suggestion() {
      return t("Pick the age that matches the child, then review the filled-in values and save.");
    },
    related: [
      "viewer-content-rating-limit",
      "viewer-bedtime",
      "viewer-blocked-keywords",
      "viewer-can-choose-release",
    ],
  },
  "viewer-content-rating-limit": {
    get label() {
      return t("Content rating limit");
    },
    get summary() {
      return t("Hides titles above this age level, and unrated titles, from this viewer.");
    },
    get what() {
      return t(
        "Sets the highest age level this viewer may see. Ether compares age levels, not individual labels, so films, TV and other countries' ratings at the same level count together. A cap shows everything at or below its level and always hides titles with no rating.",
      );
    },
    get impact() {
      return t(
        "Hides titles from this viewer's libraries, searches and recommendations. Also stops them choosing a copy of a title in Plex unless you allow it.",
      );
    },
    get bestFor() {
      return t("Children and anyone who should not see mature titles.");
    },
    get avoidWhen() {
      return t(
        "A viewer should see unrated titles: the cap cannot show them. Use catalogue rules for that.",
      );
    },
    get suggestion() {
      return t(
        "Pick the level that matches the viewer's age, for example Parental guidance for young children.",
      );
    },
    get default() {
      return t("No limit.");
    },
    related: ["viewer-catalogue-rules", "viewer-can-choose-release", "viewer-blocked-genres"],
  },
  "viewer-blocked-genres": {
    get label() {
      return t("Blocked genres");
    },
    get summary() {
      return t("Genres hidden from this viewer, comma-separated.");
    },
    get what() {
      return t(
        "Titles tagged with any of these genres are hidden from this viewer. Names are matched ignoring upper and lower case, so they must match the genre names Ether shows.",
      );
    },
    get impact() {
      return t("Hides titles for this viewer only.");
    },
    get bestFor() {
      return t("Cutting out a genre such as Horror without lowering the rating limit.");
    },
    get suggestion() {
      return t(
        "Use together with a rating limit for children; list genres as they appear on a title.",
      );
    },
    get default() {
      return t("None blocked.");
    },
    related: ["viewer-blocked-keywords", "viewer-content-rating-limit"],
  },
  "viewer-blocked-keywords": {
    get label() {
      return t("Blocked keywords");
    },
    get summary() {
      return t("TMDB keywords whose titles are hidden from this viewer, comma-separated.");
    },
    get what() {
      return t(
        "Titles tagged with any of these TMDB keywords are hidden from this viewer. Names are matched ignoring upper and lower case.",
      );
    },
    get impact() {
      return t("Hides titles for this viewer only.");
    },
    get bestFor() {
      return t("Blocking a theme that a genre or rating does not catch.");
    },
    get suggestion() {
      return t(
        "The kids presets block the keywords “pornography” and “erotic movie”; keep them when you add your own.",
      );
    },
    get default() {
      return t("None blocked, unless a preset added some.");
    },
    related: ["viewer-blocked-genres", "viewer-access-preset"],
  },
  "viewer-can-choose-release": {
    get label() {
      return t("Can choose a release");
    },
    get summary() {
      return t("Whether this viewer may pick a specific copy of a movie or episode in Plex.");
    },
    get what() {
      return t(
        "Decides whether this viewer can pick a specific copy of a movie or episode in Plex, instead of letting Ether choose. Default follows a rule: the owner, and viewers with no viewing restrictions, can choose; a viewer with a rating limit, blocked genres, allowed times or limited libraries cannot. Allow or Block overrides that.",
      );
    },
    get impact() {
      return t(
        "A chosen copy can be a poor match for the viewer's connection or device, so more streams may need converting.",
      );
    },
    get bestFor() {
      return t(
        "Allow: a restricted viewer who still needs to fix a bad copy. Block: an unrestricted viewer who keeps picking copies that stall.",
      );
    },
    get suggestion() {
      return t("Leave on Default.");
    },
    get default() {
      return t("Default.");
    },
    related: ["viewer-content-rating-limit", "viewer-max-bitrate"],
  },
  "viewer-stream-limit": {
    get label() {
      return t("Streams at once");
    },
    get summary() {
      return t(
        "How many streams this viewer can play at the same time; 0 uses the server default.",
      );
    },
    get what() {
      return t(
        "Sets how many streams this viewer can have playing at the same moment. Past the limit, new playback is refused. 0 uses the server default (2 unless you changed it).",
      );
    },
    get impact() {
      return t(
        "Each stream uses bandwidth and, when converted, processor or graphics-card time, so a limit protects the server from one account using all of it.",
      );
    },
    get bestFor() {
      return t("Shared accounts, or viewers on a weak connection.");
    },
    get suggestion() {
      return t(
        "Leave at 0 to follow the server default; raise it only for a household account that really plays on several screens.",
      );
    },
    get default() {
      return t("0, which follows the server default.");
    },
    related: ["viewer-max-bitrate"],
  },
  "viewer-local-network-only": {
    get label() {
      return t("Local network only");
    },
    get summary() {
      return t("This viewer can only play from the local network.");
    },
    get what() {
      return t(
        "When on, this viewer can play only from your home network. Ether decides by where the Plex request comes from: a request from outside the home network is refused.",
      );
    },
    get impact() {
      return t("No cost. The viewer cannot play away from home.");
    },
    get bestFor() {
      return t("Children, or an account that should never stream outside the house.");
    },
    get avoidWhen() {
      return t("The viewer travels or watches from a phone away from home.");
    },
    get default() {
      return t("Off.");
    },
    related: ["viewer-max-bitrate"],
  },
  "no-video-transcoding": {
    get label() {
      return t("No video transcoding");
    },
    get summary() {
      return t("Plays this viewer's video only as it is, never converting the picture.");
    },
    get what() {
      return t(
        "Ether plays this viewer's video only as it is (direct play, or repackaging with no picture conversion). It picks a copy their device can play, and refuses playback rather than convert the picture. Audio can still be converted, and Live TV is unaffected. It wins over the app setting that always converts video.",
      );
    },
    get impact() {
      return t(
        "Saves processor and graphics-card time. A viewer whose device cannot play any available copy gets an error instead of a converted stream.",
      );
    },
    get bestFor() {
      return t("Viewers on devices that play most formats, on a server with limited transcoding.");
    },
    get avoidWhen() {
      return t(
        "The viewer's device is limited (for example an older TV): playback may fail where converting would have worked.",
      );
    },
    get default() {
      return t("Off.");
    },
    related: ["no-download-transcoding", "viewer-max-bitrate"],
  },
  downloads: {
    get label() {
      return t("Downloads");
    },
    get summary() {
      return t("Whether this viewer may download titles to keep on a device.");
    },
    get what() {
      return t(
        "Allows or blocks offline downloads for this viewer, or follows the server setting. Allow and Block override the server and plex.tv share settings, but only while downloads are turned on for the whole server.",
      );
    },
    get impact() {
      return t("Downloads use disk on the viewer's device and server time to prepare the file.");
    },
    get bestFor() {
      return t("Allow: a viewer who travels. Block: a viewer who should only stream.");
    },
    get default() {
      return t("Server default.");
    },
    related: ["download-limit", "download-max-height", "no-download-transcoding"],
  },
  "no-download-transcoding": {
    get label() {
      return t("No converting for downloads");
    },
    get summary() {
      return t("Downloads for this viewer are delivered as they are, without converting them.");
    },
    get what() {
      return t(
        "A download for this viewer uses only a copy whose video needs no conversion at the chosen quality, or is not made at all. It is separate from the playback switch: either can be on without the other.",
      );
    },
    get impact() {
      return t("Saves server time when a download is prepared.");
    },
    get bestFor() {
      return t("Servers with little processing power.");
    },
    get default() {
      return t("Off.");
    },
    related: ["no-video-transcoding", "downloads", "download-max-height"],
  },
  "download-limit": {
    get label() {
      return t("Download limit");
    },
    get summary() {
      return t("How much this viewer can download, in titles or data, per day or per month.");
    },
    get what() {
      return t(
        "Limits how much this viewer can download: a number of titles or a number of gigabytes, per day or per month. Server default follows the download settings under Apps; No limit removes the cap for this viewer.",
      );
    },
    get impact() {
      return t("Caps disk and server time spent on this viewer's downloads.");
    },
    get bestFor() {
      return t("Viewers who could fill a phone or use up shared bandwidth.");
    },
    get default() {
      return t("Server default.");
    },
    related: ["downloads", "download-max-height"],
  },
  "download-max-height": {
    get label() {
      return t("Highest download quality");
    },
    get summary() {
      return t("The tallest picture this viewer's downloads are allowed to have.");
    },
    get what() {
      return t(
        "Caps the picture height of this viewer's downloads, below the server's own download cap. It affects downloads only: use a quality rule to limit streaming.",
      );
    },
    get impact() {
      return t("A lower cap makes smaller files, which saves device storage and bandwidth.");
    },
    get bestFor() {
      return t("Phones and tablets with little storage.");
    },
    get default() {
      return t("Server default.");
    },
    related: ["downloads", "download-limit", "no-download-transcoding"],
  },
  "viewer-max-bitrate": {
    get label() {
      return t("Maximum bitrate");
    },
    get summary() {
      return t("Caps this viewer's streams, in kbps; 0 uses the server default.");
    },
    get what() {
      return t(
        "Caps the bitrate of this viewer's streams, in kbps (1,000 kbps is 1 Mbps). Ether picks or converts a copy to fit under it, and the lowest of this, the server's remote cap and the device's own limit applies. 0 uses the server default.",
      );
    },
    get impact() {
      return t(
        "A lower cap saves bandwidth but lowers picture quality, and may need converting when the best copy is above the cap.",
      );
    },
    get bestFor() {
      return t("A viewer on a slow or metered connection.");
    },
    get suggestion() {
      return t("Leave at 0 unless this viewer's connection cannot keep up.");
    },
    get default() {
      return t("0, which follows the server default.");
    },
    related: ["viewer-local-network-only", "no-video-transcoding", "viewer-stream-limit"],
  },
  "viewer-bedtime": {
    get label() {
      return t("Bedtime");
    },
    get summary() {
      return t("Pauses this viewer's playback from bedtime until wake time.");
    },
    get what() {
      return t(
        "Stops this viewer starting new playback between bedtime and wake time. Whatever is playing at bedtime finishes; the next play is refused with a message giving the time playback is allowed again. The owner is never limited. Turning it on starts at 8 PM to 6 AM and replaces any old hour-by-hour schedule.",
      );
    },
    get impact() {
      return t("No server cost. The viewer cannot start a new title during the quiet hours.");
    },
    get bestFor() {
      return t("Children.");
    },
    get suggestion() {
      return t("Use the preset for the child's age, or 20:00 to 06:00 for a school-age child.");
    },
    get default() {
      return t("Off.");
    },
    related: [
      "viewer-bedtime-starts",
      "viewer-wake-time",
      "viewer-days",
      "viewer-time-zone",
      "viewer-access-preset",
    ],
  },
  "viewer-allowed-times": {
    get label() {
      return t("Allowed times");
    },
    get summary() {
      return t("Hours when playback is allowed; outside them it pauses after the current item.");
    },
    get what() {
      return t(
        "A list of the hours of the day when this viewer may play, from an older hour-by-hour schedule. It appears only while bedtime is off and such a schedule exists. Outside those hours new playback is refused; what is already playing finishes. Turning bedtime on replaces this schedule.",
      );
    },
    get impact() {
      return t("No server cost.");
    },
    get suggestion() {
      return t("Replace it with a bedtime, which is simpler to read and edit.");
    },
    related: ["viewer-bedtime", "viewer-time-zone"],
  },
  "viewer-bedtime-starts": {
    get label() {
      return t("Bedtime starts");
    },
    get summary() {
      return t("When this viewer's playback stops for the night.");
    },
    get what() {
      return t(
        "The time of day when new playback stops for this viewer. What is already playing is allowed to finish.",
      );
    },
    get default() {
      return t("20:00 when you turn bedtime on.");
    },
    related: ["viewer-bedtime", "viewer-wake-time", "viewer-days", "viewer-time-zone"],
  },
  "viewer-wake-time": {
    get label() {
      return t("Wake time");
    },
    get summary() {
      return t("When this viewer may play again after bedtime.");
    },
    get what() {
      return t(
        "The time of day when this viewer may start playback again after bedtime. If it is left empty, Ether uses 06:00.",
      );
    },
    get default() {
      return t("06:00.");
    },
    related: ["viewer-bedtime", "viewer-bedtime-starts", "viewer-time-zone"],
  },
  "viewer-days": {
    get label() {
      return t("Days");
    },
    get summary() {
      return t("The days of the week the bedtime rule applies.");
    },
    get what() {
      return t(
        "Picks the days bedtime starts. With no days selected it applies every day. The day is the one bedtime starts on, so a Friday bedtime runs into Saturday morning.",
      );
    },
    get default() {
      return t("Every day.");
    },
    related: ["viewer-bedtime", "viewer-bedtime-starts"],
  },
  "viewer-time-zone": {
    get label() {
      return t("Time zone");
    },
    get summary() {
      return t("The time zone used for this viewer's bedtime; empty uses the server's.");
    },
    get what() {
      return t(
        "The time zone that bedtime and wake time are read in. Empty uses the server's own time zone.",
      );
    },
    get bestFor() {
      return t("A viewer in a different time zone from the server.");
    },
    get default() {
      return t("The server's time zone.");
    },
    related: ["viewer-bedtime", "viewer-bedtime-starts", "viewer-wake-time"],
  },

  // ---- One viewer: playback, catalogue and imports (object fields) -------------
  "viewer-recommendation-languages": {
    get label() {
      return t("Preferred original languages");
    },
    get summary() {
      return t("Original languages this viewer's recommendations lean towards.");
    },
    get what() {
      return t(
        "Titles filmed in these original languages can rank higher in this viewer's recommendations. Titles in other languages stay eligible, so nothing is hidden.",
      );
    },
    get bestFor() {
      return t("A viewer who likes, for example, Korean or Spanish productions.");
    },
    get avoidWhen() {
      return t("You want to hide titles: use catalogue rules for that.");
    },
    get default() {
      return t("None chosen.");
    },
    related: ["viewer-catalogue-rules"],
  },
  "viewer-metadata-language": {
    get label() {
      return t("Titles and descriptions in");
    },
    get summary() {
      return t("The language this viewer reads titles and descriptions in.");
    },
    get what() {
      return t(
        "Films, shows, seasons and episodes appear with their name and description in this language in Jellyfin and Emby apps. Text without a translation stays in the server's language. Translations are fetched in the background, so a title can change language the next time it is opened. Pictures do not change.",
      );
    },
    get bestFor() {
      return t("A home where people read different languages.");
    },
    get default() {
      return t("The server's language.");
    },
    related: ["viewer-recommendation-languages"],
  },
  "viewer-catalogue-rules": {
    get label() {
      return t("Catalogue rules");
    },
    get summary() {
      return t("Opens the rules that hide or show titles for this viewer.");
    },
    get what() {
      return t(
        "Opens this viewer's catalogue rules, which decide which titles they can see (for example by rating, genre or language). Whether they follow the household rules or their own is chosen inside.",
      );
    },
    get impact() {
      return t(
        "Hides or shows titles for this viewer. If saved rules cannot be read, titles stay hidden until you fix or remove them.",
      );
    },
    related: [
      "viewer-catalogue-rules-mode",
      "viewer-content-rating-limit",
      "viewer-blocked-genres",
    ],
  },
  "viewer-catalogue-rules-mode": {
    get label() {
      return t("Catalogue rules");
    },
    get summary() {
      return t("Whether this viewer follows the household rules or has their own.");
    },
    get what() {
      return t(
        "Chooses where this viewer's catalogue rules come from. Use global rules: the same rules as everyone else. Own rule set: a copy of the household rules that you can edit for this viewer only. Exempt from selected rules: the household rules apply except the ones you tick.",
      );
    },
    get bestFor() {
      return t(
        "Own rule set: a viewer who needs rules unlike the rest. Exempt: an adult who should skip a rule meant for children.",
      );
    },
    get default() {
      return t("Use global rules.");
    },
    related: ["viewer-catalogue-rules"],
  },
  "viewer-import-plex-server": {
    get label() {
      return t("Server");
    },
    get summary() {
      return t("The Plex Media Server to read this viewer's history from.");
    },
    get what() {
      return t(
        "Chooses the Plex Media Server to read this viewer's watched marks, ratings and resume points from, for a one-time import. Nothing is imported until you preview and confirm.",
      );
    },
    get impact() {
      return t(
        "Ether reads the source server while it scans, which can take a while on a large library.",
      );
    },
    related: ["viewer-import-plex-token"],
  },
  "viewer-import-plex-token": {
    get label() {
      return t("Source viewer’s Plex token");
    },
    get summary() {
      return t(
        "That viewer's access token on the source server, used for the preview and not stored.",
      );
    },
    get what() {
      return t(
        "The token of the viewer on the source server, used to read that viewer's history. It is used for the preview and is not stored.",
      );
    },
    related: ["viewer-import-plex-server"],
  },
  "viewer-import-csv-service": {
    get label() {
      return t("Service");
    },
    get summary() {
      return t("Which service the exported CSV file came from.");
    },
    get what() {
      return t(
        "Says which service the exported CSV file came from, Letterboxd or Trakt, so Ether reads its columns correctly. Changing it clears the current preview.",
      );
    },
    related: ["viewer-import-csv-contents"],
  },
  "viewer-import-csv-contents": {
    get label() {
      return t("Contents");
    },
    get summary() {
      return t("What the CSV file holds, such as history or ratings.");
    },
    get what() {
      return t(
        "Says what the CSV file holds: history, ratings or a watchlist. Ether reads the file as that kind. Changing it clears the current preview.",
      );
    },
    related: ["viewer-import-csv-service"],
  },

  // ---- One viewer: read-only defaults from plex.tv -----------------------------
  "viewer-plex-audio-language": {
    get label() {
      return t("Audio language");
    },
    get summary() {
      return t("The audio language set on this viewer's plex.tv account.");
    },
    get what() {
      return t(
        "Shows the audio language saved on this viewer's plex.tv account. It is read-only here. Ether uses it for the viewer's tracks, but Ether's own rules win.",
      );
    },
    related: ["viewer-plex-subtitle-language", "viewer-plex-auto-select-audio"],
  },
  "viewer-plex-auto-select-audio": {
    get label() {
      return t("Auto-select audio");
    },
    get summary() {
      return t("Whether this viewer's plex.tv account picks the audio track automatically.");
    },
    get what() {
      return t(
        "Shows whether this viewer's plex.tv account selects the audio track automatically. It is read-only and used as a default; Ether's own rules win.",
      );
    },
    related: ["viewer-plex-audio-language"],
  },
  "viewer-plex-subtitle-language": {
    get label() {
      return t("Subtitle language");
    },
    get summary() {
      return t("The subtitle language set on this viewer's plex.tv account.");
    },
    get what() {
      return t(
        "Shows the subtitle language saved on this viewer's plex.tv account. It is read-only and used as a default; Ether's own rules win.",
      );
    },
    related: ["viewer-plex-subtitle-mode", "viewer-plex-audio-language"],
  },
  "viewer-plex-subtitle-mode": {
    get label() {
      return t("Subtitle mode");
    },
    get summary() {
      return t("When this viewer's plex.tv account shows subtitles.");
    },
    get what() {
      return t(
        "Shows when this viewer's plex.tv account turns subtitles on, for example only for foreign audio, always, or forced tracks only. It is read-only and used as a default; Ether's own rules win.",
      );
    },
    related: ["viewer-plex-subtitle-language"],
  },
  "viewer-plex-movie-filter": {
    get label() {
      return t("Movie filter");
    },
    get summary() {
      return t("The movie label filter set on this viewer's plex.tv account.");
    },
    get what() {
      return t(
        "Shows the label filter on movies that is set on this viewer's plex.tv share. It is read-only and counts as a viewing restriction. Label filters match collection names from Ether and TMDB.",
      );
    },
    related: ["viewer-plex-tv-filter"],
  },
  "viewer-plex-tv-filter": {
    get label() {
      return t("TV filter");
    },
    get summary() {
      return t("The TV label filter set on this viewer's plex.tv account.");
    },
    get what() {
      return t(
        "Shows the label filter on TV that is set on this viewer's plex.tv share. It is read-only and counts as a viewing restriction. Label filters match collection names from Ether and TMDB.",
      );
    },
    related: ["viewer-plex-movie-filter"],
  },
  "viewer-plex-downloads": {
    get label() {
      return t("Downloads");
    },
    get summary() {
      return t("Whether this viewer's plex.tv account allows downloads.");
    },
    get what() {
      return t(
        "Shows whether this viewer's plex.tv share allows downloads. It is read-only here; the Downloads setting on this page can override it.",
      );
    },
    related: ["downloads"],
  },

  // ---- One indexer ---------------------------------------------------------------
  "indexer-daily-limit": {
    get label() {
      return t("Daily limit");
    },
    get summary() {
      return t(
        "How many searches, downloads and capability checks this indexer is used for each day.",
      );
    },
    get what() {
      return t(
        "Tells Ether how many requests this indexer allows each day. Unknown: Ether assumes 1,000. Unlimited: no local cap. A number: Ether stops at that many searches, capability checks and downloads per UTC day. Work nobody is waiting on (warm-ups, preloads, availability checks) may use only part of the limit, 10% on the normal effort setting. Pressing Play is never held back by that share.",
      );
    },
    get impact() {
      return t(
        "A lower number leaves fewer background searches, so fewer titles are ready ahead of time. A number higher than the indexer's real limit risks being paused by the indexer (HTTP 429), which stops that indexer for playback as well.",
      );
    },
    get bestFor() {
      return t("Setting the plan's real limit so Ether can budget its background work.");
    },
    get avoidWhen() {
      return t("Setting Unlimited on an indexer that actually has a limit.");
    },
    get suggestion() {
      return t(
        "Enter the daily limit from your indexer's plan; when it is synced from Prowlarr, leave it.",
      );
    },
    get default() {
      return t("Unknown: Ether assumes 1,000 per day.");
    },
  },
};
