# Installing Ether

[Ether's multi-app support](apps.md) is the shared server the app
frontends, including Plex, run in. Install Ether as
below; there is no separate installer or service for the shared server.

If you do not use a terminal, start with the macOS or Windows section below.
Download a macOS DMG or a Windows setup EXE from the
[Releases page](https://github.com/braedonsaunders/ether/releases/latest),
open it, and follow the wizard in the browser. No terminal is needed.
Linux packages and Docker are further down. Packaged installers bundle
FFmpeg and FFprobe.

Signed macOS releases open normally. An unsigned build needs one right-click -> Open the first time.
The Windows installer is unsigned and may trigger SmartScreen.
The automatic-update manifest is signed separately with Ether's release key.

If you already have an Ether executable, run it and open
<http://localhost:32400/ether/>. The setup wizard walks you through app selection,
owner-account setup, the database choice,
provider and indexer configuration, and cache settings. A standalone executable
needs access to FFmpeg and FFprobe for media processing.

FFmpeg built with zscale (libzimg) gives the best HDR-to-SDR tone mapping.
Without zscale, Ether uses libplacebo, then an OpenCL or hardware tone map
when the binary has one. If none of those are available it does not guess a
picture: playback reports that this FFmpeg cannot tone-map and tries another
release.

The ready-made Torrentio source looks titles up on torrentio.strem.fun. To keep lookups on a server you run, add a Torznab indexer (Prowlarr, Jackett, or Zilean) instead.

After any install, open the web UI and finish the setup wizard. Choose your
apps, sign in with Plex if selected or create a local Ether owner
account (password at least 12 characters), choose where Ether keeps its data,
add your sources and indexers, and pick a cache folder. Jellyfin,
Emby, and Silo do not require a Plex account or a separate Plex Media Server.
Review the
[client support notes](user-guide.md#jellyfin-and-emby-apps) for integration limits.
Ether ships no content, providers, or indexers; see
[LEGAL.md](../LEGAL.md).

## Windows

1. Download `EtherSetup-<version>.exe` from the releases page and run it
   (administrator approval is needed to register the service).
2. Ether installs to `C:\Program Files\Ether`, registers the **Ether**
   Windows service (delayed automatic start; restarted automatically if
   it ever stops), adds a firewall rule for TCP 32400, and puts the Ether
   tray icon in your login items.
3. Settings, database, cache and logs live in `%ProgramData%\Ether`.
   The folder holds credentials, so it is readable only by SYSTEM and
   Administrators. Uninstalling keeps this data; delete the folder to
   purge.
4. To upgrade, run a newer `EtherSetup-<version>.exe`. It waits for the
   service to stop, replaces the program files and updates the existing
   service in place, keeping its data directory (including one you set
   with `ether service install --data-dir`).

Manage the service with `ether.exe service start|stop|restart|status`
from an elevated prompt, or from the tray menu.

## macOS

1. Download `Ether-<version>.dmg`, open it, drag **Ether** to
   Applications, and launch it. Ether appears as a menu-bar icon (no
   Dock icon).
2. On first launch the tray installs a per-user LaunchAgent
   (`~/Library/LaunchAgents/ether.plist`) that runs the
   server (`Ether.app/Contents/Resources/ether`) while you are logged in.
3. Data lives in `~/Library/Application Support/Ether`, logs in
   `~/Library/Application Support/Ether/logs`.
4. To upgrade, quit the tray, replace **Ether** in Applications with the
   new version and launch it. When the tray finds the server still
   running the previous release, it restarts the server once onto the
   new one.

Requires macOS 13+. Signing and notarisation depend on the published package;
check its release notes before installing.

## Linux (.deb / .rpm)

```sh
sudo apt install ./ether_<version>_linux_amd64.deb    # Debian/Ubuntu
sudo dnf install ./ether_<version>_linux_amd64.rpm    # Fedora/RHEL
```

The package creates a dedicated `ether` system user, installs to
`/usr/lib/ether`, enables and starts `ether.service` (systemd), and
keeps data in `/var/lib/ether`. The segment cache defaults to
`/var/lib/ether/cache`; the package also creates `/var/cache/ether`
(writable by the service), which you can pick as the cache directory in
the setup wizard or on the Cache page.
`systemctl status ether` shows state; `journalctl -u ether` shows logs.
Upgrades are just installing the new package (or a new Docker image);
Linux packages do not self-update.

For hardware transcoding, the `ether` user is added to the `render` and
`video` groups when they exist (VAAPI/QuickSync). NVIDIA needs the
proprietary driver visible to ffmpeg as usual.

## Docker

```sh
cp docker-compose.example.yml docker-compose.yml
docker compose up -d
```

or plain Docker:

```sh
docker run -d --name ether --restart unless-stopped \
  --network host \
  -v /path/to/config:/config -v /path/to/cache:/cache \
  ghcr.io/braedonsaunders/ether:latest
```

The official `amd64` and `arm64` images include Ether's pinned BD-J runtime.
Enabling **Playback → Streams & transcoding → Disc menus → Blu-ray Java menus**
therefore works without installing Java or Bubblewrap on the host and without
adding capabilities, disabling seccomp, or running the container privileged.
Ether uses a fail-closed Landlock + seccomp sandbox when container policy
prevents Bubblewrap's user namespaces.

**Host networking is recommended on Linux.** Plex apps discover servers on the
LAN with GDM (UDP 32410–32414) and Ether's remote-access setup talks to
your router over UPnP; both need the host network namespace. Docker Desktop
on Mac and Windows runs containers inside a Linux VM and does not expose
host-network listeners to your computer or LAN. On Docker Desktop (or Linux
bridge mode), remove `--network host` / `network_mode: host` and publish ports
instead: `-p 32400:32400` serves the owner console, Plex, `/vela`, `/jellyfin`,
`/emby`, and `/silo` on the main port. You do not need to publish port `8096`
if you connect Jellyfin apps to `http://HOST:32400/jellyfin`, or you can
optionally publish dedicated per-app ports: `-p 8096:8096` (Jellyfin),
`-p 8097:8097` (Emby), `-p 8090:8090` (Silo), `-p 8098:8098` (Vela, when
enabled under **Apps › Vela › Port**), and an optional owner console port such
as `-p 8099:8099` (configured under **General › Owner console port**
or `ETHER_CONSOLE_PORT`).

In bridge mode Ether sees only its container address (such as `172.17.0.2`),
so Plex apps and app.plex.tv cannot reach the address it advertises and report
that the server can't connect securely. Add your host's LAN address under
**Apps › Away from home › Address and port › Custom server URLs**, for example
`http://192.168.1.50:32400`. Ether also publishes the secure plex.direct form of
that address.

Already running Plex on 32400? Use bridge mode and `ETHER_PORT` so Ether does
not take that port:

```yaml
services:
  ether:
    image: ghcr.io/braedonsaunders/ether:latest
    environment:
      ETHER_PORT: "32800"
    ports:
      - "32800:32800"
    volumes:
      - ./config:/config
      - ./cache:/cache
```

Open `http://HOST:32800/ether/`. Jellyfin is `http://HOST:32800/jellyfin`.

Volumes: `/config` (config, database, identity; back this up) and
`/cache` for the segment cache. The cache defaults to `/config/cache`.
Ether adopts a mounted `/cache` before setup finishes if the local segment
cache is still at its default path. After setup, adding a volume keeps the
saved `cache.dir`. To use the new mount on an existing standalone install,
change the folder on the Cache page and restart Ether. Cluster deployments
can set the node's `cacheDir` in `ETHER_DEPLOYMENT_FILE`. Set the cache budget
in the setup wizard or on the Cache page.

Keep `/config` on a disk in this machine. Ether checks the filesystem under
it at startup, and the error or warning always names the filesystem type and
the path it found:

| Where `/config` lives                                                                                                                                                                        | What happens                                                                                                                                                                                   |
| -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| A local disk: ext4, XFS, Btrfs, ZFS, f2fs, bcachefs, NTFS (`ntfs3`), JFS, ReiserFS, NILFS2, tmpfs or overlay on Linux; NTFS or ReFS on Windows; APFS or HFS+ on macOS; ZFS or UFS on FreeBSD | Fully supported.                                                                                                                                                                               |
| A Docker named volume (`-v ether-config:/config`), including on Docker Desktop                                                                                                               | Fully supported. The volume is ext4 inside Docker's VM.                                                                                                                                        |
| A Docker host folder shared from macOS or Windows (`virtiofs`, `9p`, `fakeowner`, `grpcfuse`, `osxfs`), or a FUSE filesystem                                                                 | SQLite uses a rollback journal and turns off memory-mapped access. Ether shows a Problem with a recommendation for moving the data folder. Ether also checks the filesystem for cache cleanup. |
| Other local filesystems (exFAT, FAT32, ecryptfs...)                                                                                                                                          | Ether tests the folder at startup (file locking, atomic rename, file identity, fsync). If a check fails, Ether still starts and cleans up its cache in **safe mode**.                          |
| A network share (NFS, SMB/CIFS, Ceph, sshfs, rclone...)                                                                                                                                      | With the built-in SQLite database Ether **won't start**: SQLite's locking is not safe over a network. With PostgreSQL it starts with cache cleanup in safe mode.                               |
| An Unraid user share (`/mnt/user/...`, `fuse.shfs`)                                                                                                                                          | With SQLite Ether **won't start**, as for network shares. Map the pool or disk path instead (see below).                                                                                       |

Safe mode only changes one thing. Ether can't use file locks on that
filesystem to prove that a crashed run has stopped using its files, so it
keeps those files for 10 minutes after the crashed run's last heartbeat
before cleaning them up. After a normal shutdown nothing is kept. Playback,
resume and everything else work as usual. To clear the warning, move
`/config` to one of the fully supported places above.

**On macOS and Windows, use a named Docker volume for `/config`.**
This applies to Docker Desktop and OrbStack. Use
`-v ether-config:/config` with Docker, or `ether-config:/config` in Compose
with `ether-config:` declared under the top-level `volumes:` key. A named
volume keeps the database inside Docker's Linux VM, where SQLite can use its
normal storage settings. Host-shared folders can interrupt catalog updates
even when they pass the cache checks. If you are moving an existing install,
stop Ether and copy the entire contents of `/config` to the named volume
before starting the container with the new mount.

**On Unraid, don't map `/config` from a user share (`/mnt/user/...`).** User
shares are FUSE (`shfs`). Use the pool or disk path instead, for example
`/mnt/cache/appdata/ether/config:/config`. If the share already lives on that
pool, no data has to move.

**Choosing a port on Unraid.** The template uses host networking, so Unraid
port mappings have no effect. To move Ether off 32400, set the `ETHER_PORT`
**Variable** (the template's *Port* field, or *Add another Path, Port,
Variable* → *Config Type: Variable*, key `ETHER_PORT`). Adding it as a *Port*
does nothing. Ether saves the port, so the console, plex.tv and LAN discovery
all use it.

User and permissions: Ether runs as `PUID`:`PGID` (default 999:999, the
image's `ether` account). Set them to the user that owns your folders, as
for other NAS containers (e.g. `PUID=1026 PGID=100` on Synology, `PUID=99
PGID=100` on Unraid). On start the container gives `/config` and `/cache`
to that user when they belong to someone else (a one-time walk of their
contents), adds the groups owning any passed-through `/dev/dri` nodes, and
drops root before Ether starts. `UMASK` (e.g. `002`) is honoured too.
`--user`/`user:` still works and runs Ether exactly as that user, in which
case both volumes must already be writable by it.

Hardware transcoding: for Intel QuickSync/VAAPI or AMD VAAPI pass
`--device /dev/dri:/dev/dri`. The entrypoint adds the group that owns the
render node (usually `0660 root:render`) automatically; with `--user` you
add it yourself: `--group-add "$(stat -c %g /dev/dri/renderD128)"`. The image is Debian 13 and ships libva 2.22, which the bundled Jellyfin
FFmpeg needs in order to load VAAPI. It also ships Mesa (AMD) and, on
amd64, Intel's iHD and i965 VAAPI drivers plus Debian's oneVPL Quick Sync
runtime. That oneVPL package is not the legacy Media SDK runtime older
Intel GPUs (around Gen9, such as UHD 630) use for Quick Sync; on those GPUs
use **VA-API** (`transcode.hwAccel: "vaapi"`, or leave Hardware acceleration
on **Automatic**). **Playback › Streams & transcoding** shows what the
hardware probe found, and saving a Hardware acceleration change or pressing
**Re-test** re-runs detection without restarting Ether.
NVENC: use the NVIDIA container toolkit flags shown in
`docker-compose.example.yml`.

The image's built-in Docker `HEALTHCHECK` runs `ether healthcheck` against the
configured console port and falls back to the main port. When startup fails
and Ether keeps listening, `GET /ether/api/health` returns HTTP 503 with
`{"status":"failed","phase":"failed","retryInSeconds":N}` without credentials.
Open the console at `/ether/` for recovery. The default Docker healthcheck
marks this state unhealthy. If another service restarts unhealthy containers,
use `ether healthcheck --liveness` for that restart decision so the recovery
page stays available.

For Kubernetes, use a TCP probe against the Ether listener for liveness and,
if used, for the startup probe. Use an HTTP readiness probe against
`/ether/api/ready` on the console port. This removes an unready pod from
service traffic while leaving it alive for recovery. Reach the console
directly on the affected pod while its readiness probe is failing.

Ether keeps a settings-only backup, `config.previous.json`, in its data
directory. It contains the settings from before the last edit. On a standalone
server, stop Ether before putting that copy back as `config.json`. Keep the
existing credential key alongside it. On a cluster node, PostgreSQL remains
the source of shared settings.

### Intel GPU load in Docker

If the Intel GPU is missing from **System Load** while VAAPI or Quick Sync
works, the container already has the render device access it needs for
transcoding. For the load chart, Ether separately looks for the Linux i915
driver's engine counters under `/sys/bus/event_source/devices` and reads them
with `perf_event_open`. If Ether cannot read any of those counters for the
GPU, it leaves that GPU out of System Load. You can keep using hardware
transcoding with the chart unavailable.

If you want to enable monitoring and your host restricts system-wide
performance counters, `CAP_PERFMON` (Linux 5.8 and later) is the permission
intended for this. It can expose host performance data beyond the GPU.
On a compatible Docker setup, request it with
`--cap-add=PERFMON` or add the following to your existing Compose service
and recreate the container. See the [Linux kernel's perf security guide](https://docs.kernel.org/admin-guide/perf-security.html#perf-events-access-control)
and [Docker's capability options](https://docs.docker.com/engine/containers/run/#runtime-privilege-and-linux-capabilities).

```yaml
services:
  ether:
    cap_add:
      - PERFMON
```

- **Check the running Ether process.** When the container starts as root
  with a nonzero `PUID`, the entrypoint uses `setpriv` to switch users.
  That switch drops the effective capability granted by `cap_add`.
  Starting directly as a non-root user with `--user` or Compose `user:`
  skips that switch. Which capabilities reach Ether still depends on Docker
  and its runtime. Check `CapEff` in `/proc/<ether-pid>/status` for
  `CAP_PERFMON` (for example, decode the hexadecimal mask with
  `capsh --decode=<hex-mask>` where available).
  `CapBnd` only shows the bounding set. See [Linux capability rules](https://man7.org/linux/man-pages/man7/capabilities.7.html#DESCRIPTION)
  and [process status fields](https://man7.org/linux/man-pages/man5/proc_pid_status.5.html).
- **Check Docker's system call filter.** Docker Engine 23.0 added a rule
  allowing `perf_event_open` with `CAP_PERFMON` in its built-in seccomp profile.
  Older or custom profiles can still block the call. The i915 counters must
  also be visible inside the container. See the [Docker Engine 23.0 release
  notes](https://docs.docker.com/engine/release-notes/23.0/).

On upstream Linux, a host `kernel.perf_event_paranoid` value of `0` or lower
can allow system-wide counters for users without `CAP_PERFMON`. Lowering it
widens access across the host, and the container's seccomp filter still
applies. Keep your existing security settings if you only need hardware
transcoding. See the [Linux kernel's rules for unprivileged perf access](https://docs.kernel.org/admin-guide/perf-security.html#unprivileged-users).

### Environment overrides

Ether documents supported overrides individually. Use uppercase words separated
by underscores after `ETHER_`, with the service name followed by the setting
for integration credentials. A nonblank value takes precedence over
`config.json`, followed by the built-in default. Remove the variable and
restart Ether to return to the saved value or default. The console labels
overridden fields as set by the environment and makes them read-only.
Environment values stay out of `config.json`. Secret values are also redacted
from support bundles.

| Variable | Setting |
| --- | --- |
| `ETHER_SPIKE_LOCAL_FILES` | JSON list of local video paths for the test library. Use `[]` to keep the normal library. The file list in **Problems › Server checks** shows the override. |
| `ETHER_SOURCES_FILE` | Optional path to a read-only JSON file declaring Usenet providers, debrid accounts, and Newznab/Torznab indexers by stable ID. See [Mounted sources](hosting.md#mounted-sources). |
| `ETHER_USENET_PROVIDERS` | Optional JSON array of Usenet providers by stable ID. See [Provider declarations in the environment](hosting.md#provider-declarations-in-the-environment). |
| `ETHER_DEBRID_PROVIDERS` | Optional JSON array of debrid accounts by stable ID. See [Provider declarations in the environment](hosting.md#provider-declarations-in-the-environment). |
| `ETHER_TMDB_API_KEY` | TMDB v3 API key or v4 read access token. The TMDB switch still controls whether TMDB is used. |
| `ETHER_TVDB_API_KEY` | TheTVDB API key. TheTVDB is enabled while a key is available. |
| `ETHER_FANART_API_KEY` | Fanart.tv API key. Fanart.tv is on while this is set, and its key and switch are read-only in the console. |
| `ETHER_TMDB_BASE_URL` | Base URL for TMDB API requests (default `https://api.themoviedb.org/3`). |
| `ETHER_TVDB_BASE_URL` | Base URL for TheTVDB API requests (default `https://api4.thetvdb.com/v4`). |
| `ETHER_MDBLIST_BASE_URL` | Base URL for MDBList API requests (default `https://api.mdblist.com`). |
| `ETHER_CINEMETA_URL` | Base URL for Cinemeta requests (default `https://v3-cinemeta.strem.io`). |
| `ETHER_CLIENTS_DIR` | Directory holding Vela and Jellyfin Web static assets (default `<data dir>/clients`). Supports read-only pre-seeded mounts. |
| `ETHER_TRUSTED_PROXIES` | Trusted reverse proxies, supplied as one comma- or whitespace-delimited value. See the reverse proxy setup below. |
| `ETHER_PROXY_AUTH_HEADER` | Dedicated header your trusted reverse proxy adds after its owner-console sign-in. |
| `ETHER_PROXY_AUTH_SECRET_FILE` | Path to a file containing the shared header value. Ether reads it at startup and gives it precedence over `ETHER_PROXY_AUTH_SECRET`. |
| `ETHER_PROXY_AUTH_SECRET` | Shared header value for deployments that supply the secret directly as an environment variable. |
| `ETHER_SETUP_TOKEN` | Optional pinned first-run setup code. Generate one with `openssl rand -hex 16`. Ether generates a random code when this is unset. |
| `ETHER_PUBLIC_URL` | The one public address of this instance, for example `https://alice.example.com:443`. Ether publishes only this URL to plex.tv and uses it for its own public links. See below. |
| `ETHER_PLEX_CLAIM` | A short-lived code from plex.tv/claim. Ether exchanges it at startup if there is no owner and saves the resulting Plex connection. The code itself is never saved. |
| `ETHER_PUBLISHED_ADDRESSES` | Comma-separated app addresses such as `jellyfin=https://jf.example.com,vela=https://vela.example.com`. Each entry replaces and locks that app’s published-address list. `plex=http://192.168.1.10:32400` gives Plex apps one more address, for example of the computer a container runs on. |
| `ETHER_JELLYFIN_WEB_THEME` | Locks the Jellyfin Web theme. Use `cinematic-doc`, `mochi`, `marquee`, `jellytwin`, `index`, `lounge`, `latenight`, `kids`, `broadcast` or an empty value for the Jellyfin default. |
| `ETHER_JELLYFIN_CUSTOM_CSS` | Locks the public Jellyfin Web stylesheet. Accepts up to 64 KiB of CSS. An empty value clears the effective custom CSS. |
| `ETHER_VIEWER_TAGS` | Optional JSON object keyed by existing viewer ID, for example `{"4":{"allowedTags":["family"],"excludedTags":["scary"]}}`. Ether saves the supplied lists on startup. An empty list clears that restriction and an omitted list keeps its saved value. |
| `ETHER_TRAKT_CLIENT_ID`, `ETHER_TRAKT_CLIENT_SECRET` | Trakt app credentials. Setting either enables Trakt and locks its switch. |
| `ETHER_SIMKL_CLIENT_ID`, `ETHER_SIMKL_CLIENT_SECRET` | Simkl app credentials. Setting either enables Simkl and locks its switch. |
| `ETHER_OPENSUBTITLES_API_KEY`, `ETHER_OPENSUBTITLES_USERNAME`, `ETHER_OPENSUBTITLES_PASSWORD` | OpenSubtitles API key and account credentials. |
| `ETHER_SUBDL_API_KEY`, `ETHER_SUBSOURCE_API_KEY` | API keys for the matching subtitle providers. |
| `ETHER_LLM_API_KEY`, `ETHER_LLM_SPEECH_API_KEY` | API keys for the configured language model and speech-to-text endpoint. |
| `ETHER_AI_ANSWER_TOKENS` | Most tokens the language model may write for one answer, thinking included: `0` for no limit, or at least `256`. Overrides and locks the console field. |
| `ETHER_INTRODB_API_KEY`, `ETHER_SKIPDB_API_KEY` | Optional API keys for the matching skip-time providers. |
| `ETHER_PROWLARR_URL`, `ETHER_PROWLARR_API_KEY` | Prowlarr HTTP(S) base URL and API key for discovery and sync. |
| `ETHER_PORT`, `ETHER_CONSOLE_PORT` | Main server port and dedicated owner-console port. Each takes a port from 1 to 65535. |
| `ETHER_OWNER_CONTACT` | JSON for General → Contact, for example `{"email":"owner@example.com","note":"Ask me for help signing in."}`. Accepts `email`, `discord`, `whatsapp`, `telegram`, `otherUrl`, `otherLabel`, and `note`. Replaces and locks the whole card; `{}` hides it. These details are public, including before sign-in. |
| `ETHER_OUTBOUND_PROXY` | HTTP, HTTPS, or SOCKS5 proxy address for Ether's selective outbound routes. May include credentials; use the file variable for mounted secrets. |
| `ETHER_OUTBOUND_PROXY_FILE` | Path to a file containing one proxy URL, including optional credentials. A direct `ETHER_OUTBOUND_PROXY` value takes precedence. |
| `ETHER_OUTBOUND_PROXY_ROUTES` | Comma-separated routes controlled by the operator: `indexers`, `stremio`, `livetv`, `debrid`, `usenet`, `metadata`, `extras`, and `plextv`. Unlisted routes stay direct. |
| `ETHER_OUTBOUND_PROXY_RULES` | Comma-separated `host=proxyURL` or `host=direct` rules. A leading dot includes the domain and its subdomains. Each proxy URL may contain credentials. |
| `ETHER_OUTBOUND_PROXY_RULES_FILE` | Path to a mounted file containing the same rules, separated by commas or newlines. A non-empty `ETHER_OUTBOUND_PROXY_RULES` takes precedence. |
| `ETHER_RELEASE_BLOCKLIST_URLS` | Up to eight Usenet release blocklist URLs separated by commas or newlines. Overrides and locks the console's URL field. |
| `ETHER_RELEASE_HEALTH_HUB_URL` | Base URL for an optional Usenet release health hub. Overrides and locks the URL field. |
| `ETHER_USENET_SERVE_ARTICLE_PREFIX` | `true` or `false`. Overrides and locks the Usenet page's early article start setting (`usenet.serveArticlePrefix`). |
| `ETHER_REAL_DEBRID_SKIP_ADD_NAMES` | Comma- or newline-separated release name fragments (up to 32 entries of 64 characters) that skip Real-Debrid adds (`debrid.realDebridSkipAddNames`). Overrides and locks the console field. |
| `ETHER_RELEASE_HEALTH_DEFAULTS` | Comma-separated release-health switches to enable before the owner sets a preference. Accepts `lookup`, `report`, and `playEvents`. |

### Default AI provider

Operators can pre-configure a default OpenAI-compatible language model for new
instances without locking the owner out of changing or disabling it:

| Variable | Setting |
| --- | --- |
| `ETHER_AI_BASE_URL` | Base URL of an OpenAI-compatible endpoint (`http://` or `https://`). Required together with `ETHER_AI_MODEL`. |
| `ETHER_AI_API_KEY` | Optional API key for the endpoint. Takes precedence over `ETHER_AI_API_KEY_FILE`. Leave unset if the endpoint authenticates via pod or host identity. |
| `ETHER_AI_API_KEY_FILE` | Path to a file containing the API key (trimmed of surrounding whitespace). |
| `ETHER_AI_MODEL` | Model name sent to the endpoint. Required together with `ETHER_AI_BASE_URL`. |

When `ETHER_AI_BASE_URL` and `ETHER_AI_MODEL` are valid, Ether enables the
default once for an instance whose AI settings have never been changed and shows
it as **Built in** under **Integrations › Language model**. The URL, key and
model stay out of `config.json`, and any key supplied through `ETHER_AI_API_KEY`
or `ETHER_AI_API_KEY_FILE` is redacted from support bundles. If the owner later
switches AI off, chooses another provider or clears the fields, Ether records
that choice in its configuration so it persists across restarts and backup
restores.

#### Metadata endpoint overrides

Use `ETHER_TMDB_BASE_URL`, `ETHER_TVDB_BASE_URL`, `ETHER_MDBLIST_BASE_URL`, and
`ETHER_CINEMETA_URL` to route metadata requests through an internal cache or
proxy (for example `http://metadata-proxy.internal/tmdb/3`). Each URL must use
`http://` or `https://` with a non-empty host and no embedded credentials, query
string, or fragment; trailing slashes are trimmed automatically. Invalid values
are logged at startup and ignored so Ether falls back to the built-in upstream
URL. Active overrides are displayed in **Integrations** and reported on
`/ether/api/metadata/sources`.

If Ether also runs with an outbound proxy (`HTTP_PROXY` / `HTTPS_PROXY` or
**How Ether reaches the internet**), add internal proxy hosts or suffixes to
`NO_PROXY` or `outbound.bypass` so in-cluster metadata requests connect
directly.

#### Pre-seeded web clients (`ETHER_CLIENTS_DIR`)

By default Ether downloads and stores Vela and Jellyfin Web under
`<data dir>/clients`. Set `ETHER_CLIENTS_DIR` to point at a separate directory
or a read-only pre-seeded volume:

- **Vela:** `<ETHER_CLIENTS_DIR>/vela/index.html` (and optionally
  `<ETHER_CLIENTS_DIR>/vela/version.json`, e.g. `{"version":"0.1.42"}`).
- **Jellyfin Web:** `<ETHER_CLIENTS_DIR>/jellyfin-web/<version>/index.html`
  together with the `<ETHER_CLIENTS_DIR>/jellyfin-web/version-<version>.sha256`
  marker (matching Ether's pinned Jellyfin Web version).

When `ETHER_CLIENTS_DIR` is writable, Ether serves from it and installs client
updates there instead of `<data dir>/clients`. When the directory is mounted
read-only (or not writable by the Ether process), Ether serves the pre-seeded
assets directly, never writes client files under `/config`, disables Vela update
checks, installs, and rollbacks (`403 managed_by_environment`), and disables
automatic Jellyfin Web downloads. If an enabled web client is missing from a
read-only directory, Ether logs a startup warning, reports it on
`/ether/api/status/clients` and the Overview health checklist, and marks it in
**Apps**. Native Jellyfin apps continue to work even when Jellyfin Web is
absent.

## From a tarball/zip (any OS)

Release archives contain `ether`, the tray (Linux/Windows), `ffmpeg` and
`ffprobe` (must stay next to the `ether` binary; that is where it looks
first). Unpack anywhere, then either run `./ether` directly or register
the service:

```sh
sudo ./ether service install   # systemd / launchd / Windows SCM
sudo ./ether service start
./ether service status
```

`ETHER_DATA_DIR` (or `--data-dir`, which `ether service install
--data-dir DIR` bakes into the service) overrides the data directory
(defaults: `/var/lib/ether` as root on Linux,
`~/Library/Application Support/Ether` on macOS, `%ProgramData%\Ether`
on Windows). Logs are written to `<data dir>/logs/ether.log` (rotated)
and fatal crash traces to `<data dir>/logs/crash.log`. Logs and crash reports
that Jellyfin apps send to the server are kept there too, as
`clientlog-<app>-<UTC time>.log`: the newest 20, at most 10 MiB together and
30 days old. Ether masks the credentials it recognises before saving them.

On Linux, burned-in text subtitles (Plex Web asks for its ASS tracks to
be burned) need fontconfig and at least one font. Without them the burned
cues are blank. Desktop installs already have both; on a headless host,
install them: `sudo apt install fontconfig fonts-dejavu-core`
(Debian/Ubuntu) or `sudo dnf install fontconfig dejavu-sans-fonts`
(Fedora/RHEL). The Docker image and the .deb/.rpm packages bring them in
already.

## Remote access / port forwarding

Ether's main listener defaults to **TCP 32400**. Other frontends can have
their own listeners; **General › How apps connect** lists every
enabled app's port, local address and remote address. The following
discovery and address-publication instructions apply to the **Plex frontend**
for remote access outside your LAN:

- Easiest: turn on *Allow remote access* under **Apps › Plex › Remote access**;
  Ether asks your router for a UPnP mapping and publishes the address to
  plex.tv, for Plex clients. UPnP is under *More options* there.
- Manual: forward one external TCP port (e.g. 32400) to the Ether host's
  32400, then set that public port under **Apps › Away from home ›
  More options**.
- Beside another Plex Media Server on the same Plex account and public IP:
  set a public port other than that server's (e.g. 32450), even with remote
  access off. plex.tv pairs the registered port with the public IP it sees,
  so two servers registering the same port compete for one address.
- LAN discovery additionally uses UDP 32410–32414 (GDM); only relevant
  inside your network, never forward it.
- Behind a reverse proxy/TLS terminator, keep the path and `X-Plex-*`
  headers intact and point *Custom server URLs* (or *Public host name* on
  port 443 with *Secure connections* set to *Required*) at your `https://`
  domain; Ether publishes that HTTPS endpoint directly to plex.tv without
  requiring a `plex.direct` certificate.
  A reverse proxy must set `X-Forwarded-For` to the connecting client's
  address (or append it to the existing chain) and set `X-Forwarded-Proto`.
  If using `X-Real-IP` instead, overwrite it and remove incoming
  `X-Forwarded-For`. Never pass client-supplied forwarding headers unchanged.
  Ether trusts forwarding headers from loopback peers (`127.0.0.1`, `::1`)
  by default. If your reverse proxy runs on another host or container
  network (for example Caddy, Nginx, or Traefik on another LAN machine),
  add its IP address or CIDR range under **Apps › Overview › Away from home ›
  Reverse proxy** (`server.trustedProxyCIDRs` in `config.json`); Ether then
  resolves the real client IP and treats public hops in the trusted suffix
  as remote by default for sessions, activity, quality profiles, and playback
  restrictions.
  When the proxy owns the instance's only public address, set
  `ETHER_PUBLIC_URL` to it instead of filling in the address settings, for
  example `ETHER_PUBLIC_URL=https://alice.example.com:443`. Ether then
  publishes only that URL to plex.tv — no LAN or pod addresses, no UPnP
  port mapping and no public-IP probing — and uses it wherever Ether
  builds a public link (invites, the viewer portal, app addresses). With
  an `https://` URL the proxy provides TLS, so Ether requests no
  `plex.direct` certificate. The saved *Custom server URLs*, *Public host
  name*, *Public port*, *Allow remote access* and UPnP settings are
  replaced while the variable is set: **Apps › Overview › Away from home**
  and **Apps › Plex › Remote access** show the environment value as
  read-only, and writes to those settings are refused. The MCP endpoint
  also accepts the public URL's host name (and the hosts of saved custom
  and published addresses), so MCP works through the proxy; other host
  names are still rejected. A value that is not a valid `http://` or
  `https://` server URL publishes nothing rather than falling back to the
  saved addresses. Unset the variable and restart to go back to the saved
  settings.
  In a container or Kubernetes deployment you can set the list with the
  `ETHER_TRUSTED_PROXIES` environment variable instead, for example
  `ETHER_TRUSTED_PROXIES=10.42.0.0/16` for Traefik's pod network or
  `ETHER_TRUSTED_PROXIES=traefik` for a Compose service. Entries are
  separated by commas or spaces. When set, it replaces the saved list
  (including during recovery), is never written to `config.json`, and the
  console shows its valid entries in place of the field. Invalid entries are
  ignored, with their positions reported at startup. Unset it to go back to
  the saved list.
  The owner console at `/ether/` answers only your home network and VPN
  (including Tailscale) by default, wherever the proxy runs. To reach it
  through your domain, turn on **General › Server address ›
  Open this console from outside your network** and sign in as the owner.

#### Require reverse proxy sign-in for the owner console

Set `ETHER_PROXY_AUTH_HEADER` to a dedicated header such as
`X-Ether-Console-Key` and set `ETHER_PROXY_AUTH_SECRET_FILE` to the mounted
file holding a high-entropy secret. `ETHER_PROXY_AUTH_SECRET` also works
when the file variable is unset. A missing, unreadable, or empty configured
file blocks owner console access. Ether reports the error at startup. Restart
Ether after changing the header or secret. Unset all three proxy authentication
variables to disable this mode.

List the proxy's actual connecting addresses in `ETHER_TRUSTED_PROXIES` or
`server.trustedProxyCIDRs`. Include loopback explicitly if the proxy connects
from loopback. Use only addresses from which you trust requests carrying the
secret. Configure the proxy to remove the incoming header on every route and
set it to the secret only after its owner sign-in succeeds. Keep the secret
server-side and use HTTPS for browsers.

Ether requires both the trusted connecting peer and the secret for the owner
console and all first-run setup, including direct LAN access. The viewer
portal at `/ether/me`, its `/ether/api/me` routes, bootstrap, shared assets,
and favicon remain available for Ether viewer sign-in. After setup, a valid
owner API credential such as `X-Ether-Admin-Token` can call the API without the
proxy header. The browser console still requires the proxy and Ether owner
sign-ins. In this mode the **Open this console from outside your network**
setting (`server.allowRemoteConsole`) is inapplicable and console writes to
change it are rejected.

#### Complete first-run setup remotely

Open `https://your-server.example/ether/` and enter the code from
`setup-code.txt` in Ether's data directory. The startup log reports the file
path. On Unix, Ether writes the file with permissions `0600`. On Windows,
restrict access to the data directory using its ACL. You can also open
`https://your-server.example/ether/?setup=<code>` to submit it automatically.
Enter the code manually to keep it out of browser history and infrastructure
logs that record full URLs. Use HTTPS for remote setup.
The code is regenerated at startup on a fresh server unless you pin it with
`ETHER_SETUP_TOKEN`. Generate a pin with `openssl rand -hex 16`. A pin must
have at least 24 characters and use at least two groups among letters, digits,
and symbols or punctuation. An invalid pin disables code redemption and logs
an error at startup. Correct or unset the value and restart Ether.

Ether accepts up to 30 attempts per minute per connecting address. Requests
through the same proxy share that limit. After 100 failed attempts across
all addresses within an hour, Ether logs a warning and refuses further
redemption until the window ends. Code-free LAN and proxy-auth setup remain
available.

Setup on the local network using a local hostname or IP still opens without
a code. A LAN-side proxy or NAT that hides the client address can make a
remote request appear local. For public reverse proxies, enable proxy
authentication or ensure the proxy passes the real client address and
overwrites client-supplied forwarding headers. Ether requires a forwarded
client address from explicitly configured proxies for code-free setup.
Keep direct backend access restricted to trusted networks. With reverse proxy
authentication configured, the trusted proxy header admits setup and Ether
does not issue a setup code. Finishing setup closes code access and removes
the file. The remote-console setting or proxy policy then determines where
you can open the owner console. For ongoing remote
access without a proxy, set `server.allowRemoteConsole` in `config.json`
before starting Ether or enable it from the local console.

If Ether runs off-site, open **Apps › Overview › Away from home › Home
networks** (`server.homeNetworks` in `config.json`) to apply home playback
settings to viewers on your home connection. Enter a specific public IP,
your exact subnet (for example your delegated IPv6 CIDR), or a fully
qualified dynamic DNS name. Ether checks the name’s IPv4 and IPv6 records
regularly. After your address changes, playback may count as away until DNS
updates and Ether refreshes its answer. Behind a reverse proxy, Ether uses
the client address resolved through the trusted-proxy configuration.

Matches use home quality and skip the remote bitrate cap and upload budget.
The setting is per server in a cluster. The owner console, MCP, and
LAN-only discovery continue to use the server’s own LAN rules.

### The TV is at home but the stream says Remote

Open **Activity**, select the stream and look under **Network**. Compare
the source address with the TV’s address and your router’s public address.
Keep the full addresses private. **Direct play** means the player can use
the original file. It can work over either a local or a remote connection.

If the TV and Ether are on the same network, check which connection the
app uses. Some apps, including Zuno, can connect through either Plex or
Jellyfin.

- **Plex** tries the addresses Ether advertises. In Docker bridge mode,
  check that the list includes the host’s LAN address and published port.
  A container address might work inside Docker and be unreachable from
  the TV. For a secure connection, check that the local `plex.direct`
  name resolves to the host’s LAN address on the TV’s network.
- **Jellyfin** clients can keep using the server URL saved at sign-in.
  If that name points to a public proxy, check whether the same name
  can resolve to a local endpoint at home with a matching certificate.

Start a new stream and check **Network** again. A public source address
alone cannot tell you whether the router kept traffic inside the house.
Changing **Home networks** affects playback limits. It does not change
the route the TV takes to reach Ether.

### Dedicated ports for Vela and the owner console

If Ether's main port (`32400` by default) is forwarded directly to the internet
for Plex, you can put **Vela** and the **owner console (`/ether`)** on separate
ports so your reverse proxy can front each with its own HTTPS subdomain and
neither is exposed on the Plex port:

- **Vela dedicated port:** open **Apps › Vela › Port**, turn on *Dedicated
  port* (default **TCP 8098**), and optionally turn off *Serve `/vela` on
  Ether's main port* so Vela is no longer reachable through the Plex port. Point
  your reverse proxy (for example `https://vela.example.com`) at `http://ETHER_HOST:8098`
  and add `https://vela.example.com` under **Apps › Vela › Published addresses**
  so pairing links, QR codes, the viewer portal, and PWA manifests use it.
- **Owner console dedicated port:** open **General › Owner console
  port** (or set `ETHER_CONSOLE_PORT`, for example `8099`), turn on *Dedicated
  console port*, and optionally turn off *Serve `/ether` on Ether's main port*.
  Point your reverse proxy (for example `https://ether-admin.example.com`) at
  `http://ETHER_HOST:8099`.
  - Home-network/VPN protection and the **Open this console from outside your
    network** switch continue to apply on whichever port serves `/ether`.
  - If the dedicated console port ever fails to bind (for example another
    service already holds that port), Ether logs a warning and automatically
    falls back to serving `/ether` and its recovery page on the main port so you
    are never locked out.

### HTTPS for Stremio addons

Stremio apps require an **`https://`** addon URL unless you are connecting to
`http://127.0.0.1` on the same machine. To install the Stremio addon from
`/ether/me` on other devices:

- **When Plex is claimed and enabled:** Ether automatically obtains a
  `*.plex.direct` TLS certificate and `/ether/me` builds the Stremio install
  link with that `https://` address.
- **With Tailscale:** enable HTTPS in your tailnet and run
  `tailscale serve --bg 32400`, then open `/ether/me` over your
  `https://<machine>.<tailnet>.ts.net` address.
- **With a reverse proxy:** terminate TLS in Caddy, Nginx, Traefik, or
  Cloudflare Tunnel in front of port `32400` and open `/ether/me` over that
  `https://` domain.

## How Ether reaches the internet

Ether can send indexers, Stremio addons, plugins, Live TV/IPTV, debrid, Usenet,
metadata, extras, and Plex account services through one proxy on this computer.
Plex client/media traffic, updates, UPnP, and remote access stay on the normal
connection. The setting is off until you turn it on, under
**General › How Ether reaches the internet**. Enter one proxy address,
or pick a layout from **Common setups**, then choose **Test connection**. A
username and password, under **More options**, are stored with Ether's other
secrets and are not put in the address.

Live TV/IPTV follows the **Stremio addons, plugins and Live TV/IPTV** option
under **More options**. This includes M3U and Xtream playlists, guide data,
live streams, and Xtream movies and series. Ether relays provider traffic,
including ffmpeg and ffprobe inputs, so TV apps need no VPN app. Virtual
channels playing your local library and Plex stay on the normal connection.
Private provider addresses and names listed as local also stay direct.

Two layouts are common:

1. **Split tunnel.** Ether stays on the host network so Plex discovery and
   remote access keep working. A VPN container publishes a proxy for source
   traffic, including IPTV. Gluetun's HTTP proxy listens on port 8888 when `HTTPPROXY=on`. From a host-network
   Ether process that address is `http://127.0.0.1:8888`, because Docker DNS
   names are not visible there. On a shared Docker network it is
   `http://gluetun:8888`. SOCKS on port 1080 is only useful if you enabled a
   SOCKS proxy yourself; gluetun does not publish one by default.
2. **Whole stack in the VPN network.** Leave Ether's proxy off. Publish
   Ether's ports on the VPN container, and point remote access at the VPN
   address. Do not also turn Ether's proxy on.

Indexer names are looked up on this computer. If the ISP's DNS sinks those
names, point this computer's resolver at the VPN. `ALL_PROXY` is ignored.
`HTTP_PROXY` and `HTTPS_PROXY` apply only while Ether's own proxy setting is
off. While it is on, a routed call that cannot reach the proxy fails; Ether
does not dial that call directly.

Hosted deployments can set the same address and routes with
`ETHER_OUTBOUND_PROXY` (or `ETHER_OUTBOUND_PROXY_FILE` for a URL containing
credentials) and `ETHER_OUTBOUND_PROXY_ROUTES`. Those fields become read-only
in the console. For example, a local Cloudflare WARP proxy used only for
plex.tv account and server-control calls is:

```yaml
environment:
  ETHER_OUTBOUND_PROXY: http://127.0.0.1:40000
  ETHER_OUTBOUND_PROXY_ROUTES: plextv
```

The `plextv` route includes PIN sign-in, claim, registration and publication,
resources, presence, friends/shares and access tokens, and plex.direct
certificate issuance. It never includes debrid or Usenet traffic, stream
relays, or requests served by Ether's Plex frontend. **Test connection** shows
the public address plex.tv account calls use when this route is enabled.

Under **General › How Ether reaches the internet › Proxy rules**, choose a separate
connection for a hostname. A host rule overrides the request's route even
when the route proxy is off. Use an exact hostname or a leading dot
(`.example.com` matches `example.com` and its subdomains). An exact match wins,
then the longest matching domain. Use `direct` to bypass the route proxy.
Unmatched hosts keep their usual connection. HTTP redirects are checked
again by Ether’s HTTP clients, and private-network protections still apply.
External tools such as yt-dlp and FFmpeg use the proxy selected for their
input URL when they manage their own requests.

Rule proxy URLs use `http://`, `https://`, or `socks5://` with an explicit
port. Percent-encode delimiter characters in credentials, such as a comma
as `%2C`. A mounted rules file accepts the same format with commas or
newlines between rules. Rules supplied by the environment are read-only
in the console. The console masks credentials in both saved and locked
rules. A source's **Connection** control edits the same hostname rule.


```yaml
services:
  gluetun:
    image: qmcgaw/gluetun
    cap_add:
      - NET_ADMIN
    devices:
      - /dev/net/tun:/dev/net/tun
    environment:
      - VPN_SERVICE_PROVIDER=custom
      - VPN_TYPE=openvpn
      - HTTPPROXY=on
    ports:
      - 8888:8888/tcp
      - 32400:32400/tcp
  ether:
    image: ghcr.io/braedonsaunders/ether:latest
    network_mode: host
```

Use the published proxy address in Ether. Do not set
`network_mode: service:gluetun` on Ether when Plex remote access has to stay
on your home address. Publish Ether's own port on gluetun only for the
whole-stack layout, and then leave Ether's proxy off.

## Running a cluster

A cluster is two or more Ether servers ("nodes") on one network that share a
PostgreSQL database and appear in Plex as a single server. Viewers can be
served by any node; if one stops, their apps carry on through the others. A
single server needs none of this: it keeps everything in its own SQLite
database.

The **Cluster** page in the web UI (under *Server*) shows whether a server is
standalone or a node, guides cluster creation and joining, and manages nodes
and one-time join tokens. No terminal commands are required for setup.

### What you need

- **PostgreSQL 14 or newer**. A dedicated, empty database for Ether is recommended.
  Any collation works; Ether sorts text the same way as on a single server
  whatever the database was created with:

  ```sql
  CREATE DATABASE ether;
  ```

- **A database that stays up.** Ether does not install, replicate or fail over
  PostgreSQL; if the database goes away, so does the cluster's shared state.
  Run it highly available yourself, for example with Patroni, CloudNativePG
  on Kubernetes, or a managed PostgreSQL service. Ether tolerates brief
  database outages without ending streams, but not long ones.
- **Nodes on the same LAN.** Every node must reach the database (allow it
  through the firewall). Ether defaults to `sslmode=verify-full`, which checks
  the certificate and hostname. Use a trusted CA certificate on PostgreSQL;
  only select `require` (no identity verification) or `disable` (plaintext)
  deliberately for a controlled deployment.
- **A port forward per node** for remote access: each node needs its own
  external port (for example 32400 to the first node, 32401 to the second),
  or UPnP. Set the public port on each node under **Apps › Away from home**.
- **One public IP for providers.** Debrid services may flag one account used
  from several addresses at once. Keep every node behind the same internet
  connection. The Cluster page warns when the address nodes use for indexers,
  debrid and Usenet differs. Set the same proxy on every node under
  **General › How Ether reaches the internet**. Usenet uses SOCKS5 or
  an HTTP CONNECT tunnel, and the provider certificate is still checked.
  A proxy that is down fails the connection; Ether does not fall back to a
  direct address. Plex, updates and the router stay on the normal connection.

### Budget PostgreSQL connections

Each open Ether store can use up to 25 PostgreSQL connections. That includes 12
general, 4 catalogue, 4 background, 4 session-lock and 1 worker-lock. Size the budget
for the largest number of nodes that can be running together, including any
extra instances during a deployment. Four active nodes can use up to 100
connections, or 125 with one replacement running before the old node exits.
These are pool limits. Idle nodes generally use fewer connections.

Compare that demand with `max_connections` after subtracting
`superuser_reserved_connections`, `reserved_connections` where configured,
and space for other applications, monitoring and operator sessions. If the
budget is tight, update one node at a time and wait for the old instance to
exit before starting its replacement. For Kubernetes, count replicas across
all enabled role pools.
[PostgreSQL connection settings](https://www.postgresql.org/docs/18/runtime-config-connection.html).

### Start a cluster from an existing server

1. Finish this server's normal setup, then open **Cluster** and choose
   **Create cluster**.
2. Enter the empty database's host, port, name, user, password and TLS setting.
   Choose **Test connection and continue**. Ether checks connectivity, the
   PostgreSQL version and that the schema is empty without modifying it.
3. Review the migration plan and choose **Create cluster and restart**.
   Stop active streams first. Ether creates a portable backup, shuts down its
   writers, copies its SQLite data into PostgreSQL and restarts automatically.
4. The page reconnects and shows this node in the cluster. Viewers, history,
   playlists and Plex sign-in come along; Plex apps see the same server.

The original SQLite database remains in the data directory. If applying the
change fails, Ether restores the previous local settings and credential key
and reopens the manager with an error. An unsuccessful migration can leave data
in the destination database; use a fresh empty database before retrying creation.

A deployment with `ETHER_DATABASE_URL` set controls the database through its
environment, so guided database changes are disabled there. Existing cluster
management remains available. New container nodes can omit that override and
use the join wizard to save the database connection securely in their local
configuration.

### Add a node

1. On the **Cluster** page of a running node, choose **Create join token**,
   pick its validity (at most an hour), create it and copy the token.
2. Install and open Ether on the new machine. Choose **Join a cluster instead**
   from initial setup, or open **Cluster › Join cluster**.
3. Paste the token. If this server was already configured, explicitly confirm
   replacing its identity and shared settings. Its existing history is backed
   up and is not merged into the cluster. An optional database URL override
   lets this node use a different address for PostgreSQL.
4. Choose **Test connection and continue**, review the plan, then choose
   **Join cluster and restart**. Ether backs up the local server, adopts the
   cluster's credentials and settings and restarts automatically. Sign in as
   the cluster owner if prompted.
5. Set this node's remote-access port forward if needed. It appears in the
   cluster membership list within a few seconds.

The token is shown once and is a secret: it carries the database password and
credential key. Use it promptly and do not paste it into chats or tickets.
Checking the connection does not consume it. A successful join consumes it;
a failed join may require a fresh token. Unused tokens can be revoked from
the Cluster page. Expiration, use and revocation only prevent Ether enrollment;
they do not invalidate the embedded database password or credential key. A
saved copy stays sensitive afterward. If a token leaks, rotate the database
password on every node and any stored provider or Plex credentials the
recipient could have read. Revocation alone does not contain that exposure.

The `ether cluster init`, `token` and `join` commands remain available for
scripted deployments; the web flow performs their operations automatically.

### Transcode offload and internal certificates

Full-server nodes can optionally offload hardware video transcodes to another
node in the cluster when **Accept remote transcodes** is enabled on at least one
node. While the switch is off on every node, Ether does not create an internal
certificate authority, bind a private listener, or advertise an internal
address.

Once at least one node enables remote transcodes, Ether creates a cluster
certificate authority (`cluster_private_ca`) in PostgreSQL, sealed with the
cluster credential key (`ETHER_CREDENTIAL_KEY`), and issues 12-hour mutual-TLS
leaf certificates verified against live PostgreSQL node membership. The CA
certificate lasts 90 days and renews automatically with dual-root rollover when
fewer than 30 days remain. Rotating the cluster credential key rotates the CA
immediately and invalidates previously issued leaf certificates. Because the CA
key is sealed by the cluster credential key stored in PostgreSQL, any compromise
of PostgreSQL together with the credential key (including a leaked join token)
allows an attacker to impersonate a cluster node until both the database
password and credential key are rotated. Operators who require an external CA
private key kept outside PostgreSQL can configure an explicit deployment file
via `ETHER_DEPLOYMENT_FILE`.

Each node binds its private mTLS listener only to its chosen private IP address
(honoring `server.bindAddress`) and never on wildcard interfaces. If a node's
public listener is bound to loopback (`127.0.0.1` or `::1`), set an explicit
`server.internalAddress` before enabling remote transcodes. In containers or
firewalled networks, set `server.privatePort` (or `ETHER_PRIVATE_PORT`) to pin
the private listener port instead of using an ephemeral port.

### Manage nodes

**Manage this node** changes its relative provider capacity weight and pauses
or resumes new streams. Pausing preserves existing playback, removes the node
from published connections and hands scheduled work to another available node.
It resumes after a restart. Pausing the only available node prevents new playback
until it is resumed. A rolling update owns its maintenance state while draining.

Use **Open manager** beside another node to manage that machine's local settings.
Owner credentials are not forwarded between nodes; sign in there if needed.
The **Updates** page handles software updates. The first upgrade onto multi-app support requires
a maintenance outage: stop and fence every old database writer, upgrade all
nodes, then serve traffic. Follow the [mandatory upgrade
runbook](acceptance/upgrade.md); this transition is not a mixed-version
rolling upgrade.

### Settings: shared and per node

Almost everything is shared: providers, indexers, metadata keys, policies,
viewers, the server identity and plex.tv sign-in, the update channel. Change
it on any node and the others follow within 30 seconds.

Each node keeps its own port, private offload port (`server.privatePort` / `ETHER_PRIVATE_PORT`) and listen address, log level, cache location
and size, transcoding hardware, ffmpeg paths and transcode limit, public
port/host and UPnP for its port forward, custom certificate file paths, the
database URL and its node weight. Edit these on that node's own pages (or in
its `config.json`). A node's `config.json` also keeps a copy of the shared
settings, which is replaced from the database at every start.

### Node weight

Usenet connection counts, debrid API limits and TMDB request rates are
account-wide, so the live nodes divide them between them; the provider pages
show each node's part ("this node: 7 of 20 connections"). When a node leaves,
its share returns to the others within about 30 seconds.

There is nothing extra to configure. Enter each provider's connection limit
once, as you would for a single server, and the cluster divides it. Every live
node gets at least one connection per provider. The warm connections a node
keeps open for fast starts count towards its own share and never exceed it.
Debrid API calls (adding torrents, creating links) are limited per account and
divided in the same way. The number of connections a node uses to read one
debrid file is a per-node setting and is not divided: it only changes how
quickly a single stream fills. Indexer daily limits are counted in the shared
database, so together the nodes never exceed an indexer's quota.

To give a node a larger share, raise its **Node weight** on that node's **General** page (`server.clusterWeight` in its `config.json`). A node at `2`
gets twice the share of a node at the default of `1`. Weights are listed on
the Cluster page.

### Using PostgreSQL on one machine

**Choosing it during setup.** The setup wizard's **Database** step comes
right after the owner account. **Built-in (recommended)** keeps the SQLite
database in the data folder and needs nothing else. Choose **PostgreSQL** if
you expect a very large library or plan a cluster later. Enter the same
connection details as for a cluster (host, port, database, user, password and
encryption) and choose **Test connection**. The test checks the version
(PostgreSQL 14 or later), that the schema is empty, and that the user can
create tables and use `pg_trgm`. **Move to PostgreSQL** then runs the same
move as below, and the SQLite file stays in the data folder. Ether copies the
owner account and the choices made so far, restarts on PostgreSQL within
seconds, and the wizard continues where it was. If the switch fails, Ether
stays on SQLite and the step says what to fix. A server started with
`ETHER_DATABASE_URL` shows that database as set by the environment and has
nothing to choose. After setup, use **Maintenance › Database** instead.

**Moving later.** In **Maintenance › Database**, check the current database
and choose **Move to PostgreSQL** to move a SQLite installation. Provide an empty database on
PostgreSQL 14 or later and test the connection. Ether copies and checks the
data while it keeps working, and switches to PostgreSQL at the end; apps wait
a few seconds for that. After an update of Ether, the move is available once
the update has finished. If
the move fails before Ether is ready, Ether resumes on SQLite and shows where
the move stopped. Use a fresh empty destination if the failed attempt already
prepared its schema.

**The way back.** The move leaves your SQLite database in the data folder
(`ether.db`), complete up to the switch, and Ether doesn't touch it again. To
return to it, stop Ether, set `"database": {"driver": "sqlite"}` in
`config.json` and start Ether. If you have set `ETHER_DATABASE_URL` meanwhile,
remove it, because it wins over the file. What was saved on PostgreSQL since
the switch is not in the old database. Once you are sure that you stay on PostgreSQL, you can delete
`ether.db` and, if they are there, `ether.db-wal` and `ether.db-shm`, to free
the space.

Deployments can use `ETHER_DATABASE_URL` to open PostgreSQL directly and
`ETHER_DATABASE_MODE=standalone` to run without cluster membership. Set
`ETHER_DATABASE_MODE=cluster` to select clustering explicitly. Existing
PostgreSQL installations without a mode keep their cluster behavior. The
Database tab shows the effective environment URL with the password masked.
For a standalone PostgreSQL server whose mode is managed in the console,
**Cluster › Add node** uses the existing database and restarts so you can
create a join token.

To return to SQLite with current data, take a fresh backup and restore it
onto a separate Ether installation using SQLite. Check the restored data
before redirecting clients.

### Backups

Scheduled backups run on whichever node leads and are saved on that node.
The backup list on any node shows every node's backups and which node holds
each one; download a backup from the node that holds it. To keep them in one
place, set a **Shared backup folder** under **Maintenance › Backups**: a folder every
node reaches at the same path, such as a network share.

Listing, creating, and downloading snapshots and changing their schedule
require the owner account after setup is complete. In **Maintenance › Backups**, enter
a password of at least 12 characters before downloading. Downloads use the
encrypted `.etherbackup` format. Ether does not store the password.

Restore from **Maintenance › Backups**: choose **Restore** on a snapshot, or
upload a downloaded file with the same password. Ether first checks the
backup (password, checksums, database) into `<data directory>/restored-<timestamp>`
and shows what will change and who is watching. On a standalone server,
**Restore and restart** then does the rest: on the next start, before the
settings or database are opened, the current `config.json`, `.credentials-key`
and `ether.db` (with its `-wal`/`-shm` files) move into
`<data directory>/rollbacks/restore-<timestamp>/` and the backup takes their
place. A failure at any point, including a crash part way through, puts the
original files back. The Backups page then shows a report (what was restored,
from when, the database integrity check, and the rollback folder) with
**Undo restore**, which puts the rollback folder back the same way. The three
newest rollback folders are kept. A cluster's PostgreSQL backup restored on a
standalone server is imported into its own database; the server stays
standalone.

A cluster node never replaces the shared PostgreSQL database by itself. The
backup is checked and staged, and the console guides you: stop every node,
create an empty PostgreSQL database, start one node with `ETHER_DATABASE_URL`
pointing at it and `ETHER_DATA_DIR` set to the staged folder (the logical dump
is imported on first start), then point the other nodes at the new database.

### Restarting from the console

**Maintenance › Restart Ether** (and the restart prompts after storage
changes) restarts the server without a terminal. The console shows who is
watching first and can wait until nobody is. On Linux and macOS, and in a
container or a terminal, Ether replaces itself with a fresh process (the
same PID, so systemd and launchd keep running it without their restart
delay, and a container keeps running whatever its restart policy). A
Windows service exits and the Service Control Manager starts it again after
5 seconds (15 and then 60 seconds when it restarts several times within a
day, the service's recovery actions). The console follows the restart and
reconnects by itself.

### While Ether starts

Ether listens as soon as its data directory is locked, before it opens the
database. Until it is ready, `/ether/` shows what it is doing (waiting for
PostgreSQL, updating the database step by step, restoring a backup) and
`/ether/api/startup-status` reports the same as read-only JSON without
credentials, error text or the database's address; every other request, the Plex API included, gets `503` with
`Retry-After`, and GDM discovery and plex.tv publishing wait. A start that
fails (for example a damaged database or a database that refuses the
connection) stays on that page with what to do and retries by itself; the
data directory stays locked meanwhile.

On a standalone server the page can restore a backup or undo the last
restore. Sign in as the owner first, with:

- the owner's local username and password: Ether keeps a copy of that
  sign-in (its Argon2id hash, never the password) in `owner-recovery.json`
  in the data directory, refreshed at every owner sign-in and password
  change, and otherwise reads the database read-only;
- the Plex account that owns the server;
- or the one-time **recovery code** Ether writes to `recovery-code.txt` in
  the data directory and to its log while it cannot start. It works once,
  and not through a reverse proxy.

Sign-ins are rate limited and only open the restore actions and the
error behind the failure on that page, for 15 minutes. Before setup is finished, the local network needs none.
The recovery code also reaches whatever collects Ether's log: the system
journal under systemd, `docker logs` in a container. Treat those as being as
private as the data directory.

When `config.json` itself cannot be read (or is not a settings file:
empty, `null` or `{}`), Ether treats setup as finished, offers no restore from the page and listens
on `127.0.0.1` only. In a container that loopback address is the
container's own, so the page is unreachable from outside until the settings
are fixed (`docker exec` into the container, or restore `config.json` into
the volume); this is deliberate, so damaged settings never expose the
server more than the owner chose. A partial `config.json` is fine:
whatever it leaves out takes its default, as it does once Ether is running.

A restore counts once the restored server is about to serve. If it cannot
start on the backup (a migration fails, the database is damaged, the
settings don't match), Ether puts the original files back automatically,
starts on them and says so in the report.

### Database integrity

A standalone server checks its SQLite database for damage (`PRAGMA
quick_check`) two minutes after it starts and in the daily maintenance. A
damaged database appears in the console's health checklist with a link to
restore a backup; Ether keeps running so you can.

Encrypted backups can also be uploaded during initial setup through the local
setup interface. Restoring an older unencrypted `.tar.gz` requires an owner
sign-in and explicit plaintext confirmation. Backups containing sealed secrets
must include their credential key.

Scheduled and internal snapshots remain plaintext on disk with restrictive
file permissions; they contain both credentials and the credential key. Protect
the backup directory and any network share accordingly. Encrypting a download
does not encrypt existing snapshots or older downloads.

### When a node fails

Plex apps know every node's address. When a node stops or loses its network,
apps reconnect through another node and playback resumes from the last
reported position, usually after a brief pause. A stream that was cut off
mid-response restarts rather than continuing seamlessly. If the node that
failed was the leader, another node takes over plex.tv publishing and
scheduled work within seconds.

The Cluster page shows a stopped node as offline with when it was last seen.
A cleanly stopped node leaves the list immediately; one that crashed stays
listed as offline for up to a day.

### Remove a node

Stop Ether on it and uninstall it, then delete its data directory (it holds
the cluster's credential key). Its share of provider connections returns to
the other nodes. Revoke any join tokens you no longer need.

**Never copy a node's data directory** to make another node: two nodes with
the same `node.json` would overwrite each other, so the copy refuses to start.
If that happens, stop the copy, delete `node.json` from its data directory and
start it again; it joins as a new node. A node whose credential key does not
match the cluster's also refuses to start; join it with a fresh token.

### Updating a cluster

Nodes update one at a time during the maintenance window, so the others keep
serving viewers while each one restarts. A node rejoins only once its database
changes are compatible with the rest of the cluster. If you update by hand
(for example with your package manager or a new Docker image), do the same:
update and restart one node, wait until it shows as online on the Cluster
page, then move on to the next.

## Updates

Ether checks the signed release feed about every 6 hours (stable or beta
channel, chosen under **Maintenance › Updates**). You can turn update checks
off completely with the **Check for updates** toggle on that page.

**Install updates automatically** is on for new installs (servers set up
before v0.3.6 keep the setting they had; the Updates page suggests turning it
on). With it on, Ether downloads a release early and installs it at a moment
nobody notices:

- inside the maintenance window (default 03:00–06:00 local time), once
  nothing has played, transcoded or streamed Live TV for 10 minutes;
- never while anyone is watching. A server busy through three windows in a
  row installs the next time nobody has watched for 30 minutes;
- right before installing it re-reads the feed, so a release that was pulled
  is never installed, and a download for a pulled release is deleted;
- stable releases roll out over a day: each server waits a share of that day
  picked from a local hash of its server identity (nothing is sent anywhere),
  so a bad release reaches few servers before it can be pulled. Beta releases
  and **Update now** skip the wait;
- a release marked as a security fix skips the rollout and the window and
  installs at the next 10 quiet minutes.

The new version then has to run healthily for 10 minutes; if it crash-loops,
Ether restores the previous binary, skips that release and sends an *Update
rolled back* notification. A successful install shows *Updated to X* on the
Updates page and sends an *Update installed* notification. Clusters update one
node at a time inside the window (see above).

Installs Ether cannot replace by itself show the exact steps on the Updates
page instead: the DMG download on macOS, `docker compose pull` (or Watchtower)
for containers, and the `apt`/`dnf` command for Linux packages. Nothing is
ever installed without a valid Ed25519 signature and SHA-256 match.

Release publishers: `ether-release-sign manifest` writes the staged rollout
(`-rollout-hours`, default 24 for stable and 0 for beta) and `-critical` into
the signed manifest. The release workflow sets `-critical` when the release
notes contain the line `<!-- ether-update: critical -->`.

### Database snapshots before upgrades

When an upgrade brings database migrations, Ether first writes a consistent
copy of a SQLite database (`ether.db.pre-migrate.bak` in the data directory).
It stores the matching `config.json` and credential key, as they were before
the upgrade touched them, in `ether.db.pre-migrate.bak.files/`. The three newest
sets are kept: older ones become `.pre-migrate.bak.1` and `.2`. Everything is
readable only by the server account. To roll back by hand, stop Ether, install
the previous version, and replace `ether.db`, `config.json` and
`.credentials-key` with a set's copies.

Do not start binaries from before the multi-app upgrade against a migrated database. Older
binaries may merely log newer migration versions and continue running; that
behavior does not establish schema or writer compatibility. For that
transition, stop and fence every old writer, upgrade every serving node,
and follow the [upgrade and rollback runbook](acceptance/upgrade.md).
Rollback requires restoring the matching database and configuration backup
with every new writer stopped and fenced.

Not covered: PostgreSQL databases get no pre-upgrade snapshot (use scheduled
backups), and rolling back a release never restores a snapshot automatically,
because that would discard everything written since the upgrade.

### Signed feed freshness

Update feeds carry signed issue and expiry times, valid for 30 days. Ether rejects
expired or undated feeds instead of treating them as proof that no update exists.
The repository's weekly **Refresh signed update feeds** workflow renews the
current release without changing its binaries; it can also be run manually.
Maintainers must keep that workflow enabled and the release signing secrets
configured. A failed freshness check leaves the installed server running.
Check the system clock and the feed publisher's workflow if it occurs.

Feeds use detached `.json.sig` signatures so older Ether clients can verify the
new freshness fields. Custom feed publishers must supply both files and renew
them before expiry with `ether-release-sign renew`; never renew unverified input.

### Stored credentials

Ether seals the credentials it stores, in `config.json` and in the database
(Trakt tokens, notification channels, Live TV sources, built-in indexer
logins, the ratings key), with the credential key `.credentials-key` in the
data directory. Each one is bound to its setting and to where it is sent, so
a credential copied to another setting, or left behind when a host is
changed by editing the files, no longer works. Backups include the key and
restore only with it; keep them private. If the key file is lost while the
database still holds sealed credentials, Ether refuses to start, on every
start, until the original `.credentials-key` is restored.

After updating from a release that stored database credentials in plain
text, Ether converts them once the update is confirmed healthy and, in a
cluster, every node runs the new release. Until then older releases can
still read everything, so an automatic rollback is safe. Going back to an
older release by hand afterwards leaves its stored credentials unusable until
you update again or re-enter them. Backups and database copies made before
the conversion still hold the old plain-text values: re-create backups you
keep and delete old ones you no longer need. Search results Ether caches no
longer contain indexer API keys.

Ether warns at startup when the data directory or the credential key can be
read by other accounts on the machine; it does not change permissions you
chose.

## Troubleshooting

| Message or log line | Cause and fix |
| :--- | :--- |
| `listen tcp :32400: bind: address already in use` | Another server (usually Plex Media Server) is already listening on port `32400`. Set `ETHER_PORT=32450` (or `server.port` in `config.json`) and open `http://localhost:32450/ether/`. |
| `Another server on this computer is using port 8096; Ether still works at http://...:32400/jellyfin` | Existing Jellyfin server holds port `8096`. Connect Jellyfin clients to the `/jellyfin` path on Ether's main port, or pick a free port for Jellyfin under **General › How apps connect**. |
| `Host not found (DNS lookup failed). Check the hostname.` | The Usenet provider or indexer hostname could not be resolved by this machine's DNS resolver. Check the hostname for typos in **Sources › Usenet** or **Sources › Indexers**, or check container DNS settings. |
| `Connection refused. Check the host and port.` / `TLS connection failed. Check the port and TLS setting.` | The provider host is reachable, but the port or TLS toggle does not match the provider's NNTP endpoint (typically `563` or `443` with TLS on, `119` with TLS off). |
| `Login rejected. Check the username and password.` (NNTP `481` / `502`) | The Usenet provider rejected the credentials or account state. Verify the username and password in **Sources › Usenet** and confirm the subscription is active. |
| `Password must be at least 12 characters.` | Local owner and viewer passwords set in setup, **Sign-in methods**, **Viewers**, or the API must be at least 12 characters long. Existing shorter passwords continue to work until changed. |
| Plex Web shows an ASS subtitle track as converted, but no subtitle is drawn (Linux) | libass found no font to burn the cues with. Install `fontconfig` and a font package (`fonts-dejavu-core` on Debian/Ubuntu, `dejavu-sans-fonts` on Fedora/RHEL). The Docker image and the .deb/.rpm packages include them. |
| `Error initializing an internal MFX session: unsupported (-9)` / `Quick Sync is not supported on this Intel graphics generation in this build` | Older Intel graphics (around Gen9, such as UHD 630) require the legacy Media SDK runtime for Quick Sync, whereas the Debian 13 Docker image ships oneVPL. Set **Playback › Streams & transcoding › Hardware acceleration** to **VA-API (Linux)** (`transcode.hwAccel: "vaapi"`) — or **Automatic**, which falls back to VA-API on the same GPU — and save changes (no restart required). |
| `this FFmpeg cannot tone-map` | The stream is HDR and the client requested SDR, but the installed `ffmpeg` lacks `zscale` (`libzimg`), `libplacebo`, and hardware/OpenCL tone-mapping filters. Use Ether's packaged installer/container image or install an `ffmpeg` build with `libzimg`. |
| `credential key is missing or does not match` | `.credentials-key` in the data directory was deleted or belongs to a different server, while `config.json` or `ether.db` still contains sealed secrets. Restore the matching `.credentials-key` from backup, or join a cluster node with a fresh join token. |
| `503 Service Unavailable` / `/ether/` shows the startup recovery page | Ether is still migrating/restoring, or database startup failed. Open `/ether/` directly on the host to view the exact startup error, unlock recovery with the owner password or `recovery-code.txt`, and restore a snapshot. |
| Stremio says `Failed to fetch` or refuses the addon link on LAN | Stremio requires an **`https://`** addon URL on every device except `http://127.0.0.1`. Claim Plex so Ether gets a `*.plex.direct` certificate, enable Tailscale HTTPS, or place Ether behind a TLS reverse proxy, then copy the `https://` addon link from `/ether/me`. |
| Container starts on Windows or macOS Docker Desktop, but `http://localhost:32400/ether/` does not load | `network_mode: host` does not publish ports on Docker Desktop. Remove `network_mode: host` from `docker-compose.yml` and uncomment `ports: ["32400:32400/tcp"]`. |

### Reset a forgotten local owner sign-in

1. Open the running server’s console directly at `http://<server-LAN-IP>:32400/ether/`
   or `http://localhost:32400/ether/` on the server. Use the configured console
   port if it differs. The reset is available only on direct local connections.
2. Select **Forgot your sign-in?**. Read `recovery-code.txt` in Ether’s data
   directory or find the new code in the server log. On a native install, check
   `<data dir>/logs/ether.log` and, for systemd, `journalctl -u ether`. The data
   directory follows `--data-dir` or `ETHER_DATA_DIR`; the Linux package uses
   `/var/lib/ether` by default.
3. Enter the code within 15 minutes. It works once. Ether shows your current
   username, which you may edit, and lets you choose a new password. Saving
   signs you in and preserves your viewers, sources, libraries, and settings.

For the official Docker or Podman image, the data directory is `/config`
inside the container by default. Read the file from the volume or bind mount
you mapped to that path, or use `docker exec <container> cat /config/recovery-code.txt`
(`podman exec` for Podman). The code also appears in `docker logs <container>`
or `podman logs <container>` and in `/config/logs/ether.log`. For rootless Podman
with Quadlet and journald logging, you can also check `journalctl --user -u <unit>.service`.
Use the configured data path if you changed it. Treat the code and server logs as private.

### Recover owner console access from a shell

For offline recovery, or to add a local sign-in to a Plex-only owner, stop Ether and run
`ether owner reset --data-dir DIR` as the service user. For the Linux package:

```sh
sudo systemctl stop ether
sudo -u ether /usr/lib/ether/ether owner reset --data-dir /var/lib/ether
sudo systemctl start ether
```

The command prints a generated password and the local username. Use them to
sign in to the console. Keep the password private. The command keeps an
existing local username or uses `owner` for a Plex-only owner. Pass
`--username NAME` to choose a different name when creating the local sign-in.
The command updates the existing owner and preserves setup, libraries, sources
and viewer data. If the service uses `ETHER_DATABASE_URL`, provide the same
environment setting to the reset command.

See [Hosted Ether](hosting.md) for operator policy and managed deployments.
