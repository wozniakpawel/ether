package plex

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/homefilter"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

func isVideoSection(sec Section) bool {
	return sec.PluginID == "" && (sec.Type == frontend.TypeMovie || sec.Type == frontend.TypeShow)
}

func isPluginKindSection(sec Section) bool {
	return sec.PluginID != ""
}

func isCustomTVSection(sec Section) bool {
	return sec.Type == frontend.TypeShow && isKindSection(sec) && !isPluginKindSection(sec)
}

func parseContentDirectories(raw string) ([]int, bool) {
	var ids []int
	playlists := false
	for _, token := range strings.Split(raw, ",") {
		token = strings.TrimSpace(token)
		if token == "playlists" {
			playlists = true
			continue
		}
		if n, err := strconv.Atoi(token); err == nil && n > 0 {
			ids = append(ids, n)
		}
	}
	return ids, playlists
}

func (s *Server) allowedContentSections(ctx context.Context, u *frontend.User, ids []int) []Section {
	var out []Section
	seen := map[int]bool{}
	access := s.viewerSectionAccess(ctx, u)
	for _, id := range ids {
		if seen[id] {
			continue
		}
		if sec, ok := access.byID[id]; ok && (isVideoSection(sec) || isKindSection(sec)) {
			seen[id] = true
			out = append(out, sec)
		}
	}
	return out
}

func (s *Server) allowedSectionIDs(ctx context.Context, u *frontend.User, ids []int) []int {
	secs := s.allowedContentSections(ctx, u, ids)
	out := make([]int, len(secs))
	for i, sec := range secs {
		out[i] = sec.ID
	}
	return out
}

// firstPinnedSectionID resolves the single library section on Home that owns
// cross-library Continue Watching / On Deck when excludeContinueWatching is
// not set. Unknown, non-video, or unauthorized directory tokens are skipped;
// when pinned names none, the viewer's first accessible video section wins.
func (s *Server) firstPinnedSectionID(ctx context.Context, u *frontend.User, pinned string) int {
	access := s.viewerSectionAccess(ctx, u)
	for _, token := range strings.Split(pinned, ",") {
		id, err := strconv.Atoi(strings.TrimSpace(token))
		if err != nil || id <= 0 {
			continue
		}
		if sec, ok := access.byID[id]; ok && isVideoSection(sec) {
			return sec.ID
		}
	}
	sections := access.ordered
	for _, sec := range sections {
		if isVideoSection(sec) {
			return sec.ID
		}
	}
	// A viewer with only plugin libraries still needs a Home anchor.
	for _, id := range parseSectionList(pinned) {
		if _, ok := access.byID[id]; ok {
			return id
		}
	}
	if len(sections) > 0 {
		return sections[0].ID
	}
	return 0
}

// libraryHubID is a row's hub id inside one library's block, <rowID>@<lib>,
// so the blocks of two pinned libraries (and their promoted library pages)
// never emit the same hubIdentifier. Cross-library rows keep their id, PMS's
// own section rows (movie.recentlyadded.<section>, …) keep the identity
// clients know them by, and a page row the engine built for one library
// already carries its @lib.
func libraryHubID(id string, sec Section) string {
	if id == "" || isCrossLibraryHub(id) || pmsBuiltInHub(id) {
		return id
	}
	if strings.Contains(id, "@") {
		return id
	}
	return id + "@" + strconv.FormatInt(int64(sectionLibraryID(sec)), 10)
}

// rowHubID is the producer's row id behind a library block's hub id.
func rowHubID(id string) string {
	base, _, _ := strings.Cut(id, "@")
	return base
}

// candidateHubIDs returns id followed by its producer row id, so
// /hubs/items continuations still resolve after emittedHubs expires or the
// server restarts.
func candidateHubIDs(id string) []string {
	if base := rowHubID(id); base != id {
		return []string{id, base}
	}
	return []string{id}
}

func matchHubID(hID string, candidates []string) bool {
	for _, c := range candidates {
		if hID == c {
			return true
		}
	}
	return false
}

func (s *Server) handleSectionHubs(w http.ResponseWriter, r *http.Request) {
	s.sectionHubs(w, r, false, false)
}

func (s *Server) handlePromotedSectionHubs(w http.ResponseWriter, r *http.Request) {
	s.sectionHubs(w, r, true, false)
}

type manageSectionHubsKey struct{}

func (s *Server) handleManageSectionHubs(w http.ResponseWriter, r *http.Request) {
	s.sectionHubs(w, r.WithContext(context.WithValue(r.Context(), manageSectionHubsKey{}, true)), false, true)
}

func (s *Server) sectionHubs(w http.ResponseWriter, r *http.Request, promotedOnly, manage bool) {
	sec, ok := s.sectionParam(w, r)
	if !ok {
		return
	}
	traceSectionHubPhase(r.Context(), "section_hubs_cache_lookup")
	selection := homeHubSelection{onlyTransient: r.URL.Query().Get("onlyTransient") == "1"}
	finalize := func(r *http.Request, mc *model.MediaContainer) {
		finalizeHomeHubs(FromContext(r.Context()), mc, countParam(r, 12), func(row model.Hub) bool {
			return selection.keep(row.HubIdentifier)
		})
		if manage {
			mc.Hub = slices.Clone(mc.Hub)
			for n := range mc.Hub {
				row := &mc.Hub[n]
				row.Identifier = row.HubIdentifier
				row.PromotedToRecommended = model.Ptr(true)
				row.PromotedToOwnHome = model.Ptr(row.Promoted != nil && *row.Promoted)
				row.PromotedToSharedHome = row.PromotedToOwnHome
				row.Size, row.More, row.TotalSize = 0, false, nil
				row.Metadata, row.Directory = nil, nil
			}
		}
	}

	scope := frontend.SectionHubScope{Library: sec.LibraryID, Media: sec.Type}
	if scope.Library == 0 {
		scope.Library = frontend.LibraryID(sec.ID)
	}
	if sec.Mixed {
		scope.Media = ""
	}
	r = r.WithContext(frontend.WithSectionHubScope(frontend.WithPublishedAvailability(s.exp().NoProviderWait(r.Context())), scope))
	route := "hubs/sections/" + strconv.Itoa(sec.ID)
	if promotedOnly {
		route += "/promoted"
	}
	if manage {
		route += "/manage"
	}
	s.serveHome(w, r, route, func(ctx context.Context, r *http.Request) homeBuild {
		if manage {
			r = r.WithContext(context.WithValue(ctx, manageSectionHubsKey{}, true))
		}
		finish := func(b homeBuild) homeBuild {
			traceSectionHubPhase(ctx, "section_hubs_finalize")
			finalize(r, b.mc)
			if manage {
				b.served = nil
			}
			traceSectionHubPhase(ctx, "section_hubs_response")
			return b
		}
		if sec.ID == catchUpSectionID {
			mc := s.catchUpSectionHubs(r, sec, promotedOnly)
			return finish(homeBuild{mc: mc, section: sec.ID})
		}
		return finish(s.buildSectionHubs(r, sec, promotedOnly))
	})
}

type pluginSectionPaint struct {
	uncacheable bool
	err         error
	pages       []hubRender
	layout      []frontend.NeutralHomeRow
	served      map[string]frontend.Hub
}

func (p pluginSectionPaint) rows(painted []model.Hub) []model.Hub {
	var out []model.Hub
	for i, row := range painted {
		if row.Size > 0 {
			out = append(out, presentHub(row, p.layout[i]))
		}
	}
	return out
}

// preparePluginSectionHubs prepares a plugin library's first rows tab,
// already arranged by that page (order, length, Look), with their own row
// ids, drawn the way each row's Present asks.
func (s *Server) preparePluginSectionHubs(ctx context.Context, pr *Request, sec Section, visibleCount int, wait pluginShelfRowsWait) pluginSectionPaint {
	markHomePluginRead(ctx)
	if visibleCount <= 0 {
		return pluginSectionPaint{}
	}
	if wait == nil {
		reader, ok := s.exp().(frontend.PluginLibraryRowsReader)
		if !ok {
			return pluginSectionPaint{}
		}
		wait = func() (frontend.PluginShelfRows, bool, error) {
			return s.readPluginShelfRows(ctx, pr, sec, reader, nil)
		}
	}
	result, stale, err := wait()
	if err != nil {
		s.log.Warn("plugin section rows", "section", sec.ID, "err", err)
		return pluginSectionPaint{err: err}
	}
	secCopy := sec
	vis := s.sectionVisibility(ctx, sec)
	uncacheable := stale || result.ScanTruncated
	plan := pluginSectionPaint{uncacheable: uncacheable, served: map[string]frontend.Hub{}}
	for _, row := range result.Rows {
		rawItems := pluginShelfTitles(row)
		if len(rawItems) == 0 {
			continue
		}
		items := s.openableTitlesWith(withStoredPolicy(ctx), vis, pr.User, rawItems, shelfContainsAll(ctx, rawItems))
		if len(items) == 0 {
			continue
		}
		hubType := sec.Type
		if hubType == plexBaseArtist && !slices.ContainsFunc(rawItems, func(title frontend.Title) bool {
			return kindTypeForBase(plexBaseArtist, string(title.Type), &title) != plexTypeClip
		}) {
			hubType = plexTypeClip
		}
		fh := frontend.Hub{ID: row.ID, Title: row.Title, TitleMessage: row.TitleMessage, Type: hubType, Items: items, Promoted: true}
		hc := hubCtx{section: sec.ID}
		key := hubItemsKey(fh, hc)
		if !uncacheable {
			spec := hubSpec{Hub: fh, renderSec: &secCopy, membershipChecked: true}
			h, shelfHC, _ := hubShelfContext(spec, hc)
			members, generation := s.shelfSnapshot(ctx, pr, h, shelfHC, func(context.Context) ([]frontend.Title, []model.Metadata) {
				return items, shelfIdentities(items)
			})
			if generation != "" {
				items = members
				if len(items) > visibleCount {
					key = shelfURL(key, generation)
				}
			}
		}
		total := len(items)
		items, fh.Items = items[:min(total, visibleCount)], items
		plan.layout = append(plan.layout, frontend.NeutralHomeRow{Present: row.Layout.Present})
		plan.pages = append(plan.pages, hubRender{titles: items, paint: func(ctx context.Context) model.Hub {
			byKey := make(map[string]*frontend.Title, len(items))
			for i := range items {
				byKey[items[i].Key.String()] = &items[i]
			}
			md := s.renderTitles(ctx, pr, items, renderOpts{media: true, storedOnly: true, vis: &vis, section: &secCopy, membershipChecked: true})
			if len(md) == 0 {
				return model.Hub{}
			}
			keys := make([]string, 0, len(md))
			for i := range md {
				md[i].Type = kindTypeForBase(string(sec.Type), md[i].Type, byKey[md[i].RatingKey])
				keys = append(keys, md[i].RatingKey)
			}
			mh := model.Hub{
				HubKey:        "/library/metadata/" + strings.Join(keys, ","),
				Key:           key,
				Title:         row.TitleMessage.Render(pr.RowLocale, row.Title),
				Type:          string(hubType),
				HubIdentifier: row.ID,
				Context:       "hub." + string(sec.Type) + "." + pluginRowContext(row.ID),
				Size:          len(md),
				More:          row.ScanTruncated || total > len(md),
				Style:         "shelf",
				Promoted:      model.Ptr(true),
				Metadata:      md,
			}
			if !row.ScanTruncated {
				mh.TotalSize = model.Ptr(total)
			}
			if mh.More {
				mh.HubKey = pageableHubKey(mh.HubKey, mh.Key)
			}
			plan.served[row.ID] = fh
			return mh
		}})
	}
	return plan
}

// pluginRowContext is the Plex context suffix of a plugin library row
// ("plugin:<view>:shelf:<key>" → "shelf"); the prefix is the library's Plex
// base type, which Plex clients read.
func pluginRowContext(id string) string {
	parts := strings.Split(id, ":")
	if len(parts) < 3 || parts[2] == "" {
		return "recentlyadded"
	}
	return strings.ToLower(parts[2])
}

// Keep the phase that was active when the request stopped, even when the
// builder continues assembling fallback rows on the canceled context.
func traceSectionHubPhase(ctx context.Context, phase string) {
	if ctx.Err() == nil {
		perftrace.CataloguePhase(ctx, phase)
	}
}

func (s *Server) buildSectionHubs(r *http.Request, sec Section, promotedOnly bool) homeBuild {
	batch := &shelfBatch{}
	ctx := withStoredPolicy(context.WithValue(r.Context(), shelfBatchKey{}, batch))
	defer func() {
		if ctx.Err() == nil {
			s.enqueueShelves(batch.records)
		}
	}()
	pr := FromContext(ctx)
	visibleCount := countParam(r, 12)
	mc := hubContainer()
	mc.LibrarySectionID = model.Ptr(sec.ID)
	mc.LibrarySectionTitle = sec.Title
	mc.LibrarySectionUUID = sec.UUID
	if isPluginKindSection(sec) {
		hubCtx := ctx
		if !promotedOnly {
			hubCtx = frontend.WithPluginLibraryOpen(ctx)
		}
		plan := s.preparePluginSectionHubs(hubCtx, pr, sec, visibleCount, nil)
		hubs := plan.rows(s.paintHomePages(ctx, pr, plan.pages, nil))
		if hub := readPaintedHomeHub(ctx, pr, func(ctx context.Context) model.Hub {
			return s.sectionMusicVideoHub(ctx, pr, sec, visibleCount)
		}); hub.Size > 0 {
			hubs = append(hubs, hub)
		}
		err := pluginPageError(ctx, plan.err, len(hubs))
		if err == nil {
			err = ctx.Err()
		}
		mc.Hub = stableHomeHubs(pr, hubs)
		return homeBuild{mc: mc, served: plan.served, section: sec.ID, err: err, skipCache: plan.uncacheable || plan.err != nil}
	}
	if !isVideoSection(sec) {
		return homeBuild{mc: mc, section: sec.ID}
	}
	traceSectionHubPhase(ctx, "section_hubs_scope")
	if scope, ok := s.sectionBrowseScope(ctx, sec, pr.User, frontend.Filter{Type: sec.Type}); ok {
		ctx = frontend.WithLibraryVisibilityScope(ctx, scope)
	}
	secCopy := sec
	hc := hubCtx{section: sec.ID, visible: visibleCount, renderSec: &secCopy}
	pc := s.hubContext(pr, sec.ID)
	sectionName := "library:" + strconv.Itoa(sec.ID)
	suggestionSlots := s.pageUsesSuggestionSlots(ctx, pr, sectionName)
	candidateCount := visibleCount
	if suggestionSlots {
		candidateCount = max(visibleCount, frontend.MaxPageRows)
		hc.visible = candidateCount
	}
	vis := s.sectionVisibility(ctx, sec)
	served := map[string]frontend.Hub{}
	var layoutHubs []frontend.Hub
	var layoutNeutral []frontend.NeutralHomeRow
	var specs []hubSpec

	if !promotedOnly && !metadataOptionOn(r.URL.Query().Get("excludeContinueWatching")) && homeWants(ctx, "home.continue") {
		traceSectionHubPhase(ctx, "section_hubs_continue_watching")
		cw := s.continueHub(ctx, pr, cwSection, sec, visibleCount)
		if !isKindSection(sec) {
			// Built-in Movies/TV keep their hide rules (#719); custom video
			// libraries are scoped inside continueHub.
			cw.Hub.Items = s.filterSectionMembers(ctx, sec, cw.Hub.Items)
		}
		specs = append(specs, cw)
	}
	incomplete := false
	traceSectionHubPhase(ctx, "section_hubs_recently_added")
	if !wholeHome(ctx) {
		// Only some rows are asked for.
	} else if ra, err := s.recentlyAddedHub(ctx, pr, sec, visibleCount, s.recentlyAddedHomeSkip(ctx, pr, pc, sectionName)); err == nil {
		if ra.ID != "" {
			specs = append(specs, ra)
		}
	} else {
		s.log.Warn("recently added hub", "section", sec.ID, "err", err)
		incomplete = true
	}
	var sectionPlaylist *model.Hub
	if !promotedOnly && wholeHome(ctx) && r.URL.Query().Get("includeLibraryPlaylists") == "1" {
		traceSectionHubPhase(ctx, "section_hubs_playlists")
		if h, ok := s.sectionPlaylistsHub(ctx, pr, sec.ID, visibleCount); ok {
			sectionPlaylist = &h
		}
	}
	traceSectionHubPhase(ctx, "section_recommendations")
	outcome := homeComplete
	if s.recommender() != nil && homeWants(ctx, upNextHubID) {
		hubs, err := s.recommendSectionFor(ctx, pr, sec, pc, s.saferFetchCount(pr.User, candidateCount))
		if err != nil {
			s.log.Warn("section hubs", "section", sec.ID, "err", err)
		}
		outcome = homeRecommendationOutcome(err)
		for _, h := range hubs {
			if view, ok := frontend.SectionView(h, sec.Type); ok {
				if promotedOnly {
					view.Promoted = true
				}
				specs = append(specs, hubSpec{Hub: view})
			}
		}
	}
	// Mixed discovery rows (watchlist, Rediscover) share one membership
	// lookup before they keep only this section's titles.
	traceSectionHubPhase(ctx, "section_hubs_discovery")
	var discoverySpecs []hubSpec
	var discoveryTitles []frontend.Title
	var discovery []hubSpec
	if wholeHome(ctx) {
		discovery = s.discoveryHubsFor(ctx, pr, visibleCount, true, vis)
	}
	for _, hs := range discovery {
		if h, ok := frontend.SectionView(hs.Hub, sec.Type); ok {
			if promotedOnly {
				h.Promoted = true
			}
			hs.Hub = h
			discoverySpecs = append(discoverySpecs, hs)
			if h.PublishedItems != nil {
				discoveryTitles = append(discoveryTitles, h.PublishedItems...)
			} else {
				discoveryTitles = append(discoveryTitles, h.Items...)
			}
		}
	}
	keep := s.sectionMemberFilter(ctx, sec, discoveryTitles)
	for _, spec := range discoverySpecs {
		if keep != nil {
			spec.Items = slices.DeleteFunc(slices.Clone(spec.Items), func(title frontend.Title) bool {
				return !keep(title)
			})
			spec.PublishedItems = slices.DeleteFunc(slices.Clone(spec.PublishedItems), func(title frontend.Title) bool {
				return !keep(title)
			})
		}
		if len(spec.Items) > 0 {
			specs = append(specs, spec)
		}
	}
	traceSectionHubPhase(ctx, "section_hubs_candidate_facts")
	var candidates []frontend.Title
	for _, spec := range specs {
		if !spec.membershipChecked {
			candidates = append(candidates, spec.Items...)
		}
	}
	ctx = s.preloadHomeRowFacts(ctx, pr, candidates)
	if !buildingHomeScreen(ctx) {
		ctx = s.withRatingBatch(ctx, pr.User, candidates)
	}
	traceSectionHubPhase(ctx, "section_hubs_shelf_preparation")
	pages := make([]hubRender, len(specs))
	places := make([]homePagePlace, len(specs))
	for i := range specs {
		places[i] = homePagePlace{strconv.Itoa(i), i, specs[i].ID}
	}
	assemble := func(painted []model.Hub) homeBuild {
		mc := *mc
		served := maps.Clone(served)
		layoutHubs := slices.Clone(layoutHubs)
		layoutNeutral := slices.Clone(layoutNeutral)
		rows := make([]model.Hub, 0, len(painted))
		for i, row := range painted {
			// Only rows with cards or directories can claim a library layout slot.
			// Keep the first eligible projection for each hub identifier.
			if len(row.Metadata) == 0 && len(row.Directory) == 0 {
				continue
			}
			if _, duplicate := served[row.HubIdentifier]; duplicate {
				continue
			}
			hub, neutral := homeLayoutFacts(row)
			if suggestionSlots || strings.Contains(row.HubIdentifier, ".inprogress.") || strings.Contains(row.HubIdentifier, ".recentlyadded.") {
				hub, neutral = paintedLayoutFacts(row, pages[i].titles)
			}
			rows = append(rows, row)
			layoutHubs = append(layoutHubs, hub)
			layoutNeutral = append(layoutNeutral, neutral)
			served[row.HubIdentifier] = specs[i].Hub
		}
		if sectionPlaylist != nil {
			at := 0
			for i, h := range rows {
				if strings.Contains(h.HubIdentifier, ".recentlyadded.") {
					at = i + 1
					break
				}
				if isCustomTVSection(sec) && h.HubIdentifier == "tv.inprogress."+sec.IDString() {
					at = i + 1
				}
			}
			hub, neutral := homeLayoutFacts(*sectionPlaylist)
			rows = slices.Insert(rows, at, *sectionPlaylist)
			layoutHubs = slices.Insert(layoutHubs, at, hub)
			layoutNeutral = slices.Insert(layoutNeutral, at, neutral)
		}
		mc.Hub = stableHomeHubs(pr, s.arrangeHomeRows(ctx, pr, pc, sectionName, rows, layoutHubs, layoutNeutral))
		if promotedOnly {
			for i := range mc.Hub {
				oldID := mc.Hub[i].HubIdentifier
				newID := libraryHubID(oldID, sec)
				if newID == oldID {
					continue
				}
				mc.Hub[i].HubIdentifier = newID
				if h, ok := served[oldID]; ok {
					served[newID] = h
					rem := h
					rem.ID = newID
					s.recordPresentedHub(ctx, pr, sec.ID, mc.Hub[i])
					if key, err := url.Parse(mc.Hub[i].Key); err == nil && strings.HasPrefix(key.Path, "/hubs/items/") {
						if values, err := url.ParseQuery(key.RawQuery); err == nil && !values.Has(shelfGenerationParam) {
							mc.Hub[i].Key = composeHubKey(hubItemsKey(rem, hubCtx{section: sec.ID}), "", values)
						}
					}
				}
			}
		}

		s.log.Debug("section hubs rendered", "section", sec.ID, "user", pr.User.ID, "count", visibleCount,
			"candidateRows", len(specs), "eligibleRows", len(rows), "rows", len(mc.Hub))
		return homeBuild{mc: &mc, served: served, section: sec.ID, outcome: outcome, skipCache: incomplete}
	}
	traceSectionHubPhase(ctx, "section_hubs_shelf_render")
	painted := s.paintHomeRows(ctx, pr, 0, pages, homeRowGroups(ctx, places), func(ctx context.Context, i int) hubRender {
		return s.prepareHomeHub(ctx, pr, specs[i], hc, vis)
	})
	traceSectionHubPhase(ctx, "section_hubs_layout")
	return assemble(painted)
}

const defaultHomeRowBudget = 20

func isCrossLibraryHub(id string) bool {
	if frontend.IsLiveHomeSource(id) {
		return true
	}
	switch id {
	case "home.continue", "home.ondeck", "home.playlists", liveHomeHubID:
		return true
	default:
		return false
	}
}

func sectionSubsetParents(secs []Section) map[int]int {
	if len(secs) < 2 {
		return nil
	}
	views := make([]frontend.View, len(secs))
	for i, sec := range secs {
		views[i] = frontend.View{
			ID:        strconv.Itoa(sec.ID),
			LibraryID: sectionLibraryID(sec),
			Name:      sec.Title,
			Type:      sec.Type,
			PluginID:  sec.PluginID,
			KindKey:   sec.KindKey,
			Subset:    sec.Subset,
		}
	}
	raw := frontend.SubsetParents(views)
	if len(raw) == 0 {
		return nil
	}
	out := make(map[int]int, len(raw))
	for childStr, parentStr := range raw {
		c, err1 := strconv.Atoi(childStr)
		p, err2 := strconv.Atoi(parentStr)
		if err1 == nil && err2 == nil {
			out[c] = p
		}
	}
	return out
}

func hubItemKeys(h model.Hub) []string {
	if len(h.Metadata) > 0 {
		keys := make([]string, 0, len(h.Metadata))
		for _, m := range h.Metadata {
			k := m.RatingKey
			if m.GrandparentRatingKey != "" {
				k = m.GrandparentRatingKey
			} else if m.Type == "season" && m.ParentRatingKey != "" {
				k = m.ParentRatingKey
			}
			if k != "" {
				keys = append(keys, k)
			}
		}
		return keys
	}
	if len(h.Directory) > 0 {
		keys := make([]string, 0, len(h.Directory))
		for _, d := range h.Directory {
			k := d.Key
			if k == "" {
				k = d.ID
			}
			if k != "" {
				keys = append(keys, k)
			}
		}
		return keys
	}
	return nil
}

type parentHubIndex struct {
	all   map[string]bool
	byRow map[string]map[string]bool
}

func indexParentHubRows(rows []model.Hub, secID int, maxRows int) parentHubIndex {
	idx := parentHubIndex{
		all:   map[string]bool{},
		byRow: map[string]map[string]bool{},
	}
	counted := 0
	for _, mh := range rows {
		if isCrossLibraryHub(mh.HubIdentifier) {
			continue
		}
		if maxRows > 0 && counted >= maxRows {
			break
		}
		counted++
		stem := rowHubID(mh.HubIdentifier)
		rowSet := idx.byRow[stem]
		if rowSet == nil {
			rowSet = map[string]bool{}
			idx.byRow[stem] = rowSet
		}
		for _, k := range hubItemKeys(mh) {
			idx.all[k] = true
			rowSet[k] = true
		}
	}
	return idx
}

func nonEmptyUniqueHubs(rows []model.Hub) []model.Hub {
	seen := make(map[string]bool, len(rows))
	out := make([]model.Hub, 0, len(rows))
	for _, h := range rows {
		if len(h.Metadata) == 0 && len(h.Directory) == 0 {
			continue
		}
		if h.HubIdentifier != "" {
			if seen[h.HubIdentifier] {
				continue
			}
			seen[h.HubIdentifier] = true
		}
		out = append(out, h)
	}
	return out
}

func trimSectionLibraryRows(rows []model.Hub, cap int) []model.Hub {
	out := make([]model.Hub, 0, len(rows))
	used := 0
	for _, mh := range rows {
		if isCrossLibraryHub(mh.HubIdentifier) {
			out = append(out, mh)
			continue
		}
		if used >= cap {
			continue
		}
		out = append(out, mh)
		used++
	}
	return out
}

// inLibraryBlock reports whether a row belongs in sec's block of a scoped
// Home: any combined row (already narrowed to sec's titles), or the row a
// one-row-per-library page row built for sec's library.
func inLibraryBlock(mh model.Hub, sec Section) bool {
	library := int64(sectionLibraryID(sec))
	if mh.Library != 0 {
		return mh.Library == library
	}
	// A generated per-library row already carries its design library before
	// the shared layout fills in the presentation fields.
	if stem, scope, ok := strings.Cut(mh.HubIdentifier, "@"); ok {
		_, id, _ := strings.Cut(stem, ".")
		if frontend.ValidRowID(id) {
			return scope == strconv.FormatInt(library, 10)
		}
	}
	return true
}

// plexWebClient reports Plex Web and the desktop wrappers built on the same
// web-client bundle (Plex for Windows, Mac, Linux, and Plex Desktop).
func plexWebClient(pr *Request) bool {
	if pr == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(pr.Product)) {
	case "plex web", "plex desktop", "plex for windows", "plex for mac", "plex for linux":
		return true
	}
	return false
}

// pinnedHomeClient reports the Plex clients that fetch the pinned Home
// directories one at a time. Other clients may use a single-directory
// promoted request to display that library's own rows.
func pinnedHomeClient(pr *Request) bool {
	if pr == nil {
		return false
	}
	if plexIOSClient(pr) || plexAndroidClient(pr) || plexSplitContinueTV(pr) {
		return true
	}
	product := strings.ToLower(strings.TrimSpace(pr.Product))
	platform := strings.ToLower(strings.TrimSpace(pr.Platform))
	switch product {
	case "plex for apple tv", "plex for fire tv":
		return true
	case "plex":
		return platform == "android" || platform == "tvos"
	}
	return false
}

func designerHomeClient(pr *Request) bool {
	return plexWebClient(pr) || pinnedHomeClient(pr)
}

// singlePinHomeClient reports the apps known to ask the global Continue Watching
// route only for Home, so that one directory there is their only pin and not a
// library's own page. Plex Web's script does; another app joins once its
// requests have been seen.
func singlePinHomeClient(pr *Request) bool { return plexWebClient(pr) }

// buildScopedHomeHubs projects Home rows into Plex's pinned directories.
// Plex Web also uses the unpinned single-library form of /hubs/promoted
// for the library's Recommended tab.
func (s *Server) buildScopedHomeHubs(r *http.Request, promotedOnly bool) homeBuild {
	ctx := withStoredPolicy(r.Context())
	pr := FromContext(ctx)
	q := r.URL.Query()
	count := countParam(r, 12)
	rawDir := strings.TrimSpace(q.Get("contentDirectoryID"))
	dirIDs, wantPlaylists := parseContentDirectories(rawDir)
	allowedSecs := s.allowedContentSections(ctx, pr.User, dirIDs)
	composed := s.designerPageActive()
	splitHome := splitContinueHomeScope(pr, q)
	// A library page names one directory. Only Home names several, and some
	// apps send that list as their pins without pinnedContentDirectoryID.
	directoryList := strings.Contains(rawDir, ",")
	pinIndependentHome := composed && designerHomeClient(pr) &&
		(splitHome || directoryList || q.Has("pinnedContentDirectoryID") || rawDir == "" && q.Has("contentDirectoryID"))
	if len(allowedSecs) == 0 && !wantPlaylists && !(pinIndependentHome && rawDir == "") {
		mc := hubContainer()
		finalizeHomeHubs(pr, mc, count, nil)
		return homeBuild{mc: mc}
	}
	perDirectory := !directoryList
	shelves := promotedOnly && perDirectory && len(allowedSecs) == 1 && isVideoSection(allowedSecs[0]) && !wantPlaylists && s.wantsCollectionShelves(pr)
	rawPinned := strings.TrimSpace(q.Get("pinnedContentDirectoryID"))
	pinned := rawPinned
	if (splitHome || pinIndependentHome && directoryList) && !q.Has("pinnedContentDirectoryID") {
		pinned = rawDir
	}
	if shelves && pinned == "" {
		pinned = s.defaultPinnedDirectories(ctx, pr.User)
	}
	pinnedIDs, _ := parseContentDirectories(pinned)
	explicitPinnedSecs := s.allowedContentSections(ctx, pr.User, pinnedIDs)
	selection := selectHomeHubs(q)
	selected := selection.identifiers
	if promotedOnly && perDirectory && len(allowedSecs) == 1 && !wantPlaylists &&
		!pinIndependentHome && rawPinned == "" && plexWebClient(pr) {
		b := s.buildSectionHubs(r, allowedSecs[0], false)
		finalizeHomeHubs(pr, b.mc, count, func(row model.Hub) bool {
			return selection.keep(row.HubIdentifier, libraryHubID(row.HubIdentifier, allowedSecs[0]))
		})
		return b
	}

	var pinnedLibraries map[int64]bool
	if pinIndependentHome && !shelves {
		// Clients that stack one response per pin receive Home in the first
		// visible pin's response. An empty directory request can carry Home
		// directly, including when the client has no pins.
		if rawDir != "" && perDirectory && len(explicitPinnedSecs) > 0 &&
			(len(allowedSecs) == 0 || allowedSecs[0].ID != explicitPinnedSecs[0].ID) {
			mc := hubContainer()
			finalizeHomeHubs(pr, mc, count, nil)
			return homeBuild{mc: mc}
		}
		pinnedLibraries = make(map[int64]bool, len(explicitPinnedSecs))
		for _, sec := range explicitPinnedSecs {
			id := int64(sec.LibraryID)
			if id == 0 {
				id = int64(sec.ID)
			}
			pinnedLibraries[id] = true
		}
		allowedSecs = nil
		for _, sec := range s.userSectionsCtx(ctx, pr.User) {
			if isVideoSection(sec) || isKindSection(sec) {
				allowedSecs = append(allowedSecs, sec)
			}
		}
		pinned = ""
		wantPlaylists = true
	}
	suggestionSlots := s.pageUsesSuggestionSlots(ctx, pr, "home")
	candidateCount := count
	if suggestionSlots {
		candidateCount = max(count, frontend.MaxPageRows)
	}
	var onlySection int
	if composed && perDirectory && pinnedLibraries == nil && len(allowedSecs) == 1 && !wantPlaylists {
		onlySection = allowedSecs[0].ID
		for _, sec := range explicitPinnedSecs {
			if sec.ID == onlySection {
				allowedSecs = explicitPinnedSecs
				break
			}
		}
	}
	firstSec := s.firstPinnedSectionID(ctx, pr.User, pinned)
	excludeContinue := metadataOptionOn(q.Get("excludeContinueWatching"))
	nativeContinue := promotedOnly && plexSplitContinueTV(pr)
	promoteContinue := !nativeContinue && (splitHome || pinIndependentHome || !perDirectory) &&
		composed && !shelves && firstSec != 0 && s.movedHomeContinue(ctx, pr)
	includeContinue := false
	// A hidden progress row still claims its Designer slot, matching /hubs.
	if (!excludeContinue || composed) && firstSec != 0 {
		for _, sec := range allowedSecs {
			if sec.ID == firstSec {
				includeContinue = true
				break
			}
		}
	}
	includeContinue = includeContinue && homeWants(ctx, "home.continue") && s.homeContinueEnabled(ctx, pr)
	var parentPool []Section
	if !composed {
		if len(allowedSecs) > 1 {
			parentPool = allowedSecs
		} else if len(allowedSecs) == 1 && len(explicitPinnedSecs) > 1 {
			parentPool = explicitPinnedSecs
		}
	}
	parentOf := sectionSubsetParents(parentPool)

	// Resolve the authorized shelf sources while discovery and the native
	// sections prepare their rows. Collection shares one short wait after that.
	pluginReads := map[int]pluginShelfRowsWait{}
	if reader, ok := s.exp().(frontend.PluginLibraryRowsReader); ok && count > 0 {
		for _, sec := range allowedSecs {
			if isPluginKindSection(sec) {
				wait, release := s.beginPluginShelfRows(ctx, pr, sec, reader, nil)
				pluginReads[sec.ID] = wait
				if release != nil {
					defer release()
				}
			}
		}
	}

	needDiscovery := false
	for _, sec := range allowedSecs {
		if isVideoSection(sec) {
			needDiscovery = true
			break
		}
	}
	var sharedDisc []frontend.Hub
	if needDiscovery && wholeHome(ctx) {
		if part, done, ok := homePart(ctx); ok {
			disc, filter := s.homeDiscovery(part, pr, count)
			if done() {
				sharedDisc, ctx = disc, homefilter.With(ctx, filter)
			}
		}
	}

	candidateSelection := selected
	if composed {
		candidateSelection = nil
	}
	var live []model.Hub
	if !shelves &&
		slices.ContainsFunc(allowedSecs, func(sec Section) bool { return sec.ID == firstSec }) && homeWants(ctx, liveRowsID) {
		var err error
		if live, err = s.liveHomePart(ctx, r, count); err != nil {
			return homeBuild{mc: hubContainer(), err: err}
		}
		if candidateSelection != nil {
			live = slices.DeleteFunc(live, func(row model.Hub) bool { return !candidateSelection[row.HubIdentifier] })
		}
	}
	type finishSection func([]model.Hub) ([]model.Hub, map[string]frontend.Hub)
	var pages []hubRender
	var places []homePagePlace
	preparePages := map[int]func(context.Context) hubRender{}
	var candidates []frontend.Title
	queuePage := func(spec hubSpec, hc hubCtx, vis frontend.Visibility, place homePagePlace) {
		places = append(places, place)
		if !spec.membershipChecked && len(spec.Collections) == 0 {
			candidates = append(candidates, spec.Items...)
		}
		preparePages[len(pages)] = func(ctx context.Context) hubRender { return s.prepareHomeHub(ctx, pr, spec, hc, vis) }
		pages = append(pages, hubRender{})
	}
	outcome := homeComplete
	var pluginErr error
	var pluginUncacheable bool
	// Layout rules bind to producer IDs. Plex continuations keep the scoped
	// wire IDs, which may add an @library suffix to those producer IDs.
	layoutIDs := map[string]string{}
	layoutTitles := map[string][]frontend.Title{}
	multiSection := len(allowedSecs) > 1 || wantPlaylists
	collectionCards := func(sec Section, pc frontend.HubContext) []frontend.Hub {
		if sec.ID == firstSec && !shelves && wholeHome(ctx) {
			if source, ok := s.recommender().(collectionCardHubSource); ok {
				return source.CollectionCardHubs(ctx, pr.User, pc, count)
			}
		}
		return nil
	}
	prepareSection := func(sec Section, withContinue bool, sel map[string]bool) finishSection {
		pc := s.hubContext(pr, sec.ID)
		pc.HomeScoped = true
		progress := s.homeProgressSpecs(ctx, pr, sel, withContinue && sec.ID == firstSec, count)
		collectionHubs := sync.OnceValue(func() []model.Hub {
			var rows []model.Hub
			for _, h := range collectionCards(sec, pc) {
				rows = append(rows, readPaintedHomeHub(ctx, pr, func(ctx context.Context) model.Hub {
					return s.renderCollectionCardHub(ctx, pr, h)
				}))
			}
			return rows
		})
		if isPluginKindSection(sec) {
			progressStart := len(pages)
			for _, spec := range progress {
				pages = append(pages, s.prepareHomeHub(ctx, pr, spec, hubCtx{}, s.visibilityCtx(ctx)))
				places = append(places, homePagePlace{"home.continue", -1, spec.ID})
			}
			plan := s.preparePluginSectionHubs(ctx, pr, sec, count, pluginReads[sec.ID])
			pluginUncacheable = pluginUncacheable || plan.uncacheable
			if plan.err != nil {
				pluginErr = plan.err
			}
			if composed {
				pc := s.hubContext(pr, sec.ID)
				pc.HomeScoped = true
				recent, err := s.recommendSectionFor(ctx, pr, sec, pc, s.saferFetchCount(pr.User, count))
				if err != nil {
					s.log.Warn("plugin Home hubs", "section", sec.ID, "err", err)
					outcome = homeFailed
				}
				for _, hub := range recent {
					if !strings.HasSuffix(hub.Context, ".recentlyadded") {
						continue
					}
					secCopy := sec
					hub.Type = sec.Type
					if plan.served == nil {
						plan.served = map[string]frontend.Hub{}
					}
					plan.served[hub.ID] = hub
					plan.pages = append(plan.pages, s.prepareHomeHub(ctx, pr, hubSpec{Hub: hub}, hubCtx{visible: count, section: sec.ID, renderSec: &secCopy}, s.sectionVisibility(ctx, sec)))
					plan.layout = append(plan.layout, frontend.NeutralHomeRow{})
				}
			}
			var musicVideos model.Hub
			if !multiSection {
				musicVideos = readPaintedHomeHub(ctx, pr, func(ctx context.Context) model.Hub {
					return s.sectionMusicVideoHub(ctx, pr, sec, count)
				})
			}
			start := len(pages)
			pages = append(pages, plan.pages...)
			for i := range plan.pages {
				places = append(places, homePagePlace{strconv.Itoa(sec.ID) + "." + strconv.Itoa(i), i, ""})
			}
			return func(painted []model.Hub) ([]model.Hub, map[string]frontend.Hub) {
				secServed := map[string]frontend.Hub{}
				kindHubs := plan.rows(painted[start : start+len(plan.pages)])
				if musicVideos.Size > 0 {
					kindHubs = append(kindHubs, musicVideos)
				}
				var homeRows []model.Hub
				if len(progress) > 0 {
					homeRows = append(homeRows, painted[progressStart])
					secServed["home.continue"] = progress[0].Hub
					_, ondeck := s.placeHomeOnDeck(ctx, pr, pc, nil, sel, progress, painted[progressStart:start])
					if ondeck != nil {
						homeRows = append(homeRows, *ondeck)
						secServed["home.ondeck"] = progress[1].Hub
					}
				}
				homeRows = append(homeRows, collectionHubs()...)
				if sec.ID == firstSec {
					homeRows = append(homeRows, live...)
				}
				if !composed && len(homeRows) > 0 {
					hubs := make([]frontend.Hub, len(homeRows))
					neutral := make([]frontend.NeutralHomeRow, len(homeRows))
					for i, row := range homeRows {
						hubs[i], neutral[i] = homeLayoutFacts(row)
					}
					homeRows = s.arrangeHomeRows(ctx, pr, pc, "home", homeRows, hubs, neutral)
					homeRows = slices.DeleteFunc(homeRows, func(row model.Hub) bool {
						return sel != nil && !sel[row.HubIdentifier]
					})
				}
				out := homeRows
				for _, mh := range kindHubs {
					if !inLibraryBlock(mh, sec) {
						continue
					}
					id := libraryHubID(mh.HubIdentifier, sec)
					if sel != nil && !sel[mh.HubIdentifier] && !sel[id] {
						continue
					}
					if src, ok := plan.served[mh.HubIdentifier]; ok {
						secServed[id] = src
						layoutTitles[id] = src.Items
					}
					layoutIDs[id] = mh.HubIdentifier
					mh.HubIdentifier = id
					if mh.Layout == "" && strings.EqualFold(mh.Style, "hero") {
						mh.Style = "shelf"
					}
					out = append(out, mh)
				}
				return nonEmptyUniqueHubs(out), secServed
			}
		}
		secCopy := sec
		secCtx := s.withSectionVisibilityScope(ctx, sec, pr.User)
		renderHC := hubCtx{visible: candidateCount, renderSec: &secCopy}
		vis := s.sectionVisibility(ctx, sec)
		var specs []hubSpec

		// Designer Home uses shared recommendation candidates. The library's
		// native Recently Added shelf belongs to its Recommended tab.
		if !composed && isVideoSection(sec) && wholeHome(ctx) {
			if ra, err := s.recentlyAddedHub(secCtx, pr, sec, count, nil); err == nil && ra.ID != "" {
				specs = append(specs, ra)
			}
		}
		if s.recommender() != nil && homeWants(ctx, upNextHubID) && (len(specs)+len(pages) == 0 || homeStep(ctx)) {
			part, done := secCtx, func() bool { return true }
			if len(specs)+len(pages) > 0 {
				part, done, _ = homePart(secCtx)
			}
			sectionHubs, err := s.recommendSectionFor(part, pr, sec, pc, s.saferFetchCount(pr.User, candidateCount))
			if !done() {
				sectionHubs, err = nil, nil
			}
			if err != nil {
				s.log.Warn("section home hubs", "section", sec.ID, "err", err)
			}
			outcome = max(outcome, homeRecommendationOutcome(err))
			for _, h := range sectionHubs {
				view, ok := frontend.SectionView(h, sec.Type)
				if !ok {
					continue
				}
				if promotedOnly {
					view.Promoted = true
				}
				scopedID := libraryHubID(view.ID, sec)
				rem := view
				rem.ID = scopedID
				specs = append(specs, hubSpec{Hub: view, key: hubItemsKey(rem, hubCtx{section: sec.ID})})
			}
		}
		if isVideoSection(sec) {
			var discoveryViews []frontend.Hub
			var discoveryTitles []frontend.Title
			for _, dh := range sharedDisc {
				view, ok := frontend.SectionView(dh, sec.Type)
				if !ok {
					continue
				}
				discoveryViews = append(discoveryViews, view)
				if view.PublishedItems != nil {
					discoveryTitles = append(discoveryTitles, view.PublishedItems...)
				} else {
					discoveryTitles = append(discoveryTitles, view.Items...)
				}
			}
			keep := s.sectionMemberFilter(ctx, sec, discoveryTitles)
			for _, view := range discoveryViews {
				if keep != nil {
					view.Items = slices.DeleteFunc(slices.Clone(view.Items), func(title frontend.Title) bool {
						return !keep(title)
					})
					view.PublishedItems = slices.DeleteFunc(slices.Clone(view.PublishedItems), func(title frontend.Title) bool {
						return !keep(title)
					})
				}
				if len(view.Items) == 0 {
					continue
				}
				if promotedOnly {
					view.Promoted = true
				}
				scopedID := libraryHubID(view.ID, sec)
				rem := view
				rem.ID = scopedID
				specs = append(specs, hubSpec{Hub: view, key: hubItemsKey(rem, hubCtx{section: sec.ID})})
			}
		}
		pageStart := len(pages)
		for _, spec := range progress {
			queuePage(spec, hubCtx{}, s.visibilityCtx(ctx), homePagePlace{"home.continue", -1, spec.ID})
		}
		for i, spec := range specs {
			queuePage(spec, renderHC, vis, homePagePlace{producerStem(rowHubID(spec.ID)), i, spec.ID})
		}
		pageEnd := len(pages)
		return func(rows []model.Hub) ([]model.Hub, map[string]frontend.Hub) {
			secServed := map[string]frontend.Hub{}
			var secRows []model.Hub
			var layoutHubs []frontend.Hub
			var layoutNeutral []frontend.NeutralHomeRow
			origByID := map[string]frontend.Hub{}
			appendRow := func(mh model.Hub, src frontend.Hub, record bool) {
				if shelves && !collectionShelfEligible(mh) {
					return
				}
				scoped := libraryHubID(mh.HubIdentifier, sec)
				if sel != nil && !sel[mh.HubIdentifier] && !sel[scoped] {
					return
				}
				secRows = append(secRows, mh)
				if !composed {
					hFact, nFact := homeLayoutFacts(mh)
					layoutHubs = append(layoutHubs, hFact)
					layoutNeutral = append(layoutNeutral, nFact)
				}
				if record {
					origByID[mh.HubIdentifier] = src
				}
			}
			painted := rows[pageStart:pageEnd]
			if len(progress) > 0 {
				appendRow(painted[0], progress[0].Hub, true)
				_, ondeckHub := s.placeHomeOnDeck(ctx, pr, pc, nil, sel, progress, painted[:len(progress)])
				if ondeckHub != nil {
					appendRow(*ondeckHub, frontend.Hub{ID: "home.ondeck", Title: ondeckHub.Title, Type: frontend.TypeEpisode, Promoted: true}, true)
				}
			}
			for i, row := range painted[len(progress):] {
				appendRow(row, specs[i].Hub, true)
				if suggestionSlots && row.HubIdentifier != "" {
					layoutTitles[libraryHubID(row.HubIdentifier, sec)] = pages[pageStart+len(progress)+i].titles
				}
			}
			for _, row := range collectionHubs() {
				appendRow(row, frontend.Hub{}, false)
			}
			if sec.ID == firstSec {
				for _, row := range live {
					appendRow(row, frontend.Hub{}, false)
				}
			}
			if !composed {
				secRows = s.arrangeHomeRows(ctx, pr, pc, "home", secRows, layoutHubs, layoutNeutral)
			}
			out := make([]model.Hub, 0, len(secRows))
			for _, mh := range secRows {
				if !inLibraryBlock(mh, sec) {
					continue
				}
				oldID := mh.HubIdentifier
				if mh.Type != "collection" || composed && len(mh.Directory) == 0 {
					mh.HubIdentifier = libraryHubID(oldID, sec)
				}
				if !composed {
					s.recordPresentedHub(ctx, pr, sec.ID, mh)
				}
				layoutIDs[mh.HubIdentifier] = oldID
				if mh.Layout == "" && mh.HubIdentifier != "home.continue" && strings.EqualFold(mh.Style, "hero") {
					mh.Style = "shelf"
				}
				if src, ok := origByID[oldID]; ok {
					secServed[mh.HubIdentifier] = src
				}
				out = append(out, mh)
			}
			return nonEmptyUniqueHubs(out), secServed
		}
	}

	homeBudget := defaultHomeRowBudget
	numParents := 0
	for _, sec := range parentPool {
		if parentOf[sec.ID] == 0 {
			numParents++
		}
	}
	parentRefCap := homeBudget
	if len(parentPool) > 1 && numParents > 0 {
		parentRefCap = max(homeBudget/numParents, 1)
	}

	neededParents := map[int]bool{}
	if selected == nil {
		for _, sec := range allowedSecs {
			if pID := parentOf[sec.ID]; pID != 0 {
				neededParents[pID] = true
			}
		}
	}

	// Select each library's pages before painting so pinned libraries share
	// the same metadata reads. Finish native pages before waiting for plugin
	// shelves. Assembly keeps the usual parent and library order.
	var collectPluginSections []func() (forget func())
	prepare := func(sec Section, withContinue bool, sel map[string]bool) finishSection {
		if !isPluginKindSection(sec) {
			return prepareSection(sec, withContinue, sel)
		}
		var finish finishSection
		collectPluginSections = append(collectPluginSections, func() func() {
			finish = prepareSection(sec, withContinue, sel)
			return func() { finish = nil }
		})
		return func(rows []model.Hub) ([]model.Hub, map[string]frontend.Hub) {
			if finish == nil {
				return nil, nil // the time was up
			}
			return finish(rows)
		}
	}
	finish := make(map[int]finishSection, len(allowedSecs))
	for _, sec := range allowedSecs {
		if selected != nil || parentOf[sec.ID] == 0 {
			finish[sec.ID] = prepare(sec, includeContinue, candidateSelection)
		}
	}
	parentFinish := map[int]finishSection{}
	for _, sec := range explicitPinnedSecs {
		if neededParents[sec.ID] && finish[sec.ID] == nil {
			parentFinish[sec.ID] = prepareSection(sec, false, nil)
		}
	}
	for _, sec := range allowedSecs {
		if selected == nil && parentOf[sec.ID] != 0 {
			finish[sec.ID] = prepare(sec, includeContinue, candidateSelection)
		}
	}
	ctx = s.preloadHomeRowFacts(ctx, pr, candidates)
	perftrace.CataloguePhase(ctx, "home_render")
	var playlistRows []model.Hub
	assemble := func(painted []model.Hub) homeBuild {
		clear(layoutIDs)
		clear(layoutTitles)

		served := map[string]frontend.Hub{}
		secBuilt := make(map[int][]model.Hub, len(allowedSecs))
		parentIdx := map[int]parentHubIndex{}

		// Build non-subset sections first so subset sections can compare against their
		// parent library's rows regardless of ordering in contentDirectoryID.
		for _, sec := range allowedSecs {
			if selected == nil && parentOf[sec.ID] != 0 {
				continue
			}
			rows, secServed := finish[sec.ID](painted)
			secBuilt[sec.ID] = rows
			for id, h := range secServed {
				served[id] = h
			}
			if neededParents[sec.ID] {
				parentIdx[sec.ID] = indexParentHubRows(rows, sec.ID, parentRefCap)
			}
		}

		// For per-directory requests naming a subset library whose parent is pinned,
		// build the parent's reference rows from the memoised recommender.
		if selected == nil {
			for pID := range neededParents {
				if _, ok := parentIdx[pID]; ok {
					continue
				}
				for _, pSec := range explicitPinnedSecs {
					if pSec.ID == pID {
						pRows, _ := parentFinish[pID](painted)
						parentIdx[pID] = indexParentHubRows(pRows, pID, parentRefCap)
						break
					}
				}
			}
		}

		// Build subset sections and suppress rows that do not differ meaningfully from
		// their parent library's Home rows.
		for _, sec := range allowedSecs {
			if selected != nil || parentOf[sec.ID] == 0 {
				continue
			}
			rows, secServed := finish[sec.ID](painted)
			if idx, ok := parentIdx[parentOf[sec.ID]]; ok {
				filtered := make([]model.Hub, 0, len(rows))
				for _, mh := range rows {
					if isCrossLibraryHub(mh.HubIdentifier) {
						filtered = append(filtered, mh)
						continue
					}
					stem := rowHubID(mh.HubIdentifier)
					if frontend.SubsetRowDistinct(hubItemKeys(mh), idx.byRow[stem], idx.all) {
						filtered = append(filtered, mh)
					}
				}
				rows = filtered
			}
			secBuilt[sec.ID] = rows
			for _, mh := range rows {
				if src, ok := secServed[mh.HubIdentifier]; ok {
					served[mh.HubIdentifier] = src
				}
			}
		}

		// Bound automatic shelves on older clients without a composed list
		// and allocate those shelves across their pinned libraries.
		if selected == nil && !composed {
			if len(allowedSecs) > 1 {
				crossCount := len(playlistRows)
				libLengths := make([]int, len(allowedSecs))
				for i, sec := range allowedSecs {
					for _, mh := range secBuilt[sec.ID] {
						if isCrossLibraryHub(mh.HubIdentifier) {
							crossCount++
						} else {
							libLengths[i]++
						}
					}
				}
				caps := frontend.AllocateRowBudget(libLengths, max(homeBudget-crossCount, 0))
				for i, sec := range allowedSecs {
					secBuilt[sec.ID] = trimSectionLibraryRows(secBuilt[sec.ID], caps[i])
				}
			} else if len(allowedSecs) == 1 && len(explicitPinnedSecs) > 1 {
				perDirCap := max(homeBudget/len(explicitPinnedSecs), 1)
				sec := allowedSecs[0]
				secBuilt[sec.ID] = trimSectionLibraryRows(secBuilt[sec.ID], perDirCap)
			}
		}

		var allRows []model.Hub
		rowSections := map[string]Section{}
		for i, sec := range allowedSecs {
			qualify := (len(allowedSecs) > 1 && i > 0) ||
				(len(allowedSecs) == 1 && len(explicitPinnedSecs) > 1 && sec.ID != explicitPinnedSecs[0].ID)
			for _, mh := range secBuilt[sec.ID] {
				if composed {
					rowSections[mh.HubIdentifier] = sec
				} else if qualify && !isCrossLibraryHub(mh.HubIdentifier) {
					mh.Title = frontend.QualifyLibraryRowTitle(mh.Title, sec.Title)
				}
				allRows = append(allRows, mh)
			}
		}
		allRows = append(allRows, playlistRows...)
		if composed {
			allRows = s.arrangeScopedHomeRows(ctx, pr, allRows, layoutIDs, layoutTitles, rowSections, onlySection, excludeContinue, promoteContinue)
			if pinnedLibraries != nil {
				allRows = slices.DeleteFunc(allRows, func(row model.Hub) bool {
					return row.Library != 0 && !row.ExplicitLibrary && !pinnedLibraries[row.Library]
				})
			}
			if onlySection == 0 && !shelves {
				allRows = mergeLibraryPieces(allRows, layoutIDs)
			}
			if excludeContinue {
				if !promoteContinue {
					delete(served, "home.continue")
				}
				delete(served, "home.ondeck")
			}
		}

		mc := hubContainer()
		mc.Hub = stableHomeHubs(pr, allRows)
		var renamed map[string]shelfRef
		if shelves {
			secID := allowedSecs[0].ID
			if onlySection != 0 {
				secID = onlySection
			}
			mc.Hub, renamed = collectionShelves(mc.Hub, secID)
			s.rememberShelves(renamed)
			for id, ref := range renamed {
				if h, ok := served[ref.hub]; ok {
					served[id] = h
				}
			}
		}
		if promoteContinue {
			projectMovedHomeRows(mc.Hub, served)
		}
		if nativeContinue {
			mc.Hub = removePromotedHomeContinue(mc.Hub, served)
		}
		finalizeHomeHubs(pr, mc, count, func(row model.Hub) bool {
			id := row.HubIdentifier
			producerID := id
			if ref, ok := renamed[id]; ok {
				producerID = ref.hub
			}
			return selection.keep(id, producerID, layoutIDs[producerID])
		})
		buildSec := onlySection
		if len(allowedSecs) == 1 && !wantPlaylists {
			buildSec = allowedSecs[0].ID
		}
		pluginErr := pluginErr
		skipCache := pluginErr != nil || pluginUncacheable
		if multiSection {
			// The plugin read already logged its failure. Serve the other libraries
			// and let the next request rebuild the missing rows.
			pluginErr = nil
		} else if pluginErr = pluginPageError(ctx, pluginErr, len(mc.Hub)); pluginErr == nil && len(allowedSecs) == 1 && isPluginKindSection(allowedSecs[0]) {
			pluginErr = ctx.Err()
		}
		return homeBuild{mc: mc, served: served, section: buildSec, outcome: outcome, err: pluginErr, skipCache: skipCache}
	}
	groups := homeRowGroups(ctx, places)
	painted := s.paintHomeRows(ctx, pr, 0, pages, groups, func(ctx context.Context, i int) hubRender { return preparePages[i](ctx) })
	if native := len(pages); len(collectPluginSections) > 0 {
		above := paintedGroups(painted, groups)
		for _, collect := range collectPluginSections {
			if above == 0 {
				collect()
				continue
			}
			part, done, ok := homePart(ctx)
			if !ok {
				break
			}
			whole, before, err, uncacheable, how := ctx, len(pages), pluginErr, pluginUncacheable, outcome
			ctx = part // for prepareSection
			forget := collect()
			ctx = whole
			if !done() {
				forget()
				pages, places, pluginErr, pluginUncacheable, outcome = pages[:before], places[:before], err, uncacheable, how
			}
		}
		painted = append(painted, s.paintHomeRows(ctx, pr, above, pages[native:], homeRowGroups(ctx, places[native:]), nil)...)
	}
	if wantPlaylists && wholeHome(ctx) {
		plHub, ok := s.playlistsHomePart(ctx, pr, count)
		if ok && (candidateSelection == nil || candidateSelection[plHub.HubIdentifier]) {
			arranged := []model.Hub{plHub}
			if !composed {
				hFact, nFact := homeLayoutFacts(plHub)
				arranged = s.arrangeHomeRows(ctx, pr, s.hubContext(pr, 0), "home", arranged, []frontend.Hub{hFact}, []frontend.NeutralHomeRow{nFact})
			}
			for _, mh := range arranged {
				if mh.Layout == "" && strings.EqualFold(mh.Style, "hero") {
					mh.Style = "shelf"
				}
				playlistRows = append(playlistRows, mh)
			}
			playlistRows = nonEmptyUniqueHubs(playlistRows)
		}
	}

	return assemble(painted)
}

// arrangeScopedHomeRows places the available library projections together
// before selecting the requested directory's slice.
func (s *Server) arrangeScopedHomeRows(ctx context.Context, pr *Request, rows []model.Hub, layoutIDs map[string]string, layoutTitles map[string][]frontend.Title, rowSections map[string]Section, onlySection int, excludeContinue, promoteContinue bool) []model.Hub {
	facts := make([]frontend.Hub, 0, len(rows))
	neutral := make([]frontend.NeutralHomeRow, 0, len(rows))
	for _, row := range rows {
		h, n := paintedLayoutFacts(row, layoutTitles[row.HubIdentifier])
		if id := layoutIDs[row.HubIdentifier]; id != "" {
			h.ID = id
			n.ProducerID = id
		}
		facts = append(facts, h)
		neutral = append(neutral, n)
	}
	arranged := s.arrangeHomeRows(ctx, pr, s.hubContext(pr, 0), "home", rows, facts, neutral)
	out := arranged[:0]
	for _, row := range arranged {
		sec := rowSections[row.HubIdentifier]
		if (onlySection != 0 && sec.ID != onlySection) || (sec.ID != 0 && !inLibraryBlock(row, sec)) {
			continue
		}
		if excludeContinue && (row.HubIdentifier == "home.ondeck" || row.HubIdentifier == "home.continue" && !promoteContinue) {
			continue
		}
		if sec.ID != 0 {
			s.recordPresentedHub(ctx, pr, sec.ID, row)
		}
		out = append(out, scopedHomeStyle(row))
	}
	return out
}
