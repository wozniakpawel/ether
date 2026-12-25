package config

import (
	"encoding/json"
)

// Scope says where a setting lives when nodes form a cluster.
//
// A standalone server keeps every setting in config.json. In a cluster the
// shared part lives in the database (one document every node reads) and the
// node-local part stays in each node's config.json. The classification is
// expressed over the JSON keys of Config so that it can split and merge the
// documents without reflection; TestScopeClassifiesEveryField fails when a
// field is added without being classified here.
type Scope int

const (
	// Shared settings are identical on every node of a cluster.
	Shared Scope = iota
	// Local settings belong to one node: its listener, storage paths and
	// sizes, hardware, logging and database connection.
	Local
)

// sectionScopes classifies every top-level key of Config whose whole value
// shares one scope.
var sectionScopes = map[string]Scope{
	"vela":            Local, // installs and optional file:// release channels belong to this node
	"frontends":       Shared,
	"frontendPorts":   Local,
	"posters":         Shared,
	"sharedCache":     Shared,
	"availability":    Shared,
	"indexers":        Shared,
	"pluginIndexers":  Shared, // one search order for the cluster
	"clientIdentity":  Shared, // one wire identity for every node
	"prowlarr":        Shared, // one connection, and the indexers it syncs, for the cluster
	"catalog":         Shared,
	"resolver":        Shared,
	"quality":         Shared,
	"discMenus":       Local, // optional runtime and installed files belong to this node
	"trakt":           Shared,
	"simkl":           Shared,
	"mdblist":         Shared,
	"mediux":          Shared,
	"plexServers":     Shared,
	"openSubtitles":   Shared,
	"subdl":           Shared,
	"subsource":       Shared,
	"napisy24":        Shared,
	"napiprojekt":     Shared,
	"llm":             Shared,
	"updates":         Shared, // incl. maxDrain: every node drains the same way
	"markers":         Shared,
	"remuxdb":         Shared,
	"telemetry":       Shared, // one collector for the cluster
	"personalize":     Shared,
	"clients":         Shared,
	"setupComplete":   Shared,
	"subtitles":       Shared,
	"liveTV":          Shared,
	"plugins":         Shared,
	"signInProviders": Shared,
	// Radarr and Sonarr connections provide library membership on all nodes.
	"arrIntegrations": Shared,
	// Spike serves files from this node's disk.
	"spike": Local,
	// Each node holds its own connection settings; the URL is sealed.
	"database": Local,
	// How this computer reaches indexers, debrid and Usenet.
	"outbound": Local,
}

// mixedSections classifies, key by key, the sections that hold both shared
// and node-local settings.
var mixedSections = map[string]map[string]Scope{
	"server": {
		"mediaDelivery":            Shared,
		"trustedProxyCIDRs":        Local,
		"homeNetworks":             Local,
		"port":                     Local,
		"consolePort":              Local,
		"privatePort":              Local,
		"disableConsoleOnMainPort": Local,
		"portExplicit":             Local,
		"bindAddress":              Local,
		"logLevel":                 Local,
		"friendlyName":             Shared,
		"resumeAfterSeconds":       Shared,
		"pausedStreamMinutes":      Shared,
		"webFrameOrigins":          Shared,
		"contact":                  Shared,
		"allowRemoteConsole":       Shared,
		"startupAnimation":         Shared, // console preference, the same on every node
		"machineIdentifier":        Shared, // one server identity for the cluster
		"defaultStreamLimit":       Shared,
		"maxStreams":               Shared,
		// This node's part of account-wide budgets in a cluster.
		"clusterWeight":   Local,
		"nodeRoles":       Local,
		"internalAddress": Local,
	},
	"plex": {
		"setupOwnerRetained":         Shared,
		"lanViewerId":                Shared,
		"fileCheckTimeout":           Shared,
		"compatibilityVersion":       Shared,
		"latestCompatibilityVersion": Shared,
		"trackLatestVersion":         Shared,
		"token":                      Shared,
		"clientIdentifier":           Shared,
		"ownerPlexId":                Shared,
		"ownerUsername":              Shared,
		"claimed":                    Shared,
		"claimedFromEnvironment":     Shared,
		"remoteAccess":               Shared,
		"customUrls":                 Shared,
		"certHash":                   Shared,
		"secureConnections":          Shared,
		"usePlexMetadata":            Shared,
		"showUnwatchedEpisodeCounts": Shared,
		"disableWebhooks":            Shared,
		// Each node is reached through its own port forward.
		"useUpnp":    Local,
		"publicPort": Local,
		"publicHost": Local,
		// Paths on this node's disk (the certificate itself is shared
		// through the database when clustered).
		"certFile": Local,
		"keyFile":  Local,
	},
	"cache": {
		"nasShare":                 Local,
		"username":                 Local,
		"password":                 Local,
		"storage":                  Local,
		"dir":                      Local,
		"budgetBytes":              Local,
		"memoryBytes":              Local, // playback retention is sized to this node's RAM
		"libraryBudgetBytes":       Local, // release library (NZB vault) cap, sized to this node's disk
		"mode":                     Local,
		"preloadEnabled":           Local,
		"preloadBudgetBytes":       Local,
		"preloadMaxTitles":         Local,
		"preloadRateMiB":           Local,
		"preloadDuringPlayback":    Local,
		"preloadMinFreeBytes":      Local,
		"preloadSource":            Local,
		"preloadContent":           Local,
		"preloadHouseholdWeight":   Local,
		"preloadHouseholdScope":    Local,
		"preloadHouseholdViewers":  Local,
		"preloadEpisodesAhead":     Local,
		"preloadHistoryDays":       Local,
		"retentionDays":            Local,
		"replayBoostHours":         Local,
		"disableSpeculation":       Local,
		"speculativeWarming":       Local,
		"keepWarmTitles":           Local,
		"detailWarmup":             Local,
		"detailBytes":              Local,
		"playbackReadAheadMinutes": Local,
		"prefetchNextEpisode":      Shared,
		"prefetchBytes":            Shared,
		"keepInProgressWarm":       Shared,
		"nextEpisodeAt":            Shared,
		"inProgressPinMaxAge":      Shared,
		"inProgressPinPercent":     Shared,
	},
	"transcode": {
		"rtxVideo":               Local, // executable, GPU and enhancement resource limits are node-specific
		"seekPreviews":           Local,
		"plexMediaDir":           Local,
		"videoTranscoding":       Local, // node-local transcode policy like maxTranscodes
		"ffmpegPath":             Local,
		"ffprobePath":            Local,
		"hwAccel":                Local,
		"vaapiDevice":            Local,
		"tempDir":                Local,
		"pauseReleaseMinutes":    Local,
		"maxTranscodes":          Local, // sized to this node's hardware
		"automaticLimitMigrated": Local, // whether maxTranscodes was upgraded here
		"acceptRemoteTranscodes": Local,
		"remoteMaxBitrateKbps":   Shared,
		"remoteUploadBudgetKbps": Shared,
		"fastStart":              Shared,
		"fastStartSegments":      Shared,
		"fastStartSegment":       Shared,
		"fastStartMaxHeight":     Shared,
		"abrLadder":              Shared,
		"abrLadderUnderCopy":     Shared,
		"vbvReservoir":           Shared,
		"vbvBufferSeconds":       Shared,
		"throttleSeconds":        Shared,
		"spikeGovernor":          Shared,
		"spikeMarginPercent":     Shared,
	},
	"downloads": {
		"enabled":              Shared,
		"allowFriends":         Shared,
		"maxConcurrentPerUser": Shared,
		"expiry":               Shared,
		"maxHeight":            Shared,
		"limitUnit":            Shared,
		"limitAmount":          Shared,
		"limitPeriod":          Shared,
		"noTranscode":          Shared,
		// Remuxes run on and are stored by the node serving them.
		"maxConcurrent":   Local,
		"diskBudgetBytes": Local,
	},
	"indexerSites": {
		// One trusted definitions source for the cluster; FlareSolverr
		// usually runs beside each node (http://localhost:8191).
		"definitionsUrl":  Shared,
		"flareSolverrUrl": Local,
	},
	"extras": {
		"themeMusic":        Shared,
		"enabled":           Shared,
		"defaultOnMigrated": Shared,
		"prewarmBytes":      Shared,
		// Trailer bytes live under this node's cache directory.
		"trailerCacheMaxBytes": Local,
		// The resolver tool is a binary on this node's disk.
		"resolverCommand": Local,
		"resolverArgs":    Local,
		"resolverTimeout": Local,
	},
	"usenet": {
		// The accounts, their routing and repair are one decision for the
		// cluster (each node gets its share of the connections).
		"providers":     Shared,
		"repair":        Shared,
		"minIdle":       Shared,
		"loadMode":      Shared,
		"releaseHealth": Shared,
		// Whether unchecked article bytes may leave early is the owner's
		// delivery policy, not a property of the node.
		"serveArticlePrefix": Shared,
		// Whether Play may start before the whole health sample is checked
		// is the owner's playback policy.
		"stagedHealth": Shared,
		// How many articles a stream fetches at once follows this node's
		// network.
		"readAheadParallel":    Local,
		"readParallel":         Local,
		"prefetchParallel":     Local,
		"prefetchSharePercent": Local,
	},
	"debrid": {
		// The owner's accounts and acceptance policy are one decision for
		// the cluster.
		"providers":                   Shared,
		"cachedOnly":                  Shared,
		"removeUncached":              Shared,
		"realDebridAddSpacingSeconds": Shared,
		"realDebridSkipAddNames":      Shared,
		// Range-request tuning follows this node's network.
		"chunkBytes":      Local,
		"readAheadChunks": Local,
		"maxConnections":  Local,
	},
}

// splitDoc divides a decoded config document into its shared and local
// parts. Keys the classification does not know (from a newer or older
// version) are kept on the shared side.
func splitDoc(doc map[string]any) (shared, local map[string]any) {
	shared, local = map[string]any{}, map[string]any{}
	for k, v := range doc {
		sub, mixed := mixedSections[k]
		if !mixed {
			if sectionScopes[k] == Local {
				local[k] = v
			} else {
				shared[k] = v
			}
			continue
		}
		obj, ok := v.(map[string]any)
		if !ok {
			continue
		}
		sh, lo := map[string]any{}, map[string]any{}
		for sk, sv := range obj {
			if sub[sk] == Local {
				lo[sk] = sv
			} else {
				sh[sk] = sv
			}
		}
		shared[k], local[k] = sh, lo
	}
	return shared, local
}

// overlayShared replaces every shared setting of dst with shared's: shared
// sections are replaced whole and, in mixed sections, every shared key is
// removed before shared's are copied, so a setting absent from shared (an
// omitempty zero value) is cleared rather than left stale. Node-local keys
// of dst are untouched.
func overlayShared(dst, shared map[string]any) {
	for k := range dst {
		if _, mixed := mixedSections[k]; !mixed && sectionScopes[k] != Local {
			delete(dst, k)
		}
	}
	for k, sub := range mixedSections {
		target, _ := dst[k].(map[string]any)
		if target == nil {
			target = map[string]any{}
			dst[k] = target
		}
		for sk := range target {
			if sub[sk] != Local {
				delete(target, sk)
			}
		}
	}
	for k, v := range shared {
		sub, mixed := mixedSections[k]
		if !mixed {
			if sectionScopes[k] != Local {
				dst[k] = v
			}
			continue
		}
		obj, _ := v.(map[string]any)
		target := dst[k].(map[string]any)
		for sk, sv := range obj {
			if sub[sk] != Local {
				target[sk] = sv
			}
		}
	}
}

// overlayDeep copies src over dst, merging objects one level deep (section
// keys) and replacing everything else.
func overlayDeep(dst, src map[string]any) {
	for k, v := range src {
		if obj, ok := v.(map[string]any); ok {
			if target, ok := dst[k].(map[string]any); ok {
				for sk, sv := range obj {
					target[sk] = sv
				}
				continue
			}
		}
		dst[k] = v
	}
}

func toDoc(c Config) map[string]any {
	b, _ := json.Marshal(c)
	var doc map[string]any
	_ = json.Unmarshal(b, &doc)
	return doc
}

func syncDerived(c *Config) {
	if c.LiveTV.TimeshiftMinutes != nil {
		minutes := c.LiveTV.EffectiveTimeshiftMinutes()
		c.LiveTV.TimeshiftMinutes = &minutes
	}
	c.Catalog.ReleaseMode = c.Availability.ModeFor("movie")
	c.Catalog.HomeReleaseOffsetDays = c.Availability.HomeReleaseOffsetDays
	c.LLM.BuiltIn = false
	if c.LLM.HasOwnerChatSettings() {
		c.LLM.OwnerConfigured = true
	}
}

func fromDoc(doc map[string]any) (Config, error) {
	b, err := json.Marshal(doc)
	if err != nil {
		return Config{}, err
	}
	var c Config
	err = json.Unmarshal(b, &c)
	syncDerived(&c)
	return c, err
}

// SharedJSON is the cluster-shared part of c as JSON (unsealed).
func SharedJSON(c Config) []byte {
	shared, _ := splitDoc(toDoc(c))
	b, _ := json.Marshal(shared)
	return b
}

// MergeShared returns local with every shared setting taken from the
// shared JSON document (as produced by SharedJSON). Shared settings the
// document lacks (written by an older version) take their defaults;
// node-local keys in the document are ignored.
func MergeShared(local Config, sharedJSON []byte) (Config, error) {
	c, _, err := mergeShared(local, sharedJSON)
	return c, err
}

// mergeShared is MergeShared reporting what settling the document's quality
// profiles changed: a document written by a release that predates
// per-media profiles or the Radarr/Sonarr-standard ranking is never run as
// is (see normalizeQualityDocument and resetPreStandardQuality).
func mergeShared(local Config, sharedJSON []byte) (Config, []string, error) {
	var shared map[string]any
	if err := json.Unmarshal(sharedJSON, &shared); err != nil {
		return Config{}, nil, err
	}
	stripRetiredLiveTV(shared)
	upgradeClientIdentity(shared)
	upgradeFrontendPublishedAddresses(shared)
	keepStoredAutoUpdate(shared)
	migrateExtrasDefaultOn(shared)
	migrateMediaDelivery(shared)
	migrateUsenetMetered(shared)
	resetPreStandardQuality(shared)
	settled := normalizeSharedDocument(shared)
	base, _ := splitDoc(toDoc(Defaults("")))
	overlayDeep(base, shared)
	doc := toDoc(local)
	overlayShared(doc, base)
	c, err := fromDoc(doc)
	return c, settled, err
}
