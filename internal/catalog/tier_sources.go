package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Touch sources: every place outside the catalogue that holds a title
// reference because a viewer or the owner acted (Tier A), a play log or
// play state that renders titles back to viewers (Tier B), or an opaque
// store that may hold one. The tier migration keeps every title any of
// them names. Over-keeping is harmless; removing a touched title is not,
// so a store is listed whenever it could hold a key.
//
// tierUntouchedTables lists every other table. TestTierSourcesCoverSchema
// fails when a migration adds a table that is in neither list.

// touchForm says how a source column holds its title references.
type touchForm uint8

const (
	// touchKey is an integer rating key.
	touchKey touchForm = iota
	// touchKeyText is a decimal rating key in a TEXT column.
	touchKeyText
	// touchIDOrKey is a rating key, or a bare TMDB id whose kind the
	// column does not say (kept as both its movie and its show).
	touchIDOrKey
	// touchScan is JSON or free text, scanned for rating-key-shaped
	// integers and for TMDB ids written next to "tmdb".
	touchScan
	// touchArtworkTarget is a stored owner artwork target. Allocated child
	// keys use the catalogue ancestry index to keep their actual show.
	touchArtworkTarget
)

type touchSource struct {
	table, column string
	form          touchForm
	// tierA sources are re-read for each removal batch, inside its
	// transaction (typed key sources only: they are range-read).
	tierA bool
	where string
}

var tierTouchSources = []touchSource{
	// Tier A: viewer or owner intent.
	{table: "catalog_identity", column: "key", tierA: true, where: "provider='manual'"},
	{table: "catalog_title_overrides", column: "key", tierA: true},
	{table: "catalog_manual_artwork", column: "key", tierA: true},
	{table: "artwork_mediux_application", column: "target", form: touchArtworkTarget, tierA: true},
	{table: "artwork_mediux_asset", column: "target", form: touchArtworkTarget, tierA: true},
	{table: "catalog_manual_sources", column: "key", tierA: true},
	{table: "state_watch", column: "rating_key", tierA: true},
	{table: "vela_download_jobs", column: "title", tierA: true},
	{table: "state_history", column: "rating_key", tierA: true},
	{table: "state_history_events", column: "rating_key"},
	{table: "state_lifetime_events", column: "rating_key"},
	{table: "state_history_rank", column: "rating_key"},
	// The rollup resolves allocated child keys to their actual show keys.
	{table: "state_completed_year_title", column: "title_key"},
	{table: "state_continue_hidden", column: "item_key", tierA: true},
	{table: "state_recording_pref", column: "preferred_key", tierA: true},
	{table: "state_recording_hidden", column: "item_key", tierA: true},
	{table: "personalize_discovery_hidden", column: "item_key", tierA: true},
	{table: "state_last_source", column: "rating_key", tierA: true},
	{table: "watchlist_items", column: "item_key", tierA: true},
	{table: "watchlist_trakt_writes", column: "item_key", tierA: true},
	{table: "watchlist_rss_authors", column: "item_key", tierA: true},
	{table: "watchlist_warm_intents", column: "item_key", tierA: true},
	{table: "watchlist_episodes", column: "item_key", tierA: true},
	{table: "watchlist_episodes", column: "episode_key", tierA: true},
	{table: "watchlist_episodes_alerts", column: "episode_key"},
	{table: "watchlist_title_alerts", column: "item_key"},
	{table: "favorites_items", column: "subject_id", form: touchKeyText, tierA: true},
	{table: "notinterested_titles", column: "title_key", form: touchKeyText, tierA: true},
	{table: "state_playlist_items", column: "rating_key", tierA: true},
	{table: "state_playlists", column: "smart_uri", form: touchScan},
	{table: "collections_members", column: "key", tierA: true},
	// Titles the owner asked to keep ready, and the titles their chosen
	// releases are bound to.
	{table: "keep_titles", column: "title_key", tierA: true},
	{table: "keep_bindings", column: "title_key", tierA: true},
	// The episodes of a kept show: their dates and numbers decide what is kept.
	{table: "keep_members", column: "title_key", tierA: true},
	// Kept for a while after the title is no longer kept, and shown with it.
	{table: "keep_history", column: "title_key", tierA: true},
	// What the lists that keep titles have on them, kept yet or not.
	{table: "keep_list_titles", column: "title_key", tierA: true},
	// What an import from a Sonarr or Radarr is still to bring in.
	{table: "keep_imports", column: "title_key", tierA: true},
	// What people ask for, and what the watchlists that ask have on them.
	{table: "keep_requests", column: "title_key", tierA: true},
	{table: "keep_ask_titles", column: "title_key", tierA: true},
	{table: "arr_titles", column: "key", tierA: true},
	{table: "local_files", column: "title_key", tierA: true, where: "match_state='matched'"},
	// Imported folder overrides store a bare TMDB id.
	{table: "local_imported_matches", column: "tmdb", form: touchIDOrKey},
	{table: "collections_specs", column: "spec_json", form: touchScan},
	{table: "episodeorder_preferences", column: "show_key", tierA: true},
	{table: "episodeorder_release_preferences", column: "show_key", tierA: true},
	{table: "trackprefs_memory", column: "show_id", form: touchIDOrKey},
	{table: "trackprefs_scoped", column: "scope_id", form: touchIDOrKey},
	{table: "viewer_episode_alerts", column: "episode_key", form: touchKeyText, tierA: true},
	{table: "viewer_episode_seen", column: "episode_key", form: touchKeyText, tierA: true},
	{table: "viewer_push_claims", column: "episode_key", form: touchKeyText},
	{table: "catalog_owner_tags", column: "key", tierA: true},
	{table: "catalog_owner_includes", column: "key", tierA: true},
	{table: "overlays_artwork", column: "item_key", tierA: true},
	{table: "resolver_pins", column: "rating_key", tierA: true},
	{table: "resolver_bad", column: "rating_key", tierA: true, where: "manual=1"},
	{table: "resolver_rejected", column: "rating_key", tierA: true},
	{table: "resolver_title_blocks", column: "rating_key", tierA: true},
	{table: "resolver_runtime_allowances", column: "rating_key", tierA: true}, // "Allow this release" is an owner action.
	{table: "livetv_channels", column: "data", form: touchScan},
	{table: "livetv_reminders", column: "data", form: touchScan},
	{table: "livetv_personal", column: "rundown", form: touchScan},
	{table: "livetv_personal_programmes", column: "data", form: touchScan},
	{table: "migrate_watchlist", column: "key", tierA: true},
	{table: "migrate_objects", column: "local_id"},

	// Tier B: play logs and play state.
	{table: "playback_resume", column: "rating_key"},
	{table: "playback_index", column: "rating_key"},
	{table: "playback_probe", column: "rating_key"},
	{table: "personalize_plays", column: "item_key"},
	{table: "personalize_plays", column: "taste_key"},
	{table: "personalize_item_impressions", column: "item_key"},
	{table: "personalize_recommendation_entries", column: "item_key"},
	{table: "personalize_recommendation_titles", column: "item_key"},
	{table: "personalize_recommendation_observations", column: "item_key"},
	{table: "personalize_serve_items", column: "item_key"},
	{table: "personalize_serve_items", column: "taste_key"},
	{table: "stats_plays", column: "rating_key"},
	{table: "notify_playback_failure", column: "title_key", form: touchKeyText},
	{table: "prerolls_plays", column: "rating_key"},
	{table: "prerolls_seen_titles", column: "rating_key"},
	{table: "preroll_attempts", column: "feature_key"},
	{table: "resolver_history", column: "rating_key"},
	{table: "resolver_history", column: "show_key"},
	{table: "state_sync_journal", column: "rating_key"},
	{table: "state_sync_lock", column: "rating_key"},
	{table: "plexwatch_remote", column: "rating_key"},
	{table: "plexwatch_expand", column: "show_key"},
	{table: "plexwatch_expand", column: "after_key"},
	{table: "plexwatch_pms_item", column: "rating_key"},
	{table: "plexwatch_pms_held_item", column: "rating_key"},
	{table: "plexwatch_pms_sent", column: "rating_key"},
	{table: "simkl_outbox", column: "rating_key"},
	{table: "mdblist_outbox", column: "rating_key"},
	{table: "trakt_import_queue", column: "event_json", form: touchScan},
	{table: "trakt_progress_item", column: "rating_key"},
	{table: "plex_downloads", column: "snapshot", form: touchScan},
	{table: "plex_playqueues", column: "data", form: touchScan},
	{table: "plex_sessions", column: "data", form: touchScan},
	{table: "plex_restart_hls", column: "item"}, // Restart bindings need the title to reopen the same HLS stream.
	{table: "plex_decision_arms", column: "title_key"},
	{table: "plex_version_flows", column: "title_key"},
	{table: "playback_live_sessions", column: "data", form: touchScan},
	{table: "sessions_version_ids", column: "item_id"},
	{table: "sessions_subtitle_intent", column: "rating_key"},
	{table: "sessions_detail_sources", column: "item_id"},
	{table: "sessions_delivery_authority", column: "item_id"},
	{table: "sessions_source_offers", column: "item_id"},
	{table: "variants_ids", column: "rating_key"},
	// Older nodes still record recently played titles for marker refresh.
	{table: "markers_refresh_queue", column: "rating_key"},

	// Opaque stores: scanned.
	{table: "plugins_kv", column: "value", form: touchScan},
	{table: "plugins_journal", column: "detail", form: touchScan},
	{table: "plugins_journal", column: "inverse", form: touchScan},
	{table: "plugins_outbox", column: "payload", form: touchScan},
	{table: "plugin_studio_projects", column: "project_json", form: touchScan},
	{table: "plugin_collection_links", column: "local_id", form: touchScan},
	{table: "frontend_preferences", column: "value", form: touchScan},
	{table: "agent_messages", column: "parts", form: touchScan},
	{table: "notify_queue", column: "event", form: touchScan},
	{table: "stats_snapshots", column: "payload", form: touchScan},
	{table: "playbackcontinuity_sessions", column: "payload", form: touchScan},
	{table: "experience_receipts", column: "subject", form: touchScan},
	{table: "clusterplayback_admissions", column: "admission", form: touchScan},
	{table: "clusterplayback_neutral_bindings", column: "binding", form: touchScan},
	{table: "clusterplayback_operation_gates", column: "gate", form: touchScan},
	{table: "clusterplayback_plex_bindings", column: "binding", form: touchScan},
	{table: "clusterplayback_preparation_receipts", column: "receipt", form: touchScan},
	{table: "clusterplayback_recovery_decisions", column: "decision", form: touchScan},
	{table: "clusterplayback_recovery_events", column: "event", form: touchScan},
	{table: "clusterplayback_routes", column: "route", form: touchScan},
	{table: "clusterplayback_source_moves", column: "route", form: touchScan},
	{table: "clusterplayback_source_moves", column: "operation", form: touchScan},
	{table: "clusterplayback_source_recovery", column: "request", form: touchScan},
	{table: "placement_sessions", column: "operation", form: touchScan},
}

// tierUntouchedTables hold no reference a viewer or the owner made: the
// catalogue's own tables (the job removes from them), rebuildable caches
// (Tier C), and tables that never name a title. A prefix ending in "_"
// covers every table that starts with it.
//
// The frontends' id mappings are here on purpose. frontend_compact_ids
// (Silo, Xtream, Emby facets), the Silo offer ids and the session version
// handles map a client's id to a rating key; the job never deletes them,
// so an old client id still resolves, and opening a title the job removed
// goes through catalog.Get, which stores it again (promotion). Keeping
// the titles behind them would keep every title an Xtream client ever
// listed, which is the whole mirror.
var tierUntouchedTables = []string{
	"title_text",                                                            // Names and descriptions in viewers' languages, fetched again when missing.
	"catalog_title_short_", "catalog_alt_short_", "catalog_short_bootstrap", // Derived short-search index and repair state.
	"catalog_person_search_fold", // Unicode mapping, independent of titles.
	"arr_downloaded_",            // Rebuilt from arr_titles, which already pins the parent keys.
	// Pending favourite-episode alert totals carry their own show and episode
	// text, so delivering them never reads the catalogue row.
	"favorite_episode_outbox",
	"maintenance_task", // Maintenance task scheduling and status.
	// The move record describes TEMP triggers. The journal's row keys locate
	// writes and deletes for replay, including deletes of catalogue rows.
	"ether_move_capture", "ether_move_journal",
	"markers_cache_reset", // Singleton flag for the marker cache format backfill.
	// Sealed playback reservations name a session and generation, never a title.
	"clusterplayback_unpublished",
	// A sealed record per running play, gone when it ends. Its title is in the
	// play's plex_sessions row, a touch source.
	"clusterplayback_plays",
	// Receipt claims are durable until expiry to enforce at-most-once
	// interactions. The digest and action carry no title key.
	"experience_receipt_token_claims",
	"plexwatch_pms_export_clock",
	"transcode_decode_caps", // Device capabilities hold no title references.
	// Jobs reference a permanent keep_bindings row, already a touch
	// source. Other keep metadata carries no title keys; an open dispatch
	// names its job's title only to find it, and is removed when settled.
	"keep_reasons", "keep_holds", "keep_routes", "keep_account_reads", "keep_account_freezes", "keep_identities", "keep_jobs", "keep_dispatches", "keep_candidates", "keep_list", "keep_list_reads", "keep_copy_turns", "keep_exclusions", "keep_season_searches", "keep_season_candidates", "keep_seasons", "keep_show_choices", "keep_alerts", "keep_lists", "keep_account_full",
	"keep_request_people", "keep_ask_lists", // Whoever asks for a title of keep_requests, and whose watchlist asks.
	"keep_losses", "keep_repairs", "keep_replaced", // A loss names a keep, a repair its torrent, a replaced copy both.
	"keep_grabs", // Download receipts name releases, not titles.
	// Per-viewer Home generations hold no title references.
	"state_watch_listing", "state_continue_hidden_revision", "state_playlists_revision", "watchlist_items_revision",
	// Continue Watching projects episode keys from history and watch state,
	// which already keep the underlying titles.
	"state_continue_history_candidates", "state_continue_history_leaders",
	"state_continue_watch_candidates", "state_continue_watch_leaders",
	// Completed events and counts are covered by history and the resolved
	// Year in Review title rollup.
	"state_completed_year_event", "state_completed_year_count",
	// Shelf members are cached ordinals of a generated Plex response.
	"plex_shelf_members",
	// Per-viewer counters track changes to watchlist_items, which holds the title keys.
	"watchlist_revisions",
	"watchlist_home_items", // Home saved-title projection maintained by watchlist_items triggers, which already keep the title keys.
	"loudness_",            // Measured loudness is an extra; no title is kept for it.
	"personalize_meta",     // One-time migration markers, no titles.
	// Revision and sequencing rows scoped to a viewer, or aggregated globally.
	"favorites_kind_revisions", "watchlist_snapshot_order", "personalize_ranker_outcomes",
	"prerolls_cleanup", // Pending storage cleanup by pre-roll clip ID and sequence.
	// Release identity memory (blocklist links, failed grabs) names releases, not titles.
	"resolver_content_links",
	"resolver_failed_grabs", "resolver_copy_holders",
	// A stored search's candidates; its history row holds the title keys.
	"resolver_history_candidates",
	// The NZB vault keeps release payloads and aliases; a removed title's
	// releases are re-found by search, so the vault never pins a title.
	"vault_",
	// Artwork data and its retention markers do not pin catalogue metadata.
	"artwork_budget", "artwork_entries", "artwork_home_titles", "artwork_packs",
	"artwork_mediux_preview",   // Temporary candidates before the owner applies artwork.
	"artwork_owner_write_gate", // Singleton write sequence with no title reference.
	// Connected media servers: settings, a revision counter, and the hide set
	// rebuilt from each server's snapshot on sync. A hidden key only filters
	// a title that is present, so none of them pins one.
	"media_servers", "media_server_hidden", "media_server_index", "catalog_step_aside_versions",
	// Durable trailer/extras lists are a rebuildable cache: a removed title's
	// list is looked up again on its next open, so it never pins a title.
	"extras_",
	"vela_wordmarks",                           // Owner branding images.
	"vela_app_icons", "vela_app_icon_variants", // Owner app icon and its generated variants.
	// Flows automations and the event outbox hold rules and run history,
	// not catalogue references that should keep a title.
	"flows_", "events_outbox",
	// The audit log records what happened; it never keeps a title.
	"audit_log",
	// Problems keep title keys only as evidence of what was affected.
	"problems", "problem_timeline", "problem_mutes", "problem_playback_attempts", "problem_scopes", "problem_counts", "problem_viewer_reports", "problem_viewer_report_quota",
	"support_client_admission", // Singleton admission lock row for client diagnostic captures; holds no title keys.
	"support_client_rate",      // Per-device rate-limit timestamps for client diagnostic reports; holds no title keys.
	"support_client_captures",  // Expiring client diagnostic archives linked to problems; troubleshooting evidence never pins titles.
	"transcode_live_sdr", "transcode_tone_speed",
	"transcode_live_decode_speed", "transcode_live_sdr_hardware", // Hardware capabilities have no title keys.
	"state_fresh_titles", // Recovery identities can hold parked keys or keys from the former library.
	// Admins roles name people and permissions, never titles.
	"admin_roles", "admin_members",
	// A viewer's remembered version choice is re-made if the title returns.
	"resolver_viewer_choices",
	// Release switch jobs are transient. Title block jobs cascade from their block.
	"resolver_bad_release_cleanup", "resolver_title_block_switches",
	// Health generations fence verdicts for release and content IDs.
	"resolver_verification_generation",
	// Preferred pins upkeep results are keyed by torrent hash, not title,
	// and its attempt record holds only a time.
	"resolver_pin_upkeep", "resolver_pin_upkeep_attempt",
	// The catalogue (the job's own tables, and its caches).
	"catalog_",
	// Network counts and facets are derived from titles and library membership.
	"network_index_counts", "network_index_facets", "network_index_links", "network_index_members",
	"network_index_keywords", "network_index_keyword_members", "network_index_keyword_counts", "network_index_keyword_genre_counts", "network_index_keyword_case",
	"network_index_membership_bulk", "network_index_saved_pending", "network_index_title_dirty", "network_index_title_pending",
	"network_index_rule_fields", "network_index_rule_facts", "network_index_presence_epoch", "network_index_presence_pending", "network_index_counts_pending", "network_index_keyword_genre_pending",
	// Startup upgrade markers and cursors do not keep titles.
	"credentials_upgrades", "schema_migration_progress",
	// Tier C: caches and derived state, rebuilt on demand.
	"markers_cache", "markers_plugin_cache", "markers_breaks_", "ratings_cache", "ratings_settings",
	"plexmeta_titles", "plexguid_", "resolver_availability", "resolver_hardsub", "resolver_reputation",
	"resolver_chapter_files", "resolver_release_titles", "resolver_release_set", "resolver_seadex", "resolver_source_wait", "resolver_slow_playback", "resolver_seadex_keys", "resolver_subtitle_checks", "resolver_verified", "collections_air_dates", "collections_external",
	"collections_names", "collections_meta", "release_observations", "release_probes", "release_indexes", "vault_tracks", "availability_",
	"cachefill_shared", "plex_ultrablur", "plex_shelf_generations", "onair_", "xtream_vod", "xtream_vod_refresh", "experience_row_",
	"mediabrowser_personal_home", "segcache_", "debrid_", "newznab_", "cardigann_",
	"home_publish_revision", // Global Home publication and library revision counters hold no title references.
	"home_published",        // Rebuildable Home, recommendation and provider caches; underlying inputs already keep touched titles.
	// The release calendar's followed shows are derived by triggers from
	// state_watch and watchlist_items, which are touch sources themselves.
	"calendar_follow",
	// DVR rules, jobs and recordings name channels and guide programmes,
	// not catalogue titles.
	"livetv_dvr_",
	"livetv_programmes", "livetv_airing_", "livetv_airings", "livetv_guide_", "livetv_group_", "livetv_owner_groups", "livetv_search_", "livetv_numbers", "livetv_sources", "livetv_policies",
	"livetv_channel_epoch", "livetv_plex_guide_gate", "livetv_source_history", "livetv_login_", "artwork_image_",
	// Channel asset digests and derived schedule checkpoints do not keep catalogue titles.
	"livetv_channel_assets", "livetv_strip_checkpoints",
	"subtitles_auto_attempts", "subtitles_auto_releases", "subtitles_auto_provider_pause",
	// Libraries hold owner filter definitions and plugin-owned items; a
	// plugin match naming a removed title is promoted again on open.
	"libraries", "libraries_", "plugin_", "plugins_setup", "plugins_schedule_runs",
	// Id mappings (see above).
	"frontend_compact_ids", "frontend_compact_id_counters", "silo_source_offer_ids", "frontend_client_families", "frontend_clients_seen",
	"emby_facet_pending", // Queued genre, studio and keyword names do not pin titles.
	// Release publication supplies the title and release pair. The assigned
	// Part ID survives cache refresh and eviction without pinning the title.
	"plex_release_parts",
	// Vela replay data, installed skins and the download admission lock hold no title references.
	"vela_replays", "vela_skins", "vela_download_admission",
	// Profile preferences, credentials and group membership name viewers only.
	"vela_profile_groups", "vela_profile_group_members", "vela_profile_pins",
	"vela_profile_sessions", "vela_profile_switch_replays", "vela_profile_pin_attempts",
	// Accounts, identity, sessions and devices.
	"auth_", "identity_", "mcp_oauth_", "capability_", "credentials_format", "safety_policies",
	"safety_parents", "safety_parent_groups", "safety_watch_days", "safety_watch_sittings",
	"safety_limit_notices", // Delivery records keyed by session and notice.
	// Download quota ledger: counts a viewer's downloads per day; a removed
	// title only frees a quota entry and is never a reason to keep it.
	"safety_download_usage", "safety_prepared_download_reservations", "safety_download_bookings",
	// Offline download grants pin a file for one device's transfer; a removed
	// title only ends the grant.
	"safety_offline_download_grants",
	"collections_addon_imports", "collections_console_favorites",
	"collections_plugin_members", // durable plugin references, with no catalogue tier key
	// Arr download jobs store release files. Connections, categories and
	// webhook registrations store integration state.
	"arr_download_categories", "arr_download_connections", "arr_download_jobs", "arr_download_streams", "arr_webhooks", "arr_local_roots", "arr_node_roots",
	// Root folders each Arr connection last reported, keyed by connection.
	"arr_reported_roots",
	// Scan revision counters keyed by Arr source and Arr id, kept by arr_titles triggers.
	"arr_scan_revisions", "arr_scan_title_revisions",
	// Local candidates are rebuildable suggestions. The other local tables
	// here record paths, file details, personal labels or scan bookkeeping.
	"local_candidates", "local_dirs", "local_file_episodes", "local_file_parts", "local_import_state",
	"local_file_plex_releases", // Release bindings belong to files. Matched titles are kept by local_files.
	"local_node_roots",         // Physical mount observations and scan epochs are node-local.
	// SQLite commit-time work queues: a title's mixed-library ranks and its
	// local file Parts, rebuilt from the title when the write commits.
	"local_mixed_pending", "local_plex_parts_title_pending",
	"local_personal", "local_personal_counts", "local_personal_entries", "local_personal_folders",
	"local_personal_rank_counts", "local_personal_rank_favorite", "local_personal_rank_rows", "local_personal_rank_watch", "local_personal_scan_rank_guard", "local_personal_search", "local_personal_search_fts", "local_personal_search_fts_", "local_roots", "local_seq", "local_sidecars", "local_sidecar_ids",
	// Expiring audio fallback verdicts are rebuilt on playback.
	"playback_audio_fallback",
	// Derived indexes of title references in collections_specs, already a touch source.
	"collections_title_refs", "collections_watch_order",
	// Release counts refer to collection IDs and timestamps.
	"collections_release_lock", "collections_release_projection", "collections_release_totals", "collections_release_pending", "collections_release_spec_pending",
	"collections_scope_projection", "collections_scope_totals",
	// Derived FTS index of collection names from collections_specs.
	"collections_search_ascii", "collections_search_ascii_",
	"provider_speed_results",
	"state_play_contexts",
	"viewer_metadata_language", // A viewer and the language they read titles in.
	// Live sports events are keyed by plugin event ids, never catalogue titles.
	"live_event_reveals", "viewer_push_liveevent_claims",
	"sessions_devices", "sessions_play_caps", "sessions_lazy_", "sessions_sample_receipts", "sessions_delivery_tokens", "sessions_version_revocations",
	"sessions_xtream_connections", "viewer_alert_preferences", "viewer_episode_scan", "viewer_policy_",
	"viewer_contact_info", "viewer_push_subscriptions", "favorites_mirror", "favorites_heart", "notinterested_revisions", "state_playlist_markers",
	"favorites_plex_channels", // Last imported Plex guide snapshot, keyed by channel ID.
	"state_playlist_posters",  // Custom playlist artwork, keyed by playlist; never names a title.
	"state_source_sequence", "simkl_devices", "simkl_post_pacing", "simkl_tokens", "trakt_tokens", "trakt_progress_cursor", "trakt_progress_echo",
	"mdblist_accounts", "mdblist_post_pacing",
	"plexwatch_account", "plexwatch_fence", "plexwatch_pin", "plexwatch_pms", "plexwatch_pms_held", "plexwatch_pms_unmatched",
	"plexwatch_pms_viewer", "plex_counters", "personalize_overrides", "personalize_ranker",
	// Per-viewer ranking observations and labels describe past recommendations.
	// An impression does not keep the titles it displayed in the catalogue.
	"personalize_home_impressions", "personalize_home_rank_labels",
	"personalize_recommendation_days", "personalize_recommendation_deliveries", "personalize_recommendation_starts", "personalize_recommendation_upgrades", "personalize_row_impressions", "personalize_serves", "personalize_pages", "trackprefs_rules",
	"episodeorder_groups", "watchlist_meta", "watchlist_settings", "watchlist_trakt_status", "watchlist_community_jobs", "watchlist_community_locks", "watchlist_availability_jobs", "migrate_plans",
	"episodeorder_positions", // Episode-group coordinates derived from episodeorder_groups; preferences already keep chosen shows.
	// Cluster, placement, playback plumbing (titles only through the
	// scanned sources above).
	"cluster_", "clusterconfig_", "clusterplayback_coordinators", "clusterplayback_neutral_stops",
	"placement_claims", "placement_displaced", "placement_displaced_claims", "placement_history_", "placement_policy", "placement_pools",
	"placement_removed_targets", "placement_targets", "placement_ledger", "playback_payload_",
	"livetv_readiness", "livetv_refresh_leases", "livetv_source_refresh", "livetv_showcase",
	"livetv_source_order",    // Source and group identifiers with a sorting preference, no title keys.
	"livetv_cleanup_rules",   // Channel groups, kept channel IDs and a revision. No catalogue title keys.
	"livetv_title_lengths",   // Lengths of titles that livetv_channels and livetv_personal name.
	"livetv_catchup_watch",   // Catch-up watch state names airings (channel and start), never a title.
	"livetv_catchup_ratings", // Maps Live TV guide content-rating labels to enforcement levels; holds no title keys.
	// Settings, logs and plugins' own plumbing.
	"plugins_marketplace_indexes", // Signed indexes are cached by marketplace ID and hold no title references.
	"backup_", "notify_channels", "notify_once", "notify_push_keys", "notify_settings", "overlays_settings",
	"prerolls", "prerolls_settings", "stats_costs", "stats_device_registry", "stats_device_registry_counter", "stats_indexer_days",
	"stats_debrid_days", "stats_stream_days",
	// Report rollups are rebuilt from stats_plays. The title rollup
	// repeats its rating keys, so it does not independently pin titles.
	"stats_report_viewer_hours", "stats_report_title_hours", "stats_report_breakdown_minutes",
	"stats_report_edges", "stats_report_edge_hours", "stats_source_play_hours",
	"stats_report_fill",         // The watermark row of their fill; no title references.
	"stats_history_labels",      // Activity search labels are derived from stats_plays, which already pins titles.
	"stats_history_labels_fill", // The label backfill's watermark row; no title references.
	"stats_live_home",           // Live watch totals keyed by channel ID.
	"stats_history_daily",       // Per-user daily play totals; no title references.
	"section_hub_membership",    // Per-source membership generations; no title references.
	"stats_newsletter_", "stats_provider_days", "stats_play_timeline", "plugins_artifacts", "plugins_calls", "plugins_catalogue_",
	"plugins_remote_hashes", "plugins_remote_hash_budget", "plugins_hash_cache", "plugins_kv_usage", "plugins_event_log", "plugins_grants", "plugins_health", "plugins_installed", "plugins_logs",
	"plugins_proposals", "season_viewer_prefs", "plugins_settings", "plugins_derived_secrets", "agent_approvals", "agent_audit", "agent_secret_requests",
	"agent_threads", "assistant_upgrades", "schema_migrations", "sqlite_",
	"appprefs_viewers", // How a viewer's apps play; names no title.
}

// tierTouched is the set of titles the touch sources name, collapsed to
// what the catalogue stores: a season or episode key keeps its show (and
// so the show's seasons and episodes), a franchise key keeps the rows of
// that collection.
type tierTouched struct {
	keys        map[core.RatingKey]struct{}
	collections map[int64]struct{}
}

func newTierTouched() *tierTouched {
	return &tierTouched{keys: map[core.RatingKey]struct{}{}, collections: map[int64]struct{}{}}
}

func (t *tierTouched) add(k core.RatingKey) {
	switch k.Kind() {
	case core.KindMovie, core.KindShow:
		t.keys[k] = struct{}{}
	case core.KindSeason, core.KindEpisode:
		t.keys[core.ShowKey(k.TMDB())] = struct{}{}
	case core.KindCollection:
		t.collections[k.TMDB()] = struct{}{}
	}
}

func (t *tierTouched) has(k core.RatingKey) bool {
	_, ok := t.keys[k]
	return ok
}

// ratingKeyShaped is a movie, show, season, episode or collection key.
func ratingKeyShaped(n int64) bool {
	k := core.RatingKey(n)
	switch k.Kind() {
	case core.KindMovie, core.KindShow, core.KindSeason, core.KindEpisode, core.KindCollection:
		return k.TMDB() > 0
	}
	return false
}

func (t *tierTouched) addValue(form touchForm, v any) {
	switch form {
	case touchKey:
		if n, ok := intValue(v); ok && ratingKeyShaped(n) {
			t.add(core.RatingKey(n))
		}
	case touchKeyText:
		if n, ok := intValue(v); ok && ratingKeyShaped(n) {
			t.add(core.RatingKey(n))
		}
	case touchArtworkTarget:
		n, ok := intValue(v)
		k := core.RatingKey(n)
		if ok && (ratingKeyShaped(n) || k.Allocated() && (k.Kind() == core.KindMovie || k.Kind() == core.KindShow)) {
			t.add(k)
		}
	case touchIDOrKey:
		n, ok := intValue(v)
		switch {
		case !ok || n <= 0:
		case ratingKeyShaped(n):
			t.add(core.RatingKey(n))
		case n < 1_000_000_000:
			t.add(core.MovieKey(n))
			t.add(core.ShowKey(n))
		}
	case touchScan:
		t.scan(v)
	}
}

var (
	scanKeyRE  = regexp.MustCompile(`(?:^|[^0-9])([1-5][0-9]{15})(?:[^0-9]|$)`)
	scanTMDBRE = regexp.MustCompile(`(?i)tmdb[^0-9a-z]{0,4}([0-9]{1,9})(?:[^0-9]|$)`)
)

func (t *tierTouched) scan(v any) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case []byte:
		s = string(x)
	case int64:
		if ratingKeyShaped(x) {
			t.add(core.RatingKey(x))
		}
		return
	default:
		return
	}
	if s == "" {
		return
	}
	for _, m := range scanKeyRE.FindAllStringSubmatch(s, -1) {
		if n, err := strconv.ParseInt(m[1], 10, 64); err == nil && ratingKeyShaped(n) {
			t.add(core.RatingKey(n))
		}
	}
	for _, m := range scanTMDBRE.FindAllStringSubmatch(s, -1) {
		if n, err := strconv.ParseInt(m[1], 10, 64); err == nil && n > 0 {
			t.add(core.MovieKey(n))
			t.add(core.ShowKey(n))
		}
	}
}

func intValue(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case int32:
		return int64(x), true
	case float64:
		return int64(x), x == float64(int64(x))
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, err == nil
	case []byte:
		n, err := strconv.ParseInt(strings.TrimSpace(string(x)), 10, 64)
		return n, err == nil
	}
	return 0, false
}

// existingTables is the set of tables in the database: a source whose
// package is not part of this binary (or not migrated yet) is skipped.
func existingTables(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, dialect store.Dialect) (map[string]bool, error) {
	query := `SELECT name FROM sqlite_master WHERE type='table'`
	if dialect == store.Postgres {
		query = `SELECT tablename FROM pg_tables WHERE schemaname=current_schema()`
	}
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// collectTouched reads every touch source in full. Each source is one
// streaming read of one column; the job runs it once, off any request.
func (c *Catalog) collectTouched(ctx context.Context) (*tierTouched, map[string]int, error) {
	tables, err := existingTables(ctx, c.db, store.DialectOf(c.db))
	if err != nil {
		return nil, nil, err
	}
	touched := newTierTouched()
	perSource := map[string]int{}
	for _, src := range tierTouchSources {
		if !tables[src.table] {
			continue
		}
		before := len(touched.keys) + len(touched.collections)
		if err := readTouchSource(ctx, c.db, src, touched); err != nil {
			return nil, nil, fmt.Errorf("catalog: tier migration: read %s.%s: %w", src.table, src.column, err)
		}
		perSource[src.table+"."+src.column] = len(touched.keys) + len(touched.collections) - before
	}
	return touched, perSource, nil
}

func readTouchSource(ctx context.Context, db *sql.DB, src touchSource, into *tierTouched) error {
	query := `SELECT DISTINCT ` + src.column + ` FROM ` + src.table
	switch src.form {
	case touchScan:
		query = `SELECT ` + src.column + ` FROM ` + src.table
	case touchArtworkTarget:
		query = `SELECT DISTINCT COALESCE(child.show_key, artwork.` + src.column + `) FROM ` + src.table + ` artwork
			LEFT JOIN catalog_allocated_child child ON child.key=artwork.` + src.column
	}
	if src.where != "" {
		query += ` WHERE ` + src.where
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var v any
		if err := rows.Scan(&v); err != nil {
			return err
		}
		into.addValue(src.form, v)
	}
	return rows.Err()
}

// keyRange is an inclusive range of rating keys.
type keyRange struct{ lo, hi core.RatingKey }

// recheckTierA re-reads the Tier A sources for the ranges a removal batch
// covers, inside the batch's transaction, and adds what it finds to
// touched. A title touched after the keep set was built is kept.
func recheckTierA(ctx context.Context, tx *sql.Tx, tables map[string]bool, ranges []keyRange, touched *tierTouched) error {
	for _, src := range tierTouchSources {
		if !src.tierA || !tables[src.table] {
			continue
		}
		for _, r := range ranges {
			var lo, hi any = int64(r.lo), int64(r.hi)
			if src.form == touchKeyText {
				// Rating keys in these ranges all have 16 digits, so
				// their decimal strings order as the numbers do.
				lo, hi = strconv.FormatInt(int64(r.lo), 10), strconv.FormatInt(int64(r.hi), 10)
			}
			query := `SELECT ` + src.column + ` FROM ` + src.table + ` WHERE ` + src.column + ` BETWEEN ? AND ?`
			args := []any{lo, hi}
			if src.where != "" {
				query += ` AND ` + src.where
			}
			if src.form == touchArtworkTarget && r.hi >= core.ShowKey(0) && r.lo < core.SeasonKey(0, 0) {
				// The allocated child's key is unrelated to the parent's
				// range. Use the ancestry index to find artwork on these shows.
				query += ` UNION SELECT child.show_key FROM ` + src.table + ` artwork
					JOIN catalog_allocated_child child ON child.key=artwork.` + src.column + `
					WHERE child.show_key BETWEEN ? AND ?`
				args = append(args, lo, hi)
			}
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("catalog: tier migration: recheck %s.%s: %w", src.table, src.column, err)
			}
			for rows.Next() {
				var v any
				if err := rows.Scan(&v); err != nil {
					rows.Close()
					return err
				}
				touched.addValue(src.form, v)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

// TierTouchedKeys returns the movie and show keys the touch sources name
// (seasons and episodes collapsed to their show), sorted.
func (c *Catalog) TierTouchedKeys(ctx context.Context) ([]core.RatingKey, error) {
	touched, _, err := c.collectTouched(ctx)
	if err != nil {
		return nil, err
	}
	keys := make([]core.RatingKey, 0, len(touched.keys))
	for k := range touched.keys {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys, nil
}

// TierUnclassifiedTables lists the tables in db that are neither a touch
// source nor declared untouched: a new table must be classified before the
// tier migration can be trusted with it.
func TierUnclassifiedTables(ctx context.Context, db *sql.DB) ([]string, error) {
	tables, err := existingTables(ctx, db, store.DialectOf(db))
	if err != nil {
		return nil, err
	}
	source := map[string]bool{}
	for _, s := range tierTouchSources {
		source[s.table] = true
	}
	var out []string
	for name := range tables {
		if source[name] || tierDeclaredUntouched(name) || strings.HasPrefix(name, "catalog_titles_fts") || strings.HasPrefix(name, "catalog_alt_titles_fts") || strings.HasPrefix(name, "catalog_person_names_fts") {
			continue
		}
		out = append(out, name)
	}
	slices.Sort(out)
	return out, nil
}

func tierDeclaredUntouched(name string) bool {
	// An online upgrade's copy of a table it rebuilds, and what it retires.
	if store.IsTableSwapObject(name) {
		return true
	}
	for _, u := range tierUntouchedTables {
		if name == u || (strings.HasSuffix(u, "_") && strings.HasPrefix(name, u)) {
			return true
		}
	}
	return false
}

// TierSource is one touch source, for tests that seed every source.
type TierSource struct {
	Table, Column string
	// Text: a decimal key in a TEXT column. Scan: JSON or text scanned
	// for keys. BareID: a key or a bare TMDB id.
	Text, Scan, BareID bool
	Where              string
}

// TierSources lists the touch sources.
func TierSources() []TierSource {
	out := make([]TierSource, len(tierTouchSources))
	for i, s := range tierTouchSources {
		out[i] = TierSource{Table: s.table, Column: s.column, Text: s.form == touchKeyText, Scan: s.form == touchScan, BareID: s.form == touchIDOrKey, Where: s.where}
	}
	return out
}
