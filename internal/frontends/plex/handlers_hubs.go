package plex

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/namematch"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/go-chi/chi/v5"
	"golang.org/x/text/unicode/norm"
)

// hubCtx says where a hub list came from, so each hub's "key" can fetch
// the full row again.
type hubCtx struct {
	section int
	related frontend.RatingKey
	// visible caps the rendered items of a hub whose candidate window is
	// wider (section hubs assemble a stable window for later pages).
	visible   int
	pageItems bool
	// renderSec stamps librarySection* for a scoped hub even when section == 0
	// (e.g. Home per-directory rows that skip SQL shelfSnapshot pinning).
	renderSec *Section
	// Search hubs are rendered on demand, with a short GUID verification budget.
	searchIdentity bool
	// Shelf presentation is stored with the common snapshot for item hubs.
	publication     *publishedHubPresentation
	shelfPath       string
	shelfMembership string
}

// hubSpec is a hub plus the PMS presentation details Ether generates for
// its own rows (key, promoted flag, watch state).
type hubSpec struct {
	frontend.Hub
	key        string // overrides the computed key
	noPromoted bool   // omit the promoted attribute (section rows)
	// included stamps includedAt on the items, as PMS's
	// /hubs/continueWatching does.
	included bool
	// plain keeps episodes in list form (the Home hero row); other rows
	// carry episodes in full, as PMS does.
	plain                  bool
	progress               bool
	state                  map[frontend.RatingKey]frontend.WatchStatus
	uncacheablePluginShelf bool
	renderSec              *Section
	membershipChecked      bool
	listingTotal           *int // query already applied the container window
	publishedMembership    bool
	publishedParent        frontend.RatingKey
}

// Cache the published generation while its shared shelf record is staged.
type emittedHub struct {
	spec    hubSpec
	related frontend.RatingKey
	section int
	expires time.Time
	bytes   int
	serial  uint64
}

type presentedHub struct {
	ranked           bool
	hideEpisodeCount bool
	layoutVer        uint64
	expires          time.Time
}

func (s *Server) pageLayoutFreshness() uint64 {
	if fn := s.getHost().PageFreshness; fn != nil {
		return fn().Layout
	}
	return 0
}

func (s *Server) recordPresentedHub(ctx context.Context, pr *Request, section int, hub model.Hub) {
	id := hub.HubIdentifier
	if id == "" {
		return
	}
	key := s.emittedHubKey(ctx, pr, id, section)
	if key == "" {
		return
	}
	layoutVer := s.pageLayoutFreshness()
	s.emittedHubMu.Lock()
	defer s.emittedHubMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if s.hubPresentation == nil || len(s.hubPresentation) >= 2048 {
		s.hubPresentation = map[string]presentedHub{}
	}
	s.hubPresentation[key] = presentedHub{
		ranked:           hub.RankedTop10,
		hideEpisodeCount: hub.HideEpisodeCount,
		layoutVer:        layoutVer,
		expires:          s.now().Add(shelfRetention),
	}
}

func (s *Server) hubPresentationFor(ctx context.Context, pr *Request, section int, id string) (presentedHub, bool) {
	if id == "" {
		return presentedHub{}, false
	}
	key := s.emittedHubKey(ctx, pr, id, section)
	if key == "" {
		return presentedHub{}, false
	}
	layoutVer := s.pageLayoutFreshness()
	s.emittedHubMu.Lock()
	entry, ok := s.hubPresentation[key]
	s.emittedHubMu.Unlock()
	if !ok || entry.layoutVer != layoutVer || !s.now().Before(entry.expires) {
		return presentedHub{}, false
	}
	return entry, true
}

func (s *Server) emittedHubKey(ctx context.Context, pr *Request, id string, section int) string {
	scope, ok := s.shelfAuthorizationScope(ctx, pr)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%s|%d|%s", scope, section, id)
}

func (s *Server) storeEmittedHub(ctx context.Context, key string, hs hubSpec, hc hubCtx) bool {
	hs.Items = slices.Clone(hs.Items)
	data, _ := json.Marshal(hs.Items)
	if len(data) > 4<<20 {
		return false
	}
	s.emittedHubMu.Lock()
	defer s.emittedHubMu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	if s.emittedHubs == nil {
		s.emittedHubs = map[string]emittedHub{}
	}
	// Keep recent continuations when an unrelated shelf fills the cache.
	// Replacing one entry or evicting the oldest must not discard whole
	// section screens and force their next page to rebuild Home.
	if previous, exists := s.emittedHubs[key]; exists {
		s.emittedHubBytes -= previous.bytes
		delete(s.emittedHubs, key)
	}
	for len(s.emittedHubs) >= 512 || s.emittedHubBytes+len(data) > 4<<20 {
		var oldestKey string
		var oldest emittedHub
		for id, item := range s.emittedHubs {
			if oldestKey == "" || item.expires.Before(oldest.expires) || item.expires.Equal(oldest.expires) && id < oldestKey {
				oldestKey, oldest = id, item
			}
		}
		if oldestKey == "" {
			// The size check above already excludes an oversized entry.
			// Reconcile the accounting if an invalidator cleared the map.
			s.emittedHubBytes = 0
			break
		}
		delete(s.emittedHubs, oldestKey)
		s.emittedHubBytes -= oldest.bytes
	}
	expires := s.now().Add(shelfRetention)
	if expiry := responseexpiry.From(ctx); expiry != nil {
		if until := expiry.Until(); !until.IsZero() && until.Before(expires) {
			expires = until
		}
	}
	s.emittedHubSerial++
	s.emittedHubs[key] = emittedHub{spec: hs, related: hc.related, section: hc.section, expires: expires, bytes: len(data), serial: s.emittedHubSerial}
	s.emittedHubBytes += len(data)
	return true
}

func hubItemsKey(h frontend.Hub, hc hubCtx) string {
	if h.Key != 0 {
		return "/library/collections/" + h.Key.String() + "/children"
	}
	k := "/hubs/items/" + url.PathEscape(h.ID)
	q := url.Values{}
	if hc.section > 0 {
		q.Set("contentDirectoryID", strconv.Itoa(hc.section))
	}
	if hc.related != 0 {
		q.Set("metadataID", hc.related.String())
	}
	return composeHubKey(k, "", q)
}

func (s *Server) renderHub(ctx context.Context, pr *Request, hs hubSpec, hc hubCtx) model.Hub {
	hc, vis := s.hubVisibility(ctx, hs, hc)
	return s.renderHubWithVisibility(ctx, pr, hs, hc, vis)
}

func (s *Server) hubVisibility(ctx context.Context, hs hubSpec, hc hubCtx) (hubCtx, frontend.Visibility) {
	vis := s.visibilityCtx(ctx)
	if hs.renderSec != nil {
		hc.renderSec = hs.renderSec
		return hc, s.sectionVisibility(ctx, *hs.renderSec)
	}
	if hc.section != 0 && hs.ID != "home.continue" && hs.ID != "home.ondeck" && hs.ID != "continueWatching" {
		if sec, ok := s.sectionByIDCtx(ctx, hc.section); ok {
			vis = s.sectionVisibility(ctx, sec)
			if hc.renderSec == nil {
				hc.renderSec = &sec
			}
		}
	}
	return hc, vis
}

func (s *Server) renderHubWithVisibility(ctx context.Context, pr *Request, hs hubSpec, hc hubCtx, vis frontend.Visibility) model.Hub {
	return s.prepareHub(ctx, pr, hs, hc, vis).paint(ctx)
}

// hubRender holds the selected page and its wire projection. Keeping these
// separate lets a screen load the facts for its pages before painting them.
type hubRender struct {
	titles []frontend.Title
	// localScope is the local library whose policy paints this hub's cards.
	localScope       *frontend.Filter
	total            int
	paint            func(context.Context) model.Hub
	admit            func(context.Context) hubAdmission
	attributeSection bool
	sharedOrder      bool
	hasState         bool
	admitted         bool
}

type hubAdmission struct {
	available bool
	ctx       context.Context
	vis       frontend.Visibility
	titles    []frontend.Title
	apply     func([]frontend.Title) []frontend.Title
}

func (s *Server) prepareHub(ctx context.Context, pr *Request, hs hubSpec, hc hubCtx, vis frontend.Visibility) hubRender {
	h := hs.Hub
	h.Title = h.TitleMessage.Render(pr.RowLocale, h.Title)
	if len(h.Collections) > 0 {
		return hubRender{paint: func(ctx context.Context) model.Hub { return s.renderCollectionCardHub(ctx, pr, h) }}
	}
	renderSec := hc.renderSec
	if h.ID == "home.continue" || h.ID == "home.ondeck" || h.ID == "continueWatching" {
		renderSec = nil
	} else if renderSec == nil && hc.section != 0 {
		if sec, ok := s.sectionByIDCtx(ctx, hc.section); ok {
			renderSec = &sec
		}
	}
	if renderSec != nil {
		ctx = s.withSectionVisibilityScope(ctx, *renderSec, pr.User)
	}
	localScope, local := localLibraryScope(ctx)
	if hs.listingTotal == nil && (strings.HasPrefix(h.ID, "movie.recentlyviewed.") || strings.HasPrefix(h.ID, "tv.recentlyviewed.")) {
		if sec, ok := s.sectionFromHubID(ctx, h.ID); ok {
			count := max(len(h.Items), 1)
			if hc.visible > 0 {
				count = min(count, hc.visible)
			}
			if measured, err := s.recentlyWatchedHub(ctx, pr, sec, count); err == nil {
				hs = measured
				h = hs.Hub
				h.Title = h.TitleMessage.Render(pr.RowLocale, h.Title)
			}
		}
	}
	kindSec := renderSec != nil && isPluginKindSection(*renderSec)
	applyCollection := func(items []frontend.Title) []frontend.Title {
		if h.CollectionEdited || hc.related != 0 || hc.searchIdentity || len(items) == 0 {
			return items
		}
		edits, ok := s.recommender().(frontend.HomeCollectionSource)
		if !ok {
			return items
		}
		situation := s.hubContext(pr, hc.section)
		situation.HomeScoped = hc.section == 0 && hc.renderSec != nil
		candidate := h
		candidate.Items = items
		edited := edits.ApplyEtherHubCollection(ctx, pr.User, situation, candidate)
		if edited.CollectionEdited {
			h.More = edited.More
		}
		return edited.Items
	}
	build := func() []frontend.Title {
		if hs.membershipChecked || hs.listingTotal != nil {
			return h.Items
		}
		if kindSec {
			return applyCollection(h.Items)
		}
		if loader, ok := s.catalog().(frontend.RowFactsLoader); ok {
			h.Items = loader.LoadRowFacts(ctx, h.Items)
		}
		items := h.Items
		var unavailable func(*frontend.Title) bool
		if sel := s.exp().NewRowSelection(frontend.RowSelectionOptions{Visibility: vis, PrioritizeAvailable: s.prioritizeAvailable(),
			SameDayUnavailable: func(_ context.Context, t *frontend.Title) bool {
				if unavailable == nil {
					unavailable = s.sameDayUnavailableFunc(ctx, pr, h.Items)
				}
				return unavailable(t)
			},
		}); sel != nil {
			items = sel.Items(ctx, pr.User, h)
		}
		items = applyCollection(items)
		if local && renderSec != nil {
			items, scoped := s.scopedSectionMembers(ctx, *renderSec, items)
			if !scoped {
				return nil
			}
			return s.openableTitlesWith(withStoredPolicy(ctx), vis, pr.User, items, false)
		}
		return items
	}
	// Filter the section and availability before rendering or paging. The
	// resulting wire list is the canonical generation (including its counts).
	if hc.section != 0 && hs.state == nil && hs.key == "" {
		if sec, ok := s.sectionByIDCtx(ctx, hc.section); ok {
			if view, ok := frontend.SectionView(h, sec.Type); ok {
				h = view
			} else {
				h.Items = nil
			}
		}
	}
	related := hc.related != 0
	detailCollection := related && frontend.IsDetailCollectionRow(h.ID)
	if detailCollection {
		ctx = frontend.WithDetailCollectionPolicy(ctx)
	}
	// Hub management lists row definitions. Its response carries no media
	// page, so it does not need to pin a shelf generation.
	manage, _ := ctx.Value(manageSectionHubsKey{}).(bool)
	pinned := hs.listingTotal == nil && !hs.publishedMembership && !manage && !hc.pageItems && (hc.section != 0 || h.Key != 0) &&
		hs.state == nil && hs.key == "" && !related && !hs.uncacheablePluginShelf
	isWatchlist := frontend.IsWatchlistHub(h.ID)
	var page []frontend.Title
	opts := renderOpts{media: true, state: hs.state, inSection: related, guids: related, detailEpisodes: !hs.plain, vis: &vis,
		section: renderSec, searchIdentity: hc.searchIdentity, membershipChecked: hs.membershipChecked, availabilityInSQL: hs.listingTotal != nil, progress: hs.progress}
	generation := ""
	var canonicalTotal *int
	snapshotSpec := hs
	snapshotSpec.Hub, snapshotSpec.renderSec = h, renderSec
	shelfHub, shelfHC, generated := hubShelfContext(snapshotSpec, hc)
	generated = generated && !manage && !hc.pageItems && !hc.searchIdentity && !hs.publishedMembership && !hs.uncacheablePluginShelf
	if generated {
		shelfHC.shelfMembership = pluginShelfMembership(h)
		if shelfHC.shelfMembership != "" && responseexpiry.From(ctx).Partial() {
			// Retained plugin rows can fill Home during a rebuild. Their
			// incomplete membership cannot become a continuation generation.
			pinned, generated = false, false
		}
	}
	preview := hc.visible
	if generated && preview <= 0 && h.PublishedItems != nil {
		preview = len(h.Items)
	}
	if pinned && h.Key != 0 && !h.Key.IsEphemeral() && s.collections() != nil {
		if c, err := s.collectionRaw(ctx, pr.User, h.Key); err == nil && !c.Upcoming {
			size := int(^uint(0) >> 1)
			if hc.visible > 0 && !hc.pageItems {
				size = hc.visible + 1
			}
			var total int
			page, total, generation, _ = s.collectionSnapshotPage(ctx, pr, c, h.Key, h.Type, 0, size)
			if generation != "" {
				canonicalTotal = model.Ptr(total)
			}
		}
	}
	snapshotPending := generation == "" && (pinned || generated) && (!h.More || h.PublishedItems != nil)
	// Shared rows publish only after the screen's availability batch has
	// admitted their full membership, including cards beyond the preview.
	batchSnapshot := snapshotPending && h.Key == 0 && !isWatchlist && !detailCollection && !local && !hc.pageItems
	buildSnapshotItems := func() []frontend.Title {
		previewItems := h.Items
		if h.PublishedItems != nil {
			h.Items = h.PublishedItems
		}
		items := build()
		h.Items = previewItems
		return items
	}
	if snapshotPending && !batchSnapshot {
		page, generation = s.shelfSnapshot(ctx, pr, shelfHub, shelfHC, func(ctx context.Context) ([]frontend.Title, []model.Metadata) {
			sourceItems := buildSnapshotItems()
			memberCtx := withStoredPolicy(ctx)
			if isWatchlist || detailCollection {
				memberCtx = withShelfMembers(memberCtx, sourceItems)
			}
			members := s.openableTitlesWith(memberCtx, vis, pr.User, sourceItems, shelfContainsAll(memberCtx, sourceItems))
			return members, shelfIdentities(members)
		})
	}
	if batchSnapshot {
		page = buildSnapshotItems()
	} else if generation == "" {
		page = build()
	} else {
		page = s.openableTitlesWith(withShelfMembers(withStoredPolicy(ctx), page), vis, pr.User, page, true)
		h.More = canonicalTotal != nil && preview > 0 && *canonicalTotal > preview
		opts.availabilityInSQL = true
	}
	var membershipSize *int
	if generation != "" {
		membershipSize = canonicalTotal
		if membershipSize == nil {
			membershipSize = model.Ptr(len(page))
		}
	}
	if !batchSnapshot && preview > 0 && len(page) > preview {
		if canonicalTotal == nil && (generation != "" || (!h.More && !related && !hc.searchIdentity)) {
			canonicalTotal = model.Ptr(len(page))
		}
		page = page[:preview]
		h.More = true
	}
	total := 0
	frozen := generation != ""
	if hc.pageItems {
		if frozen || isWatchlist {
			ctx = withShelfMembers(ctx, page)
		}
		if frozen {
			opts.listRender = len(page) > 1
			opts.membershipChecked = true
		} else if detailCollection {
			memberCtx := withShelfMembers(ctx, page)
			page = s.openableTitlesWith(memberCtx, vis, pr.User, page, true)
			opts.membershipChecked = true
		} else if !opts.membershipChecked {
			page = s.hubPageTitles(ctx, pr, page, &opts)
		} else {
			opts.listRender = len(page) > 1
		}
		total = len(page)
		if hs.listingTotal != nil {
			total = *hs.listingTotal
		} else {
			start, end := pr.window(total)
			page = page[start:end]
		}
	}
	if frozen && canonicalTotal != nil && h.Key.Kind() == frontend.KindSmart && !h.Key.IsEphemeral() {
		if details, err := s.collectionSelectionDetails(ctx, h.Key, page); err == nil {
			page = details
		}
	}
	if detailCollection {
		// Collection membership remains visible before playback is available.
		// The renderer still checks the viewer's title and library policy.
		opts.availabilityInSQL = true
	}
	var admit func(context.Context) hubAdmission
	if batchSnapshot {
		admit = func(work context.Context) hubAdmission {
			memberCtx := withStoredPolicy(withRatingBatchOf(withPageReadValues(work, ctx), work, page))
			admissionCtx, candidates, finish := s.prepareOpenableTitles(memberCtx, vis, pr.User, page)
			alreadyAvailable := shelfContainsAll(memberCtx, page)
			return hubAdmission{ctx: admissionCtx, vis: vis, titles: candidates, available: alreadyAvailable, apply: func(available []frontend.Title) []frontend.Title {
				members := finish(available)
				cut, token := s.shelfSnapshot(memberCtx, pr, shelfHub, shelfHC, func(context.Context) ([]frontend.Title, []model.Metadata) {
					return members, shelfIdentities(members)
				})
				page, generation = members, token
				if generation != "" {
					page = s.openableTitlesWith(withShelfMembers(memberCtx, cut), vis, pr.User, cut, true)
					frozen = true
				}
				membershipSize = model.Ptr(len(page))
				h.More = preview > 0 && len(page) > preview
				if h.More {
					canonicalTotal = membershipSize
					page = page[:preview]
				}
				opts.membershipChecked, opts.availabilityInSQL = true, true
				batchSnapshot = false
				return page
			}}
		}
	} else if !opts.membershipChecked && !opts.availabilityInSQL && !frozen && !isWatchlist && !local {
		admit = func(ctx context.Context) hubAdmission {
			ctx = withStoredPolicy(ctx)
			if shelfContainsAll(ctx, page) {
				return hubAdmission{}
			}
			ctx = s.withSeriesRows(ctx, pr.User, page)
			if hs.progress {
				ctx = prepareProgressVisibility(ctx, frontend.Visibility{Policy: vis.Policy}, pr.User, page)
			}
			ctx, candidates, finish := s.prepareOpenableTitles(ctx, vis, pr.User, page)
			return hubAdmission{ctx: ctx, vis: vis, titles: candidates, apply: func(available []frontend.Title) []frontend.Title {
				opts.listRender = opts.listRender || len(page) > 1
				opts.membershipChecked = true
				page = finish(available)
				return page
			}}
		}
	}
	opts.sharedOrder = !local
	paint := func(ctx context.Context) model.Hub {
		if batchSnapshot {
			admission := admit(ctx)
			available := admission.titles
			if !admission.available && len(available) > 0 {
				available = admission.vis.Available(admission.ctx, pr.User, available)
			}
			admission.apply(available)
		}
		if local {
			ctx = frontend.WithLibraryVisibilityScope(ctx, localScope)
		}
		if frozen || isWatchlist || detailCollection {
			ctx = withShelfMembers(ctx, page)
		}
		if detailCollection {
			ctx = frontend.WithDetailCollectionPolicy(ctx)
		}
		var md []model.Metadata
		if manage && frontend.SectionHubScopeFrom(ctx).Media == frontend.TypeMovie {
			md = s.manageHubItems(ctx, pr, page, opts)
		} else {
			md = s.renderTitles(ctx, pr, page, opts)
		}
		if kindSec && !pinned && len(md) > 0 {
			byKey := make(map[string]*frontend.Title, len(page))
			for i := range page {
				byKey[page[i].Key.String()] = &page[i]
			}
			for i := range md {
				md[i].Type = kindTypeForBase(string(renderSec.Type), md[i].Type, byKey[md[i].RatingKey])
			}
		}

		if hc.visible > 0 && len(md) > hc.visible {
			md = md[:hc.visible]
			h.More = true
		}
		if hs.included {
			stampIncluded(md)
		}
		keys := make([]string, 0, len(md))
		// Recorded PMS Home and related hubs name exactly their rendered cards.
		for _, item := range md {
			keys = append(keys, item.RatingKey)
		}
		typ := string(h.Type)
		if typ == "" {
			typ = "mixed"
		}
		style := h.Style
		if style == "" {
			style = "shelf"
		}
		ctxName := h.Context
		if ctxName == "" {
			ctxName = "hub." + h.ID
		}
		key := hs.key
		if key == "" {
			key = hubItemsKey(h, hc)
		}
		linkGeneration := generation
		if hc.section == 0 && h.Key == 0 && !h.More {
			linkGeneration = ""
		}
		mh := model.Hub{
			Key:            shelfURL(key, linkGeneration),
			Title:          h.Title,
			Type:           typ,
			HubIdentifier:  h.ID,
			Context:        ctxName,
			Size:           len(md),
			More:           h.More,
			Style:          style,
			PreviewOnFocus: h.PreviewOnFocus, RankedTop10: h.RankedTop10,
			Metadata:        md,
			TotalSize:       canonicalTotal,
			MembershipSize:  membershipSize,
			ShelfGeneration: generation,
		}
		if h.ID == "tv.upnext" {
			mh.UpNext = model.Ptr(true)
		}
		if !hs.noPromoted && !related {
			mh.Promoted = model.Ptr(h.Promoted)
		}
		if len(keys) > 0 {
			mh.HubKey = shelfURL("/library/metadata/"+strings.Join(keys, ","), linkGeneration)
			if mh.More {
				mh.HubKey = pageableHubKey(mh.HubKey, mh.Key)
			}
		}
		return mh
	}
	render := hubRender{titles: page, total: total, admit: admit, paint: paint,
		attributeSection: renderSec == nil || renderSec.ID == 0, sharedOrder: opts.sharedOrder, hasState: opts.state != nil,
		admitted: opts.membershipChecked || frozen}
	if local {
		render.localScope = &localScope
	}
	return render
}

// manageHubItems supplies the item identities and watch counts used to
// arrange the rows and form their HubKey. The manage envelope drops the
// cards, so it does not need their artwork, versions or streams.
func (s *Server) manageHubItems(ctx context.Context, pr *Request, titles []frontend.Title, opts renderOpts) []model.Metadata {
	if !opts.membershipChecked {
		ctx = withStoredPolicy(ctx)
		ctx = s.withSeriesRows(ctx, pr.User, titles)
		titles = s.openableTitlesWith(ctx, *opts.vis, pr.User, titles, opts.availabilityInSQL || shelfContainsAll(ctx, titles))
	}
	state := opts.state
	if state == nil {
		if batch, ok := ctx.Value(hubTitlePageKey{}).(hubTitlePage); ok {
			state = batch.state
		}
	}
	if state == nil {
		state = s.stateFor(ctx, pr, titles)
	}
	out := make([]model.Metadata, len(titles))
	for i, title := range titles {
		watch := state[title.Key]
		out[i] = model.Metadata{
			RatingKey: title.Key.String(), Type: s.plexTypeFor(ctx, &title),
			ViewCount: watch.ViewCount, ViewOffset: ms(watch.ViewOffset),
			LastViewedAt: unixOrZero(watch.LastViewedAt),
		}
	}
	return out
}

// stampIncluded sets includedAt (when an item joined Continue Watching) to
// its last view, which is when Ether's in-progress list picked it up.
func stampIncluded(md []model.Metadata) {
	for i := range md {
		if md[i].LastViewedAt > 0 {
			md[i].IncludedAt = md[i].LastViewedAt
		}
	}
}

type hubTitlePageKey struct{}

type hubTitlePage struct {
	spokenCounts    map[frontend.RatingKey]spokenLeafCounts
	spokenPrepared  bool
	guids           map[frontend.RatingKey]string
	plexMeta        plexMetaBatch
	state           map[frontend.RatingKey]frontend.WatchStatus
	slots           *slotMediaPage
	resumes         map[frontend.RatingKey]bool
	overlays        bool
	leaves          *hubLeafCounts
	projectedLeaves map[frontend.RatingKey]frontend.AiredEpisodeTally
	episodeOrder    *episodeOrderView
	// searchShared is set for the hubs of one painted response: search
	// results take the page's stored Plex identities and metadata, read once
	// for every hub, instead of a read per hub.
	searchShared bool
	// homeTallies holds the aired and played episode counts of every show
	// on a Home screen, read once for all of its hubs.
	homeTallies *homeEpisodeTallies
}

func (s *Server) withHubVersionPage(ctx context.Context, pr *Request, titles []frontend.Title) context.Context {
	if versions, ok := s.svc().variants.(frontend.HubVersionPageBatch); ok {
		return versions.WithHubVersionPage(ctx, pr.User, titles)
	}
	return ctx
}

// paintHubPages batches only the selected pages. Shelf membership and
// continuation receipts have already been cut using their own row policy.
func (s *Server) paintHubPages(ctx context.Context, pr *Request, pages []hubRender) []model.Hub {
	ctx, batch := s.prepareHubPages(ctx, pr, pages)
	batch.searchShared = true
	ctx = context.WithValue(ctx, hubTitlePageKey{}, batch)
	out := make([]model.Hub, 0, len(pages))
	for _, page := range pages {
		out = append(out, page.paint(ctx))
	}
	s.finishSlotPage(ctx, pr, batch.slots)
	return out
}

// prepareLocalHubScopes reads local admission once per local library among
// the pages. A local hub checks its cards under that library's scope, which
// an admission read for the whole screen does not cover.
func (s *Server) prepareLocalHubScopes(ctx context.Context, pr *Request, pages []hubRender) context.Context {
	type scoped struct {
		scope  frontend.Filter
		titles []frontend.Title
	}
	var groups []scoped
	for _, page := range pages {
		if page.localScope == nil || len(page.titles) == 0 {
			continue
		}
		at := slices.IndexFunc(groups, func(g scoped) bool { return reflect.DeepEqual(g.scope, *page.localScope) })
		if at < 0 {
			groups = append(groups, scoped{scope: *page.localScope})
			at = len(groups) - 1
		}
		groups[at].titles = append(groups[at].titles, page.titles...)
	}
	for _, g := range groups {
		ctx = s.visibilityCtx(ctx).PrepareScopedLocalMovies(ctx, pr.User, g.scope, g.titles)
	}
	return ctx
}

// prepareHubPages loads read-only rendering facts for all the cards together.
// Home can still give each painter its own deadline and variant error state.
func (s *Server) prepareHubPages(ctx context.Context, pr *Request, pages []hubRender) (context.Context, hubTitlePage) {
	ctx = reqmemo.WithPageSnapshot(ctx)
	var possible []frontend.Title
	for _, page := range pages {
		possible = append(possible, page.titles...)
	}
	ctx = s.withSeriesRows(ctx, pr.User, possible)
	ctx = s.withRatingBatch(ctx, pr.User, possible)
	// Resolve admission before loading wire facts, so hidden cards spend no
	// playback, artwork, or watch-state work.
	s.admitHubPages(ctx, pr, pages)
	ctx = s.prepareLocalHubScopes(ctx, pr, pages)
	var all, attribution, ordered, watch, releaseTitles []frontend.Title
	for _, page := range pages {
		all = append(all, page.titles...)
		if page.admitted {
			releaseTitles = append(releaseTitles, page.titles...)
		}
		if !page.hasState {
			watch = append(watch, page.titles...)
		}
		if page.attributeSection {
			attribution = append(attribution, page.titles...)
		}
		if page.sharedOrder {
			ordered = append(ordered, page.titles...)
		}
	}
	batch := hubTitlePage{slots: &slotMediaPage{}}
	if manage, _ := ctx.Value(manageSectionHubsKey{}).(bool); manage && frontend.SectionHubScopeFrom(ctx).Media == frontend.TypeMovie {
		batch.state = s.stateFor(ctx, pr, watch)
		return context.WithValue(ctx, hubTitlePageKey{}, batch), batch
	}
	if len(all) > 0 {
		ctx = s.preparePlaybackTitleScopes(ctx, pr.User, all)
		s.sectionsForTitles(ctx, attribution)
		if len(ordered) > 0 {
			order := s.episodeOrderList(withStoredPolicy(ctx), pr, ordered, false)
			batch.episodeOrder = &order
		}
		if !buildingHomeScreen(ctx) {
			batch.leaves = s.prefetchHubLeafCounts(ctx, pr, all)
			batch.projectedLeaves = s.projectedLeafCounts(ctx, pr, all)
		}
		ctx = s.host.WithReleaseSummaryPage(ctx, all, s.now())
		ctx = s.withHubReleaseSetPage(ctx, pr, releaseTitles)
		ctx = s.withHubVersionPage(ctx, pr, all)
		ctx = s.withStoredKindMedia(ctx, pr, all)
		ctx = s.withOwnerArtworkPage(ctx, all)
		s.preloadUltraBlur(ctx, all)
		if buildingHomeScreen(ctx) {
			ctx, batch.spokenCounts = s.homeSpokenFacts(ctx, pr, all)
			batch.spokenPrepared = true
			batch.homeTallies = s.prefetchHomeEpisodeTallies(ctx, pr, all)
		}
		batch.state = s.stateFor(ctx, pr, watch)
		if pr.User != nil {
			if pre, ok := s.playback().(resumePagePreloader); ok {
				var playable []frontend.RatingKey
				for _, title := range all {
					if isPlayable(title.Type) {
						playable = append(playable, title.Key)
					}
				}
				var probed []frontend.RatingKey
				ctx, probed = pre.PreloadResumes(ctx, pr.User, playable)
				batch.resumes = make(map[frontend.RatingKey]bool, len(probed))
				for _, k := range probed {
					batch.resumes[k] = true
				}
			}
		}
		keys := renderTitleKeys(all)
		if guid := s.libraryGUIDs(); guid != nil {
			batch.guids = guid.CachedMany(ctx, keys)
		}
		if s.plexMetaOn() {
			batch.plexMeta = plexMetaBatch{keys: plexMetaKeySet(keys), rows: s.libraryMetadata().CachedMany(ctx, keys), guids: batch.guids}
		}
		if d := s.discovery(); d != nil {
			if d.Ratings != nil {
				ctx = d.Ratings.WithPage(ctx, all)
			}
			if d.Overlays != nil {
				if next, err := d.Overlays.WithTitlePage(ctx, pr.User, all); err == nil {
					ctx = next
					batch.overlays = true
				}
			}
		}
	}
	ctx = context.WithValue(ctx, hubTitlePageKey{}, batch)
	if len(all) > 0 {
		// Shelf pages share track memory and show-language lookups. Preload
		// the rendered cards together, including any that request streams.
		ctx = s.preloadPageStreams(ctx, pr, all, renderOpts{media: true})
	}
	return ctx, batch
}

// admitHubPages shares live availability across pages whose painter uses
// the request's scope. Scoped local pages and saved memberships have their
// own policy and take the usual renderTitles path.
func (s *Server) admitHubPages(ctx context.Context, pr *Request, pages []hubRender) {
	// One rating batch for every page's titles: each page's admission
	// finds it covering its own titles instead of reading its own.
	var pageTitles []frontend.Title
	for _, page := range pages {
		if page.admit != nil {
			pageTitles = append(pageTitles, page.titles...)
		}
	}
	ctx = s.withRatingBatch(ctx, pr.User, pageTitles)
	var admissions []struct {
		hubAdmission
		index int
	}
	var candidates []frontend.Title
	seen := make(map[frontend.RatingKey]frontend.Title)
	conflict := false
	for i, page := range pages {
		if page.admit == nil || len(page.titles) == 0 {
			continue
		}
		admission := page.admit(ctx)
		if admission.apply == nil {
			continue
		}
		if admission.available {
			pages[i].titles = admission.apply(admission.titles)
			pages[i].admitted = true
			continue
		}
		admissions = append(admissions, struct {
			hubAdmission
			index int
		}{admission, i})
		for _, title := range admission.titles {
			if previous, ok := seen[title.Key]; ok {
				if !reflect.DeepEqual(previous, title) {
					conflict = true
				}
				continue
			}
			seen[title.Key] = title
			candidates = append(candidates, title)
		}
	}
	if conflict || len(admissions) < 2 {
		for _, admission := range admissions {
			available := admission.titles
			if len(available) > 0 {
				available = admission.vis.Available(admission.ctx, pr.User, available)
			}
			pages[admission.index].titles = admission.apply(available)
			pages[admission.index].admitted = true
		}
		return
	}
	allowed := make(map[frontend.RatingKey]bool, len(candidates))
	if len(candidates) > 0 {
		// The row's Visibility may select its section for playback. Available
		// uses the shared request context, policy, filter and sessions.
		for _, title := range admissions[0].vis.Available(withStoredPolicy(ctx), pr.User, candidates) {
			allowed[title.Key] = true
		}
	}
	for _, admission := range admissions {
		var available []frontend.Title
		for _, title := range admission.titles {
			if allowed[title.Key] {
				available = append(available, title)
			}
		}
		pages[admission.index].titles = admission.apply(available)
		pages[admission.index].admitted = true
	}
}

func (s *Server) preloadHubRows(ctx context.Context, pr *Request, hubs []frontend.Hub, related bool) context.Context {
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	// Read every shelf's stored titles in one batch, however many shelves
	// the page has, so a single-shelf page costs what a multi-shelf one does.
	if pre, ok := s.catalog().(frontend.StoredTitlePreloader); ok {
		var keys []frontend.RatingKey
		for _, h := range hubs {
			for _, t := range h.Items {
				if t.Key != 0 && !s.isExpKindKey(t.Key) {
					keys = append(keys, t.Key)
				}
			}
		}
		if len(keys) > 0 {
			pre.PreloadStored(ctx, keys)
		}
	}
	if related {
		var titles []frontend.Title
		for _, hub := range hubs {
			titles = append(titles, hub.Items...)
		}
		ctx = s.preloadHomeRowFacts(ctx, pr, titles)
		ctx = s.withRatingBatch(ctx, pr.User, titles)
	}
	return ctx
}

// publishedCardVersionsKey marks related shelves: their cards list
// versions from published release sets only (frontend.PublishedVersionSlots).
type publishedCardVersionsKey struct{}

func publishedCardVersions(ctx context.Context) bool {
	on, _ := ctx.Value(publishedCardVersionsKey{}).(bool)
	return on
}

func (s *Server) renderHubs(ctx context.Context, pr *Request, hubs []frontend.Hub, hc hubCtx) []model.Hub {
	if hc.related != 0 {
		// A related shelf never waits on a title's versions: a card lists
		// them from the title's published release set, and a card whose
		// set is not held yet lists none while the set is read behind.
		ctx = context.WithValue(ctx, publishedCardVersionsKey{}, true)
	}
	ctx = s.preloadHubRows(ctx, pr, hubs, hc.related != 0)
	pages := make([]hubRender, 0, len(hubs))
	for _, h := range hubs {
		spec := hubSpec{Hub: h}
		rowCtx, vis := s.hubVisibility(ctx, spec, hc)
		pages = append(pages, s.prepareHub(ctx, pr, spec, rowCtx, vis))
	}
	if hc.related != 0 {
		var titles []frontend.Title
		for _, page := range pages {
			titles = append(titles, page.titles...)
		}
		s.sectionsForTitles(ctx, titles)
	}
	ctx, batch := s.prepareHubPages(ctx, pr, pages)
	slots := batch.slots
	var out []model.Hub
	var needsIDs []bool
	for _, page := range pages {
		if ctx.Err() != nil {
			break
		}
		refStart, finishStart := len(slots.refs), len(slots.finish)
		row := page.paint(ctx)
		rowErr := ctx.Err()
		if err := pr.versionErr; err != nil {
			pr.versionErr = nil
			s.warnRelatedRender(ctx, err)
			rowErr = err
		}
		if rowErr != nil {
			slots.refs = slots.refs[:refStart]
			slots.finish = slots.finish[:finishStart]
			continue
		}
		out = append(out, row)
		needsIDs = append(needsIDs, len(slots.refs) > refStart)
	}
	// Finish versions in one read for the surviving shelves. Shelves
	// without version references can still be returned if this read fails.
	s.finishSlotPage(ctx, pr, slots)
	if err := pr.versionErr; err != nil {
		s.warnRelatedRender(ctx, err)
		pr.versionErr = nil
		kept := out[:0]
		for i, row := range out {
			if !needsIDs[i] {
				kept = append(kept, row)
			}
		}
		out = kept
	}
	return out
}

func countParam(r *http.Request, def int) int {
	if n, err := strconv.Atoi(r.URL.Query().Get("count")); err == nil && n > 0 {
		return min(n, 200)
	}
	return def
}

// Continue Watching variants, as PMS names them.
type cwVariant int

const (
	cwHome    cwVariant = iota // /hubs, /hubs/promoted
	cwGlobal                   // /hubs/continueWatching
	cwSection                  // /hubs/sections/{id}
)

// continueHub builds a Continue Watching hub.
func (s *Server) continueHub(ctx context.Context, pr *Request, v cwVariant, sec Section, count int) hubSpec {
	// Continue Watching is PMS's OnDeck, bounded by its OnDeckLimit: a
	// row or page asking for more answers the whole bounded deck.
	bounded := count >= plexOnDeckLimit
	count = min(count, plexOnDeckLimit)
	t := frontend.MediaType("")
	if v == cwGlobal {
		return s.readGlobalContinueHub(ctx, pr, sec, nil, count)
	}
	if sec.ID != 0 {
		t = sec.Type
	}
	// Home renders resume and On Deck from the same selection. Share that
	// request-local work before either row filters its own membership.
	type selection struct {
		items []frontend.Title
		state map[frontend.RatingKey]frontend.WatchStatus
		more  bool
	}
	uid := int64(0)
	if pr.User != nil {
		uid = pr.User.ID
	}
	unfiltered := v == cwSection && sec.Type == frontend.TypeShow
	fetch := s.saferFetchCount(pr.User, count)
	var scope Section
	if isKindSection(sec) && isVideoSection(sec) {
		scope = sec
		// A newer episode from another library must not fill this shelf's page.
		fetch = s.saferFetchCount(pr.User, plexOnDeckLimit)
	}
	picked, _ := reqmemo.Do(ctx, fmt.Sprintf("plex:continue:%p:%d:%s:%d:%t:%d", s, uid, t, fetch, unfiltered, scope.ID), func() (selection, error) {
		selector := s.continueExperienceForSection(pr, scope)
		if unfiltered {
			selector = selector.WithoutFilter()
		}
		items, state, more := selector.Shelf(frontend.WithMovieResumeCutoff(ctx, s.onDeckSince()), pr.User, t, fetch)
		return selection{items, state, more}, ctx.Err()
	})
	items, state, more := append([]frontend.Title(nil), picked.items...), maps.Clone(picked.state), picked.more
	if scope.ID != 0 {
		// If membership cannot be checked, suppress the shelf.
		items, _ = s.scopedSectionMembers(frontend.WithCatalogViewer(ctx, pr.User), scope, items)
	}
	if windowed := s.onDeckWindowed(items, state); len(windowed) < len(items) {
		// Newest first: the window cut the tail, and the overflow
		// candidate behind it is older still.
		items, more = windowed, false
	}
	if v == cwSection && sec.Type == frontend.TypeShow && pr.User != nil {
		if gate, ok := s.state().(frontend.CompletedShowsState); ok {
			shows := make([]frontend.RatingKey, 0, len(items))
			for _, item := range items {
				if state[item.Key].ViewOffset <= 0 {
					shows = append(shows, titleShow(&item))
				}
			}
			completed, err := gate.PlaybackCompletedShows(ctx, pr.User.ID, shows)
			if err != nil {
				items = nil
			} else {
				out := items[:0]
				for _, item := range items {
					if state[item.Key].ViewOffset > 0 || completed[titleShow(&item)] {
						out = append(out, item)
					}
				}
				items = out
			}
		}
	}
	vis := s.visibilityCtx(ctx)
	if sec.ID != 0 {
		vis = s.sectionVisibility(ctx, sec)
	}
	items = s.visibleTitlesWithCtx(ctx, vis, pr.User, items)
	if scope.ID != 0 {
		more = len(items) > count
	}
	if count > 0 && len(items) > count {
		items = items[:count]
	}
	hs := hubSpec{Hub: frontend.Hub{Title: "Continue Watching", TitleMessage: rowtext.Label("Continue Watching"), Style: "hero", Promoted: true}, state: state, progress: true}
	switch v {
	case cwHome:
		hs.ID, hs.Context, hs.key, hs.plain = "home.continue", "hub.home.continue", "/hubs/home/continueWatching", true
	case cwSection:
		id := strconv.Itoa(sec.ID)
		secCopy := sec
		hs.renderSec = &secCopy
		hs.Style, hs.noPromoted = "shelf", true
		hs.key = "/hubs/sections/" + id + "/continueWatching/items"
		if sec.Type == frontend.TypeShow {
			hs.ID, hs.Context, hs.Type = "tv.inprogress."+id, "hub.tv.inprogress", frontend.TypeEpisode
		} else {
			hs.ID, hs.Context, hs.Type = "movie.inprogress."+id, "hub.movie.inprogress", frontend.TypeMovie
		}
	}
	hs.More = more && !bounded
	hs.Items = items
	return hs
}

// recentlyAddedHub builds a section's Recently Added shelf of count titles.
// skip holds titles the page leaves out (those its viewer's Home already
// shows); they are removed before the shelf takes its count.
func (s *Server) recentlyAddedHub(ctx context.Context, pr *Request, sec Section, count int, skip map[frontend.RatingKey]bool) (hubSpec, error) {
	var (
		items []frontend.Title
		more  bool
		err   error
	)
	shelf := count
	count += len(skip)
	ctx = s.withSectionVisibilityScope(ctx, sec, pr.User)
	_, local := localLibraryScope(ctx)
	if activity, ok := s.exp().(frontend.LibraryActivity); sec.Mixed && ok {
		latest, lerr := activity.LatestAdded(ctx, pr.User, plexDevice(pr), sec.IDString(), count+1)
		if lerr != nil {
			return hubSpec{}, lerr
		}
		items = make([]frontend.Title, 0, len(latest))
		for _, li := range latest {
			items = append(items, li.Title)
		}
		if len(items) > count {
			more = true
			items = items[:count]
		}
	} else if (local || isPluginKindSection(sec)) && s.exp() != nil {
		page, lerr := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), frontend.ItemQuery{
			Filter:  frontend.Filter{KnownAddedDate: !local, LocalFileAdded: local, SaferPlexRating: local && s.plexMetaOn()},
			Sort:    frontend.SortAdded,
			Desc:    true,
			Limit:   count + 1,
			NoTotal: true,
		})
		if lerr != nil {
			return hubSpec{}, lerr
		}
		items = page.Items
		if len(items) > count {
			more = true
			items = items[:count]
		}
	} else {
		recent := s.exp().NewRecent(frontend.RecentOptions{Visibility: s.sectionVisibility(ctx, sec), Unrestricted: func(u *frontend.User) bool { return !s.viewerRestricted(u) }})
		items, more, err = recent.Added(ctx, pr.User, sec.Type, count, func(ctx context.Context, q frontend.BrowseQuery) (frontend.Page, error) {
			q.Filter, _ = s.sectionBrowseScope(ctx, sec, pr.User, q.Filter)
			return s.catalogBrowse(ctx, q)
		})
		if err != nil {
			return hubSpec{}, err
		}
	}
	if len(skip) > 0 {
		items = slices.DeleteFunc(items, func(title frontend.Title) bool { return skip[title.Key] })
		if len(items) > shelf {
			items, more = items[:shelf], true
		}
	}
	id := strconv.Itoa(sec.ID)
	secCopy := sec
	hs := hubSpec{Hub: frontend.Hub{Title: "Recently Added in " + sec.Title, TitleMessage: rowtext.Template("Recently Added in {library}", "library", sec.Title), Type: sec.Type, Style: "shelf", Promoted: true, Items: items}, renderSec: &secCopy}
	if sec.Type == frontend.TypeShow {
		hs.ID, hs.Context, hs.Type = "tv.recentlyadded."+id, "hub.tv.recentlyadded", ""
		hs.key = "/hubs/home/recentlyAdded?type=2&sectionID=" + id
	} else if sec.Mixed {
		hs.ID, hs.Context, hs.Type = "movie.recentlyadded."+id, "hub.movie.recentlyadded", ""
		hs.key = "/library/sections/" + id + "/recentlyAdded"
	} else {
		hs.ID, hs.Context = "movie.recentlyadded."+id, "hub.movie.recentlyadded"
		hs.key = "/library/sections/" + id + "/all?sort=addedAt:desc"
	}
	hs.More = more
	return hs, nil
}

// parseSectionList parses "1,2" (contentDirectoryID).
func parseSectionList(s string) []int {
	var out []int
	for _, p := range strings.Split(s, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	return out
}

// hubInSections reports whether a hub's items belong to one of the sections.
func (s *Server) hubInSections(ctx context.Context, h frontend.Hub, ids []int) bool {
	if len(ids) == 0 {
		return true
	}
	for _, id := range ids {
		sec, ok := s.sectionByIDCtx(ctx, id)
		if !ok {
			continue
		}
		if h.Type == "" {
			if len(h.Items) == 0 {
				return true
			}
			if _, ok := frontend.SectionView(h, sec.Type); ok {
				return true
			}
			continue
		}
		if titleInSectionType(h.Type, sec.Type) {
			return true
		}
	}
	return false
}

func (s *Server) homeHubs(w http.ResponseWriter, r *http.Request, promotedOnly bool) {
	perftrace.CataloguePhase(r.Context(), "home_hubs")
	r = r.WithContext(s.exp().NoProviderWait(r.Context()))
	route := "hubs"
	if promotedOnly {
		route = "hubs/promoted"
	}
	s.serveHome(w, r, route, func(_ context.Context, r *http.Request) homeBuild { return s.buildHomeHubs(r, promotedOnly) })
}

func (s *Server) buildHomeHubs(r *http.Request, promotedOnly bool) homeBuild {
	perftrace.CataloguePhase(r.Context(), "home_candidates")
	q := r.URL.Query()
	if strings.TrimSpace(q.Get("contentDirectoryID")) != "" ||
		(q.Has("contentDirectoryID") || q.Has("pinnedContentDirectoryID")) &&
			designerHomeClient(FromContext(r.Context())) && s.designerPageActive() {
		return s.buildScopedHomeHubs(r, promotedOnly)
	}
	ctx := withStoredPolicy(r.Context())
	pr := FromContext(ctx)
	count := countParam(r, 12)
	composed := s.designerPageActive()
	suggestionSlots := s.pageUsesSuggestionSlots(ctx, pr, "home")
	candidateCount := count
	if suggestionSlots {
		candidateCount = max(count, frontend.MaxPageRows)
	}
	hc := s.hubContext(pr, 0)
	mc := hubContainer()
	var hubs []frontend.Hub
	outcome := homeComplete
	if s.recommender() != nil && wholeHome(ctx) {
		var err error
		hubs, err = s.recommendHome(ctx, pr, hc, s.saferFetchCount(pr.User, candidateCount))
		if err != nil {
			s.log.Warn("home hubs", "err", err)
		}
		outcome = homeRecommendationOutcome(err)
	}
	selection := selectHomeHubs(q)
	selected := selection.identifiers
	if source, ok := s.recommender().(collectionCardHubSource); ok && wholeHome(ctx) {
		if part, done, ok := homePart(ctx); ok {
			if cards := source.CollectionCardHubs(part, pr.User, hc, count); done() {
				hubs = append(hubs, cards...)
			}
		}
	}
	excludeContinue := metadataOptionOn(q.Get("excludeContinueWatching"))
	nativeContinue := promotedOnly && plexSplitContinueTV(pr)
	promoteContinue := composed && !nativeContinue && s.movedHomeContinue(ctx, pr)
	candidateSelection := selected
	if composed {
		candidateSelection = nil
	}
	// A hidden progress row still claims its Designer slot, as on scoped Home.
	includeContinue := (!excludeContinue || composed) && homeWants(ctx, "home.continue") && s.homeContinueEnabled(ctx, pr)
	progress := s.homeProgressSpecs(ctx, pr, candidateSelection, includeContinue, count)
	var discovery []frontend.Hub
	if wholeHome(ctx) {
		if part, done, ok := homePart(ctx); ok {
			if specs := s.discoveryHubs(part, pr, count); done() {
				for _, spec := range specs {
					discovery = append(discovery, spec.Hub)
				}
			}
		}
	}

	var candidates []frontend.Title
	specs := make([]hubSpec, 0, len(hubs)+len(discovery))
	filterPromoted := promotedOnly && !composed
	for _, hub := range hubs {
		if hub.ID != "home.ondeck" && frontend.HomePurpose(hub) != "continue" && (!filterPromoted || hub.Promoted) {
			specs = append(specs, hubSpec{Hub: hub})
			candidates = append(candidates, hubCandidates(hub)...)
		}
	}
	for _, hub := range discovery {
		specs = append(specs, hubSpec{Hub: hub})
		candidates = append(candidates, hubCandidates(hub)...)
	}
	for _, spec := range progress {
		if !spec.membershipChecked {
			candidates = append(candidates, spec.Items...)
		}
	}
	ctx = s.preloadHomeRowFacts(ctx, pr, candidates)
	pages := make([]hubRender, len(progress)+len(specs))
	places := make([]homePagePlace, 0, len(pages))
	ids := make([]string, 0, len(specs))
	vis := s.visibilityCtx(ctx)
	for range progress {
		places = append(places, homePagePlace{"home.continue", -1, "home.continue"})
	}
	for i, spec := range specs {
		places = append(places, homePagePlace{strconv.Itoa(i), i, spec.ID})
		ids = append(ids, spec.ID)
	}
	prepare := func(ctx context.Context, i int) hubRender {
		if i < len(progress) {
			return s.prepareHomeHub(ctx, pr, progress[i], hubCtx{}, vis)
		}
		spec := specs[i-len(progress)]
		// Retain collection membership for continuation and render the
		// candidate window that Home or the Designer needs.
		window := hubCtx{}
		if spec.Key != 0 {
			window.visible = candidateCount
		}
		return s.prepareHomeHub(ctx, pr, spec, window, vis)
	}
	perftrace.CataloguePhase(ctx, "home_render")
	var playlist model.Hub
	var hasPlaylist bool
	var live []model.Hub
	assemble := func(paintedRows []model.Hub) homeBuild {
		hubs := slices.Clone(hubs)
		mc := *mc
		painted := make(map[string][]model.Hub, len(ids))
		layoutTitles := make(map[string][]frontend.Title, len(pages))
		for i, page := range pages {
			row := paintedRows[i]
			if row.HubIdentifier != "" {
				if _, found := layoutTitles[row.HubIdentifier]; !found {
					layoutTitles[row.HubIdentifier] = page.titles
				}
			}
		}
		for i, id := range ids {
			painted[id] = append(painted[id], paintedRows[len(progress)+i])
		}
		hubs, ondeckHub := s.placeHomeOnDeck(ctx, pr, hc, hubs, candidateSelection, progress, paintedRows[:len(progress)])

		assembly := frontend.HomeAssembly[model.Hub]{
			Render: func(hub frontend.Hub) model.Hub {
				if hub.ID == "home.ondeck" && ondeckHub != nil {
					return *ondeckHub
				}
				rows := painted[hub.ID]
				painted[hub.ID] = rows[1:]
				return rows[0]
			},
			Identity: func(row model.Hub) string { return row.HubIdentifier },
			Report: func(row model.Hub) (frontend.Hub, frontend.NeutralHomeRow) {
				if suggestionSlots {
					return paintedLayoutFacts(row, layoutTitles[row.HubIdentifier])
				}
				return homeLayoutFacts(row)
			},
			InLibraries: func(frontend.Hub) bool { return true },
			Continue: func() (frontend.Hub, model.Hub) {
				if len(progress) == 0 {
					return frontend.Hub{}, model.Hub{}
				}
				return progress[0].Hub, paintedRows[0]
			},
			Playlists: func() (model.Hub, bool) {
				return playlist, hasPlaylist
			},
			Discovery: func() []frontend.Hub { return discovery },
			LiveRows:  func() []model.Hub { return live },
			Keep:      func(row model.Hub) bool { return candidateSelection == nil || candidateSelection[row.HubIdentifier] },
			Layout: func(rows []model.Hub, hubs []frontend.Hub, neutral []frontend.NeutralHomeRow) []model.Hub {
				return s.arrangeHomeRows(ctx, pr, hc, "home", rows, hubs, neutral)
			},
		}
		rows, served := assembly.Rows(hubs, includeContinue, filterPromoted, true, frontend.HomePurpose)
		if excludeContinue && composed {
			rows = slices.DeleteFunc(rows, func(row model.Hub) bool {
				return row.HubIdentifier == "home.ondeck" || (!promoteContinue && row.HubIdentifier == "home.continue")
			})
			if !promoteContinue {
				delete(served, "home.continue")
			}
			delete(served, "home.ondeck")
		}
		mc.Hub = stableHomeHubs(pr, rows)
		if composed {
			for i := range mc.Hub {
				mc.Hub[i] = scopedHomeStyle(mc.Hub[i])
				if promotedOnly {
					mc.Hub[i].Promoted = model.Ptr(true)
				}
			}
			if promoteContinue {
				projectMovedHomeRows(mc.Hub, served)
			}
		} else {
			mc.Hub = heroReadyHomeHubs(mc.Hub)
		}
		if nativeContinue {
			mc.Hub = removePromotedHomeContinue(mc.Hub, served)
		}
		finalizeHomeHubs(pr, &mc, count, func(row model.Hub) bool {
			return selection.keep(row.HubIdentifier)
		})
		return homeBuild{mc: &mc, served: served, outcome: outcome}
	}
	paintedRows := s.paintHomeRows(ctx, pr, 0, pages, homeRowGroups(ctx, places), prepare)
	if wholeHome(ctx) {
		playlist, hasPlaylist = s.playlistsHomePart(ctx, pr, count)
	}
	if homeWants(ctx, liveRowsID) {
		var err error
		if live, err = s.liveHomePart(ctx, r, count); err != nil {
			return homeBuild{mc: mc, err: err}
		}
	}
	return assemble(paintedRows)
}

// hubCandidates lists the cards a shelf selects from: its published
// membership when a preview was cut from it.
func hubCandidates(hub frontend.Hub) []frontend.Title {
	if hub.PublishedItems != nil {
		return hub.PublishedItems
	}
	return hub.Items
}

// Empty recommendation publications are valid. Their next revision
// invalidates the screen when new data is committed.
func homeRecommendationOutcome(err error) homeOutcome {
	if err != nil {
		return homeFailed
	}
	return homeComplete
}

// hubContext is the personalization context of a hubs request: the
// device class from the client's X-Plex-* headers, and the daypart and
// weekend flag in server local time.
func (s *Server) hubContext(pr *Request, section int) frontend.HubContext {
	hc := frontend.NewHubContext(s.now().Local(), pr.Product, pr.Platform, pr.Device)
	hc.SectionID = section
	hc.ClientID = pr.ClientID
	hc.SessionID = pr.SessionID
	hc.Language = pr.Language
	return hc
}

// recommendHome asks for Home rows, with the request context when the
// recommender adapts to it.
func (s *Server) recommendHome(ctx context.Context, pr *Request, hc frontend.HubContext, count int) ([]frontend.Hub, error) {
	return (s.exp().NewHomeSelection(frontend.HomeSelectionOptions{Source: s.recommender(), Visibility: s.visibilityCtx(ctx), Restricted: s.viewerRestricted(pr.User)})).Rows(ctx, pr.User, hc, "", count)
}

func (s *Server) recommendSection(ctx context.Context, pr *Request, t frontend.MediaType, hc frontend.HubContext, count int) ([]frontend.Hub, error) {
	return (s.exp().NewHomeSelection(frontend.HomeSelectionOptions{Source: s.recommender(), Visibility: s.visibilityCtx(ctx), Restricted: s.viewerRestricted(pr.User)})).Rows(ctx, pr.User, hc, t, count)
}

func (s *Server) recommendSectionFor(ctx context.Context, pr *Request, sec Section, hc frontend.HubContext, count int) ([]frontend.Hub, error) {
	return (s.exp().NewHomeSelection(frontend.HomeSelectionOptions{Source: s.recommender(), Visibility: s.sectionVisibility(ctx, sec), Restricted: s.viewerRestricted(pr.User)})).Rows(ctx, pr.User, hc, sec.Type, count)
}

// warmBrowseLink opens at most one already-visible playable after the hub
// response is written: the viewer's own Continue Watching / On Deck item,
// never a recommendation nobody chose. It only resolves and opens the
// cached/debrid link (no opening prefetch), and Prewarm's existing per-user
// / rate budgets still apply.
func (s *Server) warmBrowseLink(ctx context.Context, pr *Request, rows []model.Hub) {
	if pr == nil || pr.User == nil || libraryToolClient(pr) {
		return
	}
	pw, ok := s.playback().(frontend.Prewarmer)
	if !ok {
		return
	}
	key, ok := firstBrowseWarmKey(rows)
	if !ok {
		return
	}
	pw.Prewarm(frontend.DetachQueryStats(context.WithoutCancel(ctx)), pr.User, key, s.clientCaps(pr), frontend.PrewarmOptions{Reason: frontend.PrewarmBrowse})
}

// firstBrowseWarmKey is the first movie or episode in a row of the viewer's
// own progress (Continue Watching, a section's in-progress row or On Deck).
// Rows of recommendations, trending or anything else are never warmed: each
// warm-up searches the indexers for a title the viewer may never play.
func firstBrowseWarmKey(rows []model.Hub) (frontend.RatingKey, bool) {
	ownProgress := func(id string) bool {
		id = strings.ToLower(id)
		return strings.Contains(id, "continue") || strings.Contains(id, "inprogress") || strings.Contains(id, "ondeck")
	}
	for _, row := range rows {
		if !ownProgress(row.HubIdentifier) && !ownProgress(row.Context) {
			continue
		}
		for _, md := range row.Metadata {
			if md.Type != "" && md.Type != "movie" && md.Type != "episode" {
				continue
			}
			k, err := frontend.ParseRatingKey(md.RatingKey)
			if err != nil || !isPlayableKey(k) {
				continue
			}
			return k, true
		}
	}
	return 0, false
}

func (s *Server) playlistsHubProjection(ctx context.Context, pr *Request, count int) (model.Hub, frontend.Row, bool) {
	return s.readPlaylistsHubProjection(ctx, pr, count)
}

func (s *Server) readPlaylistsHubProjection(ctx context.Context, pr *Request, count int) (model.Hub, frontend.Row, bool) {
	if pr.User == nil || s.playlists() == nil {
		return model.Hub{}, frontend.Row{}, false
	}
	if items, cards, more, indexed := s.homePlaylistCards(ctx, pr, Section{}, count); indexed {
		h := model.Hub{Key: "/playlists/all?type=15&sort=lastViewedAt:desc&playlistType=video,audio",
			Title: rowtext.Label("Recent Playlists").Render(pr.RowLocale, "Recent Playlists"), Type: "playlist",
			HubIdentifier: "home.playlists", Context: "hub.home.playlists", More: more, Style: "shelf",
			Promoted: model.Ptr(true), Metadata: items, Size: len(items)}
		row := frontend.Row{ID: h.HubIdentifier, Title: "Recent Playlists", Purpose: frontend.RowPurpose("playlist"), Style: "shelf", Promoted: true, More: more}
		keys := make([]string, 0, len(items))
		for _, item := range items {
			keys = append(keys, item.RatingKey)
		}
		for _, card := range cards {
			p := card.Playlist
			row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryPlaylist, Playlist: &p})
		}
		h.HubKey = "/library/metadata/" + strings.Join(keys, ",")
		return h, row, len(items) > 0
	}
	type playlistHeaderReader interface {
		ListHeaders(context.Context, int64) ([]frontend.Playlist, error)
		LoadPlaylistMembers(context.Context, int64, []frontend.Playlist) ([]frontend.Playlist, error)
	}
	reader, pageFirst := s.playlists().(playlistHeaderReader)
	var pls []frontend.Playlist
	var err error
	if pageFirst {
		pls, err = reader.ListHeaders(ctx, pr.User.ID)
	} else {
		pls, err = s.playlists().List(ctx, pr.User.ID)
	}
	if err != nil {
		responseexpiry.Note(ctx, s.now())
		return model.Hub{}, frontend.Row{}, false
	}
	owned := pls[:0:0]
	plKeys := make([]frontend.RatingKey, 0, len(pls))
	for _, pl := range pls {
		if pl.UserID == pr.User.ID {
			owned = append(owned, pl)
			plKeys = append(plKeys, pl.Key)
		}
	}
	var states map[frontend.RatingKey]frontend.WatchStatus
	if s.state() != nil && len(plKeys) > 0 {
		states, _ = s.state().GetMany(ctx, pr.User.ID, plKeys)
	}
	pls = owned
	sort.SliceStable(pls, func(i, j int) bool {
		iv, iok := states[pls[i].Key]
		jv, jok := states[pls[j].Key]
		return playlistLastViewed(pls[i], iv, iok) > playlistLastViewed(pls[j], jv, jok)
	})
	more := len(pls) > count
	if more {
		pls = pls[:count]
	}
	if pageFirst && len(pls) > 0 {
		pls, err = reader.LoadPlaylistMembers(ctx, pr.User.ID, pls)
		if err != nil {
			responseexpiry.Note(ctx, s.now())
			return model.Hub{}, frontend.Row{}, false
		}
	}
	if len(pls) == 0 {
		return model.Hub{}, frontend.Row{}, false
	}
	h := model.Hub{
		Key:           "/playlists/all?type=15&sort=lastViewedAt:desc&playlistType=video,audio",
		Title:         rowtext.Label("Recent Playlists").Render(pr.RowLocale, "Recent Playlists"),
		Type:          "playlist",
		HubIdentifier: "home.playlists",
		Context:       "hub.home.playlists",
		More:          more,
		Style:         "shelf",
		Promoted:      model.Ptr(true),
	}
	row := frontend.Row{ID: "home.playlists", Title: "Recent Playlists", Purpose: frontend.RowPurpose("playlist"), Style: "shelf", Promoted: true, More: more}
	var memberKeys []frontend.RatingKey
	for _, pl := range pls {
		memberKeys = append(memberKeys, pl.Items...)
	}
	known := s.playlistRuntimeRows(ctx, memberKeys)
	tracks := s.playlistTrackKeys(ctx, memberKeys)
	keys := make([]string, 0, len(pls))
	for i := range pls {
		pl := &pls[i]
		st, hasState := states[pl.Key]
		playlistType := playlistMembershipType(pl.Items, tracks)
		if smartAudioSection(pl.SmartURI) != 0 {
			playlistType = "audio"
		}
		h.Metadata = append(h.Metadata, s.playlistListingMetadataWithState(ctx, pl, playlistType, st, hasState, known))
		if pls[i].UserID == pr.User.ID {
			p := pls[i]
			p.Items = nil
			row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryPlaylist, Playlist: &p})
		}
		keys = append(keys, pls[i].Key.String())
	}
	h.Size = len(h.Metadata)
	h.HubKey = "/library/metadata/" + strings.Join(keys, ",")
	return h, row, true
}

func (s *Server) handleHubs(w http.ResponseWriter, r *http.Request)         { s.homeHubs(w, r, false) }
func (s *Server) handlePromotedHubs(w http.ResponseWriter, r *http.Request) { s.homeHubs(w, r, true) }

func (s *Server) homeContinueEnabled(ctx context.Context, pr *Request) bool {
	layout, ok := s.recommender().(frontend.HomeRowLayoutGate)
	return !ok || layout.HomeRowEnabled(ctx, pr.User, s.hubContext(pr, 0), "home.continue")
}

func (s *Server) handleContinueWatching(w http.ResponseWriter, r *http.Request) {
	// Keep the stored titles selected by the resume and On Deck batches
	// available to admission and rendering even if the shared cache advances.
	r = r.WithContext(frontend.WithSearchMemo(r.Context()))
	ctx := withStoredPolicy(r.Context())
	pr := FromContext(ctx)
	if !s.homeContinueEnabled(ctx, pr) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	mc := hubContainer()
	sec := Section{}
	raw := s.homeContinueDirectory(r, pr)
	q := r.URL.Query()
	if !plexSplitContinueTV(pr) && homeContinueRequest(pr, q) && s.movedHomeContinue(ctx, pr) {
		s.write(w, r, mc)
		return
	}
	if raw != "" {
		var allowed []Section
		seen := map[int]bool{}
		for _, id := range parseSectionList(raw) {
			if candidate, ok := s.sectionByIDCtx(ctx, id); ok && !seen[id] && s.canSeeSectionCtx(ctx, pr.User, id) {
				allowed = append(allowed, candidate)
				seen[id] = true
			}
		}
		if len(allowed) == 0 {
			if len(parseSectionList(raw)) > 0 {
				mc.Hub = []model.Hub{s.renderHub(ctx, pr, hubSpec{Hub: frontend.Hub{ID: "continueWatching", Title: "Continue Watching", TitleMessage: rowtext.Label("Continue Watching")}}, hubCtx{})}
				mc.Size = 1
				s.write(w, r, mc)
			} else {
				writeHTTPError(w, http.StatusNotFound)
			}
			return
		}
		if len(allowed) == 1 {
			sec = allowed[0]
		}
	}
	// It is the first row the app shows, and has a page of its own: kept, checked and
	// built like the rest of Home.
	s.serveHome(w, r, continueHomeRoute, func(ctx context.Context, r *http.Request) homeBuild {
		ctx, pr := withStoredPolicy(ctx), FromContext(ctx)
		if sec.ID != 0 {
			ctx = withPreferredSections(s.withSectionVisibilityScope(ctx, sec, pr.User), sec.ID)
		}
		spec := s.continueHub(ctx, pr, cwGlobal, sec, countParam(r, 20))
		hc, vis := s.hubVisibility(ctx, spec, hubCtx{})
		page := s.prepareHub(ctx, pr, spec, hc, vis)
		mc := hubContainer()
		mc.Hub, mc.Size = s.paintHubPages(ctx, pr, []hubRender{page}), 1
		return homeBuild{mc: mc}
	})
}

const continueHomeRoute = "hubs/continueWatching"

// Home clients can request resume separately from promoted rows. The row then
// covers every library the viewer can open, so pins do not narrow it.
func (s *Server) homeContinueDirectory(r *http.Request, pr *Request) string {
	q := r.URL.Query()
	if designerHomeClient(pr) && s.designerPageActive() && homeContinueRequest(pr, q) {
		return ""
	}
	return q.Get("contentDirectoryID")
}

func (s *Server) continueWatchingItems(v cwVariant) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.handleContinueWatchingItems(w, r, v)
	}
}

// handleContinueWatchingItems is the flat item list used to refresh
// Continue Watching shelves.
func (s *Server) handleContinueWatchingItems(w http.ResponseWriter, r *http.Request, v cwVariant) {
	r = r.WithContext(frontend.WithSearchMemo(r.Context()))
	ctx := withStoredPolicy(r.Context())
	pr := FromContext(ctx)
	if pm4kClient(pr) {
		// PM4K refreshes all visible rows together. Use the same local
		// metadata policy as the initial Home request.
		ctx = s.exp().NoProviderWait(ctx)
	}
	raw := r.URL.Query().Get("contentDirectoryID")
	if v != cwSection {
		raw = s.homeContinueDirectory(r, pr)
	}
	if raw != "" && len(parseSectionList(raw)) == 0 {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	var sec Section
	if chi.URLParam(r, "section") != "" {
		var ok bool
		if sec, ok = s.sectionParam(w, r); !ok {
			return
		}
		if sec.ID == catchUpSectionID {
			s.catchUpContinueItems(w, r, sec)
			return
		}
	}
	if v != cwSection && !s.homeContinueEnabled(ctx, pr) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	// A shelf refresh needs the total, not just the visible page. Plex Web
	// treats a missing totalSize as zero and removes the entire row.
	// Keep the existing bounded 200-item resume window, then page it.
	var ids []int
	if v != cwSection {
		ids = s.allowedSectionIDs(r.Context(), pr.User, parseSectionList(raw))
		if len(ids) == 1 {
			if candidate, ok := s.sectionByIDCtx(ctx, ids[0]); ok && isKindSection(candidate) && isVideoSection(candidate) {
				sec = candidate
			}
		}
	}
	if sec.ID != 0 {
		ctx = s.withSectionVisibilityScope(ctx, sec, pr.User)
	}
	var hs hubSpec
	if v == cwGlobal {
		if raw == "" {
			ids = nil
		} else {
			ctx = withPreferredSections(ctx, ids...)
		}
		hs = s.readGlobalContinueHub(ctx, pr, sec, ids, plexOnDeckLimit)
	} else {
		hs = s.continueHub(ctx, pr, v, sec, 200)
		if raw != "" && v != cwSection {
			ctx = withPreferredSections(ctx, ids...)
			hs.Items = s.continueDirectoryItems(ctx, hs.Items, ids)
		}
	}
	mc := hubContainer()
	opts := renderOpts{media: true, state: hs.state, detailEpisodes: !hs.plain, membershipChecked: hs.membershipChecked, progress: hs.progress}
	if isKindSection(sec) && isVideoSection(sec) {
		vis := s.sectionVisibility(ctx, sec)
		opts.vis, opts.section = &vis, &sec
	}
	items := hs.Items
	if !opts.membershipChecked {
		items = s.hubPageTitles(ctx, pr, items, &opts)
	} else {
		opts.listRender = len(items) > 1
	}
	total := len(items)
	start := min(max(pr.Start, 0), total)
	count := countParam(r, 50)
	if pr.HasPage && pr.Size >= 0 {
		count = min(pr.Size, 200)
	}
	end := start + min(count, total-start)
	ctx = reqmemo.WithPageSnapshot(ctx)
	mc.Metadata = s.renderTitles(ctx, pr, items[start:end], opts)
	if hs.included {
		stampIncluded(mc.Metadata)
	}
	if r.URL.Query().Get("includeMeta") == "1" {
		mc.Meta = &model.Meta{}
		for _, section := range s.userSectionsCtx(ctx, pr.User) {
			mc.Meta.Type = append(mc.Meta.Type, s.metaType(section, section.Type, ""))
		}
	}
	mc.Size = len(mc.Metadata)
	if v != cwSection || pr.HasPage {
		mc.SetPage(start, total)
	}
	s.write(w, r, mc)
}

// Select page membership before decorating the titles.
func (s *Server) hubPageTitles(ctx context.Context, pr *Request, items []frontend.Title, opts *renderOpts) []frontend.Title {
	opts.listRender = len(items) > 1
	opts.membershipChecked = true
	ctx = withStoredPolicy(ctx)
	vis := s.visibilityCtx(ctx)
	if opts.vis != nil {
		vis = *opts.vis
	}
	ctx = s.withSeriesRows(ctx, pr.User, items)
	if opts.progress {
		ctx = prepareProgressVisibility(ctx, frontend.Visibility{Policy: vis.Policy}, pr.User, items)
	}
	return s.openableTitlesWith(ctx, vis, pr.User, items, opts.availabilityInSQL || shelfContainsAll(ctx, items))
}

// handleHubItems is /hubs/items?identifier=...: one hub with more items.
func (s *Server) handleHubItems(w http.ResponseWriter, r *http.Request) {
	var pending atomic.Bool
	ctx := frontend.WithHomeSourceReporter(r.Context(), s.getHost().ReportHomeSourceFailure)
	ctx = frontend.WithHomeWorkPending(ctx, func() { pending.Store(true) })
	var posterRatings *posterRatingPage
	if r.Method == http.MethodGet {
		ctx, posterRatings = s.withPosterRatingPage(ctx)
	}
	r = r.WithContext(ctx)
	pr := FromContext(ctx)
	q := r.URL.Query()
	id := ""
	if raw, ok := strings.CutPrefix(r.URL.EscapedPath(), "/hubs/items/"); ok {
		if unescaped, err := url.PathUnescape(raw); err == nil {
			id = unescaped
		} else {
			id = raw
		}
	}
	if id == "" {
		id = q.Get("identifier")
		if strings.HasPrefix(r.URL.Path, "/library/metadata/") {
			id = q.Get("etherHub")
		}
	}
	if pm4kClient(pr) || q.Get("metadataID") == "" && !strings.HasPrefix(rowHubID(id), "plugin:") {
		// Home fan-out uses stored titles while provider refreshes run
		// behind the response. Keep detail and plugin request policies.
		ctx = withStoredPolicy(s.exp().NoProviderWait(ctx))
	}
	if id == movedContinueHubID {
		s.handleContinueWatchingItems(w, r.WithContext(ctx), cwHome)
		return
	}
	count := countParam(r, 50)
	if pr.HasPage {
		// Assembly assigns candidates across rows based on the requested count.
		// Every page must therefore use the same bounded assembly window.
		count = 200
	}
	mc := hubContainer()
	if s.writeCollectionCardPage(w, r, pr, id) {
		return
	}
	rawDir := strings.TrimSpace(q.Get("contentDirectoryID"))
	sections := parseSectionList(rawDir)
	if rawDir != "" {
		sections = s.allowedSectionIDs(r.Context(), pr.User, sections)
	}
	if len(sections) == 1 && strings.HasPrefix(rowHubID(id), "movie.toprated.genre.") {
		ctx = frontend.WithoutHomeAvailabilityRevision(ctx)
	}
	var ranked bool
	var total int
	if (rawDir == "" || len(sections) > 0) && id != "" {
		optional := q.Get("metadataID") != "" && rowHubID(id) != "tv.upnext"
		lookupCtx, lookupRequest := ctx, pr
		cancelLookup := func() {}
		if optional {
			lookupCtx, cancelLookup = frontend.WithDetailEnrichment(ctx)
			lookupCtx, lookupRequest = withOptionalDetailRequest(lookupCtx, pr)
		}
		var hs hubSpec
		var ok bool
		var err error
		native := rowHubID(id)
		switch {
		case strings.HasPrefix(native, "movie.recentlyviewed."), strings.HasPrefix(native, "tv.recentlyviewed."):
			hs, ok, err = s.recentHubPage(lookupCtx, lookupRequest, id, sections, count, true)
		case strings.HasPrefix(native, "movie.recentlyadded."), strings.HasPrefix(native, "tv.recentlyadded."):
			hs, ok, err = s.recentHubPage(lookupCtx, lookupRequest, id, sections, count, false)
		default:
			revision := cmp.Or(q.Get(shelfGenerationParam), q.Get(publishedHubRevisionParam))
			hs, ok, err = s.resolvePublishedHub(lookupCtx, lookupRequest, id, revision, q.Get("metadataID"), sections, true)
		}
		cancelLookup()
		if err != nil {
			writePluginShelfError(w, err)
			return
		}
		if ok && ctx.Err() == nil {
			if optional {
				var cancelRender context.CancelFunc
				ctx, cancelRender = frontend.WithDetailEnrichment(ctx)
				ctx, pr = withOptionalDetailRequest(ctx, pr)
				defer cancelRender()
			}
			hc := hubCtx{pageItems: true}
			if len(sections) == 1 {
				hc.section = sections[0]
			}
			if k, err := frontend.ParseRatingKey(q.Get("metadataID")); err == nil {
				hc.related = k
			} else {
				hc.related = hs.publishedParent
			}
			hc, vis := s.hubVisibility(ctx, hs, hc)
			prepared := s.prepareHub(ctx, pr, hs, hc, vis)
			mh := s.paintHubPages(ctx, pr, []hubRender{prepared})[0]
			if strings.HasPrefix(rowHubID(id), "plugin:") && ctx.Err() != nil {
				writePluginShelfError(w, ctx.Err())
				return
			}
			if hs.uncacheablePluginShelf {
				w.Header().Set("Cache-Control", "no-store")
			}
			if ctx.Err() == nil && pr.versionErr == nil {
				total = prepared.total
				mc.Metadata = mh.Metadata
			}
			ranked = mh.RankedTop10
			if override, ok := s.hubPresentationFor(ctx, pr, hc.section, id); ok {
				ranked = override.ranked
				if override.hideEpisodeCount && !q.Has(episodeCountShelfParam) {
					mc.Metadata = withoutRowEpisodeCounts(mc.Metadata)
				}
			}
		}
	}
	start, _ := pr.window(total)
	if pending.Load() {
		w.Header().Set("Cache-Control", "no-store")
	}
	mc.Size = len(mc.Metadata)
	mc.SetPage(start, total)
	if shelfRanked(q, ranked) {
		paintRankedCollection(pr, mc, start, q.Get(wideShelfParam) == "1")
	}
	s.log.Debug("shelf items rendered", "id", id, "user", pr.User.ID, "start", pr.Start, "requested", pr.Size, "size", mc.Size, "total", total)
	if s.writeStatus(w, r, http.StatusOK, mc) {
		posterRatings.submit(mc.Metadata)
	}
}

func pluginShelfErrorStatus(err error) int {
	switch {
	case errors.Is(err, context.Canceled):
		return http.StatusRequestTimeout
	case errors.Is(err, frontend.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, frontend.ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, frontend.ErrUnauthorized):
		return http.StatusUnauthorized
	default:
		return http.StatusServiceUnavailable
	}
}

func writePluginShelfError(w http.ResponseWriter, err error) {
	status := pluginShelfErrorStatus(err)
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	writeHTTPError(w, status)
}

// recentHubPage selects an indexed page and leaves its wire projection to
// prepareHub, including the normal episode detail and row presentation flags.
func (s *Server) recentHubPage(ctx context.Context, pr *Request, id string, sections []int, count int, watched bool) (hubSpec, bool, error) {
	sec, ok := s.sectionFromHubID(ctx, rowHubID(id))
	if !ok || (len(sections) > 0 && !containsInt(sections, sec.ID)) || !s.canSeeSectionCtx(ctx, pr.User, sec.ID) {
		return hubSpec{}, false, nil
	}
	ctx = s.withSectionVisibilityScope(frontend.WithPublishedAvailability(frontend.WithExactListingTotal(ctx)), sec, pr.User)
	request := *pr
	if !request.HasPage {
		request.HasPage, request.Start, request.Size = true, 0, count
	}
	kind := sec.Type
	var page frontend.Page
	var err error
	switch {
	case watched:
		if kind == frontend.TypeShow {
			kind = frontend.TypeEpisode
		}
		br, _ := s.recentlyWatchedBrowse(ctx, &request, sec, kind)
		page.Items, page.Total, _, err = s.browse(ctx, &request, br)
	case sec.Mixed && sec.PluginID == "":
		reader, ok := s.exp().(frontend.MixedRecentlyAddedPager)
		if !ok {
			return hubSpec{}, false, frontend.ErrNotAvailable
		}
		offset, size := request.pageOf(0)
		page, err = reader.MixedRecentlyAddedPage(ctx, pr.User, plexDevice(pr), sec.IDString(), offset, size)
	case isKindSection(sec):
		br, _ := s.sectionBrowseRequest(ctx, sec, kind, pr.User, nil, "", "recentlyAdded")
		if br.policyErr != nil {
			return hubSpec{}, false, br.policyErr
		}
		query, _, size := s.browseItemQuery(&request, br)
		_, local := localLibraryScope(ctx)
		query.Filter.LocalFileAdded = local
		query.Filter.SaferPlexRating = s.plexMetaOn()
		if !br.none {
			page, err = s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), query)
		}
		if size == 0 {
			page.Items = nil
		}
	default:
		br, _ := s.sectionBrowseRequest(ctx, sec, kind, pr.User, nil, "", "recentlyAdded")
		br.q.Filter, _ = s.sectionBrowseScope(ctx, sec, pr.User, br.q.Filter)
		page.Items, page.Total, _, err = s.browse(ctx, &request, br)
	}
	if err != nil {
		return hubSpec{}, false, err
	}
	return hubSpec{Hub: frontend.Hub{ID: id, Type: kind, Items: page.Items},
		renderSec: &sec, listingTotal: &page.Total}, true, nil
}

const hubPublishedWindow = 200

func (s *Server) currentHubPage(ctx context.Context, pr *Request, id string, sections []int, metadataID string, paging bool) (hubSpec, bool, error) {
	hs, ok, err := s.findHub(ctx, pr, id, sections, metadataID, hubPublishedWindow)
	if err != nil || !ok {
		return hubSpec{}, false, err
	}
	hc := hubCtx{pageItems: true}
	if len(sections) == 1 {
		hc.section = sections[0]
	}
	hc.related, _ = frontend.ParseRatingKey(metadataID)
	hc, vis := s.hubVisibility(ctx, hs, hc)
	if hc.renderSec != nil {
		ctx = s.withSectionVisibilityScope(ctx, *hc.renderSec, pr.User)
	}
	hs.ID, hs.renderSec = id, hc.renderSec
	items := hs.Items
	if hs.PublishedItems != nil {
		items = hs.PublishedItems
	}
	if frontend.IsWatchlistHub(rowHubID(id)) {
		ctx = withShelfMembers(ctx, items)
	}
	// Use the screen's row selection on an unpaged copy, then apply the
	// request window to that same membership. Page mode never stages a cut.
	unpaged := *pr
	unpaged.HasPage = false
	hs.Items = items
	page := s.prepareHub(ctx, &unpaged, hs, hc, vis)
	hs.Items, hs.membershipChecked = page.titles, true
	hs.publishedParent = hc.related
	if !hs.uncacheablePluginShelf && s.runtimeDB() == nil {
		// Legacy bare identifiers can reuse a local cut on a server without
		// a shelf store. Generation requests always use the shelf cache.
		hs.publishedMembership = true
		if scope, ok := s.shelfAuthorizationScope(ctx, pr); ok {
			s.storeEmittedHub(ctx, scope+"|"+id, hs, hc)
		}
	}
	return s.pageLocalPublishedHub(ctx, pr, emittedHub{spec: hs, section: hc.section, related: hc.related}, hc.related, sections, paging)
}

// sectionFromHubID parses the trailing section id of "movie.inprogress.1".
func (s *Server) sectionFromHubID(ctx context.Context, id string) (Section, bool) {
	i := strings.LastIndexByte(id, '.')
	if i < 0 {
		return Section{}, false
	}
	n, err := strconv.Atoi(id[i+1:])
	if err != nil {
		return Section{}, false
	}
	return s.sectionByIDCtx(ctx, n)
}

func (s *Server) findHub(ctx context.Context, pr *Request, id string, sections []int, metadataID string, count int) (hubSpec, bool, error) {
	// A library block's hub id is <rowID>@<lib>; Plex's own rows resolve by row id.
	native := rowHubID(id)
	switch {
	case native == "tv.upnext":
		k, err := frontend.ParseRatingKey(metadataID)
		if err != nil || !s.relatedSourceVisible(ctx, pr, k) {
			return hubSpec{}, false, nil
		}
		h, ok := s.upNextHub(ctx, pr, k)
		return h, ok, nil
	case native == "home.continue" || native == "continueWatching":
		if !s.homeContinueEnabled(ctx, pr) {
			return hubSpec{}, false, nil
		}
		variant := cwGlobal
		if native == "home.continue" {
			variant = cwHome
		}
		return s.continueHub(ctx, pr, variant, Section{}, count), true, nil
	case strings.HasPrefix(native, "movie.inprogress.") || strings.HasPrefix(native, "tv.inprogress."):
		if sec, ok := s.sectionFromHubID(ctx, native); ok && s.canSeeSectionCtx(ctx, pr.User, sec.ID) {
			ctx = s.withSectionVisibilityScope(ctx, sec, pr.User)
			return s.continueHub(ctx, pr, cwSection, sec, count), true, nil
		}
		return hubSpec{}, false, nil
	case strings.HasPrefix(native, "movie.recentlyviewed.") || strings.HasPrefix(native, "tv.recentlyviewed."):
		if sec, ok := s.sectionFromHubID(ctx, native); ok && s.canSeeSectionCtx(ctx, pr.User, sec.ID) {
			ctx = s.withSectionVisibilityScope(ctx, sec, pr.User)
			if hs, err := s.recentlyWatchedHub(ctx, pr, sec, count); err == nil {
				return hs, true, nil
			}
		}
		return hubSpec{}, false, nil
	case strings.HasPrefix(native, "movie.recentlyadded.") || strings.HasPrefix(native, "tv.recentlyadded."):
		if sec, ok := s.sectionFromHubID(ctx, native); ok && s.canSeeSectionCtx(ctx, pr.User, sec.ID) {
			ctx = s.withSectionVisibilityScope(ctx, sec, pr.User)
			if hs, err := s.recentlyAddedHub(ctx, pr, sec, count, nil); err == nil {
				return hs, true, nil
			}
		}
		return hubSpec{}, false, nil
	}
	section := 0
	if len(sections) == 1 {
		section = sections[0]
	}
	var pluginSec *Section
	if prefix, ok := strings.CutPrefix(native, "plugin:"); ok {
		viewID, _, hasRow := strings.Cut(prefix, ":")
		if pluginSection, err := strconv.Atoi(viewID); hasRow && err == nil {
			sec, ok := s.sectionByIDCtx(ctx, pluginSection)
			if !ok || !isPluginKindSection(sec) || !s.canSeeSectionCtx(ctx, pr.User, sec.ID) || len(sections) > 0 && !containsInt(sections, sec.ID) {
				return hubSpec{}, false, nil
			}
			pluginSec = &sec
		}
	}
	candidates := candidateHubIDs(id)
	if pluginSec != nil {
		return s.findPluginHub(ctx, pr, *pluginSec, id, candidates, count)
	}
	var discoverySection Section
	if len(sections) == 1 {
		discoverySection, _ = s.sectionByIDCtx(ctx, sections[0])
	}
	// Top-rated genre IDs are emitted by the recommender. The discovery
	// producers cannot supply them, and their larger continuation windows
	// would otherwise read unrelated availability and viewing history.
	if !strings.HasPrefix(native, "movie.toprated.genre.") &&
		(discoverySection.ID == 0 || isVideoSection(discoverySection)) {
		// A Home availability shelf also opens from a pinned library block.
		// Discover it again if the original emitted snapshot has expired.
		libraryPage := section != 0 && !strings.HasPrefix(native, "availability.")
		kind := "discovery"
		if libraryPage {
			kind = "section-discovery"
		}
		hubs, err := s.sharedHubCandidates(ctx, pr, discoverySection.ID, count, kind, func(ctx context.Context) ([]hubSpec, error) {
			return s.discoveryHubsFor(ctx, pr, count, libraryPage, s.sectionVisibility(ctx, discoverySection)), ctx.Err()
		})
		if err != nil {
			return hubSpec{}, false, err
		}
		for _, h := range hubs {
			if !matchHubID(h.ID, candidates) || !s.hubInSections(ctx, h.Hub, sections) {
				continue
			}
			if discoverySection.ID != 0 {
				// A section's copy of a mixed row ("More" from a library).
				v, ok := frontend.SectionView(h.Hub, discoverySection.Type)
				if !ok {
					continue
				}
				v.Items = s.filterSectionMembers(ctx, discoverySection, v.Items)
				h.Hub = v
			}
			h.ID = id
			return h, true, nil
		}
	}
	if k, err := frontend.ParseRatingKey(metadataID); err == nil {
		if !s.relatedSourceVisible(ctx, pr, k) {
			return hubSpec{}, false, nil
		}
		if hubs, err := s.detailRelated(ctx, pr).Rows(ctx, pr.User, k, count); err == nil {
			for _, h := range hubs {
				if h.ID == id {
					return hubSpec{Hub: h}, true, nil
				}
			}
		}
		return hubSpec{}, false, nil
	}
	if len(sections) == 0 && s.recommender() != nil {
		hubs, err := s.sharedRecommendationCandidates(ctx, pr, Section{}, count, false)
		if err == nil {
			for _, h := range hubs {
				if h.ID == id {
					return h, true, nil
				}
			}
		}
	}
	for _, sec := range s.userSectionsCtx(ctx, pr.User) {
		if len(sections) > 0 && !containsInt(sections, sec.ID) {
			continue
		}
		if isPluginKindSection(sec) {
			h, ok, err := s.findPluginHub(ctx, pr, sec, id, candidates, count)
			if ok || err != nil && section == sec.ID {
				return h, ok, err
			}
			continue
		}
		if !isVideoSection(sec) || s.recommender() == nil {
			continue
		}
		if hubs, err := s.sharedRecommendationCandidates(ctx, pr, sec, count, false); err == nil {
			for _, h := range hubs {
				if matchHubID(h.ID, candidates) {
					if view, ok := frontend.SectionView(h.Hub, sec.Type); ok {
						view.ID = id
						return hubSpec{Hub: view}, true, nil
					}
				}
			}
		}
	}
	if s.recommender() == nil {
		return hubSpec{}, false, nil
	}
	// A direct identifier for a scoped Home row needs that row's Home producer.
	homeScoped := false
	if _, designID, _ := strings.Cut(native, "."); section != 0 && (native != id || frontend.ValidRowID(designID)) {
		homeScoped = true
		if sec, ok := s.sectionByIDCtx(ctx, section); ok {
			if hubs, err := s.sharedRecommendationCandidates(ctx, pr, sec, count, true); err == nil {
				for _, h := range hubs {
					if !matchHubID(h.ID, candidates) {
						continue
					}
					if view, ok := frontend.SectionView(h.Hub, sec.Type); ok {
						view.ID = id
						return hubSpec{Hub: view, renderSec: &sec}, true, nil
					}
				}
			}
		}
	}
	if src, ok := s.recommender().(frontend.HubItemSource); ok {
		secID := 0
		if len(sections) == 1 {
			secID = sections[0]
		}
		hcs := []frontend.HubContext{s.hubContext(pr, secID)}
		if homeScoped {
			scopedHC := s.hubContext(pr, secID)
			scopedHC.HomeScoped = true
			hcs = append(hcs, scopedHC)
		}
		for _, hc := range hcs {
			for _, candID := range candidates {
				if h, ok := src.HubItemsFor(ctx, pr.User, hc, candID, count); ok && s.hubInSections(ctx, h, sections) {
					if len(sections) == 1 {
						if sec, ok := s.sectionByIDCtx(ctx, sections[0]); ok {
							if view, ok := frontend.SectionView(h, sec.Type); ok {
								h = view
							} else {
								continue
							}
						}
					}
					h.ID = id
					return hubSpec{Hub: h}, true, nil
				}
			}
		}
	}
	return hubSpec{}, false, nil
}

func (s *Server) findPluginHub(ctx context.Context, pr *Request, sec Section, id string, candidates []string, count int) (hubSpec, bool, error) {
	reader, ok := s.exp().(frontend.PluginLibraryRowsReader)
	if !ok || count <= 0 {
		return hubSpec{}, false, nil
	}
	result, stale, err := s.readPluginShelfRows(ctx, pr, sec, reader, candidates)
	if err != nil {
		s.log.Warn("plugin section rows", "section", sec.ID, "err", err)
		return hubSpec{}, false, err
	}
	ctx = withStoredPolicy(ctx)
	vis := s.sectionVisibility(ctx, sec)
	for _, candidate := range candidates {
		// A continuation only needs admission for the requested row. Its
		// page is decorated by the normal item handler after pagination.
		for i := len(result.Rows) - 1; i >= 0; i-- {
			row := result.Rows[i]
			if row.ID != candidate {
				continue
			}
			items := pluginShelfTitles(row)
			visible := items[:min(count, len(items))]
			if len(s.openableTitlesWith(ctx, vis, pr.User, visible, shelfContainsAll(ctx, visible))) > 0 {
				h := frontend.Hub{ID: id, Title: row.Title, TitleMessage: row.TitleMessage, Type: sec.Type, Items: items, Promoted: true}
				return hubSpec{Hub: h, uncacheablePluginShelf: stale || row.ScanTruncated, renderSec: &sec}, true, nil
			}
		}
	}
	return hubSpec{}, false, nil
}

func containsInt(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// relatedSourceVisible reports whether the viewer may see the title a
// related/post-play/similar request is about: its rows are built from the
// title's own credits and collection, and are not the viewer's to see when
// the title is hidden. Non-title keys are left to their own handlers.
func (s *Server) relatedSourceVisible(ctx context.Context, pr *Request, k frontend.RatingKey) bool {
	_, permitted, _ := s.relatedSource(ctx, pr, k)
	return permitted
}

// relatedSource shares the title read between authorization, the legacy
// missing-key response, and section attribution.
func (s *Server) relatedSource(ctx context.Context, pr *Request, k frontend.RatingKey) (*frontend.Title, bool, error) {
	if k.IsPluginItemKey() {
		ctx = frontend.WithNoContainerExpand(ctx)
		title, err := s.kindItem(ctx, pr, k)
		return title, err == nil && title != nil && s.plexMetaRatingAllowed(ctx, pr.User, title), err
	}
	var title *frontend.Title
	var lookupErr error
	loaded := false
	lookup := func(ctx context.Context, key frontend.RatingKey) (*frontend.Title, error) {
		if !loaded {
			title, lookupErr = s.metadataTitle(ctx, pr, key)
			loaded = true
		}
		return title, lookupErr
	}
	visible := s.newDetailRelated(ctx, lookup).SourceVisible(ctx, pr.User, k)
	return title, visible, lookupErr
}

func (s *Server) detailRelated(ctx context.Context, pr *Request) frontend.DetailRelated {
	return s.newDetailRelated(ctx, func(ctx context.Context, key frontend.RatingKey) (*frontend.Title, error) {
		return s.metadataTitle(ctx, pr, key)
	})
}

func (s *Server) newDetailRelated(ctx context.Context, lookup func(context.Context, frontend.RatingKey) (*frontend.Title, error)) frontend.DetailRelated {
	return s.exp().NewDetailRelated(frontend.DetailRelatedOptions{Source: s.recommender(), Visibility: s.visibilityCtx(ctx), Get: lookup})
}

func (s *Server) warnRelatedRender(ctx context.Context, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	// Key by error class, never the message, so the set stays bounded.
	class := fmt.Sprintf("%T", err)
	if errors.Is(err, context.DeadlineExceeded) {
		class = "deadline"
	}
	if _, logged := s.relatedRenderWarnings.LoadOrStore(class, struct{}{}); !logged {
		s.log.WarnContext(ctx, "related shelf render failed", "err", err)
	}
}

func (s *Server) renderDetailRelated(ctx, lookupParent context.Context, pr *Request, key frontend.RatingKey, title *frontend.Title, count int) []model.Hub {
	if lookupParent.Err() != nil || ctx.Err() != nil {
		return nil
	}
	// The opened title's direct lookup must not waive browsing rules for its rows.
	var hubs []frontend.Hub
	if s.recommender() != nil {
		lookupCtx := frontend.WithPublishedAvailability(frontend.WithoutDirectLookup(lookupParent))
		lookupCtx, cancelLookup := frontend.WithDetailEnrichment(lookupCtx)
		var err error
		lookupCtx, lookupRequest := withOptionalDetailRequest(lookupCtx, pr)
		hubs, err = s.detailRelated(lookupCtx, lookupRequest).Rows(lookupCtx, pr.User, key, count)
		cancelLookup()
		if err != nil && !errors.Is(err, frontend.ErrNotFound) {
			s.log.Debug("related hubs", "key", key, "err", err)
		}
	}
	artist := title != nil && s.isExpKindKey(key)
	if ctx.Err() != nil || (len(hubs) == 0 && !artist) {
		return nil
	}
	ctx = frontend.WithPublishedAvailability(frontend.WithoutDirectLookup(ctx))
	renderCtx, cancel := frontend.WithDetailEnrichment(ctx)
	defer cancel()
	renderCtx, pr = withOptionalDetailRequest(renderCtx, pr)
	var out []model.Hub
	if len(hubs) > 0 {
		out = s.renderHubs(renderCtx, pr, hubs, hubCtx{related: key})
		out = slices.DeleteFunc(out, func(h model.Hub) bool { return h.Size == 0 })
	}
	if artist && renderCtx.Err() == nil {
		if hub := s.artistMusicVideoHub(renderCtx, pr, title, count); hub.Size > 0 && pr.versionErr == nil && renderCtx.Err() == nil {
			out = append(out, hub)
		}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil
	}
	return out
}

// handleMetadataHubs is /hubs/metadata/{key}[/related] and
// /library/metadata/{key}/related.
func (s *Server) handleMetadataHubs(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(s.exp().NoProviderWait(r.Context()))
	ctx := r.Context()
	pr := FromContext(ctx)
	k, err := keyParam(r)
	if err == nil && k.Kind() == frontend.KindPlaylist {
		if s.playlists() == nil {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		if _, err := s.playlist(ctx, pr.User, k); err != nil {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		s.write(w, r, &model.MediaContainer{})
		return
	}
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	title, visible, lookupErr := s.relatedSource(ctx, pr, k)
	if k.IsPluginItemKey() {
		// Keep the metadata projection's context separate from the plugin
		// authorization lookup, which suppresses container expansion.
		title, lookupErr = s.metadataTitle(ctx, pr, k)
	}
	if !visible {
		// Legacy hubs answer with an empty container for a missing identity.
		if errors.Is(lookupErr, frontend.ErrNotFound) && strings.HasPrefix(r.URL.Path, "/hubs/") {
			s.write(w, r, hubContainer())
			return
		}
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	mc := hubContainer()
	if !k.IsPluginItemKey() && title == nil {
		// Non-title keys can bypass the source visibility lookup.
		title, lookupErr = s.metadataTitle(ctx, pr, k)
	}
	if lookupErr == nil {
		if sec, ok := s.sectionForTitle(ctx, title); ok {
			mc.LibrarySectionID = model.Ptr(sec.ID)
			mc.LibrarySectionTitle = sec.Title
			mc.LibrarySectionUUID = sec.UUID
		}
	}
	mc.Hub = s.renderDetailRelated(ctx, ctx, pr, k, title, countParam(r, 12))
	mc.Size = len(mc.Hub)
	s.write(w, r, mc)
}

// upNextHub is shared by post-play and the advertised shelf-items URL so
// clients can reload the row or use it as a play-queue source.
func (s *Server) upNextHub(ctx context.Context, pr *Request, k frontend.RatingKey) (hubSpec, bool) {
	if next, handled := frontend.WatchOrderNext(ctx, s.exp(), pr.User, k, pr.MixedNextUp); handled {
		if next == nil {
			return hubSpec{}, false
		}
		return hubSpec{Hub: frontend.Hub{ID: "tv.upnext", Title: upNextTitle(pr.Language), Type: next.Type,
			Context: "hub.tv.upnext", Items: []frontend.Title{*next}}, state: s.stateFor(ctx, pr, []frontend.Title{*next})}, true
	}
	if k.IsPluginItemKey() {
		return s.pluginEpisodeUpNext(ctx, pr, k)
	}
	if k.Kind() != frontend.KindEpisode {
		return hubSpec{}, false
	}
	title, err := s.metadataTitle(ctx, pr, k)
	if err != nil || title == nil || titleShow(title) == 0 {
		return hubSpec{}, false
	}
	ep, state := s.showOnDeck(ctx, pr, titleShow(title), nil)
	if ep == nil || ep.Key == k || !s.visibleTitle(ctx, pr.User, ep) {
		return hubSpec{}, false
	}
	active := false
	for _, st := range state {
		active = active || st.ViewCount > 0 || st.ViewOffset > 0
	}
	if !active {
		return hubSpec{}, false
	}
	return hubSpec{Hub: frontend.Hub{ID: "tv.upnext", Title: upNextTitle(pr.Language), Type: frontend.TypeEpisode,
		Context: "hub.tv.upnext", Items: []frontend.Title{*ep}}, state: state}, true
}

func (s *Server) pluginEpisodeUpNext(ctx context.Context, pr *Request, key frontend.RatingKey) (hubSpec, bool) {
	ctx = frontend.WithNoContainerExpand(ctx)
	title, err := s.kindItem(ctx, pr, key)
	if err != nil || !frontend.IsTVEpisode(title) || !title.ShowKey.IsPluginItemKey() {
		return hubSpec{}, false
	}
	progress := s.stateFor(ctx, pr, []frontend.Title{*title})[key]
	if progress.ViewCount == 0 && progress.ViewOffset == 0 {
		return hubSpec{}, false
	}
	next, err := frontend.LoadSeriesNextUp(frontend.WithExportTitlesOnly(ctx), s.exp(), pr.User, plexDevice(pr), title.ShowKey, true)
	if err != nil || !frontend.IsTVEpisode(next) || next.Key == key ||
		!s.canSeePluginTitle(ctx, pr.User, next) {
		return hubSpec{}, false
	}
	items := []frontend.Title{*next}
	return hubSpec{Hub: frontend.Hub{ID: "tv.upnext", Title: upNextTitle(pr.Language), Type: frontend.TypeEpisode,
		Context: "hub.tv.upnext", Items: items}, state: s.stateFor(ctx, pr, items)}, true
}

// handlePostplay is /hubs/metadata/{key}/postplay. An episode with a
// next episode keeps Up Next first; everything else leads with the
// viewer's personalized hook queue (#30, the same #1 pick prefetch
// pre-buffered), then the related rows. Without a PostPlayer this is the
// old behaviour: Up Next, then related.
func (s *Server) handlePostplay(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(s.exp().NoProviderWait(r.Context()))
	ctx := r.Context()
	pr := FromContext(ctx)
	k, err := frontend.ParseRatingKey(chi.URLParam(r, "key"))
	if err != nil || !s.relatedSourceVisible(ctx, pr, k) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	count := countParam(r, 12)
	mc := hubContainer()
	mc.SetSyncProjection(false)
	mc.Hub, err = frontend.AssemblePostPlay(ctx, s.postPlaySelection(ctx, pr, k, !s.viewerRestricted(pr.User)), pr.User, k, count,
		func(ctx context.Context) (frontend.RatingKey, model.Hub, bool) {
			ctx, pr := withOptionalDetailRequest(ctx, pr)
			hub, ok := s.upNextHub(ctx, pr, k)
			if !ok {
				return 0, model.Hub{}, false
			}
			projected := s.renderHub(ctx, pr, hub, hubCtx{related: k})
			return hub.Items[0].Key, projected, projected.Size > 0 && pr.versionErr == nil
		}, func(ctx context.Context, row frontend.PostPlayRow) (model.Hub, bool) {
			ctx, pr := withOptionalDetailRequest(ctx, pr)
			hub, ok := s.postPlayHub(ctx, pr, k, row)
			return hub, ok && hub.Size > 0 && pr.versionErr == nil
		}, func(ctx context.Context, hubs []frontend.Hub) []model.Hub {
			// Related rows paint beside the picks, so they get their own request copy.
			ctx, pr := withOptionalDetailRequest(ctx, pr)
			rows := s.renderPostPlayRelated(ctx, pr, k, hubs)
			return slices.DeleteFunc(rows, func(hub model.Hub) bool { return hub.Size == 0 })
		})
	if err != nil {
		s.log.Debug("postplay related hubs", "key", k, "err", err)
	}
	mc.Size = len(mc.Hub)
	s.write(w, r, mc)
}

// ---------------------------------------------------------------------------
// Search

type searchHubDef struct {
	id    string
	typ   string
	title string
}

// emptyHub is the hub as PMS sends it with no results.
func (hd searchHubDef) emptyHub() model.Hub {
	return model.Hub{Title: hd.title, Type: hd.typ, HubIdentifier: hd.id, Style: "shelf"}
}

// emptyHubSearch is PMS's /hubs/search answer with no results: all 17
// hubs, each empty. PMS never answers a hub search without its hubs.
func emptyHubSearch() *model.MediaContainer {
	mc := &model.MediaContainer{Hub: make([]model.Hub, 0, len(searchHubDefs))}
	for _, hd := range searchHubDefs {
		mc.Hub = append(mc.Hub, hd.emptyHub())
	}
	mc.Size = len(mc.Hub)
	return mc
}

// writeSearchErr is writeErr for a search endpoint. A search the client's
// next keystroke superseded answers with empty: the endpoint's own
// no-results shape, which every client already parses. PMS never sends a
// /hubs/search without its hubs; strict clients such as Plex for Roku need
// not cope with one (W373).
func (s *Server) writeSearchErr(w http.ResponseWriter, r *http.Request, err error, empty *model.MediaContainer) {
	if frontend.SearchWasSuperseded(r.Context()) {
		s.write(w, r, empty)
		return
	}
	s.writeErr(w, r, err)
}

// searchHubDefs is PMS's 17-hub set and order for /hubs/search and
// /hubs/search/voice.
var searchHubDefs = []searchHubDef{
	{"show", "show", "Shows"},
	{"artist", "artist", "Artists"},
	{"album", "album", "Albums"},
	{"movie", "movie", "Movies"},
	{"episode", "episode", "Episodes"},
	{"track", "track", "Tracks"},
	{"collection", "collection", "Collections"},
	{"photoalbum", "photoalbum", "Photo Albums"},
	{"autotag", "autotag", "Automatic Tags"},
	{"photo", "photo", "Photos"},
	{"tag", "tag", "Tags"},
	{"actor", "actor", "Actors"},
	{"director", "director", "Directors"},
	{"genre", "genre", "Genres"},
	{"playlist", "playlist", "Playlists"},
	{"shared", "shared", "Shared"},
	{"place", "place", "Places"},
}

type peopleSearchCatalog interface {
	SearchPeople(ctx context.Context, terms []string, limit int) ([]frontend.Person, error)
	PersonCreditKeys(ctx context.Context, person int64, types []frontend.MediaType, limit int) ([]frontend.RatingKey, error)
}

// peopleBatchCatalog reads every searched person's credits and their
// titles' visibility rows in a few statements (catalog/people_batch.go).
type peopleBatchCatalog interface {
	PersonCreditTitles(ctx context.Context, persons []int64, types []frontend.MediaType, limit int, facts frontend.TitleFacts) (map[int64][]frontend.PersonCredit, map[frontend.RatingKey]frontend.Title, error)
	CachedVisibilityRows(ctx context.Context, keys []frontend.RatingKey, facts frontend.TitleFacts) (map[frontend.RatingKey]frontend.Title, error)
}

type discoveryVisibilityCatalog interface {
	DiscoveryVisibleForViewer(*frontend.User, *frontend.Title) bool
}

type reasonedTitle struct {
	title       frontend.Title
	reason      string
	reasonID    string
	reasonTitle string
}

type peopleSearchResult struct {
	actors        []model.Directory
	actorsMore    bool
	directors     []model.Directory
	directorsMore bool
	titles        map[frontend.MediaType][]reasonedTitle
	seriesRows    map[frontend.RatingKey]frontend.Title
	// rows: titles are visibility rows, to be read in full when shown.
	rows bool
	// actorScores and directorScores are each directory's relevance.
	actorScores    []float64
	directorScores []float64
}

// Search relevance as PMS reports it: a person whose whole name is the
// query, any other matching person, and a title found through a person.
const (
	searchPersonExactScore = 0.92
	searchPersonScore      = 0.32
	searchReasonedScore    = 0.33
)

// personSearchScore is a matching person's relevance to query.
func personSearchScore(query, name namematch.Terms) float64 {
	if query.Exact(name) {
		return searchPersonExactScore
	}
	return searchPersonScore
}

// searchFoldName is s in lower case without accents, keeping only letters
// and digits, so names compare whatever their punctuation and spacing.
func searchFoldName(s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		if unicode.Is(unicode.Mn, r) || !(unicode.IsLetter(r) || unicode.IsDigit(r)) {
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// titleSearchScore is a result's relevance: the catalogue's score when it
// has one, otherwise one by its place among n. It orders results and hubs;
// clients are sent it capped at 1 (reportedScore).
func titleSearchScore(t *frontend.Title, i, n int) float64 {
	if t.SearchScore > 0 {
		return t.SearchScore
	}
	return searchScore(i, n)
}

// reportedScore is a relevance as PMS reports it, between 0 and 1.
func reportedScore(score float64) float64 { return min(1, score) }

func personInList(people []frontend.Person, tmdb int64) (frontend.Person, bool) {
	for _, p := range people {
		if p.TMDB == tmdb {
			return p, true
		}
	}
	return frontend.Person{}, false
}

func personSearchDirectory(sec Section, person frontend.Person, kind string, count int, thumbKey frontend.RatingKey, inHub bool, tagKey string) model.Directory {
	idStr := strconv.FormatInt(person.TMDB, 10)
	secIDStr := strconv.Itoa(sec.ID)
	tagType := 6
	if kind == "director" {
		tagType = 4
	}
	secType := 1
	if sec.Type == frontend.TypeShow {
		secType = 2
	}
	attrs := []model.Attr{
		model.A("key", "/library/sections/"+secIDStr+"/all?"+kind+"="+idStr),
		model.A("librarySectionID", sec.ID),
		model.A("librarySectionKey", "/library/sections/"+secIDStr),
		model.A("librarySectionTitle", sec.Title),
		model.A("librarySectionType", secType),
	}
	if inHub {
		attrs = append(attrs,
			model.A("reason", "section"),
			model.A("reasonID", sec.ID),
			model.A("reasonTitle", sec.Title),
		)
	}
	attrs = append(attrs,
		model.A("type", "tag"),
		model.A("id", person.TMDB),
		model.A("filter", kind+"="+idStr),
		model.A("tag", person.Name),
		model.A("tagType", tagType),
	)
	if frontend.IsLibraryPersonTagKey(tagKey) {
		attrs = append(attrs, model.A("tagKey", tagKey))
	}
	if person.ThumbPath != "" && thumbKey != 0 {
		attrs = append(attrs, model.A("thumb", "/library/metadata/"+thumbKey.String()+"/person/"+kind+"/"+base64.RawURLEncoding.EncodeToString([]byte(person.ThumbPath))))
	}
	attrs = append(attrs, model.A("count", count))
	return model.Directory{Extra: attrs}
}

// rankDirectories orders person directories best match first (stable) and
// returns their scores in the new order.
func rankDirectories(dirs []model.Directory, scores []float64) []float64 {
	idx := make([]int, len(dirs))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return scores[idx[a]] > scores[idx[b]] })
	sortedDirs := make([]model.Directory, len(dirs))
	sortedScores := make([]float64, len(dirs))
	for i, j := range idx {
		sortedDirs[i], sortedScores[i] = dirs[j], scores[j]
	}
	copy(dirs, sortedDirs)
	return sortedScores
}

func stampDirectoryScores(dirs []model.Directory, scores []float64) {
	for i := range dirs {
		score := strconv.FormatFloat(scores[i], 'f', 5, 64)
		inserted := false
		extra := make([]model.Attr, 0, len(dirs[i].Extra)+1)
		for _, a := range dirs[i].Extra {
			extra = append(extra, a)
			if a.Name == "reasonTitle" {
				extra = append(extra, model.A("score", score))
				inserted = true
			}
		}
		if !inserted {
			extra = append(extra, model.A("score", score))
		}
		dirs[i].Extra = extra
	}
}

// searchPeople queries the indexed people table and resolves visible
// actor/director hubs and reasoned titles for the viewer.
func (s *Server) searchPeople(ctx context.Context, pr *Request, query string, sectionID, limit int, inHub bool) peopleSearchResult {
	out := peopleSearchResult{titles: map[frontend.MediaType][]reasonedTitle{}}
	ps, ok := s.catalog().(peopleSearchCatalog)
	if !ok {
		return out
	}
	nameQuery := namematch.Parse(query)
	terms := nameQuery.Split
	if len(terms) == 0 {
		return out
	}
	allowedTypes := s.searchTypes(ctx, pr.User, sectionID)
	if len(allowedTypes) == 0 {
		return out
	}
	queryTypes := make([]frontend.MediaType, 0, len(allowedTypes)+1)
	allowedSet := map[frontend.MediaType]bool{}
	for _, t := range allowedTypes {
		allowedSet[t] = true
		queryTypes = append(queryTypes, t)
		// Only /hubs/search emits reasoned episode rows; /library/search uses
		// section directory pills whose sections are never episode sections.
		if inHub && t == frontend.TypeShow {
			allowedSet[frontend.TypeEpisode] = true
			queryTypes = append(queryTypes, frontend.TypeEpisode)
		}
	}
	var secs []Section
	for _, sec := range s.userSectionsCtx(ctx, pr.User) {
		if sectionID > 0 && sec.ID != sectionID {
			continue
		}
		secs = append(secs, sec)
	}
	if len(secs) == 0 {
		return out
	}
	candidates, err := ps.SearchPeople(ctx, terms, max(limit*4, 24))
	if err != nil || len(candidates) == 0 {
		return out
	}
	// An explicit search: rules the owner limited to browsing do not apply to
	// reasoned title hits. Section directory pills link to /library/sections/{id}/all
	// (Browse), so they only count titles Browse itself will return (#653).
	searchVisible := func(*frontend.Title) bool { return true }
	if catVis, ok := s.catalog().(frontend.ScopedSearchVisibilityCatalog); ok {
		searchVisible = func(t *frontend.Title) bool { return catVis.SearchVisibleInScope(ctx, t) }
	}
	browseVis, _ := s.catalog().(discoveryVisibilityCatalog)
	libBrowseVis, _ := s.catalog().(frontend.LibraryDiscoveryVisibilityCatalog)
	arrSectionScopes := map[int]frontend.Filter{}
	arrSectionChecked := map[int]bool{}
	sectionDiscoveryVisible := func(sec Section, t *frontend.Title) bool {
		if libBrowseVis != nil {
			if !arrSectionChecked[sec.ID] {
				arrSectionChecked[sec.ID] = true
				if scope, scoped := s.sectionBrowseScope(ctx, sec, pr.User, frontend.Filter{Type: sec.Type}); scoped &&
					len(scope.CatalogueSources) == 1 && (frontend.IsArrCatalogueSource(scope.CatalogueSources[0]) || frontend.IsLocalCatalogueSource(scope.CatalogueSources[0])) {
					arrSectionScopes[sec.ID] = scope
				}
			}
			if scope, ok := arrSectionScopes[sec.ID]; ok {
				return libBrowseVis.DiscoveryVisibleForLibrary(scope, pr.User, t)
			}
		}
		return browseVis == nil || browseVis.DiscoveryVisibleForViewer(pr.User, t)
	}
	// The batched path judges rows; it resolves their shows from rows too.
	vis := s.visibilityCtx(ctx)
	now := s.now()
	creditLimit := min(max(limit*3, 30), 120)
	// A person whose whole name is the query leads, then the most credited.
	// Each person costs a credit walk, so only as many are walked as a hub
	// can show, with headroom for people with nothing visible.
	type scoredPerson struct {
		frontend.Person
		score float64
	}
	ranked := make([]scoredPerson, 0, len(candidates))
	for _, cand := range candidates {
		name := namematch.Parse(cand.Name)
		if !frontend.IsPluginPersonID(cand.TMDB) && nameQuery.MatchesPrefix(name) {
			ranked = append(ranked, scoredPerson{Person: cand, score: personSearchScore(nameQuery, name)})
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })
	walkBudget, partialBudget := limit+limit/2, min(max(limit/2, 3), 15)
	if len(terms) == 1 && utf8.RuneCountInString(terms[0]) == 1 {
		// One letter can match a large fraction of the people index. Walk
		// a small head of partial names and keep exact names eligible.
		partialBudget = min(partialBudget, 4)
	}
	if !inHub {
		creditLimit = min(max(limit, 30), 60)
		walkBudget = min(walkBudget, 60)
		partialBudget = min(partialBudget, 12)
	}
	var walked []scoredPerson
	budgetSpent := false
	for _, cand := range ranked {
		exactName := cand.score == searchPersonExactScore
		if !exactName {
			// Partial name matches ("Her" in Barbara Hershey) rank last and
			// are only a few of the people a hub shows.
			if partialBudget == 0 {
				walkBudget = 0
			} else {
				partialBudget--
			}
		}
		if walkBudget == 0 {
			budgetSpent = true
			break
		}
		walkBudget--
		walked = append(walked, cand)
	}
	// Each walked person's credited titles and roles. With the batched
	// catalogue reads it is a few statements for all of them, and the
	// titles carry only what their visibility needs; the ones a hub can
	// show are read in full below.
	type personTitles struct {
		titles    []frontend.Title
		browsable func(frontend.RatingKey) bool
		role      func(t *frontend.Title, kind string) (frontend.Person, bool)
	}
	byPerson := make([]personTitles, len(walked))
	batch, batched := s.catalog().(peopleBatchCatalog)
	if batched {
		ids := make([]int64, len(walked))
		for i, p := range walked {
			ids[i] = p.TMDB
		}
		credits, rows, err := batch.PersonCreditTitles(withStoredPolicy(ctx), ids, queryTypes, creditLimit, vis.TitleFacts(pr.User))
		if err != nil {
			return out
		}
		parents, err := s.peopleVisibilityRows(ctx, batch, &vis, pr.User, rows)
		if err != nil {
			return out
		}
		out.seriesRows = parents
		for i, p := range walked {
			roles := map[frontend.RatingKey]map[string]frontend.Person{}
			browsableKeys := map[frontend.RatingKey]bool{}
			var titles []frontend.Title
			for _, cr := range credits[p.TMDB] {
				if cr.Browsable {
					browsableKeys[cr.Key] = true
				}
				if roles[cr.Key] == nil {
					roles[cr.Key] = map[string]frontend.Person{}
					if t, ok := rows[cr.Key]; ok {
						titles = append(titles, t)
					}
				}
				if _, ok := roles[cr.Key][cr.Kind]; !ok {
					roles[cr.Key][cr.Kind] = cr.Person
				}
			}
			byPerson[i] = personTitles{
				titles:    titles,
				browsable: func(k frontend.RatingKey) bool { return browsableKeys[k] },
				role: func(t *frontend.Title, kind string) (frontend.Person, bool) {
					person, ok := roles[t.Key][kind]
					return person, ok
				},
			}
		}
	} else {
		for i, p := range walked {
			keys, err := ps.PersonCreditKeys(ctx, p.TMDB, queryTypes, creditLimit)
			if err != nil || len(keys) == 0 {
				continue
			}
			tmdbID := p.TMDB
			byPerson[i] = personTitles{
				titles:    s.getTitles(withStoredPolicy(ctx), keys),
				browsable: func(frontend.RatingKey) bool { return true },
				role: func(t *frontend.Title, kind string) (frontend.Person, bool) {
					if kind == "cast" {
						return personInList(t.Cast, tmdbID)
					}
					return personInList(t.Directors, tmdbID)
				},
			}
		}
	}
	walkedIDs := make([]int64, 0, len(walked))
	for _, cand := range walked {
		if cand.TMDB > 0 {
			walkedIDs = append(walkedIDs, cand.TMDB)
		}
	}
	personTagKeys := s.plexPeopleByTMDB(ctx, walkedIDs)
	// The section a credited title counts under is the one that lists it,
	// resolved for every walked person's titles in one pass.
	var credited []frontend.Title
	for _, p := range byPerson {
		credited = append(credited, p.titles...)
	}
	titleSecs := s.sectionsForTitles(ctx, credited)
	ctx = s.withRatingBatch(ctx, pr.User, credited)
	eligible := make([]frontend.Title, 0, len(credited))
	seenCredits := make(map[frontend.RatingKey]bool, len(credited))
	for i := range credited {
		t := &credited[i]
		if seenCredits[t.Key] || t.Key.IsPluginKey() || !allowedSet[t.Type] ||
			!searchVisible(t) || t.Adult || !t.IsReleased(now) {
			continue
		}
		seenCredits[t.Key] = true
		eligible = append(eligible, *t)
	}
	visibleCredits := s.visibleCreditTitles(ctx, vis, pr.User, eligible)
	var actorTitles, directorTitles []reasonedTitle
	for ci, cand := range walked {
		titles, browsable, role := byPerson[ci].titles, byPerson[ci].browsable, byPerson[ci].role
		if len(titles) == 0 {
			continue
		}
		type secHit struct {
			count     int
			thumbPath string
			thumbKey  frontend.RatingKey
		}
		actorSecs := map[int]*secHit{}
		directorSecs := map[int]*secHit{}
		idStr := strconv.FormatInt(cand.TMDB, 10)
		for i := range titles {
			t := titles[i]
			if !visibleCredits[t.Key] {
				continue
			}
			sec, hasSec := titleSecs[t.Key]
			secBrowsable := hasSec && t.Type == sec.Type && browsable(t.Key) && sectionDiscoveryVisible(sec, &t)
			if p, ok := role(&t, "cast"); ok {
				if secBrowsable {
					h := actorSecs[sec.ID]
					if h == nil {
						h = &secHit{}
						actorSecs[sec.ID] = h
					}
					h.count++
					if h.thumbPath == "" && p.ThumbPath != "" {
						h.thumbPath = p.ThumbPath
						h.thumbKey = t.Key
					}
				}
				if inHub {
					actorTitles = append(actorTitles, reasonedTitle{
						title:       t,
						reason:      "actor",
						reasonID:    idStr,
						reasonTitle: cand.Name,
					})
				}
			}
			if p, ok := role(&t, "director"); ok {
				if secBrowsable {
					h := directorSecs[sec.ID]
					if h == nil {
						h = &secHit{}
						directorSecs[sec.ID] = h
					}
					h.count++
					if h.thumbPath == "" && p.ThumbPath != "" {
						h.thumbPath = p.ThumbPath
						h.thumbKey = t.Key
					}
				}
				if inHub {
					directorTitles = append(directorTitles, reasonedTitle{
						title:       t,
						reason:      "director",
						reasonID:    idStr,
						reasonTitle: cand.Name,
					})
				}
			}
		}
		for _, sec := range secs {
			plexTagKey := personTagKeys[cand.TMDB].TagKey
			if h := actorSecs[sec.ID]; h != nil && h.count > 0 {
				if len(out.actors) < limit {
					person := frontend.Person{TMDB: cand.TMDB, Name: cand.Name, ThumbPath: h.thumbPath}
					out.actors = append(out.actors, personSearchDirectory(sec, person, "actor", h.count, h.thumbKey, inHub, plexTagKey))
					out.actorScores = append(out.actorScores, cand.score)
				} else {
					out.actorsMore = true
				}
			}
			if h := directorSecs[sec.ID]; h != nil && h.count > 0 {
				if len(out.directors) < limit {
					person := frontend.Person{TMDB: cand.TMDB, Name: cand.Name, ThumbPath: h.thumbPath}
					out.directors = append(out.directors, personSearchDirectory(sec, person, "director", h.count, h.thumbKey, inHub, plexTagKey))
					out.directorScores = append(out.directorScores, cand.score)
				} else {
					out.directorsMore = true
				}
			}
		}
	}
	if budgetSpent {
		// More people matched than were walked.
		out.actorsMore = out.actorsMore || len(out.actors) >= limit
		out.directorsMore = out.directorsMore || len(out.directors) >= limit
	}
	seenByType := map[frontend.MediaType]map[frontend.RatingKey]bool{}
	addReasoned := func(rt reasonedTitle) {
		seen := seenByType[rt.title.Type]
		if seen == nil {
			seen = map[frontend.RatingKey]bool{}
			seenByType[rt.title.Type] = seen
		}
		if seen[rt.title.Key] {
			return
		}
		seen[rt.title.Key] = true
		out.titles[rt.title.Type] = append(out.titles[rt.title.Type], rt)
	}
	for _, rt := range actorTitles {
		addReasoned(rt)
	}
	for _, rt := range directorTitles {
		addReasoned(rt)
	}
	if batched {
		// A hub shows at most limit titles of a type. They are visibility
		// rows: the hub reads in full the ones it shows (hubReasoned).
		for typ, rts := range out.titles {
			out.titles[typ] = rts[:min(len(rts), limit)]
		}
		out.rows = true
	}
	return out
}

// hubSearchCandidates asks the catalogue for the search's candidate window
// as rows with what the viewer's policy reads, and returns how a hub reads
// the rows it shows as list items. Nil when the catalogue cannot.
func (s *Server) hubSearchCandidates(ctx context.Context, u *frontend.User) (context.Context, func(context.Context, []frontend.Title) ([]frontend.Title, error)) {
	list, ok := s.catalog().(frontend.SearchListDetailsCatalog)
	if !ok {
		return ctx, nil
	}
	vis := s.visibilityCtx(ctx)
	judge, known := vis.FactJudge(frontend.WithCatalogViewer(ctx, u))
	if !known {
		return ctx, nil
	}
	candidates := &frontend.SearchCandidates{Facts: vis.TitleFacts(u), Detail: judge}
	ctx = frontend.WithSearchCandidates(ctx, candidates)
	return ctx, func(ctx context.Context, items []frontend.Title) ([]frontend.Title, error) {
		return list.SearchListDetails(frontend.WithSearchCandidates(frontend.WithSearchListFacts(ctx), candidates), items)
	}
}

// hubReasoned loads only the entries each hub can use, including its More
// witness. All hubs share the same title batch. A missing title leaves
// room for the next reasoned result in that hub.
//
// When the search reads its hubs' list facts as one batch (candidates, see
// hubSearchCandidates), the people rows join that batch instead: they are
// rows the people search already read and admitted under the stored policy
// (PersonCreditTitles, visibleCreditTitles), so none is missing, and the
// hubs read the same statements whether or not people matched.
func (s *Server) hubReasoned(ctx context.Context, people peopleSearchResult, defs []searchHubDef, allowed map[frontend.MediaType]bool, byType map[frontend.MediaType][]frontend.Title, limit int, candidates *frontend.SearchCandidates) map[frontend.MediaType][]reasonedTitle {
	type lane struct {
		typ        frontend.MediaType
		candidates []reasonedTitle
		want       int
		page       []reasonedTitle
	}
	var lanes []lane
	out := make(map[frontend.MediaType][]reasonedTitle)
	for _, def := range defs {
		typ := frontend.MediaType(def.typ)
		if !allowed[typ] || len(people.titles[typ]) == 0 {
			continue
		}
		seen := make(map[frontend.RatingKey]bool, len(byType[typ]))
		for _, title := range byType[typ] {
			seen[title.Key] = true
		}
		var candidates []reasonedTitle
		for _, rt := range people.titles[typ] {
			if !seen[rt.title.Key] {
				candidates = append(candidates, rt)
			}
		}
		if !people.rows {
			out[typ] = candidates
		} else if want := limit - len(byType[typ]) + 1; want > 0 && len(candidates) > 0 {
			lanes = append(lanes, lane{typ: typ, candidates: candidates, want: want})
		}
	}
	if candidates != nil {
		var keys []frontend.RatingKey
		for _, lane := range lanes {
			page := lane.candidates[:min(lane.want, len(lane.candidates))]
			for _, rt := range page {
				if !rt.title.Key.IsPluginKey() {
					keys = append(keys, rt.title.Key)
				}
			}
			out[lane.typ] = append(out[lane.typ], page...)
		}
		candidates.MarkPartial(keys)
		return out
	}
	for len(lanes) > 0 {
		var keys []frontend.RatingKey
		for i := range lanes {
			lane := &lanes[i]
			n := min(lane.want-len(out[lane.typ]), len(lane.candidates))
			lane.page, lane.candidates = lane.candidates[:n], lane.candidates[n:]
			for _, rt := range lane.page {
				if !rt.title.Key.IsPluginKey() {
					keys = append(keys, rt.title.Key)
				}
			}
		}
		full := make(map[frontend.RatingKey]frontend.Title, len(keys))
		for _, title := range s.getTitles(withStoredPolicy(ctx), keys) {
			full[title.Key] = title
		}
		for _, lane := range lanes {
			for _, rt := range lane.page {
				if rt.title.Key.IsPluginKey() {
					out[lane.typ] = append(out[lane.typ], rt)
				} else if title, ok := full[rt.title.Key]; ok {
					rt.title = title
					out[lane.typ] = append(out[lane.typ], rt)
				}
			}
		}
		lanes = slices.DeleteFunc(lanes, func(lane lane) bool {
			return len(lane.candidates) == 0 || len(out[lane.typ]) == lane.want
		})
	}
	return out
}

// peopleVisibilityRows completes a people search's visibility rows
// (PersonCreditTitles) for vis's decisions for u: titles availability
// judges on their facts are read in full, and vis resolves the shows of
// seasons and episodes from their rows.
func (s *Server) peopleVisibilityRows(ctx context.Context, batch peopleBatchCatalog, vis *frontend.Visibility, u *frontend.User, rows map[frontend.RatingKey]frontend.Title) (map[frontend.RatingKey]frontend.Title, error) {
	ctx = withStoredPolicy(ctx)
	judge, known := vis.FactJudge(frontend.WithCatalogViewer(ctx, u))
	var detail, shows []frontend.RatingKey
	seenShow := map[frontend.RatingKey]bool{}
	for key, t := range rows {
		if !known || (judge != nil && judge(t)) {
			detail = append(detail, key)
		}
		if t.ShowKey != 0 && !seenShow[t.ShowKey] {
			seenShow[t.ShowKey] = true
			shows = append(shows, t.ShowKey)
		}
	}
	if len(detail) > 0 {
		for _, t := range s.getTitles(ctx, detail) {
			rows[t.Key] = t
		}
	}
	if len(shows) == 0 {
		return nil, nil
	}
	parents, err := batch.CachedVisibilityRows(ctx, shows, vis.TitleFacts(u))
	if err != nil {
		return nil, err
	}
	get := vis.GetTitle
	vis.GetTitle = func(ctx context.Context, key frontend.RatingKey) (*frontend.Title, error) {
		if t, ok := parents[key]; ok {
			return &t, nil
		}
		if get == nil {
			return nil, frontend.ErrNotFound
		}
		return get(ctx, key)
	}
	return parents, nil
}

func (s *Server) searchRequestContext(ctx context.Context) context.Context {
	ctx = frontend.WithPublishedAvailability(s.exp().NoProviderWait(ctx))
	return frontend.WithExplicitSearch(frontend.WithSearchMemo(ctx))
}

// enterSearch is searchRequestContext for r, made the latest search of the
// viewer's client: the next keystroke's search cancels it and drops the
// remote lookups only it wanted. leave must run when the request ends.
func (s *Server) enterSearch(r *http.Request, query string) (*http.Request, func()) {
	ctx := s.searchRequestContext(r.Context())
	leave := func() {}
	if pr := FromContext(ctx); pr != nil && pr.User != nil {
		ctx, leave = s.searchTurns.EnterSearch(ctx, pr.User.ID, s.searchClientID(pr), query)
	}
	return r.WithContext(ctx), leave
}

func (s *Server) searchTypes(ctx context.Context, u *frontend.User, sectionID int) []frontend.MediaType {
	var out []frontend.MediaType
	seen := map[frontend.MediaType]bool{}
	for _, sec := range s.userSectionsCtx(ctx, u) {
		if sectionID > 0 && sec.ID != sectionID {
			continue
		}
		types := []frontend.MediaType{sec.Type}
		if sec.Mixed {
			types = []frontend.MediaType{frontend.TypeMovie, frontend.TypeShow}
		}
		for _, typ := range types {
			if !seen[typ] {
				seen[typ] = true
				out = append(out, typ)
			}
		}
	}
	return out
}

func withEpisodeSearchType(types []frontend.MediaType) []frontend.MediaType {
	if slices.Contains(types, frontend.TypeShow) && !slices.Contains(types, frontend.TypeEpisode) {
		return append(slices.Clone(types), frontend.TypeEpisode)
	}
	return types
}

// resolveTitleSearch reads plugin and catalogue titles together. The
// descriptive classifier consults plugins only if the catalogue cannot name
// the query, and the merger reuses that same plugin read.
func (s *Server) resolveTitleSearch(ctx context.Context, user *frontend.User, query string, types []frontend.MediaType, limit int, collections bool, readPlugins func(context.Context) []frontend.Title) (frontend.SearchResults, []frontend.Title, error) {
	search := s.searchExperience(ctx)
	var pluginItems []frontend.Title
	if readPlugins != nil {
		plugins := frontend.StartSearchRead(ctx, readPlugins)
		match := s.getHost().TitleNames.Match(query)
		read := sync.OnceFunc(func() { pluginItems = frontend.ReadSearchResult(ctx, plugins) })
		ctx = frontend.WithSearchTitleCheck(ctx, func(context.Context) bool {
			read()
			return slices.ContainsFunc(pluginItems, func(title frontend.Title) bool {
				return match(title) != frontend.UnmatchedTitleName
			})
		})
		result, err := search.Resolve(ctx, user, query, types, limit, collections)
		read()
		return result, pluginItems, err
	}
	result, err := search.Resolve(ctx, user, query, types, limit, collections)
	return result, nil, err
}

func (s *Server) searchExperience(ctx context.Context) frontend.Search {
	unrestricted := func(u *frontend.User) bool { return !s.viewerRestricted(u) }
	src := s.searchSources()
	if src.Catalog == nil {
		// A server built outside the app (tests, spike mode) searches its
		// own dependencies the same way.
		searcher := s.vibeSearch()
		if searcher == nil {
			searcher, _ = s.collections().(frontend.VibeSearcher)
		}
		src = frontend.SearchSources{Catalog: s.catalog().Search, Familiar: s.exp().FamiliarFrom(s.state())}
		if pt, ok := s.catalog().(frontend.PeopleTitlesCatalog); ok {
			src.PeopleTitles = pt.PeopleTitles
		}
		if searcher != nil {
			src.Vibe = searcher
		}
	}
	return s.exp().SearchFor(src, s.visibilityCtx(ctx), unrestricted)
}

func (s *Server) searchClientID(pr *Request) string {
	if pr == nil {
		return ""
	}
	if pr.ClientID != "" {
		return pr.ClientID
	}
	if pr.SessionID != "" {
		return pr.SessionID
	}
	return pr.Token
}

func (s *Server) filterSectionReasoned(ctx context.Context, sec Section, items []reasonedTitle) []reasonedTitle {
	if len(items) == 0 || sec.PluginID != "" || s.exp() == nil {
		return items
	}
	sr, ok := s.exp().(frontend.LibraryScopeReader)
	if !ok {
		return items
	}
	libID := sectionLibraryID(sec)
	if libID == 0 {
		return items
	}
	keys := make([]frontend.RatingKey, len(items))
	for i := range items {
		k := items[i].title.Key
		if (items[i].title.Type == frontend.TypeSeason || items[i].title.Type == frontend.TypeEpisode) && items[i].title.ShowKey != 0 {
			k = items[i].title.ShowKey
		}
		keys[i] = k
	}
	members, scoped, err := sr.LibraryMembers(ctx, libID, keys)
	if err != nil || !scoped {
		return items
	}
	out := make([]reasonedTitle, 0, len(items))
	for i := range items {
		k := items[i].title.Key
		if (items[i].title.Type == frontend.TypeSeason || items[i].title.Type == frontend.TypeEpisode) && items[i].title.ShowKey != 0 {
			k = items[i].title.ShowKey
		}
		if members[k] {
			out = append(out, items[i])
		}
	}
	return out
}

func (s *Server) runSearch(ctx context.Context, pr *Request, query string, sectionID, limit int) ([]frontend.Title, error) {
	ctx, pending := frontend.WithSearchPending(ctx)
	ctx = frontend.WithSearchClient(ctx, s.searchClientID(pr))
	var scopedSec Section
	scoped := false
	fetch := s.saferFetchCount(pr.User, limit)
	if sectionID > 0 {
		if sec, ok := s.sectionByIDCtx(ctx, sectionID); ok {
			if !isKindSection(sec) && s.canSeeSectionCtx(ctx, pr.User, sec.ID) {
				ctx = frontend.WithSearchView(ctx, strconv.FormatInt(int64(sectionLibraryID(sec)), 10))
			}
			if scope, ok := s.sectionBrowseScope(ctx, sec, pr.User, frontend.Filter{Type: sec.Type}); ok {
				ctx = frontend.WithLibraryVisibilityScope(ctx, scope)
				scopedSec, scoped = sec, true
				fetch = min(max(fetch*4, 50), 200)
			} else if sec.PluginID == "" {
				ctx = frontend.WithSearchLibraryFilter(ctx, frontend.Filter{Type: sec.Type})
			}
		}
	}
	// Local search reads run under the request context to completion: an
	// expired short budget used to abandon them and answer empty.
	readCtx := ctx
	readPluginTitles := func(ctx context.Context) []frontend.Title {
		return s.searchPluginTitles(ctx, pr, query, sectionID, limit)
	}
	result, pluginItems, err := s.resolveTitleSearch(readCtx, pr.User, query, withEpisodeSearchType(s.searchTypes(ctx, pr.User, sectionID)), fetch, false, readPluginTitles)
	if scoped {
		result.Items = s.filterSectionMembers(ctx, scopedSec, result.Items)
	}
	result.Items = s.takeVisible(ctx, pr.User, result.Items, limit)
	result.Items, _ = s.mergePluginSearchResults(query, result.Items, pluginItems, result.AIItems, limit)
	if err == nil && len(result.Items) == 0 && pending.WaitLive(readCtx, frontend.SearchReadBudget) && readCtx.Err() == nil {
		result.Items = readPluginTitles(readCtx)
	}
	return result.Items, err
}

func (s *Server) collectionDirectory(ctx context.Context, c *frontend.Collection) model.Directory {
	rk := c.Key.String()
	sec, _ := s.collectionSectionFor(ctx, c)
	dir := model.Directory{
		Key: "/library/collections/" + rk + "/children", Type: "collection", Title: c.Title,
		Extra: []model.Attr{model.A("ratingKey", rk), model.A("subtype", string(c.Type))},
	}
	image := "/library/metadata/" + rk
	poster, art, _ := s.collectionArtworkStamps(ctx, c)
	if !c.Key.IsHomeNetwork() || c.GeneratedPoster || c.PosterPath != "" {
		dir.Thumb = image + "/thumb/" + poster
	}
	if !c.Key.IsHomeNetwork() {
		if art != "" {
			dir.Art = image + "/art/" + art
		}
		dir.LeafCount = model.Ptr(c.ChildCount)
		dir.Extra = append(dir.Extra, model.A("childCount", c.ChildCount))
	}
	dir.Extra = append(dir.Extra, model.A("librarySectionID", sec.ID), model.A("collectionSort", collectionSort(c)))
	return dir
}

func (s *Server) searchCollections(ctx context.Context, pr *Request, query string, sectionID, limit int) ([]model.Directory, float64, bool) {
	if s.collections() == nil || strings.TrimSpace(query) == "" {
		return nil, 0, false
	}
	type scored struct {
		col   frontend.Collection
		score float64
	}
	var matches []scored
	foldedName := searchFoldName(query)
	for _, sec := range s.userSectionsCtx(ctx, pr.User) {
		if sectionID > 0 && sec.ID != sectionID {
			continue
		}
		var cs []frontend.Collection
		var err error
		if matching, ok := s.collections().(frontend.OwnedCollectionMatcher); ok {
			cs, err = matching.ListOwnedMatching(ctx, pr.User, sec.Type, foldedName, func(title string) bool {
				return playlistSearchScore(title, query) > 0
			})
		} else if owned, ok := s.collections().(frontend.OwnedCollectionLister); ok {
			cs, err = owned.ListOwned(ctx, pr.User, sec.Type)
		} else {
			cs, err = s.collections().List(ctx, pr.User, sec.Type)
		}
		if err != nil {
			continue
		}
		named := cs[:0]
		scores := map[frontend.RatingKey]float64{}
		for _, c := range cs {
			if sc := playlistSearchScore(c.Title, query); sc > 0 {
				named = append(named, c)
				scores[c.Key] = sc
			}
		}
		for _, c := range s.scopedCollectionCounts(ctx, pr.User, named) {
			matches = append(matches, scored{col: c, score: scores[c.Key]})
		}
	}
	if len(matches) == 0 {
		return nil, 0, false
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return strings.ToLower(matches[i].col.Title) < strings.ToLower(matches[j].col.Title)
	})
	more := false
	if limit > 0 && len(matches) > limit {
		matches, more = matches[:limit], true
	}
	dirs := make([]model.Directory, 0, len(matches))
	for i := range matches {
		dirs = append(dirs, s.collectionDirectory(ctx, &matches[i].col))
	}
	return dirs, matches[0].score, more
}

// searchLimit follows the search endpoints' two distinct refusal classes.
func searchLimit(w http.ResponseWriter, r *http.Request, fallback, ceiling int) (int, bool) {
	raw, present := firstQuery(r.URL.Query(), "limit")
	if !present {
		return fallback, true
	}
	n, valid := parseWhole32(raw)
	if !valid {
		writeHTTPError(w, http.StatusBadRequest)
		return 0, false
	}
	if n <= 0 {
		writeHTTPError(w, http.StatusInternalServerError)
		return 0, false
	}
	return min(int(n), ceiling), true
}

// Trace only fixed stage and error labels. Dependency errors can contain
// search terms, SQL, or other request data.
func traceHubSearchFailure(ctx context.Context, stage string, err error) {
	reason := "error"
	var postgres interface{ SQLState() string }
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = "deadline"
	case errors.Is(err, context.Canceled):
		reason = "canceled"
	case errors.Is(err, frontend.ErrIncompleteSearchRead):
		reason = "incomplete"
	case errors.Is(err, frontend.ErrNotAvailable):
		reason = "unavailable"
	case errors.As(err, &postgres) && postgres.SQLState() == "57014":
		reason = "postgres_query_canceled"
	}
	perftrace.CataloguePhase(ctx, stage+"_failed_"+reason)
}

func (s *Server) writeHubSearchErr(w http.ResponseWriter, r *http.Request, stage string, err error) {
	if !frontend.SearchWasSuperseded(r.Context()) {
		traceHubSearchFailure(r.Context(), stage, err)
	}
	s.writeSearchErr(w, r, err, emptyHubSearch())
}

func (s *Server) handleHubSearch(w http.ResponseWriter, r *http.Request) {
	perftrace.CataloguePhase(r.Context(), "hub_search_scope")
	r, leave := s.enterSearch(r, r.URL.Query().Get("query"))
	defer leave()
	ctx, pending := frontend.WithSearchPending(reqmemo.WithPageSnapshot(r.Context()))
	pr := FromContext(ctx)
	q := r.URL.Query()
	query := q.Get("query")
	if strings.TrimSpace(query) == "" {
		// PMS rejects an empty hub search with its HTML 400 page.
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	limit, valid := searchLimit(w, r, 10, 100)
	if !valid {
		return
	}
	sectionID, _ := strconv.Atoi(q.Get("sectionId"))
	if sectionID > 0 {
		// A title the searched section lists is reported in it.
		ctx = withPreferredSections(ctx, sectionID)
	}
	var scopedSec Section
	scopedSection := false
	fetch := max(limit*2, s.saferFetchCount(pr.User, limit))
	if sectionID > 0 {
		if sec, ok := s.sectionByIDCtx(ctx, sectionID); ok {
			if !isKindSection(sec) && s.canSeeSectionCtx(ctx, pr.User, sec.ID) {
				ctx = frontend.WithSearchView(ctx, strconv.FormatInt(int64(sectionLibraryID(sec)), 10))
			}
			if scope, ok := s.sectionBrowseScope(ctx, sec, pr.User, frontend.Filter{Type: sec.Type}); ok {
				ctx = frontend.WithLibraryVisibilityScope(ctx, scope)
				scopedSec, scopedSection = sec, true
				fetch = min(max(fetch*2, 50), 200)
			} else if sec.PluginID == "" {
				ctx = frontend.WithSearchLibraryFilter(ctx, frontend.Filter{Type: sec.Type})
			}
		}
	}
	ctx = frontend.WithSearchPeopleLimit(ctx, max(64, limit*4))
	readCtx := ctx
	perftrace.CataloguePhase(ctx, "hub_search_candidates")
	// People are searched beside titles; neither waits for the other.
	peopleDone := make(chan peopleSearchResult, 1)
	peopleCtx := frontend.WithSearchPeopleLimit(readCtx, max(64, limit*4))
	go func() {
		plugins := frontend.StartSearchRead(peopleCtx, func(ctx context.Context) peopleSearchResult {
			return s.searchPluginPeople(ctx, pr, query, sectionID, limit, true)
		})
		catPeople := s.searchPeople(peopleCtx, pr, query, sectionID, limit, true)
		plugPeople := frontend.ReadSearchResult(peopleCtx, plugins)
		peopleDone <- mergePeopleSearchResults(catPeople, plugPeople, limit)
	}()
	type localSearchRead struct {
		items    []frontend.Title
		sections map[frontend.RatingKey]Section
		err      error
	}
	_, local := localLibraryScope(ctx)
	var localRead <-chan localSearchRead
	if sectionID <= 0 || local && scopedSection {
		localRead = frontend.StartSearchRead(readCtx, func(ctx context.Context) localSearchRead {
			term := strings.TrimSpace(query)
			if sectionID <= 0 {
				items, sections, err := s.searchLocalTitles(ctx, pr, term, fetch)
				return localSearchRead{items, sections, err}
			}
			if !s.canSeeSectionCtx(ctx, pr.User, scopedSec.ID) {
				return localSearchRead{}
			}
			page, err := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), scopedSec.IDString(), frontend.ItemQuery{
				Filter:  frontend.Filter{Query: term, SaferPlexRating: s.plexMetaOn()},
				Limit:   fetch,
				NoTotal: true,
			})
			for i := range page.Items {
				page.Items[i].SearchScore = fallbackTitleSearchScore(page.Items[i].Title, query)
			}
			return localSearchRead{items: page.Items, err: err}
		})
	}
	type collectionsRead struct {
		items []model.Directory
		best  float64
		more  bool
	}
	var ownedCollections <-chan collectionsRead
	if q.Get("includeCollections") == "1" {
		ownedCollections = frontend.StartSearchRead(readCtx, func(ctx context.Context) collectionsRead {
			items, best, more := s.searchCollections(ctx, pr, query, sectionID, limit)
			return collectionsRead{items, best, more}
		})
	}
	playlistRead := frontend.StartSearchRead(readCtx, func(ctx context.Context) []model.Metadata {
		return s.searchPlaylists(ctx, pr, query, q.Get("contentDirectoryID"), limit)
	})
	// Hub items render as list items (three cast members, directors,
	// genres): the catalogue reads those facts for the titles a hub shows,
	// not every credit, keyword and alternative title, and returns the rest
	// of its window as rows (frontend.SearchCandidates).
	ctx = frontend.WithSearchClient(ctx, s.searchClientID(pr))
	searchCtx, listDetails := s.hubSearchCandidates(frontend.WithSearchListFacts(ctx), pr.User)
	readPluginTitles := func(ctx context.Context) []frontend.Title {
		return s.searchPluginTitles(ctx, pr, query, sectionID, fetch)
	}
	result, pluginItems, err := s.resolveTitleSearch(searchCtx, pr.User, query, withEpisodeSearchType(s.searchTypes(ctx, pr.User, sectionID)), fetch, true, readPluginTitles)
	perftrace.CataloguePhase(ctx, "hub_search_people_join")
	people := frontend.ReadSearchResult(readCtx, peopleDone)
	if err != nil {
		s.writeHubSearchErr(w, r, "hub_search_candidates", err)
		return
	}
	if !local && len(people.seriesRows) > 0 {
		// The people branch already resolved these parents for the same
		// viewer. Use those rows when preparing and painting the title hubs.
		parents := maps.Clone(people.seriesRows)
		existing, _ := ctx.Value(seriesRowsKey{}).(map[frontend.RatingKey]frontend.Title)
		maps.Copy(parents, existing)
		ctx = context.WithValue(ctx, seriesRowsKey{}, parents)
	}
	if scopedSection {
		prefix := min(max(result.AIItems, 0), len(result.Items))
		ai := s.filterSectionMembers(ctx, scopedSec, result.Items[:prefix])
		keyword := s.filterSectionMembers(ctx, scopedSec, result.Items[prefix:])
		result.Items, result.AIItems = frontend.MergeSearchTitleIdentities(ai, keyword)
		for mt, rts := range people.titles {
			people.titles[mt] = s.filterSectionReasoned(ctx, scopedSec, rts)
		}
	}
	if localRead != nil {
		perftrace.CataloguePhase(ctx, "hub_search_local_join")
		localResult := frontend.ReadSearchResult(readCtx, localRead)
		if localResult.err != nil && readCtx.Err() == nil {
			s.writeHubSearchErr(w, r, "hub_search_local_join", localResult.err)
			return
		}
		if len(localResult.items) > 0 {
			if len(localResult.sections) > 0 {
				ctx = context.WithValue(ctx, localSearchSectionsKey{}, localResult.sections)
			}
			pluginItems = append(pluginItems, localResult.items...)
			sort.SliceStable(pluginItems, func(i, j int) bool {
				return pluginItems[i].SearchScore > pluginItems[j].SearchScore
			})
		}
	}
	perftrace.CataloguePhase(ctx, "hub_search_supplements")
	var collections []model.Directory
	var collectionBest float64
	var collectionsMore bool
	if ownedCollections != nil && !(result.CollectionSearch && result.Collection != nil) {
		got := frontend.ReadSearchResult(readCtx, ownedCollections)
		collections, collectionBest, collectionsMore = got.items, got.best, got.more
	}
	playlists := frontend.ReadSearchResult(readCtx, playlistRead)
	if len(result.Items)+len(pluginItems)+len(people.actors)+len(people.directors)+len(collections)+len(playlists) == 0 &&
		result.Collection == nil && pending.WaitLive(readCtx, frontend.SearchReadBudget) && readCtx.Err() == nil {
		pluginItems = readPluginTitles(searchCtx)
	}
	perftrace.CataloguePhase(ctx, "hub_search_selection")
	vibe, isVibe := result.Collection, result.CollectionSearch
	res, aiCount := s.mergePluginSearchResults(query, result.Items, pluginItems, result.AIItems, fetch)
	aiRank := map[frontend.RatingKey]int{}
	for i := 0; i < aiCount; i++ {
		aiRank[res[i].Key] = i
	}
	byType := map[frontend.MediaType][]frontend.Title{}
	for _, t := range res {
		typ := frontend.MediaType(s.plexTypeFor(ctx, &t))
		if typ == "" {
			typ = t.Type
		}
		byType[typ] = append(byType[typ], t)
	}
	allowed := map[frontend.MediaType]bool{}
	for _, t := range s.searchTypes(ctx, pr.User, sectionID) {
		allowed[t] = true
		if t == frontend.TypeShow {
			allowed[frontend.TypeEpisode] = true
		}
		if string(t) == plexBaseArtist {
			allowed[plexBaseAlbum] = true
			allowed[plexBaseTrack] = true
		}
	}
	// PMS returns every result hub, empty ones included: those with results
	// first, best match first, then the rest in searchHubDefs order.
	mc := &model.MediaContainer{}
	var tops []float64 // each hub's best score
	var titlePages []hubRender
	var hubTitles []frontend.Title
	var prepareTitlePages []func([]frontend.Title)
	var titleHubIndices []int
	defs := searchHubDefs
	if len(byType[plexTypeClip]) > 0 {
		allowed[plexTypeClip] = true
		defs = append(slices.Clone(defs), searchHubDef{plexTypeClip, plexTypeClip, musicVideoTitle(pr)})
	}
	detailCtx := ctx
	var completeShowCounts func([]frontend.Title) error
	if reader, ok := s.catalog().(frontend.SearchShowCountsCatalog); ok && listDetails != nil && !local && len(localSearchSections(ctx)) == 0 {
		detailCtx, completeShowCounts = reader.DeferSearchShowCounts(ctx)
	}
	var reasonedRows *frontend.SearchCandidates
	if listDetails != nil {
		reasonedRows = frontend.SearchCandidatesFrom(searchCtx)
	}
	reasonedPages := s.hubReasoned(detailCtx, people, defs, allowed, byType, limit, reasonedRows)
	for _, hd := range defs {
		top := 0.0
		hubMediaType := frontend.MediaType(hd.typ)
		isKindMediaHub := (hd.id == plexBaseArtist || hd.id == plexBaseAlbum || hd.id == plexBaseTrack || hd.id == plexBasePhoto || hd.id == plexTypeClip) &&
			(len(byType[hubMediaType]) > 0 || len(people.titles[hubMediaType]) > 0)
		switch {
		case hd.id == string(frontend.TypeMovie) || hd.id == string(frontend.TypeShow) || hd.id == string(frontend.TypeEpisode) || isKindMediaHub:
			mediaType := frontend.MediaType(hd.typ)
			var items []frontend.Title
			reasons := map[string]reasonedTitle{}
			if allowed[mediaType] {
				peopleByKey := make(map[frontend.RatingKey]reasonedTitle, len(people.titles[mediaType]))
				for _, rt := range people.titles[mediaType] {
					if _, exists := peopleByKey[rt.title.Key]; !exists {
						peopleByKey[rt.title.Key] = rt
					}
				}
				for _, t := range byType[mediaType] {
					items = append(items, t)
					if t.SearchScore < 0.96 {
						if rt, ok := peopleByKey[t.Key]; ok {
							reasons[t.Key.String()] = rt
						}
					}
				}
				var reasoned []frontend.Title
				for _, rt := range reasonedPages[mediaType] {
					reasoned = append(reasoned, rt.title)
					reasons[rt.title.Key.String()] = rt
				}
				items, _ = frontend.MergeSearchTitleIdentities(items, reasoned)
			}
			if mediaType == frontend.TypeEpisode && aiCount == 0 {
				s.getHost().TitleNames.Rank(query, items)
			}
			more := false
			if len(items) > limit {
				items, more = items[:limit], true
			}
			first := len(hubTitles)
			hubTitles = append(hubTitles, items...)
			last := len(hubTitles)
			hubIndex := len(mc.Hub)
			prepareTitlePages = append(prepareTitlePages, func(hydrated []frontend.Title) {
				items := hydrated[first:last:last]
				localSections := localSearchSections(ctx)
				checked := slices.ContainsFunc(items, func(t frontend.Title) bool { return localSections[t.Key].ID != 0 })
				if checked {
					ordinary := slices.DeleteFunc(slices.Clone(items), func(t frontend.Title) bool { return localSections[t.Key].ID != 0 })
					visible := make(map[frontend.RatingKey]bool, len(ordinary))
					for _, t := range s.openableTitles(withStoredPolicy(ctx), pr.User, ordinary, false) {
						visible[t.Key] = true
					}
					items = slices.DeleteFunc(items, func(t frontend.Title) bool {
						return localSections[t.Key].ID == 0 && !visible[t.Key]
					})
				}
				h := frontend.Hub{ID: hd.id, Title: hd.title, Type: mediaType, Items: items, More: more, Style: "shelf"}
				scores := make(map[string]float64, len(items))
				relevant := make(map[string]bool, len(items))
				hubHasAI := false
				bestAIRank := aiCount
				for i := range items {
					rankPos := searchScore(i, len(items))
					if rnk, isAI := aiRank[items[i].Key]; isAI {
						hubHasAI = true
						bestAIRank = min(bestAIRank, rnk)
						scores[items[i].Key.String()] = rankPos
						relevant[items[i].Key.String()] = true
					} else {
						sc := titleSearchScore(&items[i], i, len(items))
						if hubHasAI {
							sc = min(sc, rankPos)
						}
						scores[items[i].Key.String()] = sc
						relevant[items[i].Key.String()] = items[i].SearchScore > 0
					}
				}
				spec := hubSpec{Hub: h, noPromoted: true, membershipChecked: checked}
				if local && scopedSection {
					spec.renderSec = &scopedSec
				}
				hc, vis := s.hubVisibility(ctx, spec, hubCtx{searchIdentity: true})
				prepared := s.prepareHub(ctx, pr, spec, hc, vis)
				paint := prepared.paint
				prepared.paint = func(paintCtx context.Context) model.Hub {
					mh := paint(paintCtx)
					mh.Context, mh.Key, mh.HubKey = "", "", ""
					for i := range mh.Metadata {
						score, ok := scores[mh.Metadata[i].RatingKey]
						if !ok {
							score = searchScore(i, len(mh.Metadata))
						}
						if rt, ok := reasons[mh.Metadata[i].RatingKey]; ok {
							mh.Metadata[i].Reason = rt.reason
							mh.Metadata[i].ReasonID = rt.reasonID
							mh.Metadata[i].ReasonTitle = rt.reasonTitle
							score = searchReasonedScore
						}
						mh.Metadata[i].Score = strconv.FormatFloat(reportedScore(score), 'f', 5, 64)
						if relevant[mh.Metadata[i].RatingKey] {
							top = max(top, score)
						}
					}
					if hubHasAI && len(mh.Metadata) > 0 {
						top = max(top, 1.9-float64(bestAIRank)*0.001)
					}
					tops[hubIndex] = top
					return mh
				}
				titlePages = append(titlePages, prepared)
				titleHubIndices = append(titleHubIndices, hubIndex)
			})
			mc.Hub = append(mc.Hub, model.Hub{})
		case hd.id == "collection":
			mh := model.Hub{
				Title:         hd.title,
				Type:          hd.typ,
				HubIdentifier: hd.id,
				Style:         "shelf",
			}
			if isVibe && vibe != nil {
				mh.Directory = []model.Directory{s.collectionDirectory(ctx, vibe)}
				mh.Size = len(mh.Directory)
				if aiCount > 0 {
					top = 2.0
				} else {
					top = searchPersonExactScore
				}
			} else if q.Get("includeCollections") == "1" {
				mh.Directory = collections
				mh.Size = len(collections)
				mh.More = collectionsMore
				top = collectionBest
			}
			mc.Hub = append(mc.Hub, mh)
		case hd.id == "playlist":
			mh := model.Hub{Title: hd.title, Type: hd.typ, HubIdentifier: hd.id, Style: "shelf"}
			mh.Metadata = playlists
			mh.Size = len(mh.Metadata)
			if mh.Size > 0 {
				top, _ = strconv.ParseFloat(mh.Metadata[0].Score, 64)
			}
			mc.Hub = append(mc.Hub, mh)
		case hd.id == "actor":
			dirs := people.actors
			scores := rankDirectories(dirs, people.actorScores)
			stampDirectoryScores(dirs, scores)
			if len(scores) > 0 {
				top = scores[0]
			}
			mc.Hub = append(mc.Hub, model.Hub{
				Title:         hd.title,
				Type:          hd.typ,
				HubIdentifier: hd.id,
				Size:          len(dirs),
				More:          people.actorsMore,
				Style:         "shelf",
				Directory:     dirs,
			})
		case hd.id == "director":
			dirs := people.directors
			scores := rankDirectories(dirs, people.directorScores)
			stampDirectoryScores(dirs, scores)
			if len(scores) > 0 {
				top = scores[0]
			}
			mc.Hub = append(mc.Hub, model.Hub{
				Title:         hd.title,
				Type:          hd.typ,
				HubIdentifier: hd.id,
				Size:          len(dirs),
				More:          people.directorsMore,
				Style:         "shelf",
				Directory:     dirs,
			})
		default:
			mc.Hub = append(mc.Hub, hd.emptyHub())
		}
		tops = append(tops, top)
	}
	if listDetails != nil {
		perftrace.CataloguePhase(ctx, "hub_search_list_details")
		if hubTitles, err = listDetails(detailCtx, hubTitles); err != nil {
			s.writeHubSearchErr(w, r, "hub_search_list_details", err)
			return
		}
	}
	if completeShowCounts != nil {
		perftrace.CataloguePhase(ctx, "hub_search_show_counts")
		if err = completeShowCounts(hubTitles); err != nil {
			s.writeHubSearchErr(w, r, "hub_search_show_counts", err)
			return
		}
	}
	// Prime stored row facts across the final title window. Each hub still
	// applies its own policy and ordering from the same request snapshot.
	perftrace.CataloguePhase(ctx, "hub_search_page_preparation")
	if loader, ok := s.catalog().(frontend.RowFactsLoader); ok && len(hubTitles) > 0 {
		loader.LoadRowFacts(ctx, hubTitles)
	}
	for _, prepare := range prepareTitlePages {
		prepare(hubTitles)
	}
	// Read watch, artwork and playback facts once across the selected hubs.
	if source, ok := s.svc().subtitles.(frontend.CachedEpisodeSidecarBatch); ok {
		var titles []frontend.Title
		for _, page := range titlePages {
			titles = append(titles, page.titles...)
		}
		ctx = source.WithCachedEpisodeSidecars(ctx, titles)
	}
	perftrace.CataloguePhase(ctx, "hub_search_render")
	for j, hub := range s.paintHubPages(ctx, pr, titlePages) {
		mc.Hub[titleHubIndices[j]] = hub
	}
	orderSearchHubs(mc.Hub, tops)
	if sectionID <= 0 {
		perftrace.CataloguePhase(ctx, "hub_search_live_tv")
		s.appendLiveSearchHubs(r, mc, query, limit)
	}
	uniqueHubSearchTitles(mc.Hub)
	mc.Size = len(mc.Hub)
	if pr.versionErr != nil {
		traceHubSearchFailure(ctx, "hub_search_versions", pr.versionErr)
	} else {
		perftrace.CataloguePhase(ctx, "hub_search_response")
	}
	s.write(w, r, mc)
}

// searchStrongMatch is the relevance from which a hub's best result moves
// the hub ahead of PMS's fixed hub order, as PMS does: the title the viewer
// typed, a title it begins, a person by full name. Hubs holding only weak
// matches (PMS's 0.33) keep their place.
const searchStrongMatch = 0.5

// orderSearchHubs moves hubs whose best result is a strong match (tops)
// to the front, best first, and leaves the rest in their given order.
func orderSearchHubs(hubs []model.Hub, tops []float64) {
	idx := make([]int, len(hubs))
	for i := range idx {
		idx[i] = i
	}
	key := func(i int) float64 {
		if tops[i] < searchStrongMatch {
			return 0
		}
		return tops[i]
	}
	sort.SliceStable(idx, func(a, b int) bool { return key(idx[a]) > key(idx[b]) })
	ordered := make([]model.Hub, len(hubs))
	for i, j := range idx {
		ordered[i] = hubs[j]
	}
	copy(hubs, ordered)
}

// searchScore is a descending relevance score for the i-th of n results.
func searchScore(i, n int) float64 {
	return 1 - float64(i)/float64(n+1)
}

// handleSearch is the legacy flat /search?query=.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	r, leave := s.enterSearch(r, r.URL.Query().Get("query"))
	defer leave()
	ctx := reqmemo.WithPageSnapshot(r.Context())
	pr := FromContext(ctx)
	q := r.URL.Query()
	limit := 50
	if n, _ := strconv.Atoi(q.Get("limit")); n > 0 {
		limit = min(n, 200)
	}
	res, err := s.runSearch(ctx, pr, q.Get("query"), 0, limit)
	if err != nil {
		s.writeSearchErr(w, r, err, libraryContainer())
		return
	}
	mc := libraryContainer()
	mc.Metadata = uniqueSearchRows(s.renderTitles(ctx, pr, res, renderOpts{media: true, searchIdentity: true}), func(i int, row *model.Metadata) wireSearchTitle {
		return wireSearchTitle{metadata: row, score: searchScore(i, len(res))}
	})
	mc.Size = len(mc.Metadata)
	s.write(w, r, mc)
}

type librarySearchFilter struct {
	filtered             bool
	allow                map[frontend.MediaType]bool
	wantPeople           bool
	wantCollections      bool
	wantOwnedCollections bool
	wantPlaylists        bool
	wantSeasons          bool
	wantEpisodes         bool
	wantLiveTV           bool
}

// parseLibrarySearchTypes parses all searchTypes query values (both comma-
// separated lists and repeated parameters) case-insensitively.
func parseLibrarySearchTypes(q url.Values) librarySearchFilter {
	var f librarySearchFilter
	if q.Get("includeCollections") == "1" {
		f.wantCollections = true
		f.wantOwnedCollections = true
	}
	for _, raw := range q["searchTypes"] {
		for _, tok := range strings.Split(raw, ",") {
			tok = strings.ToLower(strings.TrimSpace(tok))
			if tok == "" {
				continue
			}
			f.filtered = true
			if f.allow == nil {
				f.allow = map[frontend.MediaType]bool{}
			}
			switch tok {
			case "movies", "movie":
				f.allow[frontend.TypeMovie] = true
				f.wantPlaylists = true
			case "collections", "collection":
				f.wantCollections = true
				f.wantOwnedCollections = true
			case "tv", "shows", "show":
				f.allow[frontend.TypeShow] = true
				f.allow[frontend.TypeEpisode] = true
				f.wantPlaylists = true
			case "seasons", "season":
				f.allow[frontend.TypeSeason] = true
				f.wantSeasons = true
			case "episodes", "episode":
				f.allow[frontend.TypeEpisode] = true
				f.wantEpisodes = true
			case "music":
				f.allow[plexBaseArtist] = true
				f.allow[plexBaseAlbum] = true
				f.allow[plexBaseTrack] = true
				f.allow[plexTypeClip] = true
			case "clip", "clips", "musicvideo", "musicvideos":
				f.allow[plexTypeClip] = true
			case "artists", "artist":
				f.allow[plexBaseArtist] = true
			case "albums", "album":
				f.allow[plexBaseAlbum] = true
			case "tracks", "track":
				f.allow[plexBaseTrack] = true
			case "photos", "photo":
				f.allow[plexBasePhoto] = true
			case "people", "person", "actors", "actor", "directors", "director":
				f.wantPeople = true
			case "playlists", "playlist":
				f.wantPlaylists = true
			case "livetv", "channels", "channel":
				f.wantLiveTV = true
			}
		}
	}
	if !f.filtered {
		f.wantPeople = true
		f.wantCollections = true
		f.wantPlaylists = true
		f.wantLiveTV = true
	}
	return f
}

// handleLibrarySearch is /library/search, used by the newer apps: results
// wrapped in SearchResult with a score.
func (s *Server) handleLibrarySearch(w http.ResponseWriter, r *http.Request) {
	r, leave := s.enterSearch(r, r.URL.Query().Get("query"))
	defer leave()
	ctx, pending := frontend.WithSearchPending(r.Context())
	readCtx := ctx
	pr := FromContext(ctx)
	q := r.URL.Query()
	query := q.Get("query")
	limit, valid := searchLimit(w, r, 50, 200)
	if !valid {
		return
	}
	sf := parseLibrarySearchTypes(q)
	// People and Live TV are searched beside titles when the request wants them.
	var peopleDone chan peopleSearchResult
	if sf.wantPeople {
		peopleDone = make(chan peopleSearchResult, 1)
		peopleCtx := readCtx
		go func() {
			plugins := frontend.StartSearchRead(peopleCtx, func(ctx context.Context) peopleSearchResult {
				return s.searchPluginPeople(ctx, pr, query, 0, limit, false)
			})
			catPeople := s.searchPeople(peopleCtx, pr, query, 0, limit, false)
			plugPeople := frontend.ReadSearchResult(peopleCtx, plugins)
			peopleDone <- mergePeopleSearchResults(catPeople, plugPeople, limit)
		}()
	}
	var liveDone chan liveLibrarySearchResult
	if sf.wantLiveTV {
		liveDone = make(chan liveLibrarySearchResult, 1)
		liveReq := r.WithContext(readCtx)
		go func() {
			liveDone <- s.searchLiveTVLibrary(liveReq, pr, query, limit)
		}()
	}
	baseTypes := s.searchTypes(ctx, pr.User, 0)
	queryTypes := withEpisodeSearchType(baseTypes)
	if sf.filtered {
		queryTypes = nil
		hasShow := false
		for _, mt := range baseTypes {
			if mt == frontend.TypeShow {
				hasShow = true
			}
			if sf.allow[mt] {
				queryTypes = append(queryTypes, mt)
			}
		}
		if hasShow {
			if sf.wantSeasons && !slices.Contains(queryTypes, frontend.TypeSeason) {
				queryTypes = append(queryTypes, frontend.TypeSeason)
			}
			if sf.allow[frontend.TypeEpisode] && !slices.Contains(queryTypes, frontend.TypeEpisode) {
				queryTypes = append(queryTypes, frontend.TypeEpisode)
			}
		}
	}
	fetch := s.saferFetchCount(pr.User, limit)
	var pluginItems []frontend.Title
	wantPluginTitles := !sf.filtered || len(sf.allow) > 0
	readPluginTitles := func(ctx context.Context) []frontend.Title {
		items := s.searchPluginTitles(ctx, pr, query, 0, limit)
		if sf.filtered {
			items = slices.DeleteFunc(items, func(t frontend.Title) bool {
				return !sf.allow[t.Type] && !sf.allow[frontend.MediaType(s.plexTypeFor(ctx, &t))]
			})
		}
		return items
	}
	if !wantPluginTitles {
		readPluginTitles = nil
	}
	ctx = frontend.WithSearchClient(ctx, s.searchClientID(pr))
	// /library/search renders titles as list items (no trailers, keywords,
	// or full cast). Request visibility-only candidate rows here and hydrate
	// list facts only for the <= limit titles that survive final ranking.
	ctx = reqmemo.WithPageSnapshot(ctx)
	searchCtx, listDetails := s.hubSearchCandidates(frontend.WithSearchListFacts(ctx), pr.User)
	var result frontend.SearchResults
	var err error
	if len(queryTypes) > 0 {
		result, pluginItems, err = s.resolveTitleSearch(searchCtx, pr.User, query, queryTypes, fetch, true, readPluginTitles)
	} else {
		var plugins <-chan []frontend.Title
		if readPluginTitles != nil {
			plugins = frontend.StartSearchRead(readCtx, readPluginTitles)
		}
		if sf.wantCollections && len(baseTypes) > 0 {
			result, err = s.searchExperience(ctx).Resolve(searchCtx, pr.User, query, baseTypes, fetch, true)
		}
		if plugins != nil {
			pluginItems = frontend.ReadSearchResult(readCtx, plugins)
		}
	}
	var people peopleSearchResult
	if peopleDone != nil {
		people = frontend.ReadSearchResult(readCtx, peopleDone)
	}
	var live liveLibrarySearchResult
	if liveDone != nil {
		live = frontend.ReadSearchResult(readCtx, liveDone)
	}
	if err != nil {
		s.writeSearchErr(w, r, err, &model.MediaContainer{})
		return
	}
	var collections []model.Directory
	if sf.wantOwnedCollections {
		collections, _, _ = s.searchCollections(ctx, pr, query, 0, limit)
	}
	var playlists []model.Metadata
	if sf.wantPlaylists {
		directories := q.Get("contentDirectoryID")
		if directories == "" && sf.filtered && (sf.allow[frontend.TypeMovie] || sf.allow[frontend.TypeShow]) {
			var ids []string
			for _, sec := range s.userSectionsCtx(ctx, pr.User) {
				if sec.Type == frontend.TypeMovie && sf.allow[frontend.TypeMovie] || sec.Type == frontend.TypeShow && sf.allow[frontend.TypeShow] {
					ids = append(ids, strconv.Itoa(sec.ID))
				}
			}
			directories = strings.Join(ids, ",")
		}
		playlists = s.searchPlaylists(ctx, pr, query, directories, limit)
	}
	if readPluginTitles != nil && len(result.Items)+len(pluginItems)+len(people.actors)+len(people.directors)+len(live.results)+len(collections)+len(playlists) == 0 &&
		!(sf.wantCollections && result.CollectionSearch && result.Collection != nil) &&
		pending.WaitLive(readCtx, frontend.SearchReadBudget) && readCtx.Err() == nil {
		pluginItems = readPluginTitles(searchCtx)
	}
	vibe, isVibe := result.Collection, result.CollectionSearch
	res, aiCount := s.mergePluginSearchResults(query, result.Items, pluginItems, result.AIItems, fetch)
	aiKeys := map[frontend.RatingKey]bool{}
	for i := 0; i < aiCount; i++ {
		aiKeys[res[i].Key] = true
	}
	if sf.filtered {
		if len(sf.allow) == 0 {
			res = nil
		} else {
			filtered := res[:0:0]
			for _, t := range res {
				if sf.allow[t.Type] || sf.allow[frontend.MediaType(s.plexTypeFor(ctx, &t))] {
					filtered = append(filtered, t)
				}
			}
			res = filtered
		}
	}
	// Both sets of results use the same series policy. Keep the parents
	// available when the final flat page is rendered as well.
	ctx = s.withSeriesRows(ctx, pr.User, res)
	storedCtx := withStoredPolicy(ctx)
	vis := s.visibilityCtx(storedCtx)
	filterOpenable := func(ts []frontend.Title) []frontend.Title {
		if len(ts) == 0 {
			return nil
		}
		return s.openableTitlesWith(storedCtx, vis, pr.User, ts, false)
	}
	type librarySearchEntry struct {
		sr       model.SearchResult
		raw      float64
		leads    bool // by its name, as in the catalogue's order
		titleKey frontend.RatingKey
	}
	var leading []librarySearchEntry
	var leadingTitles []frontend.Title
	if aiCount > 0 {
		var aiTitles, kwTitles []frontend.Title
		for _, t := range res {
			if aiKeys[t.Key] {
				aiTitles = append(aiTitles, t)
			} else {
				kwTitles = append(kwTitles, t)
			}
		}
		res = kwTitles
		aiTitles = filterOpenable(aiTitles)
		if len(aiTitles) > limit {
			aiTitles = aiTitles[:limit]
		}
		leadingTitles = aiTitles
		for i := range aiTitles {
			sc := max(0.96, math.Round((1-float64(i)*0.0001)*10000)/10000)
			leading = append(leading, librarySearchEntry{
				sr:       model.SearchResult{Score: sc},
				raw:      sc,
				titleKey: aiTitles[i].Key,
			})
		}
		if isVibe && vibe != nil && sf.wantCollections {
			d := s.collectionDirectory(ctx, vibe)
			sc := 0.96
			if len(leading) == 0 {
				sc = 1
			}
			leading = append(leading, librarySearchEntry{
				sr:  model.SearchResult{Score: sc, Directory: &d},
				raw: sc,
			})
		}
	}
	var peopleDirs []model.Directory
	var peopleScores []float64
	if sf.wantPeople {
		peopleDirs = append(peopleDirs, people.actors...)
		peopleDirs = append(peopleDirs, people.directors...)
		peopleScores = append(append(peopleScores, people.actorScores...), people.directorScores...)
	}
	scores := make(map[string]float64, len(res))
	for i := range res {
		scores[res[i].Key.String()] = titleSearchScore(&res[i], i, len(res)+len(peopleDirs))
	}
	res = filterOpenable(res)
	kwByKey := make(map[frontend.RatingKey]frontend.Title, len(res))
	totalRanked := len(res) + len(peopleDirs)
	entries := make([]librarySearchEntry, 0, totalRanked)
	leads := s.getHost().TitleNames.Leads(query)
	for i := range res {
		kwByKey[res[i].Key] = res[i]
		score, ok := scores[res[i].Key.String()]
		if !ok {
			score = searchScore(i, totalRanked)
		}
		entries = append(entries, librarySearchEntry{
			sr:       model.SearchResult{Score: math.Round(reportedScore(score)*10000) / 10000},
			raw:      score,
			titleKey: res[i].Key,
			leads:    leads(res[i]),
		})
	}
	for i := range peopleDirs {
		d := peopleDirs[i]
		entries = append(entries, librarySearchEntry{
			sr:  model.SearchResult{Score: math.Round(peopleScores[i]*10000) / 10000, Directory: &d},
			raw: peopleScores[i],
		})
	}
	if sf.wantOwnedCollections {
		seenCol := map[string]bool{}
		if isVibe && vibe != nil {
			seenCol["/library/collections/"+vibe.Key.String()+"/children"] = true
		}
		for _, d := range collections {
			if seenCol[d.Key] {
				continue
			}
			seenCol[d.Key] = true
			sc := playlistSearchScore(d.Title, query)
			if sc <= 0 {
				sc = 0.5
			}
			dir := d
			entries = append(entries, librarySearchEntry{
				sr:  model.SearchResult{Score: math.Round(sc*10000) / 10000, Directory: &dir},
				raw: sc,
			})
		}
	}
	for _, m := range playlists {
		md := m
		score, _ := strconv.ParseFloat(md.Score, 64)
		md.Score = ""
		entries = append(entries, librarySearchEntry{
			sr:  model.SearchResult{Score: score, Metadata: &md},
			raw: score,
		})
	}
	var matchedChannels []librarySearchEntry
	for i := range live.results {
		entry := librarySearchEntry{
			sr:  live.results[i],
			raw: live.scores[i],
		}
		if entry.raw >= liveChannelMatchRawFloor {
			matchedChannels = append(matchedChannels, entry)
		} else {
			entries = append(entries, entry)
		}
	}
	// Keep matched channels and their on-now airings ahead of the library.
	sort.SliceStable(matchedChannels, func(i, j int) bool { return matchedChannels[i].raw > matchedChannels[j].raw })
	// PMS lists every result best match first.
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].leads != entries[j].leads {
			return entries[i].leads
		}
		return entries[i].raw > entries[j].raw
	})
	for i := range entries {
		if len(leading) > 0 && entries[i].sr.Score > 0.95 {
			entries[i].sr.Score = 0.95
		} else if live.hasChannelMatches && entries[i].sr.Score > 0.98 {
			entries[i].sr.Score = 0.98
		}
	}
	var combined []librarySearchEntry
	if len(leading) > 0 {
		combined = append(leading, entries...)
	} else {
		combined = entries
		if isVibe && vibe != nil && sf.wantCollections {
			d := s.collectionDirectory(ctx, vibe)
			combined = append(combined, librarySearchEntry{
				sr:  model.SearchResult{Score: 1, Directory: &d},
				raw: 1,
			})
		}
	}
	combined = append(matchedChannels, combined...)
	// A flat search has one window across every result family.
	if len(combined) > limit {
		combined = combined[:limit]
	}
	aiByKey := make(map[frontend.RatingKey]frontend.Title, len(leadingTitles))
	for _, t := range leadingTitles {
		aiByKey[t.Key] = t
	}
	surviving := make([]frontend.Title, 0, len(combined))
	savedKeywords := make(map[frontend.RatingKey][]string)
	for _, e := range combined {
		if e.titleKey == 0 {
			continue
		}
		t, ok := aiByKey[e.titleKey]
		if !ok {
			t, ok = kwByKey[e.titleKey]
		}
		if !ok {
			continue
		}
		if len(t.Keywords) > 0 {
			savedKeywords[t.Key] = t.Keywords
		}
		surviving = append(surviving, t)
	}
	mdByKey := make(map[string]model.Metadata, len(surviving))
	if len(surviving) > 0 {
		if listDetails != nil {
			if surviving, err = listDetails(ctx, surviving); err != nil {
				s.writeSearchErr(w, r, err, &model.MediaContainer{})
				return
			}
			for i := range surviving {
				if len(surviving[i].Keywords) == 0 {
					if kw := savedKeywords[surviving[i].Key]; len(kw) > 0 {
						surviving[i].Keywords = kw
					}
				}
			}
		}
		rendered := s.renderTitles(ctx, pr, surviving, renderOpts{media: true, searchIdentity: true})
		for i := range rendered {
			// PMS names the section here but sends no section id or key.
			rendered[i].LibrarySectionID, rendered[i].LibrarySectionKey = 0, ""
			mdByKey[rendered[i].RatingKey] = rendered[i]
		}
	}
	mc := &model.MediaContainer{SearchResult: make([]model.SearchResult, 0, len(combined))}
	for _, e := range combined {
		if e.titleKey != 0 {
			md, ok := mdByKey[e.titleKey.String()]
			if !ok {
				continue
			}
			e.sr.Metadata = &md
		}
		mc.SearchResult = append(mc.SearchResult, e.sr)
	}
	mc.SearchResult = uniqueSearchRows(mc.SearchResult, func(_ int, row *model.SearchResult) wireSearchTitle {
		return wireSearchTitle{metadata: row.Metadata, score: row.Score}
	})
	mc.Size = len(mc.SearchResult)
	s.write(w, r, mc)
}
