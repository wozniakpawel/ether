# Using Ether

Open <http://localhost:32400/ether/> on the server to manage Ether. Use your
chosen media apps to browse and watch, subject to the support notes below.
[Ether's multi-app support](apps.md) is the shared server containing
the Plex, Jellyfin, Emby and Silo frontends.
If Ether uses another port, such as
32450 alongside an existing Plex server, use that port instead.

Start here: [find your way around](#find-your-way-around),
[libraries and the catalogue](#libraries-catalogue-and-home),
[posters and artwork](#posters-and-artwork),
[put your watchlist on Home](#put-your-watchlist-on-home), or
[choose Home rows](#choose-home-rows).

## Find your way around

The sidebar is grouped by what you want to do:

| Group | Pages |
| --- | --- |
| Top | **Overview**, **Activity**, **Viewers** |
| Content | **Libraries**, **Collections**, **Home Screens**, **Live TV**, **Calendar**, **Metadata** |
| Streaming | **Sources**, **Playback**, **Releases**, **Cache** |
| Connect | **Apps**, **Integrations**, **Plugins** |
| Automate | **Notifications**, **Flows** |
| System | **General**, **Problems**, **Cluster**, **Maintenance** |

Every page has its title, its tabs and its buttons on one row at the top.

- **Tabs inside a tab.** Some tabs have tabs of their own, such as
  **Playback › Subtitles**. The open tab then shows which one you are on and a
  small arrow, for example **Subtitles · Settings**. Select the open tab to
  switch.
- **More.** Tabs that don't fit are under **More**. On a phone, the open tab is
  often the only one shown. Select it to see them all.
- **A coloured dot on a tab** means something there needs attention. Open the
  tab to read what it is. **Sources** shows the state of your accounts this way,
  and **Live TV › Guide** says how many channels need a guide.
- **Search.** Press ⌘K (Ctrl+K on Windows and Linux) to jump to any page or
  setting.
## Jellyfin and Emby apps

These tables record the 0.4 Jellyfin, Emby and Silo device review.
The reason for each waiver is in
`docs/certification/matrix.json`. Direct, remux, and transcode are separate
results. A release tag does not publish until this matrix is reviewed for that
minor (`scripts/certification-gate`). `unsupported` means the review is finished
and the app cannot use that feature with Ether.

Downloads: not supported.

<!-- certification-matrix:jellyfin -->
| Client | Version | Browse | Direct | Remux | Transcode | Resume | Watched | Skip intro | Subtitles | Live TV | Quick Connect |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Jellyfin for Android TV | 0.20.1 | pass | pass | pass | pass | pass | pass | pass | pass | pass | pass |
| Swiftfin | 1.7.1 | pass | pass | pass | pass | pass | pass | pass | pass | pass | pass |
| Findroid | 1.2.0 | pass | pass | pass | unsupported | pass | pass | pass | pass | unsupported | pass |
| Streamyfin | 0.55.1 | pass | pass | pass | pass | pass | pass | pass | pass | pass | pass |
| Infuse | 8.5.12 | pass | pass | waived | pass | pass | pass | pass | pass | unsupported | unsupported |
| JellyCon | Not tested | waived | waived | waived | waived | waived | waived | waived | waived | waived | waived |
| Jellyfin for Roku | 3.2.5 | pass | pass | pass | pass | pass | pass | pass | pass | pass | pass |
<!-- /certification-matrix:jellyfin -->

<!-- certification-matrix:emby -->
| Client | Version | Browse | Direct | Remux | Transcode | Resume | Watched | Skip intro | Subtitles | Live TV | Quick Connect |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Emby Web (externally hosted) | Not tested | waived | waived | waived | waived | waived | waived | waived | waived | waived | waived |
| Emby for iOS (web-shell) | 2.2.59 | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported |
| Emby for Android phones (web-shell) | 3.5.79 | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported |
| Emby for Android TV | 2.5.03a | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported |
| Emby for Windows (Microsoft Store web-shell) | Version unknown | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported |
| Emby TV app (reported web-shell) | Model and version unknown | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported |
| Emby for TV (Apple TV, 2.x web-shell) | 2.0.9 | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported | unsupported |
<!-- /certification-matrix:emby -->

Jellyfin's own apps that wrap Jellyfin Web — Android phones, iPhone/iPad,
Desktop, LG webOS and Xbox — now work: Ether downloads the official Jellyfin Web
build when you turn Jellyfin on (about 32 MB, once) and serves it at
`http://<server>:<jellyfin port>/web/`. Opening that URL in a browser works the
same way.

Use **Infuse** with Ether’s Emby frontend. The iOS, Android phone, Android TV
and Apple TV 2.x Emby apps require server-hosted Emby Web, which Ether does
not provide. The Microsoft Store Windows app reported in [#327](https://github.com/braedonsaunders/ether/issues/327)
and the TV app reported in [#1143](https://github.com/braedonsaunders/ether/issues/1143)
also requested Emby Web before sign-in. The TV model and app version are unknown.
These matrix rows are
**unsupported (web-shell)**. Compatibility with externally hosted Emby Web
remains unverified.

On iOS, use Infuse with Emby or Jellyfin, Swiftfin with Jellyfin, or Vela.
On Android phones, use Findroid or Streamyfin with Jellyfin, or Vela.
For Android TV, use Jellyfin for Android TV or Silo. On Apple TV, use
Infuse, Swiftfin, or Vela.

### Emby Premiere and free playback

Emby apps use the connected server's Premiere status. Ether has no Premiere key
entry or official way to validate a key, so an existing Emby Premiere key
cannot unlock features on Ether. Ether never emulates, unlocks, or bypasses Emby
Premiere or any paid client feature.

| Feature or platform | What stays locked or limited on Ether | How to play without an Emby pass |
| --- | --- | --- |
| Browser TV layout (Emby TV Mode) | Playback in Emby's browser TV layout requires Premiere. Ether does not host Emby Web. | Enable Jellyfin and open `/web/` on its port, or use Jellyfin for Android TV or Roku. On Apple TV, use Swiftfin or Silo. |
| Desktop and consoles | Emby's Windows, Linux, macOS, Xbox and PS4 apps require Premiere for full playback. Emby lists a one-minute preview on these apps. | Use Jellyfin Web or Stremio on desktop, Jellyfin on Xbox, or Plex on a PS4 on your home network. |
| iOS and Android mobile apps | These Emby apps require server-hosted Emby Web. App Unlock and Premiere do not supply it. | On iOS, use Infuse, Swiftfin or Vela. On Android, use Findroid, Streamyfin or Vela. |
| Android TV and Fire TV | Emby allows free playback for up to five devices on Emby servers. Emby for Android TV requires server-hosted Emby Web. | Use Jellyfin for Android TV on Android TV and Android-based Fire TV devices. Silo is also an option on Android TV. |
| Roku, LG and Samsung TVs, and Apple TV | Emby lists full library playback as free on these platforms. Emby for TV 2.x on Apple TV requires server-hosted Emby Web assets and cannot connect to Ether. | Use Jellyfin for Roku, Jellyfin on LG webOS, a compatible LAN DLNA player, or Swiftfin or Silo on Apple TV. |
| Live TV in native Emby apps | Emby Live TV requires Premiere even where library playback is free. | Use Ether's [M3U playlist and XMLTV guide](#m3u-and-xmltv) in a compatible IPTV app. VLC can play the M3U playlist. |
| Now-playing lyrics | The Emby lyrics panel requires Premiere in apps that enforce the gate, even when lyrics are available for a track. | Use Jellyfin Web or another Jellyfin client that displays lyrics. Ether supplies lyrics when available. |
| Other paid app features | Offline media, CarPlay, Android Auto, Apple Watch support, camera uploads, client themes, theme songs and videos, and subtitle search during playback remain gated where Emby requires Premiere. | Use the free clients above for library playback. Each app has its own feature set. |

The five-device allowance on Android TV and Fire TV is Emby’s free playback
rule for Emby servers. On a server with Premiere, Emby’s standard key covers
30 devices using
Premiere features, counted across the servers on that key. The free alternatives
above do not use an Emby Premiere device slot. For current rules, see
[Emby's Premiere feature matrix](https://emby.media/support/articles/Premiere-Feature-Matrix.html)
and [Premiere device limits](https://emby.media/support/articles/Premiere-Limits.html).

The same library is also available to compatible WebDAV and LAN DLNA players.
For Stremio, install the viewer's private addon via the viewer portal. On
Apple TV, iPhone, iPad and Mac, [Infuse](https://firecore.com/infuse) can play
supported formats without an Emby pass. Some formats and features require
Infuse Pro.

### Choose a version

When a title has more than one release, the Jellyfin and Emby apps' version
picker lists Ether's top ranked releases: an **Auto** entry, which is the
release Ether picks for the device, followed by each ranked release named by
its resolution, source, codec/HDR, audio and size, such as
`2160p WEB-DL HEVC DV · TrueHD 7.1 · 18.4 GB`. Picking a version plays that
release. If it does not open, or breaks while it plays, Ether goes on with the
copy nearest to it. **Auto** avoids a video transcode when another release can play
directly or remux for the device. **Playback › Streams & transcoding › Automatic playback**
controls how much weight that device fit receives: **Prefer** is the default,
**Strongly prefer** gives it more weight, and **Only when possible** excludes
device-incompatible releases when a compatible release exists. These modes
judge codec, HDR, resolution and container support; they do not override an
owner quality rule or app bandwidth preset, so Auto can keep the owner's
preferred source and convert it to meet those limits. When video encoding is
unavailable, Auto always requires a source whose video can be copied. An
audio-only conversion does not count as a reason to switch.

Jellyfin library rows list the same menu: **Auto**, then each version set under
**Releases › Profiles › Version menu** (by default one same-quality version).
Infuse builds its movie and episode pages from those rows, so its version
button lists them. Infuse's own **Play Version** setting (Auto, Highest
Quality, Lowest Quality or Ask) decides whether it asks; long-press Play to
pick another version later.

## Silo apps

Silo support is in development. Ether's Silo surface uses port 8090 by default;
if that port is occupied, check **General › How apps connect** for the
actual listening address.
Add that address in the Silo app and sign in with an Ether viewer account, or
approve the device's code in the viewer portal. A dash means the feature has
not yet been verified on the named client. Direct, remux, and transcode are
separate results. The release check includes this table.
Settings follow the pinned contract through revision 24.
A PQ video variant with unknown HDR10+ metadata stays available as HDR10 and
does not claim HDR10+. SDR and HLG variants remain available. For media with
an unknown transfer function, an omitted HDR10+ boolean means HDR10+ has not
been positively identified; the media remains playable.
Watch details include marker ranges only when the response has one probed file
those ranges fit. Every other file reports an empty marker set.
For an unresolved version, Silo's required size, duration and bitrate use zero
and required codec, container and resolution strings are empty. Playback resolves
the source and reports the known values when it starts.
Last-played codec, resolution and HDR describe the last recorded playback
sample and can briefly lag if storing a newer sample fails. The last-played
file identifier is omitted until it can be matched to an authorized version.
Native certification also requires verifying that Ether's stream request
headers reach direct playback and HLS playlists and segments, including after a
seek; this has not yet been verified on the physical devices.

<!-- certification-matrix:silo -->
| Client | Version | Browse | Direct | Remux | Transcode | Resume | Watched | Subtitles | Device pairing |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Silo for Apple TV, iOS and macOS | tvOS, Nov 2026 | waived | waived | waived | waived | waived | waived | waived | waived |
| Silo for Android and Android TV | Android 1.2.0 / Android TV 1.0.0 | pass | pass | pass | pass | pass | pass | pass | pass |
<!-- /certification-matrix:silo -->

## Apps and client support

Enable an app on **Apps**, then edit its configuration in its enabled app tab.
Ports are set only under **General › How apps connect**, which lists
each enabled app's port, local address and remote address. Use those addresses
rather than assuming a default port.
Press ⌘K to jump to any page or individual setting; the console opens **More
options** if the setting is inside one and highlights the row.
Client names below identify intended connection methods; native-device
certification and exact-build conformance remain pending.

| Surface | Intended clients and connection | Limits |
| --- | --- | --- |
| Jellyfin | Android TV, Swiftfin, Findroid, Streamyfin, Infuse, JellyCon, Roku; also Android phones, iPhone/iPad, Desktop, LG webOS and Xbox through the Jellyfin Web build served at `/web/`; server URL and viewer sign-in | Native feature matrix above is pending; the Jellyfin Web build is downloaded when Jellyfin is turned on (~32 MB) |
| Emby | Infuse using the server URL and Ether viewer account | Emby Web shells are unsupported. Infuse licensing still applies. |
| Silo | Apple and Android native apps; server URL and viewer sign-in or pairing | Versioned device acceptance pending; see Silo limits above |
| Stremio | Install the viewer-specific addon from the viewer portal in Stremio | Addon API only; no hosted Stremio web player |
| Files (WebDAV) | Infuse, VLC or Kodi with the viewer’s WebDAV credentials | Read-only virtual files; client playback and resume behavior require verification |
| M3U/XMLTV | Channels DVR or TiviMate with viewer-specific playlist and guide links | Live TV export; treat connection links as secrets |
| DLNA | LAN televisions and players with a ContentDirectory browser | Uses the owner-selected guest viewer’s policy; no per-device login; device compatibility pending |

### Plex monitoring and library tools

Ether automatically omits its generated TMDB Movies and TV Shows sections from
Tracearr so it skips catalogue scans and poster caching for those sections.
Your local, plugin, and custom libraries still appear in Tracearr. Now Playing,
session notifications, users, history, and playback artwork continue to work.
Tautulli, Kometa (Plex Meta Manager), and PlexAPI scripts retain access to the
generated sections.

## Set up

The setup wizard starts with language, app selection, and owner-account setup. If you
select Plex, sign in with Plex and claim the server; otherwise, create a local
Ether owner account. Jellyfin, Emby and Silo do not require a Plex account;
use Ether viewer accounts and the connection instructions on the Apps page.
On **Sources**, choose a debrid account or Usenet provider. On **Indexers**,
add a Stremio addon, a Torznab indexer for torrents, or a Newznab indexer for
Usenet. Choose **Skip this step** on either page to configure it later. Continue
through the cache and catalogue settings, then select **Finish setup**.
Out of the box there is no server quality cap, at home or away: each device
plays the best release it can show (phones up to 1080p, TVs and streaming boxes
up to 4K), and the app's own quality setting still applies. To limit quality,
open **Releases › Rules**. The two rows at the bottom decide what everyone gets
at home and away from home. Edit the away row to choose another profile (for
example the 1080p profile) or a **Max bitrate**. To limit one device, app or
viewer, choose **Add rule**. A rule wins over those two rows.
**Releases › Who gets what** shows the quality a viewer gets in an app, at home
or away, and which rule decided.
Ether supplies no media, provider accounts or indexer access.

## Manage source accounts and indexers

Add and edit Usenet providers, debrid accounts, and Newznab or Torznab indexers
under **Sources › Usenet**, **Debrid**, and **Indexers**. Each editor shows its
stable **Source ID** and **Priority**. Providers and accounts with lower
priorities are tried first. Indexers are all searched together: their priority
decides between equally good releases, and which indexer a post comes from when
several list it. Plugin sources share that order. On Usenet providers,
**Warm connections** uses the Usenet default at zero and disables the warm
floor for that provider with a negative value. On debrid accounts,
**Account capacity** uses automatic measurement at zero. On indexers and
**Import from Prowlarr**, **Daily limit** chooses **Unknown (Ether assumes
1,000)**, **Unlimited**, or a daily API request count; synced Prowlarr indexers
show the synced limit and whether it was overridden on that indexer.

A row labelled **From the sources file** was declared by the person hosting
Ether. Select **View** to see its locked settings and masked credentials.
Changes to that row take effect after the host edits the file and restarts
Ether. If the host removes the declaration, the previous console row with the
same ID returns after restart. See [Mounted sources](hosting.md#mounted-sources).

## Import provider accounts

Select **Import** under **Sources › Debrid**, **Sources › Usenet**, or on
the Sources step during setup. Choose a Decypharr `config.json`, SABnzbd
`sabnzbd.ini`, or NZBGet `nzbget.conf`. For NZBGet you can also connect
to the running service and read its configuration. If the service masks
provider passwords, use the configuration file or an administrator login.

Review the preview, select accounts, and add them. Ether checks each
selected account and appends successful additions to the current
providers. Existing entries keep their settings. NZBGet levels become
priority order, and levels above zero become backfill. NZBGet server
groups are specific to NZBGet. Decypharr import reads the configured
provider API key.

## Stream torrents through debrid

1. Under **Sources › Indexers**, add a torrent source: a torrent site (see
   [Sites](#sites)),
   or a Torznab URL with its protocol set to **Torrent (Torznab)**. If you
   already run Prowlarr you can import its indexers instead, but you don't
   need it.
2. Under **Sources › Debrid**, add your debrid account with its API key and use
   **Test** to check it. Lower priority numbers are tried first.

For **Torrin**, copy the key from [Torrin settings](https://torrin.app/app/settings).
It starts with `tr_`. Choose **Torrin** in the add drawer and paste it into
**API key**.

For **EasyDebrid**, sign in with the email code and copy your API key from the
[EasyDebrid dashboard](https://easydebrid.com/dashboard). Choose **EasyDebrid**
under **Sources › Debrid**, paste the key, and select **Test**. The config kind
is `easydebrid`. Ether streams files already in EasyDebrid's cache through the
server and sends the torrent hash without tracker URLs. The API exposes cached
files and links. Keep inventory, new downloads, and automatic cleanup are
unavailable on this account. Ether limits API calls to 60 per minute per key,
with at most one third available to background jobs, and honors provider
cooldowns. [EasyDebrid API reference](https://easydebrid.com/apidoc/index.html).

For **Debrider**, sign in to [Debrider](https://debrider.app/auth/login) and
copy your API key from account settings. Choose **Debrider** under
**Sources › Debrid**, paste it, and select **Test**. The config kind is
`debrider`. Ether streams torrents cached by Debrider through the server.
The API key is attached only to the server's request to Debrider and stays
out of playback links saved by Ether. Task creation, Keep inventory, and
automatic cleanup are unavailable on this account. The 60-call-per-minute
Ether limit and background share also apply.
[Debrider API reference](https://dave-1068841.docs.buildwithfern.com/debrider-api-documentation).

The list of services comes from the server, so it always matches the build
you run. **Debridge** (a debrid aggregator that serves your own underlying
debrid accounts from one endpoint) also asks for a **Service address**: the
base URL of your Debridge service, with your token as the API key. In
`config.json` that is the `baseUrl` field of a `debrid.providers` entry; it
is required for `kind: "debridge"` and ignored by other services. When a
provider cannot say whether a torrent is cached (a degraded or transient
answer), Ether treats that as *unknown* — the release is skipped for now,
never marked as uncached — and a provider that gives a cache answer a
lifetime (`ttl_seconds`) bounds how long Ether remembers it; `0` means the
answer is used once and not remembered at all.

Without an enabled debrid account, torrent results are ignored. Ether streams
the file over HTTPS from your debrid service; it never joins a torrent swarm and
never downloads a whole file.

- **Cached torrents only** (on by default): a torrent is used only if your
  service can serve it now, so playback never waits for a download. When no
  release of a title is cached, the player says so and suggests turning this
  off. Turned off, pressing Play on such a title sends its best release to your
  first debrid service that takes it (one download per title). The player says
  it is downloading, and a later Play starts it once the download finishes. If
  the service refuses the download or the account is at its active-download
  limit, the player says that instead. The change applies at once, without a
  restart.
- **Remove uncached torrents** (on by default): torrents Ether added that turn
  out not to be cached are removed again. Cached torrents stay on your account,
  so the next play of that title starts straight away.
- **Season packs:** for an episode, Ether streams that episode's file from a
  torrent season pack. Pins, blocks and health checks apply to the episode.

Ether uses recent sustained playback reads to estimate account capacity.
The estimate can break ties between similar releases. If you know your
account's capacity, set `throughputMbps` on its entry in `debrid.providers`
in `config.json`. Use a positive whole number in Mbps, or use `0` to measure
automatically.

Torrents whose video is inside RAR archives are skipped. A result that only
offers a `.torrent` link costs one indexer download to read its hash.

### Stremio addons as sources

A Stremio add-on can bring catalogues, streams, subtitles or live channels. To
add one with everything it offers, open **Plugins**, choose **Add**, and install
it from its link. Its switch and settings are then on **Plugins**, and its
catalogues also appear under **Integrations › Catalogues** and can fill a
library.

To add one only as a place to search for releases, open **Sources › Indexers**
and choose **Add indexer › Stremio addon URL…**. Either way, use the configured
install link (`https://…/manifest.json` or `stremio://…`). Choosing a torrent protocol on a Torznab indexer does not
make it a Stremio addon.

Ether asks an addon for a title by IMDb ID when the addon accepts them, else
by TMDB ID. Addons that look anime up only by Kitsu, MyAnimeList, AniList or
AniDB ID are asked by that ID for anime: the first time such an addon needs it,
Ether downloads the community [anime-lists](https://github.com/Fribb/anime-lists)
mapping (about 6 MB, refreshed daily) and uses an ID only when the mapping
names exactly one entry for the season and episode. Other titles, unmapped
seasons, whole-season requests and season-zero specials are not asked. **Test**
checks the addon's manifest and advertised movie/series stream support; a
successful test does not prove that a particular title returns usable releases.

A result needs a release name and one of these, tried in order:

- **A torrent hash** (explicit hashes, magnets and supported hash-bearing
  resolver URLs): Ether checks and streams it through your enabled debrid
  accounts. Without a debrid account, a torrent the addon also linked plays
  through that link instead.
- **An NZB link** (`nzbUrl`): a Usenet release, downloaded like any NZB and
  streamed from your Usenet providers. It is ignored until a Usenet provider is
  enabled.
- **An HTTP stream link**, including an addon's own resolver or playback URL:
  Ether reads it directly with range requests, without needing a debrid account
  of its own. Before playing, one small request checks that the link serves the
  whole file. An error page, a short "downloading" clip or a server without
  range requests is skipped for now and tried again later. With **Cached torrents
  only** on, links the addon labels only as uncached are left out.

  Opening an addon's link usually makes the addon fetch that release (resolve
  it on its debrid account, or download and import an NZB), so Ether opens one
  link per Play: the next one only after the first fails, and none while it is
  still being prepared. **Concurrent checks** does not apply to these links.
  Detail pages, warm-ups, next-episode prefetch and availability checks never
  open them, so an addon-only title starts without a prepared opening.

External-player links and YouTube IDs have nothing Ether can stream.

HTTP and NZB links may point at the addon's own address, even on your network.
Any other address they lead to, including redirects, must be on the internet.
Request headers the addon asks for are sent only to the addon's own link. Links
are never shown in the owner UI or logs, because they can carry the addon's
credentials.

Use the configured install URL supplied by the addon. Addon settings and
credentials encoded in its URL path are retained; query-string configuration
is not. Ether's general indexer API-key field does not configure a Stremio
addon. Some addons require their own login or key, separate from the debrid
account configured under **Sources › Debrid**. Keep configured links private.

Ether checks torrent availability through your enabled debrid accounts. An
addon's cached labels are hints, not proof that your account can stream a file.
Some public instances also refuse server clients; use an instance that permits
them or a self-hosted instance.

Language flags in an addon's results (🇫🇷, 🇲🇽 for Latino Spanish, 🇧🇷 for
Brazilian Portuguese) and "Multi Audio" count as the release's audio
languages.

Self-hosted DMM hashlist indexers that speak Torznab, such as Zilean
(`http://HOST:8182/torznab`) or StremThru (`https://HOST/v0/torznab`), can be
added as Torznab URLs with protocol **Torrent (Torznab)**; Ether adds `/api`.
When a Torznab feed marks results with `cachedon` (`rd`, `ad`, `tb`), Ether
treats them as cached hints for Real-Debrid, AllDebrid or TorBox, like an
addon's labels, and tries a marked account first.

### Which source plays

Ether never trades quality for speed. Among releases of the same quality, it
puts the source that starts faster first. Set this under **Releases › Profiles ›
Which source goes first**. It applies to every profile:

- **Start fastest:** once both sources have enough plays, the one with
  the lower measured start time goes first. Until then, popular titles use
  cached debrid first. The measured times are shown beside the setting.
- **Usenet first** or **Debrid first:** that source goes first when releases
  are equal in quality.
- **Always Usenet** or **Always cached debrid:** that source goes first even
  when the other has a better release. Ether falls back to the other source
  when the first has nothing that plays.

The best release from the other source is checked at the same time, and both
remain available for failover. **Releases › History** shows when routing moved a
release, and why.

## Sites

Ether can search sites itself, without a separate indexer manager. Each
site runs from a *definition*: a YAML file in the Cardigann format
that Prowlarr and Jackett also use, describing the site's search pages,
sign-in, settings and categories. **Ether ships no definitions.** Install only
definitions for sites you have the right to use, and follow those sites'
rules.

A definition is not searched by itself: it describes *how* to search a site.
The site is searched once you add it as an indexer, and it then appears in the
indexer list like any other indexer. One definition can back more than one
indexer, for example two accounts or two mirror addresses.

### Install definitions

Under **Sources › Indexers › Site definitions**, below the indexer list (the
source for definitions is under **More options** there):

- **Installed** counts your definitions and how many your indexers use.
  Definitions no indexer uses yet are listed under **Not added as an
  indexer**, each with **Add as indexer** and **Remove**. A definition an
  indexer uses is shown in that indexer's drawer instead, with where it came
  from and any warnings, so each site appears once on the page.
- **Upload definition** takes a `.yml` file or pasted YAML. Ether checks it
  before installing and lists anything it does not support (for example a
  captcha sign-in or an unknown filter) as a warning beside the definition.
  You can also upload from **Add indexer › Site…**, which continues straight
  to the new indexer's settings.
- **Definitions source** (optional) is a folder of definitions you trust: a
  GitHub folder URL (`https://github.com/<owner>/<repo>/tree/<branch>/<folder>`),
  the matching raw folder or GitHub contents API URL, or a URL that returns a
  plain list of definition files. Ether reads the list only when you add a
  site, and downloads a definition when you pick it.
- **Update definitions** re-downloads every definition that came from the
  source and installs the ones that changed. Uploaded definitions are left
  as they are. A definition that an indexer uses cannot be removed.

### Add a site

1. Choose **Add indexer › Site…**, search, and pick an installed definition,
   install one from your definitions source, or upload one. Sites you have
   already added are marked **Added**.
2. The drawer shows the settings the definition asks for, such as a username
   and password, a cookie, a passkey or a sort order. Passwords are stored
   encrypted and shown as `••••` afterwards; leave them to keep them.
3. **Site address** defaults to the definition's first address; alternative
   addresses are listed under it.
4. Set daily search and download budgets if the site limits them.
5. **Test** signs in and runs a sample search, then shows how many results it
   found and a few titles, or the site's error.

Sites appear in the same list as Newznab and Torznab indexers, with a
**Torrent site** or **Usenet site** badge, their address and their last test
result. They share
the same search order, daily budgets, result cache and failover. Torrent sites
stream through your debrid account; a definition that serves NZB files
streams from your Usenet providers.

### Sites behind a browser challenge

Some sites put a Cloudflare challenge in front of their pages. Ether cannot
pass it alone and reports that the site needs FlareSolverr. If you run
[FlareSolverr](https://github.com/FlareSolverr/FlareSolverr), enter its
address (for example `http://localhost:8191`) under **More options** on
**Sources › Indexers**. Ether
asks it to solve the challenge only when a site presents one, then reuses
the clearance it returns.

Sign-ins that need a captcha are not supported; if the definition offers
cookie sign-in, paste the cookie from a signed-in browser instead.

## Share with viewers

Use Plex library sharing to invite people or remove their access. They appear
under **Viewers › People** after signing in. A viewer's page has the tabs
**Overview**, **Home**, **Taste**, **Recent activity**, **Audio & subtitles**,
**Limits**, **Sign-in & devices** and **Lists & alerts**. Use **Limits** for
content and playback limits. To cap one viewer's quality, add a rule under
**Releases › Rules**. Each viewer keeps their own history and recommendations.

If you limit a share to a label in Plex, that person sees only titles that carry
the label in Ether. When no title has it, the share is empty: give the titles the
label, or take the limit off.

Use **Viewers › Security** to review or clear active sign-in lockouts.

## Libraries, catalogue and Home

Ether appears as its own server in Plex, with Movies and TV Shows libraries.
Rename a library in its **Settings** tab under **Libraries**; Plex's own library
rename does not stick because Ether generates the libraries. A library can list
titles from the catalogue, files from folders on your server, or both. A
catalogue entry does not guarantee that your configured sources have a playable
release.

Your existing Plex Media Server keeps its own libraries and files. Ether does
not merge or replace them. Plex Home can show rows from multiple pinned
libraries, so check the server name beneath a row and pin the Ether libraries
you want to browse in your Plex app.

Open a library and use its **Rules** tab to control what Ether exposes. The
catalogue itself is set up under **Integrations › TMDB**. **Collections**
groups titles within those libraries. **Home Screens** arranges recommendation rows;
changing a Home row does not delete a library or remove a title from the
catalogue. Plex's own Watchlist and other Plex-provided navigation remain
client features.

Under **Integrations › TMDB**, **Include erotic films and shows** is off by
default. Off, Ether hides titles TMDB marks as erotic from everyone, including
a show’s seasons and episodes. Titles you keep stay visible: your own files,
Radarr and Sonarr downloads, and titles you added by hand. Turn it on to
include the rest under your usual age limits, PIN and sharing rules. Ether
always excludes titles TMDB marks as pornographic from its catalogue.

The switch keeps your previous **Include adult titles** setting. Hiding a
title preserves watch history and playback progress. After an update, titles
already in the catalogue get TMDB's mark when Ether next reads them. With
**Hide obscure titles** at **Some** or **Most**, the titles above its vote bar
(100 or 500 votes) are read within a week. The others are read only when TMDB
changes them or someone opens them. TMDB can also miss a title. To hide one yourself, open **Libraries**, choose the library and
go to **Rules**.

In a library's **Browse** tab, use **Add to Watchlist** on a title card or in its
details drawer. The watchlist viewer picker starts with your owner profile;
select up to ten household viewers to update them together. A card shows the
number of selected watchlists containing the title. When only some contain it,
the add action adds it for all selected viewers; when all contain it, the
remove action removes it for all. These titles use Ether's watchlist monitoring,
including the Watchlist and Now available rows and availability alerts when
those features are enabled under **Viewers › Watchlists**.

Ether also sends the change to an enabled, linked Trakt account while
**Trakt watchlists** is on in **Viewers › Watchlists › Sources**. If that write
fails, the console reports it and the change remains in Ether; update Trakt
separately. Plex watchlist changes stay in Ether: Ether does not write to
plex.tv, and a subsequent Plex watchlist sync can restore an item removed in
Ether. Remove it in Plex as well if you do not want it restored.

### Play files from folders on your server

Ether can play the files you already have next to what it streams. Your files
stay where they are, and you don't need Sonarr or Radarr.

1. Open **Libraries › New library** and choose **Folder on this server**. Add one
   or more folders Ether can read.
2. Choose **Movies**, **TV shows**, **Movies & TV shows** or **Home videos**, and
   name the library.

To add a folder to a library you already have, open the library's **Sources**
tab and choose **Add source**. When you have a matching file, Ether plays it
before it looks for a stream. Files Ether can't match are
listed under **Unmatched files** in the **Sources** tab.

**Home videos** is for family recordings and anything else that isn't in a film
catalogue. A folder library for movies or shows also has a **Home videos** tab:
choose **It's a home video** on an unmatched file to move it there.

File names, Docker and network paths, discs and shared drives are covered in
[Add local files](local-files.md).

### Radarr and Sonarr libraries
Under **Integrations**, open the **Radarr** or **Sonarr** subtab and manage a
connection. Add the connection as a source when you create a library.
Ether imports every matched title, including titles the Arr leaves unmonitored.
The title's details show its monitoring status, download status, quality
profile, and tags. **Missing** means the Arr has no downloaded file for the
title. Ether can still find other playable sources for it.

**Read only** is the default. Ether polls for changes hourly and when you
request a refresh. To play files from either mode, enter the path to the
shared folder as seen by the Arr and by Ether. For example, map `/movies` to
`/mnt/media/movies`. Ether follows library symlinks, including links made by
Decypharr or RDTClient that point into a debrid mount such as zurg with rclone.
In the connection settings, fill in both mount fields to allow links into the
debrid mount. If the mount has the same path on both sides, enter it in both
fields. For example, if a Decypharr link points under `T:\__all__` and Ether
can read that same mount at `T:\`, enter `T:\` in both fields. After saving,
rescan the Local folders library.
Ether checks each file as it looks for playback sources. For `.strm`
files from other tools it opens the HTTP or HTTPS link with byte ranges.
Links Ether created point directly back to the grabbed release. The subtab shows how many recently checked files it could open and
an example of any unreachable path. If a target is unavailable, Ether can
use its usual remote sources.

Choose **Full integration** to turn on live updates and allow changes from
Ether. Use an Ether URL that the Arr can reach and check the live update status
on the connection subtab. Ether keeps polling as a fallback. In **Defaults
for new titles**, load the server's root folders, quality profiles, and tags,
then save your choices. Sonarr also lets you set episode monitoring and
season folders. Open a movie or show's title actions and choose **Add to
Radarr** or **Add to Sonarr**. Ether applies your defaults, adds the `ether`
tag, and asks the Arr to search. For shows already in Sonarr, use the
monitoring actions beside the season heading or in an expanded episode.
Switching back to **Read only** removes the live update notification and
turns off these actions. These actions require the Ether owner.

### IPTV movies and shows

Open **Sources › IPTV**, add or edit an **Xtream Codes login**, and turn on
**Use for movies & shows**. Ether indexes that provider's VOD movies and shows
and matches them to catalogue titles by TMDB ID so they can play anywhere those
titles appear.

To browse a provider's films or shows in their own library, open **Libraries ›
New library** (or **Titles come from › Change** in an existing library) and
choose the IPTV provider under **IPTV**, then pick **Movies** or **TV shows**.
The library lists every VOD entry matched to a TMDB title for that library kind
and works across every app you turn on for the library. Entries without a
matching TMDB title are left out of the library and counted inline beside the
source's status, where you can also sync again or jump to the provider in
**Sources › IPTV**.

## Console settings supplied by your host

If a setting says it is set by the environment, Ether shows the active
value and locks editing. Credential fields stay masked. If you manage the
deployment, you can remove the override and restart Ether to return to the
saved console value.

- **Apps › Plex › Account** shows who claimed the server and whether the
  claim came from the environment. On first setup or with no Plex owner,
  you can sign in through Plex or paste a code from [plex.tv/claim](https://plex.tv/claim).
- **Apps › Published addresses** shows the addresses used for public links.
  An app address supplied by the environment takes precedence for that app.
- **Integrations** contains Trakt, Simkl, OpenSubtitles, SubDL, SubSource,
  TheIntroDB, and the language model and speech-to-text keys. Trakt and
  Simkl stay on while either app credential is set by the environment.
- **Playback › Extras** contains the optional SkipDB key. **Sources ›
  Import from Prowlarr** contains the Prowlarr URL and API key.
- The main listener port is under **Apps › Plex**. The dedicated owner
  console port is under **General**.

See the [environment variable table](install.md#environment-overrides).

## Import viewing progress from Trakt

Enable Trakt under **Integrations**, then link the viewer under **Viewers ›
Sign-in & devices › Connected accounts**. Under **Trakt**, choose the viewing
progress direction. **Trakt → Ether** imports from Trakt, **Ether → Trakt** sends from Ether,
and **Both** enables both directions. The direction applies to watch history and
resume points. Watchlist sync has its own settings.

Ether checks when the viewer uses a playback app. Use **Check Trakt now** to request
a check from the console. The check runs independently of playback and
matches movies and episodes already in Ether by their external IDs. Review
titles Ether could not match in the Trakt section.

## Sync watch history with Simkl

Enable Simkl under **Integrations**, then connect the viewer under **Viewers ›
Sign-in & devices › Connected accounts**. Ether sends new completions to Simkl
and checks Simkl for new watch history automatically, about once an hour.
Use **Sync history** to check immediately. **Last imported activity** shows the
latest Simkl activity covered by an import. Reconnect the viewer if Simkl
authorization expires or is revoked.

Sync keeps existing history and skips anime episodes without a verified mapping.

## Organise your Home

Home and each library’s Recommended page start with suggested rows you can
edit. These include Continue Watching and discovery rows such as Trending.
A page only shows rows on its list. The console keeps the list in your order
and dims rows that are empty or unavailable for the preview viewer.

Open **Home Screens** and choose **Home** to edit what apps show first.
This also controls the rows Plex shows on its main screen for each library.
Choose a library page to edit the rows inside that library. Use **Preview**
to see how the page looks for a viewer, device, or time. To make a personal
exception, choose the viewer beside the page name first. Ether asks whether a change is for everyone or just for that viewer.

A collection that contains movies and TV shows can appear as a single Home
row. Add the collection in **Home Screens**. Each title opens its own movie
or show page, subject to the viewer’s library access and age limits.

To follow a public TMDB user list, add the **TMDB user list** source and paste
its list URL or numeric ID. Choose **Source** sort to keep the list order. Ether
refreshes it on the collection’s chosen schedule and keeps up to 5,000 items.
Private or missing lists cannot be read. Normal release-date and visibility
rules still apply to titles in the list.

Movies appear from their theatrical release date. Shows, seasons and episodes
appear from their air dates. Items with no known release date stay hidden.
Under **Upcoming content** in **Integrations › TMDB**, **Show upcoming movies** and
**Show upcoming episodes** list unreleased titles early; both are off by default.

### Browse by language or country

In **Home Screens**, choose **Add a row** and search for the row.
**Cinema in a Language** can pick a language from viewing history or use a
language you choose. **Made in a Country** shows movies and shows from the
country or region you choose. Both use the information already in the
catalogue.

In a collection, use **Original language** to match the language a title was
filmed in and **Country or region of origin** to match where it was made. For
example, use both rules with **Match all** to find Korean-language productions
from South Korea. Use **Viewers → Limits → Catalogue rules** to control which
titles a viewer can see.

Under **Viewers → People → viewer → Taste**, open **Languages I'd like more
of**. Choose languages and save. These titles can rank higher as Ether
updates recommendations, and titles in other languages stay eligible.

### Built-in collections: every row is editable

In **Home Screens**, open a row and choose **Edit collection**. You can also open
these collections from **Collections**, under **Built in**. In **What’s in it**, change the source options, add rules or
exclusions, choose a sort, and set a limit. **Ether’s order** keeps the order
Ether gives the row, and a limit of **0** uses the row’s usual size.

Changes apply wherever that collection is used. For rows such as **Because You
Watched**, the same rules, sort and limit apply to each shelf Ether makes for
the viewer. Existing rows with custom options get their own collections, so
their options stay intact. Use **Reset to Ether’s default** to restore the
original settings, or **Duplicate** to make an independent collection. Built-in
collections start with **Show in Collections** off. Generated collections
show how they update in place of a stored title count. Shelves and rows from
enabled plugins appear under **From [plugin name]** and open in the same editor.

Live rows list channels, playlist rows list playlists, and some plugins draw
their own rows in Vela. Their row settings show what those rows contain.

### Choose Home rows

1. Open **Home Screens**. Choose the page to edit (**Home** or a library) and
   whose screen to show (**Everyone** or one viewer).
2. Choose **Add a row**, or **+** between two rows, and pick what fills it.
3. Drag a row to move it. Open a row to change its name, look, schedule and who
   sees it. **Hide** keeps a row in the list without showing it, and **Remove**
   takes it off the page.
4. **How Ether picks rows** sets how adventurous, varied and fresh the rows are.
   When you edit one viewer's screen, **Let Ether add rows** (in the same menu
   as the viewers) lets Ether add its own picks for them.
5. Choose **Save** and reload your app.

More ready-made rows for films and shows are under **Collections › Templates**.

### Show upcoming sports and events on Home

The **Upcoming events** row lists games, fights and other events that have not
started, soonest first. It shows in Plex, Jellyfin, Emby, Vela and Silo apps.
Live TV does not have to be on.

1. In **Plugins**, install one that lists live events, such as **Sports**, and
   turn on the leagues you follow in its settings.
2. In **Home Screens**, add **Upcoming events** and choose **Days ahead** (up
   to 14). To shorten the row, enter **Leagues** by name or short name (for
   example `NFL, UFC`), or turn on **Favourite teams only**.
3. Choose **Save** and reload your app.

Each card opens a details page with the start time, venue and broadcasters. It
cannot be played. In Plex the card's name starts with the time, and in
Jellyfin, Emby and Silo the poster shows it, both in the server's time zone.
Vela shows it in the time zone of your device. Ether reads the schedule in the background, so the row can take a
minute to appear the first time. It is hidden when nothing is coming up, and
from viewers with a content rating limit, because events carry no rating.

### Put your watchlist on Home

1. Add wanted titles to your Plex Watchlist.
2. In Ether, open **Viewers › Watchlists › Sources**, enable
   **Watchlist monitoring** and **Plex watchlists**, then save. Opening-minute
   warm-up for a title that just became playable is **Cache › Preloading ›
   Warm up new arrivals**. Use **Tell me too** under **Viewers › Watchlists ›
   Alerts** to send availability alerts to the channels you set up in
   **Notifications**.
3. Open **Viewers › People › your viewer › Lists & alerts**. **Sync viewer**
   imports the list. Use **Check availability** to check for playable releases.
   Importing a title alone does not prove it can stream.
4. Return to **Home Screens** and inspect the same viewer's preview. The watchlist
   rows are **Waiting for a stream** and **Now available**. Check that your
   page has a **Watchlist** row. Enable **Split by availability** to show both
   shelves, then save and reload Plex Home.

A watchlisted show becomes available through its first episode. After that,
Ether keeps looking for each new regular episode as it airs (hourly for the
first two days, then on the normal check interval). When a playable release
turns up it sends one **Watchlist title available** alert for that episode and
warms its opening, however many viewers follow the show. Specials and
unaired episodes never trigger an alert.

Plex watchlist access covers the owner and supported Plex Home members.
Sharing a server with a friend does not grant access to that friend's Plex
Watchlist. Trakt watchlist monitoring is a separate option and requires that
viewer's linked account.

With **Trakt watchlists** off in **Viewers › Watchlists › Sources**, Ether
neither imports Trakt watchlists nor writes to them, and the owner's Plex
watchlist feed is not copied to Trakt. When Trakt refuses a write, Ether keeps
the change, tries again on the next sync and shows the error on the viewer's
profile under **Lists › Watchlist**. When Trakt refuses because the viewer's account is at
its list limit, that tab says **{name}'s Trakt watchlist is full. Changes are
kept in Ether.**, and the viewer reads **Your Trakt watchlist is full. Changes
are kept in Ether.** at **/ether/me** under **Account › Connected accounts**. Ether then stops retrying that viewer's changes: a new add waits
without being sent, except one add a day, and a removal is sent once and,
if Trakt refuses it, waits. Up to 1,000 adds wait; a
removal of a title on Trakt always waits, since it can only free room, and
removing a title that is only in Ether sends nothing. A later change to the
same title replaces the waiting one, so removing a title cancels its waiting
add, and re-adding a title past the 1,000 adds cancels its waiting removal and
leaves it as it is on Trakt. A removal that waits keeps the next import from
bringing the title back. A complete import drops waiting removals of titles
no longer on Trakt and waiting adds of titles already there. When Trakt lists
a title without a TMDB ID that could be the removed one, the removal keeps
waiting. The first removal
Trakt accepts clears the message at once, and so does the one add a day
that Ether still sends: after room was made on Trakt itself, an add made a
day or more after the last one sent clears it, with nothing taken off. If
Trakt refuses that add, it waits and the next is due a day later. Once the
message clears, Ether
sends every waiting change in order, with no restart or setting needed. If
Trakt refuses one of those again, the message returns and the rest keep
waiting. A change that fails for another reason waits for the next sync and
does not hold back the others. Turning **Trakt watchlists** off stops the
sending after the change in progress. While it is off, a change to a title
replaces one that already waits, and no other change is kept for Trakt.

### Hearts as the watchlist in Jellyfin and Emby apps

**My heart is my watchlist** is a per-viewer switch, off by default. Viewers
turn it on at **/ether/me** under **Account**; the owner sets it on the viewer's profile under
**Lists › Watchlist**, where it reads **The heart is the watchlist**. On both
pages it is on the **Heart in Jellyfin and Emby** card. While it is on, in Infuse, Jellyfin Web, Jellyfin for
Android TV and other Jellyfin or Emby apps, the heart on a film or series adds
it to or removes it from that viewer's Ether watchlist, and the heart on a
season or episode does the same for its series. Hearts and favourites lists in
those apps show the watchlist; a season or episode shows its series' state.
People, music, plugin items and collections keep real favourites, and Plex,
Vela and Silo are unchanged. Turning the switch on or off deletes neither
favourites nor watchlist items.

When **Watchlist monitoring** is on, Ether also syncs MDBList watchlists for
linked viewers. Turn on MDBList in **Integrations**, then link each viewer's
key under their **Connected accounts**. If the owner hasn't linked a
personal MDBList key, Ether uses the MDBList key from **Ratings** for the
owner's watchlist only.

For a hand-picked list, create a collection and add it to Home from
**Where it shows** in the collection editor.

## Edit settings

Use an **Edit** or **Create** action to open a drawer, make changes and save. Start with the settings relevant to
what you want to change:

| Task | Where to look |
| --- | --- |
| Connect providers and indexers | **Sources** |
| Inspect a failed source search | **Releases › History**, then open the attempt |
| Inspect observed playback | **Activity › History** |
| Change one viewer's track preferences | **Viewers › viewer › Audio & subtitles** |
| Change household audio and subtitles | **Playback › Audio** and **Playback › Subtitles** |
| Arrange Home rows | **Home Screens** |
| Choose artwork for one title | The title in **Libraries**, then **Change artwork…** |
| Set up poster providers, MediUX or Fanart.tv | **Integrations** |
| Choose which poster source goes first | **Metadata › Posters**, under **Poster sources** |
| Add a Stremio add-on or another plugin | **Plugins › Add** |
| Read the log or download it | **Problems › Logs** |
| Change ports and addresses | **General** and **Apps** |
| Trust a reverse proxy | **Apps › Overview › Away from home › Reverse proxy** (or `ETHER_TRUSTED_PROXIES`, which then replaces that list) |
| Publish one public address from behind a proxy | Set `ETHER_PUBLIC_URL` (for example `https://alice.example.com:443`); **Apps › Overview › Away from home** then shows it read-only and Ether publishes only it to Plex |
| Configure a language model | **Integrations › Language model** (shows **Built in** if supplied by `ETHER_AI_*` on an untouched instance; owner changes persist) |

Activity history has one row per viewing. Opens of the same title by the
same viewer and device within five minutes of each other (probes, a decision
and start, a reopen after a seek or a stop and replay) continue one row. A row
appears once media is delivered; an attempt that fails first is listed with
its error and does not count as a play.

A playback attempt can fail before Activity history begins. Quality history
records source-selection results, including failures; open its details for
candidate rejection reasons and effective playback limits. Neither a
catalogue poster nor an indexer's “cached” label guarantees a playable source.

## Versions, trailers, downloads and previews

Detail pages can list several versions of a title, such as 4K, a
high-compatibility 1080p release or an extended cut. Right after the automatic
choice, other releases of the same cut, resolution and HDR type are listed,
named by quality, audio, size and release group, so you can switch if one
fails. **Releases › Profiles › Version menu › Same-quality versions to offer** sets
how many (0 to 5; 1 by default, 0 turns the extra versions off). Choose one with Plex's **Play Version**; otherwise Ether picks the
best version for the device. Turn on **Offer alternatives at every resolution**
to distribute that count across the available resolutions instead. With one
alternative, the menu can list a 4K, a 1080p and a 720p release, then one more
of each, when eligible results exist. Auto stays first in the menu, and the
total stays within seven entries. Ether gives each resolution a place before
filling extra copies, removes duplicate files, and preserves profile and device
limits. Turn on **Offer each source at every resolution** to add a Remux, a
Blu-ray encode and a WEB release (WEB-DL or WEBRip) at each resolution, so a
lighter WEB-DL still shows beside a tier full of remuxes. Higher resolutions
come first when they do not all fit: on a 4K profile that is Auto plus the 4K
and 1080p choices. Auto is unchanged and still follows your profile. **Offer
higher versions** remains a separate opt-in for choices above the profile's
resolution ceiling. These modes are off by default.

For **Auto → 4K UHD → 1080p → 720p → SD**, open **Releases › Profiles ›
Version menu**, turn on **One version per resolution**, and save. Ether shows
one copy at each resolution with an eligible release, in that order. Choose a
profile and device that allow 4K to see all five when those copies are available.
The setting is off by default. It takes precedence over extra copies while on.
You can also set `ETHER_ONE_VERSION_PER_RESOLUTION=true` on the server.

For finer control, `resolver.sourceVersions` in `config.json` sets each source
at each resolution to `"offer"`, `"required"` or `"off"` (an omitted cell is
off), and replaces the single switch when present. Restart Ether after editing
the file:

```json
"sourceVersions": {
  "2160": { "remux": "offer", "web": "required" },
  "1080": { "remux": "offer", "web": "required" }
}
```

A **required** choice is listed ahead of every offered choice and alternative,
so the seven-entry limit never drops it; it is the best release of that source
at that resolution that your profile and the device allow. Offered choices fill
the remaining places, higher resolutions first. Every app's version menu
(Plex, Jellyfin, Emby, Vela and Silo) lists the same choices.

Version names show the audio languages a copy carries, such as `· ENG/JPN`,
when its name or a check of the file says so, so a dubbed copy can be told
apart from the original. Turn on **Offer a version in each audio language**
(`resolver.languageVersions` in `config.json`, off by default) and the menu
also adds, right after Auto, the best copy it can find in each of the viewer's
other audio languages — up to three, ranked by the same profile rules, and
never a copy the menu already lists. Auto does not change. A language with no
copy is simply left out.

### Track details from RemuxDB

Until a version has played or been probed, its tracks are a guess from the
release name. Turn on [RemuxDB](https://remuxdb.1632022.xyz) in **Integrations
› RemuxDB** (or `"remuxdb": {"enabled": true}` in `config.json`; **Base URL**
under **Advanced** or `remuxdb.baseUrl` points at another instance) to fill in
the real video, audio and subtitle tracks of unprobed torrent versions from
files other media servers probed during playback, matched only by exact info
hash and known file. RemuxDB is off by default because each lookup sends only
the title's IMDb ID (with season and episode) and a random ID per start to that
service; lookups run in the background without holding up detail pages, and
their tracks stay estimates while Ether's open-time checks still use only its
own probe.

Plex may check whether these versions are available before Play. These checks
keep the existing 2-second default so slow sources do not hold up detail pages.
For unusual backends that need more time, set `plex.fileCheckTimeout` in
`config.json` to a duration such as `"8s"` or `"15s"`, then restart Ether.
The setting is config-only and is shared across clustered nodes; omitted or
`"0s"` uses 2 seconds. A shorter client request deadline still wins. Longer
checks can delay detail pages; an inconclusive check keeps Play available.
This setting does not change playback preparation timeouts or release ranking.

After a restart or candidate-cache expiry, an
admitted detail-page warm-up that reuses your remembered release also requests a
background search for versions. Your remembered source does not wait or change;
a later page load can show alternatives after that search succeeds. Refills
share an episode-specific search key across viewers and clients, allow at most
two searches at once with a 45-second ceiling, and use the existing indexer
limits and cache lifetimes. Full capacity skips the refill rather than queuing
it; there is no polling or automatic retry. Disabled or refused warming does
not request one, and empty or failed searches retain the current single-version
fallback. Version lookup itself remains cache-only.

Search also accepts descriptions such as "90s thrillers under 100 mins" and offers a
matching collection; rate it to keep it as a personal collection.

Plex can Direct Play a compatible Usenet file after its source passes the
health check. For a source that has not passed a complete check, Ether can use
Direct Stream when it can keep the original picture and sound. This lets Ether
switch to another copy if the source fails during playback. Direct Stream can
also be needed after Ether switches sources and the original file's byte ranges
are no longer available. On an unverified source, Plex for Android can also
convert a surround track that its streaming player cannot use. Activity shows
the reason for these sessions.

These settings have no dedicated pages yet. The owner UI lists them alongside
the server's general settings; they are stored in the server's configuration
file under these names:

- `downloads`: offline downloads, on for the owner. Set `allowFriends` to let
  viewers download.
- `extras`: trailers and Cinema Trailers, off until `enabled` is set. Configure
  `resolverCommand`, a yt-dlp-compatible tool you install.
- `personalize`: post-play ranking, detail-page headers and session-based Home
  changes.
- `transcode`: `fastStart`, `abrLadder`, `abrLadderUnderCopy`, `vbvReservoir`
  and `spikeGovernor` control adaptive streaming. `abrLadderUnderCopy`
  (default on) keeps soft encode rungs under Direct Stream / video-copy when
  `abrLadder` is on; set it false to advertise only the copy primary.
- `usenet.minIdle`: warm provider connections kept ready for playback.
- `usenet.loadMode`: `inOrder` (default) or `balanced`; see
  [Source interruptions](#source-interruptions).
- `usenet.readAheadParallel`, `usenet.readParallel`, `usenet.prefetchParallel`
  and `usenet.prefetchSharePercent`: how many articles a stream downloads at
  once (0 keeps the default). They apply to one computer; see
  [Usenet streaming speed](#usenet-streaming-speed).
- `usenet.serveArticlePrefix` (off by default, **Send article starts
  early** on the Usenet page) applies to direct playback, WebDAV file
  reads, and Arr stream links served by this computer. An eligible first
  read can send bytes before the article's CRC is checked. The rest of
  the response and the cache wait for confirmation. If confirmation fails,
  the server aborts the response. `ETHER_USENET_SERVE_ARTICLE_PREFIX`
  sets and locks the option.

- **Start playback before the Usenet check finishes** is off by default.
  When enabled, a video transcode can start once Ether confirms the opening
  and checks the first part of its usual sample. Ether checks the rest in
  the background and tries another release if it finds missing data. This
  also applies to picked version slots that allow another matching release.
  Direct play, remuxing, exact file picks, owner pins, downloads, and Live TV
  wait for the full verdict. A recent full pass can shorten the first stage
  when its six-hour trust expires. To set and lock this option through the
  environment, use `ETHER_USENET_STAGED_HEALTH=true` or `false`.

Preview thumbnails appear while a title plays and fill in as playback
progresses. There are two ways:

- When someone drags the seek bar, Ether makes the ones they look at.
- **Thumbnails ahead of time** makes one for every 10 seconds before anyone
  seeks, for the parts of the video that have already loaded. It never downloads
  anything for them. For a 4K film on a server without a graphics chip that
  takes about 3 % of one processor core. Playing, converting and thumbnails that
  someone waits for always go first. It is on unless you switch it off under
  **Playback > Streams & transcoding**; your choice stays when you update.
  Without **Seek previews** it does nothing.

Thumbnails are kept in the data folder, so the next play finds them.

If a Plex Media Server that uses the same local files has already made
thumbnails, Ether can show those instead. Give Ether read-only access to the
server's **Media** folder, then enter its path under **Playback › Streams &
transcoding › More options › Plex thumbnail folder**. Files without a match and
streamed titles keep using Ether's own thumbnails.

## Pre-rolls

A pre-roll is a short video of your own, such as a cinema sting or a seasonal
greeting, that plays before a movie or an episode. Add them in the owner
console's **Pre-rolls** page: upload a video, or give the full path of a video
file on the server (Ether only reads it). Ether converts each clip in the
background to an MP4 that every app can play directly (H.264 and stereo AAC, at
most 1080p) and makes a thumbnail. Clips longer than 3 minutes are refused.
One file can be up to 500 MB, and converted pre-rolls share a 5 GB folder,
`prerolls` in the data folder.

At most one pre-roll plays before a title, and never when a viewer resumes
part-way through. Each pre-roll has rules, and all of them must match:

- **Movies and episodes**: which kinds it plays before.
- **First episode only**: no pre-roll when the next episode plays by itself.
  Its **Binge gap** also skips the pre-roll when the same viewer finished or
  stopped something less than that many minutes ago. With **First episode
  only** off, the pre-roll plays before every episode.
- **Genres**, **Excluded genres** and **Collections**: checked against the
  title (an episode uses its show).
- **Highest rating**: plays only before titles rated at or below it.
- **Dates**: a yearly window such as 10-01 to 10-31; 12-15 to 01-05 spans the
  new year.
- **Viewers**: everyone, only some viewers, or everyone except some.
- **At home or away** and **Devices** (TV, mobile, desktop, web).
- **How often**: every time, once a day, once every few hours, or once per
  title for each viewer.

When several pre-rolls match, the highest **Priority** wins (a tie is chosen at
random), or choose **Shuffle** to pick at random among all matches. With Plex
Cinema Trailers on, **Order** puts the pre-roll before or after the trailers.
The **Test** panel shows, for a viewer, a title and a device, which pre-roll
would play and why each other one would not. Each pre-roll lists its recent
plays; a play counts when the video actually starts.

To bring pre-rolls over from Plex Media Server, paste its
`CinemaTrailersPrerollID` value (Settings › Extras › Cinema Trailers pre-roll
video) into **Import from Plex**. Paths separated by commas share a priority,
so one of them plays at random, as in Plex. Paths separated by semicolons play
in order in Plex; Ether plays one pre-roll per title, so the first group gets
the highest priority.

Pre-rolls play in every Plex app, in Jellyfin Web and Jellyfin for Android TV,
and in the Emby apps. Infuse, Swiftfin, Silo, Stremio and DLNA players do not
ask the server for intros, so they start the title without a pre-roll. In a
cluster, a pre-roll plays only on the node that converted it.

## Subtitle providers

Enable **Download a subtitle automatically when playback starts** to have Ether
look for each missing preferred subtitle language once the video is playing.
Ether checks enabled subtitle providers for a match to the chosen release.
Manual subtitle choices and subtitles-off settings take precedence.
Outside Plex, a play still adds missing languages to the list after a manual
choice, without selecting them.

- Downloads run in the background. Some players may only show the new external
  tracks after reopening playback. Opening a title page does not trigger a download.
- **Search** in the Plex subtitle menu lists results from enabled providers.
  Choosing a result downloads it, adds it to the title for every viewer and
  selects it for you.
- OpenSubtitles downloads count toward its daily quota. Ether limits automatic
  downloads to one per viewer, release and language, and only for a release that
  is played. A fitting file that is already stored costs no download. When a
  service refuses a download, for example because its daily limit is used up,
  Ether tries again the next time you play that release, at least six hours
  later.
- Napisy24 and NapiProjekt supply Polish subtitles. Both are off by default
  and work without an account. Napisy24 searches by title and lists the
  available releases. NapiProjekt searches by file fingerprint. For a stream,
  Ether reads up to the first 10 MiB in the background when a viewer's subtitle
  rules ask for Polish, once per file.
- When a stream is converted, text subtitles are sent alongside the video
  rather than burned into it.
- Picture subtitles (PGS, VobSub) that an app can't show have to be burned into
  the video. Ether doesn't convert a film only because a viewer's subtitle
  rules chose such a track: it plays without it. A picture subtitle picked by
  hand is burned in, also when the title is played again.

## Release languages and anime numbering

A quality profile's **Languages** accept preferred ISO language codes, such as
`fr`, `es-419` or `pt-BR`. Ether reads audio languages from release names and
addon flags:

- **Regional variants:** `LATINO`, `ES-MX` and `es-419` are Latin American
  Spanish; `CASTELLANO` and `ES-ES` identify Spanish from Spain. `PT-BR`,
  `DUBLADO` and `BRAZILIAN` identify Brazilian Portuguese; `PT-PT` identifies
  Portuguese from Portugal. Plain `SPANISH` and `PORTUGUESE` leave the region
  unspecified. Regional preferences (`es-ES`, `es-419`, `pt-PT`, `pt-BR`) rank
  their own variant above other or unspecified variants. Bare `es` and `pt`
  accept all regions equally. Imported custom formats retain Starr's separate
  Latino/Brazilian language categories.
- **Subtitle tags:** `VOSTFR`, `VOSE`, `SUBFRENCH` and `LEGENDADO` mean the
  original audio with subtitles in that language. They never count as that
  language's audio, so a French dub still ranks above a VOSTFR release for a
  French preference. They add a small bonus when the subtitle language is
  preferred.
- `MULTi`, `Dual-Audio` and "Multi Audio" mean several audio tracks; `Multi-Subs`
  does not.

Anime releases often number episodes from the start of the series
(`[Group] Show - 1071 (1080p)`). Ether counts each episode's number from the
seasons in your catalogue and accepts either numbering. It also searches
indexers by that number for anime, meaning TMDB's "anime" keyword or
Japanese-language animation. When an earlier season's episode count is
unknown, only the season-and-episode numbering is used.

## Quality profiles for movies and shows

A quality profile ranks releases for whatever a rule gives it: movies, shows or
both. **Releases › Profiles** lists your profiles with the rules that use each
one, and **Add profile** creates another.

A rule under **Releases › Rules** can apply to movies, to episodes or to both,
and to the libraries you choose. To give shows their own quality, make a profile
for them and add a rule for **Episodes** that uses it.

A new install starts with 4K, 1080p and 720p profiles, and everyone gets 4K.
Upgrading from v0.3.20 or earlier: profiles there served either movies or shows.
Ether moves them once, when the server starts. A movie profile and a show profile
with the same name become one when they rank alike. When you made them different,
both are kept and the show one gets "(TV)" after its name. Your defaults and
rules move to **Releases › Rules**.

### Let Ether handle Radarr and Sonarr downloads

Open **Integrations › Radarr** or **Sonarr** and manage the connection. Existing
connections start in **Read only** and continue syncing the library. In
**Full integration**, **Ether handles downloads** lets the arr keep choosing
releases while Ether supplies stream links it can import. Turn the option off
if you prefer your own download client.

Ether tests which address the arr can reach and looks for the shared
completed folder automatically. If the arr cannot see the folder, the
connection shows where to enter its path.
The connection shows registration status, the last grab, and any error. After
the arr imports the streams, request managers such as Overseerr and Jellyseerr
see the titles as available. Watch them through Ether with your Plex client, or
open the imported links in a player that supports `.strm`.
[Connection and Docker settings](hosting.md#let-ether-handle-downloads)

## Import a quality profile

Coming from Radarr, Sonarr, or another guide? Open **Releases › Profiles** and
choose **Add profile**, then pick what to start from. For a guide, choose
**Movies (Radarr)** or **Episodes (Sonarr)**; a profile from either works for
both. Then choose the profile, such as *HD Bluray + WEB* or *[SQP] SQP-1 (2160p)*. Ether supports **TRaSH Guides**,
**Profilarr (Dictionarry)**, and pasted profile JSON. It shows what it will
add before saving:

- the qualities the profile allows, its resolution range, source order and
  minimum custom format score;
- every custom format the profile scores, with its score from the profile's
  TRaSH score set: **Added** formats join the profile's **Custom formats**,
  **Already saved** ones are reused unchanged, and any Ether can't evaluate
  (indexer flags, for example) are listed but left out;
- what doesn't carry over. Upgrade and cutoff settings don't apply, because
  Ether picks the best release each time something plays. Qualities with no
  streaming equivalent, such as Raw-HD or SDTV, are skipped. Radarr's
  "Original" language rule isn't a hard filter in Ether.

Rename the profile if you like, then choose **Add profile**; to
make it a default, choose it in the at-home or away row at the bottom of
**Releases › Rules**. Your other profiles keep ranking releases exactly as before: they score
the newly added formats 0, as Radarr and Sonarr do for formats a profile
doesn't list.

Ether reads the profiles from the guide and keeps them for an hour. If the
guide is unreachable or its request limit is used up, choose **Paste or upload a profile file**. Custom formats Ether can't fetch are
marked **Not found**; paste them under **Custom format definitions** and
import the profile again. The preview refuses a profile whose minimum format score is
higher than the formats it could import, because no release could ever satisfy
it.

### Keep imported profiles in sync

**Releases › Profiles › Keep imported profiles in sync** updates profiles
imported from TRaSH Guides or Profilarr. Turn it on with the switch in the
card's header, then choose how often to **Check for changes** (6 hours to 7
days). The card shows when the last sync ran. Until you import a profile, it
only says that it applies once you do. A sync re-fetches the
source profile and its default format groups and overwrites that profile's
quality definition and custom format scores exactly, so formats the guide adds
are added and formats it removes are removed. The shared custom format
definitions for that profile are updated too; definitions the sync owns and no
profile uses are removed, while formats you created by hand are left alone.
Profiles that are not imported, or that could not be fetched completely, are
not changed. **Sync now** runs the same update immediately, even while the
automatic sync is off, for owners who prefer to take guide changes when they
choose.

## How releases are ranked

Ether ranks releases the way Radarr and Sonarr do, then adds what only a
streaming server knows: the device, the viewer and the connection. The full
model is in [quality-ranking.md](quality-ranking.md).

1. A release that can't play here is skipped: a codec the device can't
   decode, outside the profile's resolution or size range, a **Never play**
   or **Only play** rule, below the **Minimum score**, or recently broken.
2. Releases in a language the viewer doesn't accept, and releases the
   connection can't carry, go after the others.
3. The rest rank by **Qualities**: a release higher in the list plays
   first, and qualities in one row rank the same.
4. Within a quality, the release with the higher **custom format** total
   plays first. Then come your source preference (Usenet or debrid),
   indexer priority, seeders or age, and size, as in Radarr. A release that
   played fine recently breaks a full tie.

Edit both on a profile, under **Qualities** and **Custom formats**. Ether's
own formats (release type, HDR, codecs, audio, the viewer's language, audio
transcode and the like) score like the formats you import; set any to 0 or
remove it. A **Prefer** rule is a format too, with its own score. A plugin's
ranking step adds the points it gives each release. Ether's own formats,
Prefer rules and plugins don't count toward the minimum score.

Profiles saved before this model are converted once when the server starts,
so they keep their picks. Where a saved order can't be kept exactly (for
example a Prefer rule that ranked above the audio language check), the server
log says what changed.

## Choose and fix releases

**Releases** explains and overrides which release plays for each title.

- **Finding a release** starts from the title: open it in **Libraries** and use its
  **Availability** tab to list every release the indexers return. For a show, pick
  the episode there. Each one
  shows its score, custom formats, size, age, indexer and Ether's verdict for
  the chosen quality profile, ranked exactly as playback ranks them, with the
  release that would play first marked. Choose **No profile limits** to see
  releases a profile would reject, or **Offline download** for the download
  profile. **Search again** forgets the cached results and any "unavailable"
  cool-off for the title. Each release's menu can pin it, block it with a
  reason, check its health now.

  **Releases › Pinned** lists the releases you pinned. An applicable owner pin selects
  the release for ordinary playback, even when a quality profile would rank it
  lower. Ether still checks that the source is usable and can serve the requested
  title or episode. Each pin has a mode, chosen when you save it and shown in the
  list:

  - **Strict** (the default): if the pinned release fails its health check or
    can't be used, Auto playback stops and the pin shows the reason.
  - **Prefer, with fallback**: Auto tries the pinned release first. If it can't
    be used, Ether plays the next best release as if there were no pin. The
    list shows the last reason the preferred release could not be used. A
    session that fell back stays on its fallback; once Ether's short memory of
    the failure expires, the next play tries the pinned release again. Version
    menus mark the pinned release only while it is the one Auto would play. Only
    a strict pin sends the "pin unhealthy" event, so flows that remove dead pins
    and pin alerts leave a preference in place.

  With **Check preferred pins** on (Sources › Indexers, Daily budgets; off by
  default), each preferred torrent pin also shows, under its last status, what
  a daily check found on your debrid accounts: **Ready** (a Real-Debrid account
  lists the torrent as downloaded; that does not show the pinned file inside a
  pack is selected), **Missing** (every enabled account's whole torrent list
  was read and the torrent is not on any of them, or its only entry there ended
  in an error), **Unknown** for anything else, or **Not checked yet** until a
  check has run, with when it was checked. Missing needs every enabled debrid
  account to be read in full, which only Real-Debrid accounts can be today, so
  with another provider enabled, or an enabled account that cannot be used, a
  pin shows Ready or Unknown. A list that changes or does not add up while it
  is read counts as not read for that day. Usenet and strict pins are not
  checked. The check starts on the cluster leader at most once a day, and a
  check that is stopped or cannot be saved still counts for that day. It runs
  only when no node has admitted playback, including live TV. During the read,
  it checks again about every two seconds and cancels the request in progress
  if it sees playback, a settings change, or a leader change. A stopped check
  saves nothing. Playback that starts and ends between checks can go unseen,
  and disc menus between clips do not hold a playback admission.
  It reads only each account's torrent list, a page of 5,000 at a time through
  the account's usual request pacing, so a rate limit pauses that account as
  any other request would. It never adds or removes a torrent, never blocks a release, and
  leaves the pin and its last status as they are; Auto still tries a Missing
  pin first.

  Choose **Play Version** to play a different release once, or remove the pin to
  restore automatic selection. An applicable owner pin takes precedence over
  the viewer's remembered version choice. Offline downloads use their own profile.
  The [owner release pins API](protocols/owner-release-pins.md) documents the
  pin modes for console integrations.
- **Blocklist** lists releases Ether will not pick: ones that failed health
  checks or broke during playback, and ones you blocked. Filter by title or
  source; unblocking a release has it checked again the next time it is a
  candidate. Automatic entries expire 90 days after they last failed (a
  release still broken then fails one more check); releases you blocked stay
  blocked until you unblock them.
- **History** records each release decision: the winner, failovers, pin use
  and, for every candidate, why it won or lost. It keeps the newest 5,000
  decisions for up to 60 days.

Pins, blocks and **Search again** take effect on the next play, including for
titles a detail page has already prepared.

## Bring your library and history

Open **Viewers › viewer › Import & export** to bring in one viewer's history,
ratings and watchlist from a Plex server, a CSV file, or a Trakt or Letterboxd
export. Review the preview and the titles without a match before importing.

To download a snapshot, sign in as the owner and open **Maintenance › Backups** after setup is complete. Enter a backup password of at least 12
characters, then choose **Download**. The downloaded `.etherbackup` file is
encrypted. Ether does not keep this password; save it somewhere safe because
it is needed to restore the file.

To restore, choose **Restore** next to a snapshot, or **Choose backup file**
and enter the password a download was made with. Ether checks the backup,
shows what will change and who is watching, then restores it and restarts by
itself; the page follows along until your server is back. Your current data
is kept, so the report on the Backups page offers **Undo restore**. An older,
unencrypted `.tar.gz` backup requires an owner sign-in and explicit
confirmation. See [installation and restoration](install.md#backups) for
clusters and how restarts work.

Keep server-side snapshots and shared backup folders private: scheduled and
internal snapshots remain unencrypted on disk and include the credentials and
key needed to restore your server. Password protection applies to downloaded
`.etherbackup` files, not existing snapshots or older downloads.

## Volume when a source changes

For native Plex playback using segmented Matroska, Ether can match the level
of a replacement release to the one already playing. It compares a short,
corresponding audio passage only when there is enough published media ahead.
The passage must match both in waveform and in its loud/quiet pattern. Silence,
different languages or channel layouts, changing mixes, and unavailable samples
leave the audio unchanged. Analysis is optional and bounded; it never rejects a
playable replacement or runs on an unbuffered rescue.

A difference below 1.5 dB keeps audio copying. Larger differences use a fixed
adjustment, capped at 6 dB quieter or 3 dB louder, with peak limiting for boosts.
Only the audio is encoded for this adjustment; copied video stays copied. The
level does not continuously rise and fall with dialogue. Corrections are cached
for the session and do not stack across repeated replacements.

Viewer loudness normalization, night mode and dialogue processing take
precedence. This matching does not change direct play, Live TV, adaptive ladders,
or RTX enhancement sessions. It preserves passthrough for lossless audio, copied
E-AC-3 (which may carry Atmos), and HE-AAC rather than converting those formats
solely to change their volume. AAC-LC and AC-3 copy, and compatible audio that is
already being encoded, can be matched. It is a best-effort reduction in volume
jumps, not a guarantee that differently mastered releases sound identical.

## Live TV

Open **Live TV** and choose **Add** to create a virtual channel or import an M3U,
Xtream or guide source. IPTV logins are also listed under **Sources › IPTV**.
Supply a matching XMLTV guide for programme schedules. Search the channel list
or filter to favourites; select a channel to change its settings.
Ether includes no channel sources by default.

A channel can have several stream sources in priority order. Enable the inputs
you want and put the preferred one first. If it fails during tuning, Ether tries
a backup within the same startup budget. Failed inputs cool down briefly before
being retried. The channel keeps its number, favourites, sharing and programme
guide when its input changes. During playback, Ether can reconnect to the current
source or switch to an available backup while keeping the viewer's stream open.
Recovery that outlasts the available buffer can show a reconnecting screen.

**Catch-up** can use any enabled stream that has the programme. The channel
offers the longest catch-up window among its enabled streams. Ether starts with
the first stream that covers the requested time and tries the next one if it
can't open the first. The Streams list shows how many days each stream keeps.

**Stream stability** controls how much incoming media Ether keeps in reserve.
Choose a server default in the Live TV settings, or override it in a channel's settings:

- **Fastest** keeps the least delay from the live broadcast.
- **Balanced**, the default, aims to keep about 12 seconds in reserve.
- **Rock solid** aims for about 30 seconds and smooths channels when server
  capacity allows, using more processing power.

These are reserve targets, not guaranteed buffers. Ether uses the provider's
existing HLS backlog or media delivered faster than real time; it does not slow
playback or delay tuning to build a reserve. A source that supplies no backlog
may therefore have little protection against an interruption. The reserve is
shared by viewers of the same channel. Preset changes apply when the channel
next starts.

Where capacity permits, Ether decodes and re-encodes IPTV to smooth source
damage and format changes. Sources above 1080p and HDR sources stay on a direct
path to preserve their picture format. Source history survives restarts and
helps allocate limited processing capacity to unreliable sources without
pre-empting a running viewer.

Who can watch a channel is set on the channel's **Viewers** tab. A viewer
allowed on all channels also gets channels you add later. Switching them off for
one channel keeps them on the current other channels only, so new channels stay
hidden until you allow them. Turn on **Private** on that tab to keep the channel
from everyone you have not given it to, including people you add later;
switching a viewer on there gives it to them. A viewer's page only has
**Disable Live TV for this viewer**.

Programme guides can come from separate XMLTV sources, including compressed
`.xml.gz` feeds. Map each channel to its matching guide. URL sources refresh
automatically and retain existing listings if a refresh fails; uploaded files
remain snapshots. When channels have no guide, **Live TV › Guide** says how many on
its first line. Select that line to open **Channel mapping** and fix them.

For URL sources, **Maximum refresh interval (hours)** sets the normal refresh
schedule. Ether can refresh sooner when guide coverage is running out. Enable
**Refresh after inactivity** to refresh in the background when an authenticated
app returns after five idle minutes and no Live TV session is active. Its chosen
cooldown limits how often that source refreshes; failures retain the last good
snapshot and back off. Activity refresh is off by default. Manual sources and
uploaded files do not refresh because an app connects.

An IPTV app's playlist or guide refresh reads Ether's stored snapshot. It can
wake the background refresh above, but does not wait for the provider; a later
app refresh picks up the imported changes. This keeps app startup independent
of provider latency and availability.

Channel group exclusions apply to all apps. Every channel appears in every app
(Plex, Jellyfin, Emby, Silo, Xtream IPTV apps, and M3U & XMLTV) until you turn
an app off under **Show in apps** on the channel's **Stream** tab (**Details**
for On Air channels). To change many channels at once, select them and choose
**Show in apps…**; apps you leave unchanged keep each channel's own setting.
Disabling a channel still removes it everywhere, and viewer access restrictions
apply in every app. M3U and Xtream exports retain the imported channel groups.

### Channels from your own library

A channel you make from your own library or collections uses the real length of
each film or episode, so the next programme follows without a long gap. Channels
with blocks or fixed times keep the listed lengths. Commercials you have added
play between the programmes.

When a film on the channel stops, its last picture stays for ten seconds, and
then the screen says **Reconnecting…** until it goes on.

**How good the picture is.** There is nothing to set. When Ether is installed or
updated, it measures once, in the background, how fast the server can make
channel video, and keeps the result. It measures again when the server gets more
processor cores. A channel picks its picture when it starts.

| Your server | What the channel is sent in |
| --- | --- |
| No graphics hardware | 720p, or 1080p when the processor is fast enough and there is still room to convert films |
| Graphics hardware that can encode video | 1080p |
| A server that also passes the 4K check | 4K for viewers whose app can play it, 1080p for everyone else |

For 4K, the first person to tune in needs an app that plays it, at least four
videos must be allowed to convert at once, and there must be enough free memory:
about 16 GB in the server, or a container with at least 10 GB. If the server is
busy, or 4K fails while the channel is on, the channel goes on at 1080p. The next
channel starts in 4K again.

**Playback › Streams & transcoding › Simultaneous transcodes** limits how many
videos are converted at once. **Automatic** sets no limit for a graphics card, and
one for a processor by the number of its cores. When a card has no room for one more
video, the processor converts that one.

If Ether keeps its files on a slow hard disk and channels sometimes fail to
start, put the **Temporary folder** in the same settings on a faster disk.

IPTV channels keep the provider's picture. See **Stream stability** above.

### Your groups and matching rules

In **Live TV › Channels**, choose **Import provider groups…** from **+ New**
under **Your groups**, choose a playlist,
and select the provider groups you want in the Plex guide. Use **Select all**
to select all matching groups. Ether adds one tab per group in provider order,
after your existing groups, and skips groups you already linked. New channels
in a linked provider group join its tab automatically. Groups excluded from
the playlist import have no channels to show in Plex.

Check **Also add groups this playlist adds later** to mirror newly discovered
groups on future refreshes for that playlist. The source shows when auto-add
is on. **+ New** shows a count when there are new groups to review. The import
drawer lists them first for each playlist. Use **Don't add these** to clear
that playlist's pending count in your browser. Ether allows 200 owner groups in total. If a batch will exceed
that limit, it stays pending until you can choose a smaller batch or free up
space. Choose **Manage groups…** from **+ New** to select multiple groups and delete, hide, show,
or move them together. Choose a specific app to change where their channels
are published. All apps changes the visibility of the group itself.

Under **Your groups** on **Live TV › Channels**, create or edit a group to
collect channels from provider groups, hand-picked channels, or **Channels that
match** rules. Each rule checks a channel's **Name**, **Provider group**,
**Guide ID**, **Number**, or **Source** with **contains** (the default), **is**,
**starts with**, **matches pattern**, **doesn't contain**, or **doesn't match
pattern**. Choose **Any rule** or **All rules** for positive matches; negative
rules (**doesn't contain** and **doesn't match pattern**) always exclude
matching channels from the group, including ones brought in by a provider group
or picked by hand.

**matches pattern** and **doesn't match pattern** use Go RE2 regular
expressions, case-insensitive by default and anchored only where you write `^`
or `$`. For example, to map specific network feeds into a **US Sports** group
the way Tuliprox filter-and-mapping rules do, add a rule on **Guide ID** (or
**Name**) with **matches pattern** set to:

`(?i)^(cbs\.wcbs|espn\.us|fs1\.us)$`

The drawer previews the matching channel count and sample channels live as you
type and flags invalid patterns before you save. Matched channels inherit the
group's **Show in apps** and unrated content-rating settings automatically,
including channels a provider adds on a later refresh.

### Clean up channel names

In **Live TV › Channels**, select one or more groups under **Providers** or
**Your groups**. **All groups** selects the groups you have now. New channels
in those groups follow the rule. New groups wait for you to select them.

Choose **Clean up** to preview changes. **UK| Willow 1 HD** can become
**Willow 1**. If two channels in the same provider group would have the
same name, both keep their full names. Your own names and channel numbers
stay as you set them. Playlist headings stay editable in the console and
disappear from viewer apps.

Uncheck a channel to keep its provider name in every group. Choose
**Original** to check it again. **Apply** uses the latest channel list.
You can still search for the provider name.

**Restore** on a channel keeps its original name. **Restore** on a group
removes that group from cleanup. Other groups and your individual choices
stay in effect. **All groups › Restore** clears both.

### Event schedule

In **Live TV › Channels**, select groups under **Providers** or **Your groups**.
Choose **Event schedule**, check the names and start times, then choose **Apply**.
**All groups** includes the groups you have now. New channels in those groups
follow the schedule. The channels keep their numbers and stay in their groups.

A slot such as **PPV 01: Otters @ Comets 13:00–15:00 UTC** appears as
**Otters at Comets** from noon until 16:00 UTC. Apps see the change when they
refresh. Ether reads UTC, GMT, offsets like -05:00, and ET, CT, MT, PT, UK,
BST, WET, CET and EET with their summer forms, written in capitals. Dates can
be written 29 Dec, Dec 29, or 12/29 with an American zone. Where both numbers
in 02/01 could be the month, Ether takes the weekday's word for it, or else the
date nearer to today. A title with another
zone, or a day Ether can't be sure of, stays on the list. Ether uses the channel
time zone or UTC when the title has no zone.
Check the preview carefully for times without a date. Ether uses the nearest
start to the time it first saw the title. An end time can be an estimate.

Empty slots stay editable in the console. Titles without a clear start time
stay on the list. While a schedule is on, a channel name fills empty guide
space. These labels cannot be recorded. Real programmes keep their listings.

The preview has two times for all event channels. **Show before the start** is
1 hour unless you change it (up to 24). **Keep after the end** is 1 hour (up to
12) and applies to the guide and to M3U and Xtream lists. Those lists for other
apps always show the next 24 hours. Anyone already watching stays on.

When two providers list the same game with the same start, the guide shows the
first channel once and the other one backs it up. The list says **Backup for**
with the first channel's number. A viewer only gets a backup they are allowed
to watch as a channel of its own.

Select the groups and choose **Turn off schedule** to preview and apply the
change. Other selected groups and **Clean up** keep working.

### Channel logos from your own network

Ether loads a channel logo from the internet or from the channel's own source.
If your logos are on another device in your network, such as a NAS or a Forgejo
server, enter its address and port in the Live TV settings, in
**Local addresses for channel logos**, for example `192.168.1.70:3000`. Only channel
logos may load from there, and only from the addresses you enter.

### Channel logos on Apple TV

Plex for Apple TV shows guide channel logos only when Plex's online image
service can download them; the app never loads them from your server
directly. Ether therefore gives Apple TV:

- the channel's own logo address when it is a public web address (an M3U
  `tvg-logo` or XMLTV icon on the internet), so these logos appear on any
  server;
- otherwise a logo link from your server that carries no sign-in token, on
  your server's public address when remote access is on.

On a server without remote access, Apple TV cannot show logos for virtual
channels, uploaded logos or logos stored on your local network. To show
them, turn on remote access or give the channel a logo from a public web
address. Other Plex apps load logos from your server and are not affected.

## Cluster

**Cluster** shows how this server stores its data. A standalone
server uses its own SQLite database; choose **Create cluster** to test a
PostgreSQL connection, review the migration and let Ether back up, migrate and
restart automatically. Choose **Join cluster** to add this machine with a
one-time token from another node (see [Running a cluster](install.md#running-a-cluster)).

On a cluster node the page lists every node with its version, whether it leads
the cluster, whether it is online (or when it was last seen), its active
streams, hardware transcoding, node weight and public IP. A banner warns about
conditions to fix, such as nodes reaching the internet from different public
addresses, or this node losing touch with the database. The page also shows
the shared settings version and the credential key fingerprint, which match on
every node, and refreshes every 10 seconds.

To add a node, choose **Create join token**. The drawer shows the token
once. On the new machine, open **Cluster**, choose **Join cluster**, paste it and follow
the wizard. Fresh installs also offer **Join a cluster instead** during setup.
No terminal commands are required. Keep the token secret and revoke unused
tokens you no longer need. Expiration, use and revocation only prevent Ether
enrollment; the embedded database password and credential key remain
sensitive. If a token leaks, rotate the database password on every node and
any stored provider or Plex credentials the recipient could have read.
Revocation alone does not contain a leak.

Under **Cluster › Nodes**, a node's menu can pause new streams while the ones
already playing continue, and **Open node console** opens that node's own
settings. A pause ends after a restart. Pausing the only available node prevents
new playback until you resume it. **Maintenance › Updates** handles cluster
software updates. The first upgrade onto multi-app support requires stopping and fencing all old
writers, upgrading all nodes, then serving traffic. Follow the
[mandatory upgrade runbook](acceptance/upgrade.md).

Elsewhere, **Maintenance › Backups** shows which node holds each backup and offers
a shared backup folder, the Usenet and Debrid pages show this node's share of
each account's connections, and **General** holds this node's own settings.

## Monitor and troubleshoot

**Activity** shows what is playing and what was played, **Notifications** sets up
alerts, and **Problems** lists what went wrong with a suggested fix. The **Logs**
tab under **Problems** shows newest entries first. If playback fails, check provider and indexer connectivity,
quality limits and the client's supported formats.

To report an issue, use **Problems › Logs › Download logs**. It saves this server's log
files (oldest first) as one text file with its version and platform. Ether
removes tokens, passwords, API keys, URL credentials, `Authorization` and cookie
headers from every log line as it is written, and again in the download.
Settings, the credential key and the database are never included. Crash reports
sent by Jellyfin apps are separate `clientlog-*.log` files in the `logs` folder
of Ether's data directory. Skim the file before sharing it: the scrubbing
recognises credentials by name and position, not every possible secret.

## Owner sign-in and playback access

After setup, sign in with the owner account configured during setup, including
when you open the owner UI on localhost: the Plex owner account for Plex setup,
or the local Ether owner account for setup without Plex. Jellyfin, Emby and
Silo viewers use Ether viewer accounts through their frontend’s sign-in or
device-approval flow.

Plex viewers access shared libraries through their own Plex accounts. Refreshing
Plex sharing removes revoked viewers' access. Stream links stop working when
the viewer is inactive or the session ends.

## Plex account watch sync

Ether can keep a viewer's watched marks and ratings in step with that
viewer's own Plex account, the same state Plex Web shows on Discover. It uses
the same requests Plex Web makes for **Mark as watched** and ratings, with the
viewer's own Plex sign-in. The owner's account is never used for a viewer.

1. Open **Viewers › viewer › Sign-in & devices › Connected accounts** and find
   **Plex account sync**.
   The viewer needs a Plex account (Plex viewers have one).
2. Choose **Connect**, then **Open Plex approval**. Sign in to Plex **as the
   viewer** and approve, then choose **Check connection**. Ether refuses an
   approval from any other Plex account.
3. Pick **Sync**: **Ether → Plex**, **Plex → Ether** or **Both**, and for
   reading from Plex how often to check (5, 10, 30 or 60 minutes).

What syncs:

- Movies and episodes, watched and unwatched, and ratings. Ether's ratings map
  to Plex's stars (half stars included); clearing a rating clears it in Plex.
  Resume positions for movies and episodes sync in the direction you choose.
- **Ether → Plex:** each change is sent within seconds. Turning sending on
  starts from that moment; **Send watched titles to Plex** queues the viewer's
  existing watched and rated titles once.
- **Plex → Ether:** each check reads part of the library in the background
  and carries on from where the last check stopped, so a very large library is
  read over several checks. Shows are read episode by episode only when Plex's
  watched count for the show changed. **Check Plex now** runs a check
  immediately.
- The newest change wins. A change that came from Plex is never sent back, and
  Ether's own changes are not read back as Plex changes.
- Only titles Ether has matched to a verified Plex identity sync; nothing is
  matched by name.

If Plex no longer accepts the connection (for example the viewer signed out of
all devices or changed their password), the section shows **Reconnect
required** and sync stops until the viewer approves again with **Reconnect**;
the chosen direction is kept. If Plex asks Ether to slow down or cannot be
reached, sync pauses and resumes on its own. **Disconnect** removes the stored
sign-in and stops everything at once.

Watch state is unaffected inside Ether: watched marks, ratings and resume
positions still sync between every app a viewer uses with Ether.

## Sync watched state with your Plex Media Server

If you run Ether alongside your own Plex Media Server, Ether can keep watched
marks in step between them: watch something on either and it shows as watched
on the other. This talks to your server directly, with your server's own
token. It is separate from the Plex account sync above and does not use it.

1. Open **Integrations › Media servers** and choose **Add server**. Enter a name, the server's address with its port (for example
   `http://192.168.1.10:32400`) and the **server owner's Plex token**. To find
   the token, open any title's **⋯** menu in Plex Web, choose **Get Info**,
   then **View XML**; it is the `X-Plex-Token` at the end of the address. Ether
   checks the address and that the token belongs to the server's owner, stores
   the token encrypted and never shows it again.
2. The server's people are listed. For each person you want synced, choose
   **Match to a viewer**, pick their Ether viewer, a **Sync direction**
   (**Ether → Plex**, **Plex → Ether** or **Both**) and how often to check.
   People you don't match are never synced, and nothing is matched by name.
3. To send to Plex for anyone other than the server owner, paste that person's
   own Plex token for the server too: Plex marks titles watched for whoever's
   token is used. Reading what they watched works with the owner's token.

What syncs:

- **Plex → Ether:** each new view in the server's watch history marks that
  title watched in Ether, unless the viewer changed it in Ether more recently.
- **Ether → Plex:** watching or marking a title watched in Ether marks it
  watched on the server; marking it unwatched in Ether marks it unwatched on
  the server, unless the server saw a newer view. Resume points for titles in
  progress in Ether are sent too.
- Turning a direction on starts from that moment; past history is not copied.
  To bring older history across once, use **Bring in full history from this server**.
- Ratings are not synced, and unwatching a title on the Plex side is not
  picked up, because Plex's watch history only records views.

With two or more servers, a title watched on one reaches Ether and every other
server once. A change never bounces back to the server it came from, and
Ether ignores its own marks when they appear in a server's history.

Titles are matched only by their TMDB, IMDb or TVDB identity (and for
episodes, the show's identity plus season and episode number). Titles that
don't match are listed under **unmatched titles** for that person with the
reason, and are checked again later. Sending to the server also needs the
title's Plex identity, which Ether looks up through its Plex app connection.

Sync runs in the background on one node of a cluster, reads only what changed
since the last check, and backs off if the server is busy or unreachable. If a
server asks Ether to slow down, every person on that server waits as asked.
Each person's row shows when Ether last read from and sent to the server, the
next check, and any problem in plain words; **Sync now** runs a check
immediately.

## Source interruptions

Usenet providers are tried in priority order. When every connection of a
higher-priority provider is busy, a viewer's request goes to the next provider
that has a free connection instead of waiting. Background work does this only
when that provider is otherwise idle. Backfill (block) accounts are used only
for articles the other providers lack, so a busy primary never spends block
data. **Sources › Statistics** shows how many requests each provider took over from
a busy one this month.

If you pay for several comparable unlimited accounts, set **Server load** on
the Usenet providers page to **Balanced**. Every account that is not a backfill
account then takes requests, the least busy first, so they share the work
instead of the first one carrying it. List order no longer decides which
account goes first, and because the accounts share one tier, the take-over
count above stays near zero. For each file, Ether asks an account that keeps
missing that file's articles after the others, but still asks it when they miss
too. Backfill accounts behave the same in both modes. **In order** suits a
second account you want to use only for overflow.

Several plans resell one provider's servers, so two accounts can hold exactly
the same articles (Newshosting, Easynews and UsenetServer all sit on the
Omicron backbone, for example). Under **More options** for each account, type
the same **Backbone** name for every account that shares an article store.
When one of them answers that an article is missing, Ether counts the others on
that backbone as having answered the same and goes straight to an account on a
different store, for downloads and health checks alike. A damaged copy on one
server is not shared: the others are still asked. Leave the field empty for an
account with its own store, and don't group accounts whose retention differs
(for example a reseller that keeps fewer days than the backbone): one
account's "missing" then stands for all of them, so health checks could report
an article missing that a longer-retention account still has. Changing the
name takes effect at once without dropping connections.

If a server refuses connections because the account is at its limit, Ether
learns that limit by itself. The provider list then shows, for example,
"using 47 of 50 connections (server limit learned)". When the server states its
limit, Ether stays just below it. Otherwise Ether adds connections back one at a
time while requests succeed. A refusal right after Ether closed a connection is
not treated as a limit: the server is still releasing the old connection. There
is nothing to configure.

When a debrid service asks Ether to slow down and there is no other copy, the
film waits for up to about 25 seconds and then goes on. If the service refuses
for longer, the film stops.

Ether tries other providers before changing a release. Copy-only HLS or DASH
can restart on another release at the current media time. Direct-play MKV and MP4
have stricter replacement limits because the player retains the original file's
headers. Provider outages and timeouts are retriable and do not permanently mark
a release bad. Different cuts of a title can still skip or repeat a short section
when Ether maps the playback timestamp.

### Usenet release health

Open **Sources › Usenet › Release health**. Leave the URLs empty and
the three switches off to use Ether's local release checks alone. These options
apply to Usenet playback, including alternate releases.

**Release blocklist URLs** accepts up to eight trusted HTTP(S) URLs, one per
line. Ether refreshes at startup, when URLs change, and every five minutes in
the background. Each fetch has a five-second deadline and an 8 MiB limit on
the response and on decoded NDJSON. Plain NDJSON and gzip artifacts are
supported, including hub exports with `?format=native&gz=true`. ETag and Last-Modified validators avoid reprocessing unchanged
lists. Failed refreshes retain the last usable list in memory. Removing a URL
stops applying that subscription immediately.

- **AIOStreams native NDJSON** starts with
  `{"blocklist":1,"updated":<unix seconds>}`. Each subsequent line has a
  release key in `k`, a verdict in `v`, an observation count in `n`, a timestamp
  in `at`, and an optional list of provider scopes in `bk`. Ether uses the
  Usenet keys `wd1` and `nh1` and recognizes `dead`, `defective`, `fake`,
  and `mislabeled`. An `nd1` key is also accepted from a health service that
  exports it. [AIOStreams interchange codec](https://github.com/Viren070/AIOStreams/blob/eead34bcd01d91bdb48fd6ef52e352f5096f3520/packages/core/src/release-blocklist/io.ts)
- **Warden NDJSON** starts with `{"warden":1,"updated":<unix seconds>}`. Its
  rows contain `fp` (a `wd1` key), `bk` (provider scopes), `deadAt` (Unix
  seconds) and `n` (count). These rows all mean `dead`. [Warden export implementation](https://github.com/qooode/nzbdavex/blob/ecae3f1/backend/Services/WardenStore.cs)

A `dead` row without scopes applies to every provider. A scoped row applies
only if it covers all enabled providers, including backfill. A scope can be a
host name, domain suffix, or backbone name. If you leave Backbone blank,
Ether can match a backbone scope using a recognised provider domain. Other
verdicts describe the release itself. Search digests are matched before grabbing the
NZB. The content digest is matched as soon as the NZB is available.

Set **Release health hub URL** to the base address of a trusted service. The
two hub switches are independent. They start off unless your operator sets
different defaults. Your saved choices take precedence. Both switches send
one-way digests and enabled Usenet provider hostnames. Reports also send the
outcome and time.
The hub receives no titles, credentials, indexer URLs, NZBs or message IDs.
These stable digests can link attempts for the same release across instances.

- **Look up releases before playback** sends a JSON POST to
  `/api/v1/health/lookup` with `keys` and `hosts`. Ether looks up search keys
  with the UTC post day and the days on either side, then checks the content
  digest once the NZB is available. The hub returns a `results` map keyed by
  digest. Each entry has a `status` of `ok`, `dead` or `unplayable` and may
  have a null timestamp. Ether skips `unplayable` releases and uses `dead`
  only when the response has `complete: true`. Each stage shares a 200 ms
  window across candidates and continues on timeout, bad response or overload.
- **Report confirmed outcomes to the hub** queues a JSON POST to
  `/api/v1/health/observations`. An observation includes `keys` and `at`
  (Unix seconds). `ok` and `missing` require provider host evidence.
  `missing` requires definitive absence across the configured hosts and a
  post at least 48 hours old. `defect` covers a release confirmed encrypted
  or without a playable file and can include a short reason. An observation
  without an outcome links keys for the same release. Authentication failures,
  quota or connection limits, timeouts and busy servers are excluded.
  Reports run in a bounded background queue with a two-second POST deadline.

`wd1` uses the first 16 bytes of SHA-256 over the decimal size, trimmed
lowercase poster, and Unix day number joined with `|`. It prefers a positive
enclosure length over the indexer's size attribute. The size must be a
positive integer no larger than 2^53 − 1. An unknown date uses day zero.
At least a poster or date is required. `nh1` uses SHA-1 over the decoded
segment message IDs. Each ID is trimmed, has one surrounding angle bracket
on each side removed if present, and retains its case. Ether de-duplicates
IDs across the complete NZB, sorts them by code point, and hashes them with
one LF after each. `nd1` uses the first 16 bytes of SHA-256 over the canonical
release name, a `|`, and the UTC date as `YYYY-MM-DD`. Ether lowercases the
name, replaces filename-forbidden characters with spaces, collapses runs of
whitespace and dots to single dots, strips edge dots, then removes one trailing
`.nzb` and strips edge dots again. Reports use only the exact UTC post day.

**Publish release play outcomes to Flows** enables the
`playback.release.outcome` trigger independently of the hub. Its payload
contains `keys`, the provider `host`, the `outcome` and `msgids`. A successful
source open uses a provider verified at open or by a recent playback check
of that NZB. Conclusive failed playback checks can also emit an outcome.
The complete message ID list hashes to the payload's `nh1`. A Flow can store
these IDs or forward them. To forward the payload to your own endpoint, add
an **HTTP webhook** action and use `{{ payload | json }}` as its body. The
action accepts up to 16 MiB for this event type.

Operator feed URLs appear read-only. You can add feeds if your operator
allows it. An operator-supplied hub URL is read-only and uses the same lookup
and reporting switches. See [Hosting](hosting.md#usenet-release-health) for
the deployment settings.


### Usenet streaming speed

Ether streams a Usenet release by downloading its articles (pieces of about
700 KB) while you watch. Each article being downloaded holds one connection to
a provider and usually arrives at 1–3 MB/s, so a stream's speed is roughly the
number of articles it downloads at once times that. **Sources › Usenet ›
Streaming speed** sets those numbers for this computer: pick a profile, or open
**More options** to set each number yourself (the profile then shows as
**Custom**). Changes apply at once, without a restart, and each setting at 0
keeps the built-in default.

| Setting | Config key | Default | What it does |
|---|---|---|---|
| Read-ahead per stream | `readAheadParallel` | 8 (1–64) | Articles fetched at once just ahead of each viewer. Ether raises it by itself, up to 64, when a high-bitrate title needs more, and shares the connections fairly between streams. |
| Articles per read | `readParallel` | 16 (1–64) | Articles one read waits on: the start of a title, a seek into a part that is not downloaded yet, and probing a release. |
| Buffer fill per stream | `prefetchParallel` | 4 (1–32) | Articles fetched at once to fill the buffer set by **Cache › Read ahead while playing** and to warm the next episode. Filling the buffer uses at most half of the stream's current read-ahead (normally *Read-ahead per stream*), so raise both together. |
| Background share | `prefetchSharePercent` | 25 (5–90) | The share of each provider's connections that buffer filling and other background downloads may hold at once. Viewers' reads always go first. |

**Standard (the defaults) is recommended for most homes**: lines up to about
300 Mbit/s and 20–50 connections in total. The **Fast connection** profile
(32 read-ahead, 32 per read, 16 buffer fill, 50 % background share) suits a
gigabit line with 100 or more connections across your accounts that no other
downloader uses.

With the defaults the buffer fills in batches of up to 64 MB, each finished
before the next starts. Once *Read-ahead per stream* or *Buffer fill per
stream* is raised it fills continuously instead: a slow article holds up only
its own few megabytes while the other fetches carry on. Either way, after a
seek the buffer fill drops the fetches ahead of the old position as soon as
playback carries on at the new one.

When to change them:

- **Raise** them when a stream starts or seeks slowly, or the buffer fills
  slowly, while your line is mostly idle (compare with a downloader such as
  SABnzbd on the same accounts). A 1 Gbit/s line carries about 110 MB/s,
  which takes roughly 40–100 articles at once across all streams.
- **Lower** them when the accounts have few connections, when a provider
  reports too many connections, or when other devices or a downloader need the
  bandwidth. As a rule, *Read-ahead per stream* times the number of people
  watching at once should stay below the total connections of your accounts.
  When several people watch at once and the line is full, buffer filling
  shares the bandwidth with a seek, so the first seconds after a seek can take
  longer than with Standard.
- **Background share** can go up to 50–90 % when Ether is the only app using
  the accounts, and should stay at 25 % or lower when a downloader shares them.

In a cluster these settings are per computer, so a node on a slower line can
keep lower values; each node still only uses its share of every account's
connections.

## Cache management

**Cache** controls media retention, opening and resume warming, and an
optional managed shelf of preloaded movies and TV episodes. Playback segments and verified files downloaded by plugin libraries, including disc images, share the configured media volume and its budget. Plugin save data lives outside the evictable media cache.

- **Cache › Libraries** shows the space each library uses. A title in two libraries counts once in the total. Open **Limits** to change how much a plugin library can keep and for how long. Libraries that only contain local files or recordings use no cache space and are omitted.
- **Cache › Releases** lists saved NZBs and torrent records, grouped by title. Search for a title to see each release’s source, size, health, and last use. You can also import releases from an existing setup.
- **Cache › Explorer** shows the media currently on disk. Check a file’s library and size or clear it. Files being read or written stay protected.

Selecting a preset
only updates the draft until you review and save.

- **Presets:** **Pass-through** stores no persistent media segments on disk.
  **Feather / Everyday** (256 MiB / 32 GiB) keep small opening windows and
  short retention. **Encore / Deep shelf** (250 / 750 GiB) retain fetched
  segments and favour repeat watches without downloading whole titles ahead of
  time. **Cinema node / Edge library** (2 / 20 TiB) dedicate space inside the
  cache budget to proactive full-title preloading.
- **Retention & warming:** Demand mode evicts the oldest unprotected segments;
  adaptive mode gives repeat watches extra retention credit. Detail-page opening
  windows, resume windows and next-episode warming are independently
  configurable and always yield priority to active streams. For the opening
  window, **Automatic** fetches about 25 seconds of each title; a fixed size is
  used as you set it, which can be less than that for a large film.
- **Free-space floor:** Whatever the budget, the cache keeps at least 10 GiB or
  5% of its volume free (whichever is smaller), evicting the oldest unprotected
  segments when other files fill the disk. Segments of active streams and
  pinned titles are never evicted for it.
- **Managed preloading:** Opt-in movie and TV preloading ranks candidates using
  a configurable blend of household watch history and catalogue popularity, with
  a rolling episode window around each active viewer's progress. Preloading
  pauses while anyone is streaming unless explicitly allowed, respects a
  bandwidth cap and free-space reserve, and never writes watch history.
- **Explaining the cache:** **Cache › Explorer** shows a **Reason**
  column and the stored file name under each title; search also matches file
  names. Filters cover **Watching now**, **Paused**, **Unfinished**, **Shelf**,
  **Prefetched**, **Checked**, **Kept by you**, **Unexplained**, and
  **Reclaimable**. Expand a row for **Fetched because**, **Kept because**,
  bytes, play history, and source. Pin badges use the same human labels.
- **Overview and shelf states:** Overview splits protected bytes by cause and
  names the title and cause currently warming. **Preloading** lists the **Shelf
  manifest** with **Cached**, **Queued**, or **Failed** per title, and
  **Preload selection** explains each choice without untranslated server prose.
  Releases cached before this version show **Unexplained** until a new cause is
  recorded; nothing is guessed.
- **Shared NAS storage:** Under **Edit policy → Where your cache lives → Shared
  NAS**, point a standalone server or every participating PostgreSQL cluster
  node at the same dedicated folder on an OS-mounted NFS or SMB share. Keep
  Ether's SQLite database and transcode temp directory on local storage, never
  on the NAS share.

## Browse a library

Open **Libraries** and choose a library. Its **Browse** tab shows the titles in
it. Switch between posters and a list, search by title, filter by genre or
decade, and sort by popularity, release date, rating, date added, or title.
Results load in pages across the full library. Select a title to inspect its
artwork, overview, ratings, cast, directors, and catalog identity.

**Find on TMDB** looks up released titles outside the library.
**Integrations › TMDB** holds the TMDB key (read-only when the
`ETHER_TMDB_API_KEY` environment variable sets it) and its test, language,
region, refresh interval, **Hide obscure titles** (Off, Some or Most; exact
minimum popularity and votes are under **More options**), adult content option,
new releases and upcoming titles. Settings apply without a restart.

**Show upcoming episodes**, under **Upcoming content** in **Integrations › TMDB**, is
off by default. When enabled, a season that has already started can list unaired
episodes with known air dates.
They show an **Unaired** label and the scheduled date in their description, with
no playable media. Aired episodes that no playable copy has been found for are
listed in the same way then; with the option off they stay hidden until there is one. Unknown dates and wholly future seasons stay hidden. Autoplay,
Continue Watching and alternate episode-order lists keep their released episodes.
Turning the option off removes access to these placeholders and their artwork.
**Show upcoming movies**, also off by default, lists movies before their release date.

An app's **Refresh metadata** (Infuse: **Update Metadata**) refreshes that one
title from TMDB when the owner asks; a season or episode refreshes its show.
Other viewers get the same refusal Plex and Jellyfin give non-administrators.
Repeat requests for the same title within 10 minutes do nothing new.

The TheTVDB card under **Integrations › Catalogues** takes a TheTVDB API key.
Official builds include a TheTVDB key, so the card reads **Ether includes a key.
You can use your own.** and switching it on needs no key. The included key is
never used until the owner switches TheTVDB on: upgrading never changes which
metadata source a library uses or its episode order. Clearing your own key
while TheTVDB is on goes back to the included key.
TMDB, TheTVDB and Fanart.tv are credited on their own pages under **Integrations**,
as their terms require.
When the `ETHER_TVDB_API_KEY` environment variable sets the key, the card is on,
its key field is read-only, and it can't be switched off from the console;
unset the variable to manage the key there again.

Under **Integrations › Language model**, Ether can start with a **Built in**
language model when the host provides `ETHER_AI_BASE_URL` and `ETHER_AI_MODEL`
(and optionally `ETHER_AI_API_KEY` or `ETHER_AI_API_KEY_FILE`) on an untouched
instance. You remain in control: turning the language model off, choosing your
own provider or clearing the settings overrides the default and persists across
restarts and backup restores.

Answers are as long as the model allows. To keep the answers of a paid model
short, set **Token limit per answer** under **More options**. The model's
thinking counts towards it.

## Add a title by hand

In a movie or show library, open **Browse** and choose **Add title**. Pick **Movie**,
**Other video** or **Show** and enter the details you know. **Artwork** accepts a
poster, backdrop and logo from a file or an image URL. **Playback** attaches
a file from a folder granted to a source plugin, or a stream supplied by an
enabled plugin. To search for releases, turn on **Enable release search**
and enter the words Ether should search for.

In **Create title**, choose **Fill from a link** and paste a public page
about the title, such as a Wikipedia, IMDb, label, or festival page. Select
**Read page** and compare Ether's suggestions with your current entries.
Ether uses your configured AI to read the page. Without AI, it can use
metadata the publisher supplies, such as JSON-LD or Open Graph. Pages that
block automated requests may be unavailable.

Choose **Apply to form** to copy the suggested changes into the drawer,
where you can edit them. If there is a poster suggestion, select its
download checkbox to include it. **Create title** saves the title and
downloads the selected poster. For a show, the link fills the series details.
Add episodes on the **Episodes** tab or use **Generate from files**.

Choose **Unmatched files** to open a granted folder. Use **Create title from
this file** to carry the file and its name into the drawer. You can also use
**Fix match** to attach it to an existing title. When the provider search
finds no matches, choose **Not listed anywhere? Create it manually**.

Choose **Show** to add a series. In **Episodes**, add seasons and episodes,
enter their numbers and titles, and expand **Details** to fill in the air
date, overview, runtime or still image. Add a poster beside each season.
Use the arrow buttons to reorder rows by number.

To attach your media, start from **Unmatched files** and choose **Create
show from this folder**, or open **Generate from files** on the **Episodes**
tab. Select the files from one folder page or enter a file list for a
source plugin. Ether proposes numbers from filenames such as `S02E03`,
`2x03` and `Episode 3`. For a dated file, review the air date and enter the
episode number when the filename omits it. Correct any proposed mapping,
choose **Add episodes**, and continue to the next page when needed. The
files are attached when you create the show.

Choose **Import NFO** when the drawer was opened from a file or folder.
Ether reads Kodi or Jellyfin metadata and looks for local `poster.jpg`,
`folder.jpg` and `fanart.jpg`. Review the prefilled details before saving.
Choose **Use the matched title instead** when a provider ID identifies the
title you want. A show file attaches to the episode at the reviewed
coordinates. URLs within an NFO are ignored.

Open an episode in a show's **Episodes** tab and select **Edit details**
to lock metadata or replace its still image. For a manual episode you can
also change its number or move it to an existing season. **Reset to source**
restores the provider's value or the manual value entered during creation.

Use **Edit details** in a title inspector's metadata menu to correct a
provider's title, overview, release date or other details. Saved edits show
a lock and survive provider refreshes. **Reset to source** restores an
individual field. **Metadata › Titles** lists your manual titles,
edited titles and suggested provider matches. Use **Match now** to move
watch history, favourites, collection membership and saved releases to the
confirmed match.

Your usual library rules and viewer restrictions also apply to manual
titles. A manual title is **Unrated** unless you give it a rating, and
ratings-limited kids profiles cannot see unrated titles. Database backups
include manual metadata and artwork. Keep your media files in their granted
folders or restore them separately.

## Posters and artwork

There are two ways to change artwork: pick a different picture for one title, or
design badges and overlays for all of them.

### Change one title's artwork

Open a title in **Libraries** and choose **Change artwork…**. Seasons, episodes and
collections have the same action in their menu. The **Title artwork** drawer has a
tab for each place Ether can look:

- **MediUX Sets**, while MediUX is on.
- **TMDB**, or **TMDB & Fanart.tv** once Fanart.tv is set up.
- **Plugins**, for artwork from plugins.
- **Upload**, for your own file.

Your choice stays until you change it.

### MediUX sets

[MediUX](https://mediux.io) is a community site where artists share matching
posters, backdrops, season posters and episode cards. You need no account. The
switch is on the **MediUX** card under **Integrations › Metadata**, and it is on by
default.

**For one title:** open **Change artwork… › MediUX Sets**. Sets show their creator.
Open a set, choose the pictures you want, and select **Apply set**. To use a set you
found on the site, choose **Import URL / YAML** and paste its link, its set or
boxset ID, or its YAML. **Restore previous artwork** puts the old pictures back.

**For a whole library:** on the MediUX card, choose **Use for a whole library…**.

1. Choose the library, or all movies or all shows.
2. Name your favourite creators in order, if you have any, and a language. Choose
   which kinds of artwork to use.
3. Select **Preview** to see examples and how many titles have a set, then
   **Apply**.

Titles without a set stay as they are, and so does artwork you chose yourself.
Titles you add to that library later get artwork once. **Stop** ends a run that is
still going, and **Put back the old artwork** undoes it. Anything you changed by
hand since then is left alone.

The pictures belong to the people who made them. Ether shows the creator's name
with every set.

### Fanart.tv

[Fanart.tv](https://fanart.tv) offers more posters and backdrops for movies and
shows. It needs your own API key.

1. Get a key at [fanart.tv/get-an-api-key](https://fanart.tv/get-an-api-key/).
2. Open **Integrations › Catalogues**, choose **Set up Fanart.tv**, paste the key, use
   **Test**, and save.

Its pictures then appear when you change a title's artwork. To let Ether use
Fanart.tv posters by itself, open **Metadata › Posters**, find **Poster sources**, tick
**Fanart.tv** and drag it where you want it. Ether tries the sources from top to
bottom.

If you host Ether for someone else, the `ETHER_FANART_API_KEY` environment variable
can supply the key.

### Design your posters

**Metadata › Posters** previews real catalogue posters with your unsaved design. The
title picker, **Artwork** and **Presets** are at the top. The strip under the picture
sets which library or app the design applies to, and whether you see one poster,
a comparison or a shelf. Choose a badge or layer on the picture to change it on the
right, then **Save**.

**Bring a design from PostersPlus:** open the **⋯** menu, choose **Import from
PostersPlus…**, and paste a poster or share link. Ether reads the settings in the
link without opening it, and shows what it can use before you accept. Everything
stays editable. The same menu imports Kometa overlays and Ether presets, and
exports your design.

**Poster sources** picks TMDB (the default) or a poster provider you have set
up under **Integrations**.

**Use your PostersPlus style:** paste the settings link you copied in PostersPlus into
**Server URL** on the **PostersPlus** card. The copied link of any app works. Ether
keeps the style and fills in each title itself. Keys in the link are stored sealed and
not shown again. A share link changes the style and keeps the server you have set up.

Cinema combines scores and title details in glass badges. Spotlight uses the
accent colour for prominent badges and adds recent-release signals when they
exist. Essential keeps a small, unboxed score. Finishes, placement, size, colour
and individual layers remain editable after choosing a preset.

Ratings use the catalogue's TMDB score when no cached external-provider score is
available. Sources are always named. IMDb and other provider scores require the
owner's configured provider; Ether never relabels a TMDB score as IMDb. Unrated
titles receive no invented score. The line under the picture shows the actual
labels for the selected title and viewer.

Release status highlights releases within 30 days, unwatched recent episodes or
seasons, and scheduled collection-row expiry. An ongoing series is not labelled
“Returning” merely because TMDB says it is still in production. Quality badges
start with **PLAYED**: they describe verified media from this viewer's current
playback or a matching resume release probed within 30 days. They do not promise
the next selected release has the same format. Release-name estimates and other
viewers' playback are excluded.

Ether retains the original image and renders a separate poster copy on demand.
It does not modify video or upload replacement posters into a separate Plex
server. Plex receives versioned image URLs; disabling customization restores
original artwork after the client refreshes its metadata.

Identical rendered results share a cache across viewers. Each node defaults to
16 MiB of generated posters in memory and 256 MiB on its local disk under
`cache/overlays`; least-recently-used entries are evicted within those limits.
Generated files survive restarts, validate their content before reuse, and can be
regenerated from the original artwork. Simultaneous requests for the same image
share one render, with at most two cold renders running at once. Unneeded queued
work is cancelled when its last requester leaves. Disk failures fall back to
memory/rendering rather than making posters unavailable. These caches are local
to each server process; they are not a shared media-cache directory.

### Release monitoring and recent availability

Ether automatically follows the recent releases of the indexers already
configured under Sources, the way Radarr and Sonarr use RSS. No separate RSS URL
is needed. Newznab/Torznab indexers are read through their API; built-in sites
through their latest-releases page (one page, the way Prowlarr builds RSS for
them). Stremio addons and plugin sources only answer title searches. Debrid
provides streaming, not a global new-release feed. If an indexer returns empty
results for a combined category query but has a working unrestricted feed,
Ether learns that format with one additional budgeted request and applies your
categories locally, then tries the category-filtered feed again once a day,
because an unrestricted feed needs several pages to cover what one filtered page
covers. The learned format survives restarts and is reset when the indexer
configuration changes. Empty feeds are not repeatedly probed on every poll.
Monitoring defaults on for new installs. Existing
owners can enable it under **Integrations › TMDB**, in **New releases**. Turning monitoring off stops
polling, but local evidence and the recent-release visibility rules still apply.

Before the release or air date, titles remain hidden unless you turn on
**Upcoming content**. From release until 60 days
for movies, and until 24 hours for individual episodes, an eligible observed
release is required for Plex discovery, library lists, search and detail pages.
A suitable upload unlocks the item immediately: these are evidence windows, not
waiting periods. Older titles keep normal catalogue visibility without scanning
the back catalogue. The age cutoffs are assumptions, not availability guarantees.
A missing new episode does not remove the show's older seasons or episodes.
Watch history and saved lists are retained even when an item is temporarily hidden.
This is the **When they can play** mode under **New releases** in **Integrations › TMDB**.
**On digital release** shows a movie once its digital or physical release date has
passed, and **Right away** shows every new movie.

Feeds, existing search-cache entries, requested searches and successful playback
checks share local evidence. Entries arriving before an episode's metadata are
retained for later local matching. CAM/HQ Pre and explicitly incompatible dubs
are not suitable evidence. Current quality policy, disabled/reconfigured sources,
source invalidations and recent failed searches are respected; a genuinely new
eligible release can supersede an older failed search. Merely browsing does not
launch per-title availability searches.

Each indexer's feed is read once every 30 minutes (48 requests a day), and every
new item is matched locally against all the titles waiting for a release, at no
indexer cost per title. A release usually becomes visible within one sync
interval of being posted. When more releases arrived since the last sync than one
page holds, Ether reads only the further pages needed to reach the previous
sync's newest release, at most eight per sync; after downtime the rest of the
gap is read in later cycles from what the day's allowance has left. **Catch-up**
(off by default) additionally walks the recent feed history once, ending at the
feed's available history or a page entirely older than 61 days. Unfinished gaps
retain their boundaries and page progress across restarts, and a mismatched
boundary triggers a rescan. All pages of a feed, polls and gaps together, take at
most a twentieth of the indexer's daily limit, but at least 48 and at most 150 a
day, or 500 at an indexer set to Unlimited. A gap that isn't closed after two
days is given up, and so is one whose indexer has no older pages; the feed's
status says so. Many trackers, also through Prowlarr or Jackett, only give their
newest releases. When one of them posts more than that between two syncs, Ether
reads its feed more often from then on, with the same number of requests a day
at most and at most every ten minutes. While a gap has been open for six hours,
and for four days after one was given up, Ether searches for the episodes of the
last four days that are still hidden: once when the day is over, once more six
hours later, for a series somebody watches also once on the day itself, and once
a day after a gap was given up. After the episodes it also searches for hidden
films that came home since two weeks before the gap: once when their home
release day is over and again after a gap was given up, at most 40 films a day.
What a search finds passes the same checks as a feed's releases; a film without
a known home release date isn't searched for. Feed discovery is not equivalent
to an Arr-completed download.
These are normal API hits, not free RSS traffic.

Ether searches a recent movie by ID only on events, never on a timer: once when
it enters the window (its earlier releases predate the feeds), once when its
digital or physical release date arrives, and once after a found release proves
unplayable. A search cut short by an outage is finished six hours later, and one
cut short by an exhausted allowance after the next UTC midnight. Each search asks
one source at a time in priority order and stops at the first release your
quality settings accept; Play still asks every source. At most ten titles are
searched per minute, so a restart never bursts every indexer at once. To keep
background feeds and searches on particular indexers while playback still uses
all of them, list them in `availability.indexerIds`.

Background feeds and searches have a daily allowance per indexer (UTC): 10% of
the indexer's daily API limit (Gentle 5%; Unlimited up to your `reservePercent`
share). The limit is the one you set on the indexer, else the one it reports
(Newznab `apilimits`), else 1,000 a day, the entry tier of strict private
indexers, so an indexer that reports nothing gets 100 background requests a
day. Marking an indexer **Unlimited** removes that per-indexer daily API cap
and the assumed 1,000 limit while keeping the three-second spacing and
honouring rate-limit responses. The day's remaining head polls are reserved first, so gap pages and
searches can never starve the feeds, and a feed whose allowance is too small for
30-minute polls is read less often. Background requests to one indexer are at
least three seconds apart. On a typical household with two Usenet indexers and
four built-in sites, a replayed day used 50–64 requests on each Usenet indexer
and 49 on each site. The total across indexers can be lowered under Sources >
Indexers (Daily budgets). A `429` response, a `Retry-After` header or a Newznab
API-limit error pauses that indexer for background and playback alike until the
time it gives (15 minutes when it gives none, 24 hours at most).

Work nobody is waiting on (detail-page and next-episode warm-ups, preloads,
prefetches, watchlist checks) shares another 10% of each indexer's daily API
limit for searches, and 10% of its daily NZB download limit (set on the
indexer, reported as `grabmax`, else 1,000) for NZB downloads, together with
availability checks. Play is never limited by these shares; once one is spent,
the warm-up simply does not happen and Play searches for itself. A downloaded
NZB is kept on disk and reused for as long as it is kept (until unused for 60
days, or least recently used beyond 1 GiB), so a release is downloaded from its
indexer once, however often it is resolved or played. Indexer statistics count
only these real downloads. A preloaded title whose fill fails is tried again
after an hour, then two, four and so on up to a day, instead of on every
15-minute preload pass.

Indexer results are cached per title: six hours for titles out under a month,
rising to a week for titles out over a year. A search that found nothing is
cached for three minutes for a title out under a week, so a new episode is
found soon after its upload, and thirty minutes otherwise. When the first,
ID-based query finds nothing, a Play search fires its fallback queries
(other IDs, title and year, alternative titles) at once. A search nobody is
waiting on, such as a detail-page or next-episode warm-up, a watchlist check or
a preload, tries them one at a time and stops at the first that finds
releases. Live TV channels built from your collections pre-load upcoming
programmes only while someone has watched the channel in the last two hours. Optional background health verification has separate request,
grab and byte budgets and pauses during playback; it is disabled by default.

A listing establishes that an eligible release was observed, not guaranteed
picture quality, spoken language or current playability. Playback still validates
its source. Original-language foreign films remain eligible. An explicit Play
Version choice can select a different dub; the global CAM restriction still applies.

### Embedding the dashboard

Ether blocks framing by default. To embed its web interface in Organizr or
another trusted dashboard, set `server.webFrameOrigins` to that dashboard's
exact origins, for example `["http://dashboard.example:8090"]`, through the
owner-authenticated server settings API, in `config.json` while Ether is
stopped, or under **General › How apps connect › More options › Sites
that may embed this page**. Include the scheme and port, but no path or wildcard. API changes take
effect immediately. Point the dashboard tab at Ether's `/ether/` URL.

Only those origins may frame Ether; Plex sign-in and owner authentication remain
required. Use HTTPS for both pages when the dashboard is served over HTTPS.
An empty list restores the default framing prohibition.

### Automatic RTX Video setup

RTX Video Super Resolution remains **Off** by default. On Windows x64 with an
NVIDIA RTX GPU as device 0 and a working NVIDIA driver, selecting **Automatic**
or **On** downloads the pinned NVEncC 9.38 package from its upstream GitHub
release. Ether checks its exact size and SHA-256 before extraction, installs it
under `<data directory>/tools/nvenc-9.38-windows-amd64`, then verifies NVEncC,
NGX and the required muxers. Windows' built-in `System32/tar.exe` is used to
extract the package. The initial download is about 247 MB; subsequent starts
reuse the installed runtime.

Setup runs in the background and the hardware panel refreshes its status.
Ordinary transcoding remains available while setup runs or if it fails.
Switching back to **Off** cancels setup; it does not delete a completed runtime.
Failures are shown in the hardware panel. Correct the reported problem and
switch Off, then back to Automatic or On to retry. Ether does not install GPU
drivers or repeatedly download a failing package in the background.

An explicit **NVEncC executable path** remains owner-managed: Ether validates
it but never downloads over it. Setup and path changes apply without restarting
Ether. Enabling support does not guarantee every stream is enhanced: existing
codec, source resolution, bandwidth, audio/subtitle and concurrency rules still
apply, and an actual enhancement failure falls back to ordinary transcoding.

### Library visibility and discovery collections

A library's **Rules** tab controls which titles Ether exposes to your apps.
Add ordered rules that show or hide titles, choose movies, TV, or both, and
combine conditions with **All** or **Any**. The first matching rule wins, and
**Everything else** sets what no rule matches. A hidden title leaves browsing,
search, recommendations and collections, and no app can start it. What Vela is
playing when you add the rule plays on, and so does a stream link that is open;
an app that asks Ether again for each part of a file can stop there. To keep
titles out of browsing without hiding them from search, set a hide rule to
**Hide from browsing only**: matching titles leave library browsing, Home and hub rows,
recommendations, New Releases, Trending and catalogue collections, but anyone
can still search for them, open them and play them. For example, **Hide ·
Country is not United States · Browsing only** keeps discovery to US titles
while a foreign film stays one search away. The page shows the catalogue going
in, your rules, and the result, and its **Browse** drawers list exactly what is
shown or hidden. It uses only the local catalogue; it does not search indexers or fetch every title's details.
Saving preserves metadata and watch history, and clearing the rules restores
visibility subject to the normal release, availability and viewer restrictions.

Country matches TMDB's origin/production country metadata, including
co-productions, separately from original language. For example, a country rule
for India also matches an English-language Indian production. Unknown country,
genre, year and language never match an exclusion. Votes are different: a
title nobody has voted on has 0 votes, so a rule such as **Votes ≤ 99** also
matches titles with no votes, and **Votes is not set** matches only those. The
preview reports country
coverage. Existing normal metadata refreshes fill gaps without a quota-consuming
bulk lookup.

#### Content ratings

Ether compares content ratings by **age level**, everywhere: library
visibility, collections, viewer rating caps, Live TV limits and
recommendations. Film, TV and other countries' ratings at the same level are
one choice, so the picker offers levels rather than individual labels:

| Level | US film · US TV | Other boards, for example |
| --- | --- | --- |
| All ages | G · TV-G · TV-Y | U (UK), 0 (DE), L (BR), G (CA) |
| Parental guidance | PG · TV-PG · TV-Y7 | PG (UK, CA, AU), 6 (DE), 7 (SE), 10 (BR, FR) |
| Teens 13+ | PG-13 · TV-14 | 12A (UK), 12 (DE), 14A (CA), M (AU) |
| Mature 16+ | R · TV-MA | 15 (UK), 16 (DE), MA15+ (AU), 18A (CA) |
| Adults 18+ | NC-17 | 18 (UK, DE), R18+ (AU), R (CA) |
| Not rated | NR, or no rating at all | |

An allowlist such as "Content rating is none of G · TV-G · TV-Y, PG · TV-PG ·
TV-Y7" therefore keeps a Hallmark movie certified G, a TV-G series, a UK PG
film and a TV movie only Germany rates 6. Kids' 7+ ratings share PG's level, so
choosing G and PG never hides something milder than PG.
"Is none of" hides titles without a rating unless you also choose **Not
rated**. To keep family titles without a rating but hide unrated adult ones,
add a second group: Content rating is Not rated, and Genre is any of Horror,
Thriller. Rules can also use **is at least** and **is at most** a level; these
never match unrated titles. A viewer's rating cap admits everything at or
below its level and always hides unrated titles.

Ether picks each title's rating from TMDB: your catalogue region first, then
the US, considering theatrical, digital, physical and TV releases in that
order (TV movies are usually certified on their TV premiere). When neither
has one, another country's rating is kept with its country (shown as
"G (CA)", sent to Plex as `ca/G`), never passed off as a US rating. If you
configure an OMDb or MDBList key under Metadata, IMDb's US certificate fills
titles TMDB leaves unrated, as Plex Media Server does; Ether looks up a few
unrated titles every ten minutes so your provider quota stays mostly for
badges. The title inspector shows where each rating came from.

### Collections

Open **Collections** to find collections by name, filter by whether they show
in apps, and preview their titles. Collections made by viewers, including Plex
smart collections and saved AI search collections, appear under **Viewers’ own
collections** with the viewer’s name.

Choose **New collection** to start from scratch, **Use template** to start with
rules, or **Describe it** to suggest sources and rules from your description.
You can also apply a template bundle, import Stremio catalogues, or duplicate
an existing collection. New collections have **Show in Collections** on.
You choose which pages use each collection as a row.

- **What’s in it** sets the sources, rules, sort order, title limit, and update
  schedule. **Everything in your catalogue** can be narrowed with rules.
  Choose **Always up to date**, **Hourly**, **Daily**, or **Weekly** under
  **Updates**. Turn on **Show a fresh set** to rotate the titles each day or
  week. Upcoming titles use the full catalogue and online discovery.
- **Look** sets the artwork. The preview stays alongside the editor.
- **Where it shows** controls whether the collection appears in the apps’
  Collections views and in Collections cards. Use **Add to a page…** to
  place it on Home Screens. Remove any row directly from the pages list.
  A collection can stay on a page with **Show in Collections** off.

**Save** makes your changes available. Unsaved changes are kept on the device
you used to edit. **Delete** names the pages where the collection is used and
removes its rows along with the collection.

Use **Select** to rebuild, add to a page, or delete several collections at once.
Shift-click selects a range in the displayed order. **Select all matches**
includes matches in collapsed folders. Check the result details if any action
fails. Collections imported from an add-on may return after a later sync.

- **New & Noteworthy** uses recent release dates for movies and shows.
  **Recently Added** uses the dates titles were added to your libraries.
- **Newly available movies** and **Newly available episodes** show titles
  that became playable on this server, newest first. In the built-in
  collection’s **What’s in it** tab,
  set **Became playable in the last** to 2 weeks, 1 month, 2 months or
  3 months. Existing and new rows default to 2 months. An older release
  can appear if it only recently became playable here, and a title drops
  out once its available release fails a recheck or ages out of the window.
  The row is empty when there are no matching titles the viewer can see.
- **New Seasons of Your Shows** shows recent seasons you haven’t started
  from shows you’ve mostly caught up on. **Airing** shows series with an
  episode airing today or this week, depending on the selected window.
  **Upcoming** shows movies coming to cinemas or streaming in the next
  few months.

Discovery rows stay stable during a browsing visit, including watched-state
changes. A new client session or five minutes without browsing starts a fresh
selection. Clients that do not send a session identifier use the idle boundary;
Ether cannot distinguish an immediate app reopen from an ordinary refresh on
those clients. Continue Watching remains live throughout.

## Stremio addon

An owner can enable Stremio under **Apps**. Each viewer can then open the
viewer portal, choose **Connect an app**, and create an individual Stremio
install link. Open the link in Stremio or copy it to the device running the
app. Keep this link private: it gives access to that viewer's permitted media.
The viewer can revoke the connection under **Devices** and create another one
if needed.

Stremio requires an HTTPS address. If the portal cannot create an install
link, add a certificate under **Apps › Away from home › Use your own
certificate** and try again.
Catalogue items and streams follow the viewer's library and safety settings.

Stremio sends no device profile, so Ether recognises the app from its
User-Agent. The Stremio desktop app (mpv), Stremio for Android and Android TV,
and Nuvio play through their own native players, so they get native-player
capabilities: HEVC, AV1 and H.264, HDR10 and HLG (the player tone-maps for an
SDR screen), and E-AC-3/AC-3. The desktop app also gets Dolby Vision (profiles
5 and 8; profile 7 plays its HDR10 base) and DTS and TrueHD. On Android and
iOS, Dolby Vision depends on the device's decoder, which Ether cannot see, so
it stays off and profile 7 and 8.1 releases play their HDR10 base. Turn it on
for those devices with a client override for `stremio-native-android` or
`nuvio-ios`. Stremio Web, and desktop builds that report a plain browser
User-Agent, keep browser-safe capabilities.

## Read-only WebDAV

After an owner enables **Files** under **Apps**, a viewer can create a WebDAV
app password in the viewer portal under **Connect an app**. Copy the address,
username and password into a WebDAV client such as Infuse, VLC, Kodi or rclone.
The password is shown once; revoke the connection under **Devices** if it is
lost or no longer needed. Each viewer sees only media allowed by their account.
The Movies, TV and Collections folders are read-only. Opening a file starts a
normal Ether playback session and counts toward the viewer's stream limits.

## DLNA on the local network

The owner can enable **DLNA** under **Apps** and select the viewer whose library
and safety settings apply to shared devices. DLNA stays unavailable until a
viewer is selected, and accepts requests only from the local network. The owner
can also create a living-room guest in the DLNA settings. It starts with the
Kids preset (PG) and can be edited like other viewers. Browse for Ether in a
DLNA-compatible player after saving the selection.

## M3U and XMLTV

When an owner enables **M3U and XMLTV** under **Apps**, each viewer can create
an individual playlist address in the viewer portal under **Connect an app**.
Add that address to a compatible IPTV client. Keep it private: it grants access
to the channels allowed for that viewer. For the matching XMLTV guide address,
replace `playlist.m3u` at the end of the address with `guide.xml`. Revoke the
connection under **Devices** when it is no longer needed.

Revoking a connection blocks its new playback requests immediately. An existing
download or playback response is checked again while it is transferring, so it
may continue briefly before stopping; that interruption is not instantaneous.


## IPTV apps (Xtream)

In v0.3.5, enable **IPTV apps (Xtream)** on **Apps**, open its settings,
choose a viewer, and create a connection. Enter the displayed server address,
generated username and app password into an IPTV player app. The password is
shown once. Create a separate login for each device; each login permits one
active playback connection. Revoke a login from the same page.

Live TV includes that viewer's On Air and IPTV channels and guide. Apps signed
in with an Xtream login get Live TV only. The M3U playlist (`get.php`) also
lists movies and episodes from Ether's regular TMDB catalogue, with the same
viewer restrictions and release-availability rules. Playback uses Ether's normal source
resolver and cache, prefers the original media, and supports byte ranges for VOD.
Live playback uses the continuous shared HLS output. Timeshift is not advertised.

The API lives under the displayed server address: `player_api.php`, `xmltv.php`,
`get.php`, and `live/`, `movie/`, and `series/` stream paths. Connection details are
secrets because the protocol carries them in URLs. Ether redacts them in logs
and support captures. Use a private network or HTTPS when connecting remotely.
Generated-media testing covered Televizo movie/episode playback, movie seeking,
and live channel switching on an Android emulator. TiviMate guide/live playback
and switching were also exercised; its Premium VOD/series paths were not tested.
Smarters Pro for Mac was checked for login and decoder activity, but sustained
playback remains unverified. These are scoped checks, not certification of every
IPTV app, physical TV, or provider. Upstream provider connection limits are
enforced per Ether process; they are not a cluster-wide account quota.

### Startup reports `browse: unsupported type "Movies"` after v0.3.12

A saved catalogue Type condition can contain a display label instead of the
internal value. v0.3.13 repairs those spellings and keeps invalid viewer rules
closed while the owner edits them under Viewers → Catalogue rules.

For a v0.3.12 server that cannot start, stop Ether and make a copy of `ether.db`
first. Run `sqlite3 /path/to/ether.db < docs/troubleshooting/startup-537.sql`, then
restart Ether. The [repair script](troubleshooting/startup-537.sql) updates only
`browse:type` conditions whose value is exactly `Movies` in
`catalog_viewer_rules.document` and `libraries.rules`, including nested groups.
It preserves rule names and search text, and increments affected viewer rule
revisions. It does not remove restrictions or repair unrelated errors.

## Vela skins

Owners can install custom `.vskin` archives in **Apps › Vela › Skins** by uploading a file or providing a package URL. Installed skins are stored under `<DataDir>/vela-skins/<id>/<version>/` and served directly by Ether with immutable caching headers, so clients never fetch third-party skin assets at runtime.

### Archive layout and bounds

A `.vskin` file is a standard ZIP archive containing `skin.json` at the root and optional static files under `assets/`:

```text
harbor.vskin
├── skin.json
└── assets/
    ├── preview.svg
    ├── display.woff2
    └── grain.webp
```

Validation rules enforced at install time:

- **Archive size:** at most 8 MiB compressed, 32 MiB expanded, and 200 entries.
- **Skin ID:** `^[a-z0-9][a-z0-9-]{1,47}$`. Built-in IDs (`cinematic`, `cinematic-doc`, `mochi`, `marquee`, `jellytwin`, `index`, `lounge`, `latenight`, `kids`, `broadcast`) are reserved and cannot be overwritten or removed.
- **Version:** `^[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$` (up to 64 characters). Installing a new version of an existing ID atomically replaces the prior directory and serves the new versioned asset paths.
- **Allowlisted asset extensions:** `.png`, `.jpg`, `.jpeg`, `.webp`, `.svg`, `.ttf`, `.otf`, `.woff`, `.woff2`, `.json`.
- **Safety checks:** path traversal (`..`), absolute paths, symlinks, duplicate normalized paths, nested archives (checked by extension and magic bytes), and external `http://`, `https://`, `//`, `data:`, or `javascript:` asset URLs are rejected.

### SkinPack (`engine: "cinematic"`)

A `SkinPack` (`<= 64 KiB` `skin.json`) themes the cinematic engine with palettes, typography, radii, and optional surface imagery:

```json
{
  "schema": 1,
  "id": "harbor",
  "version": "1.0.0",
  "name": "Harbor",
  "tagline": "Cool slate surfaces with cyan focus accents",
  "engine": "cinematic",
  "palette": {
    "canvas": "#0b1320",
    "surface": "#132238",
    "ink": "#eef4fb",
    "accent": "#4cc9f0"
  },
  "fonts": {
    "display": {
      "family": "Harbor Display",
      "src": "assets/display.woff2"
    }
  },
  "radius": {
    "card": 12,
    "button": 999
  },
  "images": {
    "preview": "assets/preview.svg",
    "grain": "assets/grain.webp"
  },
  "swatches": ["#0b1320", "#132238", "#4cc9f0", "#eef4fb"]
}
```

When served in `/vela/v0/appearance` (and `/vela/v0/bootstrap`), relative `assets/...` references in `fonts` and `images` are rewritten to `/vela/v0/appearance/packs/<id>/<version>/<file>`.

### SkinDocument (`renderer >= 1`)

A `SkinDocument` (`<= 2 MiB` `skin.json`) supplies a full layout document (`ui`, `routes`, `slots`, and optional `templates` and `assets`):

```json
{
  "schema": 1,
  "renderer": 1,
  "id": "studio-grid",
  "version": "1.2.0",
  "name": "Studio Grid",
  "preview": "assets/preview.svg",
  "swatches": ["#121316", "#1d2026", "#f59e0b", "#f3f4f6"],
  "ui": {
    "palette": {
      "canvas": "#121316",
      "surface": "#1d2026",
      "ink": "#f3f4f6",
      "accent": "#f59e0b"
    }
  },
  "routes": {
    "home": { "slot": "main" }
  },
  "slots": {
    "main": { "kind": "rows" }
  },
  "assets": {
    "preview": "assets/preview.svg"
  }
}
```

Installed documents appear in `appearance.documents[]` with `url: "/vela/v0/appearance/skins/<id>/<version>.json"`, and relative asset paths inside the served document are rewritten to `/vela/v0/appearance/skins/<id>/<version>/<file>`.

### Serving and owner controls

- Public `GET` and `HEAD` requests for `/vela/v0/appearance/packs/<id>/<version>/<file>`, `/vela/v0/appearance/skins/<id>/<version>.json`, and `/vela/v0/appearance/skins/<id>/<version>/<file>` return `Cache-Control: public, max-age=31536000, immutable` and `X-Content-Type-Options: nosniff`. SVG assets also include `Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline'; sandbox`.
- In **Apps › Vela › Skins**, the owner selects **Default skin** (`defaultSkinId`) and can turn on **Use this skin for everyone** (`force: true`) to lock all Vela clients to that skin.
- Installing from a URL blocks private-network addresses unless **Allow local network address** is enabled for that install; link-local metadata addresses remain blocked in all modes.
