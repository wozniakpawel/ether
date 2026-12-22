// Package core holds the domain types and the interfaces between Ether's
// components. It has no dependencies on other Ether packages, so every
// component can import it. Changing a type here is a contract change: keep
// edits additive.
package core

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
)

// SetupOwnerID is the reserved source-ownership principal for an admitted LAN
// open-setup request. It is never persisted as a user or accepted as a login.
// Producers must stop using it immediately when any real owner exists.
const SetupOwnerID int64 = 1<<63 - 1

// MediaType matches Plex's metadata "type" attribute.
type MediaType string

const (
	ManualPoster = 1 << iota
	ManualBackdrop
	ManualLogo
	ManualStill
)

const (
	TypeMovie   MediaType = "movie"
	TypeShow    MediaType = "show"
	TypeSeason  MediaType = "season"
	TypeEpisode MediaType = "episode"
)

// ManualTitleSource is an explicitly attached stream or granted file.
type ManualTitleSource struct {
	Plugin string `json:"plugin"`
	Kind   string `json:"kind"`
	Ref    string `json:"ref"`
}

// IDs are the external identifiers of a title. Episodes carry their show's
// IMDb/TVDB ids in ShowIDs on Title, and their own TMDB episode id here.
type IDs struct {
	TMDB int64  `json:"tmdb,omitempty"`
	IMDB string `json:"imdb,omitempty"`
	TVDB int64  `json:"tvdb,omitempty"`
}

type Person struct {
	TMDB      int64  `json:"tmdb,omitempty"`
	IMDB      string `json:"imdb,omitempty"`
	ID        string `json:"id,omitempty"` // catalogue person id when there is no TMDB id
	Name      string `json:"name"`
	Role      string `json:"role,omitempty"` // character for cast, job for crew
	ThumbPath string `json:"thumbPath,omitempty"`
}

// TitleParent names one ancestor in a plugin item's declared hierarchy,
// ordered nearest first (for example a track's [album, artist] or a book's
// [series]). Real hierarchy parents carry Key; synthetic facet-backed parents
// (such as a 1-level book's series facet) carry FacetID (e.g. "facet:series:Dune").
type TitleParent struct {
	BackdropPath string    `json:"-"`
	UpdatedAt    time.Time `json:"-"`
	Key          RatingKey `json:"-"`
	FacetID      string    `json:"facetId,omitempty"`
	Title        string    `json:"title"`
	Role         MediaRole `json:"role"`
	Index        int       `json:"index,omitempty"`
	IndexDisplay string    `json:"indexDisplay,omitempty"`
}

// MediaCredit preserves a plugin item's declared credit role alongside the
// resolved person identity (for example artist, albumArtist, author,
// narrator, composer, illustrator, translator, host).
type MediaCredit struct {
	Name      string `json:"name"`
	Role      string `json:"role"`
	PersonID  string `json:"personId,omitempty"`
	TMDB      int64  `json:"tmdb,omitempty"`
	ThumbPath string `json:"thumbPath,omitempty"`
}

// TitleReading describes readable document metadata for book-role items.
type TitleReading struct {
	Format string `json:"format"`          // "epub" | "pdf" | "cbz"
	Pages  int    `json:"pages,omitempty"` // page count when known
}

// TitleAudio holds playback chapter metadata for spoken-audio items. Treat it
// as read-only once attached to a Title, since Title copies share the pointer.
type TitleAudio struct {
	Chapter  *Chapter  // range of a synthetic track within one source file
	Chapters []Chapter // markers on the whole source file
}

// TitleFact is one plain label/value metadata pair surfaced on a title's
// detail page (for example label, publisher, ISBN, release type).
type TitleFact struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// PosterBrand describes a show's original network or a movie's first production company.
type PosterBrand struct {
	ID       int    `json:"id,omitempty"`
	Name     string `json:"name,omitempty"`
	LogoPath string `json:"logoPath,omitempty"`
}

// TitleText is a title's name and description in one language.
type TitleText struct {
	Language, Title, Summary, Tagline string
}

// Title is a catalogue item: movie, show, season or episode. Image paths are
// TMDB paths ("/abc.jpg"); the front end turns them into URLs.
type Title struct {
	Key          RatingKey `json:"key"`
	Type         MediaType `json:"type"`
	IDs          IDs       `json:"ids"`
	ManualType   string    `json:"manualType,omitempty"`
	ManualSearch string    `json:"-"`

	// AwaitingEpisodeRelease marks a metadata-only episode in a client listing.
	AwaitingEpisodeRelease bool `json:"-"`

	// CountsLate marks a series on a card whose numbers of seasons and episodes were not
	// there in time (WithCardCounts). It has none, and no reader keeps it.
	CountsLate bool `json:"-"`

	// Season summary counts are provisional until the episode mirror commits.
	SeasonSummaryOnly         bool `json:"-"`
	SeasonSummaryEpisodeCount int  `json:"-"`

	AttachedSource bool `json:"-"`
	// VideoRelease marks a film TMDB files as a video (a premiere special, a
	// recorded concert). Only a title fresh from TMDB carries it.
	VideoRelease  bool `json:"-"`
	ManualArtwork int  `json:"-"`

	// Plugin kind projections (spec §6.3, additive). KindLevel is the
	// declared MediaKindMeta level key a projected plugin item came from
	// (empty for catalogue titles); LibraryID is the owning library, set so
	// protocols can type and section a plugin item without a re-lookup.
	KindLevel   string    `json:"kindLevel,omitempty"`
	KindLabel   string    `json:"kindLabel,omitempty"`
	ContentKind MediaType `json:"contentKind,omitempty"`
	ItemRef     ItemRef   `json:"itemRef,omitempty"`
	LibraryID   LibraryID `json:"-"`
	TrackOrder  string    `json:"-"`
	ItemIndex   int       `json:"-"`
	OrderedList bool      `json:"-"` // plugin level with explicit ordered membership
	// StoredReleaseTimestamp preserves an index value whose projected date is zero.
	StoredReleaseTimestamp int64                  `json:"-"`
	CatalogAddedAt         int64                  `json:"-"` // catalogue insertion in Unix seconds
	PluginAddedAt          int64                  `json:"-"`
	KindLaunchable         bool                   `json:"-"` // a client runtime opens this item instead of a media stream
	KindAllowStereo        bool                   `json:"-"`
	KindPresentation       *KindTitlePresentation `json:"-"`
	LandscapeCard          bool                   `json:"-"`
	DateDisplay            string                 `json:"-"`
	Event                  *TitleEvent            `json:"-"` // set for an upcoming live event
	// MBItemType is the MediaBrowser (Jellyfin/Emby) item type the owning
	// kind's presentation declares for KindLevel (MusicAlbum, Audio, Book,
	// AudioBook, …); empty for catalogue titles and for levels the kind
	// does not map, which keep the video projection. ParentKey/ParentTitle
	// name the item's immediate parent in the declared hierarchy (a
	// track's album, an album's artist) where ShowKey names only the root.
	MBItemType  string      `json:"-"`
	ParentKey   RatingKey   `json:"-"`
	ParentTitle string      `json:"-"`
	Audio       *TitleAudio `json:"-"`
	// HomeVideo marks a plugin's Video item whose kind is presented to
	// Jellyfin and Emby as a homevideos library.
	HomeVideo bool `json:"-"`
	// SelfChild marks the synthetic playable-leaf incarnation of a
	// single-level playable container item (a flat MusicAlbum kind whose
	// album is one playable item): the title is the item itself, presented
	// once as its own child (an Audio track / Plex track, same Key) so
	// clients that only play leaf items can play it.
	SelfChild bool `json:"-"`

	// LyricsDeclared identifies a playable item whose kind declares lyrics.
	LyricsDeclared bool `json:"-"`

	// Media class, role, and structured non-video presentation metadata
	// (docs/plugin-kinds.md, additive). Never serialized to catalogue caches.
	MediaClass       MediaClass    `json:"-"`
	MediaRole        MediaRole     `json:"-"`
	RecordingID      string        `json:"-"` // shared by every release of one recording (KindItem.Recording)
	ReleaseGroupMBID string        `json:"-"` // MusicBrainz release-group UUID for on-demand Cover Art Archive fallback
	ReleaseMBID      string        `json:"-"` // MusicBrainz release UUID for on-demand Cover Art Archive fallback
	IndexDisplay     string        `json:"-"` // optional display string for fractional/non-integer series index (e.g. "1.5")
	Disc             int           `json:"-"` // disc / volume number for multi-disc albums
	MediaParents     []TitleParent `json:"-"` // ancestors nearest first
	MediaCredits     []MediaCredit `json:"-"` // declared credits preserving role
	MediaReading     *TitleReading `json:"-"` // readable document metadata (format, pages)
	MediaFacts       []TitleFact   `json:"-"` // plain label/value detail facts

	// Seasons and episodes.
	EpisodeOrder      EpisodeOrder `json:"-"`
	EpisodeAirDate    time.Time    `json:"-"`
	ShowKey           RatingKey    `json:"showKey,omitempty"`
	ShowIDs           IDs          `json:"showIds,omitempty"`
	ShowTitle         string       `json:"showTitle,omitempty"`
	ShowOriginalTitle string       `json:"showOriginalTitle,omitempty"` // canonical original series name, distinct from episode title
	ShowEnglishTitle  string       `json:"-"`                           // canonical en-US series name when catalogue language is non-English; release matching only
	ShowYear          int          `json:"showYear,omitempty"`          // series premiere year, distinct from episode air year
	SeasonTitle       string       `json:"seasonTitle,omitempty"`
	Season            int          `json:"season,omitempty"`
	Episode           int          `json:"episode,omitempty"`
	// AbsoluteEpisode counts an episode from the series start across its
	// regular seasons; 0 when an earlier season's size is unknown (additive).
	AbsoluteEpisode int `json:"absoluteEpisode,omitempty"`
	// ShowEpisodeCount is the catalogue total used for absolute search padding.
	ShowEpisodeCount int `json:"-"`

	Title         string `json:"title"`
	OriginalTitle string `json:"originalTitle,omitempty"`
	// EnglishTitle is TMDB's primary en-US title when the catalogue language
	// is non-English. It supports title and release matching and is never serialized.
	EnglishTitle string `json:"-"`
	SortTitle    string `json:"sortTitle,omitempty"`
	Tagline      string `json:"tagline,omitempty"`
	Summary      string `json:"summary,omitempty"`
	// Texts carries a freshly fetched title's name and description in the
	// languages viewers chose, on its way to storage. Reads leave it empty.
	Texts []TitleText `json:"-"`
	Year  int         `json:"year,omitempty"`
	// PrimaryReleased is TMDB's primary release_date for a movie. The title
	// year comes from it. Released stays the date added (theatrical, when
	// one exists). Empty when the year came from a premiere or the release
	// itself. Not serialized.
	PrimaryReleased time.Time `json:"-"`
	// FirstPublicScreening is the earliest dated premiere, theatrical or digital release.
	FirstPublicScreening time.Time `json:"-"`
	// HomeVideoReleased is the earliest digital or physical release, excluding TV airings.
	HomeVideoReleased time.Time `json:"-"`
	// TheatricalReleaseKnown records cinema evidence, including undated screenings.
	TheatricalReleaseKnown bool `json:"-"`
	// NoCinemaRelease tells that TMDB was asked and lists no cinema release or
	// premiere. False also stands for an answer that didn't keep it.
	NoCinemaRelease bool `json:"-"`
	// CinemaReleased is the first ordinary cinema release, without premieres and
	// limited runs.
	CinemaReleased time.Time `json:"-"`
	// HomeListedAt is when Ether first saw the film at a watch provider of any
	// country.
	HomeListedAt time.Time `json:"-"`
	// YearSource records which date produced Year: primary, premiere,
	// released, none, or missing. Empty means a row stored before that
	// date was kept. Not serialized.
	YearSource                  string        `json:"-"`
	Released                    time.Time     `json:"released,omitempty"`   // first air / release date
	AddedAt                     time.Time     `json:"addedAt,omitzero"`     // series/season latest aired episode, or a derived air date; not a catalogue insertion time
	LastAirDate                 time.Time     `json:"lastAirDate,omitzero"` // last aired episode date when known
	HomeReleaseChecked          bool          `json:"homeReleaseChecked,omitempty"`
	HomeReleased                time.Time     `json:"homeReleased,omitempty"`
	HomeReleaseFallbackAdmitted bool          `json:"homeReleaseFallbackAdmitted,omitempty"`
	Runtime                     time.Duration `json:"runtime,omitempty"`
	Status                      string        `json:"status,omitempty"` // TMDB status: Released, In Production, Ended...

	Genres             []string `json:"genres,omitempty"`
	PlayedCreditsScene string   `json:"-"`                  // Positive evidence from a played movie.
	Keywords           []string `json:"keywords,omitempty"` // TMDB keywords (lower-case), for content-based recommendations
	// AlternativeTitles are other names the title goes by (TMDB alternative
	// titles: romanized originals, regional and working titles). Release
	// matching only; never serialized (additive). Episodes and seasons carry
	// their series' in ShowAlternativeTitles.
	AlternativeTitles     []string `json:"-"`
	ShowAlternativeTitles []string `json:"-"`
	RemoteTrailerName     string   `json:"remoteTrailerName,omitempty"`
	RemoteTrailerURL      string   `json:"remoteTrailerURL,omitempty"`
	Studios               []string `json:"studios,omitempty"`
	Countries             []string `json:"countries,omitempty"`
	Language              string   `json:"language,omitempty"` // ISO 639-1 original language
	// SummaryLanguage and TaglineLanguage describe the copy when its locale is known.
	SummaryLanguage string `json:"-"`
	TaglineLanguage string `json:"-"`
	// ContentRating is the certification in contentrating's stored form:
	// bare US labels ("PG", "TV-14"), region-qualified otherwise ("de/6").
	ContentRating string `json:"contentRating,omitempty"`
	// ContentRatingSource records where ContentRating came from: "tmdb:US:6"
	// (TMDB, country, movie release type), "tmdb:CA" (TV), "omdb", "mdblist".
	ContentRatingSource string `json:"contentRatingSource,omitempty"`
	// ContentRatings holds per-country bare certificates keyed by uppercase
	// ISO 3166-1 country code (for example "US": "PG-13", "GB": "12A", "DE": "12")
	// so viewer-localized surfaces can pick the viewer's preferred region.
	ContentRatings map[string]string `json:"-"`
	// EnforcementRating maps certifications to the US scale ("G", "PG",
	// "PG-13", "R", "NC-17") or marks uncertified adult/adult-keyword titles
	// ("XXX") for viewer rating enforcement without altering ContentRating.
	EnforcementRating string `json:"-"`
	Adult             bool   `json:"adult,omitempty"`

	Rating     float64 `json:"rating,omitempty"` // TMDB vote average 0-10
	VoteCount  int     `json:"voteCount,omitempty"`
	Popularity float64 `json:"popularity,omitempty"`
	// SearchScore is how well the title answers the search that returned it
	// (1 is the exact title; zero outside search results). Frontends order
	// result groups and report relevance from it. Never persisted.
	SearchScore float64 `json:"-"`
	// SearchExactName is the folded name that matched the query exactly.
	SearchExactName string `json:"-"`
	// SearchOutside marks a search result the library does not hold: a
	// long-tail title or a provider's hit. Never persisted.
	SearchOutside bool `json:"-"`

	PosterPath   string `json:"posterPath,omitempty"`
	BackdropPath string `json:"backdropPath,omitempty"`
	StillPath    string `json:"stillPath,omitempty"` // episodes
	LogoPath     string `json:"logoPath,omitempty"`
	ThumbPath    string `json:"-"` // plugin item 16:9 thumb role when present
	// PosterBrand is the original TV network or the first movie production company.
	PosterBrand *PosterBrand `json:"-"`
	// TitledBackdropPath holds the best language-tagged landscape artwork path
	// captured alongside title details, with TitledBackdropLanguage recording its
	// ISO 639-1 tag.
	TitledBackdropPath     string `json:"-"`
	TitledBackdropLanguage string `json:"-"`

	Cast      []Person `json:"cast,omitempty"`
	Directors []Person `json:"directors,omitempty"`
	Writers   []Person `json:"writers,omitempty"`
	Crew      []Person `json:"crew,omitempty"` // creators, cinematographers, composers (additive)

	CollectionID   int64  `json:"collectionId,omitempty"` // TMDB franchise
	CollectionName string `json:"collectionName,omitempty"`

	ChildCount int `json:"childCount,omitempty"` // seasons of a show, episodes of a season
	LeafCount  int `json:"leafCount,omitempty"`  // episodes of a show
	// Waiting are the aired episodes that LeafCount leaves out, because no real copy
	// shows them yet. Whoever has begun one counts it.
	Waiting           []RatingKey    `json:"-"`
	ChildCounts       map[string]int `json:"-"` // plugin container child counts keyed by role (or level key when role-less)
	PrimaryChildLevel string         `json:"-"` // primary direct child level for a branching plugin container

	UpdatedAt time.Time `json:"updatedAt,omitempty"`

	// LastViewedSortAt is the viewer-specific history sort key in Unix nanoseconds.
	LastViewedSortAt int64 `json:"-"`
}

// ShowTrajectory summarizes a series' season/episode rating arc (additive).
type ShowTrajectory struct {
	ShowKey       RatingKey `json:"showKey"`
	EarlyRating   float64   `json:"earlyRating,omitempty"`
	FinaleRating  float64   `json:"finaleRating,omitempty"`
	PeakRating    float64   `json:"peakRating,omitempty"`
	RatedSeasons  int       `json:"ratedSeasons,omitempty"`
	SticksLanding bool      `json:"sticksLanding,omitempty"`
}

// IsAnime uses catalogue keywords or Japanese animation metadata.
// WatchedThreshold is the fraction of a video or audio item that counts as finished.
const WatchedThreshold = 0.90

// ReachedWatchedThreshold reports whether a playhead completed the item.
func ReachedWatchedThreshold(offset, duration time.Duration) bool {
	return duration > 0 && float64(offset) >= WatchedThreshold*float64(duration)
}

// CurrentResume reports whether the current viewing has an unfinished position.
func (ws WatchStatus) CurrentResume() bool {
	return ws.ViewOffset > 0 && !ReachedWatchedThreshold(ws.ViewOffset, ws.Duration)
}

// MoreRecentResume compares current viewings, regardless of past completions.
func (ws WatchStatus) MoreRecentResume(other WatchStatus) bool {
	if !ws.CurrentResume() {
		return false
	}
	if !other.CurrentResume() || !ws.LastViewedAt.Equal(other.LastViewedAt) {
		return !other.CurrentResume() || ws.LastViewedAt.After(other.LastViewedAt)
	}
	if !ws.UpdatedAt.Equal(other.UpdatedAt) {
		return ws.UpdatedAt.After(other.UpdatedAt)
	}
	return ws.Key < other.Key
}

// ContinueFinished also covers imported resume positions beyond the watched threshold.
func (ws WatchStatus) ContinueFinished() bool {
	return ws.ViewCount > 0 || ReachedWatchedThreshold(ws.ViewOffset, ws.Duration)
}

// CompareEpisodeSequence orders episodes by their presented coordinates.
func CompareEpisodeSequence(a, b Title) int {
	if order := cmp.Compare(a.Season, b.Season); order != 0 {
		return order
	}
	if order := cmp.Compare(a.Episode, b.Episode); order != 0 {
		return order
	}
	return cmp.Compare(a.Key, b.Key)
}

// HasEpisodeNumbering reports whether to show TV season and episode numbers.
// Plugin hierarchy projections can use TypeEpisode for any playable child.
func (t Title) HasEpisodeNumbering() bool {
	return t.Type == TypeEpisode && (!t.Key.IsPluginKey() ||
		t.MediaRole == MediaRoleEpisode && (t.MediaClass == "" || t.MediaClass == MediaClassVideo))
}

// IsPersonalHomeVideo identifies a native personal-library video leaf.
func (t Title) IsPersonalHomeVideo() bool {
	return t.Key.IsLocalFileKey() && t.KindLevel == "video" && t.MBItemType == "Video"
}

// EpisodeShowKey identifies the series of an episode, including episodes
// with allocated keys whose ancestry is stored on the title.
func (t Title) EpisodeShowKey() RatingKey {
	if t.Type != TypeEpisode {
		return 0
	}
	if t.ShowKey != 0 {
		return t.ShowKey
	}
	return t.Key.Parent().Parent()
}

func (t *Title) IsAnime() bool {
	for _, k := range t.Keywords {
		if strings.EqualFold(k, "anime") {
			return true
		}
	}
	if !strings.EqualFold(t.Language, "ja") {
		return false
	}
	for _, g := range t.Genres {
		if strings.EqualFold(g, "Animation") {
			return true
		}
	}
	return false
}

// IsReleased reports a passed release/air date or a verified movie home release.
// Home evidence does not change the theatrical date used for date added.
func (t *Title) IsReleased(now time.Time) bool {
	return (t.ManualType != "" && t.Released.IsZero()) || (!t.Released.IsZero() && !t.Released.After(now)) || (t.Type == TypeMovie && t.HomeReleaseChecked && !t.HomeReleased.IsZero() && !t.HomeReleased.After(now))
}

// IsFutureRelease distinguishes a future cinema date from a movie already
// released digitally. Released remains the date used for date-added display.
func (t *Title) IsFutureRelease(now time.Time) bool {
	return !t.Released.IsZero() && t.Released.After(now) && !t.IsReleased(now)
}

// PinnedReleaseError describes a failure of the owner's chosen source.
type PinnedReleaseError struct {
	Release string
	Reason  string
	Cause   error
}

func (e *PinnedReleaseError) Error() string {
	return fmt.Sprintf("The pinned release %q couldn't be opened: %s", e.Release, e.Reason)
}

// Unwrap preserves specific failures while keeping ordinary availability
// classification out of pin errors.
func (e *PinnedReleaseError) Unwrap() error {
	if errors.Is(e.Cause, ErrNotAvailable) {
		return nil
	}
	return e.Cause
}

// ErrPlayPending is a play that another server cannot take over yet: ask again.
var ErrPlayPending = errors.New("the play cannot be taken over yet")

// ErrSessionOwnerGone is a playback session whose server does not answer, and
// ErrNoSessionPeer means that the servers of a cluster have no private
// connection to each other.
var (
	ErrSessionOwnerGone = errors.New("The server that plays this doesn't answer")
	ErrNoSessionPeer    = errors.New("no private connection to the other servers")
)

var (
	ErrNotFound              = errors.New("not found")
	ErrNotAvailable          = errors.New("not available yet")      // no acceptable release exists
	ErrMoreCandidates        = errors.New("more candidates remain") // per-call validation budget hit with untried candidates left
	ErrVersionUnavailable    = errors.New("version unavailable")
	ErrPreparing             = errors.New("item is still being prepared")
	ErrJobsBusy              = errors.New("playback preparation jobs are all busy")
	ErrContentRating         = fmt.Errorf("blocked by content rating: %w", ErrNotFound)
	ErrPlaybackContentPolicy = fmt.Errorf("blocked by content policy: %w", ErrNotFound)
	ErrUnreleased            = errors.New("title has not been released")
	ErrArticleMissing        = errors.New("article missing on all providers")
	// ErrCopyGone marks a finished check: this copy can't be played here.
	ErrCopyGone        = errors.New("copy is gone")
	ErrArticleCorrupt  = errors.New("corrupt article or media data")
	ErrReleaseRejected = errors.New("release cannot be streamed")
	// ErrNoUsableFile reports a structural verdict that a release contains no
	// file usable for the request (for example, no matching audio/book file or
	// no playable video), distinct from transient transport/article failures.
	ErrNoUsableFile        = errors.New("release has no usable file for this request")
	ErrArchiveUnstreamable = errors.New("this archive format or compression method cannot be streamed")
	ErrSourceUnavailable   = errors.New("media source temporarily unavailable")
	ErrBudgetExhausted     = errors.New("indexer daily budget exhausted")
	ErrIndexerHostBusy     = errors.New("indexer host busy")
	ErrStreamLimit         = errors.New("stream limit reached")
	ErrPlexSignInRejected  = errors.New("This device's Plex sign-in wasn't accepted")
	ErrUnauthorized        = errors.New("unauthorized")
	ErrForbidden           = errors.New("frontend: forbidden")
	// ErrPolicyUnconfirmed means the durable policy store could not be read.
	// Callers may keep an unrestricted cached decision. Restricted viewers fail closed.
	ErrPolicyUnconfirmed = errors.New("policy store unavailable")
	// ErrSeekUnavailable means a page's seek title no longer matches its
	// filter; the caller pages by offset instead.
	ErrSeekUnavailable        = errors.New("seek title unavailable")
	ErrLibraryPageUnavailable = errors.New("cannot open this page of the library")
	// ErrVideoTranscodingDisabled means delivery requires re-encoding video
	// while transcode.videoTranscoding is set to "off".
	ErrVideoTranscodingDisabled error = videoTranscodingDisabledError{}
	ErrClientConversionRefused        = errors.New("client requested playback without conversion")
)

// ErrSourceResting is an account that takes a short rest after failures. It says
// nothing about the copy that was asked for.
var ErrSourceResting = fmt.Errorf("%w", ErrSourceUnavailable)

// ChannelSourceLimitError means that every copy of a title that is left is
// above the bitrate limit of the channel's request. It comes with
// ErrNotAvailable.
type ChannelSourceLimitError struct {
	// NeedsKbps is the limit that lets the smallest of them in, as a last resort.
	NeedsKbps int
}

func (*ChannelSourceLimitError) Error() string { return "source exceeds channel delivery budget" }

type videoTranscodingDisabledError struct{}

func (videoTranscodingDisabledError) Error() string {
	return "needs a video transcode, and transcoding is off"
}

func (videoTranscodingDisabledError) Unwrap() error { return ErrNotAvailable }

// ErrSourceLayoutUnknown means structural validation ended before the media files could be identified.
var ErrSourceLayoutUnknown = errors.New("media files could not be identified")

// ErrKindCandidatesRejected means the plugin received releases but returned
// no playable candidate.
var ErrKindCandidatesRejected = fmt.Errorf("releases found but rejected: %w", ErrReleaseRejected)

const ReasonNotMediaFile = "Not a media file"

// ReasonOtherTitle blocks a release for what it is, not for how it reads.
const ReasonOtherTitle = "release names the other title"

// ErrNotMediaFile identifies a release rejected for executable content.
var ErrNotMediaFile = notMediaFileError{}

type notMediaFileError struct{}

func (notMediaFileError) Error() string { return ReasonNotMediaFile }
func (notMediaFileError) Unwrap() error { return ErrReleaseRejected }

const KindNoPlayableVersionMessage = "No playable version found"

// PlaybackRejectionReason identifies server-approved details for client display.
type PlaybackRejectionReason uint8

const PlaybackRejectionSceneDateMismatch PlaybackRejectionReason = 1

// ErrNoCopyFound reports that a search found no copies of the requested title.
var ErrNoCopyFound error = noCopyFoundError{}

type noCopyFoundError struct{}

func (noCopyFoundError) Error() string { return "No copy was found" }
func (noCopyFoundError) Unwrap() error { return ErrNotAvailable }

// OnlyDifferentTitlesError carries the owner's reason for a no-copy outcome.
type OnlyDifferentTitlesError struct {
	// Title is the parsed name of the search's sole candidate, when known.
	Title string
}

func (e *OnlyDifferentTitlesError) Error() string {
	if e.Title != "" {
		return fmt.Sprintf("The only copy found was for a different title (%s).", e.Title)
	}
	return "The search only found copies for other titles."
}

func (*OnlyDifferentTitlesError) Unwrap() error { return ErrNoCopyFound }

// NoProfileReleaseError carries the quality profile used for a search with no match.
type NoProfileReleaseError struct {
	Profile string
}

func (e *NoProfileReleaseError) Error() string {
	return fmt.Sprintf("No release matched this viewer's quality profile (%s)", e.Profile)
}

func (e *NoProfileReleaseError) Unwrap() error { return ErrNotAvailable }

// RequiredAudioLanguageError reports that no release matched the quality
// profile's required Audio language. It unwraps to ErrNotAvailable so existing
// availability checks keep working while frontends surface the actionable hint.
type RequiredAudioLanguageError struct {
	Language string
}

func (e *RequiredAudioLanguageError) Error() string {
	if e == nil || strings.TrimSpace(e.Language) == "" {
		return "No release in the required language found; set Audio language to Preferred to allow other languages"
	}
	return fmt.Sprintf("No %s release found; set Audio language to Preferred to allow other languages", strings.TrimSpace(e.Language))
}

func (e *RequiredAudioLanguageError) Unwrap() error { return ErrNotAvailable }

// ProviderConnectionCapError reports that an upstream live provider's
// concurrent connection limit has been reached.
type ProviderConnectionCapError struct {
	Provider string
	Max      int // for LinesProvider the provider's own figures, where it gave them
	InUse    int
	Cause    error
	// Taken says who says that no connection is free. The verdict is the same for
	// all of them; what people are told is not.
	Taken LinesTaken
	// Watching names who watches what on every connection, as far as the viewer
	// who is told may know it; empty otherwise.
	Watching []string
}

// LinesTaken is who says that a live provider has no connection free.
type LinesTaken int

const (
	LinesUnsaid   LinesTaken = iota // nothing more is known
	LinesHere                       // this server's own streams take them all
	LinesProvider                   // the provider says so
	LinesRefused                    // it refused while another stream ran or had just ended: perhaps a limit
)

func (e *ProviderConnectionCapError) Error() string {
	if e == nil {
		return "provider connection limit reached"
	}
	name := strings.TrimSpace(e.Provider)
	if name == "" {
		name = "Your provider"
	}
	switch e.Taken {
	case LinesProvider:
		return fmt.Sprintf("%s says all its connections are in use", name)
	case LinesRefused:
		return fmt.Sprintf("%s refused the channel while another stream was running or had just ended", name)
	}
	if e.Max == 1 {
		return fmt.Sprintf("%s allows 1 connection", name)
	}
	if e.Max > 0 {
		return fmt.Sprintf("%s allows %d connections", name, e.Max)
	}
	return fmt.Sprintf("%s connection limit reached", name)
}

func (e *ProviderConnectionCapError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrStreamLimit
}

// PreparingError wraps ErrPreparing with a suggested retry delay (#580).
// Err, when set, preserves an underlying cause (such as core.ErrDownloadQueued)
// while keeping ErrPreparing as the primary sentinel.
type PreparingError struct {
	RetryAfter time.Duration
	Err        error
}

func (e *PreparingError) Error() string {
	if e != nil && e.Err != nil {
		return e.Err.Error()
	}
	return ErrPreparing.Error()
}
func (e *PreparingError) Is(target error) bool { return target == ErrPreparing }
func (e *PreparingError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// PreparingFromPending constructs an ErrPreparing carrying a retry delay from
// a plugin's PendingReply.RetryInMS hint, defaulting to 5s when unspecified.
// A sub-second hint is kept (floored at 250ms): a server-side wait polls a
// staged resolve at the plugin's pace, while the HTTP Retry-After still
// rounds up to whole seconds.
func PreparingFromPending(retryInMS int64) error {
	d := 5 * time.Second
	if retryInMS > 0 {
		d = time.Duration(retryInMS) * time.Millisecond
		if d < 250*time.Millisecond {
			d = 250 * time.Millisecond
		} else if d > 60*time.Second {
			d = 60 * time.Second
		}
	}
	return &PreparingError{RetryAfter: d}
}

// PreparingRetrySeconds returns the HTTP Retry-After value in whole seconds
// for err, rounding sub-second durations up and using fallback (default 5)
// when err carries no explicit RetryAfter.
func PreparingRetrySeconds(err error, fallback int) int {
	if fallback <= 0 {
		fallback = 5
	}
	var pe *PreparingError
	if errors.As(err, &pe) && pe != nil && pe.RetryAfter > 0 {
		sec := int((pe.RetryAfter + time.Second - 1) / time.Second)
		if sec < 1 {
			sec = 1
		}
		if sec > 300 {
			sec = 300
		}
		return sec
	}
	return fallback
}

// JobsBusyError wraps ErrJobsBusy with an honest refusal message and retry delay (#590).
type JobsBusyError struct {
	Message    string
	RetryAfter time.Duration
}

func (e *JobsBusyError) Error() string {
	if e != nil && e.Message != "" {
		return e.Message
	}
	return ErrJobsBusy.Error()
}

func (e *JobsBusyError) Is(target error) bool { return target == ErrJobsBusy }

// JobsBusyFromPending constructs an ErrJobsBusy carrying the refusal message and
// a retry delay from PendingReply.RetryInMS, defaulting to 5s when unspecified.
func JobsBusyFromPending(message string, retryInMS int64) error {
	d := 5 * time.Second
	if retryInMS > 0 {
		d = time.Duration(retryInMS) * time.Millisecond
		if d < time.Second {
			d = time.Second
		} else if d > 60*time.Second {
			d = 60 * time.Second
		}
	}
	return &JobsBusyError{Message: message, RetryAfter: d}
}

// JobsBusyRetrySeconds returns the HTTP Retry-After value in whole seconds for
// an ErrJobsBusy error, rounding sub-second durations up and using fallback
// (default 5) when err carries no explicit RetryAfter.
func JobsBusyRetrySeconds(err error, fallback int) int {
	if fallback <= 0 {
		fallback = 5
	}
	var be *JobsBusyError
	if errors.As(err, &be) && be != nil && be.RetryAfter > 0 {
		sec := int((be.RetryAfter + time.Second - 1) / time.Second)
		if sec < 1 {
			sec = 1
		}
		if sec > 300 {
			sec = 300
		}
		return sec
	}
	return fallback
}

// JobsBusyMessage returns the viewer-facing message for an ErrJobsBusy refusal.
func JobsBusyMessage(err error) string {
	var be *JobsBusyError
	if errors.As(err, &be) && be != nil && be.Message != "" {
		return be.Message
	}
	return "Four playback preparation jobs are already running; wait for one to finish."
}

// JobsBusyErrorBody encodes the standard JSON media error envelope for jobs_busy.
func JobsBusyErrorBody(err error) []byte {
	b, _ := json.Marshal(map[string]any{
		"error": map[string]string{
			"code":    "jobs_busy",
			"message": JobsBusyMessage(err),
		},
	})
	return b
}

// User is a Plex account with access to this server: the owner or a friend
// the owner shared with on plex.tv.
type User struct {
	// Timestamps are internal identity metadata and do not change existing wire JSON.
	CreatedAt time.Time `json:"-"`
	UpdatedAt time.Time `json:"-"`
	// DefaultVelaSkinID is the optional default for this viewer’s Vela profile.
	DefaultVelaSkinID string `json:"-"`
	// Delegated marks short-lived server credentials; these never grant owner access.
	Delegated bool `json:"-"`
	// PlexRestricted marks a managed Plex Home profile.
	PlexRestricted bool `json:"-"`
	// Hidden hides the viewer from public sign-in user pickers (Jellyfin/Emby IsHidden).
	Hidden      bool   `json:"-"`
	ID          int64  `json:"id"` // local id
	PlexID      int64  `json:"plexId"`
	UUID        string `json:"uuid,omitempty"`
	Username    string `json:"username"`
	Title       string `json:"title"` // display name
	ProfileName string `json:"-"`     // local display name override
	Email       string `json:"email,omitempty"`
	Thumb       string `json:"thumb,omitempty"`
	IsOwner     bool   `json:"isOwner"`

	StreamLimit       int         `json:"streamLimit"`       // 0 = server default
	MaxContentRating  string      `json:"maxContentRating"`  // "" = unrestricted, e.g. "PG-13", "TV-14"
	SubtitleLanguages []string    `json:"subtitleLanguages"` // ISO 639-1, preference order
	AudioLanguages    []string    `json:"audioLanguages"`
	PreferOriginal    bool        `json:"preferOriginal,omitempty"`
	AllowedLibraries  []LibraryID `json:"allowedLibraries"` // empty = all libraries (§1.4)
}

// StoredAllLibraries is the auth_users.allowed_libraries value for a viewer the
// owner gave every library. An empty list there means Ether adds no
// restriction, so the libraries shared with the viewer on plex.tv apply.
const StoredAllLibraries = `"all"`

// ClientCaps is what a Plex client can play, derived from X-Plex-* headers,
// the client profile and its declared limits.
// SupportsImageSubtitleWindow checks the Vela client's bitmap declaration.
func (c ClientCaps) SupportsImageSubtitleWindow(track StreamInfo) bool {
	return c.SupportsImageSubtitleWindowIn(track, "")
}

// SupportsImageSubtitleWindowIn applies the declaration to the source track.
func (c ClientCaps) SupportsImageSubtitleWindowIn(track StreamInfo, sourceContainer string) bool {
	if c.Protocol != "vela" || !c.ImageSubtitleWindowsExplicit || track.External || ImageSubtitleWindowFormat(track.Codec) == "" || c.Profiles == nil {
		return false
	}
	return slices.ContainsFunc(c.Profiles.Subtitles, func(p ClientSubtitleProfile) bool {
		return MatchesSubtitleProfile(p, track, "external", sourceContainer)
	})
}

// SupportsEmbeddedImageSubtitle matches a bitmap track against native codecs,
// accepting the probe and client aliases.
func SupportsEmbeddedImageSubtitle(track StreamInfo, formats []string) bool {
	format := embeddedImageSubtitleFormat(track.Codec)
	return !track.External && format != "" && slices.ContainsFunc(formats, func(declared string) bool {
		return embeddedImageSubtitleFormat(declared) == format
	})
}

func embeddedImageSubtitleFormat(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "dvbsub", "dvb_subtitle":
		return "dvbsub"
	case "xsub":
		return "xsub"
	default:
		return ImageSubtitleWindowFormat(codec)
	}
}

type ClientCaps struct {
	// LiveAdmissionID keeps one viewing unit when a coordinator replaces
	// a failed live worker. Only trusted tune requests provide it.
	LiveAdmissionID string `json:"-"`
	// PluginName is the installed app's display name for owner Activity.
	PluginName string `json:"-"`
	// RestartSourceID carries an authenticated delivery binding's previous
	// source ID into local playback accounting.
	RestartSourceID string `json:"-"`
	// RestartRangeStart is the requested byte position of a continuing part.
	RestartRangeStart int64 `json:"-"`
	// NoDeviceFit selects a source for storage or availability without a playback device.
	NoDeviceFit                  bool       `json:"-"`
	Screen                       ScreenSize `json:"-"`
	ImageSubtitleWindowsExplicit bool       `json:"imageSubtitleWindowsExplicit,omitempty"`
	// StaticRead scopes a MediaBrowser file fallback to its own playback slot.
	StaticRead         bool `json:"-"`
	DVProfilesExplicit bool `json:"dvProfilesExplicit,omitempty"` // preserves an explicit empty profile set
	// DVProfileVariants restricts client-declared profiles to the exact input variants.
	DVProfileVariants []string `json:"dvProfileVariants,omitempty"`
	// DV7Declared preserves Vela's profile 7 declaration for original playback
	// independently of the registry profiles used for streams.
	DV7Declared bool `json:"dv7Declared,omitempty"`
	// DV81Declared records an affirmative 8.1 declaration from a client
	// whose protocol represents Dolby Vision variants outside that list.
	DV81Declared bool `json:"dv81Declared,omitempty"`
	// DV81FMP4HLS allows preserving Dolby Vision 8.1 video in fMP4 HLS.
	DV81FMP4HLS bool `json:"dv81Fmp4Hls,omitempty"`
	// DV81Unsupported records a profile's explicit refusal of DV 8.1.
	DV81Unsupported bool `json:"dv81Unsupported,omitempty"`
	// DVProfilesForced records an owner-forced non-empty Dolby Vision profile list.
	DVProfilesForced bool `json:"-"`
	// ForcedOverrideApplied records a runtime declaration replaced by an owner edit.
	ForcedOverrideApplied bool              `json:"-"`
	OwnerPlayback         OwnerPlaybackCaps `json:"-"`
	// Broadcast inputs are selected for the channel rendition, independently
	// of viewer quality preferences. Exclusions last only for this airing.
	BroadcastBitrateKbps int `json:"-"`
	// BroadcastLastResort also takes copies a channel otherwise never opens,
	// a remux or one of unknown length: there is no other.
	BroadcastLastResort   bool     `json:"-"`
	BroadcastExclude      []string `json:"-"`
	BroadcastReadyRelease string   `json:"-"`
	// BroadcastPreloadSource prepares a larger channel source ahead of time,
	// so the ordinary channel limit on source size does not apply.
	BroadcastPreloadSource bool `json:"-"`
	// BroadcastSourceMaxHeight is 2160 only for a fixed 4K channel whose
	// source decoder can convert HDR to SDR. It applies to early preparation.
	BroadcastSourceMaxHeight int `json:"-"`

	// ClientAttemptID groups refusals for a client-chosen playback session.
	ClientAttemptID string `json:"-"`
	// Playback telemetry is supplied by the adapter.
	InferBuffering      bool `json:"inferBuffering,omitempty"`
	NoPlaybackTelemetry bool `json:"noPlaybackTelemetry,omitempty"`

	// LiveRecoveryEncode requires an encoded live timeline for this tune.
	LiveRecoveryEncode bool `json:"-"`
	// LiveAudioProcessing carries explicit playback overrides to the live worker.
	LiveAudioProcessing AudioProcessing `json:",omitzero"`

	// BestEffortLiveStart bounds startup waits; playlist requests finish admission.
	BestEffortLiveStart bool `json:"bestEffortLiveStart,omitempty"`
	// NativeBrowserLiveHLS requires the browser's minimum startup window.
	NativeBrowserLiveHLS bool `json:"-"`
	// AppleBrowserHLS marks a browser that plays a live list with Apple's own player.
	AppleBrowserHLS bool `json:"appleBrowserHLS,omitempty"`
	// GuidePreview marks a live session requested by a guide preview.
	GuidePreview bool `json:"guidePreview,omitempty"`
	// DeferLivePlaylist permits a cold virtual tune to finish admission before media is published.
	DeferLivePlaylist bool `json:"-"`
	// ProbeLiveWithoutCodecs requires codec analysis even without declared codecs.
	ProbeLiveWithoutCodecs bool `json:"probeLiveWithoutCodecs,omitempty"`
	// ProbeLiveInput requests source facts before live delivery selection.
	ProbeLiveInput bool `json:"probeLiveInput,omitempty"`

	// PreserveEmptyVideoCodecs prevents registry inference when the adapter owns codec defaults.
	PreserveEmptyVideoCodecs bool `json:"preserveEmptyVideoCodecs,omitempty"`
	// OriginalPlayback describes a separate file demuxer and decoder for source selection.
	OriginalPlayback *OriginalPlaybackCapabilities `json:"originalPlayback,omitempty"`
	// DeferSourceCodecValidation lets delivery selection handle a source codec mismatch.
	DeferSourceCodecValidation bool `json:"deferSourceCodecValidation,omitempty"`
	// AwaitAdmissionIndex briefly joins the generation-owned index before delivery selection.
	AwaitAdmissionIndex bool `json:"awaitAdmissionIndex,omitempty"`

	ClientIP string `json:"clientIp,omitempty"` // trusted-proxy-resolved address, when known

	// HLSTextRenditions: the client takes an embedded text subtitle as a
	// WebVTT rendition of the session's HLS stream (Silo's
	// hls_subtitle_renditions_v1), so the cues ride the picture's input read
	// instead of a whole-file sidecar extraction. It does not make the
	// session prefer HLS: original-file playback stays the client's choice.
	HLSTextRenditions bool `json:"hlsTextRenditions,omitempty"`
	// HLSSelectTextAsEmbedded identifies players that select WebVTT
	// rendition groups through their embedded track selector.
	HLSSelectTextAsEmbedded bool `json:"hlsSelectTextAsEmbedded,omitempty"`

	Profiles        *ClientCapabilityProfiles `json:"profiles,omitempty"`
	Protocol        Protocol                  `json:"protocol,omitempty"`
	Product         string                    `json:"product"`  // X-Plex-Product: "Plex Web", "Plex for iOS", "Plex for Apple TV"
	Platform        string                    `json:"platform"` // X-Plex-Platform
	PlatformVersion string                    `json:"platformVersion"`
	Device          string                    `json:"device"`
	DeviceName      string                    `json:"deviceName"`
	Model           string                    `json:"model,omitempty"` // X-Plex-Model, e.g. "AppleTV5,3"; recorded for display
	ClientID        string                    `json:"clientId"`        // X-Plex-Client-Identifier
	Version         string                    `json:"version"`
	// App names the list or sign-in of an app that doesn't say which device it is. ClientID
	// then tells the players of that list apart; the device list and the history show
	// App. AppLimit is how many streams the list itself may have at once; 0 is no limit
	// beyond its viewer's.
	App            string `json:"app,omitempty"`
	AppLimit       int    `json:"appLimit,omitempty"`
	MultiviewGroup string `json:"multiviewGroup,omitempty"`
	MultiviewTile  int    `json:"multiviewTile,omitempty"`

	// PreferredSourceHeight softly favors a known HD source for a new quality
	// request. It never constrains eligibility or replaces an active source.
	PreferredSourceHeight     int    `json:"preferredSourceHeight,omitempty"`
	MaxHeight                 int    `json:"maxHeight"`                   // 2160, 1080, 720...
	ExplicitMaxHeight         bool   `json:"explicitMaxHeight,omitempty"` // true when MaxHeight came from a request header/query limitation rather than a product default
	MaxHeightSource           string `json:"-"`                           // declaration, preset or override that established MaxHeight
	DeviceMaxHeight           int    `json:"-"`                           // device ceiling before owner quality rules lower MaxHeight
	DeviceMaxHeightCaptured   bool   `json:"-"`
	QualityRuleMaxHeight      int    `json:"-"` // current owner resolution limit, independent of device defaults
	QualityRuleMaxBitrateKbps int    `json:"-"`
	UploadBudgetCapKbps       int    `json:"-"`
	// HDRFormats preserves explicit display range declarations for Vela.
	HDRFormats     []string `json:"hdrFormats,omitempty"`
	HDR10          bool     `json:"hdr10"`
	ExplicitNoHDR  bool     `json:"explicitNoHdr,omitempty"` // true when HDR was explicitly denied by profile-extra limitations
	DolbyVision    bool     `json:"dolbyVision"`
	VideoCodecs    []string `json:"videoCodecs"`             // h264, hevc, av1, vp9
	AudioCodecs    []string `json:"audioCodecs"`             // aac, ac3, eac3, truehd, dts, opus, flac
	Containers     []string `json:"containers"`              // mp4, mkv, mpegts
	HLSContainers  []string `json:"hlsContainers,omitempty"` // explicit segmented output targets; distinct from direct-play containers
	MaxBitrateKbps int      `json:"maxBitrateKbps"`          // 0 = unlimited
	// ExplicitMaxBitrate distinguishes a per-play limit from a standing device profile.
	ExplicitMaxBitrate bool `json:"explicitMaxBitrate,omitempty"`
	// SameHeightBitrateKbps is a guess of what a player takes in comfortably.
	// It only chooses between copies of one height: it never rejects a copy
	// and never costs resolution. 0 = none.
	SameHeightBitrateKbps int `json:"sameHeightBitrateKbps,omitempty"`
	// NoVideoTranscode is the owner's per-viewer switch: this viewer's video is
	// played or remuxed as it is, never re-encoded. Audio may still convert.
	NoVideoTranscode     bool                `json:"noVideoTranscode,omitempty"`
	DefaultRemoteBitrate bool                `json:"defaultRemoteBitrate,omitempty"` // true when MaxBitrateKbps came from the server's default remote cap rather than a client limitation
	SubtitleCodecs       []string            `json:"subtitleCodecs"`                 // native image/text subtitle rendering
	DVProfiles           []int               `json:"dvProfiles,omitempty"`           // explicit Dolby Vision profiles; empty uses defaults unless DVProfilesExplicit
	VideoProfiles        map[string][]string `json:"videoProfiles,omitempty"`
	VideoLevels          map[string]int      `json:"videoLevels,omitempty"` // codec level in ffprobe units (H.264 51 = 5.1)
	Remote               bool                `json:"remote"`                // not on the server's LAN

	// AudioLimits are request-declared limits on source audio and encoded output.
	AudioLimits []AudioLimit `json:"audioLimits,omitempty"`
	// TranscodeAACMaxChannels applies only when encoding AAC. A client can
	// use a different channel layout for copied tracks or other codecs.
	TranscodeAACMaxChannels int `json:"transcodeAacMaxChannels,omitempty"`

	// TranscodeVideoCodecs and TranscodeAudioCodecs describe ordered output
	// preferences for the current streaming protocol. Source selection and
	// direct play continue to use VideoCodecs and AudioCodecs.
	TranscodeVideoCodecs []string `json:"transcodeVideoCodecs,omitempty"`
	TranscodeAudioCodecs []string `json:"transcodeAudioCodecs,omitempty"`

	// Download marks a request for an offline download (Plex Downloads /
	// Sync) rather than live playback: the resolver prefers compact,
	// mobile-native releases and the whole file is remuxed (additive).
	Download bool `json:"download,omitempty"`
	// OriginalDownload delivers native bytes using the selected source profile.
	OriginalDownload bool `json:"originalDownload,omitempty"`

	// DownloadSourceMaxHeight permits a higher source on a download retry;
	// MaxHeight remains the output constraint at the download remuxer.
	DownloadSourceMaxHeight int `json:"downloadSourceMaxHeight,omitempty"`

	// DolbyVisionBaseOnly delivers a Dolby Vision 7.6/8.1 source as its
	// compatible HDR10 base layer: an owner override turned Dolby Vision off
	// for the client, or a Dolby Vision start stalled on this client
	// (additive).
	DolbyVisionBaseOnly bool `json:"dolbyVisionBaseOnly,omitempty"`

	// ConvertSurroundAudio is set by an owner device rule that converts
	// Dolby/DTS/TrueHD audio to AAC. SupportsAudio refuses those codecs even
	// when a later layer (a client direct-play profile) lists them again
	// (additive).
	ConvertSurroundAudio bool `json:"convertSurroundAudio,omitempty"`

	// VideoMaxHeights bounds one decoder, such as a legacy Plex
	// videoDecoders=h264{resolution:1080} declaration. MaxHeight stays the
	// ceiling of the tallest codec the client decodes (additive).
	VideoMaxHeights map[string]int `json:"videoMaxHeights,omitempty"`
	// VideoMaxBitrates bounds one decoder or transcode target codec when
	// a profile declares per-codec video.bitrate limits (additive).
	VideoMaxBitrates map[string]int `json:"videoMaxBitrates,omitempty"`

	// SegmentedSurroundOff keeps Dolby/DTS/TrueHD audio out of
	// segmented output because a start stalled on it for this client.
	// Direct play of the original file is unaffected (additive).
	SegmentedSurroundOff bool `json:"segmentedSurroundOff,omitempty"`

	// SegmentedDTSOff flags a streaming profile that advertises DTS as an
	// output target without declaring that it can play DTS audio.
	SegmentedDTSOff bool `json:"segmentedDTSOff,omitempty"`

	// MatroskaHLSLimitEAC3To51 marks a Plex player that stalls on copied
	// E-AC-3 above 5.1 in Matroska HLS.
	MatroskaHLSLimitEAC3To51 bool `json:"matroskaHlsLimitEac3To51,omitempty"`

	// AlwaysEncodeVideo forces every transcoded or remuxed video stream for
	// this client onto the encoded path (keyframes on segment boundaries)
	// instead of stream-copying video. Direct play of the original file is
	// unaffected (additive).
	AlwaysEncodeVideo bool `json:"alwaysEncodeVideo,omitempty"`

	// StartupAVC marks a playback retry constrained to SDR H.264.
	StartupAVC bool `json:"startupAVC,omitempty"`
}

// SourceCompatibilityCaps keeps device capabilities and removes delivery caps.
func (c ClientCaps) SourceCompatibilityCaps() ClientCaps {
	c.MaxBitrateKbps = 0
	c.QualityRuleMaxBitrateKbps = 0
	c.UploadBudgetCapKbps = 0
	if c.DeviceMaxHeightCaptured {
		c.MaxHeight = c.DeviceMaxHeight
	}
	return c
}

// AudioLimit applies to one audio codec, or all codecs when Codec is "*".
type AudioLimit struct {
	Codec, Name, Type string
	Value             int
}

// IsSurroundAudioCodec reports the Dolby and DTS formats (AC-3, E-AC-3,
// TrueHD, DTS) that the surround conversion rule replaces with AAC.
func IsSurroundAudioCodec(c string) bool {
	if IsEAC3(c) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(c)) {
	case "ac3", "dts", "dtshd", "dts-hd", "dts_hd", "dtshd_ma", "dca", "dca-ma", "truehd", "mlp":
		return true
	}
	return false
}

// FilterOutSurroundAudio returns codecs without surround audio formats.
func FilterOutSurroundAudio(codecs []string) []string {
	var kept []string
	for _, c := range codecs {
		if !IsSurroundAudioCodec(c) {
			kept = append(kept, c)
		}
	}
	return kept
}

// Widens reports whether c allows something prev did not: a raised bitrate
// or resolution limit, video conversion allowed again, HDR or Dolby Vision
// turned on, another original-playback choice or another video codec. A
// release picked under prev may then be lower than what c would select.
func (c ClientCaps) Widens(prev ClientCaps) bool {
	if prev.NoVideoTranscode && !c.NoVideoTranscode {
		return true
	}
	if prev.MaxBitrateKbps > 0 && (c.MaxBitrateKbps == 0 || c.MaxBitrateKbps > prev.MaxBitrateKbps) {
		return true
	}
	if prev.SameHeightBitrateKbps > 0 && (c.SameHeightBitrateKbps == 0 || c.SameHeightBitrateKbps > prev.SameHeightBitrateKbps) {
		return true
	}
	if prev.MaxHeight > 0 && (c.MaxHeight == 0 || c.MaxHeight > prev.MaxHeight) {
		return true
	}
	if (c.HDR10 && !prev.HDR10) || (c.DolbyVision && !prev.DolbyVision) {
		return true
	}
	if c.OriginalPlayback.Valid() && !reflect.DeepEqual(c.OriginalPlayback, prev.OriginalPlayback) {
		return true
	}
	if len(prev.VideoCodecs) > 0 {
		if len(c.VideoCodecs) == 0 {
			return true
		}
		for _, codec := range c.VideoCodecs {
			if !prev.SupportsVideo(codec) {
				return true
			}
		}
	}
	return false
}

// DeliveryVideoCodecs returns the containerized output decoder set.
func (c ClientCaps) DeliveryVideoCodecs() []string {
	if len(c.TranscodeVideoCodecs) > 0 {
		return c.TranscodeVideoCodecs
	}
	return c.VideoCodecs
}

func (c ClientCaps) SupportsVideo(codec string) bool {
	if codec == "av1" || codec == "av01" {
		return contains(c.VideoCodecs, "av1") || contains(c.VideoCodecs, "av01")
	}
	// Release names say "mpeg2" and "xvid"; players and probes say "mpeg2video"
	// and "mpeg4". XviD is one MPEG-4 Part 2 encoder, so only that way round.
	switch codec {
	case "mpeg2", "mpeg2video":
		return contains(c.VideoCodecs, "mpeg2") || contains(c.VideoCodecs, "mpeg2video")
	case "xvid":
		return contains(c.VideoCodecs, "xvid") || contains(c.VideoCodecs, "mpeg4")
	}
	return contains(c.VideoCodecs, codec)
}

// EffectiveAlwaysEncodeVideo reports whether the app compatibility override
// forcing video encoding applies to this request. "No video transcoding" takes
// precedence over "Always convert video".
func (c ClientCaps) EffectiveAlwaysEncodeVideo() bool {
	return c.AlwaysEncodeVideo && !c.NoVideoTranscode
}
func (c ClientCaps) SupportsAudio(codec string) bool {
	if c.ConvertSurroundAudio && IsSurroundAudioCodec(codec) {
		return false
	}
	want := canonicalAudioCodec(codec)
	for _, v := range c.AudioCodecs {
		got := canonicalAudioCodec(v)
		if v == codec || got == want || (want == "dts" && got == "dtshd") {
			return true
		}
	}
	return false
}
func (c ClientCaps) SupportsContainer(ct string) bool {
	want := canonicalContainer(ct)
	for _, v := range c.Containers {
		if v == ct || canonicalContainer(v) == want {
			return true
		}
	}
	return false
}

func canonicalContainer(ct string) string {
	s := strings.ToLower(strings.TrimSpace(ct))
	switch s {
	case "m4a", "m4b", "m4v", "fmp4":
		return "mp4"
	case "adts":
		return "aac"
	case "oga", "opus":
		return "ogg"
	case "weba":
		return "webm"
	case "matroska", "mka":
		return "mkv"
	case "ts", "mpegts":
		return "mpegts"
	}
	return s
}

func IsEAC3(codec string) bool {
	return canonicalAudioCodec(codec) == "eac3"
}

func canonicalAudioCodec(codec string) string {
	s := strings.ToLower(strings.TrimSpace(codec))
	if strings.HasPrefix(s, "pcm_") {
		return "pcm"
	}
	switch s {
	case "mp4a":
		return "aac"
	case "eac3", "ec3", "ec-3", "e-ac3", "e-ac-3", "eac3-joc", "eac3_joc":
		return "eac3"
	case "ac-3":
		return "ac3"
	case "dca":
		return "dts"
	case "dts-hd", "dts_hd", "dtshd_ma", "dca-ma":
		return "dtshd"
	case "mlp":
		return "truehd"
	}
	return s
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// ManualFolder is an owner-granted plugin root available for file attachment.
type ManualFolder struct {
	Plugin string `json:"plugin"`
	Name   string `json:"name"`
	Root   string `json:"root"`
}

type ManualFile struct {
	Name      string             `json:"name"`
	Path      string             `json:"path"`
	Directory bool               `json:"directory"`
	Source    *ManualTitleSource `json:"source,omitempty"`
}

type ManualFilePage struct {
	Items []ManualFile `json:"items"`
	Next  string       `json:"next,omitempty"`
}

// ViewerStreamLimitError carries the counts at the time playback was refused.
type ViewerStreamLimitError struct {
	Viewer       string
	InUse, Limit int
	Cluster      bool
}

func (e *ViewerStreamLimitError) Error() string {
	message := fmt.Sprintf("%s: %s is using %d of %d streams", ErrStreamLimit, e.Viewer, e.InUse, e.Limit)
	if e.Cluster {
		message += " across the cluster"
	}
	return message
}

func (e *ViewerStreamLimitError) Unwrap() error { return ErrStreamLimit }

// RecordingHoldsError is a refusal whose reason is a recording that runs. It isn't ended
// for somebody who presses.
type RecordingHoldsError struct {
	Holds RecordingPlace
	Cause error
}

// RecordingPlace is what a recording has that somebody else would need.
type RecordingPlace string

const (
	RecordingLine    RecordingPlace = "line"    // a connection of the TV source
	RecordingEncoder RecordingPlace = "encoder" // a place for converting video
	RecordingStream  RecordingPlace = "stream"  // one of its viewer's streams
)

func (e *RecordingHoldsError) Error() string {
	return "a running recording has the " + string(e.Holds) + ": " + e.Cause.Error()
}
func (e *RecordingHoldsError) Unwrap() error { return e.Cause }

// ServerStreamLimitError identifies a refusal by the server's concurrent
// stream cap. It also matches ErrStreamLimit for generic admission handling.
type ServerStreamLimitError struct {
	Limit                      int
	UsenetConnectionsPerStream int
}

func (e *ServerStreamLimitError) Error() string {
	if e.UsenetConnectionsPerStream > 0 {
		return e.UsenetMessage()
	}
	return fmt.Sprintf("%s: server is at its limit of %d streams", ErrStreamLimit, e.Limit)
}

func (e *ServerStreamLimitError) Unwrap() error { return ErrStreamLimit }

// UsenetMessage describes the automatic cap without changing the per-user error.
func (e *ServerStreamLimitError) UsenetMessage() string {
	if e.Limit == 1 {
		return fmt.Sprintf("The Usenet stream is in use. Ether allows one stream per %d Usenet connections. Stop another stream, or set a server-wide limit in Playback settings.", e.UsenetConnectionsPerStream)
	}
	return fmt.Sprintf("All %d Usenet streams are in use. Ether allows one stream per %d Usenet connections. Stop another stream, or set a server-wide limit in Playback settings.", e.Limit, e.UsenetConnectionsPerStream)
}
