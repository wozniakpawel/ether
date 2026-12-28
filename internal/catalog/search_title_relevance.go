package catalog

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/namematch"
)

// A search a viewer types in a client app (core.ViewerSearch) answers with
// titles whose own name holds the typed words. The candidate search reaches
// much further, and should, for the console and for matching: people in the
// credits ("troy" finds every episode Troy Miller directed), every
// alternative title in every language and its first letters ("up" finds
// Upadek królestwa, Polish for The Last Kingdom; "her" finds Heroj ulice,
// Serbian for Drive), words its index glues ("dune" finds Anatomie d'une
// chute, Le Journal d'une femme de chambre, La Proie d'une ombre) and
// spelling corrections. Clients such as Infuse sort what they get by name,
// so a page of those reads as a list of unrelated films, and Infuse then
// opens each one.
//
// Each film, show and episode is judged by how its names hold the query
// (titleTier). When any of them holds every typed word as a word of its
// name, those that do not are left out: the ones reached only through
// people, other fields or a foreign title's first letters. Spelling
// corrections the index kept stay, and so do the credits of the person the
// query names in full, by surname or by first name, below the titles
// (viewerSearchCredits). How well known a title is never leaves
// it out: "matrix" lists every film called Matrix or The Matrix, however
// few votes it has; within each tier the best-known titles come first. A
// query no name holds keeps every result: the credits or corrections are
// then the answer.
type relevanceTier int8

const (
	// tierOther is a title found through anything but its names' words.
	tierOther relevanceTier = iota
	// tierCorrection: the title's name is the typed words give or take a
	// spelling correction (Se7en for "seven"). The cut keeps the
	// corrections the index returns.
	tierCorrection
	// tierPerson: the title's names do not hold the typed words, but it
	// credits the person they name (Speed for "keanu").
	tierPerson
	// tierAlias: an alternative title, in any language, holds the typed
	// words, the last one perhaps unfinished (Skazani na Shawshank for
	// "skazani"). It answers better than a correction, and only while no
	// title's own name holds the words.
	tierAlias
	// tierPrefix: the last typed word begins a word of the title
	// ("heat" in Heathers), every other typed word is one of its words.
	tierPrefix
	// tierWords: every typed word is a word of the title (Jodorowsky's Dune).
	tierWords
	// tierLeading: the title begins with the typed words (Dune: Part Two).
	tierLeading
	// tierExact: the title is the typed words, give or take a leading
	// article or a plural (Aliens for "alien").
	tierExact
)

// searchCutTitles is how many of the best-ranked titles of a viewer's stored
// search the cut judges and orders. Every page uses the same ones, whatever
// its offset and size: a window that grew with the page would order the
// titles anew for each, and pages would skip and repeat titles. The titles
// ranked after them follow as the index ranks them. Every page pays for
// ranking and reading these, so they are few.
const searchCutTitles = 120

// searchCutWindow is how many titles past the requested limit a viewer's
// search of the title index in memory reads, so the titles it leaves out do
// not shorten the answer, and searchCutMaxPage the largest limit it does
// that for.
const (
	searchCutWindow  = 48
	searchCutMaxPage = 500
)

// relevanceQuery is a query's words for titleTier, without a leading
// article, and without a trailing year when it has more words.
type relevanceQuery struct {
	words    []string
	year     int
	yearless []string
}

func newRelevanceQuery(query string) relevanceQuery {
	q := relevanceQuery{words: dropLeadingArticle(relevanceWords(query))}
	if n := len(q.words); n > 1 {
		if y := searchYear(q.words[n-1]); y > 0 {
			q.year, q.yearless = y, q.words[:n-1]
		}
	}
	return q
}

// relevanceWords are a name's words as searchWords folds them, except that
// an elided article or preposition is a word of its own: d'une is "d une",
// not "dune", and l'armadio is "l armadio". Possessives and contractions
// stay joined (Jodorowsky's is "jodorowskys", It's is "its").
func relevanceWords(s string) []string {
	var out []string
	for _, field := range strings.FieldsFunc(s, isWordBreak) {
		for _, part := range splitElisions(field) {
			if k := foldKey(part); k != "" {
				out = append(out, k)
			}
		}
	}
	return out
}

// splitElisions cuts field after an apostrophe that ends a one-letter word
// or "qu" and precedes a letter: the French and Italian elisions.
func splitElisions(field string) []string {
	var parts []string
	start := 0
	for i, r := range field {
		if r != '\'' && r != '’' && r != '‘' {
			continue
		}
		head := foldKey(field[start:i])
		next, _ := utf8.DecodeRuneInString(field[i+utf8.RuneLen(r):])
		if (utf8.RuneCountInString(head) == 1 && !unicode.IsDigit([]rune(head)[0]) || head == "qu") && unicode.IsLetter(next) {
			parts = append(parts, field[start:i])
			start = i + utf8.RuneLen(r)
		}
	}
	return append(parts, field[start:])
}

func dropLeadingArticle(words []string) []string {
	if len(words) > 1 && isSearchArticle(words[0]) {
		return words[1:]
	}
	return words
}

// titleTier is how well t's names hold q. Its display and English titles
// count in full. An alternative title counts when it is the query, or, for a
// query of two words or more, when it begins with it: one common word of
// another language is not the title a viewer typed, and is only tierAlias. An
// original title in another language counts as far as it has been typed
// (originalTier). A collection name, and the name of an episode's show, count
// as at most tierWords. The translated name, the title's name in the language
// the viewer reads, counts as the display title does: it is the one they see.
func titleTier(q relevanceQuery, t *core.Title, translated string) relevanceTier {
	tier := namesTier(q.words, t, translated)
	if q.year != 0 && t.Year == q.year {
		tier = max(tier, namesTier(q.yearless, t, translated))
	}
	return tier
}

func namesTier(q []string, t *core.Title, translated string) relevanceTier {
	if len(q) == 0 {
		return tierOther
	}
	best := tierOther
	display := func(name string) {
		if name != "" && best < tierExact {
			best = max(best, nameTier(q, relevanceWords(name), true))
		}
	}
	other := func(name string) {
		if name == "" || best == tierExact {
			return
		}
		switch tier := nameTier(q, relevanceWords(name), true); {
		case tier == tierExact:
			best = tierExact
		case tier == tierLeading && len(q) > 1:
			best = max(best, tierLeading)
		case tier >= tierPrefix:
			best = max(best, tierAlias)
		}
	}
	display(t.Title)
	display(t.EnglishTitle)
	display(translated)
	if t.Type == core.TypeEpisode {
		// The search matches episodes through their show's name too
		// (Plezy's "loudermilk" lists the series, then its episodes).
		best = max(best, min(tierWords, nameTier(q, relevanceWords(t.ShowTitle), true)))
	}
	if original := relevanceWords(t.OriginalTitle); !slices.Equal(original, relevanceWords(t.Title)) {
		best = max(best, originalTier(q, original))
	}
	if (t.Type == core.TypeMovie || t.Type == core.TypeShow) && best < tierWords {
		collection := strings.TrimSuffix(strings.TrimSpace(t.CollectionName), " Collection")
		if collection != "" {
			best = max(best, min(tierWords, nameTier(q, relevanceWords(collection), false)))
		}
	}
	for _, alt := range t.AlternativeTitles {
		other(alt)
	}
	return best
}

// originalTier compares the typed words q with the words of an original title
// in another language, which counts when it begins with them: as tierLeading,
// or as tierPrefix while its last typed word is unfinished ("cidade de d")
// and for a single short word ("her" is Turkish for "every", so Her Şey Çok
// Güzel Olacak gives way to the films named Her).
func originalTier(q, name []string) relevanceTier {
	switch tier := nameTier(q, name, false); {
	case tier == tierExact, tier == tierLeading && (len(q) > 1 || utf8.RuneCountInString(q[0]) >= 4):
		return tier
	}
	name, last := dropLeadingArticle(name), len(q)-1
	if len(name) >= len(q) && slices.Equal(name[:last], q[:last]) && strings.HasPrefix(name[last], q[last]) {
		return tierPrefix
	}
	return tierOther
}

// nameTier compares the typed words q with one name's words. display names
// (the title as shown) also answer by a prefix of the last typed word, or
// by a spelling correction of the typed words.
func nameTier(q, name []string, display bool) relevanceTier {
	name = dropLeadingArticle(name)
	if len(name) == 0 {
		return tierOther
	}
	last := len(q) - 1
	if len(name) == len(q) && slices.Equal(name[:last], q[:last]) && plural(name[last], q[last]) {
		return tierExact
	}
	if len(name) >= len(q) && slices.Equal(name[:last], q[:last]) && name[last] == q[last] {
		return tierLeading
	}
	if containsAll(name, q) {
		return tierWords
	}
	if !display {
		return tierOther
	}
	if containsAll(name, q[:last]) && slices.ContainsFunc(name, func(w string) bool { return strings.HasPrefix(w, q[last]) }) {
		return tierPrefix
	}
	if len(name) == len(q) && corrected(name, q) {
		return tierCorrection
	}
	return tierOther
}

func containsAll(name, words []string) bool {
	for _, w := range words {
		if !slices.Contains(name, w) {
			return false
		}
	}
	return true
}

// corrected reports that each typed word is its name word as typed or
// within the index's spelling distance of it.
func corrected(name, q []string) bool {
	var scratch []int
	for i, w := range q {
		if name[i] == w {
			continue
		}
		d := spellDistance(w)
		if d == 0 || editDistance([]rune(name[i]), []rune(w), d, &scratch) > d {
			return false
		}
	}
	return true
}

// plural reports that word is typed, or typed with an s or es added.
func plural(word, typed string) bool {
	if word == typed {
		return true
	}
	rest, ok := strings.CutPrefix(word, typed)
	return ok && (rest == "s" || rest == "es") && !isDigits(typed)
}

func isDigits(s string) bool {
	_, err := strconv.Atoi(s)
	return err == nil
}

// relevanceJudged reports whether the cut judges t: catalogue and local
// movies, shows and episodes. Seasons, plugin items and other media keep
// their place.
func relevanceJudged(t *core.Title) bool {
	return (t.Type == core.TypeMovie || t.Type == core.TypeShow || t.Type == core.TypeEpisode) && !t.Key.IsPluginKey()
}

// viewerSearchCut marks the positions of items, best first, that a viewer's
// search leaves out (see titleTier), and each item's tier. drop is nil when
// it leaves out none, and both are nil when no name answers the query.
func (c *Catalog) viewerSearchCut(ctx context.Context, query string, items []core.Title) (drop []bool, tiers []relevanceTier) {
	q := newRelevanceQuery(query)
	if len(q.words) == 0 || len(items) == 0 {
		return nil, nil
	}
	c.loadSearchAlternatives(ctx, items)
	translated := c.searchTranslatedNames(ctx, items)
	tiers = make([]relevanceTier, len(items))
	// best is the best answer among the films and shows, or among the
	// episodes when no film or show answers ("ozymandias", or a client's
	// episode row); titles is the best among films and shows alone. A
	// little-known title from outside the library ("Butt") decides only
	// when no library title answers: it must not leave out a known one.
	titles, outside, episodes := tierOther, tierOther, tierOther
	for i := range items {
		t := &items[i]
		if !relevanceJudged(t) {
			tiers[i] = tierExact
			continue
		}
		tiers[i] = titleTier(q, t, translated[t.Key])
		switch {
		case t.Type == core.TypeEpisode:
			episodes = max(episodes, tiers[i])
		case outsideUnknown(t):
			outside = max(outside, tiers[i])
		default:
			titles = max(titles, tiers[i])
		}
	}
	best := titles
	if best == tierOther {
		best = outside
	}
	if best == tierOther {
		best = episodes
	}
	if best == tierOther {
		return nil, nil
	}
	floor := min(best, tierWords)
	for i := range items {
		if relevanceJudged(&items[i]) && tiers[i] < floor && tiers[i] != tierCorrection {
			if drop == nil {
				drop = make([]bool, len(items))
			}
			drop[i] = true
		}
	}
	if drop != nil {
		for i, credited := range c.viewerSearchCredits(ctx, query, items, drop, floor) {
			if credited {
				drop[i], tiers[i] = false, max(tiers[i], tierPerson)
			}
		}
	}
	return drop, tiers
}

// outsideUnknown reports a title the library does not hold and few people
// know. The long tail has hundreds of films for each common word.
func outsideUnknown(t *core.Title) bool {
	return t.SearchOutside && t.VoteCount < searchFranchiseMinVotes
}

// relevanceLevel is a title's place in the order of a viewer's search: its
// tier, except that an outsideUnknown title named with or beginning with the
// typed words follows the library's well-known titles that hold them
// ("button": The Curious Case of Benjamin Button before the long tail's films
// called Button), and precedes the little-known ones.
func relevanceLevel(t *core.Title, tier relevanceTier) int {
	level := 2 * int(tier)
	switch {
	case tier > tierWords && outsideUnknown(t):
		return 2 * int(tierWords)
	case tier == tierWords && t.VoteCount >= searchFranchiseMinVotes:
		return level + 1
	case tier == tierWords:
		return level - 1
	}
	return level
}

// viewerSearchCredits marks the items the cut would leave out that credit the
// person the query names: "james dean" is East of Eden as well as the film
// called James Dean, and "spielberg" is Jaws as well as the documentary. A
// surname still being typed counts while no title holds every typed word, as
// a title's own unfinished word does. A first name counts once it is typed in
// full: "keanu" is the film Keanu, then Keanu Reeves' films, and "her" is not
// what Herbert Ross directed.
func (c *Catalog) viewerSearchCredits(ctx context.Context, query string, items []core.Title, drop []bool, floor relevanceTier) []bool {
	if c == nil || c.db == nil {
		return nil
	}
	sq := parseSearchQuery(query)
	matches, err := c.peopleSearchMatches(ctx, sq, false)
	if err == nil && len(matches) == 0 && sq.yearless != nil {
		sq = *sq.yearless
		matches, err = c.peopleSearchMatches(ctx, sq, false)
	}
	if err != nil {
		return nil
	}
	typed := namematch.Parse(sq.personText).Split
	var people []any
	for i, m := range matches {
		// The people whose credits the search ranks (searchCreditRanks).
		if i == maxPeopleForTitles || i != 0 && !m.exactOrNear() {
			break
		}
		name := namematch.Parse(m.Name).Split
		if m.exactOrNear() || surnameTier(typed, name) >= floor || firstNamed(typed, name) {
			people = append(people, m.TMDB)
		}
	}
	at := map[core.RatingKey]int{}
	args := slices.Clone(people)
	for i := range items {
		if drop[i] {
			at[items[i].Key] = i
			args = append(args, int64(items[i].Key))
		}
	}
	if len(people) == 0 || len(at) == 0 {
		return nil
	}
	rows, err := c.metadataReader(ctx).QueryContext(ctx, `SELECT DISTINCT key FROM catalog_credits WHERE person_tmdb IN (`+placeholders(len(people))+`) AND key IN (`+placeholders(len(at))+`)`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	credited := make([]bool, len(items))
	for rows.Next() {
		var key int64
		if rows.Scan(&key) != nil {
			return credited
		}
		credited[at[core.RatingKey(key)]] = true
	}
	return credited
}

// firstNamed reports that a person's name begins with the typed words, each
// typed in full.
func firstNamed(typed, name []string) bool {
	return len(typed) > 0 && len(name) >= len(typed) && slices.Equal(name[:len(typed)], typed)
}

// surnameTier is tierWords when a person's name ends with the typed words,
// give or take a suffix such as Jr, and tierPrefix when the last of them only
// begins the surname.
func surnameTier(typed, name []string) relevanceTier {
	if len(name) > 1 && isPersonSuffix(name[len(name)-1]) {
		name = name[:len(name)-1]
	}
	if len(typed) == 0 || len(name) < len(typed) {
		return tierOther
	}
	name, last := name[len(name)-len(typed):], len(typed)-1
	switch {
	case !slices.Equal(name[:last], typed[:last]) || !strings.HasPrefix(name[last], typed[last]):
		return tierOther
	case name[last] == typed[last]:
		return tierWords
	}
	return tierPrefix
}

// loadSearchAlternatives fills the alternative titles of the catalogue
// movies and shows among items that carry none, in one read.
func (c *Catalog) loadSearchAlternatives(ctx context.Context, items []core.Title) {
	if c == nil || c.db == nil {
		return
	}
	at := map[core.RatingKey][]int{}
	var args []any
	for i := range items {
		t := &items[i]
		if len(t.AlternativeTitles) > 0 || (t.Type != core.TypeMovie && t.Type != core.TypeShow) || t.Key.IsPluginKey() || t.Key.IsLocalFileKey() {
			continue
		}
		if _, ok := at[t.Key]; !ok {
			args = append(args, int64(t.Key))
		}
		at[t.Key] = append(at[t.Key], i)
	}
	if len(args) == 0 {
		return
	}
	rows, err := c.db.QueryContext(ctx, `SELECT key,title FROM catalog_alt_titles WHERE key IN (`+placeholders(len(args))+`)`, args...)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		var title string
		if rows.Scan(&key, &title) != nil {
			return
		}
		for _, i := range at[core.RatingKey(key)] {
			items[i].AlternativeTitles = append(items[i].AlternativeTitles, title)
		}
	}
}

// searchTranslatedNames reads the names the catalogue movies and shows among
// items have in the language the viewer of ctx reads (title_text), in one
// read, and none for a viewer who reads the server's. They are the names the
// viewer sees, and the ones the search found titles by
// (title_text_search.go).
func (c *Catalog) searchTranslatedNames(ctx context.Context, items []core.Title) map[core.RatingKey]string {
	if c == nil || c.db == nil {
		return nil
	}
	language := c.viewerLanguage(ctx)
	if language == "" {
		return nil
	}
	args := make([]any, 1, 1+len(items))
	args[0] = language
	for i := range items {
		t := &items[i]
		if (t.Type == core.TypeMovie || t.Type == core.TypeShow) && hasTitleText(t.Key) {
			args = append(args, int64(t.Key))
		}
	}
	if len(args) == 1 {
		return nil
	}
	rows, err := c.metadataReader(ctx).QueryContext(ctx, `SELECT key,title FROM title_text WHERE title<>'' AND language=? AND key IN (`+
		placeholders(len(args)-1)+`)`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	names := map[core.RatingKey]string{}
	for rows.Next() {
		var key core.RatingKey
		var name string
		if rows.Scan(&key, &name) != nil {
			break
		}
		names[key] = name
	}
	return names
}

// dropViewerSearch leaves out what viewerSearchCut marks and keeps the order
// of the rest, for a caller that ranks the window itself: were the window
// ordered by tier before its limit, each limit would hold other titles, and
// the caller's pages would skip and repeat them.
func (c *Catalog) dropViewerSearch(ctx context.Context, query string, items []core.Title) []core.Title {
	drop, _ := c.viewerSearchCut(ctx, query, items)
	if drop == nil {
		return items
	}
	kept := items[:0]
	for i, item := range items {
		if !drop[i] {
			kept = append(kept, item)
		}
	}
	return kept
}

// keepViewerSearch applies viewerSearchCut to items and orders what it
// keeps by tier, then votes.
func (c *Catalog) keepViewerSearch(ctx context.Context, query string, items []core.Title) []core.Title {
	items, _ = c.cutViewerSearch(ctx, query, items, 0)
	return items
}

// cutViewerSearch leaves out the items viewerSearchCut marks and orders the
// judged ones that stay by tier (relevanceLevel), then by votes and popularity, so the
// well-known titles of a tier come first ("matrix": The Matrix before the
// little-known films called Matrix); items it does not judge keep their
// places. The first exact items (an ExactTitlePrefix of them), with any
// later item whose name is the query, are ordered apart from the rest, so
// they stay first. It returns the items kept and the new exact prefix.
func (c *Catalog) cutViewerSearch(ctx context.Context, query string, items []core.Title, exact int) ([]core.Title, int) {
	drop, tiers := c.viewerSearchCut(ctx, query, items)
	if tiers == nil {
		return items, exact
	}
	type kept struct {
		t      core.Title
		tier   relevanceTier
		judged bool
	}
	var head, tail []kept
	for i := range items {
		if drop != nil && drop[i] {
			continue
		}
		k := kept{items[i], tiers[i], relevanceJudged(&items[i])}
		if i < exact || (exact > 0 && k.judged && k.tier == tierExact && !outsideUnknown(&k.t)) {
			// An exact name past the prefix (The Matrix, where the prefix
			// held the films called Matrix) joins it.
			head = append(head, k)
		} else {
			tail = append(tail, k)
		}
	}
	out := items[:0]
	for _, part := range [][]kept{head, tail} {
		var judged []kept
		for _, k := range part {
			if k.judged {
				judged = append(judged, k)
			}
		}
		slices.SortStableFunc(judged, func(a, b kept) int {
			if x, y := relevanceLevel(&a.t, a.tier), relevanceLevel(&b.t, b.tier); x != y {
				return y - x
			}
			if a.tier == tierPerson {
				// A person's credits keep the index's order, which weighs
				// their billing with the title's popularity and votes.
				return 0
			}
			if a.t.VoteCount != b.t.VoteCount {
				return cmp.Compare(b.t.VoteCount, a.t.VoteCount)
			}
			return cmp.Compare(b.t.Popularity, a.t.Popularity)
		})
		for _, k := range part {
			if k.judged {
				k, judged = judged[0], judged[1:]
			}
			out = append(out, k.t)
		}
	}
	return out, len(head)
}

// viewerSearchPage reads one page of a stored search through read (offset,
// limit). A viewer's relevance-ordered search is one list, whatever pages it
// is read in: what cutViewerSearch keeps of the first searchCutTitles, in its
// order, then every later title as ranked. Total counts that list; where the
// search counts nothing it ends one past the page if more follows, as
// SearchPageOrder.NoTotal says.
func (c *Catalog) viewerSearchPage(ctx context.Context, query string, order core.SearchPageOrder, offset, limit int,
	read func(offset, limit int) (core.CanonicalSearchPage, error)) (core.CanonicalSearchPage, error) {
	if !core.ViewerSearch(ctx) || order.Sort != "" || order.StartAt != 0 || order.AdjacentTo != 0 {
		return read(offset, limit)
	}
	page, err := read(0, searchCutTitles)
	if err != nil {
		return page, err
	}
	offset, limit = max(0, offset), max(0, limit)
	if limit == 0 && page.NoTotal {
		// The caller asks for the count alone, which a page does not wait for.
		counted, err := read(0, 0)
		if err != nil {
			return page, err
		}
		page.Total, page.NoTotal = counted.Total, counted.NoTotal
	}
	judged := min(searchCutTitles, page.Total)
	rest := page.Total - judged
	exact := min(page.ExactTitlePrefix, len(page.Items))
	kept, keptExact := c.cutViewerSearch(ctx, query, page.Items, exact)
	page.ExactTitlePrefix += keptExact - exact
	page.Total = len(kept) + rest
	start := min(offset, len(kept))
	page.Items = kept[start : start+min(limit, len(kept)-start)]
	if limit -= len(page.Items); limit > 0 && rest > 0 && (page.NoTotal || offset < page.Total) {
		more, err := read(judged+min(max(0, offset-len(kept)), math.MaxInt-judged), limit)
		if err != nil {
			return page, err
		}
		page.Items = append(page.Items, more.Items...)
		if page.NoTotal {
			page.Total, page.NoTotal = 0, more.NoTotal
			if len(page.Items) > 0 {
				page.Total = max(offset+len(page.Items), len(kept)+more.Total-judged)
			}
		}
	} else if page.NoTotal {
		page.Total = offset + len(page.Items) + 1
	}
	return page, nil
}
