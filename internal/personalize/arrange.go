package personalize

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/homefilter"
)

// The final, shared composition pass for every app: the page's rules
// applied to the rows the engine and the app built. Pinned rows always
// show when eligible. Unpinned rows fill the remaining slots.

type arrangeCandidate struct {
	r              core.HomeRow
	p              *rule
	rank           float64
	explicitAlways bool
}

// Legacy ranking can choose rows outside an explicit list.
const (
	legacyHomePicks    = 20
	legacyLibraryPicks = 16
)

// arrangePage arranges rows under a page plan. def bounds legacy automatic picks.
func arrangePage(rows []core.HomeRow, pl *pagePlan, user int64, hc core.HubContext, def int) []core.HomeRow {
	return dedupeComposedRows(arrangePageRows(rows, pl, user, hc, def), nil, true)
}

// The engine drafts its own rows. Utility producers only meet after layout,
// when we know which rows and titles the viewer can actually see.
func dedupeComposedRows(rows []core.HomeRow, observe core.RowPreviewObserver, dedupeContinuation bool) []core.HomeRow {
	return dedupeComposedRowsWithWindow(rows, observe, dedupeContinuation, 0)
}

func dedupeComposedRowsWithWindow(rows []core.HomeRow, observe core.RowPreviewObserver, dedupeContinuation bool, previewWindow int) []core.HomeRow {
	resumeTitles := make(map[core.RatingKey]string)
	resumeShows := make(map[core.RatingKey]string)
	for _, row := range rows {
		if !dedupeContinuation || row.Hidden || row.Kind != KindContinue {
			continue
		}
		items := row.Items
		if previewWindow > 0 {
			items = items[:min(previewWindow, len(items))]
		}
		for _, title := range items {
			resumeTitles[title.Key] = row.HubID
			if key := title.EpisodeShowKey(); key != 0 && previewWindow == 0 {
				resumeShows[key] = row.HubID
			}
		}
	}

	type claim struct {
		hub          string
		availability bool
	}
	earlier := make(map[core.RatingKey]claim)
	for i := range rows {
		row := &rows[i]
		if row.Hidden || len(row.Items) == 0 {
			continue
		}
		availability := isAvailabilityKind(row.Kind) || isAvailabilityHub(row.HubID)
		// Ranked charts and personal progress retain their own item order.
		ordinary := !row.Hub.RankedTop10 && !smallPersonalRow(row.Kind)
		kept := withoutEarlierTitles(row, observe, func(title core.Title) string {
			if row.Kind == KindUpNext && row.Look.SkipRepeats {
				if duplicate := resumeTitles[title.Key]; duplicate != "" {
					return duplicate
				}
				return resumeShows[title.EpisodeShowKey()]
			}
			if first, ok := earlier[title.Key]; ordinary && row.Look.SkipRepeats && ok && (availability || first.availability) {
				return first.hub
			}
			return ""
		})
		visible := row.Items
		if kept != nil {
			visible = kept
		}
		for _, title := range visible {
			if ordinary && (earlier[title.Key].hub == "" || availability && !earlier[title.Key].availability) {
				earlier[title.Key] = claim{row.HubID, availability}
			}
		}
		if kept == nil {
			continue
		}
		row.Hub.ItemCount = max(len(kept), row.Hub.ItemCount-(len(row.Items)-len(kept)))
		row.Items, row.Hub.Items, row.Hub.CollectionEdited = kept, kept, true
		if len(kept) == 0 {
			row.Hidden, row.HiddenCode, row.HiddenReason = true, "empty", duplicateRowReason
			row.EmptyReason = "no-titles"
		}
	}
	return rows
}

// Four posters make a useful shelf even when the row's full window is larger.
const minDedupePosters = 4

func supportsPosterBackfill(row core.HomeRow) bool {
	if row.Personal || row.Hub.RankedTop10 || topTenRow(row.Kind) || smallPersonalRow(row.Kind) {
		return false
	}
	switch row.Kind {
	case KindWatchlist, KindTraktWatch, KindPlaylists, KindLive:
		return false
	}
	return len(row.Items) > 0 && (row.Items[0].Type == core.TypeMovie || row.Items[0].Type == core.TypeShow)
}

// withoutEarlierTitles drafts from the visible row before trying its own
// remaining candidates. A shelf that dedupe would make too thin keeps its
// original titles. A nil result means the visible window did not change.
func withoutEarlierTitles(row *core.HomeRow, observe core.RowPreviewObserver, earlier func(core.Title) string) []core.Title {
	if !slices.ContainsFunc(row.Items, func(title core.Title) bool { return earlier(title) != "" }) {
		return nil
	}
	limit := len(row.Items)
	kept := make([]core.Title, 0, limit)
	seen := make(map[core.RatingKey]bool, limit)
	for _, items := range [][]core.Title{row.Items, row.Hub.Backfill} {
		for _, title := range items {
			if len(kept) == limit {
				break
			}
			if !seen[title.Key] && earlier(title) == "" {
				seen[title.Key] = true
				kept = append(kept, title)
			}
		}
	}
	if limit >= minDedupePosters && len(kept) < minDedupePosters && supportsPosterBackfill(*row) {
		return nil
	}
	if observe != nil {
		for _, title := range row.Items {
			if hub := earlier(title); hub != "" {
				observe(row.HubID, title, "earlier_row", hub)
			}
		}
	}
	return kept
}

// Vela refreshes both progress purposes independently and uses Next Up to
// choose episode actions. The console uses the same candidates for a preview
// and can show the deduped shelves.
func dedupeContinuationFor(ctx context.Context, protocol core.Protocol) bool {
	_, preview := previewKey(ctx)
	return preview || protocol != "vela"
}

func arrangePageRows(rows []core.HomeRow, pl *pagePlan, user int64, hc core.HubContext, def int) []core.HomeRow {
	maxRows := def
	if maxRows <= 0 {
		maxRows = 14
	}
	if pl != nil && pl.page.ListOrder {
		return arrangeListRows(rows, pl, user, hc, nil, nil)
	}
	var activeRows []core.HomeRow
	for _, row := range rows {
		p := pl.match(row)
		if p == nil || row.EmptyReason != "" || !rowHasItems(row) {
			continue
		}
		if code, _ := p.hiddenReason(user, hc); code != "" {
			continue
		}
		activeRows = append(activeRows, row)
	}
	availableWatchlists := visibleWatchlistCompanions(activeRows)
	var pool []arrangeCandidate
	hidden := []core.HomeRow{}
	counts := map[string]int{}
	for _, row := range rows {
		row = resetPlacement(row)
		p := matchPlacement(pl, row, availableWatchlists)
		if p == nil {
			continue
		}
		applyRule(&row, p)
		if code, why := p.hiddenReason(user, hc); why != "" {
			row.Hidden, row.HiddenCode, row.HiddenReason = true, code, why
			row.EmptyReason, row.EmptyCount, row.MinimumCount = "", 0, 0
			hidden = append(hidden, row)
			continue
		}
		if pl.onlyFixed() && p.Mode != core.PlacementPinned {
			row.Hidden, row.HiddenCode, row.HiddenReason = true, "only_fixed", "This page only shows rows you chose"
			hidden = append(hidden, row)
			continue
		}
		if row.DuplicateOf != "" {
			row.Hidden, row.HiddenCode, row.HiddenReason = true, "duplicate", duplicateRowReason
			hidden = append(hidden, row)
			continue
		}
		if row.EmptyReason != "" {
			row.Hidden = true
			hidden = append(hidden, row)
			continue
		}
		if !rowHasItems(row) {
			row.Hidden, row.HiddenCode, row.HiddenReason = true, "empty", "No titles right now"
			hidden = append(hidden, row)
			continue
		}
		pool = append(pool, arrangeCandidate{row, p, 0, p.Status == "always"})
	}
	compactMissingPins(pl, pool)
	// Give starter rows their usual order within the slots left by the
	// eligible fixed rows, after those rows have moved to close any gaps.
	eligible := make([]core.HomeRow, 0, len(pool))
	placements := make(map[string]*rule, len(pool))
	for _, c := range pool {
		eligible = append(eligible, c.r)
		if !pl.starterAuto(c.p) {
			placements[c.r.HubID] = c.p
		}
	}
	defaults := leadDefaults(eligible, placements)
	for i := range pool {
		c := &pool[i]
		if fallback := defaults[c.r.HubID]; fallback != nil && pl.starterAuto(c.p) {
			fallback.MinSlot = min(fallback.MinSlot, maxRows)
			c.p = fallback
			// Worded from its real neighbour once placed (etherPlacedWhy).
			c.r.Why = whyFitLeads
		}
	}
	// Explanation-only hidden rows are absent from the apps' candidate list.
	// Compute ranking from the eligible pool so their presence in a preview
	// cannot change the relative effect of owner priority weights.
	for i := range pool {
		c := &pool[i]
		c.rank = float64(len(pool) - i)
		if c.p != nil {
			if c.p.Priority > 0 {
				c.rank *= c.p.Priority
			}
			if c.p.Status == "always" {
				c.rank += 10000
			}
			if c.p.Slot > 0 && c.p.Layer == core.RowLayerViewer {
				c.rank += 100000
			}
		}
	}
	sort.SliceStable(pool, func(i, j int) bool { return pool[i].rank > pool[j].rank })
	out := []core.HomeRow{}
	var placed []*rule
	used := make([]bool, len(pool))
	needsExplicitAlways := func(c arrangeCandidate, tally map[string]int) bool {
		if !c.explicitAlways || c.p == nil {
			return false
		}
		if c.p.MaxPerPage > 0 && tally[c.p.Row] >= c.p.MaxPerPage {
			return false
		}
		if c.p.Slot > 0 && tally[c.p.Row] >= 1 {
			return false
		}
		return true
	}
	remainingAlways := func() int {
		sim := make(map[string]int, len(counts))
		for k, n := range counts {
			sim[k] = n
		}
		rem := 0
		for i, c := range pool {
			if used[i] || !needsExplicitAlways(c, sim) {
				continue
			}
			sim[c.p.Row]++
			rem++
		}
		return rem
	}
	for slot := 1; slot <= maxRows || remainingAlways() > 0; slot++ {
		remAlways := remainingAlways()
		allowOptional := slot <= maxRows && len(out)+remAlways < maxRows
		pick := -1
		displacedPick := false
		deadline := 101
		for i, c := range pool {
			if used[i] {
				continue
			}
			must := needsExplicitAlways(c, counts)
			if !must && !allowOptional {
				continue
			}
			p := c.p
			if p != nil {
				if p.MaxPerPage > 0 && counts[p.Row] >= p.MaxPerPage {
					continue
				}
				if p.Slot > 0 {
					if !must && p.Slot != slot {
						continue
					}
					if must && p.Slot > slot {
						continue
					}
				}
				if p.MinSlot > slot {
					continue
				}
				if p.MaxSlot > 0 && p.MaxSlot < slot && !must {
					continue
				}
				if p.Slot == slot {
					pick = i
					break
				}
				if must && p.Slot > 0 && p.Slot < slot {
					if !displacedPick {
						pick = i
						displacedPick = true
					}
					continue
				}
				if !displacedPick && p.MaxSlot > 0 && p.MaxSlot < deadline {
					pick = i
					deadline = p.MaxSlot
					continue
				}
			}
			if pick < 0 {
				pick = i
			}
		}
		if pick < 0 {
			if remAlways == 0 {
				break
			}
			bestTarget := 1000
			for i, c := range pool {
				if used[i] || !needsExplicitAlways(c, counts) {
					continue
				}
				target := max(c.p.Slot, c.p.MinSlot)
				if target == 0 {
					target = slot
				}
				if pick < 0 || target < bestTarget {
					pick = i
					bestTarget = target
				}
			}
			if pick < 0 {
				break
			}
		}
		used[pick] = true
		c := pool[pick]
		c.r.Slot = slot
		if c.p != nil {
			counts[c.p.Row]++
		}
		out = append(out, c.r)
		placed = append(placed, c.p)
	}
	orderFanOuts(out, placed)
	for i, p := range placed {
		if p != nil && p.Mode == core.PlacementPinned {
			if original := pl.byRow[p.RowID]; original != nil && original.Slot > 0 && original.Slot != i+1 {
				out[i].Why = pinMovedWhy(original, i+1, out)
			}
		}
	}
	etherPlacedWhy(out)
	return append(out, hidden...)
}

func compactMissingPins(pl *pagePlan, pool []arrangeCandidate) {
	if pl == nil {
		return
	}
	present := map[int]bool{}
	for _, c := range pool {
		if c.explicitAlways && c.p.Slot > 0 {
			present[c.p.Slot] = true
		}
	}
	missing := unavailablePinSlots(pl, present)
	for i, c := range pool {
		if c.explicitAlways && c.p.Slot > 0 {
			shift := sort.SearchInts(missing, c.p.Slot)
			if shift == 0 {
				continue
			}
			p := *c.p
			p.Slot -= shift
			pool[i].p = &p
		}
	}
}

// A configured fixed spot takes space only when its row can show. Count
// those missing positions, without collapsing gaps left for automatic rows.
func unavailablePinSlots(pl *pagePlan, present map[int]bool) []int {
	missing := map[int]bool{}
	for _, p := range pl.rules {
		slot := p.Slot
		switch {
		case p.Mode == core.PlacementPinned:
		case p.Mode == core.PlacementHide && p.row != nil && p.row.Placement.Mode == core.PlacementPinned:
			slot = p.row.Placement.Position
		default:
			continue
		}
		if slot > 0 && !present[slot] {
			missing[slot] = true
		}
	}
	slots := make([]int, 0, len(missing))
	for slot := range missing {
		slots = append(slots, slot)
	}
	sort.Ints(slots)
	return slots
}

// A split watchlist occupies two slots only when both shelves have titles.
func visibleWatchlistCompanions(rows []core.HomeRow) map[string]struct{} {
	available := make(map[string]struct{})
	for _, row := range rows {
		if core.WatchlistHubAvailable(row.HubID) && !row.Hidden && rowHasItems(row) {
			available[strings.TrimSuffix(row.HubID, ".available")] = struct{}{}
		}
	}
	return available
}

func matchPlacement(pl *pagePlan, row core.HomeRow, availableWatchlists map[string]struct{}) *rule {
	p := pl.match(row)
	if p != nil && p.Slot > 0 && core.WatchlistHubComing(row.HubID) {
		if _, ok := availableWatchlists[strings.TrimSuffix(row.HubID, ".coming")]; ok {
			coming := *p
			coming.Slot++
			return &coming
		}
	}
	return p
}

// pinToPositions moves the rows pinned to a position onto it, counting every
// row shown (plugin surface rows too), lowest position first; the other
// rows keep their order around them.
func pinToPositions(rows []core.HomeRow, pl *pagePlan) []core.HomeRow {
	type pin struct {
		row core.HomeRow
		at  int
	}
	var pins []pin
	availableWatchlists := visibleWatchlistCompanions(rows)
	rest := make([]core.HomeRow, 0, len(rows))
	for _, r := range rows {
		at := 0
		if r.Present.Surface != nil {
			if p := pl.byRow[r.RowID]; p != nil && p.Mode == core.PlacementPinned {
				at = p.Slot
			}
		} else if p := matchPlacement(pl, r, availableWatchlists); p != nil && p.Mode == core.PlacementPinned && !r.Hidden {
			at = p.Slot
		}
		if at > 0 {
			pins = append(pins, pin{r, at})
			continue
		}
		rest = append(rest, r)
	}
	if len(pins) == 0 {
		return rows
	}
	sort.SliceStable(pins, func(i, j int) bool { return pins[i].at < pins[j].at })
	present := map[int]bool{}
	for _, p := range pins {
		present[p.at] = true
	}
	missing := unavailablePinSlots(pl, present)
	next := 0
	for _, p := range pins {
		slot := p.at - 1 - sort.SearchInts(missing, p.at)
		at := min(max(slot, next), len(rest))
		rest = append(rest[:at], append([]core.HomeRow{p.row}, rest[at:]...)...)
		next = at + 1
	}
	return rest
}

// whyFitLeads and whyFitAfter word where a row the page leaves to the
// viewer's taste landed, from the row really above it.
const (
	whyFitLeads = "First: the best fit for what this viewer plays"
	whyFitAfter = ": the next best fit for what this viewer plays"
)

// etherPlacedWhy rewords the "Why here" of rows placed by fit from their
// real neighbour, once the order is final.
func etherPlacedWhy(rows []core.HomeRow) {
	prev := ""
	for i := range rows {
		if rows[i].Hidden {
			continue
		}
		if rows[i].Why == whyFitLeads || strings.HasSuffix(rows[i].Why, whyFitAfter) {
			if prev == "" {
				rows[i].Why = whyFitLeads
			} else {
				rows[i].Why = "After " + prev + whyFitAfter
			}
		}
		prev = rows[i].Title
	}
}

// orderFanOuts keeps the rows of a one-row-per-library row in the order
// of its libraries, within the places the arrangement gave them.
func orderFanOuts(out []core.HomeRow, placed []*rule) {
	groups := map[string][]int{}
	for i, p := range placed {
		if p != nil && p.row != nil && p.row.Scope.PerLibrary && out[i].Library != 0 {
			groups[p.RowID] = append(groups[p.RowID], i)
		}
	}
	for _, idx := range groups {
		if len(idx) < 2 {
			continue
		}
		rows := make([]core.HomeRow, len(idx))
		rules := make([]*rule, len(idx))
		for j, i := range idx {
			rows[j], rules[j] = out[i], placed[i]
		}
		order := make([]int, len(idx))
		for j := range order {
			order[j] = j
		}
		row := rules[0].row
		sort.SliceStable(order, func(a, b int) bool {
			return fanOutIndex(row, rows[order[a]].Library) < fanOutIndex(row, rows[order[b]].Library)
		})
		for j, i := range idx {
			out[i], placed[i] = rows[order[j]], rules[order[j]]
			out[i].Slot = i + 1
		}
	}
}

// fanOutIndex is a library's place in a one-row-per-library row: its
// chosen order, or library order when the row draws from any library.
func fanOutIndex(row *core.Row, lib core.LibraryID) int {
	if len(row.Scope.Libraries) > 0 {
		if i := slices.Index(row.Scope.Libraries, lib); i >= 0 {
			return i
		}
		return len(row.Scope.Libraries) + int(lib)
	}
	return int(lib)
}

// pinMovedWhy explains a pinned row that isn't at its position: which row
// holds the place and why, or that the page has fewer rows above it.
func pinMovedWhy(p *rule, at int, rows []core.HomeRow) string {
	base := p.why(p.Slot)
	if p.Slot >= 1 && p.Slot <= len(rows) && p.Slot != at {
		taker := rows[p.Slot-1]
		switch {
		case taker.Pinned && taker.Layer == core.RowLayerViewer && p.Layer != core.RowLayerViewer:
			return fmt.Sprintf("%s; %s is pinned there just for this viewer, so it's at #%d", base, taker.Title, at)
		case taker.Pinned:
			return fmt.Sprintf("%s; %s is pinned there too, so it's at #%d", base, taker.Title, at)
		default:
			return fmt.Sprintf("%s; %s holds #%d, so it's at #%d", base, taker.Title, p.Slot, at)
		}
	}
	if at <= 1 {
		return fmt.Sprintf("%s; nothing else shows above it, so it's at #1", base)
	}
	return fmt.Sprintf("%s; only %d rows show above it, so it's at #%d", base, at-1, at)
}

func resetPlacement(row core.HomeRow) core.HomeRow {
	if row.EmptyReason == "" {
		row.Hidden, row.HiddenCode, row.HiddenReason = false, "", ""
	}
	row.Slot, row.Pinned = 0, false
	row.ExplicitLibrary, row.Picked = false, false
	row.Layer, row.Mode, row.RowID, row.Why = core.RowLayerEther, "", "", "Fits what this viewer plays"
	return row
}

// applyRule stamps a page rule's look and placement onto a row.
func applyRule(row *core.HomeRow, p *rule) {
	if row.Kind == KindTop10 || row.Kind == KindTop10Today {
		row.Hub.RankedTop10 = true
	}
	row.Personal = personalBadge(row.Kind) || row.Present.Personal
	if p == nil {
		return
	}
	row.RowID, row.Library, row.Mode, row.Layer = p.RowID, p.Library, p.Mode, p.Layer
	row.ExplicitLibrary = p.row != nil && len(p.row.Scope.Libraries) > 0
	row.Picked = p.Source == KindPickedByEther
	row.Look = p.Look
	row.Why = p.why(p.Slot)
	if p.Slot > 0 && p.Status == "always" {
		row.Pinned = true
	}
	if p.Look.Trailer != nil {
		row.Hub.PreviewOnFocus = *p.Look.Trailer
	}
	if p.Look.Numbered != nil {
		row.Hub.RankedTop10 = *p.Look.Numbered
	}
	if p.Name != "" && !(p.Source == KindWatchlist && row.Hub.TitleMessage != nil &&
		(core.WatchlistHubAvailable(row.HubID) || core.WatchlistHubComing(row.HubID))) {
		// Fill "{library}" when the rule belongs to a single library (a fan-out
		// row, a library page, or a Home row scoped to one library); strip it otherwise.
		if name := core.FillRowLibraryName(p.Name, p.libraryName); name != "" {
			row.Title = name
			row.Hub.Title = name
			row.Hub.TitleMessage = nil
			return
		}
	}
	if p.Library != 0 && p.libraryName != "" && isPreparedHomeTitleSource(p.Source) {
		row.Title += " " + p.libraryName
		row.Hub.Title = row.Title
		row.Hub.TitleMessage = rowtext.Template("{row} {library}", "row", strings.TrimSuffix(row.Title, " "+p.libraryName), "library", p.libraryName)
	}
}

// SetExtraHomeRows supplies the additional production rows for owner previews.
// Wire once during startup, before serving requests.
func (e *Engine) SetExtraHomeRows(fn func(context.Context, *core.User, core.HubContext, string, int) []core.Hub) {
	e.extraHomeRows = fn
}

func hubKind(id string) string {
	switch {
	case pluginFacetHub(id):
		return KindPluginFacet
	case strings.Contains(id, "continue"), strings.Contains(id, "inprogress"):
		return KindContinue
	case strings.Contains(id, "recentlyadded"):
		return KindRecentlyAdded
	case id == "home.ondeck":
		return KindUpNext
	case isAvailabilityHub(id):
		kind, _ := sourceOf(id, "")
		return kind
	case strings.HasPrefix(id, "recent.library.playlists."):
		return KindLibraryPlaylists
	case strings.Contains(id, "playlist"):
		return KindPlaylists
	}
	// An engine or collection row from before a restart ("movie.cluster.…", "collection.…").
	if k := parseHubKind(id); k != "other" && (strings.HasPrefix(id, "home.") || strings.HasPrefix(id, "movie.") || strings.HasPrefix(id, "tv.") || strings.HasPrefix(id, "collection.")) {
		return k
	}
	return id
}

func rowsFromHubs(hubs []core.Hub) []core.HomeRow {
	rows := make([]core.HomeRow, 0, len(hubs))
	for _, h := range hubs {
		rows = append(rows, core.HomeRow{HubID: h.ID, Title: h.Title, Kind: hubKind(h.ID), Source: core.RowSourcePlex, Items: h.Items, Hub: h})
	}
	return rows
}

// FinalizeHome arranges the complete Plex row list after all producers ran.
func (e *Engine) FinalizeHome(ctx context.Context, user *core.User, hc core.HubContext, section string, hubs []core.Hub) ([]core.Hub, error) {
	ctx = core.WithCatalogViewer(ctx, user)
	rows := rowsFromHubs(hubs)
	rows = e.finalizeHomeRows(ctx, user, hc, section, rows)
	out := make([]core.Hub, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.Hub)
	}
	return out, nil
}

// finalizeHomeRows is shared by both wire-shaped and neutral adapters.
func (e *Engine) finalizeHomeRows(ctx context.Context, user *core.User, hc core.HubContext, section string, rows []core.HomeRow) []core.HomeRow {
	return e.finalizeHomeRowsForSituation(ctx, user, hc, section, rows, core.HomeSituation{})
}

// pageSection resolves the section an app asks for: "" or "home", a
// library ("library:<id>", its first rows tab), a rows tab
// ("library:<id>/<tab>"), or a section the app knows only by id.
func (e *Engine) pageSection(section string, sectionID int) string {
	if section == "" || section == surfHome {
		if sectionID > 0 {
			return surfHome
		}
		return surfHome
	}
	if core.PageKey(section).Valid() {
		return section
	}
	if _, ok := parseLibrarySection(section); ok {
		return section
	}
	if sectionID > 0 {
		return librarySectionName(sectionID)
	}
	return surfHome
}

func (e *Engine) finalizeHomeRowsForSituation(ctx context.Context, user *core.User, hc core.HubContext, section string, rows []core.HomeRow, situation core.HomeSituation) []core.HomeRow {
	ctx = core.WithCatalogViewer(ctx, user)
	if user == nil {
		user = &core.User{}
	}
	if hc.Now.IsZero() {
		hc.Now = e.now()
	}
	hc.Now = hc.Now.In(e.loc)
	if section != "" && section != surfHome && !core.PageKey(section).Valid() && !strings.HasPrefix(section, "library:") {
		section = e.pageSection(section, hc.SectionID)
	}
	if hc.HomeScoped {
		section = surfHome
	}
	pl := e.planFor(ctx, user.ID, section)
	def := legacyHomePicks
	if pl.key != core.PageHome {
		def = legacyLibraryPicks
	}
	if lib, _, ok := pl.key.Library(); ok && !pl.saved && pl.libraries[lib].Plugin != "" {
		def = 8 // Default automatic picks for plugin libraries without a saved list.
	}
	pl = e.pluginDefaultPlan(pl, rows)
	for i := range rows {
		e.hubMu.RLock()
		kind := e.hubKinds[rows[i].HubID]
		e.hubMu.RUnlock()
		if kind != "" {
			rows[i].Kind = kind
		}
	}
	// Recently Added is the catalogue's newest additions, not picks: keep
	// only titles this viewer could plausibly want (toppicks.go), unless the
	// page pins it and so wants any available additions.
	var taste *Taste
	if slices.ContainsFunc(rows, func(r core.HomeRow) bool { return r.Kind == KindRecentlyAdded }) {
		if model, _ := e.pageTasteModel(ctx, user, hc); model != nil {
			taste = model.taste
		}
	}
	kept := rows[:0]
	for _, r := range rows {
		if r.Kind == KindRecentlyAdded {
			p := pl.match(r)
			always := p != nil && p.Status == "always" && p.active(user.ID, hc)
			curated := curateFeed(r, taste)
			if curated.Hidden {
				if !always && len(curated.Items) > 0 {
					setMinimumDiagnostic(&curated, len(curated.Items), recentlyAddedMinItems)
					kept = append(kept, curated)
				}
				if always {
					if len(curated.Items) > 0 {
						curated.Hidden = false
						curated.HiddenCode = ""
						curated.HiddenReason = ""
						curated.Hub.Items = curated.Items
						kept = append(kept, curated)
					} else if rowHasItems(r) {
						kept = append(kept, r)
					}
				}
				continue
			}
			r = curated
			r.Hub.Items = curated.Items
		}
		kept = append(kept, r)
	}
	rows = e.applyEtherCollections(ctx, pl, user, hc, kept)
	rows = e.skipHomeUtilityTitles(ctx, user, hc, pl, rows)
	var arranged []core.HomeRow
	observe := core.ObserveSkippedRowTitles(ctx)
	if pl.page.ListOrder {
		unwatched := unwatchedRowCounts(ctx, user, hc, pl, rows, situation)
		arranged = arrangeListRows(rows, pl, user.ID, hc, unwatched, observe)
	} else {
		arranged = arrangePageRows(rows, pl, user.ID, hc, def)
	}
	previewWindow, _ := ctx.Value(previewCardWindowKey{}).(int)
	arranged = dedupeComposedRowsWithWindow(arranged, observe, dedupeContinuationFor(ctx, situation.Protocol), previewWindow)
	out := []core.HomeRow{}
	for _, row := range arranged {
		if !row.Hidden {
			out = append(out, row)
		} else if diagnostics, ok := ctx.Value(pageDiagnosticsKey{}).(*[]core.HomeRow); ok && row.EmptyReason != "" {
			*diagnostics = append(*diagnostics, row)
		}
	}
	return out
}

// unwatchedRowCounts reports how many entries will survive Hide Watched.
func unwatchedRowCounts(ctx context.Context, user *core.User, hc core.HubContext, pl *pagePlan, rows []core.HomeRow, situation core.HomeSituation) map[string]int {
	counts := map[string]int{}
	hideSuggestions := slices.ContainsFunc(pl.rules, func(r *rule) bool {
		return r.Source == KindPickedByEther && r.Look.HideWatched && r.active(user.ID, hc)
	})
	var titles []core.Title
	var filtered []core.HomeRow
	for _, row := range rows {
		p := pl.match(row)
		if p != nil && (!p.Look.HideWatched || !p.active(user.ID, hc)) ||
			p == nil && (!hideSuggestions || !pl.canFillSuggestion(row, user.ID, hc)) {
			continue
		}
		if row.UnwatchedItemCount != nil {
			counts[listRowIdentity(row)] = *row.UnwatchedItemCount
		} else if len(row.Items) > 0 && situation.TitlesWatched != nil {
			filtered = append(filtered, row)
			titles = append(titles, row.Items...)
		}
	}
	if len(titles) == 0 {
		return counts
	}
	watched, err := situation.TitlesWatched(ctx, user, titles)
	if err != nil {
		return counts
	}
	for _, row := range filtered {
		count := max(row.Hub.ItemCount, len(row.Items))
		for _, title := range row.Items {
			if watched[title.Key] {
				count--
			}
		}
		counts[listRowIdentity(row)] = count
	}
	return counts
}

// pluginDefaultPlan is a plugin library page the owner never saved: its
// downloaded shelves in the order their library produced them.
func (e *Engine) pluginDefaultPlan(pl *pagePlan, rows []core.HomeRow) *pagePlan {
	if pl == nil || pl.saved {
		return pl
	}
	id, _, isLibrary := pl.key.Library()
	if !isLibrary || pl.libraries[id].Plugin == "" {
		return pl
	}
	page := core.RowPage{Key: pl.key, ListOrder: true, Rows: []core.Row{}}
	for _, r := range rows {
		if !strings.HasPrefix(r.HubID, "plugin:") {
			continue
		}
		source, param := sourceOf(r.HubID, r.Kind)
		row := core.Row{
			ID:     stableRowID(pl.key, r.HubID),
			Source: core.RowSource{Kind: source},
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: len(page.Rows) + 1,
				Audience: core.Audience{Mode: core.AudienceEveryone}},
		}
		if source == SourceShelf {
			row.ID = stableRowID(pl.key, source+param)
			row.Source.Params = map[string]string{"shelf": param}
		} else if source == KindContinue {
			row.ID = stableRowID(pl.key, source)
		} else {
			// Automatic facet buckets each have their own producer ID.
			// Bind those IDs directly so the fallback catalogue template
			// cannot discard them as unknown row sources.
			row.Source.Kind, row.PickedHub = r.Kind, r.HubID
			if pluginFacetHub(r.HubID) {
				row.Source.Kind = KindPluginFacet
			}
		}
		page.Rows = append(page.Rows, row)
	}
	if len(page.Rows) == 0 {
		return pl
	}
	compiled := compilePage(page, false, pl.viewer, pl.libraries)
	compiled.byHub = pl.byHub
	return compiled
}

// stableRowID derives a row id for a default page's row, so previews and
// apps see the same id until the owner saves the page.
func stableRowID(key core.PageKey, s string) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	var h uint64 = 1469598103934665603
	for _, c := range string(key) + "|" + s {
		h ^= uint64(c)
		h *= 1099511628211
	}
	out := []byte{'r'}
	for i := 0; i < 8; i++ {
		out = append(out, alphabet[h%32])
		h /= 32
	}
	return string(out)
}

// HomeRowEnabled checks whether Home shows an app-built row (Continue
// Watching) for the viewer now.
func (e *Engine) HomeRowEnabled(ctx context.Context, user *core.User, hc core.HubContext, id string) bool {
	return e.homeRowEnabled(ctx, user, hc, id, true)
}

// LegacyLiveHomeEnabled gates the original On Now shelf independently of the default Live now rows.
func (e *Engine) LegacyLiveHomeEnabled(ctx context.Context, user *core.User, hc core.HubContext) bool {
	return e.homeRowEnabled(ctx, user, hc, KindLive, false)
}

func (e *Engine) homeRowEnabled(ctx context.Context, user *core.User, hc core.HubContext, id string, defaultLive bool) bool {
	ctx = core.WithCatalogViewer(ctx, user)
	hc.SectionID = 0
	if hc.Now.IsZero() {
		hc.Now = e.now()
	}
	hc.Now = hc.Now.In(e.loc)
	viewer := userID(user)
	row := core.HomeRow{HubID: id, Kind: hubKind(id)}
	pl := e.homeGatePlan(ctx, viewer, row)
	p := pl.match(row)
	if p == nil {
		// The default layout serves Live now through its themed rows.
		return defaultLive && id == KindLive && !pl.saved
	}
	return p.active(viewer, hc)
}

// LiveDiscoveryEnabled retains the provider's On Now shelf when the legacy
// Home source is absent. An explicit rule for the legacy source still applies.
func (e *Engine) LiveDiscoveryEnabled(ctx context.Context, user *core.User, hc core.HubContext) bool {
	ctx = core.WithCatalogViewer(ctx, user)
	hc.SectionID = 0
	if hc.Now.IsZero() {
		hc.Now = e.now()
	}
	hc.Now = hc.Now.In(e.loc)
	viewer := userID(user)
	row := core.HomeRow{HubID: KindLive, Kind: KindLive}
	rule := e.homeGatePlan(ctx, viewer, row).match(row)
	return rule == nil || rule.active(viewer, hc)
}

// HomeRowPinnedPosition returns a saved, active slot for the requesting viewer.
func (e *Engine) HomeRowPinnedPosition(ctx context.Context, user *core.User, hc core.HubContext, id string) int {
	ctx = core.WithCatalogViewer(ctx, user)
	if hc.Now.IsZero() {
		hc.Now = e.now()
	}
	hc.Now = hc.Now.In(e.loc)
	viewer := userID(user)
	p, saved := e.homePageCached(ctx)
	if !saved {
		return 0
	}
	row := core.HomeRow{HubID: id, Kind: hubKind(id)}
	_, _, isRowID := pageRowID(row.HubID)
	if !isRowID && e.rowNeedsEtherOptions(row) {
		p = e.resolveEtherOptions(ctx, p)
	}
	plan := compilePage(p, true, viewer, nil)
	matched := plan.match(row)
	if matched == nil || matched.Status != "always" || !matched.active(viewer, hc) {
		return 0
	}
	return matched.Slot
}

// PageRowEnabled checks the configured visibility of a native activity row
// without building the page or applying its row count.
func (e *Engine) PageRowEnabled(ctx context.Context, user *core.User, hc core.HubContext, id string) bool {
	if hc.SectionID <= 0 {
		return e.HomeRowEnabled(ctx, user, hc, id)
	}
	ctx = core.WithCatalogViewer(ctx, user)
	section := librarySectionName(hc.SectionID)
	if hc.Now.IsZero() {
		hc.Now = e.now()
	}
	hc.Now = hc.Now.In(e.loc)
	viewer := userID(user)
	pl := e.planFor(ctx, viewer, section)
	row := core.HomeRow{HubID: id, Kind: hubKind(id)}
	pl = e.pluginDefaultPlan(pl, []core.HomeRow{row})
	p := pl.match(row)
	if p == nil {
		// On the default plugin page, the automatic Recently Added row
		// can fill a suggestion slot even without an explicit rule.
		libID, _, library := pl.key.Library()
		return library && !pl.saved && pl.libraries[libID].Plugin != "" &&
			strings.HasPrefix(id, "library.recent.")
	}
	return p.active(viewer, hc)
}

// PageUsesSuggestionSlots reports whether the renderer needs to pass title
// membership for the shared layout to fill automatic slots.
func (e *Engine) PageUsesSuggestionSlots(ctx context.Context, user *core.User, section string) bool {
	plan := e.planFor(ctx, userID(user), section)
	return plan.page.ListOrder && plan.listed[KindPickedByEther]
}

func (e *Engine) FinalizeNeutralHome(ctx context.Context, user *core.User, situation core.HomeSituation, section string, candidates []core.NeutralHomeRow) ([]core.NeutralHomeRow, error) {
	return e.finalizeNeutralHome(ctx, user, situation, section, candidates, false)
}

// FinalizeNeutralHomeFill applies the page to a minimal hero fill. Shelf
// sparsity and taste curation must not discard the one or two missing slots.
func (e *Engine) FinalizeNeutralHomeFill(ctx context.Context, user *core.User, situation core.HomeSituation, section string, candidates []core.NeutralHomeRow) ([]core.NeutralHomeRow, error) {
	return e.finalizeNeutralHome(ctx, user, situation, section, candidates, true)
}

func (e *Engine) finalizeNeutralHome(ctx context.Context, user *core.User, situation core.HomeSituation, section string, candidates []core.NeutralHomeRow, fill bool) ([]core.NeutralHomeRow, error) {
	ctx = core.WithCatalogViewer(ctx, user)
	hc := core.HubContext{Daypart: situation.Daypart, Weekend: situation.Weekend, Now: situation.Now, SectionID: situation.LibraryID, Product: situation.Product, Platform: situation.Platform, SessionID: situation.SessionID, ClientID: situation.ClientID}
	rows := make([]core.HomeRow, 0, len(candidates))
	byID := make(map[string]core.NeutralHomeRow, len(candidates))
	for _, candidate := range candidates {
		id := candidate.ProducerID
		if id == "" {
			id = candidate.ID
		}
		kind := candidate.Kind
		if kind == "" {
			kind = hubKind(id)
		}
		items := candidate.Items
		h := core.Hub{ID: id, CollectionEdited: candidate.CollectionEdited, Title: candidate.Title, TitleMessage: candidate.TitleMessage, Type: candidate.Type, Items: items, ItemCount: candidate.ItemCount, PreviewOnFocus: candidate.PreviewOnFocus, RankedTop10: candidate.RankedTop10}
		if candidate.ItemLimit > 0 && len(items) > candidate.ItemLimit {
			h.Items, h.Backfill = items[:candidate.ItemLimit], items[candidate.ItemLimit:]
			h.ItemCount = candidate.ItemLimit
		}
		rows = append(rows, core.HomeRow{HubID: id, ProjectionID: candidateProjectionID(candidate), UnwatchedItemCount: candidate.UnwatchedItemCount, Title: candidate.Title, Kind: kind, Source: core.RowSourcePrecomposed, Items: h.Items, Hub: h})
		byID[candidate.ID] = candidate
	}
	var arranged []core.HomeRow
	if fill {
		if user == nil {
			return nil, core.ErrUnauthorized
		}
		hc.Now = hc.Now.In(e.loc)
		placed := arrangePageRows(rows, e.planFor(ctx, user.ID, section), user.ID, hc, legacyHomePicks)
		for _, row := range dedupeComposedRows(placed, nil, dedupeContinuationFor(ctx, situation.Protocol)) {
			if !row.Hidden {
				arranged = append(arranged, row)
			}
		}
	} else {
		arranged = e.finalizeHomeRowsForSituation(ctx, user, hc, section, rows, situation)
	}
	libs := e.presentationLibraries(ctx)
	_, tab, _ := e.pageKeyFor(ctx, section).Library()
	if !fill && user != nil {
		arranged = e.withSurfaceRows(ctx, arranged, e.planFor(ctx, user.ID, section), user.ID, hc, byID)
	}
	out := make([]core.NeutralHomeRow, 0, len(arranged))
	for _, row := range arranged {
		id := row.HubID
		if row.ProjectionID != "" {
			id = row.ProjectionID
		}
		candidate, ok := byID[id]
		if !ok {
			if row.Kind != SourceSurface {
				continue
			}
			candidate = core.NeutralHomeRow{ID: row.HubID, Title: row.Title, Kind: SourceSurface}
		}
		if candidate.ItemLimit > 0 || row.Hub.CollectionEdited || (row.Kind == KindContinue || row.Kind == KindRecentlyAdded) && len(candidate.Items) != len(row.Items) {
			candidate.Items, candidate.ItemCount = row.Items, row.Hub.ItemCount
			candidate.CollectionEdited = true
		}
		candidate.PreviewOnFocus = row.Hub.PreviewOnFocus
		candidate.PreviewOnFocusPolicy = row.Look.Trailer
		candidate.RankedTop10 = row.Hub.RankedTop10
		candidate.Always = row.Mode == core.PlacementPinned
		candidate.Style = row.Look.Style
		candidate.HideWatched = row.Look.HideWatched
		candidate.Title, candidate.TitleMessage = row.Title, row.Hub.TitleMessage
		own := candidate.Present
		candidate.Present = presentationFor(row, libs, situation.LibraryID, tab)
		// The row's own default look (a plugin shelf's declared layout)
		// applies when the page leaves the look to the source.
		if candidate.Present.Layout == "" {
			candidate.Present.Layout = own.Layout
		}
		// A shelf that is the viewer's own (Jump back in, Liked, Recently
		// played) is personal whatever the page says.
		candidate.Present.Personal = candidate.Present.Personal || own.Personal || candidate.Purpose == core.PurposeRecentContexts || candidate.Purpose == core.PurposeLiked
		out = append(out, candidate)
	}
	return out, nil
}

func candidateProjectionID(candidate core.NeutralHomeRow) string {
	if candidate.ProducerID != "" {
		return candidate.ID
	}
	return ""
}

// withSurfaceRows inserts the page's plugin surface rows (stubs Vela draws
// from the plugin's document) at their page positions. Apps filter the
// surfaces they cannot draw.
func (e *Engine) withSurfaceRows(ctx context.Context, rows []core.HomeRow, pl *pagePlan, user int64, hc core.HubContext, existing map[string]core.NeutralHomeRow) []core.HomeRow {
	if pl == nil || e.opts.Surfaces == nil || !pl.listed[SourceSurface] {
		return rows
	}
	byKey := map[string]core.SurfaceInfo{}
	for _, s := range e.opts.Surfaces(ctx) {
		byKey[s.Plugin+":"+s.ID] = s
	}
	for _, r := range pl.rules {
		// A list-order page has no pinned rows; a hidden row is already inactive.
		if r.Source != SourceSurface || r.row == nil || !r.active(user, hc) || pl.onlyFixed() && !pl.page.ListOrder && r.Mode != core.PlacementPinned {
			continue
		}
		key := r.row.Source.Param("surface", "")
		info, ok := byKey[key]
		if !ok {
			continue
		}
		id := "surface:" + key
		if _, dup := existing[id]; dup {
			continue
		}
		title := core.FillRowLibraryName(r.Name, r.libraryName)
		if title == "" {
			title = info.Title
		}
		row := core.HomeRow{HubID: id, RowID: r.RowID, Kind: SourceSurface, Title: title, Source: core.RowSourceOwner,
			Layer: r.Layer, Mode: r.Mode, Look: r.Look, Why: r.why(r.Slot), Hub: core.Hub{ID: id, Title: title},
			Present: core.RowPresentation{RowID: r.RowID, Surface: &core.RowSurface{Plugin: info.Plugin, PluginName: info.PluginName, Surface: info.WireID}}}
		var at int
		switch {
		case r.Mode == core.PlacementPinned:
			at = min(max(r.Slot-1, 0), len(rows))
		default:
			at = min(1, len(rows))
		}
		rows = append(rows[:at], append([]core.HomeRow{row}, rows[at:]...)...)
	}
	// Pinned positions count the surface rows too.
	if pl.page.ListOrder {
		// The plan is read again after arranging; a row an owner save removed
		// in between has no rule and keeps its place at the end.
		order := func(row core.HomeRow) int {
			if r := pl.byRow[row.RowID]; r != nil {
				return r.Order
			}
			return math.MaxInt32
		}
		slices.SortStableFunc(rows, func(a, b core.HomeRow) int {
			return order(a) - order(b)
		})
		return rows
	}
	return pinToPositions(rows, pl)
}

func (e *Engine) presentationLibraries(ctx context.Context) map[core.LibraryID]core.PageLibrary {
	libs := map[core.LibraryID]core.PageLibrary{}
	for _, l := range e.pageLibraries(ctx) {
		libs[l.ID] = l
	}
	return libs
}

// presentationFor is how previews and apps should draw an arranged row.
func presentationFor(row core.HomeRow, libs map[core.LibraryID]core.PageLibrary, pageLibrary int, pageTab string) core.RowPresentation {
	if row.Present.Surface != nil {
		return row.Present
	}
	p := core.RowPresentation{RowID: row.RowID, Layout: row.Look.Style, Card: row.Look.Card, Personal: row.Personal,
		Library: row.Library, ExplicitLibrary: row.ExplicitLibrary, Picked: row.Picked, Numbered: row.Hub.RankedTop10, Trailer: row.Hub.PreviewOnFocus, HideWatched: row.Look.HideWatched,
		HideEpisodeCount: row.Look.EpisodeCount != nil && !*row.Look.EpisodeCount, CleanBackdrop: row.Look.CleanBackdrop}
	if p.Card == "" && (row.Kind == KindContinue || row.Kind == KindUpNext) &&
		slices.ContainsFunc(row.Items, func(item core.Title) bool { return item.Type == core.TypeEpisode }) {
		p.Card = "landscape"
	}
	lib := row.Library
	if lib == 0 {
		lib = core.LibraryID(pageLibrary)
	}
	if p.Card == "" && pageTab != "" {
		for _, tab := range libs[core.LibraryID(pageLibrary)].RowsTabs {
			if tab.Key == pageTab {
				p.Card = tab.Card
				break
			}
		}
	}
	if l, ok := libs[lib]; ok {
		p.Experience = l.Experience
		if p.Card == "" {
			p.Card = l.Card
		}
	}
	return p
}

var _ core.NeutralHomeLayoutSource = (*Engine)(nil)

func (e *Engine) HomeCandidatesFor(ctx context.Context, u *core.User, hc core.HubContext, limit int) ([]core.Hub, error) {
	return toHubs(e.home(ctx, u, hc, "", limit, false).Rows), nil
}

// HomeCandidatesWithPolicy applies per-request visibility before ranking.
func (e *Engine) HomeCandidatesWithPolicy(ctx context.Context, u *core.User, hc core.HubContext, limit int, allow func(context.Context, *core.User, *core.Title) bool) ([]core.Hub, error) {
	if allow == nil {
		return nil, errors.New("personalize: missing visibility policy")
	}
	p := e.homeWithPolicy(ctx, u, hc, "", limit, false, allow)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return toHubs(p.Rows), nil
}

// SectionCandidatesWithPolicy applies viewer visibility before section ranking.
func (e *Engine) SectionCandidatesWithPolicy(ctx context.Context, u *core.User, section core.MediaType, hc core.HubContext, limit int, allow func(context.Context, *core.User, *core.Title) bool) ([]core.Hub, error) {
	if allow == nil {
		return nil, errors.New("personalize: missing visibility policy")
	}
	p := e.homeWithPolicy(ctx, u, hc, section, limit, false, allow)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return append(toHubs(p.Rows), e.tvDiscoveryHubs(ctx, u, section, p.Context, limit)...), nil
}

var _ core.PolicyHomeCandidateSource = (*Engine)(nil)

func (e *Engine) SectionCandidatesFor(ctx context.Context, u *core.User, t core.MediaType, hc core.HubContext, limit int) ([]core.Hub, error) {
	p := e.home(ctx, u, hc, t, limit, false)
	return append(toHubs(p.Rows), e.tvDiscoveryHubs(ctx, u, t, p.Context, limit)...), nil
}

// LibraryUtilityHubs supplies library rows to apps that do not build their own
// Continue Watching and Recently Added shelves.
func (e *Engine) LibraryUtilityHubs(ctx context.Context, user *core.User, media core.MediaType, hc core.HubContext, limit int, allow func(context.Context, *core.User, *core.Title) bool) []core.Hub {
	pl := e.planFor(ctx, userID(user), e.sectionFor(media, hc))
	if user == nil || hc.HomeScoped || !pl.listed[KindContinue] && !pl.listed[KindRecentlyAdded] {
		return nil
	}
	var out []core.Hub
	for _, row := range e.utilityRowsForPlan(ctx, user, media, hc, max(1, limit), allow, pl) {
		out = append(out, row.Hub)
	}
	return out
}

// HubItemsFor resolves a specific hub by identifier from the viewer's warm
// model, the generic model, or the page's owner rows when the active page no
// longer includes that row (e.g. a cold-start showcase row after the viewer's
// personal model finishes building, or a shelf dropped under a wider count).
func (e *Engine) HubItemsFor(ctx context.Context, u *core.User, hc core.HubContext, id string, limit int) (core.Hub, bool) {
	if limit <= 0 {
		limit = 12
	}
	if hc.Now.IsZero() {
		hc.Now = e.now().In(e.loc)
	}
	user := core.User{}
	if u != nil {
		user = *u
	}
	ctx = core.WithCatalogViewer(ctx, &user)
	excluded, exclusionSig, err := e.exclusions(ctx, &user)
	if err != nil {
		return core.Hub{}, false
	}
	var section core.MediaType
	switch {
	case strings.HasPrefix(id, "movie."):
		section = core.TypeMovie
	case strings.HasPrefix(id, "tv."):
		section = core.TypeShow
	case hc.SectionID > 0:
		section, _ = e.sectionMediaType(ctx, hc.SectionID)
	}
	if section != "" && hc.SectionID == 0 {
		hc.SectionID = e.firstSectionID(ctx, section)
	}
	pl := e.planFor(ctx, user.ID, e.sectionFor(section, hc))
	var selected, shared *userModel
	needsModel := pl.needsRecommendationModel(user.ID, hc, e.canReadLibraryTopRated(section, hc))
	if needsModel {
		selected, shared = e.modelForPage(ctx, &user, hc, exclusionSig, pl.usesSharedChart(user.ID, hc, section))
	}
	owner, _ := e.ownerRows(ctx, &user, hc, section, pl, false, selected)
	e.refillHomeCollections(ctx, &user, hc, section, pl, selected, owner, false)
	if selected == nil {
		selected = &userModel{user: user, generic: true, taste: &Taste{}}
	}
	models := []*userModel{selected}
	if shared != nil && shared != selected {
		models = append(models, shared)
	}
	day := dayOf(hc.Now, e.loc)
	intent, _ := e.intentFor(user.ID, hc.Now)
	tune := resolveTuning(pl)
	allowed := e.allowedFor(&user)
	var scopedLibrary core.LibraryID
	if hc.HomeScoped {
		scopedLibrary = core.LibraryID(hc.SectionID)
	}
	var rated *candRow
	if rule := pl.match(core.HomeRow{HubID: id, Kind: hubKind(id)}); hubStem(id) == "toprated" || rule != nil && rule.Source == KindTopRated {
		rated, _ = e.readLibraryTopRated(ctx, &user, section, hc, pl)
	}
	for _, mod := range models {
		if mod == nil {
			continue
		}
		mod, _ = withSharedChart(mod, shared)
		if needsModel {
			mod, _, _ = e.libraryCandidates(ctx, &user, section, hc, mod)
		}
		mod = withLibraryTopRated(mod, rated, section)
		placed := append(append([]*candRow{}, owner...), e.pageRows(ctx, pl, mod, owner, &user, section, scopedLibrary)...)
		useUnwatchedHomeCollections(pl, placed)
		a := &assembly{visit: int64(day), plan: pl, model: mod, user: user, hc: hc, section: section, limit: limit,
			owner:   placed,
			allowed: allowed, excluded: excluded, day: day, intent: intent, tune: &tune,
			metadataRows: func(kind string) bool { return e.metadataRowAvailable(kind, section) }}
		cands := append(append([]*candRow{}, mod.rows...), a.owner...)
		for _, c := range cands {
			if a.hubID(c) != id {
				continue
			}
			rule := pl.match(core.HomeRow{HubID: id, Kind: c.kind})
			if rule == nil && !pl.canFillSuggestion(core.HomeRow{HubID: id, Kind: c.kind}, user.ID, hc) || rule != nil && !rule.active(user.ID, hc) {
				continue
			}
			var library core.LibraryID
			if section != "" {
				library = core.LibraryID(hc.SectionID)
			}
			hidden, err := e.hubHiddenTitles(ctx, &user, c, library)
			if err != nil {
				return core.Hub{}, false
			}
			a.hidden = hidden
			items := a.contextItems(c)
			if len(items) == 0 {
				continue
			}
			if hc.SectionID > 0 && e.opts.LibraryMembers != nil {
				keys := make([]core.RatingKey, len(items))
				for i, it := range items {
					keys[i] = it.t.Key
				}
				members, _, scoped, err := e.opts.LibraryMembers(ctx, core.LibraryID(hc.SectionID), keys)
				if err != nil {
					return core.Hub{}, false
				}
				if scoped {
					filtered := items[:0]
					for _, it := range items {
						if members[it.t.Key] {
							filtered = append(filtered, it)
						}
					}
					items = filtered
					if len(items) == 0 {
						continue
					}
				}
			}
			limitN := a.rowCap(c)
			if cs, ok := e.opts.Collections.(etherCollections); ok && ctx.Value(rawEtherRowsKey{}) == nil {
				if spec := e.editedEtherSpec(ctx, cs, pl, core.HomeRow{HubID: id, Kind: c.kind}); spec != nil {
					items = e.filterEtherCandidates(ctx, spec, &user, hc, items)
					a.etherSpecs = map[string]*core.CollectionSpec{id: spec}
					if spec.Limit > 0 {
						limitN = min(limit, spec.Limit)
					}
				}
			}
			more := len(items) > limitN
			if more {
				items = items[:limitN]
			}
			hr := a.homeRow(&rankedRow{c: c, items: items, hubID: id}, items, more)
			if rule := pl.match(hr); rule != nil {
				applyRule(&hr, rule)
			}
			return hr.Hub, len(hr.Items) > 0
		}
	}
	return core.Hub{}, false
}

// AvailabilityRows returns the definitions for the viewer's Home, including
// unsaved preview edits and any legacy combined row split by the plan.
func (e *Engine) AvailabilityRows(ctx context.Context, viewer *core.User) []core.Row {
	pl := e.planFor(core.WithCatalogViewer(ctx, viewer), userID(viewer), surfHome)
	var rows []core.Row
	for _, rule := range pl.rules {
		if isAvailabilityKind(rule.Source) && rule.Gate != "audience" {
			rows = append(rows, *rule.row)
		}
	}
	return rows
}

// WatchlistRows returns the Home definitions that can bind this viewer's watchlist.
func (e *Engine) WatchlistRows(ctx context.Context, viewer *core.User) []core.Row {
	pl := e.planFor(core.WithCatalogViewer(ctx, viewer), userID(viewer), surfHome)
	var rows []core.Row
	for _, rule := range pl.rules {
		if rule.Source == KindWatchlist && rule.Gate != "audience" && rule.row != nil {
			rows = append(rows, *rule.row)
		}
	}
	return rows
}

// hubHiddenTitles applies library membership, availability and viewer policy
// to the fallback row before contextItems ranks and limits it.
func (e *Engine) hubHiddenTitles(ctx context.Context, viewer *core.User, row *candRow, library core.LibraryID) (map[core.RatingKey]bool, error) {
	checkLibrary := library > 0 && e.opts.LibraryMembers != nil
	if e.opts.FilterAvailable == nil && e.opts.Allowed == nil && !checkLibrary {
		return nil, nil
	}
	pool := row.candidateTitles(nil)
	var available map[core.RatingKey]bool
	if e.opts.FilterAvailable != nil {
		available = homefilter.Allowed(ctx, pool, e.opts.FilterAvailable)
	}
	var members map[core.RatingKey]bool
	var scoped bool
	if checkLibrary {
		keys := make([]core.RatingKey, 0, len(pool))
		for _, title := range pool {
			keys = append(keys, title.Key)
		}
		var err error
		members, _, scoped, err = e.opts.LibraryMembers(ctx, library, keys)
		if err != nil {
			return nil, err
		}
	}
	allowed := e.policyFor(ctx, viewer, pool)
	hidden := make(map[core.RatingKey]bool)
	for i := range pool {
		t := &pool[i]
		if scoped && !members[t.Key] || (e.opts.FilterAvailable != nil && !available[t.Key]) || (allowed != nil && !allowed(t)) {
			hidden[t.Key] = true
		}
	}
	return hidden, nil
}

// tvDiscoveryHubs loads only the rows configured on this exact TV library tab.
func (e *Engine) tvDiscoveryHubs(ctx context.Context, user *core.User, media core.MediaType, hc core.HubContext, limit int) []core.Hub {
	if e.opts.TVDiscoveryRows == nil || media != core.TypeShow || hc.HomeScoped || hc.SectionID <= 0 {
		return nil
	}
	pl := e.planFor(ctx, userID(user), e.sectionFor(media, hc))
	var rows []core.Row
	for _, rule := range pl.rules {
		if tvLibrarySource(rule.Source) && rule.row != nil {
			if _, reason := rule.hiddenReason(userID(user), hc); reason == "" {
				rows = append(rows, *rule.row)
			}
		}
	}
	if len(rows) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = libraryCardWindow
	}
	return e.opts.TVDiscoveryRows(ctx, user, hc, limit, rows)
}
