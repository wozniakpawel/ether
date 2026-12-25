package frontend

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// LiveTVProvider is the EPG provider identifier reported on Plex Live TV routes.
const LiveTVProvider = "tv.plex.providers.epg.xmltv:1"

const (
	MaxLiveGuideWindowChannels   = 128
	MaxLiveGuideWindowMinutes    = 180
	MaxLiveGuideWindowProgrammes = 20000
)

// LiveGroup is an ordered owner group descriptor ("Your groups"). Its ID survives renames.
type LiveGroup struct {
	ID   string
	Name string
}

// LiveTVGroups optionally exposes owner groups without changing channel identity.
type LiveTVGroups interface {
	Groups(context.Context, *core.User) ([]LiveGroup, error)
	GroupChannels(context.Context, *core.User, string) ([]LiveTVChannel, error)
}

// LiveGuideTabs lets an app list its guide tabs without reading the TV guide,
// which on a large one takes a slow disk half a minute.
type LiveGuideTabs interface {
	// GuideTabLimits returns a digest of what this viewer may see, and whether
	// Groups depends on what airs now: an age limit or a blocked genre.
	GuideTabLimits(context.Context, *core.User) (limits string, guide bool, err error)
	// GroupsAmong returns those of the groups that still have a channel for
	// this viewer. The IDs come from Groups, asked earlier under the same limits.
	GroupsAmong(context.Context, *core.User, []string) ([]LiveGroup, error)
}

// LiveChannelSelection reads a set of channel cards and the durable revisions
// that invalidate those cards during a long-lived screen stream.
type LiveChannelSelection interface {
	// A nil selection reads the lineup so the caller can project a named group.
	ReadChannelSelection(context.Context, *Viewer, []string) ([]LiveChannel, error)
	ChannelSelectionRevision(context.Context) (LiveChannelRevision, error)
}

type LiveChannelRevision struct {
	Policy, Lineup int64
	Hidden         bool
}

// LiveChannel contains public metadata, never provider URLs or credentials.
type LiveChannel struct {
	PINRequired                          bool
	ArchiveDays                          int `json:"archiveDays,omitempty"`
	Groups                               []LiveGroup
	ID, Number, Name, Kind, Logo, Rating string
	Group                                string
	Favorite                             bool
	LastPlayed                           time.Time
	Images                               []Image
}
type LiveProgramme struct {
	ArchiveDays                     int
	Genres                          []string
	MediaType                       string
	ID, ChannelID                   string
	Start, End                      time.Time
	Item                            core.RatingKey
	Title, Summary, Rating, Artwork string
	ShowTitle, EpisodeTitle         string
	Season, Episode                 int
	Live, Premiere                  bool
	Images                          []Image
}

const (
	MaxLiveGuideExportChannels = 32
	MaxLiveGuideBatchChannels  = 128
	MaxLiveGuideSpan           = 7 * 24 * time.Hour
)

var ErrLiveGuideQuery = errors.New("invalid live guide query")

// LiveTVProgrammeMover tells what ID a programme has now that an app knows from an
// earlier guide.
type LiveTVProgrammeMover interface {
	MovedProgrammeID(id string) string
}

// LiveTVGuideBatchReader combines reads for several channel batches, returning
// one ordered programme slice per input batch. Channel IDs are distinct across
// the batches, up to MaxLiveGuideBatchChannels IDs in total.
type LiveTVGuideBatchReader interface {
	GuideForChannelBatches(ctx context.Context, u *User, from, until time.Time, batches [][]string) ([][]LiveTVProgramme, error)
}

type LiveGuideQuery struct {
	// PerChannelLimit applies Limit separately to each of at most
	// MaxLiveGuideExportChannels selected channels.
	PerChannelLimit bool
	Channels        []string
	From, Until     time.Time
	Limit           int
	Device          core.Device
	SkipImages      bool
}

// LiveGuidePageQuery selects a page of one immutable guide window. Snapshot
// binds later pages to the same authorized source order; empty starts a visit.
type LiveGuidePageQuery struct {
	LiveGuideQuery
	Offset   int
	Snapshot string
	// Seek permits a revision-bound continuation for provider guide windows.
	// Other guide sources can still return an offset-based snapshot.
	Seek         bool
	AfterStart   time.Time
	AfterChannel string
	// CountOnly skips page enrichment while still returning Total and Snapshot.
	CountOnly bool
	// StopAtLimit allows a single page to return an observed count without a snapshot.
	StopAtLimit bool
	// CountLimit stops after this many authorized matches for a standalone
	// page. The caller must leave room for its requested offset and items.
	CountLimit int
	Filter     LiveGuideFilter
}

// LiveGuideFilter uses inclusive date bounds. EndsAfter is exclusive, for
// queries selecting programmes airing at an instant.
type LiveGuideFilter struct {
	MinStart, MaxStart, MinEnd, MaxEnd, EndsAfter time.Time
	IncludeCategories, ExcludeCategories          []string
	Genres                                        []string
	GenreIDs                                      map[string]bool
	AirTime                                       time.Time
	IsAiring, HasAired                            *bool
}

func (f LiveGuideFilter) MatchesDates(start, end time.Time) bool {
	// Jellyfin 10.10 treats IsAiring=false as future OR ended.
	if f.IsAiring != nil && *f.IsAiring != (!start.After(f.AirTime) && !end.Before(f.AirTime)) {
		return false
	}
	if f.HasAired != nil {
		// Jellyfin uses inclusive end bounds for both HasAired values.
		if (*f.HasAired && end.After(f.AirTime)) || (!*f.HasAired && end.Before(f.AirTime)) {
			return false
		}
	}
	return (f.MinStart.IsZero() || !start.Before(f.MinStart)) &&
		(f.MaxStart.IsZero() || !start.After(f.MaxStart)) &&
		(f.MinEnd.IsZero() || !end.Before(f.MinEnd)) &&
		(f.MaxEnd.IsZero() || !end.After(f.MaxEnd)) &&
		(f.EndsAfter.IsZero() || end.After(f.EndsAfter))
}

func (f LiveGuideFilter) HasGenreFilters() bool {
	return len(f.Genres)+len(f.GenreIDs)+len(f.IncludeCategories)+len(f.ExcludeCategories) > 0
}

func (f LiveGuideFilter) MatchesGenres(genres []string) bool {
	matchedName, matchedID := len(f.Genres) == 0, len(f.GenreIDs) == 0
	for _, genre := range genres {
		if !matchedID && f.GenreIDs[FacetID("genre", genre)] {
			matchedID = true
		}
		for _, name := range f.Genres {
			if strings.EqualFold(name, genre) {
				matchedName = true
				break
			}
		}
	}
	return matchedName && matchedID
}

func (f LiveGuideFilter) MatchesCategories(p LiveProgramme) bool {
	for _, category := range f.ExcludeCategories {
		if p.InCategory(category) {
			return false
		}
	}
	for _, category := range f.IncludeCategories {
		if p.InCategory(category) {
			return true
		}
	}
	return len(f.IncludeCategories) == 0
}

type LiveGuidePage struct {
	Items    []LiveProgramme
	Snapshot string
	More     bool
	Total    int
	Channels map[string]LiveChannel
}

// LiveGuidePager keeps metadata enrichment bounded to the requested page.
type LiveGuidePager interface {
	GuidePage(context.Context, *Viewer, LiveGuidePageQuery) (LiveGuidePage, error)
}

// LiveGuideChannelResolver maps channel GUIDs to guide filters in request order.
// GuidePage applies viewer policy to the returned channel IDs.
type LiveGuideChannelResolver interface {
	ResolveGuideChannelGUIDs(context.Context, *Viewer, []string) ([]string, error)
}

type LiveGuideWindowState string

const (
	LiveGuideWindowReady       LiveGuideWindowState = "ready"
	LiveGuideWindowUnavailable LiveGuideWindowState = "unavailable"
)

// LiveGuideWindowQuery requests complete programme overlap coverage for a
// bounded set of channels and time range without pagination.
type LiveGuideWindowQuery struct {
	Channels    []string
	From, Until time.Time
	Device      core.Device
}

type LiveGuideWindowChannel struct {
	ArchiveDays int
	ChannelID   string
	State       LiveGuideWindowState
	Programmes  []LiveProgramme
}

type LiveGuideWindow struct {
	From, Until time.Time
	Revision    string
	ValidUntil  time.Time
	Channels    []LiveGuideWindowChannel
}

type LiveGuideWindowTooDenseError struct {
	MaxChannels      int
	MaxWindowMinutes int
}

func (*LiveGuideWindowTooDenseError) Error() string {
	return "live guide window exceeds maximum programme density"
}

// LiveGuideWindowReader exposes an optional unpaginated bulk live-guide window.
type LiveGuideWindowReader interface {
	LiveGuideWindowAvailable() bool
	GuideWindowBatch(context.Context, *Viewer, LiveGuideWindowQuery) (LiveGuideWindow, error)
}

// LiveTVItem is the frontend boundary representation of a scheduled programme's item metadata.
type LiveTVItem struct {
	Key          RatingKey
	ShowKey      RatingKey
	Title        string
	EpisodeTitle string
	ShowTitle    string
	Summary      string
	Rating       string
	Thumb        string
	Art          string
	Genres       []string
	GUID         string
	ShowGUID     string
	MediaType    string
	Premiere     bool
	Live         bool
	Season       int
	Episode      int
	ReleasedMS   int64
}

// LiveTVChannel is the frontend boundary representation of a Live TV channel.
type LiveTVChannel struct {
	Health        string
	ID            string
	Number        string
	Name          string
	Kind          string
	Enabled       bool
	Logo          string
	LogoMatched   bool
	Rating        string
	SourceID      string
	GuideID       string
	GuideSourceID string
	Group         string
	Personal      bool
}

// LiveTVProgramme is the frontend boundary representation of a guide airing.
type LiveTVProgramme struct {
	ID        string
	ChannelID string
	Start     time.Time
	End       time.Time
	Lens      string
	Item      LiveTVItem
}

// LiveTVSessionInfo is the frontend boundary representation of an active Live TV tune session.
type LiveTVSessionInfo struct {
	ActiveSourceID   string                     `json:"activeSourceId,omitempty"`
	Provider         *core.LiveProvider         `json:"provider,omitempty"`
	PreviousProvider *core.LiveProviderIdentity `json:"previousProvider,omitempty"`
	ID               string
	SubscriptionID   int64
	ActivityID       string
	MediaInfo        *MediaInfo
	Channel          LiveTVChannel
	Programme        *LiveTVProgramme
	StartedAt        time.Time
}

// LiveTVTuneDiagnosis is a structured classification of a Live TV tune or playback error.
type LiveTVTuneDiagnosis struct {
	BlockedHost string
	// PlaybackCDN marks a block the owner fixes in the source's Playback
	// CDN domains. Only owner-facing text uses it.
	PlaybackCDN    bool
	Code           string
	Stage          string
	UpstreamStatus int
	RetryAfter     time.Duration
	Message        string
	LogAttrs       []any
}

// LiveTV applies the same per-viewer access and safety policy across all frontends.
// Viewer must be from the authenticated session. GUID resolution never returns
// channels or programmes that the viewer is not permitted to see.
type LiveTV interface {
	// Enabled reports whether any channels exist, independent of viewer access.
	Enabled() bool
	Channels(context.Context, *core.Viewer) ([]LiveChannel, error)
	Guide(context.Context, *core.Viewer, LiveGuideQuery) ([]LiveProgramme, error)
	ResolveChannelGUID(context.Context, *core.Viewer, string) (LiveChannel, error)
	ResolveProgrammeGUID(context.Context, *core.Viewer, string, LiveGuideQuery) (LiveProgramme, error)

	VisibleTo(ctx context.Context, u *User) bool
	ServeXMLTV(w http.ResponseWriter, r *http.Request, u *User)
	Stop(ctx context.Context, id string, u *User) error
	ServeDASHPart(w http.ResponseWriter, r *http.Request, id string, u *User, rep, n int, init bool)
	ServePlaylist(w http.ResponseWriter, r *http.Request, id string, u *User)
	ServeRelaySegment(w http.ResponseWriter, r *http.Request, id string, n int, u *User)
	ServeResource(w http.ResponseWriter, r *http.Request, id, resource string, u *User)
	AllowedChannels(ctx context.Context, u *User) ([]LiveTVChannel, error)
	AllowedChannel(ctx context.Context, u *User, id string) (LiveTVChannel, error)
	Channel(ctx context.Context, id string) (LiveTVChannel, error)
	ChannelForViewer(ctx context.Context, u *User, id string) (LiveTVChannel, error)
	AllChannels(ctx context.Context) ([]LiveTVChannel, error)
	ChannelPermitted(ctx context.Context, u *User, id string) (bool, error)
	PermittedChannels(ctx context.Context, u *User, ids []string) (map[string]LiveTVChannel, error)
	LineupChangedFor(u *User) time.Time
	GuideForChannels(ctx context.Context, u *User, from, until time.Time, channelIDs []string) ([]LiveTVProgramme, error)
	GuideWindow(ctx context.Context, u *User, from, until time.Time) ([]LiveTVProgramme, error)
	GuideChannelLogo(ctx context.Context, c LiveTVChannel) string
	GuideChannelLogos(ctx context.Context, channels []LiveTVChannel) map[string]string
	TuneWithSession(ctx context.Context, u *User, id string, caps ClientCaps, sessionID string) (LiveTVSessionInfo, error)
	Sessions(ctx context.Context, u *User) []LiveTVSessionInfo
	Session(ctx context.Context, id string, u *User) (LiveTVSessionInfo, error)
	ServeDASH(w http.ResponseWriter, r *http.Request, id string, u *User) error
	ServeHTTP(w http.ResponseWriter, r *http.Request, id string, u *User) error
	ViewingSessions() []*PlaySession
	NoteClientActivity()
	AuthenticateMediaGrant(r *http.Request, active func(context.Context, int64) *User) (*User, bool)
	LogoKey() []byte
}

// LiveTVActivity is the owner's view of every Live TV viewer. Viewers come
// from the shared cluster session list, so a stream on another node, a placed
// Live TV node included, is listed once. A host without it lists this node's
// viewers through ViewingSessions.
type LiveTVActivity interface {
	LiveViewers(ctx context.Context) []*PlaySession
	// EndLiveViewer ends a viewer through the owner's stop path, wherever
	// it plays, with reason shown on the client.
	EndLiveViewer(ctx context.Context, id, reason string) error
}

// LiveTVLogoContext optionally binds a channel or guide logo fetch to the
// exact configured source origin that supplied that URL.
type LiveTVLogoContext interface {
	ChannelLogoContext(context.Context, LiveTVChannel, string, bool) context.Context
}

var (
	diagnoseLiveTVFunc   func(stage string, err error) LiveTVTuneDiagnosis
	virtualDASHErrorFunc func(err error) (string, error, bool)
	showcaseLogoFunc     func(c LiveTVChannel) (string, []byte, bool)
)

// RegisterLiveTVHelpers wires host Live TV diagnostic and logo helpers for frontends.
func RegisterLiveTVHelpers(
	diagnose func(stage string, err error) LiveTVTuneDiagnosis,
	virtualDASH func(err error) (string, error, bool),
	showcaseLogo func(c LiveTVChannel) (string, []byte, bool),
) {
	diagnoseLiveTVFunc = diagnose
	virtualDASHErrorFunc = virtualDASH
	showcaseLogoFunc = showcaseLogo
}

// DiagnoseLiveTV classifies a Live TV tune or guide error.
func DiagnoseLiveTV(stage string, err error, languages ...string) LiveTVTuneDiagnosis {
	var archive *CatchUpError
	if errors.As(err, &archive) {
		return LiveTVTuneDiagnosis{Code: archive.Code, Stage: stage, Message: archive.Error()}
	}
	if code, _, message := PlaybackSourceProblem(err, languages...); code == PlaybackCapacityCode {
		return LiveTVTuneDiagnosis{Code: code, Stage: stage, Message: message}
	}
	if diagnoseLiveTVFunc != nil {
		detail := diagnoseLiveTVFunc(stage, err)
		if detail.Code == "plugin_network_denied" {
			detail.Message = LiveTVNetworkDeniedMessage(detail.BlockedHost, languages...)
		} else if message := LiveTVPlaybackMessage(detail.Code, detail.Stage, languages...); message != "" {
			detail.Message = message
		}
		return detail
	}
	if err != nil {
		return LiveTVTuneDiagnosis{Code: "livetv_unavailable", Stage: stage, Message: err.Error()}
	}
	return LiveTVTuneDiagnosis{Stage: stage}
}

// VirtualDASHError unpacks a virtual channel DASH error.
func VirtualDASHError(err error) (message string, cause error, ok bool) {
	if virtualDASHErrorFunc != nil {
		return virtualDASHErrorFunc(err)
	}
	return "", nil, false
}

// ShowcaseLogo returns the repository path and PNG bytes for a showcase channel.
func ShowcaseLogo(c LiveTVChannel) (repoPath string, png []byte, ok bool) {
	if showcaseLogoFunc != nil {
		return showcaseLogoFunc(c)
	}
	return "", nil, false
}

// LiveTVSearch is an optional indexed, policy-filtered search across visible groups.
// Results are bounded, use the ordinary Live TV IDs, and are not a total count.
type LiveTVSearch interface {
	SearchLiveTV(context.Context, *core.Viewer, string, int) (LiveSearchResults, error)
}
type LiveSearchResults struct {
	Partial           bool // Preparation is in progress; counts are never authoritative.
	Channels          []LiveTVChannel
	Programmes        []LiveTVProgramme
	ProgrammeChannels []LiveTVChannel
}

// LiveTVOnNowSampler supplies a bounded current-airing shelf while discovery
// prepares its full category index.
type LiveTVOnNowSampler interface {
	SampleOnNow(context.Context, *User, time.Time, int) ([]LiveTVChannel, []LiveTVProgramme, error)
}

// LiveTVDiscoveryPolicy rechecks a bounded cached shelf against current viewer,
// channel, group visibility and programme safety policy.
type LiveTVDiscoveryPolicy interface {
	FilterDiscovery(context.Context, *User, []LiveTVProgramme) ([]LiveTVProgramme, []LiveTVChannel, error)
}

// LiveRecording is one airing a viewer scheduled from their app.
type LiveRecording struct {
	ID, ProgrammeID, ChannelID, Title string
	Start, End                        time.Time
	// Status is the DVR job status: scheduled, conflict, recording,
	// completed, partial or failed.
	Status    string
	Options   LiveRecordingOptions
	Programme LiveTVProgramme
	// RuleID is the series rule that scheduled it; empty for a one-off.
	RuleID string
}

// LiveRecordingRuleKind describes what a rule can match.
type LiveRecordingRuleKind string

const (
	LiveRecordingSeries  LiveRecordingRuleKind = "series"
	LiveRecordingMovie   LiveRecordingRuleKind = "movie"
	LiveRecordingKeyword LiveRecordingRuleKind = "keyword"
)

// LiveRecordingKeepMode carries policies with no signed count.
type LiveRecordingKeepMode string

const (
	LiveRecordingUntilWatched LiveRecordingKeepMode = "watched"
	LiveRecordingUntilSpace   LiveRecordingKeepMode = "space"
)

// LiveRecordingRule is a recording rule a viewer made.
type LiveRecordingRule struct {
	ID, Title, ChannelID, ProgrammeID string
	ShowGUID                          string
	Kind                              LiveRecordingRuleKind
	Options                           LiveRecordingOptions
}

// LiveRecorder optionally lets a viewer record Live TV from their app.
// Non-owner viewers see and change only their own recordings and rules; the
// owner sees and manages all. LiveRecordAccess returns ErrLiveRecordingOff
// when the server has no recorder and ErrLiveRecordingNotAllowed when this
// viewer may not record.
type LiveRecorder interface {
	LiveRecordAccess(context.Context, *Viewer) error
	LiveRecordings(ctx context.Context, v *Viewer, from, until time.Time) ([]LiveRecording, []LiveRecordingRule, error)
	RecordLiveProgramme(ctx context.Context, v *Viewer, programmeID string) (LiveRecording, error)
	RecordLiveSeries(ctx context.Context, v *Viewer, programmeID string) (LiveRecordingRule, error)
	CancelLiveRecording(ctx context.Context, v *Viewer, id string) error
	DeleteLiveRecordingRule(ctx context.Context, v *Viewer, id string) error
}

// LiveRecordingRuleCreator plans the selected airing when creating a rule.
type LiveRecordingRuleCreator interface {
	CreateLiveRecordingRule(ctx context.Context, v *Viewer, programmeID string) (LiveRecordingRuleResult, error)
}

type LiveRecordingRuleResult struct {
	Rule      LiveRecordingRule
	Recording *LiveRecording
	Outcome   string
}

var (
	ErrLiveProgrammeEnded      = errors.New("the programme has ended")
	ErrLiveRecordingOff        = errors.New("live tv recording is not available")
	ErrLiveRecordingBusy       = errors.New("this recording can no longer be edited")
	ErrLiveRecordingNotAllowed = errors.New("this viewer may not record live tv")
	ErrLiveRecordingInvalid    = errors.New("invalid live tv recording request")
	// ErrLiveRecordingElsewhere: the recording runs on another server node.
	ErrLiveRecordingElsewhere = errors.New("this recording is running on another server")
)

// LiveRecordingOptions are shared recorder preferences. Nil fields keep the
// current value (or use the server default on creation).
type LiveRecordingOptions struct {
	PrePad, PostPad *time.Duration
	NewOnly         *bool
	KeepLatest      *int
	KeepMode        LiveRecordingKeepMode
	ChannelID       *string
	SlotMinute      *int
}

// LiveRecordingCatalogue locates the existing libraries for finished recordings.
// The experience still checks library and item access when reading a page.
type LiveRecordingCatalogue interface {
	LiveRecordingLibrary(context.Context, *Viewer, bool) (View, error)
}

// LiveDVR extends recording for clients with editable subscription settings.
type LiveDVR interface {
	LiveRecorder
	LiveDVRDefaults(context.Context, *Viewer, *LiveRecordingOptions) (LiveRecordingOptions, error)
	LiveDVRLibrary(context.Context, *Viewer, bool, bool) (core.LibraryID, error)
	CreateLiveSubscription(context.Context, *Viewer, string, bool, LiveRecordingOptions) (LiveRecording, LiveRecordingRule, bool, error)
	UpdateLiveSubscription(context.Context, *Viewer, string, bool, LiveRecordingOptions) error
	ReplanLiveSubscriptions(context.Context, *Viewer) error
}

// LiveChannelFavorites stores the signed-in viewer's guide stars.
type LiveChannelFavorites interface {
	SetChannelFavorite(context.Context, *Viewer, string, bool) error
}

// ChannelFavorites reads local guide stars and applies a snapshot from the mounted client service.
type ChannelFavorites interface {
	SyncChannelFavorites(context.Context, *Viewer, []string) error
	ChannelFavorites(context.Context, *Viewer) (map[string]bool, error)
}

const (
	LiveHomeFavourites = core.LiveHomeFavourites
	LiveHomeForYou     = core.LiveHomeForYou
	LiveHomeTrending   = core.LiveHomeTrending
)

// IsLiveHomeSource reports whether kind identifies a themed Live now row.
func IsLiveHomeSource(kind string) bool { return core.IsLiveHomeSource(kind) }

// LiveHomeShelves supplies ranked current airings to protocol-specific Home renderers.
type LiveHomeShelves interface {
	LiveHomeShelves(context.Context, *Viewer, time.Time, int, ...string) (map[string]LiveHomeShelf, error)
	LiveHomeRevision(context.Context, *Viewer) string
}

// LiveOnNow reads what is on now on some channels, as far as the viewer may see it.
type LiveOnNow interface {
	LiveOnNow(ctx context.Context, viewer *Viewer, now time.Time, channels []string) ([]LiveTVChannel, []LiveTVProgramme, error)
}

type LiveHomeShelf struct {
	Channels         []LiveTVChannel
	Programmes       []LiveTVProgramme
	TrendingFallback bool
}
