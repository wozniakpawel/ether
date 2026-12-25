package frontend

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/partids"
)

// Core host ports and values stay owned by core. Protocol adapters reach
// them through these aliases instead of importing the domain package.

// Host service ports.
type Auth = core.Auth
type ExactVariantPlayback = core.ExactVariantPlayback
type CachedVariantPlayback = core.CachedVariantPlayback
type ClientOpeningBudgetPlayback = core.ClientOpeningBudgetPlayback
type Catalog = core.Catalog

// SeasonChildrenDisplaySource optionally provides display rows for an explicit
// season, including episodes that are not playable yet.
type SeasonChildrenDisplaySource interface {
	SeasonChildrenForDisplay(context.Context, RatingKey) ([]Title, error)
}

type Collections = core.Collections
type OwnedCollectionLister = core.OwnedCollectionLister
type DownloadRemuxer = core.DownloadRemuxer
type HomeLayoutSource = core.HomeLayoutSource
type HomeCollectionSource = core.HomeCollectionSource

// HomeCollectionEditSource reports whether an edit can reorder a Home row.
type HomeCollectionEditSource interface {
	HasEtherHubCollectionEdit(context.Context, *User, HubContext, Hub) bool
}

type HubItemSource = core.HubItemSource
type ImpressionSink = core.ImpressionSink

// HomeImpressionSink records delivered home rows through a dedicated recorder.
type HomeImpressionSink interface {
	RecordHomeImpressions(*Viewer, HubContext, []Hub)
}
type NeutralHomeLayoutSource = core.NeutralHomeLayoutSource

// PlaybackFailureReporter records a terminal refusal before there is a session.
type PlaybackFailureReporter interface {
	ReportPlaybackFailure(context.Context, *User, RatingKey, *Title, ClientCaps, error)
}

type PlaybackAttemptRecorder = core.PlaybackAttemptRecorder
type DirectAudioRecorder = core.DirectAudioRecorder
type Playback = core.Playback
type PlaybackPrepareWithin = core.PlaybackPrepareWithin
type SurfaceScopedPlayback = core.SurfaceScopedPlayback
type Playlists = core.Playlists

type Recommender = core.Recommender
type State = core.State
type Transcoder = core.Transcoder
type TrickplayProvider = core.TrickplayProvider
type VariantResolver = core.VariantResolver

// Viewer access policy ports.
type BitrateAccessPolicy = core.BitrateAccessPolicy

// DownloadLimitPolicy is the optional per-viewer download limit capability.
type DownloadAllowance = core.DownloadAllowance
type DownloadLimitDecision = core.DownloadLimitDecision
type DownloadLimitPolicy = core.DownloadLimitPolicy
type DownloadAccessPolicy = core.DownloadAccessPolicy

// Playback, session and request values.
type AudioLimit = core.AudioLimit
type ClientCapabilityOverride = core.ClientCapabilityOverride
type DASHSession = core.DASHSession
type EncoderStatus = core.EncoderStatus
type HLSLadderSession = core.HLSLadderSession
type HLSPlaylistToucher = core.HLSPlaylistToucher
type HLSRequest = core.HLSRequest
type HLSSession = core.HLSSession

// HLSStartResumer is an HLS output that can reuse a published seek opening.
// ResumeHLSStart wakes a paused encoder when needed and reports whether the
// opening can be reused.
type HLSStartResumer interface {
	ResumeHLSStart() bool
}

// HLSMediaGenerationSource identifies the presentation already sent to a client.
type HLSMediaGenerationSource interface {
	HLSMediaGeneration() string
}

// TranscodeActivityToucher renews a transcode session's idle deadline.
type TranscodeActivityToucher interface {
	Touch()
}

type HTTPSession = core.HTTPSession
type ImageURLFunc = core.ImageURLFunc
type NeutralHomeRow = core.NeutralHomeRow
type PersonCredit = core.PersonCredit
type SearchCandidates = core.SearchCandidates
type UncachedError = core.UncachedError

// Owner row styles (Recommendations page rows).
const (
	RowStyleStandard = core.RowStyleStandard
	RowStyleHero     = core.RowStyleHero
	RowStyleWide     = core.RowStyleWide
)

// Playback protocols and media kinds.
const (
	ProtocolDASH    = core.ProtocolDASH
	ProtocolHLS     = core.ProtocolHLS
	ProtocolTorrent = core.ProtocolTorrent
)

const (
	MediaAny   = core.MediaAny
	MediaMovie = core.MediaMovie
	MediaTV    = core.MediaTV
)

// Prewarm reasons.
const (
	PrewarmBrowse  = core.PrewarmBrowse
	PrewarmTrailer = core.PrewarmTrailer
)

// Release-source states.
const (
	UsenetFailed = core.UsenetFailed
	UsenetNone   = core.UsenetNone
)

// Domain errors, shared by identity for errors.Is checks.
var (
	ErrArchiveUnstreamable    = core.ErrArchiveUnstreamable
	ErrArticleCorrupt         = core.ErrArticleCorrupt
	ErrArticleMissing         = core.ErrArticleMissing
	ErrBudgetExhausted        = core.ErrBudgetExhausted
	ErrDebridAuth             = core.ErrDebridAuth
	ErrDownloadLimit          = core.ErrDownloadLimit
	ErrDownloadPaused         = core.ErrDownloadPaused
	ErrDownloadQueued         = core.ErrDownloadQueued
	ErrDownloadRefused        = core.ErrDownloadRefused
	ErrNoSources              = core.ErrNoSources
	ErrNoTorrentSources       = core.ErrNoTorrentSources
	ErrNotCached              = core.ErrNotCached
	ErrPolicyUnconfirmed      = core.ErrPolicyUnconfirmed
	ErrPrepareSlow            = core.ErrPrepareSlow
	ErrPlaybackSourceTimeout  = core.ErrPlaybackSourceTimeout
	ErrPreparing              = core.ErrPreparing
	ErrImageGrantSigning      = errors.New("could not sign artwork")
	ErrVersionUnavailable     = core.ErrVersionUnavailable
	ErrJobsBusy               = core.ErrJobsBusy
	ErrReleaseIdentity        = core.ErrReleaseIdentity
	ErrKindCandidatesRejected = core.ErrKindCandidatesRejected
	ErrReleaseRejected        = core.ErrReleaseRejected
	ErrSourceUnavailable      = core.ErrSourceUnavailable
	ErrSourceChanged          = core.ErrSourceChanged
	ErrSeekUnavailable        = core.ErrSeekUnavailable
	ErrLibraryPageUnavailable = core.ErrLibraryPageUnavailable
	ErrUnreleased             = core.ErrUnreleased
)

// DownloadQueuedError wraps ErrDownloadQueued with optional provider queue context.
type DownloadQueuedError = core.DownloadQueuedError

// PreparingError carries a suggested retry delay for ErrPreparing.
type PreparingError = core.PreparingError

// JobsBusyError carries the refusal message and retry delay for ErrJobsBusy.
type JobsBusyError = core.JobsBusyError

// JobsBusyRetrySeconds returns the HTTP Retry-After value in whole seconds
// for an ErrJobsBusy error.
func JobsBusyRetrySeconds(err error, fallback int) int {
	return core.JobsBusyRetrySeconds(err, fallback)
}

// JobsBusyMessage returns the viewer-facing message for an ErrJobsBusy error.
func JobsBusyMessage(err error) string {
	return core.JobsBusyMessage(err)
}

// JobsBusyErrorBody returns the JSON media error envelope for jobs_busy.
func JobsBusyErrorBody(err error) []byte {
	return core.JobsBusyErrorBody(err)
}

// FilterOutSurroundAudio returns codecs without surround audio formats.
func FilterOutSurroundAudio(codecs []string) []string {
	return core.FilterOutSurroundAudio(codecs)
}

func IsEAC3(codec string) bool {
	return core.IsEAC3(codec)
}

// NewHubContext derives the request context for a hubs call.
func NewHubContext(now time.Time, product, platform, device string) HubContext {
	return core.NewHubContext(now, product, platform, device)
}

// SectionView restricts a Home hub to one library section's media type.
func SectionView(h Hub, t MediaType) (Hub, bool) { return core.SectionView(h, t) }

// WithLibraryVisibilityScope carries a section filter through visibility checks.
func WithLibraryVisibilityScope(ctx context.Context, f Filter) context.Context {
	return core.WithLibraryVisibilityScope(ctx, f)
}

func WithSearchLibraryFilter(ctx context.Context, f Filter) context.Context {
	return core.WithSearchLibraryFilter(ctx, f)
}

// LibraryVisibilityScope returns the section filter carried by ctx.
func LibraryVisibilityScope(ctx context.Context) (Filter, bool) {
	return core.LibraryVisibilityScope(ctx)
}

// IsArrCatalogueSource reports whether id names a synced Arr library source.
func IsArrCatalogueSource(id string) bool {
	return core.IsArrCatalogueSource(id)
}

// IsLocalCatalogueSource reports whether id names a Local folders library source.
func IsLocalCatalogueSource(id string) bool {
	return core.IsLocalCatalogueSource(id)
}

// WithBrowseScope identifies a tokenless client's browse scope.
func WithBrowseScope(ctx context.Context, scope string) context.Context {
	return core.WithBrowseScope(ctx, scope)
}

// WithPlexSaferRating marks a request for the safer age-rating mapping.
func WithPlexSaferRating(ctx context.Context) context.Context {
	return core.WithPlexSaferRating(ctx)
}

// WithSearchCandidates attaches the request-scoped search candidate set.
func WithSearchCandidates(ctx context.Context, c *SearchCandidates) context.Context {
	return core.WithSearchCandidates(ctx, c)
}

// SearchCandidatesFrom returns the request-scoped search candidate set, nil
// when the search has none.
func SearchCandidatesFrom(ctx context.Context) *SearchCandidates {
	return core.SearchCandidatesFrom(ctx)
}

// WithSearchListFacts marks a search rendered as list items.
func WithSearchListFacts(ctx context.Context) context.Context {
	return core.WithSearchListFacts(ctx)
}

// WithSearchClient attaches the client identifier for search-as-you-type single-flight.
func WithSearchClient(ctx context.Context, clientID string) context.Context {
	return core.WithSearchClient(ctx, clientID)
}

// WithSearchPending makes the search in ctx answer without waiting on
// remote lookups; the returned collector reports whether one was still
// running (core.WithSearchPending).
func WithSearchPending(ctx context.Context) (context.Context, *core.SearchPending) {
	return core.WithSearchPending(ctx)
}

// SearchPendingFrom returns the collector owned by the outer search, if any.
func SearchPendingFrom(ctx context.Context) *core.SearchPending {
	return core.SearchPendingFrom(ctx)
}

// SearchTurnTable tracks pending searches for a frontend instance.
type SearchTurnTable = core.SearchTurnTable

func WithSearchTiming(ctx context.Context) context.Context       { return core.WithSearchTiming(ctx) }
func MeasureSearch(ctx context.Context, stage string) func()     { return core.MeasureSearch(ctx, stage) }
func SearchTimings(ctx context.Context) map[string]time.Duration { return core.SearchTimings(ctx) }

// SearchWasSuperseded reports a search cancelled by a newer one from the
// same client (core.SearchWasSuperseded); it answers empty, not an error.
func SearchWasSuperseded(ctx context.Context) bool {
	return core.SearchWasSuperseded(ctx)
}

// WithSearchSummaryFacts requests search rows for compact hits such as hints.
func WithSearchSummaryFacts(ctx context.Context) context.Context {
	return core.WithSearchSummaryFacts(ctx)
}

// WithExplicitSearch marks a request as a viewer or owner typing a search,
// so browsing-only catalogue rules do not filter out explicit search hits.
func WithExplicitSearch(ctx context.Context) context.Context {
	return core.WithExplicitSearch(ctx)
}

// WithDirectLookup marks a request that opens one known title by key, so
// browsing-only catalogue rules do not hide it (see core.WithDirectLookup).
func WithDirectLookup(ctx context.Context) context.Context {
	return core.WithDirectLookup(ctx)
}

// WithoutDirectLookup removes the direct-lookup mark (see core.WithoutDirectLookup).
func WithoutDirectLookup(ctx context.Context) context.Context {
	return core.WithoutDirectLookup(ctx)
}

// ErrBedtime carries the next playback admission time.
type ErrBedtime = core.ErrBedtime

// WithMenuChoices marks a release-choice read for a positional version
// list (core.WithMenuChoices).
func WithMenuChoices(ctx context.Context) context.Context {
	return core.WithMenuChoices(ctx)
}

// WithLocalResponse requests an answer from local snapshots and caches,
// without searches or source opens.
func WithLocalResponse(ctx context.Context) context.Context {
	return core.WithLocalResponse(ctx)
}

// LocalResponse reports whether ctx requests a local-only answer.
func LocalResponse(ctx context.Context) bool {
	return core.LocalResponse(ctx)
}

func WithDetailEnrichment(ctx context.Context) (context.Context, context.CancelFunc) {
	return core.WithDetailEnrichment(ctx)
}

// ConfirmMediaRedirect asks the bound source to confirm an advancing
// report from a player that reads a redirected source directly.
func ConfirmMediaRedirect(playback Playback, id string, position time.Duration, state string) bool {
	return core.ConfirmMediaRedirect(playback, id, position, state)
}

// WithoutLocalResponse clears LocalResponse on ctx while preserving deadlines,
// cancellation and other request values.
func WithoutLocalResponse(ctx context.Context) context.Context {
	return core.WithoutLocalResponse(ctx)
}

// IsStoredVersionPartID checks Plex's catalogue slot and stored release ranges.
func IsStoredVersionPartID(id int64) bool {
	return core.IsConfiguredVersionPartID(id) || partids.IsReleasePart(id)
}

// ReleaseChoicePrefix identifies a selector bound to a specific release.
const ReleaseChoicePrefix = partids.ReleaseChoicePrefix

// VaultPack returns the release binding for an episode's choice of a Vault pack.
func VaultPack(release Release) string {
	return partids.VaultPack(release)
}

// IsVaultPack reports whether id identifies a Vault pack binding.
func IsVaultPack(id string) bool {
	return partids.IsVaultPack(id)
}

// IsAutoVersionSelector reports whether selector denotes the Auto slot (empty
// or an encoded {"k":"auto"} configured selector).
func IsAutoVersionSelector(selector string) bool {
	return core.IsAutoVersionSelector(selector)
}

// MoreVersionsSelector identifies the on-demand streaming choice.
const MoreVersionsSelector = core.MoreVersionsSelector

// VersionSlotLanguage returns the audio language a per-language
// version slot was offered for, or "" for any other version.
func VersionSlotLanguage(selector string) string {
	return core.VersionSlotLanguage(selector)
}

var WithVersionOffer = core.WithVersionOffer
var RetryVersionCopy = core.RetryVersionCopy
var WithExactReleaseChoice = core.WithExactReleaseChoice
var WithVersionVariantOffer = core.WithVersionVariantOffer
var ExactVersionRelease = core.ExactVersionRelease

// IsExplicitVersionSlotSelector reports whether selector denotes a non-Auto
// configured version slot (as opposed to Auto or a legacy concrete release ID).
func IsExplicitVersionSlotSelector(selector string) bool {
	return core.IsExplicitVersionSlotSelector(selector)
}

// NamesResolutionRow reports whether selector is a configured row for a
// resolution of the profile (core.VersionSlotSelector.NamesResolution).
func NamesResolutionRow(selector string) bool {
	slot, ok := core.ParseVersionSlotSelector(selector)
	return ok && slot.NamesResolution()
}

// IsSameQualityAlternative reports whether selector denotes a configured
// fallback copy without a named resolution tier.
func IsSameQualityAlternative(selector string) bool {
	slot, ok := core.ParseVersionSlotSelector(selector)
	return ok && slot.Kind == "alternative"
}

const (
	IndexerPurposePlayback = core.IndexerPurposePlayback
	IndexerPurposeDetail   = core.IndexerPurposeDetail
)

// WithIndexerPurpose tags ctx with the indexer usage purpose (for example
// IndexerPurposePlayback so explicit Play is never gated by discovery shares).
func WithIndexerPurpose(ctx context.Context, purpose string) context.Context {
	return core.WithIndexerPurpose(ctx, purpose)
}

// WithPlaybackProbe marks a metadata-only playback request for attempt accounting.
func WithPlaybackProbe(ctx context.Context) context.Context { return core.WithPlaybackProbe(ctx) }

func IsPlaybackProbe(ctx context.Context) bool { return core.IsPlaybackProbe(ctx) }

// WithPlaybackRequestTrace attaches a credential-free request description.
func WithPlaybackRequestTrace(ctx context.Context, trace string) context.Context {
	return core.WithPlaybackRequestTrace(ctx, trace)
}

func PlaybackRequestTrace(ctx context.Context) string { return core.PlaybackRequestTrace(ctx) }

// WithPlaybackDelivery marks a media fetch for attempt accounting.
func WithPlaybackDelivery(ctx context.Context) context.Context { return core.WithPlaybackDelivery(ctx) }

// WithPlaybackNegotiation marks source negotiation ahead of delivery.
func WithPlaybackNegotiation(ctx context.Context, head bool) context.Context {
	return core.WithPlexDecision(ctx, head)
}

// PlaybackNegotiationLogs binds decision request diagnostics to its admitted
// playback source so the host can publish them when media is delivered.
type PlaybackNegotiationLogs = core.PlexDecisionLogs

func WithPlaybackNegotiationLogs(ctx context.Context, logs *PlaybackNegotiationLogs) context.Context {
	return core.WithPlexDecisionLogs(ctx, logs)
}

type PlaybackNegotiationLogRecorder interface {
	RetainDecisionLogs(*PlaySession, *PlaybackNegotiationLogs)
}

// IsPlaybackNegotiationProbe reports whether the request checks a playback decision with HEAD.
func IsPlaybackNegotiationProbe(ctx context.Context) bool {
	return core.PlexDecisionHEAD(ctx)
}

// WithExplicitPlay marks ctx as a viewer pressing Play (core.ExplicitPlay).
func WithExplicitPlay(ctx context.Context) context.Context {
	return core.WithExplicitPlay(ctx)
}

// ClientQualityCap is the quality ceiling a client declared (core.ClientQualityCap).
type ClientQualityCap = core.ClientQualityCap

// WithClientQualityCap records the client's declared quality ceiling on ctx.
func WithClientQualityCap(ctx context.Context, c ClientQualityCap) context.Context {
	return core.WithClientQualityCap(ctx, c)
}

// ExplicitPlay reports whether ctx is a viewer's explicit Play.
func ExplicitPlay(ctx context.Context) bool {
	return core.ExplicitPlay(ctx)
}

// WithClientRead marks a client read that should serve stored metadata during refresh.
func WithClientRead(ctx context.Context) context.Context {
	return core.WithClientRead(ctx)
}

// WithColdDetail identifies the single title page allowed a minimum cold fill.
func WithColdDetail(ctx context.Context, key RatingKey) context.Context {
	return core.WithColdDetail(ctx, key)
}

// WithColdPublicationWait caps the time a direct open can wait for publication.
func WithColdPublicationWait(ctx context.Context, wait time.Duration) context.Context {
	return core.WithColdPublicationWait(ctx, wait)
}

// WithPublicationWaitScope lets a request yield admission while publication runs.
func WithPublicationWaitScope(ctx context.Context, scope func(func() error) error) context.Context {
	return core.WithPublicationWaitScope(ctx, scope)
}

// DuringPublicationWait runs wait through the request's publication wait scope.
func DuringPublicationWait(ctx context.Context, wait func() error) error {
	return core.DuringPublicationWait(ctx, wait)
}

// ColdDetail reports whether key is the exact page allowed a cold fill.
func ColdDetail(ctx context.Context, key RatingKey) bool {
	return core.ColdDetail(ctx, key)
}

// WithNoContainerExpand suppresses plugin container-on-open expansion for
// list, artwork, Home, and background reads.
func WithNoContainerExpand(ctx context.Context) context.Context {
	return core.WithNoContainerExpand(ctx)
}

// NoContainerExpand reports whether plugin container-on-open expansion is
// suppressed on ctx.
func NoContainerExpand(ctx context.Context) bool {
	return core.NoContainerExpand(ctx)
}

// DetailPending is the exact-page enrichment snapshot.
type DetailPending = core.DetailPending

func WithDetailPending(ctx context.Context, key RatingKey) (context.Context, *DetailPending) {
	return core.WithDetailPending(ctx, key)
}

// ReportDetailPending marks fields that are still loading for this page.
func ReportDetailPending(ctx context.Context, key RatingKey, fields ...string) {
	core.ReportDetailPending(ctx, key, fields...)
}

var IsWatchlistHub = core.IsWatchlistHub
var WatchlistHubAvailable = core.WatchlistHubAvailable
var WatchlistHubComing = core.WatchlistHubComing

// HLSMasterRungs selects the HLS variants a player can switch between.
var HLSMasterRungs = core.HLSMasterRungs

func WithCompleteEpisodeList(ctx context.Context, show RatingKey) context.Context {
	return core.WithCompleteEpisodeList(ctx, show)
}

func CompleteEpisodeList(ctx context.Context, show RatingKey) bool {
	return core.CompleteEpisodeList(ctx, show)
}

func WithPendingEpisodeList(ctx context.Context, show RatingKey) (context.Context, func() bool) {
	return core.WithPendingEpisodeList(ctx, show)
}

// IsFireTV reports whether a product or device identifies Amazon Fire TV.
func IsFireTV(product, device string) bool { return core.IsFireTV(product, device) }

type DownloadBooking = core.DownloadBooking

type DownloadSizeMode = core.DownloadSizeMode

const (
	DownloadSourceSize = core.DownloadSourceSize
	DownloadOutputSize = core.DownloadOutputSize
)

func EstimateDownloadBytes(info MediaInfo, mode DownloadSizeMode, outputKbps int) int64 {
	return core.EstimateDownloadBytes(info, mode, outputKbps)
}

// WithHomeWorkPending observes deferred work that can change a home page.
func WithHomeWorkPending(ctx context.Context, pending func()) context.Context {
	return core.WithHomeWorkPending(ctx, pending)
}

// WithRowsJudgedAgain marks a read of rows whose caller judges them again
// (core.WithRowsJudgedAgain).
func WithRowsJudgedAgain(ctx context.Context) context.Context { return core.WithRowsJudgedAgain(ctx) }

// WithKeptHome marks a Home read for an app that keeps the list of rows it is
// given (core.WithKeptHome).
func WithKeptHome(ctx context.Context) context.Context { return core.WithKeptHome(ctx) }

// HomeWorkEpoch identifies the deferred work finished so far (see
// core.HomeWorkEpoch). A page built while an input was pending stays valid
// while it is current.
func HomeWorkEpoch() uint64 { return core.HomeWorkEpoch() }

// HomeWorkEpochFor is the epoch a page built from ctx is built under
// (core.HomeWorkEpochFor). Capture it before building a page that may be
// kept while pending.
func HomeWorkEpochFor(ctx context.Context) uint64 { return core.HomeWorkEpochFor(ctx) }

// HomeWorkSettled records that deferred work a home page may have reported
// as pending has finished (core.HomeWorkSettled).
func HomeWorkSettled() { core.HomeWorkSettled() }

// ReportHomeWorkPending marks the home page being built as incomplete. A
// cache keeps such a page only while HomeWorkEpoch is the one it was built
// under, and rebuilds it once pending work finishes.
func ReportHomeWorkPending(ctx context.Context) {
	core.ReportHomeWorkPending(ctx)
}

// WithBoundedItemTotals caps the catalogue count of a client item listing.
func WithBoundedItemTotals(ctx context.Context) context.Context {
	return core.WithBoundedItemTotals(ctx)
}

// WithFirstPageItemTotal keeps the total of a listing's first page stable.
func WithFirstPageItemTotal(ctx context.Context) context.Context {
	return core.WithFirstPageItemTotal(ctx)
}

// WithClientCatalogueCount bounds the count fallback for a client that asks
// for a cheap total the maintained tallies cannot answer.
func WithClientCatalogueCount(ctx context.Context) context.Context {
	return core.WithClientCatalogueCount(ctx)
}

// ClientCatalogueCount reports whether ctx carries WithClientCatalogueCount.
func ClientCatalogueCount(ctx context.Context) bool { return core.ClientCatalogueCount(ctx) }

// DescriptiveSearchBudget bounds a descriptive search job, agent fallback included.
const DescriptiveSearchBudget = core.DescriptiveSearchBudget

// WithPlaybackRequestTime records when the frontend received the play request.
func WithPlaybackRequestTime(ctx context.Context, at time.Time) context.Context {
	return core.WithPlaybackRequestTime(ctx, at)
}

// WithExactListingTotal requires the listing's viewer-scoped count.
func WithExactListingTotal(ctx context.Context) context.Context {
	return core.WithExactListingTotal(ctx)
}
