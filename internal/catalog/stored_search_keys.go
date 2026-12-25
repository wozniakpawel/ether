package catalog

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type storedPostingArm struct {
	gram       string
	gramEnd    string
	gramStrict bool
	kinds      string
	tier       int
	base       int // thousandths of the score, instead of the tier's own
	nameRank   core.TitleNameRank
	filter     storedArmFilter
	franchise  bool
	coverage   bool
	// In a search for films or shows too, seasons and episodes have no name
	// rank (rootNames, an arm for all) and a discounted score (child, an arm
	// for them alone).
	rootNames bool
	child     bool
}

// storedArmFilter is what an arm asks of each posting beyond its gram. It
// is data, not SQL: SQLite renders it as predicates in the arm's own
// statement (sql), and PostgreSQL passes it as parameter arrays to one
// statement for every arm (renderPostgresPostingRanks).
type storedArmFilter struct {
	terms   *storedTermsFilter // the query's other mandatory terms
	infix   string             // a name, spaces removed, contains this
	words   string             // a name's words are exactly these
	own     string             // the title, its original or English title is one of these, spaces removed
	yearOp  int                // storedYearEqual or storedYearOther
	year    int
	notGram string // the title holds no posting of this gram
}

const (
	storedYearEqual = 1
	storedYearOther = 2
)

// storedTermsFilter holds the mandatory terms a term arm does not drive.
// Every such term must match one of its gram ranges, and with more than one
// term one name must hold every term (a word starting with its literal, or
// one of its corrections as a whole word).
type storedTermsFilter struct {
	sql  string // rendered with the dialect's instr or strpos
	args []any
	// The same as data: each term's gram ranges [lo,hi), and every term's
	// name needles when the name probe applies.
	ranges  []storedTermRange
	needles []storedTermNeedle
	terms   int
	probe   bool
}

type storedTermRange struct {
	term   int
	lo, hi string
}

type storedTermNeedle struct {
	term   int
	needle string // found in ' '||words||' '
}

// storedExactGramEnd is the exclusive end of the gram range holding only
// gram: no stored gram continues with a byte below 0x01.
func storedExactGramEnd(gram string) string { return gram + "\x01" }

// sql renders the filter as predicates on posting p. infix is the dialect's
// substring position function (instr or strpos).
func (f storedArmFilter) sql(infix string) (string, []any) {
	var where []string
	var args []any
	if f.terms != nil {
		where = append(where, f.terms.sql)
		args = append(args, f.terms.args...)
	}
	if f.infix != "" {
		where = append(where, "EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<4 AND "+
			infix+"(replace(n.words,' ',''),?)>0 LIMIT 1 OFFSET 0)")
		args = append(args, f.infix)
	}
	if f.words != "" {
		where = append(where, "EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<4 AND n.words=? LIMIT 1 OFFSET 0)")
		args = append(args, f.words)
	}
	if f.own != "" {
		where = append(where, "EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<3 AND "+
			infix+"(?,' '||replace(n.words,' ','')||' ')>0 LIMIT 1 OFFSET 0)")
		args = append(args, f.own)
	}
	switch f.yearOp {
	case storedYearEqual:
		where = append(where, "p.year=?")
		args = append(args, f.year)
	case storedYearOther:
		where = append(where, "p.year<>?")
		args = append(args, f.year)
	}
	if f.notGram != "" {
		where = append(where, "NOT "+postingExists("?", "p.key"))
		args = append(args, f.notGram)
	}
	return strings.Join(where, " AND "), args
}

func (arm storedPostingArm) gramWhere(alias string) (string, []any) {
	col := alias + ".gram"
	if arm.gramEnd == "" {
		return col + "=?", []any{arm.gram}
	}
	op := ">="
	if arm.gramStrict {
		op = ">"
	}
	return col + op + "? AND " + col + "<?", []any{arm.gram, arm.gramEnd}
}

// nextSearchPrefix returns the exclusive bytewise UTF-8 / COLLATE "C" upper
// bound for strings beginning with prefix.
// substringFunc is the dialect's substring position function.
func (c *Catalog) substringFunc() string {
	if store.DialectOf(c.db) == store.Postgres {
		return "strpos"
	}
	return "instr"
}

func nextSearchPrefix(prefix string) string {
	runes := []rune(prefix)
	for len(runes) > 0 {
		r := runes[len(runes)-1]
		switch {
		case r < 0xD7FF, r >= 0xE000 && r < unicode.MaxRune:
			runes[len(runes)-1] = r + 1
			return string(runes)
		case r == 0xD7FF:
			runes[len(runes)-1] = 0xE000
			return string(runes)
		default:
			runes = runes[:len(runes)-1]
		}
	}
	return ""
}

type storedSearchTerm struct {
	literal          string
	driver           string
	grams            []string
	words            []string
	unspaced         bool
	lexiconPrefix    bool
	hasLiteral       bool
	gramLo           string
	gramHi           string
	exactDocs        int64
	suffixDocs       int64
	suffixWords      int64
	singleSuffixGram string
	total            int64
}

// storedSearchTerms chooses a posting source for each mandatory term. Short
// 1..3 rune terms read stored edge prefixes (w:), 4+ rune terms resolve
// through the vocabulary B-tree (v:), and scoped CJK queries retain their
// short substring postings (u:).
func storedSearchTerms(query searchQuery, scoped bool) []storedSearchTerm {
	seen := make(map[string]bool)
	var terms []storedSearchTerm
	for _, word := range query.words {
		if seen[word] || (len(query.words) > 1 && isSearchFiller(word)) {
			continue
		}
		seen[word] = true
		term := storedSearchTerm{literal: word}
		runes := []rune(word)
		switch {
		case len(query.words) == 1 && scoped && slices.ContainsFunc(runes, isUnspacedSearchRune):
			term.unspaced = true
			if len(runes) <= 2 {
				term.grams = []string{"u:" + word}
			} else {
				for i := 0; i+2 <= len(runes); i++ {
					gram := "u:" + string(runes[i:i+2])
					if !slices.Contains(term.grams, gram) {
						term.grams = append(term.grams, gram)
					}
				}
			}
		case len(runes) <= storedShortPrefixRunes:
			term.grams = []string{"w:" + word}
		default:
			term.lexiconPrefix = true
			term.gramLo = "v:" + word
			term.gramHi = "v:" + nextSearchPrefix(word)
		}
		terms = append(terms, term)
	}
	if len(terms) == 0 && len(query.words) != 0 {
		return storedSearchTerms(newSearchQuery(query.words[:1]), scoped)
	}
	return terms
}

func (c *Catalog) storedPostingFrequencies(ctx context.Context, grams []string) (map[string]int64, error) {
	counts := make(map[string]int64, len(grams))
	if len(grams) == 0 {
		return counts, nil
	}
	args := make([]any, len(grams))
	for i, gram := range grams {
		args[i] = gram
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx),
		"SELECT gram,documents FROM "+searchFrequencyFrom(store.DialectOf(c.db), "")+" WHERE gram IN ("+placeholders(len(args))+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var gram string
		var documents int64
		if err := rows.Scan(&gram, &documents); err != nil {
			return nil, err
		}
		counts[gram] = documents
	}
	return counts, rows.Err()
}

func (c *Catalog) resolveLexiconTermFrequencies(ctx context.Context, terms []storedSearchTerm) error {
	var branches []string
	var args []any
	frequency := searchFrequencyFrom(store.DialectOf(c.db), "")
	for i := range terms {
		if !terms[i].lexiconPrefix {
			continue
		}
		branches = append(branches, "SELECT CAST(? AS INTEGER) AS idx,"+
			"COALESCE((SELECT documents FROM "+frequency+" WHERE gram=?),0) AS exact_docs,"+
			"COALESCE(SUM(documents),0) AS suffix_docs,"+
			"COUNT(*) AS suffix_words,"+
			"COALESCE(MIN(gram),'') AS single_gram "+
			"FROM "+frequency+" WHERE gram>? AND gram<? AND documents>0")
		args = append(args, i, terms[i].gramLo, terms[i].gramLo, terms[i].gramHi)
	}
	if len(branches) == 0 {
		return nil
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), strings.Join(branches, " UNION ALL "), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var idx int
		var exactDocs, suffixDocs, suffixWords int64
		var singleGram string
		if err := rows.Scan(&idx, &exactDocs, &suffixDocs, &suffixWords, &singleGram); err != nil {
			return err
		}
		terms[idx].exactDocs = exactDocs
		terms[idx].suffixDocs = suffixDocs
		terms[idx].suffixWords = suffixWords
		if suffixWords == 1 {
			terms[idx].singleSuffixGram = singleGram
		}
	}
	return rows.Err()
}

type storedSpelling struct {
	word      string
	documents int64
}

func (c *Catalog) storedSpellingMatches(ctx context.Context, word string, edits int) ([]storedSpelling, error) {
	if edits == 0 || len([]rune(word)) > 24 {
		return nil, nil
	}
	signatures := spellingSignatures(word, edits)
	args := make([]any, 0, len(signatures)+4)
	for _, signature := range signatures {
		args = append(args, signature)
	}
	// Distance is checked against the small signature-selected word
	// vocabulary. Neither the count nor the page repeats the edit work.
	query := `WITH words AS MATERIALIZED (
		SELECT DISTINCT word FROM catalog_search_spellings WHERE signature IN (` + placeholders(len(signatures)) + `)
	), near AS MATERIALIZED (
		SELECT w.word,f.documents,ether_rank_distance(?,w.word,?) AS edits
		FROM words w JOIN catalog_search_frequency f ON f.gram='v:'||w.word
		WHERE w.word<>?
	)
	SELECT word,documents FROM near WHERE edits<=? ORDER BY edits,documents DESC,word LIMIT ?`
	if store.DialectOf(c.db) == store.Postgres {
		// The fold adds a new word's signatures after its writer commits.
		// Until then the word is matched from the committed deltas, and every
		// word's count includes them, so a word whose last title went away
		// is not suggested.
		marks := placeholders(len(signatures))
		query = `WITH words AS MATERIALIZED (
		SELECT word FROM catalog_search_spellings WHERE signature IN (` + marks + `)
		UNION SELECT substr(d.gram,3) FROM catalog_search_frequency_delta d
		WHERE d.gram>='v:' AND d.gram<'v;' AND length(d.gram) BETWEEN 5 AND 22
		 AND EXISTS(SELECT 1 FROM ether_lexeme_signatures(substr(d.gram,3)) AS s(term) WHERE s.term IN (` + marks + `))
	), near AS MATERIALIZED (
		SELECT w.word,f.documents,ether_rank_distance(?,w.word,?) AS edits
		FROM words w CROSS JOIN LATERAL (SELECT documents FROM ` + searchFrequencyFrom(store.Postgres, "") + ` WHERE gram='v:'||w.word OFFSET 0) f
		WHERE w.word<>? AND f.documents>0
	)
	SELECT word,documents FROM near WHERE edits<=? ORDER BY edits,documents DESC,word LIMIT ?`
		args = append(args, args...)
	}
	args = append(args, word, edits, word, edits, searchNearPerWord)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var matches []storedSpelling
	for rows.Next() {
		var match storedSpelling
		if err := rows.Scan(&match.word, &match.documents); err != nil {
			return nil, err
		}
		matches = append(matches, match)
	}
	return matches, rows.Err()
}

// franchiseListed admits a franchise posting's collection when it is a
// listed franchise (two or more members). It is a probe of the
// collection's row, never a join: a join lets PostgreSQL hash the whole
// franchise table for a page of postings.
const franchiseListed = "EXISTS (SELECT 1 FROM catalog_franchises f WHERE f.collection_id=p.key AND f.member_count>=2 LIMIT 1 OFFSET 0)"

func postingExists(gram string, key string) string {
	return "EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=" + key + " AND x.gram=" + gram + " LIMIT 1 OFFSET 0)"
}

// storedTermMatch renders a term the arm does not drive, and lists the
// gram ranges it matches by.
func (c *Catalog) storedTermMatch(term storedSearchTerm, key string) (string, []any, [][2]string) {
	var literal string
	var args []any
	var ranges [][2]string
	exact := func(gram string) {
		literal = postingExists("?", key)
		args = []any{gram}
		ranges = append(ranges, [2]string{gram, storedExactGramEnd(gram)})
	}
	if term.hasLiteral {
		switch {
		case !term.lexiconPrefix:
			exact(term.grams[0])
		case term.suffixDocs == 0 && term.exactDocs > 0:
			exact(term.gramLo)
		case term.exactDocs == 0 && term.suffixWords == 1:
			exact(term.singleSuffixGram)
		default:
			literal = "EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=" + key + " AND x.gram>=? AND x.gram<? LIMIT 1 OFFSET 0)"
			args = []any{term.gramLo, term.gramHi}
			ranges = append(ranges, [2]string{term.gramLo, term.gramHi})
		}
	}
	if len(term.words) == 0 {
		return literal, args, ranges
	}
	correctionArgs := make([]any, 0, len(term.words))
	for _, word := range term.words {
		correctionArgs = append(correctionArgs, "v:"+word)
		ranges = append(ranges, [2]string{"v:" + word, storedExactGramEnd("v:" + word)})
	}
	correction := "EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=" + key +
		" AND x.gram IN (" + placeholders(len(term.words)) + ") LIMIT 1 OFFSET 0)"
	if !term.hasLiteral {
		return correction, correctionArgs, ranges
	}
	return "(" + literal + " OR " + correction + ")", append(args, correctionArgs...), ranges
}

func (c *Catalog) storedTermArms(ctx context.Context, query searchQuery, kinds string, scoped, verifyName bool) ([]storedPostingArm, bool, error) {
	terms := storedSearchTerms(query, scoped)
	if len(terms) == 0 {
		return nil, false, nil
	}
	var exactGrams []string
	for _, term := range terms {
		if !term.lexiconPrefix {
			exactGrams = append(exactGrams, term.grams...)
		}
	}
	frequency, err := c.storedPostingFrequencies(ctx, exactGrams)
	if err != nil {
		return nil, false, err
	}
	if err := c.resolveLexiconTermFrequencies(ctx, terms); err != nil {
		return nil, false, err
	}
	missingPrefix := false
	for i := range terms {
		term := &terms[i]
		var prefixDocs int64
		switch {
		case term.lexiconPrefix:
			prefixDocs = term.exactDocs + term.suffixDocs
			term.total = prefixDocs
		case term.unspaced:
			term.driver = term.grams[0]
			for _, gram := range term.grams[1:] {
				if frequency[gram] < frequency[term.driver] {
					term.driver = gram
				}
			}
			term.total = frequency[term.driver]
			prefixDocs = term.total
		default:
			term.driver = term.grams[0]
			prefixDocs = frequency[term.driver]
			term.total = prefixDocs
		}
		term.hasLiteral = prefixDocs > 0
		// A miss on a mandatory term goes through the spelling
		// vocabulary. In particular a relaxed three-letter retry never
		// turns into an all-title search for three single-rune grams.
		if prefixDocs == 0 {
			missingPrefix = true
			words, err := c.storedSpellingMatches(ctx, term.literal, query.spell(term.literal))
			if err != nil {
				return nil, false, err
			}
			for _, word := range words {
				term.words = append(term.words, word.word)
				term.total += word.documents
			}
		}
	}
	rarest := 0
	for i := 1; i < len(terms); i++ {
		if terms[i].total < terms[rarest].total {
			rarest = i
		}
	}
	if terms[rarest].total == 0 {
		return nil, missingPrefix, nil
	}
	driver := terms[rarest]
	var remaining []string
	var remainingArgs []any
	termsFilter := &storedTermsFilter{}
	for i, term := range terms {
		if i != rarest {
			predicate, bind, ranges := c.storedTermMatch(term, "p.key")
			remaining = append(remaining, predicate)
			remainingArgs = append(remainingArgs, bind...)
			for _, r := range ranges {
				termsFilter.ranges = append(termsFilter.ranges, storedTermRange{term: termsFilter.terms, lo: r[0], hi: r[1]})
			}
			termsFilter.terms++
		}
	}
	infix := c.substringFunc()
	// Pickers verify names with the original title scorer after reading the
	// candidate rows. Its spelling corrections can match a word in another
	// name even when the literal occurs in the primary title.
	if verifyName && len(terms) > 1 {
		var probes []string
		termsFilter.probe = true
		for i, term := range terms {
			probe := infix + "(' '||n.words,?)>0"
			remainingArgs = append(remainingArgs, " "+term.literal)
			termsFilter.needles = append(termsFilter.needles, storedTermNeedle{term: i, needle: " " + term.literal})
			for _, word := range term.words {
				probe += " OR " + infix + "(' '||n.words||' ',?)>0"
				remainingArgs = append(remainingArgs, " "+word+" ")
				termsFilter.needles = append(termsFilter.needles, storedTermNeedle{term: i, needle: " " + word + " "})
			}
			probes = append(probes, "("+probe+")")
		}
		remaining = append(remaining, "EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<4 AND "+
			strings.Join(probes, " AND ")+" LIMIT 1 OFFSET 0)")
	}
	termsFilter.sql, termsFilter.args = strings.Join(remaining, " AND "), remainingArgs
	if termsFilter.sql == "" {
		termsFilter = nil
	}
	arm := func(gram string, tier int, within string) storedPostingArm {
		return storedPostingArm{gram: gram, kinds: kinds, tier: tier, filter: storedArmFilter{terms: termsFilter, infix: within}}
	}
	var result []storedPostingArm
	switch {
	case driver.unspaced:
		if frequency[driver.driver] > 0 {
			within := ""
			if len([]rune(driver.literal)) > 2 {
				within = driver.literal
			}
			result = append(result, arm(driver.driver, postingInfix, within))
		}
	case driver.lexiconPrefix:
		if driver.exactDocs > 0 {
			result = append(result, arm(driver.gramLo, postingWordStart, ""))
		}
		if driver.suffixDocs > 0 {
			if driver.suffixWords == 1 {
				result = append(result, arm(driver.singleSuffixGram, postingWordStart, ""))
			} else {
				rangeArm := arm(driver.gramLo, postingWordStart, "")
				rangeArm.gramEnd = driver.gramHi
				rangeArm.gramStrict = true
				result = append(result, rangeArm)
			}
		}
	default:
		if frequency[driver.driver] > 0 {
			result = append(result, arm(driver.driver, postingWordStart, ""))
		}
	}
	for _, word := range driver.words {
		result = append(result, arm("v:"+word, postingCorrection, ""))
	}
	return result, missingPrefix, nil
}

func (c *Catalog) storedPostingArms(ctx context.Context, query searchQuery, types []core.MediaType, scoped, exactOnly bool) ([]storedPostingArm, error) {
	return c.titlePostingArms(ctx, query, types, scoped, exactOnly, true)
}

func (c *Catalog) titlePostingArms(ctx context.Context, query searchQuery, types []core.MediaType, scoped, exactOnly, verifyName bool) ([]storedPostingArm, error) {
	var kinds []string
	for _, kind := range []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode} {
		if slices.Contains(types, kind) {
			kinds = append(kinds, "'"+string(kind)+"'")
		}
	}
	if len(kinds) == 0 || query.join == "" {
		return nil, nil
	}
	kindSQL := strings.Join(kinds, ",")
	var arms []storedPostingArm
	add := func(gram string, tier int, nameRank core.TitleNameRank, filter storedArmFilter) {
		arms = append(arms, storedPostingArm{gram: gram, kinds: kindSQL, tier: tier, nameRank: nameRank, filter: filter})
	}
	addPrefix := func(prefix string, strictJoined, strictArticle bool, tier int, nameRank core.TitleNameRank, filter storedArmFilter) {
		if len([]rune(prefix)) <= storedShortPrefixRunes {
			add("h:"+prefix, tier, nameRank, filter)
			return
		}
		end := nextSearchPrefix(prefix)
		arms = append(arms,
			storedPostingArm{
				gram: "n:" + prefix, gramEnd: "n:" + end, gramStrict: strictJoined,
				kinds: kindSQL, tier: tier, nameRank: nameRank, filter: filter,
			},
			storedPostingArm{
				gram: "a:" + prefix, gramEnd: "a:" + end, gramStrict: strictArticle,
				kinds: kindSQL, tier: tier, nameRank: nameRank, filter: filter,
			},
		)
	}
	var exact storedArmFilter
	whole := len(query.words) == 1 || len(query.words[len(query.words)-1]) >= 3
	if !whole {
		exact.words = strings.Join(query.words, " ")
	}
	add("n:"+query.join, postingExact, ExactTitleName, exact)
	if exactOnly {
		return arms, nil
	}
	// A title counts by its own names. Another name it has somewhere in the
	// world counts for less, so that a film nobody knows does not lead with one
	// ("Shining") before the famous film of that title.
	last := &arms[len(arms)-1]
	last.filter.own = " " + query.join + " "
	other := *last
	other.filter.own, other.nameRank, other.base = "", NearTitleName, storedOtherNameBase
	arms = append(arms, other)
	if whole {
		add("a:"+query.join, postingNear, NearTitleName, storedArmFilter{own: " the" + query.join + " a" + query.join + " an" + query.join + " "})
		add("a:"+query.join, postingNear, NearTitleName, storedArmFilter{})
		arms[len(arms)-1].base = storedOtherNameBase
		if query.noArticle != "" {
			// The viewer typed an article that the title does not have. It
			// leads no group: "the godfather" means the famous film and its
			// sequels before any film called just "Godfather".
			add("n:"+query.noArticle, postingNear, UnmatchedTitleName, storedArmFilter{})
			arms[len(arms)-1].base = storedNoArticleBase
		}
	}
	addPrefix(query.join, whole, whole, postingNameStart, UnmatchedTitleName, storedArmFilter{})
	if query.noArticle != "" {
		addPrefix(query.noArticle, whole, false, postingNameStart, UnmatchedTitleName, storedArmFilter{})
	}
	if query.yearless != nil {
		inYear := storedArmFilter{yearOp: storedYearEqual, year: query.year}
		add("n:"+query.yearless.join, postingNear, NearTitleName, inYear)
		add("n:"+query.yearless.join, postingWordStart, UnmatchedTitleName, storedArmFilter{yearOp: storedYearOther, year: query.year})
		addPrefix(query.yearless.join, true, false, postingWordStart, UnmatchedTitleName, inYear)
	}
	terms, missingPrefix, err := c.storedTermArms(ctx, query, kindSQL, scoped, verifyName)
	if err != nil {
		return nil, err
	}
	arms = append(arms, terms...)
	if relaxed := query.relax(); relaxed != nil && (len(terms) == 0 || missingPrefix) {
		hasMatch := len(terms) > 0
		if hasMatch {
			// A vocabulary hit only identifies a possible spelling. Check
			// for an actual intersection before it can suppress the retry.
			source := c.renderStoredPostingRanks(ctx, terms, "", nil, 1, false)
			err = c.metadataReader(ctx).QueryRowContext(ctx,
				"SELECT EXISTS (SELECT 1 FROM ("+source.sql+") AS strict_terms)", source.args...).Scan(&hasMatch)
			if err != nil {
				return nil, err
			}
		}
		if !hasMatch {
			relaxedArms, _, err := c.storedTermArms(ctx, *relaxed, kindSQL, scoped, verifyName)
			if err != nil {
				return nil, err
			}
			for i := range relaxedArms {
				relaxedArms[i].tier = postingCorrection
			}
			arms = append(arms, relaxedArms...)
		}
	}
	if slices.Contains(types, core.TypeMovie) && len([]rune(query.join)) >= 3 {
		// Franchise names share the lexeme writer and impact ladder, but
		// their indexed posting addresses a collection of related movies.
		// The series' own name counts as a name of its films: "avengers" means
		// Infinity War before a film nobody knows that is called just that. It
		// counts for a little less than the film's own title, so that The
		// Terminator stays before a newer sequel.
		arms = append(arms, storedPostingArm{gram: "f:n:" + query.join, kinds: "'movie'", tier: postingNear,
			base: storedFranchiseBase, nameRank: NearTitleName, franchise: true})
		if len([]rune(query.join)) <= storedShortPrefixRunes {
			arms = append(arms, storedPostingArm{gram: "f:h:" + query.join, kinds: "'movie'", tier: postingNameStart, franchise: true})
		} else {
			arms = append(arms, storedPostingArm{
				gram: "f:n:" + query.join, gramEnd: "f:n:" + nextSearchPrefix(query.join), gramStrict: true,
				kinds: "'movie'", tier: postingNameStart, franchise: true,
			})
		}
	}
	return arms, nil
}

const storedRootKinds = "'movie','show'"

// storedChildKinds splits the kinds of an arm that reads films or shows
// together with seasons or episodes. mixed is false for any other arm.
func storedChildKinds(arm storedPostingArm) (roots, children string, mixed bool) {
	var root, child []string
	for _, kind := range strings.Split(arm.kinds, ",") {
		if strings.Contains(storedRootKinds, kind) {
			root = append(root, kind)
		} else {
			child = append(child, kind)
		}
	}
	return strings.Join(root, ","), strings.Join(child, ","), len(root) > 0 && len(child) > 0
}

// childArmsBelowRoots ranks the seasons and episodes of a mixed search below
// the films and shows. A library holds dozens of episodes called "Home". They
// get no name rank and searchChildDiscount, and arms of their own: the page
// reads only the start of a list, which they would fill.
func childArmsBelowRoots(arms []storedPostingArm) []storedPostingArm {
	out := make([]storedPostingArm, 0, 2*len(arms))
	for _, arm := range arms {
		roots, children, mixed := storedChildKinds(arm)
		if !mixed {
			out = append(out, arm)
			continue
		}
		child := arm
		arm.kinds = roots
		child.kinds, child.child, child.nameRank = children, true, core.UnmatchedTitleName
		out = append(out, arm, child)
	}
	return out
}

// rootNameArms is the same for a count, which reads whole lists: one arm for
// all kinds, in which only films and shows have a name rank.
func rootNameArms(arms []storedPostingArm) []storedPostingArm {
	out := slices.Clone(arms)
	for i := range out {
		_, _, out[i].rootNames = storedChildKinds(out[i])
	}
	return out
}

// Merge exact, article, title-prefix and word-prefix hits into their one
// stored coverage range for counting. Optional sources contribute only where
// that coverage does not already hold the title.
func consolidateSingleTermPostings(query searchQuery, arms []storedPostingArm) []storedPostingArm {
	if len(query.words) != 1 || len(arms) == 0 {
		return arms
	}
	var kinds string
	var rootNames bool
	for _, arm := range arms {
		if arm.coverage {
			return arms
		}
		if kinds == "" {
			kinds, rootNames = arm.kinds, arm.rootNames
		}
	}
	coverageGram := "v:" + query.join
	short := len(query.runes) <= storedShortPrefixRunes
	if short {
		coverageGram = "w:" + query.join
	}
	extra := make([]storedPostingArm, 0, len(arms))
	for _, arm := range arms {
		switch {
		case arm.franchise, strings.HasPrefix(arm.gram, "u:"), arm.tier == postingCorrection:
			extra = append(extra, arm)
		case !short && arm.tier == postingWordStart && (arm.gram != coverageGram || arm.gramEnd != ""):
			// Strict vocabulary extensions (for example v:alphabet for "alpha").
			// Several of them are one range that starts at the coverage gram.
			extra = append(extra, arm)
		case !short && arm.gramEnd != "" && (strings.HasPrefix(arm.gram, "n:") || strings.HasPrefix(arm.gram, "a:")):
			// Multi-word joined prefixes not already covered by v:<word>.
			arm.filter.notGram = coverageGram
			extra = append(extra, arm)
		}
	}
	return append(extra, storedPostingArm{gram: coverageGram, kinds: kinds, coverage: true, rootNames: rootNames})
}

const liveSearchImpactSQL = "ether_search_impact(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count)"

func storedPostingRank(arm storedPostingArm) (string, string) {
	base := [...]string{"1.0", "0.96", "0.84", "0.72", "0.57", "0.50"}
	value := base[min(arm.tier, len(base)-1)]
	if arm.base > 0 {
		value = fmt.Sprint(float64(arm.base) / 1000)
	}
	score := value + "+" + liveSearchImpactSQL
	if arm.child {
		score = fmt.Sprintf("(%s)*%v", score, searchChildDiscount)
	}
	return fmt.Sprint(arm.nameRank), score
}

// storedPostingCompleteRead is the largest posting list (or gram range) a
// page reads completely to rank by exact live scores. Longer lists are read
// in their stored impact order instead, so the page never reads or sorts a
// whole posting list of a growing catalogue.
const storedPostingCompleteRead = 256

// storedPostingDriver is the stored short-prefix posting list that holds
// every posting of a 4+ rune gram range: title-start prefixes (h:) for joined
// and article-free names, word prefixes (w:) for vocabulary words, and f:h:
// for franchise names. An empty result means the arm has no such list.
func storedPostingDriver(arm storedPostingArm) string {
	if arm.gramEnd == "" {
		return arm.gram
	}
	for _, ns := range [...][2]string{{"f:n:", "f:h:"}, {"n:", "h:"}, {"a:", "h:"}, {"v:", "w:"}} {
		if text, ok := strings.CutPrefix(arm.gram, ns[0]); ok {
			if runes := []rune(text); len(runes) > storedShortPrefixRunes {
				return ns[1] + string(runes[:storedShortPrefixRunes])
			}
			return ""
		}
	}
	return ""
}

// renderStoredPostingRanks renders the posting arms' rank source: ranked by
// stored rank once every posting carries it (renderRankedPostingRanks; on
// PostgreSQL the same reads in one fixed statement,
// renderPostgresPostingRanks), and as the previous release ranked until then.
func (c *Catalog) renderStoredPostingRanks(ctx context.Context, arms []storedPostingArm, visible string, visibleArgs []any, prefix int, count bool) storedLexemeRankSource {
	return c.renderPostingRanks(ctx, arms, visible, visibleArgs, prefix, count, false)
}

func (c *Catalog) renderPostingRanks(ctx context.Context, arms []storedPostingArm, visible string, visibleArgs []any, prefix int, count, picker bool) storedLexemeRankSource {
	if c.storedRankReady(ctx) {
		if store.DialectOf(c.db) == store.Postgres {
			return c.renderPostgresPostingRanks(arms, visible, visibleArgs, prefix, count, picker)
		}
		return c.renderRankedPostingRanks(arms, visible, visibleArgs, prefix, count, picker)
	}
	return c.renderImpactPostingRanks(arms, visible, visibleArgs, prefix, count)
}

// storedPostingBase is each tier's score base in thousandths: the base of
// storedPostingRank.
var storedPostingBase = [...]int{1000, 960, 840, 720, 570, 500}

// The bases of an exact match on the name of a film's series, on a title's other
// name, and of a title that lacks the article the viewer typed.
const (
	storedFranchiseBase = 1000 * searchFranchiseScore
	storedOtherNameBase = 920
	storedNoArticleBase = 890
)

// storedArmBase is arm's base. The discount of a season or episode is taken
// off the base alone, so that a list stays in the order of its stored ranks.
func storedArmBase(arm storedPostingArm) int {
	base := storedPostingBase[min(arm.tier, len(storedPostingBase)-1)]
	if arm.base > 0 {
		base = arm.base
	}
	if arm.child {
		return int(math.Round(float64(base) * searchChildDiscount))
	}
	return base
}

const storedRootName = "CASE WHEN p.kind IN (" + storedRootKinds + ") THEN %s ELSE 0 END"

// storedPostingTiers lists the tiers a posting list of gram's namespace can
// hold (makeStoredPostings).
func storedPostingTiers(gram string) []int {
	franchise := strings.HasPrefix(gram, "f:")
	switch namespace := strings.TrimPrefix(gram, "f:"); {
	case strings.HasPrefix(namespace, "h:"):
		return []int{postingNameStart}
	case strings.HasPrefix(namespace, "n:") && franchise:
		return []int{postingExact, postingNear}
	case strings.HasPrefix(namespace, "n:"):
		return []int{postingExact}
	case strings.HasPrefix(namespace, "a:"):
		return []int{postingNear}
	case strings.HasPrefix(namespace, "u:"):
		return []int{postingInfix}
	case strings.HasPrefix(namespace, "v:"), strings.HasPrefix(namespace, "w:"):
		return []int{postingExact, postingNear, postingNameStart, postingWordStart}
	}
	return []int{postingExact, postingNear, postingNameStart, postingWordStart, postingInfix, postingCorrection}
}

// renderRankedPostingRanks ranks by the stored rank (searchImpactRank): a
// posting scores its tier's base plus its rank, in thousandths, and equal
// scores are in key order. A page reads, whatever the catalogue size:
//   - When the arm's gram (or gram range) holds at most
//     storedPostingCompleteRead postings, all of them, ranked.
//   - Otherwise, for each tier the list can hold, the first page of that
//     tier in (rank DESC, key) order, which is its score order. The page is
//     the best of those: no title outside them can rank above the page. A
//     range walks the short-prefix list that holds it and probes the range by
//     key; a posting's rank is its title's, the same in both lists.
//   - A franchise list is read whole: its members are ranked by their own
//     titles' ranks, which no franchise posting holds in order.
//
// One bounded probe picks the branch, so the statement shape never depends
// on the data. The picker walks exact grams directly and shares the probe's
// rows with the complete branch for ranges.
func (c *Catalog) renderRankedPostingRanks(arms []storedPostingArm, visible string, visibleArgs []any, prefix int, count, picker bool) storedLexemeRankSource {
	var chunks []string
	var args []any
	ordered := c.orderedJoin()
	for _, arm := range arms {
		name := fmt.Sprint(arm.nameRank)
		rank := "p.impact"
		if arm.franchise {
			rank = searchImpactRank("t")
		}
		base := strconv.Itoa(storedArmBase(arm))
		if arm.coverage {
			name = "CASE p.tier WHEN 0 THEN 2 WHEN 1 THEN 1 ELSE 0 END"
			base = "(CASE p.tier WHEN 0 THEN 1000 WHEN 1 THEN 960 WHEN 2 THEN 840 WHEN 3 THEN 720 ELSE 570 END)"
		}
		if arm.rootNames {
			name = fmt.Sprintf(storedRootName, name)
		}
		// Integer thousandths divided once: equal sums are equal scores.
		score := "(" + base + "+" + rank + ")/1000.0"
		if count {
			// Only these confidence classes are used by the count.
			score = "0.5"
			switch {
			case arm.coverage:
				score = "CASE WHEN p.tier<=2 THEN 1.0 ELSE 0.5 END"
			case arm.tier <= postingNameStart:
				score = "1.0"
			}
		}
		// The posting list drives every read: catalogue rows are looked up
		// by key for each posting, never scanned and matched to postings.
		join, key, kind := ordered+"catalog_titles t ON t.key=p.key", "t.key", "p.kind"
		if count {
			join, key = "", "p.key"
		}
		if arm.franchise {
			if count {
				// Franchise postings address collections. The covering
				// membership table expands them without another title join,
				// probed by each posting's collection, never scanned.
				join = ordered + "catalog_search_franchise_members member ON member.collection_id=p.key"
				key, kind = "member.key", "'movie'"
			} else {
				join = ordered + "catalog_titles t ON t.collection_id=p.key"
				kind = "t.type"
			}
		}
		tailWhere := []string{kind + " IN (" + arm.kinds + ")"}
		if arm.franchise && !count {
			tailWhere = append(tailWhere, franchiseListed)
		}
		var tailArgs []any
		if !count && visible == "" {
			tailWhere = append(tailWhere, "t.adult=0", searchWithoutAlias("t.key"))
		}
		if where, bind := arm.filter.sql(c.substringFunc()); where != "" {
			tailWhere = append(tailWhere, where)
			tailArgs = append(tailArgs, bind...)
		}
		if visible != "" {
			tailWhere = append(tailWhere, visible)
			tailArgs = append(tailArgs, visibleArgs...)
		}
		tailSQL := strings.Join(tailWhere, " AND ")
		columns := "SELECT " + key + " AS key," + name + " AS name_rank," + score + " AS score"
		gramPred, gramBind := arm.gramWhere("p")
		if count || prefix <= 0 {
			args = append(args, gramBind...)
			args = append(args, tailArgs...)
			chunks = append(chunks, "SELECT * FROM ("+columns+" FROM catalog_search_postings p"+join+
				" WHERE "+gramPred+" AND "+tailSQL+") AS posting_range")
			continue
		}
		// A range can match several names for the same title (or
		// franchise). Spend the prefix on distinct admitted keys, so the
		// later merge cannot shrink an otherwise full page.
		group := ""
		if arm.gramEnd != "" {
			group = " GROUP BY 1,2,3"
		}
		if arm.franchise {
			args = append(args, gramBind...)
			args = append(args, tailArgs...)
			args = append(args, prefix)
			members := columns + " FROM catalog_search_postings p" + join + " WHERE " + gramPred + " AND " + tailSQL
			if picker {
				// Seek the matching collections and their admitted members before
				// sorting. Members have their own rank, so a collection walk cannot
				// supply the order or stop at a posting limit.
				members = "SELECT * FROM (" + members + " LIMIT -1 OFFSET 0) AS franchise_members"
			}
			chunks = append(chunks, "SELECT * FROM ("+members+group+" ORDER BY score DESC,key LIMIT ?) AS posting_franchise")
			continue
		}
		probePred, probeBind := arm.gramWhere("c")
		read := max(storedPostingCompleteRead, prefix)
		probe := "(SELECT COUNT(*) FROM (SELECT 1 FROM catalog_search_postings c WHERE " + probePred + " LIMIT ?) AS posting_probe)"
		var pickerRange, pickerComplete string
		if picker && arm.gramEnd != "" {
			// Keep the existing cutoff and reuse the rows of a short range.
			// A zero LIMIT prevents the inactive branch from opening its reads.
			pickerRange = "WITH picker_postings AS MATERIALIZED (SELECT c.key,c.tier,c.impact,c.kind,c.year " +
				"FROM catalog_search_postings c WHERE " + probePred + " LIMIT ?), " +
				"picker_cutoff AS MATERIALIZED (SELECT COUNT(*)>? AS long FROM picker_postings) "
			pickerComplete = "SELECT * FROM (" + columns + " FROM picker_postings p" + join + " WHERE " + tailSQL + group +
				" ORDER BY score DESC,key LIMIT CASE WHEN (SELECT long FROM picker_cutoff) THEN 0 ELSE ? END) AS posting_complete"
			args = append(args, probeBind...)
			args = append(args, read+1, read)
			args = append(args, tailArgs...)
			args = append(args, prefix)
		} else if !picker {
			complete := columns + " FROM (SELECT c.gram,c.key FROM catalog_search_postings c WHERE " + probePred +
				" LIMIT ?) AS posting_hits" + ordered + "catalog_search_postings p ON p.gram=posting_hits.gram AND p.key=posting_hits.key" +
				join + " WHERE " + tailSQL + group + " ORDER BY score DESC,key LIMIT ?"
			args = append(args, probeBind...)
			args = append(args, read)
			args = append(args, tailArgs...)
			args = append(args, prefix)
			args = append(args, probeBind...)
			args = append(args, read+1, read)
			chunks = append(chunks, "SELECT * FROM ("+complete+") AS posting_complete WHERE "+probe+"<=?")
		}

		driver := storedPostingDriver(arm)
		if driver == "" {
			if pickerRange != "" {
				chunks = append(chunks, "SELECT * FROM ("+pickerRange+pickerComplete+") AS posting_arm")
			}
			continue
		}
		rangeWhere := ""
		var rangeArgs []any
		if arm.gramEnd != "" {
			rangePred, rangeBind := arm.gramWhere("x")
			rangeWhere = " AND EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=p.key AND " + rangePred + " LIMIT 1 OFFSET 0)"
			rangeArgs = rangeBind
		}
		tierLimit := "?"
		if pickerRange != "" {
			tierLimit = "CASE WHEN (SELECT long FROM picker_cutoff) THEN ? ELSE 0 END"
		}
		var tiers []string
		for i, tier := range storedPostingTiers(driver) {
			tiers = append(tiers, "SELECT * FROM ("+columns+" FROM catalog_search_postings p"+join+
				" WHERE p.gram=? AND p.tier=?"+rangeWhere+" AND "+tailSQL+
				" ORDER BY p.impact DESC,p.key LIMIT "+tierLimit+") AS tier_walk_"+strconv.Itoa(i))
			args = append(args, driver, tier)
			args = append(args, rangeArgs...)
			args = append(args, tailArgs...)
			args = append(args, prefix)
		}
		// For an exact gram there is one posting per key. Each tier's
		// (impact DESC,key) prefix yields the same winners as a complete
		// read, because the score base is constant within that tier.
		walk := tiers[0]
		if !picker || len(tiers) > 1 {
			walk = "SELECT key,name_rank,score FROM (" + strings.Join(tiers, " UNION ALL ") + ") AS posting_tiers ORDER BY score DESC,key LIMIT ?"
			args = append(args, prefix)
		}
		if pickerRange != "" {
			chunks = append(chunks, "SELECT * FROM ("+pickerRange+pickerComplete+" UNION ALL SELECT * FROM ("+walk+") AS posting_walk) AS posting_arm")
			continue
		}
		if picker {
			chunks = append(chunks, "SELECT * FROM ("+walk+") AS posting_walk")
			continue
		}
		args = append(args, probeBind...)
		args = append(args, read+1, read)
		chunks = append(chunks, "SELECT * FROM ("+walk+") AS posting_walk WHERE "+probe+">?")
	}
	if len(chunks) == 0 {
		return storedLexemeRankSource{}
	}
	return storedLexemeRankSource{sql: strings.Join(chunks, " UNION ALL "), args: args}
}

// renderImpactPostingRanks is the ranking before every posting carried its
// stored rank (storedRankReady): the live popularity prior over a window of
// the list in stored band order. It renders one rank source per posting arm.
//
// Counting (count) and unbounded reads (prefix 0, used by explicit sorts and
// anchors) read each arm's whole posting list. A page read (prefix > 0) is
// bounded by the page, whatever the catalogue size:
//   - When the arm's gram (or gram range) holds at most
//     storedPostingCompleteRead postings, the page reads all of them and
//     ranks them by exact live score.
//   - A longer list is walked in its stored order (impact band, then tier
//     and key) for a fixed window of admitted titles (the same bound), which
//     is then ranked by exact live score. A range walks the short-prefix
//     list that contains it and probes the range by key.
//
// One bounded probe picks the branch, so the statement shape never depends
// on the data.
func (c *Catalog) renderImpactPostingRanks(arms []storedPostingArm, visible string, visibleArgs []any, prefix int, count bool) storedLexemeRankSource {
	var chunks []string
	var args []any
	ordered := c.orderedJoin()
	for _, arm := range arms {
		name, score := storedPostingRank(arm)
		if arm.coverage {
			name = "CASE p.tier WHEN 0 THEN 2 WHEN 1 THEN 1 ELSE 0 END"
			score = "(CASE p.tier WHEN 0 THEN 1.0 WHEN 1 THEN 0.96 WHEN 2 THEN 0.84 WHEN 3 THEN 0.72 ELSE 0.57 END)+" + liveSearchImpactSQL
		}
		if arm.rootNames {
			name = fmt.Sprintf(storedRootName, name)
		}
		if count {
			// Only these confidence classes are used by the count.
			score = "0.5"
			switch {
			case arm.coverage:
				score = "CASE WHEN p.tier<=2 THEN 1.0 ELSE 0.5 END"
			case arm.tier <= postingNameStart:
				score = "1.0"
			}
		}
		// The posting list drives every read: catalogue rows are looked up
		// by key for each posting, never scanned and matched to postings.
		join, key, kind := ordered+"catalog_titles t ON t.key=p.key", "t.key", "p.kind"
		if count {
			join, key = "", "p.key"
		}
		if arm.franchise {
			if count {
				// Franchise postings address collections. The covering
				// membership table expands them without another title join,
				// probed by each posting's collection, never scanned.
				join = ordered + "catalog_search_franchise_members member ON member.collection_id=p.key"
				key, kind = "member.key", "'movie'"
			} else {
				join = ordered + "catalog_titles t ON t.collection_id=p.key"
				kind = "t.type"
			}
		}
		tailWhere := []string{kind + " IN (" + arm.kinds + ")"}
		if arm.franchise && !count {
			tailWhere = append(tailWhere, franchiseListed)
		}
		var tailArgs []any
		if !count && visible == "" {
			tailWhere = append(tailWhere, "t.adult=0", searchWithoutAlias("t.key"))
		}
		if where, bind := arm.filter.sql(c.substringFunc()); where != "" {
			tailWhere = append(tailWhere, where)
			tailArgs = append(tailArgs, bind...)
		}
		if visible != "" {
			tailWhere = append(tailWhere, visible)
			tailArgs = append(tailArgs, visibleArgs...)
		}
		tailSQL := strings.Join(tailWhere, " AND ")
		columns := "SELECT " + key + " AS key," + name + " AS name_rank," + score + " AS score"
		if count || prefix <= 0 {
			gramPred, gramBind := arm.gramWhere("p")
			args = append(args, gramBind...)
			args = append(args, tailArgs...)
			chunks = append(chunks, "SELECT * FROM ("+columns+" FROM catalog_search_postings p"+join+
				" WHERE "+gramPred+" AND "+tailSQL+") AS posting_range")
			continue
		}
		// A range can match several names for the same title (or
		// franchise). Spend the prefix on distinct admitted keys, so the
		// later merge cannot shrink an otherwise full page.
		group := ""
		if arm.gramEnd != "" {
			group = " GROUP BY 1,2,3,t.popularity"
		}
		probePred, probeBind := arm.gramWhere("c")
		read := max(storedPostingCompleteRead, prefix)
		probe := "(SELECT COUNT(*) FROM (SELECT 1 FROM catalog_search_postings c WHERE " + probePred + " LIMIT ?) AS posting_probe)"

		complete := columns + " FROM (SELECT c.gram,c.key FROM catalog_search_postings c WHERE " + probePred +
			" LIMIT ?) AS posting_hits" + ordered + "catalog_search_postings p ON p.gram=posting_hits.gram AND p.key=posting_hits.key" +
			join + " WHERE " + tailSQL + group + " ORDER BY score DESC,t.popularity DESC,t.key LIMIT ?"
		args = append(args, probeBind...)
		args = append(args, read)
		args = append(args, tailArgs...)
		args = append(args, prefix)
		args = append(args, probeBind...)
		args = append(args, read+1, read)
		chunks = append(chunks, "SELECT * FROM ("+complete+") AS posting_complete WHERE "+probe+"<=?")

		driver := storedPostingDriver(arm)
		if driver == "" {
			continue
		}
		walkWhere := "p.gram=?"
		walkArgs := []any{driver}
		if arm.gramEnd != "" {
			rangePred, rangeBind := arm.gramWhere("x")
			walkWhere += " AND EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=p.key AND " + rangePred + " LIMIT 1 OFFSET 0)"
			walkArgs = append(walkArgs, rangeBind...)
		}
		order := " ORDER BY p.band DESC,p.tier,p.key"
		if arm.franchise {
			order += ",t.key"
		}
		// Read a fixed window in stored order, then rank it by exact live
		// score: titles that share the boundary band (or, in a coverage
		// list, a better tier in a lower band) are ordered by score, not by
		// key, while the read stays bounded by the window.
		walk := "SELECT key,name_rank,score FROM (" + columns + ",t.popularity AS walk_popularity FROM catalog_search_postings p" + join +
			" WHERE " + walkWhere + " AND " + tailSQL + order + " LIMIT ?) AS posting_order ORDER BY score DESC,walk_popularity DESC,key LIMIT ?"
		args = append(args, walkArgs...)
		args = append(args, tailArgs...)
		args = append(args, read, prefix)
		args = append(args, probeBind...)
		args = append(args, read+1, read)
		chunks = append(chunks, "SELECT * FROM ("+walk+") AS posting_walk WHERE "+probe+">?")
	}
	if len(chunks) == 0 {
		return storedLexemeRankSource{}
	}
	return storedLexemeRankSource{sql: strings.Join(chunks, " UNION ALL "), args: args}
}

func (source storedLexemeRankSource) groupTitles() storedLexemeRankSource {
	if source.sql != "" {
		source.sql = "SELECT key,MAX(name_rank) AS name_rank,MAX(score) AS score FROM (" + source.sql + ") AS term_hits GROUP BY key"
	}
	return source
}

func postingPagePrefix(offset, limit int) int {
	if limit <= 0 {
		return 0
	}
	return limit + min(max(0, offset), math.MaxInt-limit-1) + 1
}

func (c *Catalog) markStoredLexiconPending(ctx context.Context) error {
	var pending int
	err := c.metadataReader(ctx).QueryRowContext(ctx, "SELECT pending FROM catalog_search_lexicon_progress WHERE id=1").Scan(&pending)
	if pending != 0 {
		core.SearchPendingFrom(ctx).Mark()
	}
	return err
}
