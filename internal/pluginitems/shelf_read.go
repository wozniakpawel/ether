package pluginitems

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// A shelf page merges one index range per cell and per seek. Past this many
// ranges the exact predicate is the better plan.
const shelfMaxArms = 64

type shelfAdmissionMemoKey struct{}

// One cell a policy reads.
type shelfReadCell struct {
	id    int64
	level string
}

// shelfIndexRead is what a request knows about one policy's part of the
// index: whether it is complete, and the cells the viewer may see now.
type shelfIndexRead struct {
	ready bool
	// building: the index is not ready, and work that is running or queued
	// makes it ready.
	building  bool
	plan      shelfPlan
	planSince int64
	built     int64
	cells     []shelfReadCell
}

// A seek names one run of a posting index: the items on a list with a value.
type shelfSeek struct {
	list, value string
}

// shelfAdmissionRead says how a page is read from the index.
//
// The index only chooses which rows to look at, and in which order. Every
// row it yields is still checked against the viewer's complete predicate, on
// the item's own row. The worst an index that is behind can do is leave a
// row out.
type shelfAdmissionRead struct {
	served bool
	// building: a home page leaves this shelf out until the index is built.
	building bool
	cells    []shelfReadCell
	seeks    []shelfSeek // nil: read the entries
	index    string      // the entry index that keeps the order
	part     string      // the term that selects that index's part of the entries
	ord      int         // the posting order
	column   string
	order    string

	// Cells at these levels hold movies only, and the viewer sees a movie
	// only inside the release window.
	window       *shelfDigitalRelease
	windowLevels []string

	// A range of release dates the filter asks for, on the index's own copy
	// of the date.
	bound     string
	boundArgs []any

	// Candidates of a policy that admits only what the viewer has touched.
	viewerRefs   string
	viewerArgs   []any
	viewerLevels []string
	viewerAll    bool
}

func (r shelfAdmissionRead) viewerLed(level string) bool {
	return r.viewerRefs != "" && (r.viewerAll || slices.Contains(r.viewerLevels, level) || slices.Contains(r.viewerLevels, ""))
}

func (r shelfAdmissionRead) windowSQL(level string) (string, []any) {
	if r.window == nil || !slices.Contains(r.windowLevels, level) {
		return "", nil
	}
	if !r.window.upcoming {
		return " AND a.released>0 AND a.released<?", []any{r.window.cutoff}
	}
	// Two ranges. The unary plus keeps them a filter on the one ordered walk
	// instead of two walks and a sort.
	return " AND (+a.released>0 AND +a.released<? OR +a.released>?)", []any{r.window.cutoff, r.window.now}
}

// shelfIndex reads a policy's state once per request.
func (s *Service) shelfIndex(ctx context.Context, library core.LibraryID, program shelfProgram) (*shelfIndexRead, error) {
	memo, _ := ctx.Value(shelfAdmissionMemoKey{}).(map[string]*shelfIndexRead)
	key := strconv.FormatInt(int64(library), 10) + "/" + program.hash
	if read, ok := memo[key]; ok {
		return read, nil
	}
	read, err := s.readShelfIndex(ctx, library, program)
	if err != nil {
		return nil, err
	}
	if memo != nil {
		memo[key] = read
	}
	return read, nil
}

func (s *Service) readShelfIndex(ctx context.Context, library core.LibraryID, program shelfProgram) (*shelfIndexRead, error) {
	read := &shelfIndexRead{}
	q := s.catalogueReader(ctx)
	var policy, since sql.NullInt64
	var epoch int64
	var plan string
	var marked bool
	err := q.QueryRowContext(ctx, `SELECT p.policy_id,p.since,l.built,l.epoch,l.plan_since,l.plan,
		EXISTS(SELECT 1 FROM plugin_shelf_admission_dirty m WHERE m.library_id=l.library_id)
		FROM plugin_shelf_library l
		LEFT JOIN plugin_shelf_policy p ON p.library_id=l.library_id AND p.program_hash=?
		WHERE l.library_id=?`, program.hash, library).Scan(&policy, &since, &read.built, &epoch, &read.planSince, &plan, &marked)
	if err == sql.ErrNoRows {
		read.building = s.publishShelves(library)
		return read, nil
	}
	if err != nil {
		return nil, err
	}
	if marked || read.built < epoch {
		// Online work brings the library up to date. Submitting it writes
		// nothing, and a library that is already queued keeps its place.
		s.submitShelfWork(library)
	}
	// A policy newer than the last pass is complete when the pass that is
	// due ends, unless that pass keeps failing.
	read.building = policy.Valid && since.Int64 > read.built && !store.OnlineWorkFailing(s.db, shelfWorkKey(library))
	if marked || !policy.Valid || since.Int64 > read.built {
		return read, nil
	}
	if read.plan, err = decodeShelfPlan(plan); err != nil {
		return nil, fmt.Errorf("shelf plan of library %d: %w", library, err)
	}
	if read.plan.Format != shelfRowFormat {
		return read, nil
	}
	bands := program.labels.bands()
	rows, err := q.QueryContext(ctx, "SELECT cell_id,level,band FROM plugin_shelf_cell WHERE library_id=? AND policy_id=? ORDER BY cell_id",
		library, policy.Int64)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var cell shelfReadCell
		var band int
		if err := rows.Scan(&cell.id, &cell.level, &band); err != nil {
			rows.Close()
			return nil, err
		}
		if slices.Contains(bands, band) {
			read.cells = append(read.cells, cell)
		}
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}
	read.ready = true
	return read, nil
}

// publishShelves starts publishing a library nothing has published shelf
// policies for, once per process, and reports whether that is still under
// way. Home work settles when it ends: what it published is then read as an
// index being built, and a library it could not publish by the exact
// predicate.
func (s *Service) publishShelves(library core.LibraryID) bool {
	if s.shelfPublish == nil {
		return false
	}
	s.shelfPublishMu.Lock()
	defer s.shelfPublishMu.Unlock()
	if finished, started := s.shelfPublished[library]; started {
		return !finished
	}
	if s.shelfPublished == nil {
		s.shelfPublished = make(map[core.LibraryID]bool)
	}
	s.shelfPublished[library] = false
	if !s.shelfPublish(library, func() {
		s.shelfPublishMu.Lock()
		s.shelfPublished[library] = true
		s.shelfPublishMu.Unlock()
		core.HomeWorkSettled()
	}) {
		s.shelfPublished[library] = true
		return false
	}
	return true
}

// shelfEntryIndex names the entry index that keeps an order, and the term
// that selects the part of the entries the index holds.
func shelfEntryIndex(column string, desc, collection bool) (index, part string, ok bool) {
	name := map[string]string{"added_at": "added", "rating": "rating"}[column]
	switch {
	case column == "released" && desc:
		return "plugin_shelf_entry_released", "", true
	case name == "":
		return "", "", false
	case collection:
		// A collection breaks ties in the direction of its order, so one
		// index read forwards or backwards serves both.
		return "plugin_shelf_entry_scope_" + name, "a.collection_id>0", true
	case desc:
		return "plugin_shelf_entry_" + name, "a.collection_id=0", true
	}
	return "", "", false
}

// shelfMovieOnly reports whether an item at level can only be a movie.
func shelfMovieOnly(types map[core.MediaType][]string, level string) bool {
	movie := false
	for typ, levels := range types {
		if !slices.Contains(levels, level) && !slices.Contains(levels, "") {
			continue
		}
		if typ != core.TypeMovie {
			return false
		}
		movie = true
	}
	return movie
}

// shelfAdmissionForBrowse decides whether a page can be read from the index.
// It is not served when the policy's part of the index is incomplete, when
// the request is not an ordered first-or-next page of whole levels, or when
// no index range bounds its filter. Browse then uses the exact predicate, as
// it does for a viewer nobody has published.
func (s *Service) shelfAdmissionForBrowse(ctx context.Context, q BrowseQuery, rank TitleRankPolicy, level, col string, desc bool) (shelfAdmissionRead, error) {
	var none shelfAdmissionRead
	if q.ParentRef != "" || q.MemberRefs != nil || q.shelfRefs != nil || q.Hidden || q.Offset > 0 || q.seek {
		return none, nil
	}
	var wanted []string
	every := false
	switch {
	case level != "":
		wanted = []string{level}
	case len(q.Levels) > 0:
		for _, name := range q.Levels {
			if name = strings.TrimSpace(name); !slices.Contains(wanted, name) {
				wanted = append(wanted, name)
			}
		}
	case q.AnyLevel || q.PersonID > 0:
		every = true
	default:
		return none, nil // root items are not a level
	}
	d := store.DialectOf(s.db)
	index, err := s.shelfIndex(ctx, q.LibraryID, shelfStaticProgram(d, rank))
	if err != nil {
		return none, err
	}
	if !index.ready {
		// The exact predicate reads every item that passes the page's
		// filter, so its cost follows the library. A home page leaves the
		// shelf out while the index is built and is rebuilt when it is.
		none.building = index.building && core.HomeWorkObserved(ctx)
		return none, nil
	}
	// A collection view has an entry for each of its members, whatever the
	// member's level. A library has entries at the levels of its plan.
	collection := q.CollectionID > 0
	if every && index.plan.Levels != nil && !collection {
		return none, nil // the plan leaves levels out
	}
	scope, ok := shelfScope(rank.Decl, d, q)
	if !ok {
		return none, nil
	}
	read := shelfAdmissionRead{column: col, order: browseOrderBy(col, desc)}
	for _, cell := range index.cells {
		if every || slices.Contains(wanted, cell.level) {
			read.cells = append(read.cells, cell)
		}
	}
	// A filter that few items pass must lead the read. An exclusion passes
	// most items, and one range of release dates is a range of the release
	// order: it bounds the walk on the index's copy of the date.
	selective := scope.tab
	for _, clause := range scope.clauses {
		if clause.negate {
			continue
		}
		if clause.kind != clauseEnvelope || clause.key != "released" || col != "released" || len(clause.vals) != 1 {
			selective = true
			continue
		}
		var bound strings.Builder
		appendBrowseClauseSQL(&bound, &read.boundArgs, clause, nil, d == store.Postgres)
		read.bound += strings.ReplaceAll(bound.String(), "i.released", "a.released")
	}
	entryIndex, part, ordered := shelfEntryIndex(col, desc, collection)
	switch {
	case ordered && !selective:
		if index.planSince > index.built || !collection && !every && !index.plan.covers(wanted) {
			return none, nil
		}
		read.index, read.part = entryIndex, part
	default:
		// A list is named by the order a library keeps it in. A collection
		// member's rows are in the index that keeps the collection's ties.
		ord, _ := shelfOrder(col, desc)
		read.ord = ord
		if collection {
			read.ord = shelfCollectionOrd(ord)
		}
		read.seeks, ok = index.plan.seeks(scope, col, ord, func(list shelfList) bool {
			if list.Since > index.built {
				return false
			}
			if !every {
				return list.covers(wanted)
			}
			return !slices.ContainsFunc(read.cells, func(cell shelfReadCell) bool { return !slices.Contains(list.Levels, cell.level) })
		})
		if !ok {
			return none, nil
		}
	}
	if len(read.cells) == 0 {
		// The policy admits nothing at these levels.
		read.served = true
		return read, nil
	}
	for _, policy := range []*libraryfilter.Filter{q.TabPolicy, q.Policy, q.ScopePolicy} {
		if read.viewerRefs, read.viewerArgs = policy.PluginShelfViewerRefs(rank.ViewerID); read.viewerRefs != "" {
			read.viewerAll = true
			break
		}
	}
	if read.viewerRefs == "" && !collection && !rank.Viewer.AllowOwnerIncludes {
		read.viewerRefs, read.viewerArgs = rank.Viewer.Rules.PluginShelfViewerRefs(rank.ViewerID)
		read.viewerLevels = append(slices.Clone(rank.LevelTypes[core.TypeMovie]), rank.LevelTypes[core.TypeShow]...)
	}
	arms, led := 0, false
	for _, cell := range read.cells {
		if read.viewerLed(cell.level) {
			led = true
		} else {
			arms++
		}
	}
	if led {
		arms++
	}
	if arms*max(len(read.seeks), 1) > shelfMaxArms {
		return none, nil
	}
	if rank.Viewer.DigitalOnly && !collection {
		read.window = &shelfDigitalRelease{rank.Viewer.ReleaseCutoff, rank.Viewer.Now, rank.Viewer.AllowUpcoming}
		for _, cell := range read.cells {
			if !slices.Contains(read.windowLevels, cell.level) && shelfMovieOnly(rank.LevelTypes, cell.level) {
				read.windowLevels = append(read.windowLevels, cell.level)
			}
		}
	}
	read.served = true
	return read, nil
}

// seeks finds the runs of one posting list that hold every item a scope can
// match, in the order asked for.
//
// A declared shelf has a list of its own: its filter and order, exactly. An
// automatic facet shelf reads the facet's list, newest first, one run per
// value or bucket. Anything else has no list.
func (p shelfPlan) seeks(scope shelfScopeKey, column string, ord int, usable func(shelfList) bool) ([]shelfSeek, bool) {
	for _, list := range p.Lists {
		if list.Source == "" && list.Scope == scope.key && list.Column == column && list.Ord == ord && usable(list) {
			return []shelfSeek{{list: list.Key}}, true
		}
	}
	if ord != 0 || scope.tab {
		return nil, false
	}
	var clause *browseFacetClause
	for i := range scope.clauses {
		if scope.clauses[i].negate {
			continue // most items pass an exclusion: the read checks it per row
		}
		if clause != nil {
			return nil, false
		}
		clause = &scope.clauses[i]
	}
	if clause == nil {
		return nil, false
	}
	for _, list := range p.Lists {
		if list.Source == "" || list.Ord != 0 || !list.serves(*clause) || !usable(list) {
			continue
		}
		values, ok := list.seekValues(*clause)
		if !ok || len(values) == 0 {
			return nil, false
		}
		seeks := make([]shelfSeek, len(values))
		for i, value := range values {
			seeks[i] = shelfSeek{list.Key, value}
		}
		return seeks, true
	}
	return nil, false
}

// serves reports whether the list posts the values a facet filter reads.
func (l shelfList) serves(c browseFacetClause) bool {
	switch c.kind {
	case clauseText:
		return l.Source == "text" && l.Field == c.key
	case clauseInt:
		if l.Source != "int" || l.Field != c.key {
			return false
		}
		switch c.ftype {
		case "date":
			return l.Bucket == "year"
		case "duration":
			return l.Bucket == "duration"
		}
		return l.Bucket == "exact" || l.Bucket == "step"
	case clauseFloat:
		return l.Source == "real" && l.Field == c.key
	case clauseDateDecade:
		return l.Source == "int" && l.Field == c.key && l.Bucket == "decade"
	case clauseEnvelope:
		switch c.key {
		case "year":
			return l.Source == "year" && l.Bucket != "decade"
		case "decade":
			return l.Source == "year" && l.Bucket == "decade"
		case "rating":
			return l.Source == "rating"
		}
	}
	return false
}

// seekValues names the values of the list that together hold every item a
// facet filter can match. They may hold more: the read checks the filter
// itself on every row. ok is false when the filter is not a short run of the
// list's values, such as an open-ended range.
//
// Values are read the way the exact filter reads them, in the same order of
// precedence, so the two can never disagree about what a value means.
func (l shelfList) seekValues(c browseFacetClause) (values []string, ok bool) {
	if l.Source == "text" {
		return c.vals, len(c.vals) <= shelfListSeeks
	}
	seen := make(map[int64]bool)
	add := func(key int64, valid bool) bool {
		if valid && !seen[key] {
			seen[key] = true
			values = append(values, strconv.FormatInt(key, 10))
		}
		return valid && len(values) <= shelfListSeeks
	}
	span := func(lo, hi int64, valid bool) bool {
		if !valid {
			return false
		}
		if hi < lo {
			return true // nothing lies in an empty range
		}
		if uint64(hi)-uint64(lo) >= shelfListSeeks {
			return false
		}
		for key := lo; key <= hi; key++ {
			if !add(key, true) {
				return false
			}
		}
		return true
	}
	for _, v := range c.vals {
		good := true
		switch {
		case l.Bucket == "duration":
			lo, _, parsed := libraryfilter.ParseDurationBucket(v)
			good = parsed && add(l.intBucket(lo))
		case l.Bucket == "year":
			lo, _, parsed := libraryfilter.ParseDateYearBucket(v)
			good = parsed && add(int64(time.Unix(lo, 0).UTC().Year()), true)
		case l.Bucket == "decade":
			// The exact filter skips a value that is not a decade.
			if lo, _, parsed := libraryfilter.ParseDecadeBucket(v); parsed {
				good = add(int64(lo), true)
			}
		case l.Source == "int" || l.Source == "year":
			if r, isRange := libraryfilter.ParseIntRange(v); isRange {
				lo, hi := r.Lo, r.Hi
				if !r.HasLo || !r.HasHi || !r.LoInc && lo == math.MaxInt64 || !r.HiInc && hi == math.MinInt64 {
					return nil, false
				}
				if !r.LoInc {
					lo++
				}
				if !r.HiInc {
					hi--
				}
				if lo > hi {
					continue
				}
				first, firstOK := l.intBucket(lo)
				last, lastOK := l.intBucket(hi)
				good = span(first, last, firstOK && lastOK)
			} else if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				good = add(l.intBucket(n))
			} else {
				// A field filter skips anything else. The year filter goes on
				// to read it as a fraction.
				good = l.Source == "int"
			}
		default: // real, rating
			if r, isRange := libraryfilter.ParseFloatRange(v); isRange {
				if !r.HasLo || !r.HasHi || l.Bucket != "step" {
					return nil, false
				}
				first, firstOK := l.realBucket(r.Lo)
				last, lastOK := l.realBucket(r.Hi)
				if lastOK && !r.HiInc && float64(last)*float64(max(l.Step, 1)) == r.Hi {
					last-- // the bucket that begins at an open end holds nothing below it
				}
				good = span(first, last, firstOK && lastOK)
			} else if n, err := strconv.ParseFloat(v, 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
				good = add(l.realBucket(n))
			}
		}
		if !good {
			return nil, false
		}
	}
	return values, true
}

func shelfColumnName(name string) bool {
	if name == "" {
		return false
	}
	for _, c := range name {
		if c != '_' && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// shelfPage builds the page statement of a read the index serves.
//
// Each arm walks one index range in the order of the page and stops at the
// limit: a cell of the entry index, or one value of a posting list inside a
// cell. The ranges are disjoint except where an item has several of the
// values asked for, so merging the arms' first rows gives the page. The
// item's own row is looked up by key for the rows the walk yields, never the
// other way round.
//
// where begins with the plan's predicate. What follows it is the position of
// the page: a cursor or a range of release dates, on the order's own columns.
// That part moves onto the index, so the walk starts at the page instead of
// skipping to it.
func (p browseQueryPlan) shelfPage(pg bool, cols, where string, args []any, order string, limit int) (string, []any, bool) {
	read := p.shelfAdmission
	if order != read.order || len(read.cells) == 0 || !strings.HasPrefix(where, p.baseWhere) || len(args) < len(p.baseArgs) {
		return "", nil, false
	}
	collection := p.collectionID > 0
	alias := "i"
	if collection {
		alias = "r"
	}
	fields := strings.Split(cols, ",")
	names := make([]string, len(fields))
	for n, field := range fields {
		field = strings.TrimSpace(field)
		table, name, ok := strings.Cut(field, ".")
		if !ok || !shelfColumnName(name) || table != "i" && !(collection && table == "r") {
			return "", nil, false
		}
		fields[n], names[n] = field, name
	}
	if !slices.Contains(names, "item_ref") || !slices.Contains(names, read.column) {
		return "", nil, false
	}

	desc := strings.Contains(order, " DESC,")
	dir, tie := "ASC", "ASC"
	if desc {
		dir = "DESC"
		if read.column == "track_order" || collection && read.column != "released" {
			tie = "DESC"
		}
	}
	key := read.column
	if read.seeks != nil {
		key = shelfOrderKey(read.column)
	}
	armOrder := "a." + key + " " + dir + ", a.item_ref " + tie

	base, tail := p.baseWhere, where[len(p.baseWhere):]
	baseArgs, tailArgs := args[:len(p.baseArgs):len(p.baseArgs)], args[len(p.baseArgs):]
	if p.driver != nil && p.driver.existsSQL != "" {
		base += p.driver.existsSQL
		baseArgs = append(baseArgs, p.driver.existsArgs...)
	}
	tail = strings.NewReplacer(alias+"."+read.column, "a."+key, alias+".item_ref", "a.item_ref").Replace(tail)

	seeks := read.seeks
	if seeks == nil {
		seeks = []shelfSeek{{}}
	}
	var walked, led []shelfReadCell
	for _, cell := range read.cells {
		if read.viewerLed(cell.level) {
			led = append(led, cell)
		} else {
			walked = append(walked, cell)
		}
	}
	count := len(walked)
	if len(led) > 0 {
		count++
	}
	count *= len(seeks)

	projected := cols
	if collection {
		parts := make([]string, len(fields))
		for n, field := range fields {
			if strings.HasPrefix(field, "i.") {
				field = collectionProjectedCols(field)
			}
			parts[n] = field + " AS " + names[n]
		}
		projected = strings.Join(parts, ",")
		if count > 1 {
			// The arms are merged on the keys they were walked in.
			projected += ",a." + key + " AS shelf_order,a.item_ref AS shelf_token"
		}
	}

	library := int64(p.libraryID)
	var lookup string
	var lookupArgs []any
	switch {
	case collection && pg:
		lookup = " CROSS JOIN LATERAL (SELECT * FROM plugin_collection_items WHERE collection_id=? AND item_ref=a.item_ref AND library_id=? AND live=1 LIMIT 1) r" +
			" CROSS JOIN LATERAL (SELECT * FROM plugin_items WHERE item_ref=r.source_ref LIMIT 1) i"
		lookupArgs = []any{p.collectionID, library}
	case collection:
		lookup = " CROSS JOIN plugin_collection_items r INDEXED BY sqlite_autoindex_plugin_collection_items_1" +
			" ON r.collection_id=? AND r.item_ref=a.item_ref AND r.library_id=? AND r.live=1" +
			" CROSS JOIN plugin_items i INDEXED BY sqlite_autoindex_plugin_items_1 ON i.item_ref=r.source_ref"
		lookupArgs = []any{p.collectionID, library}
	case pg:
		lookup = " CROSS JOIN LATERAL (SELECT * FROM plugin_items WHERE item_ref=a.item_ref LIMIT 1) i"
	default:
		lookup = " CROSS JOIN plugin_items i INDEXED BY sqlite_autoindex_plugin_items_1 ON i.item_ref=a.item_ref"
	}

	table, index := "plugin_shelf_entry", read.index
	if read.seeks != nil {
		table, index = "plugin_shelf_posting", shelfPostingIndex(read.ord)
	}
	var arms []string
	var params []any
	for _, seek := range seeks {
		var run string
		var runArgs []any
		switch {
		case read.seeks == nil:
			if read.part != "" {
				run = " AND " + read.part
			}
		case pg:
			run = " AND a.list=? AND md5(a.value)=md5(CAST(? AS TEXT)) AND a.value=? AND a.ord=" + strconv.Itoa(read.ord)
			runArgs = []any{seek.list, seek.value, seek.value}
		default:
			run = " AND a.list=? AND a.value=? AND a.ord=" + strconv.Itoa(read.ord)
			runArgs = []any{seek.list, seek.value}
		}
		for _, cell := range walked {
			source := table + " a"
			if !pg {
				source += " INDEXED BY " + index
			}
			window, windowArgs := read.windowSQL(cell.level)
			arms = append(arms, "SELECT "+projected+" FROM "+source+lookup+
				" WHERE a.library_id=? AND a.cell=?"+run+window+read.bound+tail+" AND ("+base+") ORDER BY "+armOrder+" LIMIT ?")
			params = append(params, lookupArgs...)
			params = append(params, library, cell.id)
			params = append(params, runArgs...)
			params = append(params, windowArgs...)
			params = append(params, read.boundArgs...)
			params = append(params, tailArgs...)
			params = append(params, baseArgs...)
			params = append(params, limit)
		}
		if len(led) == 0 {
			continue
		}
		// What the viewer has touched is small whatever the library holds, so
		// these cells are read from the viewer's side: one key lookup per
		// candidate, then the same checks. On PostgreSQL the lookup is a
		// lateral subquery the planner cannot flatten into a join of the
		// whole index; it names the index table "a" as every other arm does.
		source := "(SELECT DISTINCT item_ref FROM (" + read.viewerRefs + ") refs) v"
		sourceArgs := append(slices.Clone(read.viewerArgs), library)
		switch {
		case read.seeks != nil && pg:
			source += " CROSS JOIN LATERAL (SELECT a.* FROM plugin_shelf_posting a WHERE a.library_id=? AND a.source_ref=v.item_ref OFFSET 0) a"
		case read.seeks != nil:
			source += " CROSS JOIN plugin_shelf_posting a INDEXED BY plugin_shelf_posting_source ON a.library_id=? AND a.source_ref=v.item_ref"
		case collection && pg:
			source += " CROSS JOIN LATERAL (SELECT a.* FROM plugin_shelf_entry a WHERE a.library_id=? AND a.source_ref=v.item_ref AND a.collection_id=? OFFSET 0) a"
			sourceArgs = append(sourceArgs, p.collectionID)
		case collection:
			source += " CROSS JOIN plugin_shelf_entry a INDEXED BY sqlite_autoindex_plugin_shelf_entry_1" +
				" ON a.library_id=? AND a.source_ref=v.item_ref AND a.collection_id=?"
			sourceArgs = append(sourceArgs, p.collectionID)
		case pg:
			source += " CROSS JOIN LATERAL (SELECT a.* FROM plugin_shelf_entry a WHERE a.library_id=? AND a.source_ref=v.item_ref AND a.collection_id=0 AND a.item_ref=v.item_ref OFFSET 0) a"
		default:
			source += " CROSS JOIN plugin_shelf_entry a INDEXED BY sqlite_autoindex_plugin_shelf_entry_1" +
				" ON a.library_id=? AND a.source_ref=v.item_ref AND a.collection_id=0 AND a.item_ref=v.item_ref"
		}
		arms = append(arms, "SELECT "+projected+" FROM "+source+lookup+
			" WHERE a.cell IN ("+store.Placeholders(len(led))+")"+run+read.bound+tail+" AND ("+base+") ORDER BY "+armOrder+" LIMIT ?")
		params = append(params, sourceArgs...)
		params = append(params, lookupArgs...)
		for _, cell := range led {
			params = append(params, cell.id)
		}
		params = append(params, runArgs...)
		params = append(params, read.boundArgs...)
		params = append(params, tailArgs...)
		params = append(params, baseArgs...)
		params = append(params, limit)
	}
	if len(arms) == 1 {
		return arms[0], params, true
	}
	for n := range arms {
		arms[n] = "SELECT * FROM (" + arms[n] + ") band"
	}
	if len(arms) > 40 {
		var grouped []string
		for group := range slices.Chunk(arms, 40) {
			grouped = append(grouped, "SELECT * FROM ("+strings.Join(group, " UNION ALL ")+") seeks")
		}
		arms = grouped
	}
	merged := strings.Join(arms, " UNION ALL ")
	// An item with two of the values asked for is on two runs.
	distinct := ""
	if len(seeks) > 1 {
		distinct = "DISTINCT "
	}
	if collection {
		outer := make([]string, len(names))
		for n, name := range names {
			outer[n] = "i." + name
		}
		if distinct != "" {
			merged = "SELECT DISTINCT * FROM (" + merged + ") runs"
		}
		return "SELECT " + strings.Join(outer, ",") + " FROM (" + merged + ") i ORDER BY i.shelf_order " + dir +
			", i.shelf_token " + tie + " LIMIT ?", append(params, limit), true
	}
	return "SELECT " + distinct + "* FROM (" + merged + ") i ORDER BY " + order + " LIMIT ?", append(params, limit), true
}
