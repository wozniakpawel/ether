# Settings API parity

Ether's Console uses the owner API for server settings. Use the same endpoints for
automation so validation, defaults, secret masking, and restart requirements stay
the same. The [live route list](admin-api.md#openapi) follows the features enabled on
the server. All paths below are relative to `/ether/api`.

## Saved settings

`GET /config` returns the saved settings document with the configuration store's
active overlays applied and secrets masked. `PUT /config` accepts a full config
document or the `{"config": {...}}` envelope. Prefer a dedicated endpoint or
`PATCH /config/{section}` for targeted writes. Section writes preserve omitted
top-level fields and replace arrays. If editing a nested object, send its fields
together unless its handler explicitly supports a deeper merge.

| Config fields | Read and write path |
| --- | --- |
| `server`, `plex` | `GET/PATCH /config/server`, `GET/PATCH /config/plex`. Changes to listeners may require a restart. Plex ownership and claiming use `/plex/pin`, `/plex/claim`, and the Plex sign-out action. |
| `frontends`, `frontendPorts` | Use `/frontends` and `/frontends/{id}/settings` or `/enabled`. A frontend's node-local port is read and saved with its frontend settings. Frontend appearance and capability revision counters are server state. |
| `usenet`, `debrid`, `indexers`, `clientIdentity`, `indexerSites` | Use their `/config/{section}` endpoints. Tests, imports and source ordering have dedicated routes. `pluginIndexers` belongs to the unified `/indexer-order` operation. |
| `prowlarr` | `GET/PATCH /config/prowlarr` reads and edits the saved settings. Use `GET/POST /playback/prowlarr` for status and discovery or import. |
| `cache`, `sharedCache` | `GET/PATCH /config/cache` works with the effective policy and stores it in the right scope. The console uses `/cache` for cache operations and `GET/PUT /cache/artwork` for the artwork budget. |
| `posters`, `availability` | Use their `/config/{section}` endpoints. Dedicated artwork and availability operations expose status and perform maintenance. |
| `catalog`, `resolver`, `quality` | Use their `/config/{section}` endpoints. Use the libraries, quality, and releases endpoints for library-scoped rules, previews and imports. |
| `transcode`, `downloads`, `extras`, `markers`, `spike`, `remuxdb` | Use their `/config/{section}` endpoints. Hardware tests are separate from saving a preference. |
| `discMenus` | Use `GET/POST /playback/disc-menus` and the `/playback/disc-menus/java` lifecycle routes. |
| `openSubtitles`, `subdl`, `subsource`, `napisy24`, `napiprojekt`, `subtitles` | Use their `/config/{section}` endpoints. Subtitle search, download and sync are separate operations. |
| `trakt`, `simkl`, `mdblist`, `plexServers`, `llm` | Use their `/config/{section}` endpoints. Account linking and connection tests use the dedicated integration endpoints. |
| `arrIntegrations` | `GET/POST /arr-integrations/`, `PUT/DELETE /arr-integrations/{connection}`. The dedicated read returns masked connection details and the dedicated writes keep account and library behavior intact. |
| `liveTV`, `personalize`, `clients`, `outbound`, `updates`, `telemetry`, `vela` | Use their `/config/{section}` endpoints. The console uses dedicated endpoints for Live TV sources and rules, viewer-level recommendations, outbound routing rules, and app appearance. Telemetry changes take effect at restart. |
| `plugins` | Plugin permissions, settings and runtime limits live under `/plugins`. The full config also covers the signed marketplace location and signing public key. |
| `database` | Reads use masked settings and database status. Use the database setup/migration or cluster setup flows to make changes that affect storage. Start the server with its deployment-provided database URL where applicable. |
| `signInProviders` | `GET/PUT /viewers/sign-in-providers`. The dedicated save checks the viewer templates and administrator roles. |
| `setupComplete` | `GET /setup/status` and `POST /setup/complete` or `/setup/reopen`. |

Settings stored outside the configuration document include libraries and
folders, quality rules scoped to libraries, viewers and administrators, track
preferences, recommendation profiles and layouts, Live TV channels and rules,
notifications, Flows, and plugin settings. These use their resource endpoints
(`/libraries`, `/local-folders`, `/users`, `/viewers`, `/admins`,
`/stream-preferences`, `/livetv`, `/notifications`, `/flows`, and `/plugins`).
Browser state such as the Console display language, theme and sidebar state is
per browser.

The API masks credentials on read. Echoing the mask preserves the stored secret
only when it still belongs to the same entry and destination. A new destination
requires the credential again. Where the Console distinguishes saved, default,
locked, or effective values, automation can read the same status endpoints.

## Environment inputs

`GET /config?include=environment` adds `environmentLocks` (setting path to
variable name) and `sourcesFile` (declared row IDs). The response never echoes
raw environment strings or file contents. The write endpoints edit Ether's saved
settings. A deployment override retains its existing precedence, so changes to
the override itself are made in the service, container, or mounted file that
owns it.

| Variables | Equivalent settings and precedence |
| --- | --- |
| `ETHER_PORT`, `ETHER_CONSOLE_PORT`, `ETHER_MEDIA_DELIVERY`, `ETHER_OWNER_CONTACT`, `ETHER_TRUSTED_PROXIES` | Config section `server`. The trusted proxy override is applied to forwarding checks and the saved list is retained underneath it. |
| `ETHER_LOG_LEVEL` | `server.logLevel` is the saved fallback. A CLI flag or environment variable can supply the startup level. The console can change the saved level while running. |
| `ETHER_PUBLIC_URL`, `ETHER_PUBLISHED_ADDRESSES`, `ETHER_PLEX_LAN_VIEWER_ID`, `ETHER_PLEX_SHOW_UNWATCHED_EPISODE_COUNTS` | `plex`, frontend settings, and server connection status. The saved address list can be changed for use when the public URL override is removed. |
| `ETHER_JELLYFIN_CUSTOM_CSS`, `ETHER_JELLYFIN_WEB_THEME` | Jellyfin frontend settings. |
| `ETHER_MAINTENANCE_START`, `ETHER_MAINTENANCE_END` | `config/updates` maintenance hours. |
| `ETHER_PLEX_MEDIA_DIR` | `transcode.plexMediaDir`. The Media folder of a Plex server that indexes the same files, mounted read-only. Local files use the seek previews stored there. |
| `ETHER_SEEK_PREVIEWS`, `ETHER_PREFER_DIRECT_VERSIONS` | `transcode.seekPreviews` and `resolver.preferDirectVersions`. |
| `ETHER_USENET_STAGED_HEALTH`, `ETHER_USENET_SERVE_ARTICLE_PREFIX`, `ETHER_RELEASE_BLOCKLIST_URLS`, `ETHER_RELEASE_HEALTH_HUB_URL`, `ETHER_RELEASE_HEALTH_DEFAULTS` | `config/usenet` includes release health configuration and a separate environment status block for hub and list defaults. |
| `ETHER_ARR_INTEGRATIONS`, `ETHER_USENET_PROVIDERS`, `ETHER_DEBRID_PROVIDERS`, `ETHER_SOURCES_FILE` | Dedicated Arr routes and Usenet, debrid and indexer settings. Declared rows are visible with secrets masked. Change a declared row at its source. Owner-managed rows use the normal save routes. |
| `ETHER_DEBRID_DEFAULT_URLS`, `ETHER_DEBRID_DEFAULT_URLS_LOCKED`, `ETHER_REAL_DEBRID_SKIP_ADD_NAMES` | `config/debrid` and the Console bootstrap supply the saved and default provider URLs and their lock state. An unlocked default can be replaced per provider. |
| `ETHER_PROWLARR_URL`, `ETHER_PROWLARR_API_KEY` | `config/prowlarr` and `playback/prowlarr`. |
| `ETHER_OUTBOUND_PROXY`, `ETHER_OUTBOUND_PROXY_FILE`, `ETHER_OUTBOUND_PROXY_ROUTES`, `ETHER_OUTBOUND_PROXY_RULES`, `ETHER_OUTBOUND_PROXY_RULES_FILE` | `config/outbound` and `PUT /outbound/rules`. Environment-provided destinations and routes have precedence. |
| `ETHER_TMDB_API_KEY`, `ETHER_TVDB_API_KEY`, `ETHER_TMDB_DEFAULT_API_KEY`, `ETHER_TVDB_DEFAULT_API_KEY` | `config/catalog` writes owner credentials and metadata preferences. `GET /metadata/sources` reports availability and override state. Deployment default credentials remain masked. |
| `ETHER_TMDB_BASE_URL`, `ETHER_TVDB_BASE_URL`, `ETHER_MDBLIST_BASE_URL`, `ETHER_CINEMETA_URL` | `GET /metadata/sources` shows endpoint overrides. These deployment-level endpoint mappings have no write endpoint. |
| `ETHER_TRAKT_CLIENT_ID`, `ETHER_TRAKT_CLIENT_SECRET`, `ETHER_SIMKL_CLIENT_ID`, `ETHER_SIMKL_CLIENT_SECRET` | `config/trakt` and `config/simkl`. Owner credentials use the same validation as Console writes. |
| `ETHER_OPENSUBTITLES_API_KEY`, `ETHER_OPENSUBTITLES_USERNAME`, `ETHER_OPENSUBTITLES_PASSWORD`, `ETHER_SUBDL_API_KEY`, `ETHER_SUBSOURCE_API_KEY`, `ETHER_INTRODB_API_KEY`, `ETHER_SKIPDB_API_KEY` | `config/opensubtitles`, `config/subdl`, `config/subsource`, and `config/markers`. |
| `ETHER_AI_BASE_URL`, `ETHER_AI_MODEL`, `ETHER_AI_API_KEY`, `ETHER_AI_API_KEY_FILE`, `ETHER_LLM_API_KEY`, `ETHER_LLM_SPEECH_API_KEY`, `ETHER_AI_ANSWER_TOKENS` | `config/llm` edits the saved provider, answer limit and speech settings. The built-in AI defaults are applied through their existing default or lock rules. |
| `ETHER_SIGN_IN_PROVIDERS` | `GET/PUT /viewers/sign-in-providers` shows the sign-in mapping and whether it is owned by the deployment. |
| `ETHER_VIEWER_TAGS` | Startup applies these tag rules to viewers. Use `GET/PUT /safety/policies/{id}` for saved tag rules. |
| `ETHER_PLUGIN_<ID>_<FIELD>` | An installed plugin's settings use its plugin resource endpoints. A deployment-provided field retains its precedence. |
| `ETHER_ARTWORK_BUDGET_BYTES` | The cache artwork read/write API exposes the budget and its lock state. An operator-managed budget takes precedence. |
| `ETHER_OTEL` | `config/telemetry` with a restart. The standard `OTEL_EXPORTER_OTLP_*` variables still configure the telemetry transport and any collector credentials. |
| `ETHER_DATABASE_URL`, `ETHER_DATA_DIR`, `ETHER_CLIENTS_DIR`, `ETHER_DEPLOYMENT_FILE` | Host deployment inputs for storage, the clients directory, and node provisioning. Use database and node status for the resulting configuration. These variables have no direct API write. |
| `ETHER_PROXY_AUTH_HEADER`, `ETHER_PROXY_AUTH_SECRET`, `ETHER_PROXY_AUTH_SECRET_FILE`, `ETHER_SETUP_TOKEN`, `ETHER_PLEX_CLAIM` | Startup trust and bootstrap credentials. The Console and API report available authentication and setup methods. The initial Plex claim and setup code are consumed through dedicated flows. There is no raw credential read or variable write. |
| `ETHER_POLICY_FILE`, `ETHER_POLICY_DISABLE`, `ETHER_POLICY_REQUIRE`, `ETHER_POLICY_DEBRID_KINDS`, `ETHER_POLICY_SETUP_PRESETS`, `ETHER_OPERATOR_PROXY`, `ETHER_PARENT_ORIGIN` | Deployment policy, capability restrictions, or platform transport inputs. The application exposes their applicable status and permissions. Changing them requires deployment access. |
| `ETHER_BDJ_BUNDLE`, `ETHER_BDJ_FONTS`, `ETHER_BDJ_LANDLOCK`, `ETHER_BDJ_SANDBOX_BUNDLE`, `ETHER_BDJ_TOUCH_TREE`, `ETHER_INTERNAL_ENCODER_GUARDIAN`, `ETHER_INTERNAL_ENCODER_PRIORITY`, `ETHER_IN_CONTAINER` | Runtime selection, process protocol, or child-process inputs. The API exposes the Java disc menu lifecycle and runtime health where applicable. These inputs belong to the host or the parent process. |
| `ETHER_UPDATE_DIR`, `ETHER_UPDATE_PUBLIC_KEY`, `ETHER_UPDATE_PRIVATE_KEY`, `ETHER_CATALOGUE_PUBLIC_KEY`, `ETHER_CATALOGUE_PRIVATE_KEY`, `ETHER_TMDB_BUNDLED_KEY`, `ETHER_TVDB_BUNDLED_KEY`, `ETHER_VERSION` | Build, signing, release verification, or update staging inputs. The settings API has no access to signing keys. The owner can select an update channel and a signed plugin catalogue through their existing settings. |
| `ETHER_PPROF_ADDR`, `ETHER_PERF_TRACE`, `ETHER_PERF_TRACE_DEPTH`, `ETHER_PERF_ALLOC`, `ETHER_TRACE_PLAYBACK`, `ETHER_USENET_TRACE`, `ETHER_VERIFY_NATIVE_PROBE` | Host-only diagnostics and profiling. These variables have no API equivalent. |
| `ETHER_API`, `ETHER_BIN`, `ETHER_SERVER_BIN`, `ETHER_URL`, `ETHER_TOKEN`, `ETHER_PLUGIN_URL`, `ETHER_CONFORM_SPECS_DIR`, `ETHER_LAUNCH`, `ETHER_CHAOS_TOKEN`, `ETHER_PROTECTED_ADDRS`, `ETHER_FAULT__*`, `ETHER_PARITY_*`, `ETHER_RX2_*`, `ETHER_LAB_*`, `ETHER_HEAVY_*`, `ETHER_MEMORY_LIMIT_MIB`, `ETHER_CACHE`, `ETHER_CONFIG` | Inputs to developer tools, harnesses, or deployment scripts. They belong to the corresponding tool invocation. `ETHER_MASKED_SECRET__*` is an internal marker, with no environment setting behind it. |

## Gaps fixed

- Added a section path for the saved Prowlarr connection. It uses the same
  validator and destination-bound key masking as full configuration writes.
  Tag IDs are normalized the same way as the Prowlarr import flow.
- Added an authenticated way to discover config-store and consumer-side
  environment locks and declared provider IDs alongside the config document.
- Made section writes handle an existing JSON `null` value without a panic.

The deployment-only rows above remain outside API write parity. Their values
control the host, managed policy, or startup trust, or lack an owner Console
control. Runtime tuning constants from #1226 remain implementation details.
