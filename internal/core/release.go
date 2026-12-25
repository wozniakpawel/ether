package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
)

// Source is the release source parsed from a release name.
type Source string

const (
	SourceUnknown  Source = ""
	SourceCam      Source = "cam"      // CAM, TS, TC, HDCAM, telesync
	SourceScreener Source = "screener" // SCR, DVDSCR, R5, workprint
	SourceDVD      Source = "dvd"
	SourceHDTV     Source = "hdtv"
	SourceWEBRip   Source = "webrip"
	SourceWEBDL    Source = "webdl"
	SourceBluRay   Source = "bluray"
	SourceRemux    Source = "remux"
)

// NativeSource records source tags that custom formats distinguish within a
// playback source category.
type NativeSource string

const (
	NativeSourceTelesync  NativeSource = "telesync"
	NativeSourceTelecine  NativeSource = "telecine"
	NativeSourceWorkprint NativeSource = "workprint"
	NativeSourceRawTV     NativeSource = "raw-tv"
)

// RankPluginPrefix namespaces plugin-contributed ranking steps:
// "plugin:<plugin id>/<key>". A profile lists the steps it uses in
// QualityProfile.PluginScores; each adds the number its plugin returns for
// a release to that release's custom format score.
const RankPluginPrefix = "plugin:"

// IsPluginRankingStep reports whether step is plugin-namespaced
// ("plugin:<id>/<key>").
func IsPluginRankingStep(step string) bool {
	rest, ok := strings.CutPrefix(step, RankPluginPrefix)
	return ok && strings.Contains(rest, "/")
}

// SameReleaseCut compares edition labels for releases of the same title.
// Two unlabelled releases share the default cut; an explicit label must match.
func SameReleaseCut(a, b ReleaseInfo) bool {
	return a.Edition == b.Edition
}

// ReleaseInfo is what can be parsed from a release name.
type ReleaseInfo struct {
	Stereo3D    string   `json:"stereo3d,omitempty"`
	HardSubbed  bool     `json:"hardSubbed,omitempty"`
	Title       string   `json:"title"`
	Edition     string   `json:"edition,omitempty"`
	Year        int      `json:"year,omitempty"`
	Seasons     []int    `json:"seasons,omitempty"`
	Episodes    []int    `json:"episodes,omitempty"`
	FullSeason  bool     `json:"fullSeason,omitempty"`
	Height      int      `json:"height,omitempty"` // 480, 720, 1080, 2160
	Source      Source   `json:"source,omitempty"`
	VideoCodec  string   `json:"videoCodec,omitempty"` // h264, hevc, av1
	HDR10       bool     `json:"hdr10,omitempty"`
	DolbyVision bool     `json:"dolbyVision,omitempty"`
	AudioCodec  string   `json:"audioCodec,omitempty"` // aac, ac3, eac3, truehd, dts, dtshd
	Atmos       bool     `json:"atmos,omitempty"`
	Channels    string   `json:"channels,omitempty"` // "5.1"
	Group       string   `json:"group,omitempty"`
	Languages   []string `json:"languages,omitempty"`
	// NativeSource preserves tags that share a broad playback source.
	NativeSource NativeSource `json:"nativeSource,omitempty"`
	// SubtitleLanguages are subtitle languages a release declares without
	// claiming the audio (VOSTFR, VOSE, SUBFRENCH) (additive).
	SubtitleLanguages []string `json:"subtitleLanguages,omitempty"`
	// OriginalAudioTagged records a declaration such as VOSTFR. The
	// subtitle language says nothing about the original track's language.
	OriginalAudioTagged bool `json:"-"`
	// AbsoluteEpisodes are episode numbers counted from the series start,
	// as anime releases number them ("Show - 1071") (additive).
	AbsoluteEpisodes []int `json:"absoluteEpisodes,omitempty"`
	// AirDate is the episode broadcast date parsed from YYMMDD, YYYYMMDD, or
	// YYYY.MM.DD / YYYY-MM-DD tokens, normalized to "YYYY-MM-DD" (additive).
	AirDate    string `json:"airDate,omitempty"`
	Revision   int    `json:"revision,omitempty"`
	Cour       int    `json:"cour,omitempty"`
	Subbed     bool   `json:"subbed,omitempty"`
	Dubbed     bool   `json:"dubbed,omitempty"`
	Uncensored bool   `json:"uncensored,omitempty"`
	Proper     bool   `json:"proper,omitempty"`
	Repack     bool   `json:"repack,omitempty"`
	Container  string `json:"container,omitempty"`
	// CourRelative marks episodes counted within Cour ("S3 Part 2 - 03"),
	// not within the season ("S04.Part.2.S04E09") (additive).
	CourRelative bool `json:"courRelative,omitempty"`
}

// ReleaseOrigin describes the feed item's indexer for owner-facing display.
type ReleaseOrigin struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Release is an indexer search result for a title.
type Release struct {
	Origin *ReleaseOrigin `json:"-"`

	// RememberedVersion marks a playback pick made by a saved viewer choice.
	RememberedVersion bool `json:"-"`
	// RuntimeRejection is set on the resolver’s title-scoped rejection record.
	RuntimeRejection         string        `json:"runtimeRejection,omitempty"`
	RuntimeRejectionDuration time.Duration `json:"runtimeRejectionDuration,omitempty"`
	// LocalEpisode is the requested coordinate on a native local release,
	// which can cover several episodes under one file ID.
	LocalEpisode EpisodeNumber `json:"-"`
	// LocalFileIdentity groups console rows that read the same local file.
	// The release ID still addresses one specific library binding.
	LocalFileIdentity string `json:"-"`
	// QueueTitleKey is the resolved catalogue title or episode for debrid queue deduplication.
	QueueTitleKey RatingKey `json:"-"`
	// ScopedQueueKey and ScopedQueueLimit are assigned by the ticket host.
	ScopedQueueKey   string      `json:"-"`
	ScopedQueueLimit int64       `json:"-"`
	SourceHash       string      `json:"sourceHash,omitempty"` // SHA-256 of the fetched source descriptor, when known
	ContentID        string      `json:"contentId,omitempty"`  // cross-indexer content identity ("nzb:<sha256>" once NZB is known)
	Poster           string      `json:"poster,omitempty"`     // Usenet poster reported by indexer or NZB
	UsenetDate       time.Time   `json:"usenetDate,omitempty"` // Usenet upload timestamp when reported separately from PubDate
	Fallbacks        []Release   `json:"-"`                    // alternate indexer copies merged during multi-indexer search
	ID               string      `json:"id"`                   // stable: sha1(indexer + guid)
	GUID             string      `json:"guid"`                 // indexer guid
	GUIDAttr         string      `json:"guidAttr,omitempty"`   // plain refetch id vetted by the indexer client: the newznab guid attribute, else a bare <guid> (often a details link); never a link or a configured secret; read by search history only
	Indexer          string      `json:"indexer"`              // indexer name
	Name             string      `json:"name"`                 // release name
	NZBURL           string      `json:"nzbUrl"`
	NZBRef           string      `json:"-"` // opaque plugin NZB reference
	TorrentRef       string      `json:"-"` // opaque plugin torrent descriptor reference
	Size             int64       `json:"size"`
	PubDate          time.Time   `json:"pubDate"`
	Grabs            int         `json:"grabs,omitempty"`
	Password         bool        `json:"password,omitempty"` // indexer flagged passworded
	Category         int         `json:"category,omitempty"`
	Info             ReleaseInfo `json:"info"`
	Score            float64     `json:"score"`

	EnclosureLength int64 `json:"enclosureLength,omitempty"` // Newznab enclosure length, when positive
	// ExecutablePayload records a rejection from an already inspected NZB.
	ExecutablePayload bool `json:"executablePayload,omitempty"`

	// DisplayName overrides a synthetic Name with source-supplied display text.
	// A pointer to an empty string marks a source with no display name.
	DisplayName *string `json:"-"`

	// OwnerMatch marks a vault release explicitly attached to the target
	// title or episode by the owner.
	OwnerMatch bool `json:"-"`

	// IndexerID binds a result to its configured origin; Indexer is a display label.
	IndexerID string `json:"indexerId,omitempty"`
	// SourceOrder is the 1-based position of this result in the source's own
	// response (set for Stremio add-on results so later cache sorting or
	// batching cannot lose it). Zero means unset.
	SourceOrder int `json:"sourceOrder,omitempty"`
	// TitleIDs are movie/series identifiers reported by the indexer. They
	// must never be inferred from the search request's identifiers.
	TitleIDs IDs `json:"titleIds,omitempty"`
	// TitleIDsEchoed marks request IDs echoed by a source, not reported evidence.
	TitleIDsEchoed bool `json:"titleIdsEchoed,omitempty"`
	// StremioMovieLookup records the IMDb or TMDB ID used on the add-on's
	// movie stream route. It is lookup provenance, not a reported title ID.
	StremioMovieLookup IDs `json:"stremioMovieLookup,omitzero"`
	// StremioEpisodeIMDb is the show's IMDb ID from the episode stream request.
	// It scopes the lookup and carries no independently reported title evidence.
	StremioEpisodeIMDb string `json:"stremioEpisodeImdb,omitempty"`
	// StremioHTTPEpisodeLookup records the series ID from the episode route
	// when an HTTP link's pack label required inferring its episode number.
	StremioHTTPEpisodeLookup IDs `json:"stremioHttpEpisodeLookup,omitzero"`
	// TorrentName retains the outer anime entry name when the add-on selects a file or label.
	TorrentName string `json:"torrentName,omitempty"`
	// FileName retains the add-on's matched filename for torrent file selection.
	FileName string `json:"fileName,omitempty"`

	// Torrent releases (additive). Protocol is "" for Usenet and
	// ProtocolTorrent for Torznab results; torrents are streamed through
	// an owner-configured debrid service (internal/debrid).
	Protocol      string `json:"protocol,omitempty"`
	InfoHash      string `json:"infoHash,omitempty"` // lower-case hex BitTorrent v1 info hash
	MagnetURL     string `json:"magnetUrl,omitempty"`
	torrentSource *TorrentSource
	// TorrentFiles holds the file list parsed from a .torrent metainfo
	// document during ResolveTorrent, when available. In-memory only.
	TorrentFiles []ReleaseFile `json:"-"`
	// FileCount hints how many files a torrent contains when TorrentFiles has
	// not been parsed (from indexer metadata or a plugin release hint). Debrid
	// providers that zip high-file-count torrents use it to avoid trusting a
	// cache-check miss on zip-only torrents.
	FileCount int `json:"fileCount,omitempty"`
	// Private marks a private-tracker torrent (info.private == 1 or a
	// private indexer metadata).
	Private bool `json:"private,omitempty"`
	Seeders int  `json:"seeders,omitempty"`
	Peers   int  `json:"peers,omitempty"`
	// Target narrows a multi-file release (a season pack) to the wanted
	// episode; set by the resolver on candidates before fetching.
	Target *ReleaseTarget `json:"target,omitempty"`
	// SourceLanguage is the release language of the indexer the result came
	// from (a Cardigann definition's `language`, or the owner's per-indexer
	// Release language for Newznab/Torznab/Prowlarr/Zilean), as a canonical
	// BCP 47 tag ("pt-BR"). It is evidence for a bare DUAL/MULTI whose name
	// names no dub; an explicit language in the name always wins (additive).
	SourceLanguage string `json:"sourceLanguage,omitempty"`
	// DebridCached and DebridUncached name the debrid services (config
	// Debrid* kinds) the source reported as holding, or not holding, the
	// torrent, such as a Stremio addon's cached marker (additive). Hints
	// only: a provider's own answer always wins.
	DebridCached   []string `json:"debridCached,omitempty"`
	DebridUncached []string `json:"debridUncached,omitempty"`
	// PlaybackPluginName is set by the host for sources opened through a
	// content plugin. It is separate from release discovery and indexer data.
	PlaybackPluginName string `json:"-"`
	KindAllowStereo    bool   `json:"-"` // This selected plugin source opted into compatible automatic 3D playback.
	// PlaybackProvider is the actual debrid account, when known at playback.
	PlaybackProvider string `json:"-"`
	// PlaybackHTTPHost is the link authority for plugin sources that keep the URL separately.
	PlaybackHTTPHost string `json:"-"`

	// HTTP stream releases (ProtocolHTTP, additive). StreamURL is the URL
	// the addon answered with; it and StreamHeaders (request headers the
	// addon requires) can carry the addon's credentials, so they never
	// leave the server. StreamOrigin is the owner-configured addon origin
	PluginStream bool `json:"-"` // direct HTTP link supplied by an Ether plugin
	// (scheme://host:port), the only private address the URL may reach.
	StreamProvider   string            `json:"streamProvider,omitempty"` // stored provider connection budget
	StreamURL        string            `json:"streamUrl,omitempty"`
	PlainAddonStream bool              `json:"plainAddonStream,omitempty"` // declared no request headers
	StreamHeaders    map[string]string `json:"streamHeaders,omitempty"`
	AddonStream      *AddonStreamRef   `json:"addonStream,omitempty"`
	StreamOrigin     string            `json:"streamOrigin,omitempty"`
	// StreamOnDemand marks a StreamURL whose source prepares the release
	// when the link is opened (a Stremio add-on resolving, downloading or
	// importing it on request), so every open costs the source real work
	// (additive). See OpensOnDemand.
	StreamOnDemand bool `json:"streamOnDemand,omitempty"`
	StreamUncached bool `json:"streamUncached,omitempty"`
	// AddonSubtitles contains sealed references for sidecars offered with this file.
	AddonSubtitles []AddonSubtitle `json:"addonSubtitles,omitempty"`
	// IndexerSubtitles are the subtitle languages the indexer lists for the
	// release (the Newznab "subs" attribute), as release language names.
	// Empty means the indexer said nothing, not that there are none (additive).
	IndexerSubtitles []string `json:"indexerSubtitles,omitempty"`
	// IndexerAudioLanguages are the audio languages the indexer states for
	// the release (repeated Newznab "language" attributes), as release
	// language names. The feed parser also merges them into Info.Languages,
	// so they rank like languages named in the release title; languages
	// verified from the file's own tracks replace both. Subtitle languages
	// stay in IndexerSubtitles. Empty means the indexer said nothing (additive).
	IndexerAudioLanguages []string `json:"indexerAudioLanguages,omitempty"`
}

// GrantedLocalFile identifies direct media from a native local file
// (internal/localmedia, GUID "local-file:<id>") or a plugin's folder
// grant. Native .strm links have no local media size.
func (r Release) GrantedLocalFile() bool {
	if r.Protocol != "direct" {
		return false
	}
	if strings.HasPrefix(r.GUID, "local-file:") {
		// A .strm link carries no media size; local-file GUIDs are
		// reserved and stripped from untrusted sources.
		return r.Size > 0 || strings.HasSuffix(strings.ToLower(r.Name), ".strm")
	}
	rest, ok := strings.CutPrefix(r.GUID, "plugin:")
	_, kind, _ := strings.Cut(rest, ":")
	return ok && strings.HasPrefix(kind, "file:")
}

// OwnLocalFile identifies a file in the owner's Local folders. A file that a
// plugin serves from its folder is that plugin's source, not one of these.
func (r Release) OwnLocalFile() bool {
	return strings.HasPrefix(r.GUID, "local-file:") && r.GrantedLocalFile()
}

// AddonStreamRef lets playback ask the same source for the same stream
// without saving the add-on's signed media URL as the stream identity.
type AddonStreamRef struct {
	IndexerID string
	GUIDHash  [32]byte // hash of the original source GUID
	Identity  string   // a direct stream identity independent of its media host
	Search    SearchRequest
}

const AddonSubtitleSealContext = "addon-stream-subtitle"

type AddonSubtitle struct {
	Language  string `json:"language"`
	Reference string `json:"reference"`
	Forced    bool   `json:"forced,omitempty"`
	// Label is the track name to show; empty lets clients name the language.
	Label string `json:"label,omitempty"`
	// Codec is the file's format ("srt" or "webvtt"); empty is SubRip.
	Codec string `json:"codec,omitempty"`
}

// DeliveryOrigin is the fallback delivery label when the source reports none.
func (r Release) DeliveryOrigin() string {
	switch r.Protocol {
	case ProtocolUsenet:
		// The zero protocol is also used by releases without transport metadata.
		if r.NZBURL != "" || r.NZBRef != "" || strings.HasPrefix(r.ContentID, "nzb:") || !r.UsenetDate.IsZero() {
			return "Usenet"
		}
	case ProtocolTorrent:
		return "Debrid"
	case ProtocolHTTP:
		return "HTTP"
	case "direct":
		return r.Indexer
	}
	return ""
}

const (
	PlaybackSourceUsenet  = "usenet"
	PlaybackSourceTorrent = "torrent"
)

// PlaybackSourceKind identifies the release transport for play history.
// A debrid service can deliver either kind, so a service name is insufficient.
func (r Release) PlaybackSourceKind() string {
	switch {
	case r.Protocol == ProtocolTorrent || r.TorrentInfoHash() != "":
		return PlaybackSourceTorrent
	case (r.Protocol == ProtocolUsenet && r.DeliveryOrigin() == "Usenet") || strings.HasPrefix(r.GUID, "nzb:"):
		return PlaybackSourceUsenet
	}
	return ""
}

// IsAddonHTTPStream reports whether an add-on supplies the opened HTTP file.
func (r Release) IsAddonHTTPStream() bool {
	return r.Protocol == ProtocolHTTP && r.StreamOrigin != "" && r.StreamProvider == ""
}

// KnownFileCount returns the torrent's known file count from FileCount or
// parsed TorrentFiles, or 0 when unknown.
func (r Release) KnownFileCount() int {
	return max(r.FileCount, len(r.TorrentFiles))
}

// UsenetEpisodePack reports whether r is a Usenet release that carries more
// than one episode: a season pack or a range such as S01E59-E70. Such an NZB
// holds one file set per episode, so playback must narrow it to the wanted
// episode's files; without that the stream engine plays the biggest file.
func (r Release) UsenetEpisodePack() bool {
	return r.Protocol == ProtocolUsenet && (r.Info.FullSeason || len(r.Info.Episodes) > 1)
}

// PreFetchContentIDPrefix namespaces Usenet pre-fetch content identities
// ("pre:<sizeBucket>|<poster>|<uploadDay>").
const PreFetchContentIDPrefix = "pre:"

// UploadContentIDPrefix namespaces UploadContentID. What was stored under
// PreFetchContentIDPrefix instead is not looked up any more: it also named other
// films and episodes.
const UploadContentIDPrefix = "upload:"

// NormalizeReleasePoster normalizes a Usenet poster string for content identity matching.
func NormalizeReleasePoster(poster string) string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(poster)))
	if len(fields) == 0 {
		return ""
	}
	return strings.Join(fields, " ")
}

// ReleaseSizeBucket maps a positive byte size to a logarithmic ~10% bucket so
// small yEnc/NFO accounting differences across indexers land in the same bucket.
func ReleaseSizeBucket(size int64) int64 {
	if size <= 0 {
		return 0
	}
	b := int64(math.Round(math.Log(float64(size)) / math.Log(1.10)))
	if b < 1 {
		return 1
	}
	return b
}

// PreFetchContentIDFor builds a pre-fetch Usenet content identity from a byte
// size, poster, and upload date. Missing fields return "".
func PreFetchContentIDFor(size int64, poster string, uploadDate time.Time) string {
	bucket := ReleaseSizeBucket(size)
	normPoster := NormalizeReleasePoster(poster)
	if bucket <= 0 || normPoster == "" || uploadDate.IsZero() {
		return ""
	}
	return fmt.Sprintf("%s%d|%s|%s", PreFetchContentIDPrefix, bucket, normPoster, uploadDate.UTC().Format("2006-01-02"))
}

// TorrentInfoHash returns the explicit torrent hash or the hash carried by a
// Stremio-style GUID. Explicit metadata takes precedence.
func (r Release) TorrentInfoHash() string {
	if hash := strings.ToLower(strings.TrimSpace(r.InfoHash)); hash != "" {
		return hash
	}
	guid := strings.ToLower(strings.TrimSpace(r.GUID))
	if rest, ok := strings.CutPrefix(guid, "btih:"); ok {
		hash, _, _ := strings.Cut(rest, "/")
		if len(hash) == 40 {
			if _, err := hex.DecodeString(hash); err == nil {
				return hash
			}
		}
	}
	return ""
}

// parseBTIHGUIDSuffix parses a Stremio-style torrent GUID suffix from
// "btih:<hash>/s<season>e<episode>" or "btih:<hash>/<fileIndex>".
func parseBTIHGUIDSuffix(guid string) (season, episode int, hasEpisode bool, fileIndex int, hasFileIndex bool) {
	guid = strings.TrimSpace(guid)
	if len(guid) <= len("btih:") || !strings.EqualFold(guid[:len("btih:")], "btih:") {
		return 0, 0, false, 0, false
	}
	rest := guid[len("btih:"):]
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 || slash+1 >= len(rest) {
		return 0, 0, false, 0, false
	}
	suffix := rest[slash+1:]
	if len(suffix) >= 4 && (suffix[0] == 's' || suffix[0] == 'S') {
		ePos := strings.IndexAny(suffix[1:], "eE")
		if ePos > 0 {
			s, sOK := parseNonNegDigits(suffix[1 : 1+ePos])
			e, eOK := parseNonNegDigits(suffix[1+ePos+1:])
			if sOK && eOK && e > 0 {
				return s, e, true, 0, false
			}
		}
	}
	if idx, ok := parseNonNegDigits(suffix); ok {
		return 0, 0, false, idx, true
	}
	return 0, 0, false, 0, false
}

func parseNonNegDigits(s string) (int, bool) {
	if s == "" || len(s) > 9 {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, true
}

func (r Release) explicitFileSelectionKey() string {
	if r.Target == nil {
		return ""
	}
	return r.Target.fileSelectionKey()
}

func (r Release) guidFileIndex() *int {
	if _, _, _, idx, ok := parseBTIHGUIDSuffix(r.GUID); ok {
		return &idx
	}
	return nil
}

func (r Release) guidFileSelectionKey() string {
	idx := r.guidFileIndex()
	if idx == nil {
		return ""
	}
	return (ReleaseTarget{FileIndex: idx}).fileSelectionKey()
}

// EpisodeScope returns the single season and episode targeted by r when r
// addresses one episode (via Target, a Stremio-style btih:<hash>/sNeM GUID,
// or a single-episode torrent parse). Target takes precedence over parsed
// fields so retargeted or vaulted packs use the requested episode. Untargeted
// Usenet releases return ok=false so single-episode NZBs preserve unscoped
// cross-indexer identities.
func (r Release) EpisodeScope() (season, episode int, ok bool) {
	if r.Target != nil && r.Target.Season >= 0 && r.Target.Episode > 0 {
		return r.Target.Season, r.Target.Episode, true
	}
	if s, e, hasEp, _, _ := parseBTIHGUIDSuffix(r.GUID); hasEp {
		return s, e, true
	}
	if (r.Protocol == ProtocolTorrent || strings.TrimSpace(r.InfoHash) != "") && !r.Info.FullSeason {
		if len(r.Info.Episodes) == 1 && r.Info.Episodes[0] > 0 {
			season := 0
			if len(r.Info.Seasons) == 1 && r.Info.Seasons[0] >= 0 {
				season = r.Info.Seasons[0]
			}
			return season, r.Info.Episodes[0], true
		}
		if len(r.Info.Episodes) == 0 && len(r.Info.AbsoluteEpisodes) == 1 && r.Info.AbsoluteEpisodes[0] > 0 {
			return 0, r.Info.AbsoluteEpisodes[0], true
		}
	}
	return 0, 0, false
}

// SelectedFileScope describes the source and selectors that can change the
// bytes chosen inside a release. Empty fields represent unknown evidence.
type SelectedFileScope struct {
	InfoHash     string
	File         string
	Path         string
	FileIndex    int
	HasFileIndex bool
	Season       int
	Episode      int
}

func (r Release) SelectedFileScope() SelectedFileScope {
	scope := SelectedFileScope{
		InfoHash: strings.ToLower(strings.TrimSpace(r.InfoHash)),
		File:     r.explicitFileSelectionKey(),
	}
	if guid := strings.TrimSpace(r.GUID); scope.InfoHash == "" && strings.HasPrefix(strings.ToLower(guid), "btih:") {
		hash, _, _ := strings.Cut(guid[len("btih:"):], "/")
		scope.InfoHash = strings.ToLower(hash)
	}
	scope.Season, scope.Episode, _ = r.EpisodeScope()
	if r.Target != nil {
		scope.Path = strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(r.Target.ExactFile), "\\", "/"), "/")
		if r.Target.FileIndex != nil {
			scope.FileIndex, scope.HasFileIndex = *r.Target.FileIndex, true
		}
	}
	if scope.File == "" && scope.Episode == 0 {
		_, _, _, index, ok := parseBTIHGUIDSuffix(r.GUID)
		if ok {
			scope.File = r.guidFileSelectionKey()
			scope.FileIndex, scope.HasFileIndex = index, true
		}
	}
	return scope
}

// HasExplicitFileTarget reports whether r narrows a multi-file release to a
// specific file, archive member, or track rather than an episode.
func (r Release) HasExplicitFileTarget() bool {
	if r.explicitFileSelectionKey() != "" {
		return true
	}
	if _, _, ok := r.EpisodeScope(); ok {
		return false
	}
	return r.guidFileSelectionKey() != ""
}

// HasFileOrEpisodeScope reports whether r narrows a multi-file release to a
// single file/member/track or a single episode.
func (r Release) HasFileOrEpisodeScope() bool {
	if r.explicitFileSelectionKey() != "" {
		return true
	}
	if _, _, ok := r.EpisodeScope(); ok {
		return true
	}
	return r.guidFileSelectionKey() != ""
}

// ScopedContentID narrows base to the targeted file or episode when r selects
// one entry inside a multi-file release (an explicit file/member/track target,
// an episode target/GUID/single-episode torrent, or a btih:<hash>/<fileIdx>
// GUID), so health, blocklist, and probe cache state do not bleed across other
// files or episodes of the same pack.
func (r Release) ScopedContentID(base string) string {
	if base == "" {
		return ""
	}
	if sel := r.explicitFileSelectionKey(); sel != "" {
		suffix := "|file:" + sel
		if strings.HasSuffix(base, suffix) {
			return base
		}
		return base + suffix
	}
	if season, episode, ok := r.EpisodeScope(); ok {
		return TargetReleaseID(base, ReleaseTarget{Season: season, Episode: episode})
	}
	if sel := r.guidFileSelectionKey(); sel != "" {
		suffix := "|file:" + sel
		if strings.HasSuffix(base, suffix) {
			return base
		}
		return base + suffix
	}
	return base
}

// PreFetchContentID returns r's pre-fetch Usenet content identity
// (size bucket + poster + upload day), or "" when those facts are absent.
func (r Release) PreFetchContentID() string {
	if r.Protocol != ProtocolUsenet {
		return ""
	}
	ts := r.UsenetDate
	if ts.IsZero() {
		ts = r.PubDate
	}
	return r.ScopedContentID(PreFetchContentIDFor(r.Size, r.Poster, ts))
}

// UploadContentID names r's Usenet upload across indexers before its NZB is known,
// for what is remembered about it (a missing article, a passed check, its tracks).
// Many uploads share the size, the poster and the day of PreFetchContentID, above
// all the episodes of a series. That does within the copies of one title; here what
// the release's own name says counts as well. It is "" when the name does not say
// which film or episode it is, and for a season pack.
func (r Release) UploadContentID() string {
	info, day := r.Info, r.UsenetDate
	if day.IsZero() {
		day = r.PubDate
	}
	title := normalizedReleaseIdentity(info.Title)
	rough, ok := strings.CutPrefix(PreFetchContentIDFor(r.Size, r.Poster, day), PreFetchContentIDPrefix)
	episode := len(info.Episodes)+len(info.AbsoluteEpisodes) > 0 || info.AirDate != ""
	film := info.Year > 0 && len(info.Seasons) == 0
	if !ok || r.Protocol != ProtocolUsenet || info.FullSeason || title == "" || !episode && !film {
		return ""
	}
	return r.ScopedContentID(fmt.Sprintf("%s%s|%s|%d|%v%v%v%s|%d%s", UploadContentIDPrefix, rough, title, info.Year,
		info.Seasons, info.Episodes, info.AbsoluteEpisodes, info.AirDate, info.Height, info.VideoCodec))
}

// EffectiveContentID returns r's message-ID content identity once known,
// falling back to PreFetchContentID before fetching.
func (r Release) EffectiveContentID() string {
	if r.ContentID != "" {
		return r.ScopedContentID(r.ContentID)
	}
	return r.PreFetchContentID()
}

// ProbeContentKeys returns the durable content-identity keys under which
// probed container metadata for r may be stored or looked up, ordered from
// strongest (exact content identity) to weakest (pre-fetch identity). Multi-file
// and per-episode releases are scoped via ScopedContentID; untargeted season
// packs return nil so they never read or pollute a shared bare key.
func (r Release) ProbeContentKeys() []string {
	if r.Info.FullSeason && !r.HasFileOrEpisodeScope() {
		return nil
	}
	var out []string
	add := func(k string) {
		if k == "" {
			return
		}
		for _, existing := range out {
			if existing == k {
				return
			}
		}
		out = append(out, k)
	}
	if r.ContentID != "" {
		add(r.ScopedContentID(r.ContentID))
	}
	if hash := strings.ToLower(strings.TrimSpace(r.InfoHash)); hash != "" {
		add(r.ScopedContentID("bt:" + hash))
	}
	if upload := r.UploadContentID(); upload != "" {
		add(upload)
	}
	if len(out) == 0 && r.ID != "" {
		add(r.ScopedContentID("rel:" + r.ID))
	}
	return out
}

// Resolution is the resolver's answer for a title and client: the winning
// release, already health-checked, plus fallbacks for mid-stream failover.
type Resolution struct {
	// AllowScreenEncodeLimit applies only to a video encode already required.
	AllowScreenEncodeLimit bool                `json:"-"`
	AutoSelectionReason    AutoSelectionReason `json:"autoSelectionReason,omitempty"`
	SelectionDetail        string              `json:"-"`
	ProfileIdentity        string              `json:"-"`
	// VersionSelector is the configured slot that this concrete release fulfilled.
	VersionSelector string `json:"versionSelector,omitempty"`
	// AudioFallbackVersion is the cold language slot admitted with an Auto release.
	AudioFallbackVersion string `json:"-"`
	// HealthVerified means the complete volume sample passed, rather than an
	// optimistic start or an inconclusive health check.
	HealthVerified  bool      `json:"healthVerified,omitempty"`
	QualityFallback string    `json:"qualityFallback,omitempty"`
	Title           RatingKey `json:"title"`
	Release         Release   `json:"release"`
	NZB             []byte    `json:"-"`
	Alternates      []Release `json:"alternates"` // next candidates, best first
	// VideoCopyAlternates records video-copy eligibility for the selected
	// release and its alternates. Nil means ordinary fallback ordering.
	VideoCopyAlternates map[string]bool `json:"-"`
	// VerifiedAlternates carries the payloads of checked alternates. Treat it as read-only.
	VerifiedAlternates map[string][]byte `json:"-"`
	FailedReleases     []string          `json:"-"` // concrete release IDs rejected during this resolve
	// AudioSettled marks the release a queue's preparation kept after no file it
	// opened had the viewer's language. The Play of that press takes it as it is.
	AudioSettled bool      `json:"-"`
	ResolvedAt   time.Time `json:"resolvedAt"`
	// PreferenceFailed is the owner's preferred release (a pin with fallback)
	// that this resolve tried and could not use before ranking took over.
	PreferenceFailed string `json:"-"`
	// PreferenceUsed is the owner's preferred release when this resolve
	// selected it; playback reports on the pin when it fails to open.
	PreferenceUsed string `json:"-"`
	// ValidationFallback is the last unverified candidate after bounded validation.
	ValidationFallback bool `json:"-"`
	// DeferredPlaybackHealth permits an explicit Play to open and read this
	// Usenet payload before the full health verdict when selection is settled
	// or its ranked health check was inconclusive.
	DeferredPlaybackHealth bool `json:"-"`
	// UnverifiedPlaybackFallback identifies a lead used after ranked health checks timed out.
	UnverifiedPlaybackFallback bool `json:"-"`
	// CacheTier is the cache tier the decision gave the chosen copy: 2 =
	// complete in the segment cache, 1 = the last-played copy, partly cached,
	// 0 = neither.
	CacheTier int `json:"-"`
	// StagedHealth tracks the remaining health sample for this payload.
	StagedHealth *StagedHealth `json:"-"`
}

// MatchesVersion compares concrete picks and resolver-validated logical slots.
func (r *Resolution) MatchesVersion(id string) bool {
	return r != nil && (r.Release.ID == id || id != "" && r.VersionSelector == id)
}

// AcceptsVersion also recognizes a cold language slot admitted through Auto.
func (r *Resolution) AcceptsVersion(id string) bool {
	return r.MatchesVersion(id) || r != nil && id != "" && r.AudioFallbackVersion == id
}

// Media scopes a client quality rule to the films or the episodes it
// applies to; an empty scope applies to every title. Quality profiles have
// no media: a library chooses its profile.
const (
	MediaAny   = ""
	MediaMovie = "movie"
	MediaTV    = "tv"
)

// FindProfile returns the profile named name.
func FindProfile(profiles []QualityProfile, name string) (QualityProfile, bool) {
	if name == "" {
		return QualityProfile{}, false
	}
	for _, p := range profiles {
		if p.Name == name {
			return p, true
		}
	}
	return QualityProfile{}, false
}

// MediaApplies reports whether a rule's media scope applies when choosing
// for media. An empty media means the caller has no title context and
// accepts any scope.
func MediaApplies(scope, media string) bool {
	if media == MediaAny {
		return true
	}
	return scope == MediaAny || scope == media
}

// ProfileImport records where a synced quality profile came from. Manual
// profiles leave it nil; a profile with Import set is updated in place by
// the guide sync instead of being duplicated.
type ProfileImport struct {
	Source   string   `json:"source"`             // "trash" or "dictionarry"
	App      string   `json:"app"`                // "radarr" or "sonarr"
	Profile  string   `json:"profile"`            // source profile id/slug
	TrashID  string   `json:"trashId,omitempty"`  // source trash_id
	ScoreSet string   `json:"scoreSet,omitempty"` // TRaSH score set
	Groups   []string `json:"groups,omitempty"`   // selected cf-group trash IDs
	// Database is the custom Profilarr database (config ProfileDatabase.ID)
	// a "dictionarry" import came from; "" is the official Dictionarry.
	Database string `json:"database,omitempty"`
	// NoSync keeps the provenance but stops QualitySync updating the profile.
	NoSync   bool      `json:"noSync,omitempty"`
	SyncedAt time.Time `json:"syncedAt,omitempty"`
}

// A quality profile's Language values beside a specific language.
const (
	ProfileLanguageOriginal = "original" // each title's original language
	ProfileLanguageAny      = "any"      // every language
)

// A quality profile's AudioLanguageMode controls how a specific Language
// applies. Existing profiles without this field keep AudioLanguageModeRequired
// (strict filtering); new profiles default to AudioLanguageModePreferred
// (ranking first, falling back to other releases, original language first).
const (
	AudioLanguageModeRequired  = "required"
	AudioLanguageModePreferred = "preferred"
)

const (
	ThreeDOff     = "off"
	ThreeDPrefer  = "prefer"
	ThreeDRequire = "require"
)

// QualityProfile is an owner-editable rule set ranking releases for the
// libraries that choose it. One profile serves films and episodes alike;
// the Episode* fields only apply to episodes.
type QualityProfile struct {
	ReleaseRules []ReleaseRule `json:"releaseRules,omitempty"`
	// PluginScores lists the plugin ranking steps the profile uses, each
	// with its settings ({} for none). A step adds the number its plugin
	// returns for a release to the release's custom format score.
	PluginScores     map[string]json.RawMessage `json:"pluginScores,omitempty"`
	AllowedQualities []string                   `json:"allowedQualities,omitempty"` // preferred imported source-resolution pairs
	// QualityOrder ranks qualities best first, as Radarr and Sonarr do: a
	// release ranks by the first item listing its quality, qualities in one
	// item (a group) rank equally, and a quality no item lists ranks below
	// all of them. It is the first ranking key; custom format scores order
	// releases of equal quality (docs/quality-ranking.md).
	QualityOrder []QualityItem `json:"qualityOrder,omitempty"`
	// CustomFormatScores scores every format the profile uses, keyed by
	// format id: the owner's and imported custom formats, Ether's built-in
	// formats ("ether:…", BuiltinFormats) and Prefer rules ("rule:<id>").
	// A format the map does not list scores 0, as in Radarr and Sonarr.
	CustomFormatScores map[string]int `json:"customFormatScores,omitempty"`
	// MinCustomFormatScore prefers releases whose custom formats (the
	// owner's and imported ones, not Ether's built-ins, rules or plugins)
	// reach this score. Lower scores remain playable. nil sets no preference.
	MinCustomFormatScore *int           `json:"minCustomFormatScore,omitempty"`
	Name                 string         `json:"name"`
	Import               *ProfileImport `json:"import,omitempty"` // set on imported, syncable profiles
	MaxHeight            int            `json:"maxHeight"`        // cap, e.g. 1080
	// ConfiguredMaxHeight is MaxHeight as the owner configured it,
	// before download reshaping or a client's caps clamped the
	// effective MaxHeight. -1 means the owner set no ceiling ("Any");
	// 0 means unset (a profile built outside SelectProfile), in which
	// case MaxHeight itself is the configured value. Runtime-only,
	// never persisted with the profile.
	ConfiguredMaxHeight int `json:"-"`
	ConfiguredMinHeight int `json:"-"` // original floor, valid when ConfiguredMaxHeight is set
	// CeilingSource names the runtime declaration, registry default, owner
	// override, quality rule, or download reshape that lowered MaxHeight
	// below ConfiguredMaxHeight. Runtime-only, never persisted.
	CeilingSource          string   `json:"-"`
	FallbackBelowMin       bool     `json:"fallbackBelowMin,omitempty"`
	MinHeight              int      `json:"minHeight"`            // floor, e.g. 720
	AllowHDR               bool     `json:"allowHdr"`             // only applied when the client also supports it
	ThreeDMode             string   `json:"threeDMode,omitempty"` // "off", "prefer", "require", or empty (automatic Prefer on Meta Quest, explicit picks elsewhere)
	AllowDolbyVision       bool     `json:"allowDolbyVision"`
	MinSizeMBPerMin        float64  `json:"minSizeMbPerMin"` // size sanity, per minute of runtime (movies, and fallback for TV)
	MaxSizeMBPerMin        float64  `json:"maxSizeMbPerMin"`
	EpisodeMinSizeMBPerMin float64  `json:"episodeMinSizeMbPerMin,omitempty"` // optional TV episode size bounds (0 uses MinSizeMBPerMin/MaxSizeMBPerMin)
	EpisodeMaxSizeMBPerMin float64  `json:"episodeMaxSizeMbPerMin,omitempty"`
	PreferredLanguages     []string `json:"preferredLanguages"`
	// Language is the profile's audio language, as in Radarr: "" or
	// ProfileLanguageOriginal accepts each title's original language
	// alongside the preferred ones, ProfileLanguageAny accepts every
	// language, and any other value names a specific language (an ISO code or
	// a language name) whose strictness is governed by AudioLanguageMode.
	Language string `json:"language,omitempty"`
	// AudioLanguageMode controls how a specific Language applies: "" or
	// AudioLanguageModeRequired strictly filters out non-matching releases
	// (existing profiles keep this behaviour); AudioLanguageModePreferred
	// ranks matching releases first and keeps other releases playable as
	// fallbacks.
	AudioLanguageMode string `json:"audioLanguageMode,omitempty"`
	AllowCam          bool   `json:"allowCam"` // the only pre-release switch; CAM/TS/TC and screener/R5/workprint copies play only for profiles that allow them
	// SelectionKey is the canonical hash of this profile's configured
	// definition, computed by resolver.SelectProfile from the pristine
	// configured profile before download reshaping or client-cap
	// clamping. Release rules are part of that definition. The catalogue
	// original language is not: it is per-title evaluation context, not a
	// profile fact. Runtime-only, never persisted with the profile.
	SelectionKey string `json:"-"`
}

// EffectiveAudioLanguageMode returns the resolved mode for a specific profile
// Language: AudioLanguageModePreferred only when explicitly configured, and
// AudioLanguageModeRequired otherwise so existing profiles keep strict
// filtering.
func (p QualityProfile) EffectiveAudioLanguageMode() string {
	if strings.EqualFold(strings.TrimSpace(p.AudioLanguageMode), AudioLanguageModePreferred) {
		return AudioLanguageModePreferred
	}
	return AudioLanguageModeRequired
}

// SizeBoundsForKey returns the configured (min, max) MB/min bounds for a rating key.
// TV episodes use EpisodeMinSizeMBPerMin / EpisodeMaxSizeMBPerMin when positive,
// falling back to MinSizeMBPerMin / MaxSizeMBPerMin.
func (p QualityProfile) SizeBoundsForKey(key RatingKey) (minMBPerMin, maxMBPerMin float64) {
	minMBPerMin, maxMBPerMin = p.MinSizeMBPerMin, p.MaxSizeMBPerMin
	if key.Kind() == KindEpisode {
		if p.EpisodeMinSizeMBPerMin > 0 {
			minMBPerMin = p.EpisodeMinSizeMBPerMin
		}
		if p.EpisodeMaxSizeMBPerMin > 0 {
			maxMBPerMin = p.EpisodeMaxSizeMBPerMin
		}
	}
	return minMBPerMin, maxMBPerMin
}

// SizeBoundsFor returns the configured (min, max) MB/min bounds for a title.
func (p QualityProfile) SizeBoundsFor(t *Title) (minMBPerMin, maxMBPerMin float64) {
	if t != nil && (t.Type == TypeEpisode || t.Key.Kind() == KindEpisode) {
		return p.SizeBoundsForKey(EpisodeKey(1, 1, 1))
	}
	return p.MinSizeMBPerMin, p.MaxSizeMBPerMin
}

// SelectionIdentity identifies the profile definition before client limits.
func (p QualityProfile) SelectionIdentity() string {
	key := p.SelectionKey
	if key == "" {
		key = p.ComputeSelectionKey()
	}
	return p.Name + "|" + key
}

// ComputeSelectionKey returns the canonical key of the configured
// definition in p: sha256 of its JSON (runtime-only fields tagged
// json:"-" are excluded) truncated to 16 hex chars. Any selection-field
// edit (heights, HDR/DV, sizes, qualities, scores, release rules, plugin
// steps) changes it; client caps never enter it.
func (p QualityProfile) ComputeSelectionKey() string {
	p.SelectionKey = ""
	// Provenance is not part of the ranking definition: a sync updating
	// SyncedAt must not change the key that keys resumes and warm entries.
	p.Import = nil
	b, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	// Ranking semantics are part of policy identity: discard remembered hard-floor verdicts.
	sum := sha256.Sum256(append([]byte("soft-quality-v1:"), b...))
	return hex.EncodeToString(sum[:])[:16]
}

// QualityItem is one entry of a profile's quality order: a single quality
// or a named group of qualities that rank equally. A quality is
// "<source>-<height>" ("webdl-1080", "remux-2160"); source is a Source
// value, or "unknown" for a release that names a resolution but no source.
type QualityItem struct {
	Name      string   `json:"name,omitempty"`
	Qualities []string `json:"qualities"`
}

// ReportedTitleIDs excludes identifiers copied from a search request.
func (r Release) ReportedTitleIDs() IDs {
	if r.TitleIDsEchoed {
		return IDs{}
	}
	return r.TitleIDs
}

// SameReleaseContent reports whether a and b represent the same underlying
// media release (same ID, content/source/info/stream identity, GUID on the
// same indexer, or normalized release name). Content-level rejections such as
// a probed audio language mismatch use this to avoid retrying reposts or
// vault/indexer copies of the same release within one start without preventing
// broken-upload repost failover.
func SameReleaseContent(a, b Release) bool {
	if a.ID != "" && a.ID == b.ID {
		return true
	}
	if ac, bc := a.EffectiveContentID(), b.EffectiveContentID(); ac != "" && ac == bc {
		return true
	}
	if a.InfoHash != "" && strings.EqualFold(a.InfoHash, b.InfoHash) {
		return true
	}
	if a.SourceHash != "" && a.SourceHash == b.SourceHash {
		return true
	}
	if a.StreamURL != "" && a.StreamURL == b.StreamURL {
		return true
	}
	if a.GUID != "" && a.GUID == b.GUID && a.Indexer != "" && a.Indexer == b.Indexer {
		return true
	}
	an, bn := normalizedReleaseIdentity(a.Name), normalizedReleaseIdentity(b.Name)
	return an != "" && an == bn
}

// ReleaseContentKey returns a canonical string summarizing a release's
// content-equivalence keys for deduplication and flight keying.
func (r Release) ReleaseContentKey() string {
	return strings.Join([]string{
		r.ID,
		r.EffectiveContentID(),
		strings.ToLower(r.InfoHash),
		r.SourceHash,
		r.StreamURL,
		normalizedReleaseIdentity(r.Name),
	}, "\x00")
}

func normalizedReleaseIdentity(name string) string {
	s := strings.TrimSpace(name)
	if s == "" {
		return ""
	}
	if dot := strings.LastIndexByte(s, '.'); dot > 0 {
		switch strings.ToLower(s[dot+1:]) {
		case "mkv", "mp4", "m4v", "avi", "ts", "m2ts", "mov", "webm", "nzb":
			s = s[:dot]
		}
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// PlayingCopy is the source evidence from a local playback session.
type PlayingCopy struct {
	Resolution Resolution
	Media      MediaInfo
	LastPlayed time.Time
}

// ReleaseCacheState describes the indexed local segments for one release.
type ReleaseCacheState struct {
	Bytes, Size int64
	LastPlayed  time.Time
}

// CacheComplete reports whether a release's cached bytes cover its played
// file completely: at least the file's size (segment headers add ~0.02 %) and
// no more than 1 % over it. More than that means the release's cache also
// holds other files under the same id (a music album, a pack), so the bytes
// cannot prove this file is all there; such a copy is treated as partial.
func CacheComplete(bytes, size int64) bool {
	return size > 0 && bytes >= size && bytes-size <= size/100
}

// XtreamVODIndexerID identifies the built-in IPTV video-on-demand indexer.
const XtreamVODIndexerID = "Xtream"

// IsIPTVVOD identifies an Xtream VOD release among direct HTTP links.
func (r Release) IsIPTVVOD() bool {
	return r.Protocol == ProtocolHTTP && r.IndexerID == XtreamVODIndexerID
}
