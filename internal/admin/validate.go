package admin

import (
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/remote"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// FieldError is one validation problem, addressed by dotted field path.
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
	Item    string `json:"item,omitempty"`
}

func (e FieldError) Error() string { return e.Field + ": " + e.Message }

type validator struct{ errs []FieldError }

func (v *validator) qualityLimits(field string, l config.QualityLimits) {
	switch l.MaxHeight {
	case 0, 480, 720, 1080, 2160:
	default:
		v.add(field+".maxHeight", "must be 0, 480, 720, 1080 or 2160")
	}
	if l.MaxBitrateKbps < 0 {
		v.add(field+".maxBitrateKbps", "must be >= 0")
	}
}

func (v *validator) add(field, format string, args ...any) {
	v.errs = append(v.errs, FieldError{Field: field, Message: fmt.Sprintf(format, args...)})
}
func (v *validator) port(field string, n int, allowZero bool) {
	if allowZero && n == 0 {
		return
	}
	if n < 1 || n > 65535 {
		v.add(field, "must be a port between 1 and 65535")
	}
}
func (v *validator) httpURL(field, s string, required bool) {
	if s == "" {
		if required {
			v.add(field, "is required")
		}
		return
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		v.add(field, "must be an http(s) URL")
	}
}
func (v *validator) oneOf(field, s string, allowed ...string) {
	for _, a := range allowed {
		if s == a {
			return
		}
	}
	v.add(field, "must be one of: %s", strings.Join(allowed, ", "))
}

// clock accepts an empty value (default) or a 24-hour "HH:MM" time.
func (v *validator) clock(field, s string) {
	if s == "" {
		return
	}
	if _, err := time.Parse("15:04", s); err != nil || len(s) != 5 {
		v.add(field, "must be a 24-hour time like 03:00")
	}
}

// ValidateConfig checks a candidate config for the problems the owner can
// fix in the UI. It is intentionally permissive about empty optional
// sections (an unconfigured install must remain saveable mid-wizard) and
// strict about structurally broken values.
func sortedFrontendIDs(cfg config.Config) []string {
	ids := make([]string, 0, len(cfg.Frontends))
	for id := range cfg.Frontends {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func ValidateConfig(cfg config.Config) []FieldError {
	return ValidateConfigSections(cfg, nil)
}

// ValidateConfigSections checks only the named sections. A nil scope checks
// the whole document. An empty, non-nil scope represents an unchanged write.
func ValidateConfigSections(cfg config.Config, sections []string) []FieldError {
	v := &validator{}
	for _, rule := range configChecks {
		if sections == nil || slices.Contains(sections, rule.section) {
			rule.check(v, cfg)
		}
	}
	return labelConfigItems(cfg, v.errs)
}

func validateNewSourceIDs(prev, next config.Config, scope []string) []FieldError {
	var v validator
	if slices.Contains(scope, "usenet") {
		checkNewSourceIDs(&v, "usenet.providers", prev.Usenet.Providers, next.Usenet.Providers, func(p config.UsenetProvider) string { return p.ID })
	}
	if slices.Contains(scope, "debrid") {
		checkNewSourceIDs(&v, "debrid.providers", prev.Debrid.Providers, next.Debrid.Providers, func(p config.DebridProvider) string { return p.ID })
	}
	if slices.Contains(scope, "indexers") {
		checkNewSourceIDs(&v, "indexers", prev.Indexers, next.Indexers, func(p config.Indexer) string { return p.ID })
	}
	return v.errs
}

func checkNewSourceIDs[T any](v *validator, path string, prev, next []T, id func(T) string) {
	existing := make(map[string]bool, len(prev))
	for _, row := range prev {
		existing[id(row)] = true
	}
	for i, row := range next {
		if key := id(row); key != "" && !existing[key] {
			if problem := config.SourceIDProblem(key, path == "indexers"); problem != "" {
				v.add(fmt.Sprintf("%s[%d].id", path, i), "%s", problem)
			}
		}
	}
}

// labelConfigItems gives list validation errors the owner's record name. If a
// row is unnamed, its service kind is still more useful than only its position.
func labelConfigItems(cfg config.Config, errs []FieldError) []FieldError {
	for i := range errs {
		var item string
		var position int
		switch {
		case scanListPosition(errs[i].Field, "debrid.providers", &position) && position < len(cfg.Debrid.Providers):
			row := cfg.Debrid.Providers[position]
			item = firstNonempty(row.Name, displayServiceType(row.Kind))
		case scanListPosition(errs[i].Field, "usenet.providers", &position) && position < len(cfg.Usenet.Providers):
			row := cfg.Usenet.Providers[position]
			item = firstNonempty(row.Name, "Usenet")
		case scanListPosition(errs[i].Field, "indexers", &position) && position < len(cfg.Indexers):
			row := cfg.Indexers[position]
			item = firstNonempty(row.Name, displayServiceType(row.Kind), displayServiceType(row.Protocol), "Newznab")
		case scanListPosition(errs[i].Field, "subtitles.providers", &position) && position < len(cfg.Subtitles.Providers):
			row := cfg.Subtitles.Providers[position]
			item = firstNonempty(row.Name, displayServiceType(row.Kind))
		case scanListPosition(errs[i].Field, "quality.profiles", &position) && position < len(cfg.Quality.Profiles):
			item = cfg.Quality.Profiles[position].Name
		case scanListPosition(errs[i].Field, "quality.rules", &position) && position < len(cfg.Quality.Rules):
			row := cfg.Quality.Rules[position]
			item = firstNonempty(row.Name, row.Profile)
		case scanListPosition(errs[i].Field, "quality.databases", &position) && position < len(cfg.Quality.Databases):
			row := cfg.Quality.Databases[position]
			item = firstNonempty(row.Name, row.ID)
		case scanListPosition(errs[i].Field, "clients.overrides", &position) && position < len(cfg.Clients.Overrides):
			row := cfg.Clients.Overrides[position]
			item = firstNonempty(row.Product, row.Platform, row.Device, row.ID)
		}
		errs[i].Item = strings.TrimSpace(item)
	}
	return errs
}

func scanListPosition(field, list string, position *int) bool {
	_, err := fmt.Sscanf(field, list+"[%d]", position)
	return err == nil
}

func firstNonempty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func displayServiceType(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	return strings.ToUpper(value[:1]) + value[1:]
}

// A shared-mode cache edit replaces both policies and uses the node mount path.
func configValidationScope(cfg config.Config, sections []string) []string {
	if cfg.Cache.Storage == "shared" && slices.Contains(sections, "cache") && !slices.Contains(sections, "sharedCache") {
		return append(slices.Clone(sections), "sharedCache")
	}
	return sections
}

func (h *Handler) savedConfigWarnings(cfg config.Config, sections []string) []FieldError {
	warnings := ValidateConfigSections(cfg, sections)
	if h.deps.ValidateSaved != nil {
		warnings = append(warnings, h.deps.ValidateSaved(cfg, sections)...)
	}
	return labelConfigItems(cfg, warnings)
}

var configChecks = []struct {
	section string
	check   func(*validator, config.Config)
}{
	{"usenet", (*validator).checkReleaseHealth},
	{"subtitles", (*validator).checkSubtitles},
	{"liveTV", (*validator).checkLiveTV},
	{"posters", (*validator).checkPosters},
	{"availability", (*validator).checkAvailability},
	{"sharedCache", (*validator).checkSharedCache},
	{"server", (*validator).checkServer},
	{"outbound", (*validator).checkOutbound},
	{"plex", (*validator).checkPlex},
	{"frontends", (*validator).checkFrontends},
	{"usenet", (*validator).checkUsenet},
	{"clientIdentity", (*validator).checkClientIdentity},
	{"indexers", (*validator).checkIndexers},
	{"prowlarr", (*validator).checkProwlarr},
	{"indexerSites", (*validator).checkIndexerSites},
	{"debrid", (*validator).checkDebrid},
	{"cache", (*validator).checkCache},
	{"catalog", (*validator).checkCatalog},
	{"resolver", (*validator).checkResolver},
	{"quality", (*validator).checkQuality},
	{"transcode", (*validator).checkTranscode},
	{"downloads", (*validator).checkDownloads},
	{"server", (*validator).checkStreamRetention},
	{"transcode", (*validator).checkTranscodeLimits},
	{"llm", (*validator).checkLLM},
	{"simkl", (*validator).checkSimkl},
	{"trakt", (*validator).checkTrakt},
	{"updates", (*validator).checkUpdates},
	{"clients", (*validator).checkClients},
	{"remuxdb", (*validator).checkRemuxDB},
	{"telemetry", (*validator).checkTelemetry},
}

func (v *validator) checkReleaseHealth(cfg config.Config) {
	rh := cfg.Usenet.ReleaseHealth
	if len(rh.BlocklistURLs) > config.MaxReleaseBlocklistURLs {
		v.add("usenet.releaseHealth.blocklistUrls", "at most eight URLs are allowed")
	}
	for _, raw := range rh.BlocklistURLs {
		if !config.ReleaseHealthURL(raw) {
			v.add("usenet.releaseHealth.blocklistUrls", "must contain HTTP or HTTPS URLs")
			break
		}
	}
	if rh.HubURL != "" && !config.ReleaseHealthURL(rh.HubURL) {
		v.add("usenet.releaseHealth.hubUrl", "must be an HTTP or HTTPS URL")
	}
}

func (v *validator) checkSubtitles(cfg config.Config) {
	ids := map[string]bool{}
	openSubtitles := false
	subdl := false
	subsource := false
	napisy24 := false
	napiprojekt := false
	for i, provider := range cfg.Subtitles.Providers {
		field := fmt.Sprintf("subtitles.providers[%d]", i)
		if strings.TrimSpace(provider.ID) == "" || ids[provider.ID] {
			v.add(field+".id", "must be unique and nonempty")
		}
		ids[provider.ID] = true
		switch provider.Kind {
		case config.SubtitleProviderOpenSubtitles:
			if openSubtitles {
				v.add(field+".kind", "OpenSubtitles can only appear once")
			}
			openSubtitles = true
		case config.SubtitleProviderSubDL:
			if subdl {
				v.add(field+".kind", "SubDL can only appear once")
			}
			subdl = true
		case config.SubtitleProviderSubSource:
			if subsource {
				v.add(field+".kind", "SubSource can only appear once")
			}
			subsource = true
		case config.SubtitleProviderNapisy24:
			if napisy24 {
				v.add(field+".kind", "Napisy24 can only appear once")
			}
			napisy24 = true
		case config.SubtitleProviderNapiProjekt:
			if napiprojekt {
				v.add(field+".kind", "NapiProjekt can only appear once")
			}
			napiprojekt = true
		default:
			if !strings.HasPrefix(provider.Kind, "plugin:") || !strings.HasSuffix(provider.Kind, "/subtitles") || provider.ID != provider.Kind {
				v.add(field+".kind", "unknown subtitle provider")
			}
		}
	}
}

func (v *validator) checkLiveTV(cfg config.Config) {
	v.httpURL("liveTV.logoIndexUrl", cfg.LiveTV.LogoIndexURL, false)
	if len(cfg.LiveTV.LogoHosts) > 16 {
		v.add("liveTV.logoHosts", "at most 16 hosts")
	}
	for _, host := range cfg.LiveTV.LogoHosts {
		if _, ok := safefetch.NormalizeTrustedHost(host); !ok {
			v.add("liveTV.logoHosts", "%q must be a host or host:port, without a scheme or path", host)
		}
	}
	if !config.ValidLiveLatencyProfile(cfg.LiveTV.LatencyProfile) {
		v.add("liveTV.latencyProfile", "must be auto, low or stable")
	}
	if !config.ValidLiveTVStability(cfg.LiveTV.Stability) {
		v.add("liveTV.stability", "must be fastest, balanced or rocksolid")
	}
	if dvr := cfg.LiveTV.DVR; dvr.Path != "" && !filepath.IsAbs(dvr.Path) {
		v.add("liveTV.dvr.path", "must be an absolute folder path")
	}
	if dvr := cfg.LiveTV.DVR; dvr.PrePadSeconds < 0 || dvr.PrePadSeconds > 10800 || dvr.PostPadSeconds < 0 || dvr.PostPadSeconds > 10800 {
		v.add("liveTV.dvr", "padding must be between 0 and 10800 seconds")
	}
	if dvr := cfg.LiveTV.DVR; dvr.MaxGB < 0 || dvr.MinFreeGB < -1 || int64(dvr.MaxGB) >= 1<<33 || int64(dvr.MinFreeGB) >= 1<<33 {
		v.add("liveTV.dvr", "storage limits are out of range")
	}
}

func (v *validator) checkPosters(cfg config.Config) {
	if err := cfg.Posters.Validate(); err != nil {
		v.add("posters", "%s", err.Error())
	}
}

func (v *validator) checkAvailability(cfg config.Config) {
	a := cfg.Availability
	if a.MovieEvidenceDays < 0 || a.MovieEvidenceDays > 366 {
		v.add("availability.movieEvidenceDays", "must be between 1 and 366 days (0 uses the default)")
	}
	if a.HomeReleaseOffsetDays < -366 || a.HomeReleaseOffsetDays > 366 {
		v.add("availability.homeReleaseOffsetDays", "must be between -366 and 366 days")
	}
	if a.PollMinutes < 5 || a.PollMinutes > 1440 {
		v.add("availability.pollMinutes", "must be between 5 and 1440 minutes")
	}
	if a.MaxPages < 1 || a.MaxPages > 20 {
		v.add("availability.maxPages", "must be between 1 and 20")
	}
	for key, n := range map[string]int{"feedRequests": a.FeedRequests, "checkRequests": a.CheckRequests, "grabs": a.Grabs, "checks": a.Checks, "pluginUsenetChecks": a.PluginUsenetChecks} {
		if n < 0 || n > 100000 {
			v.add("availability."+key, "must be between 0 and 100000 (0 disables this work)")
		}
	}
	if a.CheckBytes < 0 || a.CheckBytes > 100<<30 {
		v.add("availability.checkBytes", "must be between 0 and 100 GiB")
	}
	if a.ReservePercent < 0 || a.ReservePercent > 99 {
		v.add("availability.reservePercent", "must be between 0 and 99")
	}
	switch a.Effort {
	case "", "gentle", "normal", "unlimited", "custom":
	default:
		v.add("availability.effort", "must be gentle, normal, unlimited, or custom")
	}
	for _, m := range []struct{ field, val string }{
		{"availability.mode", a.Mode},
		{"availability.movieMode", a.MovieMode},
		{"availability.showMode", a.ShowMode},
	} {
		switch m.val {
		case "", config.ModePlayable, config.ModeDigital, config.ModeImmediate:
		default:
			v.add(m.field, "must be playable, digital, or immediate")
		}
	}
}

func (v *validator) checkSharedCache(cfg config.Config) {
	if cfg.SharedCache != nil {
		shared := *cfg.SharedCache
		shared.Dir, shared.Storage = cfg.Cache.Dir, ""
		v.cache("sharedCache", shared)
	}
}

func (v *validator) checkServer(cfg config.Config) {
	for _, problem := range config.ValidateOwner(cfg.Server.Contact) {
		v.add("server.contact."+problem.Field, "%s", problem.Message)
	}
	v.port("server.port", cfg.Server.Port, false)
	v.port("server.consolePort", cfg.Server.ConsolePort, true)
	if cfg.Server.ConsolePort > 0 && cfg.Server.ConsolePort == cfg.Server.Port {
		v.add("server.consolePort", "must be different from the main server port")
	}
	if cfg.Server.DisableConsoleOnMainPort && cfg.Server.ConsolePort == 0 {
		v.add("server.disableConsoleOnMainPort", "requires a dedicated console port")
	}
	v.port("server.privatePort", cfg.Server.PrivatePort, true)
	if cfg.Server.PrivatePort > 0 && cfg.Server.PrivatePort == cfg.Server.Port {
		v.add("server.privatePort", "must be different from the main server port")
	}
	if cfg.Server.PrivatePort > 0 && cfg.Server.ConsolePort > 0 && cfg.Server.PrivatePort == cfg.Server.ConsolePort {
		v.add("server.privatePort", "must be different from the console port")
	}
	if _, err := frameOrigins(cfg.Server.WebFrameOrigins); err != nil {
		v.add("server.webFrameOrigins", "%s", err)
	}
	for _, raw := range cfg.Server.TrustedProxyCIDRs {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if err := identity.ValidateProxyEntry(raw); err != nil {
			v.add("server.trustedProxyCIDRs", "%s", err)
			break
		}
	}
	for _, raw := range cfg.Server.HomeNetworks {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if err := clientnet.ValidateHomeEntry(raw); err != nil {
			v.add("server.homeNetworks", "%s", err)
			break
		}
	}
	if strings.TrimSpace(cfg.Server.FriendlyName) == "" {
		v.add("server.friendlyName", "is required")
	}
	// The environment accepts slog's level offsets as well as the four console choices.
	if envLevel, locked := config.EnvLogLevel(); cfg.Server.LogLevel != "" && (!locked || cfg.Server.LogLevel != strings.ToLower(envLevel.String())) {
		v.oneOf("server.logLevel", cfg.Server.LogLevel, "debug", "info", "warn", "error")
	}
	if cfg.Server.DefaultStreamLimit < 0 {
		v.add("server.defaultStreamLimit", "must be >= 0")
	}
	if cfg.Server.MaxStreams < 0 {
		v.add("server.maxStreams", "must be >= 0")
	}
	if cfg.Server.ClusterWeight < 0 || cfg.Server.ClusterWeight > 100 {
		v.add("server.clusterWeight", "must be between 0 and 100")
	}
}

func (v *validator) checkOutbound(cfg config.Config) {
	for _, p := range cfg.Outbound.Problems() {
		v.add(p.Field, "%s", p.Message)
	}
}

func (v *validator) checkPlex(cfg config.Config) {
	v.port("plex.publicPort", cfg.Plex.PublicPort, true)
	if cfg.Plex.SecureConnections != "" {
		v.oneOf("plex.secureConnections", cfg.Plex.SecureConnections, "required", "preferred", "disabled")
	}
	for _, raw := range cfg.Plex.CustomURLs {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if err := remote.ValidateSavedCustomURL(raw); err != nil {
			v.add("plex.customUrls", "Enter full http:// or https:// server URLs, separated by commas.")
			break
		}
	}
}

func (v *validator) checkFrontends(cfg config.Config) {
	for _, id := range sortedFrontendIDs(cfg) {
		fe := cfg.Frontends[id]
		if len(fe.PublishedAddresses) > 16 {
			v.add("frontends."+id+".publishedAddresses", "Enter at most 16 published addresses.")
		}
		for _, raw := range fe.PublishedAddresses {
			if strings.TrimSpace(raw) == "" {
				continue
			}
			if _, err := remote.ParsePublishedURL(raw); err != nil {
				v.add("frontends."+id+".publishedAddresses", "Enter full http:// or https:// addresses, with an optional path.")
				break
			}
		}
		raw := fe.PublicURL
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if _, err := remote.ParsePublishedURL(raw); err != nil {
			v.add("frontends."+id+".publicUrl", "Enter a full http:// or https:// address, or leave it blank.")
		}
	}
}

func (v *validator) checkUsenet(cfg config.Config) {
	if mode := cfg.Usenet.LoadMode; mode != "" {
		v.oneOf("usenet.loadMode", mode, config.UsenetLoadInOrder, config.UsenetLoadBalanced)
	}
	for _, b := range []struct {
		key           string
		val, low, max int
	}{
		{"usenet.readAheadParallel", cfg.Usenet.ReadAheadParallel, 1, config.MaxUsenetReadAheadParallel},
		{"usenet.readParallel", cfg.Usenet.ReadParallel, 1, config.MaxUsenetReadParallel},
		{"usenet.prefetchParallel", cfg.Usenet.PrefetchParallel, 1, config.MaxUsenetPrefetchParallel},
		{"usenet.prefetchSharePercent", cfg.Usenet.PrefetchSharePercent, config.MinUsenetPrefetchSharePercent, config.MaxUsenetPrefetchSharePercent},
	} {
		// 0 keeps the default.
		if b.val < 0 || b.val > b.max || (b.val > 0 && b.val < b.low) {
			v.add(b.key, "must be 0 (the default) or between %d and %d", b.low, b.max)
		}
	}
	seenProv := map[string]bool{}
	for i, p := range cfg.Usenet.Providers {
		f := fmt.Sprintf("usenet.providers[%d]", i)
		if strings.TrimSpace(p.Host) == "" {
			v.add(f+".host", "is required")
		}
		v.port(f+".port", p.Port, false)
		if p.Connections < 0 || p.Connections > 500 {
			v.add(f+".connections", "must be between 0 and 500")
		}
		if p.ID != "" {
			if seenProv[p.ID] {
				v.add(f+".id", "duplicate provider id %q", p.ID)
			}
			seenProv[p.ID] = true
		}
	}
}

func (v *validator) checkClientIdentity(cfg config.Config) {
	for _, e := range cfg.ClientIdentity.Validate() {
		v.add("clientIdentity."+e.Field, "%s", e.Message)
	}
}

func (v *validator) checkIndexers(cfg config.Config) {
	seenIx := map[string]bool{}
	for i, ix := range cfg.Indexers {
		f := fmt.Sprintf("indexers[%d]", i)
		v.httpURL(f+".url", ix.URL, true)
		if ix.Kind != "" {
			v.oneOf(f+".kind", ix.Kind, config.IndexerKindNewznab, config.IndexerKindCardigann, config.IndexerKindStremio, config.IndexerKindZilean)
		}
		if ix.IsStremio() && ix.Protocol != "" && ix.Protocol != "torrent" {
			v.add(f+".protocol", "must be torrent for a Stremio addon")
		}
		if ix.UseAddonOrder && !ix.IsStremio() {
			v.add(f+".useAddonOrder", "is only supported for a Stremio addon")
		}
		if ix.IsZilean() && ix.Protocol != "" && ix.Protocol != "torrent" {
			v.add(f+".protocol", "must be torrent for a Zilean instance")
		}
		if ix.IsBuiltin() && strings.TrimSpace(ix.Definition) == "" {
			v.add(f+".definition", "is required for a built-in site")
		}
		if ix.DailyLimit < 0 {
			v.add(f+".dailyLimit", "must be >= 0")
		}
		if ix.UnlimitedDailyLimit && ix.DailyLimit > 0 {
			v.add(f+".dailyLimit", "must be 0 when unlimitedDailyLimit is true")
		}
		if ix.DailyGrabs < 0 {
			v.add(f+".dailyGrabs", "must be >= 0")
		}
		if problem := config.IndexerTimeoutProblem(ix.TimeoutSeconds); problem != "" {
			v.add(f+".timeoutSeconds", "%s", problem)
		}
		if ix.Protocol != "" {
			v.oneOf(f+".protocol", ix.Protocol, "usenet", "torrent")
		}
		if ix.ID != "" {
			if seenIx[ix.ID] {
				v.add(f+".id", "duplicate indexer id %q", ix.ID)
			}
			seenIx[ix.ID] = true
		}
	}
}

func (v *validator) checkProwlarr(cfg config.Config) {
	p := cfg.Prowlarr
	v.httpURL("prowlarr.url", p.URL, false)
	if p.DailyLimit < 0 {
		v.add("prowlarr.dailyLimit", "must be >= 0")
	}
	if p.UnlimitedDailyLimit && p.DailyLimit > 0 {
		v.add("prowlarr.dailyLimit", "must be 0 when unlimitedDailyLimit is true")
	}
	if p.DailyGrabs < 0 {
		v.add("prowlarr.dailyGrabs", "must be >= 0")
	}
}

func (v *validator) checkIndexerSites(cfg config.Config) {
	v.httpURL("indexerSites.definitionsUrl", cfg.IndexerSites.DefinitionsURL, false)
	v.httpURL("indexerSites.flareSolverrUrl", cfg.IndexerSites.FlareSolverrURL, false)
}

func (v *validator) checkDebrid(cfg config.Config) {
	for _, problem := range cfg.Debrid.ProviderProblems() {
		v.add(problem.Field, "%s", problem.Message)
	}
	if cfg.Debrid.ChunkBytes != 0 && (cfg.Debrid.ChunkBytes < 256<<10 || cfg.Debrid.ChunkBytes > 64<<20) {
		v.add("debrid.chunkBytes", "must be between 256 KiB and 64 MiB")
	}
	if cfg.Debrid.MaxConnections < 0 || cfg.Debrid.MaxConnections > 16 {
		v.add("debrid.maxConnections", "must be between 0 and 16")
	}
	if cfg.Debrid.ReadAheadChunks > 32 {
		v.add("debrid.readAheadChunks", "must be at most 32")
	}
	if problem := cfg.Debrid.RealDebridSkipAddNamesProblem(); problem != "" {
		v.add("debrid.realDebridSkipAddNames", "%s", problem)
	}
}

func (v *validator) checkCache(cfg config.Config) {
	v.cache("cache", cfg.EffectiveCache())
}

func (v *validator) checkCatalog(cfg config.Config) {
	if cfg.Catalog.MinPopularity < 0 {
		v.add("catalog.minPopularity", "must be >= 0")
	}
	if cfg.Catalog.MinVotes < 0 {
		v.add("catalog.minVotes", "must be >= 0")
	}
}

func (v *validator) checkResolver(cfg config.Config) {
	if cfg.Resolver.HealthSamples < 0 {
		v.add("resolver.healthSamples", "must be >= 0")
	}
	if !config.ValidSourcePreference(cfg.Resolver.SourcePreference) {
		v.add("resolver.sourcePreference", `must be "auto", "usenet", "debrid" or "iptv"`)
	}
	if cfg.Resolver.SourceAlwaysFirst && cfg.Resolver.SourcePreference != "usenet" && cfg.Resolver.SourcePreference != "debrid" {
		v.add("resolver.sourceAlwaysFirst", `needs sourcePreference "usenet" or "debrid"`)
	}
	if cfg.Resolver.SourceScoreMargin < 0 {
		v.add("resolver.sourceScoreMargin", "must be >= 0")
	}
	if cfg.Resolver.MaxCandidates < 0 {
		v.add("resolver.maxCandidates", "must be >= 0")
	}
	if n := cfg.Resolver.SameQualityAlternatives; n < 0 || n > core.MaxSameQualityAlternatives {
		v.add("resolver.sameQualityAlternatives", "must be between 0 and %d", core.MaxSameQualityAlternatives)
	}
}

func (v *validator) checkQuality(cfg config.Config) {
	profiles := map[string]bool{}
	for i, p := range cfg.Quality.Profiles {
		f := fmt.Sprintf("quality.profiles[%d]", i)
		if strings.TrimSpace(p.Name) == "" {
			v.add(f+".name", "is required")
			continue
		}
		if profiles[p.Name] {
			v.add(f+".name", "duplicate profile name %q", p.Name)
		}
		profiles[p.Name] = true
		if _, err := releasepolicy.Compile(p.ReleaseRules); err != nil {
			v.add(f+".releaseRules", "%s", err)
		} else if msg := releasepolicy.Conflict(p.ReleaseRules); msg != "" {
			v.add(f+".releaseRules", "%s", msg)
		}
		if msg := core.QualityOrderError(p.QualityOrder); msg != "" {
			v.add(f+".qualityOrder", "%s", msg)
		}
		prefer := map[string]bool{}
		for _, r := range p.ReleaseRules {
			if r.Action == "prefer" {
				prefer[core.RuleFormatPrefix+r.ID] = true
			}
		}
		for id, score := range p.CustomFormatScores {
			switch {
			case score < -1e9 || score > 1e9:
				v.add(f+".customFormatScores", "%s: score must be between -1000000000 and 1000000000", id)
			case strings.HasPrefix(id, core.BuiltinFormatPrefix) && !core.IsBuiltinFormat(id):
				v.add(f+".customFormatScores", "%s is not one of Ether's formats", id)
			case strings.HasPrefix(id, core.RuleFormatPrefix) && !prefer[id]:
				v.add(f+".customFormatScores", "%s does not name a Prefer rule of this profile", id)
			}
		}
		for id := range p.PluginScores {
			if !core.IsPluginRankingStep(id) {
				v.add(f+".pluginScores", "%s is not a plugin ranking step", id)
			}
		}
		if p.MinHeight < 0 || p.MaxHeight < 0 || (p.MaxHeight > 0 && p.MinHeight > p.MaxHeight) {
			v.add(f+".minHeight", "must be <= maxHeight")
		}
		if p.MinSizeMBPerMin < 0 || p.MaxSizeMBPerMin < 0 ||
			(p.MaxSizeMBPerMin > 0 && p.MinSizeMBPerMin > p.MaxSizeMBPerMin) {
			v.add(f+".minSizeMbPerMin", "must be <= maxSizeMbPerMin")
		}
		if p.AudioLanguageMode != "" {
			v.oneOf(f+".audioLanguageMode", p.AudioLanguageMode, core.AudioLanguageModeRequired, core.AudioLanguageModePreferred)
		}
		if p.ThreeDMode != "" {
			v.oneOf(f+".threeDMode", p.ThreeDMode, core.ThreeDOff, core.ThreeDPrefer, core.ThreeDRequire)
		}
		if p.EpisodeMinSizeMBPerMin < 0 || p.EpisodeMaxSizeMBPerMin < 0 ||
			(p.EpisodeMaxSizeMBPerMin > 0 && p.EpisodeMinSizeMBPerMin > p.EpisodeMaxSizeMBPerMin) {
			v.add(f+".episodeMinSizeMbPerMin", "must be <= episodeMaxSizeMbPerMin")
		}
	}
	exists := func(name string) bool {
		_, ok := core.FindProfile(cfg.Quality.Profiles, name)
		return ok
	}
	if len(profiles) > 0 && strings.TrimSpace(cfg.Quality.Default) == "" {
		v.add("quality.default", "is required")
	} else if cfg.Quality.Default != "" && len(profiles) > 0 && !exists(cfg.Quality.Default) {
		v.add("quality.default", "names a profile that does not exist")
	}
	if cfg.Quality.DefaultAway != "" && len(profiles) > 0 && !exists(cfg.Quality.DefaultAway) {
		v.add("quality.defaultAway", "names a profile that does not exist")
	}
	v.qualityLimits("quality.defaultLimits", cfg.Quality.DefaultLimits)
	v.qualityLimits("quality.defaultAwayLimits", cfg.Quality.DefaultAwayLimits)
	ruleIDs := map[string]bool{}
	for i, r := range cfg.Quality.Rules {
		f := fmt.Sprintf("quality.rules[%d]", i)
		if r.ID != "" {
			if r.ID == "default" || r.ID == "defaultAway" {
				v.add(f+".id", "is reserved for a fallback row")
			} else if ruleIDs[r.ID] {
				v.add(f+".id", "is used by another rule")
			}
			ruleIDs[r.ID] = true
		}
		v.oneOf(f+".where", r.Where, "", config.WhereHome, config.WhereAway)
		v.oneOf(f+".kind", r.Kind, "", config.KindMovie, config.KindEpisode)
		if r.Profile == "" && !r.HasLimits() {
			v.add(f+".profile", "choose a profile or at least one limit")
		} else if r.Profile != "" && len(profiles) > 0 && !exists(r.Profile) {
			v.add(f+".profile", "names a profile that does not exist")
		}
		v.qualityLimits(f, r.Limits())
		for j, d := range r.Devices {
			n := 0
			for _, s := range []string{d.Group, d.Type, d.App, d.Client, d.Contains} {
				if strings.TrimSpace(s) != "" {
					n++
				}
			}
			if n != 1 {
				v.add(fmt.Sprintf("%s.devices[%d]", f, j), "must name exactly one device kind, type, app, device or text")
			}
			if d.Group != "" {
				v.oneOf(fmt.Sprintf("%s.devices[%d].group", f, j), d.Group, "tv", "mobile", "computer")
			}
		}
		if r.ExceptLibraries && len(r.Libraries) == 0 {
			v.add(f+".libraries", "choose the libraries to leave out")
		}
		if r.ExceptViewers && len(r.Viewers) == 0 {
			v.add(f+".viewers", "choose the viewers to leave out")
		}
		if r.ExceptDevices && len(r.Devices) == 0 {
			v.add(f+".devices", "choose the devices to leave out")
		}
	}
	dbIDs := map[string]bool{}
	for i, d := range cfg.Quality.Databases {
		f := fmt.Sprintf("quality.databases[%d]", i)
		if strings.TrimSpace(d.ID) == "" || dbIDs[d.ID] {
			v.add(f+".id", "must be unique and not empty")
		}
		dbIDs[d.ID] = true
		if !validProfileDatabaseRepo(d.Repo) {
			v.add(f+".repo", "must be https://github.com/<owner>/<repo> or an https tarball URL")
		}
	}
	if cfg.Quality.Sync.Enabled && time.Duration(cfg.Quality.Sync.Interval) <= 0 {
		v.add("quality.sync.interval", "must be positive when sync is enabled")
	}
}

func (v *validator) checkTranscode(cfg config.Config) {
	if cfg.Transcode.VideoTranscoding != "" {
		v.oneOf("transcode.videoTranscoding", cfg.Transcode.VideoTranscoding, "on", "off")
	}
	if cfg.Transcode.HWAccel != "" {
		v.oneOf("transcode.hwAccel", cfg.Transcode.HWAccel, "auto", "none", "videotoolbox", "nvenc", "qsv", "vaapi")
	}
	if n := cfg.Transcode.PauseReleaseMinutes; n < 0 || n > 1440 {
		v.add("transcode.pauseReleaseMinutes", "must be between 0 and 1440")
	}
	if cfg.Transcode.MaxTranscodes < config.AutomaticTranscodes {
		v.add("transcode.maxTranscodes", "must be -1 for automatic, 0 for no limit, or a number")
	}
}

func (v *validator) checkDownloads(cfg config.Config) {
	if cfg.Downloads.LimitUnit != "" {
		v.oneOf("downloads.limitUnit", cfg.Downloads.LimitUnit, "titles", "gb")
	}
	if cfg.Downloads.LimitPeriod != "" {
		v.oneOf("downloads.limitPeriod", cfg.Downloads.LimitPeriod, "day", "month")
	}
	if cfg.Downloads.LimitAmount < 0 || cfg.Downloads.LimitAmount > 100000 {
		v.add("downloads.limitAmount", "must be between 0 and 100000")
	}
}

func (v *validator) checkStreamRetention(cfg config.Config) {
	if cfg.Server.MediaDelivery != "" {
		v.oneOf("server.mediaDelivery", cfg.Server.MediaDelivery, config.DeliveryRelay, config.DeliveryAuto, config.DeliveryRedirect)
	}
	if n := cfg.Server.PausedStreamMinutes; n != 0 && (n < 2 || n > 1440) {
		v.add("server.pausedStreamMinutes", "must be 0 (default) or between 2 and 1440")
	}
	if n := cfg.Server.ResumeAfterSeconds; n < 0 || n > 3600 {
		v.add("server.resumeAfterSeconds", "must be between 0 and 3600")
	}
}

func (v *validator) checkTranscodeLimits(cfg config.Config) {
	if cfg.Transcode.RemoteMaxBitrateKbps < 0 {
		v.add("transcode.remoteMaxBitrateKbps", "must be >= 0")
	}
	if n := cfg.Transcode.ThrottleSeconds; n != 0 && (n < 16 || n > 600) {
		v.add("transcode.throttleSeconds", "must be 0 (built-in) or between 16 and 600")
	}
	if cfg.Transcode.RemoteUploadBudgetKbps < 0 {
		v.add("transcode.remoteUploadBudgetKbps", "must be >= 0")
	}
	rtx := cfg.Transcode.RTXVideo
	if rtx.Mode != "" {
		v.oneOf("transcode.rtxVideo.mode", rtx.Mode, "off", "auto", "on")
	}
	for _, limit := range []struct {
		name            string
		value, min, max int
	}{
		{"sourceMaxHeight", rtx.SourceMaxHeight, 144, 2160},
		{"targetMaxHeight", rtx.TargetMaxHeight, 144, 2160},
		{"maxConcurrent", rtx.MaxConcurrent, 1, 8},
	} {
		if limit.value != 0 && (limit.value < limit.min || limit.value > limit.max) {
			v.add("transcode.rtxVideo."+limit.name, "must be between %d and %d (0 uses the default)", limit.min, limit.max)
		}
	}
	switch rtx.Quality {
	case 0, 1, 2, 3, 4, 21, 23:
	default:
		v.add("transcode.rtxVideo.quality", "must be 1, 2, 3, 4, 21 or 23 (0 uses the default)")
	}
}

func (v *validator) checkLLM(cfg config.Config) {
	if n := cfg.LLM.AnswerTokens; n != 0 && n < config.MinAnswerTokens {
		v.add("llm.answerTokens", "must be empty for no limit, or at least %d", config.MinAnswerTokens)
	}
	if p, ok := config.LookupLLMProvider(cfg.LLM.Provider); !ok {
		v.add("llm.provider", "is not a supported provider")
	} else {
		if p.Local {
			v.httpURL("llm.baseUrl", cfg.LLM.BaseURL, cfg.LLM.Enabled && p.RequiresBaseURL)
		}
		if cfg.LLM.Enabled {
			if p.NeedsKey && strings.TrimSpace(cfg.LLM.APIKey) == "" {
				v.add("llm.apiKey", "is required for %s", p.Label)
			}
			if strings.TrimSpace(cfg.LLM.Model) == "" {
				v.add("llm.model", "is required when the language model is enabled")
			}
		}
	}
}

func (v *validator) checkSimkl(cfg config.Config) {
	if cfg.Simkl.Enabled && strings.TrimSpace(cfg.Simkl.ClientID) == "" {
		v.add("simkl.clientId", "is required when Simkl is enabled")
	}
}

func (v *validator) checkRemuxDB(cfg config.Config) {
	raw := strings.TrimSpace(cfg.RemuxDB.BaseURL)
	if raw == "" {
		return
	}
	v.httpURL("remuxdb.baseUrl", raw, false)
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		v.add("remuxdb.baseUrl", "must not include credentials")
	}
}

func (v *validator) checkTelemetry(cfg config.Config) {
	if raw := strings.TrimSpace(cfg.Telemetry.Endpoint); raw != "" && !config.TelemetryEndpointValid(raw) {
		v.add("telemetry.endpoint", "must be an http(s) URL without credentials")
	}
}

func (v *validator) checkTrakt(cfg config.Config) {
	if cfg.Trakt.Enabled && strings.TrimSpace(cfg.Trakt.ClientID) == "" {
		v.add("trakt.clientId", "is required when Trakt is enabled")
	}
}

func (v *validator) checkUpdates(cfg config.Config) {
	if cfg.Updates.Channel != "" {
		v.oneOf("updates.channel", cfg.Updates.Channel, "stable", "beta")
	}
	if cfg.Updates.FeedURL != "" {
		v.httpURL("updates.feedUrl", cfg.Updates.FeedURL, false)
	}
	v.clock("updates.maintenanceStart", cfg.Updates.MaintenanceStart)
	v.clock("updates.maintenanceEnd", cfg.Updates.MaintenanceEnd)
	if cfg.Updates.MaxDrain < 0 {
		v.add("updates.maxDrain", "must not be negative")
	}
	// Migrated shared settings and their copies must not consume the owner's
	// existing allowance. Bound the total separately for resource safety.
}

func (v *validator) checkClients(cfg config.Config) {
	ordinary := 0
	for _, o := range cfg.Clients.Overrides {
		if o.ProductMatch != "contains" && o.CopiedFrom == "" {
			ordinary++
		}
	}
	if ordinary > 128 || len(cfg.Clients.Overrides) > 8192 {
		v.add("clients.overrides", "must be 128 entries or fewer")
	}
	for i, o := range cfg.Clients.Overrides {
		f := fmt.Sprintf("clients.overrides[%d]", i)
		if o.ID == "" && o.Product == "" && o.Platform == "" && o.Device == "" {
			v.add(f, "needs a client id or a product, platform or device")
		}
		if o.MaxHeight < 0 || o.MaxHeight > 8640 || o.MaxBitrateKbps < 0 {
			v.add(f+".maxHeight", "is out of range")
		}
		if len(o.VideoCodecs) > 64 || len(o.AudioCodecs) > 64 || len(o.Containers) > 64 || len(o.SubtitleCodecs) > 64 || len(o.DolbyVisionProfiles) > 32 {
			v.add(f, "lists too many values")
		}
	}
}

func (v *validator) cache(section string, c config.Cache) {
	if c.Storage != "" && c.Storage != "local" && c.Storage != "shared" {
		v.add(section+".storage", "must be local or shared")
	}
	if c.Storage == "shared" && strings.TrimSpace(c.NASShare) == "" && (!filepath.IsAbs(c.Dir) || strings.Contains(c.Dir, "://")) {
		v.add(section+".dir", "use an absolute path to an already mounted NAS directory")
	}

	if c.PreloadBudgetBytes < 0 || (c.BudgetBytes > 0 && c.PreloadBudgetBytes > c.BudgetBytes) {
		v.add(section+".preloadBudgetBytes", "must fit inside the total cache budget")
	}
	if c.PreloadEnabled && (c.Mode == "off" || c.PreloadBudgetBytes <= 0) {
		v.add(section+".preloadEnabled", "requires persistent storage and a positive preload allocation")
	}
	if c.PreloadMaxTitles < 0 || c.PreloadMaxTitles > 5000 {
		v.add(section+".preloadMaxTitles", "must be between 0 and 5000")
	}
	if c.PreloadRateMiB < 0 || c.PreloadRateMiB > 10000 {
		v.add(section+".preloadRateMiB", "must be between 0 and 10000")
	}
	if c.PreloadMinFreeBytes < 0 {
		v.add(section+".preloadMinFreeBytes", "must not be negative")
	}
	if c := c.PreloadContent; c != "" && c != "mixed" && c != "movies" && c != "tv" {
		v.add(section+".preloadContent", "must be mixed, movies or tv")
	}
	if w := c.PreloadHouseholdWeight; w != nil && (*w < 0 || *w > 100) {
		v.add(section+".preloadHouseholdWeight", "must be between 0 and 100")
	}
	if m := c.PlaybackReadAheadMinutes; m != nil && (*m < 0 || *m > config.MaxPlaybackReadAheadMinutes) {
		v.add(section+".playbackReadAheadMinutes", "must be between 0 and %d minutes", config.MaxPlaybackReadAheadMinutes)
	}
	if s := c.PreloadHouseholdScope; s != "" && s != "home" && s != "all" && s != "viewers" {
		v.add(section+".preloadHouseholdScope", "must be home, all or viewers")
	}
	if c.PreloadHouseholdScope == "viewers" && c.PreloadEnabled && len(c.PreloadHouseholdViewers) == 0 {
		v.add(section+".preloadHouseholdViewers", "choose at least one viewer")
	}
	if len(c.PreloadHouseholdViewers) > 64 {
		v.add(section+".preloadHouseholdViewers", "choose at most 64 viewers")
	}
	if n := c.PreloadEpisodesAhead; n < 0 || n > 24 {
		v.add(section+".preloadEpisodesAhead", "must be between 0 and 24 (0 uses 3)")
	}
	if n := c.PreloadHistoryDays; n < 0 || n > 730 {
		v.add(section+".preloadHistoryDays", "must be between 0 and 730 (0 uses 90)")
	}
	if c.PreloadSource != "" && c.PreloadSource != "popular" && c.PreloadSource != "recent" && c.PreloadSource != "smart" {
		v.add(section+".preloadSource", "must be smart, popular or recent")
	}
	switch c.Mode {
	case "", "demand", "adaptive", "off":
	default:
		v.add(section+".mode", "must be demand, adaptive or off")
	}
	if c.RetentionDays < 0 || c.RetentionDays > 3650 {
		v.add(section+".retentionDays", "must be between 0 and 3650")
	}
	if c.ReplayBoostHours < 0 || c.ReplayBoostHours > 720 {
		v.add(section+".replayBoostHours", "must be between 0 and 720")
	}
	if c.SpeculativeWarming != "" && c.SpeculativeWarming != "on" && c.SpeculativeWarming != "off" {
		v.add(section+".speculativeWarming", "must be on or off")
	}
	if len(c.KeepWarmTitles) > 200 {
		v.add(section+".keepWarmTitles", "must contain at most 200 titles")
	}
	for _, key := range c.KeepWarmTitles {
		if key.Kind() != core.KindMovie && key.Kind() != core.KindShow {
			v.add(section+".keepWarmTitles", "must contain movie or show keys")
			break
		}
	}
	if c.DetailWarmup != "" && c.DetailWarmup != "on" && c.DetailWarmup != "off" {
		v.add(section+".detailWarmup", "must be on or off")
	}
	if c.DetailBytes < 0 || c.DetailBytes > 64<<20 {
		v.add(section+".detailBytes", "must be between 0 and 64 MiB")
	}
	if c.InProgressPinPercent < 0 || c.InProgressPinPercent > 100 {
		v.add(section+".inProgressPinPercent", "must be between 0 and 100")
	}
	if c.InProgressPinMaxAge.D() < 0 {
		v.add(section+".inProgressPinMaxAge", "must not be negative")
	}
	if strings.TrimSpace(c.Dir) == "" && (c.Storage == "local" || strings.TrimSpace(c.NASShare) == "") {
		v.add(section+".dir", "is required")
	}
	if c.MemoryBytes < 0 {
		v.add(section+".memoryBytes", "must be >= 0")
	}
	if c.BudgetBytes < 0 {
		v.add(section+".budgetBytes", "must be >= 0")
	}
	if c.PrefetchBytes < 0 {
		v.add(section+".prefetchBytes", "must be >= 0")
	}
	if c.NextEpisodeAt < 0 || c.NextEpisodeAt > 1 {
		v.add(section+".nextEpisodeAt", "must be between 0 and 1")
	}

}

// validProfileDatabaseRepo accepts a GitHub repository URL
// (https://github.com/<owner>/<repo>) or an https tarball URL.
func validProfileDatabaseRepo(repo string) bool {
	_, err := config.NormalizeProfileDatabase(repo, "")
	return err == nil
}
