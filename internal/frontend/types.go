package frontend

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Protocol adapters use these aliases to exchange host values without importing
// domain packages directly. Their implementations remain owned by core.
type Viewer = core.Viewer
type Device = core.Device
type Title = core.Title
type KindTitlePresentation = core.KindTitlePresentation
type Collection = core.Collection
type Person = core.Person
type RatingKey = core.RatingKey

// ItemRef is a plugin item's stable identity (spec §2.2). Protocols that
// address plugin items by their ItemRef verbatim (Stremio's "pk:" id) exchange
// it through the host seam rather than importing core.
type ItemRef = core.ItemRef
type Playlist = core.Playlist
type MediaType = core.MediaType
type MediaClass = core.MediaClass
type MediaRole = core.MediaRole
type TitleParent = core.TitleParent
type MediaCredit = core.MediaCredit
type TitleReading = core.TitleReading
type TitleFact = core.TitleFact

// Lyrics are a title's words, timed or plain.
type Lyrics = core.Lyrics
type LyricLine = core.LyricLine
type LyricWord = core.LyricWord

const (
	MediaClassVideo     = core.MediaClassVideo
	MediaClassMusic     = core.MediaClassMusic
	MediaClassAudiobook = core.MediaClassAudiobook
	MediaClassBook      = core.MediaClassBook
	MediaClassPodcast   = core.MediaClassPodcast
	MediaClassPhoto     = core.MediaClassPhoto
)

const (
	MediaRoleItem       = core.MediaRoleItem
	MediaRoleArtist     = core.MediaRoleArtist
	MediaRoleAlbum      = core.MediaRoleAlbum
	MediaRoleTrack      = core.MediaRoleTrack
	MediaRoleSeries     = core.MediaRoleSeries
	MediaRoleBook       = core.MediaRoleBook
	MediaRoleAudiobook  = core.MediaRoleAudiobook
	MediaRolePart       = core.MediaRolePart
	MediaRoleShow       = core.MediaRoleShow
	MediaRoleEpisode    = core.MediaRoleEpisode
	MediaRoleCollection = core.MediaRoleCollection
	MediaRolePlaylist   = core.MediaRolePlaylist
)

type Page = core.Page
type WatchStatus = core.WatchStatus
type ReadingProgress = core.ReadingProgress
type StreamInfo = core.StreamInfo
type MediaInfo = core.MediaInfo

// Chapter is a probed or declared chapter marker.
type Chapter = core.Chapter
type DecideOptions = core.DecideOptions
type ClientCaps = core.ClientCaps
type PlaybackSourceHistory = core.PlaybackSourceHistory
type Decision = core.Decision
type FacetValue = core.FacetValue
type User = core.User

// LibraryID names one library (built-ins 1 = Movies, 2 = TV Shows).
type LibraryID = core.LibraryID

// MaxPageRows caps the number of rows on a Home or library page.
const MaxPageRows = core.MaxPageRows

// The built-in libraries.
const (
	LibraryMovies = core.LibraryMovies
	LibraryShows  = core.LibraryShows
)

// Home hub values stay owned by core. Adapters render hubs through these
// aliases.
type Hub = core.Hub
type HubContext = core.HubContext
type HomeSituation = core.HomeSituation

// Playback session and decision values stay owned by core. Adapters
// observe and render them through these aliases.
type PlaySession = core.PlaySession

// SessionLivenessStopped identifies a playback session that is no longer reusable.
const SessionLivenessStopped = core.SessionLivenessStopped

// SessionLivenessAway identifies a paused session with no viewer action for AwaySessionThreshold.
const SessionLivenessAway = core.SessionLivenessAway

// AwaySessionThreshold is the idle-pause duration after which a session becomes "away".
const AwaySessionThreshold = core.AwaySessionThreshold

// AwayResourceReleaser stops encoders and releases buffered media for an away session.
type AwayResourceReleaser = core.AwayResourceReleaser

// PausedSessionAway reports whether a paused session has had no viewer action for AwaySessionThreshold.
func PausedSessionAway(state string, lastActionAt, now time.Time) bool {
	return core.PausedSessionAway(state, lastActionAt, now)
}

// SessionVisible reports whether ps belongs in protocol session lists.
func SessionVisible(ps *PlaySession) bool { return core.SessionVisible(ps) }

// IsChannelInput reports whether a client ID is an own channel reading the film it airs.
func IsChannelInput(clientID string) bool { return core.IsChannelInput(clientID) }

// SessionPaused reports whether ps is explicitly paused (and not yet away).
func SessionPaused(ps *PlaySession) bool { return core.SessionPaused(ps) }

// ViewerReportIsAction distinguishes a viewer control action or advancing playhead from a paused heartbeat.
func ViewerReportIsAction(prevState string, hasPrevPos bool, prevPos time.Duration, newState string, newPos time.Duration, explicitAction bool) bool {
	return core.ViewerReportIsAction(prevState, hasPrevPos, prevPos, newState, newPos, explicitAction)
}

// EffectivePauseRetention returns the paused-stream limit under the shared core
// liveness rule (configured duration, defaulting to 30m, floored at the
// abandoned-session window).
func EffectivePauseRetention(configured time.Duration) time.Duration {
	return core.EffectivePauseRetention(configured, core.AbandonedSessionTimeout)
}

// PausedPastRetention reports whether an unbroken pause starting at pausedAt
// has passed retention at now under the shared core liveness rule.
func PausedPastRetention(pausedAt, now time.Time, retention time.Duration) bool {
	return core.PausedPastRetention(pausedAt, now, retention)
}

// PlaybackSourceRevision identifies the active source file for reuse of
// derived media after the host admits another play.
func PlaybackSourceRevision(s *PlaySession) string {
	if s != nil {
		if source, ok := s.Source.(interface{ SourceRevision() string }); ok {
			return source.SourceRevision()
		}
	}
	return core.SourceRevision(s)
}

// PlaybackTimeline applies a viewer's timeline report to its playback sessions.
type PlaybackTimeline = core.PlaybackTimeline
type DecisionKind = core.DecisionKind
type DecisionCandidate = core.DecisionCandidate
type DecisionTrace = core.DecisionTrace
type ReleaseVariant = core.ReleaseVariant
type VersionAvailability = core.VersionAvailability
type VersionProfile = core.VersionProfile
type ViewerChoiceSummary = core.ViewerChoiceSummary

const (
	VersionInstant     = core.VersionInstant
	VersionCached      = core.VersionCached
	VersionFetch       = core.VersionFetch
	VersionUnavailable = core.VersionUnavailable
)

const (
	DecisionDirectPlay = core.DecisionDirectPlay
	DecisionRemux      = core.DecisionRemux
	DecisionTranscode  = core.DecisionTranscode

	MP4InterleaveRemuxReason = core.MP4InterleaveRemuxReason
)

func IsLastViewedSort(raw string) bool { return core.IsLastViewedSort(raw) }
func TitleSortKey(s string) string     { return core.TitleSortKey(s) }
func FoldSortTitle(s string) string    { return core.FoldSortTitle(s) }
func EffectiveSortTitle(title, explicit string) string {
	return core.EffectiveSortTitle(title, explicit)
}

func IsSurroundAudioCodec(c string) bool { return core.IsSurroundAudioCodec(c) }

// Release and variant-resolution values stay owned by core. Adapters
// describe and label versions through these aliases.
type Source = core.Source
type Release = core.Release
type ReleaseInfo = core.ReleaseInfo
type ResolveRequest = core.ResolveRequest

const MaxVariants = core.MaxVariants

const VersionSelectorPrefix = core.VersionSelectorPrefix

const KindAutoVersionID = core.KindAutoVersionID

func ResolutionTier(w, h int) int { return core.ResolutionTier(w, h) }

func SourceLabel(s Source) string { return core.SourceLabel(s) }

// Library browse and history values stay owned by core. Adapters build
// queries and read results through these aliases.
type BrowseQuery = core.BrowseQuery
type CreditFilter = core.CreditFilter
type RowPresentation = core.RowPresentation
type Filter = core.Filter
type FilterGroup = core.FilterGroup
type StringFilter = core.StringFilter
type SortOrder = core.SortOrder
type SortSpec = core.SortSpec
type BrowseSortTerm = core.BrowseSortTerm
type HistoryEntry = core.HistoryEntry
type HistoryQuery = core.HistoryQuery
type HistoryCursor = core.HistoryCursor
type HistoryCount = core.HistoryCount
type WatchPage = core.WatchPage
type TitleFacts = core.TitleFacts

const (
	SortAdded              = core.SortAdded
	SortDuration           = core.SortDuration
	SortPopularity         = core.SortPopularity
	SortKey                = core.SortKey
	SortPlayed             = core.SortPlayed
	SortLastViewed         = core.SortLastViewed
	SortPlaylistMediaCount = core.SortPlaylistMediaCount
	SortPlaylistViewCount  = core.SortPlaylistViewCount
	SortRating             = core.SortRating
	SortReleased           = core.SortReleased
	SortTitle              = core.SortTitle
	SortPlayCount          = core.SortPlayCount
	SortAlbumCount         = core.SortAlbumCount
	SortIndex              = core.SortIndex
	SortRandom             = core.SortRandom
	SortUpdated            = core.SortUpdated
	SortContentRating      = core.SortContentRating
	SortYear               = core.SortYear
)

// Catalogue key kinds and constructors stay owned by core. Adapters compare
// and rebuild parent keys through these aliases.
const (
	KindShow    = core.KindShow
	KindSeason  = core.KindSeason
	KindEpisode = core.KindEpisode
	KindExtra   = core.KindExtra
)

func ShowKey(tmdb int64) RatingKey { return core.ShowKey(tmdb) }

func PluginKey(seq int64) RatingKey { return core.PluginKey(seq) }

func SeasonKey(show int64, season int) RatingKey {
	return core.SeasonKey(show, season)
}

// Protocol integration contracts remain implemented by the host.
type Presentations = core.Presentations
type VelaPresentation = core.VelaPresentation
type MediaBrowserPresentation = core.MediaBrowserPresentation
type StremioPresentation = core.StremioPresentation
type XtreamPresentation = core.XtreamPresentation
type SiloPresentation = core.SiloPresentation
type SessionPolicy = core.SessionPolicy
type FrontendHostPolicy = core.FrontendHostPolicy
type DeliveryPolicy = core.DeliveryPolicy
type RangeResponse = core.RangeResponse
type RangeRepresentation = core.RangeRepresentation

// Direct delivery crosses the same seam: a playback that can name the provider URL
// a session's file may be fetched from, and the link it names. A playback without
// the capability (a remote cluster, a fixture) simply relays.
type DirectSourceLink = core.DirectSourceLink

func NoteMediaRelay(playback Playback, sessionID, reason string) {
	core.NoteMediaRelay(playback, sessionID, reason)
}

type MediaRedirector = core.MediaRedirector

var WithRangeResponse = core.WithRangeResponse
var IsGrantCredential = core.IsGrantCredential
var IsAPIKeyCredential = core.IsAPIKeyCredential

// HLS output evidence is shared with adapters without exposing the encoder.
type HLSRung = core.HLSRung

// AdaptiveRungsAtOrBelow filters an eligible ladder by a client estimate.
// When the estimate is below the ladder, retain its lowest eligible encode.
func AdaptiveRungsAtOrBelow(rungs []HLSRung, cap int) []HLSRung {
	filtered := make([]HLSRung, 0, len(rungs))
	var lowest HLSRung
	for _, rung := range rungs {
		if rung.Bandwidth <= 0 {
			continue
		}
		if rung.Bandwidth <= cap {
			filtered = append(filtered, rung)
		}
		if !rung.VideoCopy && (lowest.Bandwidth == 0 || rung.Bandwidth < lowest.Bandwidth) {
			lowest = rung
		}
	}
	if len(filtered) == 0 && lowest.Bandwidth > 0 {
		filtered = append(filtered, lowest)
	}
	return filtered
}

type AdaptiveHLSSession = core.AdaptiveHLSSession
type QualityLimitation = core.QualityLimitation
type HLSDiagnosticSession = core.HLSDiagnosticSession
type HLSPreparationEvent = core.HLSPreparationEvent

// VersionIneligibleError reports a terminal client delivery refusal for a version.
type VersionIneligibleError = core.VersionIneligibleError

// OutputGeometry returns the encoded square-pixel size at the height cap.
func OutputGeometry(video *StreamInfo, maxHeight int) (int, int) {
	return core.VideoOutputGeometry(video, maxHeight)
}

// WithMovieResumeCutoff applies the client's movie recency window to watch reads.
func WithMovieResumeCutoff(ctx context.Context, since time.Time) context.Context {
	return core.WithMovieResumeCutoff(ctx, since)
}

// WithCollectionRowPresentedMovies applies the frontend's movie presentation
// when filtering an edited row.
func WithCollectionRowPresentedMovies(ctx context.Context, keys map[RatingKey]bool) context.Context {
	return core.WithCollectionRowPresentedMovies(ctx, keys)
}

func WithTitleTrackDetail(ctx context.Context, key RatingKey) context.Context {
	return core.WithTitleTrackDetail(ctx, key)
}

func IsTitleTrackDetail(ctx context.Context, key RatingKey) bool {
	return core.IsTitleTrackDetail(ctx, key)
}

func WithVersionPicker(ctx context.Context, key RatingKey) context.Context {
	return core.WithVersionPicker(ctx, key)
}

func IsVersionPicker(ctx context.Context, key RatingKey) bool {
	return core.IsVersionPicker(ctx, key)
}

func WithCachedTitleTracks(ctx context.Context, key RatingKey) context.Context {
	return core.WithCachedTitleTracks(ctx, key)
}
