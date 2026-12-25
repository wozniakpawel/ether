package core

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/homeepoch"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

// ErrDetailPending means a cold catalogue page has no usable snapshot yet.
var ErrDetailPending = errors.New("catalogue detail pending")

type localResponseKey struct{}
type clientReadKey struct{}
type detailEnrichmentKey struct{}

// WithClientRead marks a client request that can serve stored metadata while
// stale details refresh, even when the request has a cold publication budget.
func WithClientRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, clientReadKey{}, true)
}

func ClientRead(ctx context.Context) bool {
	read, _ := ctx.Value(clientReadKey{}).(bool)
	return read
}

// WithLocalResponse requests an immediate answer from local snapshots and
// caches. Optional enrichment may refresh behind the response.
func WithLocalResponse(ctx context.Context) context.Context {
	return context.WithValue(ctx, localResponseKey{}, true)
}

// WithoutLocalResponse clears LocalResponse on ctx while preserving deadlines,
// cancellation and other request values.
func WithoutLocalResponse(ctx context.Context) context.Context {
	return context.WithValue(ctx, localResponseKey{}, false)
}

// LocalResponse reports whether this read must avoid enrichment waits.
func LocalResponse(ctx context.Context) bool {
	v, _ := ctx.Value(localResponseKey{}).(bool)
	return v
}

// WithDetailEnrichment marks a read of optional detail blocks (shelves,
// clips, reasons). It reads published local state only: provider work is
// started behind the response (LocalResponse), and no block is cold. It
// carries no deadline: a local read that is slow is made cheap, not cut.
// A detail's cold provider allowance belongs to the title itself.
func WithDetailEnrichment(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx = context.WithValue(WithColdDetail(WithLocalResponse(ctx), 0), detailEnrichmentKey{}, true)
	return context.WithCancel(ctx)
}

// DetailEnrichment reports a best-effort read of optional detail blocks.
func DetailEnrichment(ctx context.Context) bool {
	optional, _ := ctx.Value(detailEnrichmentKey{}).(bool)
	return optional
}

type detailRowSnapshotKey struct{}

// WithDetailRowSnapshot reads published shelves on the request's deadline.
// The caller can omit its embedded rows if a source only had a partial snapshot.
func WithDetailRowSnapshot(ctx context.Context) (context.Context, func() bool) {
	incomplete := new(atomic.Bool)
	ctx = context.WithValue(WithColdDetail(WithLocalResponse(ctx), 0), detailRowSnapshotKey{}, incomplete)
	return ctx, incomplete.Load
}

func DetailRowSnapshot(ctx context.Context) bool {
	return ctx.Value(detailRowSnapshotKey{}) != nil
}

func ReportIncompleteDetailRows(ctx context.Context) {
	if incomplete, ok := ctx.Value(detailRowSnapshotKey{}).(*atomic.Bool); ok {
		incomplete.Store(true)
	}
}

// WithDetailRowRead keeps the caller’s snapshot or enrichment context.
func WithDetailRowRead(ctx context.Context) (context.Context, context.CancelFunc) {
	if DetailRowSnapshot(ctx) || DetailEnrichment(ctx) {
		return context.WithCancel(ctx)
	}
	return WithDetailEnrichment(ctx)
}

// WithColdDetail marks the exact catalogue page that may wait for its first
// publication. The enclosing request controls cancellation and deadlines.
// Nested list rows and recommendations retain their ordinary read policy.
func WithColdDetail(ctx context.Context, key RatingKey) context.Context {
	return context.WithValue(ctx, coldDetailKey{}, key)
}

type coldDetailKey struct{}
type coldPublicationWaitKey struct{}

// WithColdPublicationWait gives a direct open outside interactive admission
// more time to wait for its first stored snapshot.
func WithColdPublicationWait(ctx context.Context, wait time.Duration) context.Context {
	return context.WithValue(ctx, coldPublicationWaitKey{}, wait)
}

func ColdPublicationWait(ctx context.Context) time.Duration {
	if wait, ok := ctx.Value(coldPublicationWaitKey{}).(time.Duration); ok {
		return wait
	}
	return 3 * time.Second
}

type publicationWaitScopeKey struct{}
type publicationWaitScope func(func() error) error

// WithPublicationWaitScope lets request admission yield during a synchronous
// cold publication wait and resume before the caller reads the snapshot.
func WithPublicationWaitScope(ctx context.Context, scope func(func() error) error) context.Context {
	parent, _ := ctx.Value(publicationWaitScopeKey{}).(publicationWaitScope)
	if parent != nil {
		inner := scope
		scope = func(wait func() error) error {
			return parent(func() error { return inner(wait) })
		}
	}
	return context.WithValue(ctx, publicationWaitScopeKey{}, publicationWaitScope(scope))
}

func WithoutPublicationWaitScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, publicationWaitScopeKey{}, nil)
}

func DuringPublicationWait(ctx context.Context, wait func() error) error {
	if scope, ok := ctx.Value(publicationWaitScopeKey{}).(publicationWaitScope); ok {
		return scope(wait)
	}
	return wait()
}

// ColdDetail reports whether key is the exact page allowed a cold fill.
func ColdDetail(ctx context.Context, key RatingKey) bool {
	requested, ok := ctx.Value(coldDetailKey{}).(RatingKey)
	return ok && requested == key
}

type noContainerExpandKey struct{}

// WithNoContainerExpand prevents plugin container-on-open expansion for
// background, list, artwork, ancestor, and internal lookup paths that read a
// plugin item without opening it as a container view.
func WithNoContainerExpand(ctx context.Context) context.Context {
	return context.WithValue(ctx, noContainerExpandKey{}, true)
}

// NoContainerExpand reports whether plugin container-on-open expansion is
// suppressed for this call.
func NoContainerExpand(ctx context.Context) bool {
	v, _ := ctx.Value(noContainerExpandKey{}).(bool)
	return v
}

// DetailPending records work admitted while reading one exact title. It is a
// response snapshot: completion after a read cannot make its missing data whole.
type DetailPending struct {
	key    RatingKey
	mu     sync.Mutex
	fields []string
}
type detailPendingKey struct{}

// WithDetailPending observes admitted work without scheduling any enrichment.
func WithDetailPending(ctx context.Context, key RatingKey) (context.Context, *DetailPending) {
	p := &DetailPending{key: key}
	return context.WithValue(ctx, detailPendingKey{}, p), p
}

// RebindDetailPending carries the original response's pending fields through
// a confirmed title alias. Work for unrelated titles stays out of the response.
func RebindDetailPending(ctx context.Context, from, to RatingKey) {
	p, _ := ctx.Value(detailPendingKey{}).(*DetailPending)
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.key == from {
		p.key = to
	}
}

// ReportDetailPending is called only by a producer with queued or running work.
// Work for nested rows or unrelated titles does not affect the requested page.
func ReportDetailPending(ctx context.Context, key RatingKey, fields ...string) {
	p, _ := ctx.Value(detailPendingKey{}).(*DetailPending)
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.key != key {
		return
	}
	for _, field := range fields {
		if !slices.Contains(p.fields, field) {
			p.fields = append(p.fields, field)
		}
	}
}

// Fields returns a stable copy of the partial response's field names.
func (p *DetailPending) Fields() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	fields := slices.Clone(p.fields)
	slices.Sort(fields)
	return fields
}

type completeEpisodeListKey struct{}

// WithCompleteEpisodeList allows a bounded fill of the seasons in an explicit
// request for all episodes of one show.
func WithCompleteEpisodeList(ctx context.Context, show RatingKey) context.Context {
	return context.WithValue(ctx, completeEpisodeListKey{}, show)
}

func CompleteEpisodeList(ctx context.Context, show RatingKey) bool {
	requested, ok := ctx.Value(completeEpisodeListKey{}).(RatingKey)
	return ok && requested == show
}

type pendingEpisodeListKey struct{}

type pendingEpisodeList struct {
	show         RatingKey
	servePartial bool
	pending      atomic.Bool
}

// WithPendingEpisodeList lets a list response serve committed episodes during
// publication and tells the caller when to suppress caching.
func WithPendingEpisodeList(ctx context.Context, show RatingKey) (context.Context, func() bool) {
	list := &pendingEpisodeList{show: show, servePartial: true}
	return context.WithValue(ctx, pendingEpisodeListKey{}, list), list.pending.Load
}

// TrackEpisodeList lets a cache observe partial reads while retaining the
// caller's policy for serving a partial response.
func TrackEpisodeList(ctx context.Context, show RatingKey) (context.Context, func() bool) {
	if list, _ := ctx.Value(pendingEpisodeListKey{}).(*pendingEpisodeList); list != nil && list.show == show {
		return ctx, list.pending.Load
	}
	list := &pendingEpisodeList{show: show}
	return context.WithValue(ctx, pendingEpisodeListKey{}, list), list.pending.Load
}

func ReportPendingEpisodeList(ctx context.Context, show RatingKey) bool {
	ReportDetailPending(ctx, show, "episodes")
	list, _ := ctx.Value(pendingEpisodeListKey{}).(*pendingEpisodeList)
	if list == nil || list.show != show {
		return false
	}
	list.pending.Store(true)
	return list.servePartial
}

type homeWorkPendingKey struct{}
type homePageWorkPendingKey struct{}

// WithHomeWorkPending observes deferred work that can change a home page.
func WithHomeWorkPending(ctx context.Context, pending func()) context.Context {
	return context.WithValue(ctx, homeWorkPendingKey{}, pending)
}

// WithHomePageWorkPending allows a Home build to defer an unfinished input.
// An ordinary browse may also observe work without permitting that omission.
func WithHomePageWorkPending(ctx context.Context, pending func()) context.Context {
	return context.WithValue(WithHomeWorkPending(ctx, pending), homePageWorkPendingKey{}, true)
}

func HomePageWorkObserved(ctx context.Context) bool {
	return ctx.Value(homePageWorkPendingKey{}) == true
}

type rowsJudgedAgainKey struct{}

// WithRowsJudgedAgain marks a read of rows whose caller holds every title
// against the viewer's limits once more if a title changed meanwhile. Without
// it a read that such changes keep overtaking is refused.
func WithRowsJudgedAgain(ctx context.Context) context.Context {
	return context.WithValue(ctx, rowsJudgedAgainKey{}, true)
}

func RowsJudgedAgain(ctx context.Context) bool { return ctx.Value(rowsJudgedAgainKey{}) == true }

type keptHomeKey struct{}

// WithKeptHome marks a Home read for an app that keeps the list of rows it is
// given, as Jellyfin's and Emby's do. An unfinished list is not shown to them.
// The first rows after an update count as a list: the ones that follow are in
// the next list the app asks for.
func WithKeptHome(ctx context.Context) context.Context {
	return context.WithValue(ctx, keptHomeKey{}, true)
}

func KeptHome(ctx context.Context) bool { return ctx.Value(keptHomeKey{}) == true }

// HomeWorkObserved reports whether ctx builds a home page that may leave out
// an input still being prepared, report it pending, and be rebuilt when it
// is ready.
func HomeWorkObserved(ctx context.Context) bool {
	_, ok := ctx.Value(homeWorkPendingKey{}).(func())
	return ok
}

func ReportHomeWorkPending(ctx context.Context) {
	if pending, ok := ctx.Value(homeWorkPendingKey{}).(func()); ok {
		pending()
	}
}

type homeWorkLaterKey struct{}

// WithHomeWorkLater observes ReportHomeWorkLater.
func WithHomeWorkLater(ctx context.Context, later func()) context.Context {
	return context.WithValue(ctx, homeWorkLaterKey{}, later)
}

// ReportHomeWorkLater is ReportHomeWorkPending for a page that has its rows, if not
// the last ones: the work takes far longer than anybody waits for a page.
func ReportHomeWorkLater(ctx context.Context) {
	if later, ok := ctx.Value(homeWorkLaterKey{}).(func()); ok {
		later()
	}
	ReportHomeWorkPending(ctx)
}

type menuChoicesKey struct{}

// WithMenuChoices marks a release-choice read for a positional (Plex)
// version list: only the title's release set and the always-listed releases
// are wanted, in the list's stable order, without ranking every release.
func WithMenuChoices(ctx context.Context) context.Context {
	return context.WithValue(ctx, menuChoicesKey{}, true)
}

// MenuChoices reports a release-choice read for a positional version list.
func MenuChoices(ctx context.Context) bool {
	v, _ := ctx.Value(menuChoicesKey{}).(bool)
	return v
}

// HomeWorkEpoch identifies the deferred work finished so far: steps of a
// background upgrade, published recommendation models, compiled Live TV
// guides, published plugin kinds. A home page built while some of its
// inputs were pending stays valid for as long as the epoch it was built
// under is current: nothing it waited for has finished, so rebuilding it
// would produce the same page.
func HomeWorkEpoch() uint64 { return homeepoch.Current() }

// HomeWorkEpochFor is the epoch a page built from ctx is built under: the
// one its request memo opened under, since a memoized pending input can
// predate work that settled before the page started assembling.
func HomeWorkEpochFor(ctx context.Context) uint64 {
	if epoch, ok := reqmemo.Epoch(ctx); ok {
		return epoch
	}
	return homeepoch.Current()
}

// HomeWorkSettled records that deferred work a home page may wait for has
// finished. Pages built while it was pending are rebuilt on their next
// request. Call it after the result is visible to readers.
func HomeWorkSettled() { homeepoch.Settled() }
