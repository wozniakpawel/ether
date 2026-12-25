package catalog

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// renderPostgresPostingRanks reads what renderRankedPostingRanks reads, row
// for row, in a statement that does not grow with the query: its text
// depends on the media types, franchise search, active filter kinds and
// the viewer's rules.
//
// PostgreSQL plans every execution of a statement with parameters again
// (a generic plan cannot know a page's gram, and costs more), and planning
// grows with the statement: one subquery per arm and per tier took 13 to 16
// ms to plan on an idle server (75 to 150 ms on a loaded one) for a 1 ms
// read. Here the arms are rows of parameter arrays,
// and one LATERAL read of each shape (the whole list, the walk of its
// tiers, a franchise) runs once per arm row. Each arm's filter is data too
// (storedArmFilter), so neither the terms of a query nor its corrections
// add to the statement. Each read is a subquery the planner cannot pull up
// (LIMIT, or OFFSET 0), so every arm row drives its own index range: pulled
// up, a whole-list read joins the arm rows to the posting table instead.
func (c *Catalog) renderPostgresPostingRanks(arms []storedPostingArm, visible string, visibleArgs []any, prefix int, count, picker bool) storedLexemeRankSource {
	type block struct {
		kinds     string
		franchise bool
		arms      []storedPostingArm
	}
	var blocks []*block
	for _, arm := range arms {
		var into *block
		for _, b := range blocks {
			if b.kinds == arm.kinds && b.franchise == arm.franchise {
				into = b
				break
			}
		}
		if into == nil {
			into = &block{kinds: arm.kinds, franchise: arm.franchise}
			blocks = append(blocks, into)
		}
		into.arms = append(into.arms, arm)
	}
	var chunks []string
	var args []any
	for _, b := range blocks {
		sql, bind := c.renderPostgresPostingBlock(b.arms, b.kinds, b.franchise, visible, visibleArgs, prefix, count, picker)
		chunks = append(chunks, sql)
		args = append(args, bind...)
	}
	if len(chunks) == 0 {
		return storedLexemeRankSource{}
	}
	return storedLexemeRankSource{sql: strings.Join(chunks, " UNION ALL "), args: args}
}

// postgresPostingArms is the arms of one block as parameter arrays, and the
// terms filters they name (by number, from 1) as rows of their own.
type postgresPostingArms struct {
	lo, hi, driver, words, own, notGram, infix        []string
	strict, ranged, name, base, tier, coverage, tiers []int64
	yearOp, year, terms, probe                        []int64
	termFilter, termIndex                             []int64
	rangeFilter, rangeTerm                            []int64
	rangeLo, rangeHi                                  []string
	probeFilter, probeTerm, needleFilter, needleTerm  []int64
	needle                                            []string
}

func newPostgresPostingArms(arms []storedPostingArm) *postgresPostingArms {
	a := &postgresPostingArms{}
	filters := map[*storedTermsFilter]int64{}
	for _, arm := range arms {
		lo, hi, strict, ranged := arm.gram, storedExactGramEnd(arm.gram), int64(0), int64(0)
		if arm.gramEnd != "" {
			hi, ranged = arm.gramEnd, 1
			if arm.gramStrict {
				strict = 1
			}
		}
		var tiers int64
		driver := storedPostingDriver(arm)
		if driver != "" {
			for _, tier := range storedPostingTiers(driver) {
				tiers |= 1 << tier
			}
		}
		coverage := int64(0)
		if arm.coverage {
			coverage = 1
		}
		f := arm.filter
		var terms, probe int64
		if f.terms != nil {
			id, ok := filters[f.terms]
			if !ok {
				id = int64(len(filters) + 1)
				filters[f.terms] = id
				for term := range f.terms.terms {
					a.termFilter = append(a.termFilter, id)
					a.termIndex = append(a.termIndex, int64(term))
				}
				for _, r := range f.terms.ranges {
					a.rangeFilter = append(a.rangeFilter, id)
					a.rangeTerm = append(a.rangeTerm, int64(r.term))
					a.rangeLo = append(a.rangeLo, r.lo)
					a.rangeHi = append(a.rangeHi, r.hi)
				}
				seen := map[int]bool{}
				for _, n := range f.terms.needles {
					if !seen[n.term] {
						seen[n.term] = true
						a.probeFilter = append(a.probeFilter, id)
						a.probeTerm = append(a.probeTerm, int64(n.term))
					}
					a.needleFilter = append(a.needleFilter, id)
					a.needleTerm = append(a.needleTerm, int64(n.term))
					a.needle = append(a.needle, n.needle)
				}
			}
			terms = id
			if f.terms.probe {
				probe = 1
			}
		}
		a.lo, a.hi, a.strict, a.ranged = append(a.lo, lo), append(a.hi, hi), append(a.strict, strict), append(a.ranged, ranged)
		a.name = append(a.name, int64(arm.nameRank))
		a.base = append(a.base, int64(storedArmBase(arm)))
		a.tier = append(a.tier, int64(arm.tier))
		a.coverage = append(a.coverage, coverage)
		a.driver, a.tiers = append(a.driver, driver), append(a.tiers, tiers)
		a.words, a.own, a.notGram, a.infix = append(a.words, f.words), append(a.own, f.own), append(a.notGram, f.notGram), append(a.infix, f.infix)
		a.yearOp, a.year = append(a.yearOp, int64(f.yearOp)), append(a.year, int64(f.year))
		a.terms, a.probe = append(a.terms, terms), append(a.probe, probe)
	}
	return a
}

// from is the arm rows.
func (a *postgresPostingArms) from() (string, []any) {
	return `unnest(?::text[],?::text[],?::bigint[],?::bigint[],?::bigint[],?::bigint[],?::bigint[],?::bigint[],?::text[],?::bigint[],` +
			`?::text[],?::text[],?::bigint[],?::bigint[],?::text[],?::text[],?::bigint[],?::bigint[]) ` +
			`AS a(lo,hi,strict,ranged,name_rank,base,tier,coverage,driver,tiers,words,own,year_op,year,not_gram,infix,terms,probe)`,
		[]any{a.lo, a.hi, a.strict, a.ranged, a.name, a.base, a.tier, a.coverage, a.driver, a.tiers,
			a.words, a.own, a.yearOp, a.year, a.notGram, a.infix, a.terms, a.probe}
}

// filter is storedArmFilter.sql over the arm row a, for posting p. Omit
// predicates that are disabled for every arm in the block so PostgreSQL
// doesn't plan their subqueries in each posting branch.
func (a *postgresPostingArms) filter() ([]string, []any) {
	var conditions []string
	hasValue := func(value string) bool { return value != "" }
	nonzero := func(value int64) bool { return value != 0 }
	if slices.ContainsFunc(a.infix, hasValue) {
		conditions = append(conditions, `(a.infix='' OR EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<4 AND strpos(replace(n.words,' ',''),a.infix)>0 LIMIT 1 OFFSET 0))`)
	}
	if slices.ContainsFunc(a.words, hasValue) {
		conditions = append(conditions, `(a.words='' OR EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<4 AND n.words=a.words LIMIT 1 OFFSET 0))`)
	}
	if slices.ContainsFunc(a.own, hasValue) {
		conditions = append(conditions, `(a.own='' OR EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<3 AND strpos(a.own,' '||replace(n.words,' ','')||' ')>0 LIMIT 1 OFFSET 0))`)
	}
	if slices.ContainsFunc(a.yearOp, nonzero) {
		conditions = append(conditions, `(a.year_op=0 OR (a.year_op=`+strconv.Itoa(storedYearEqual)+` AND p.year=a.year) OR (a.year_op=`+strconv.Itoa(storedYearOther)+` AND p.year<>a.year))`)
	}
	if slices.ContainsFunc(a.notGram, hasValue) {
		conditions = append(conditions, `(a.not_gram='' OR NOT EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=p.key AND x.gram=a.not_gram LIMIT 1 OFFSET 0))`)
	}
	if !slices.ContainsFunc(a.terms, nonzero) {
		return conditions, nil
	}
	// Every other term matches one of its gram ranges ...
	sql := `(a.terms=0 OR (NOT EXISTS (SELECT 1 FROM unnest(?::bigint[],?::bigint[]) AS rt(f,term) WHERE rt.f=a.terms AND NOT EXISTS (` +
		`SELECT 1 FROM unnest(?::bigint[],?::bigint[],?::text[],?::text[]) AS rr(f,term,lo,hi) WHERE rr.f=a.terms AND rr.term=rt.term AND ` +
		`EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=p.key AND x.gram>=rr.lo AND x.gram<rr.hi LIMIT 1 OFFSET 0)))`
	args := []any{a.termFilter, a.termIndex, a.rangeFilter, a.rangeTerm, a.rangeLo, a.rangeHi}
	if slices.Contains(a.probe, 1) {
		// ... and, for a name probe, one name holds them all.
		sql += ` AND (a.probe=0 OR EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<4 AND NOT EXISTS (` +
			`SELECT 1 FROM unnest(?::bigint[],?::bigint[]) AS pt(f,term) WHERE pt.f=a.terms AND NOT EXISTS (` +
			`SELECT 1 FROM unnest(?::bigint[],?::bigint[],?::text[]) AS pn(f,term,needle) WHERE pn.f=a.terms AND pn.term=pt.term AND ` +
			`strpos(' '||n.words||' ',pn.needle)>0)) LIMIT 1 OFFSET 0))`
		args = append(args, a.probeFilter, a.probeTerm, a.needleFilter, a.needleTerm, a.needle)
	}
	return append(conditions, sql+"))"), args
}

// postgresArmGram is the arm row's gram range on alias's gram.
func postgresArmGram(alias string) string {
	return alias + ".gram>=a.lo AND " + alias + ".gram<a.hi AND (a.strict=0 OR " + alias + ".gram>a.lo)"
}

func (c *Catalog) renderPostgresPostingBlock(arms []storedPostingArm, kinds string, franchise bool, visible string, visibleArgs []any, prefix int, count, picker bool) (string, []any) {
	rows := newPostgresPostingArms(arms)
	from, args := rows.from()
	filter, filterArgs := rows.filter()
	boundedTitleRead := !franchise && !count && prefix > 0 && !picker
	tail := func(kind string) (string, []any) {
		where := []string{kind + " IN (" + kinds + ")"}
		var bind []any
		if franchise && !count {
			where = append(where, franchiseListed)
		}
		if !count && visible == "" && !boundedTitleRead {
			where = append(where, "t.adult=0", searchWithoutAlias("t.key"))
		}
		where = append(where, filter...)
		bind = append(bind, filterArgs...)
		if boundedTitleRead {
			policy := visible
			if policy == "" {
				policy = "t.adult=0 AND " + searchWithoutAlias("t.key")
			}
			// Each posting has at most one title. Keep the policy in a
			// key probe so the rank walk can use the posting index order
			// and rejected titles do not consume the page prefix.
			where = append(where, "EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=p.key AND ("+policy+") LIMIT 1 OFFSET 0)")
			bind = append(bind, visibleArgs...)
		} else if visible != "" {
			where = append(where, visible)
			bind = append(bind, visibleArgs...)
		}
		return strings.Join(where, " AND "), bind
	}
	name := "CASE WHEN a.coverage=1 THEN CASE p.tier WHEN 0 THEN 2 WHEN 1 THEN 1 ELSE 0 END ELSE a.name_rank END"
	if slices.ContainsFunc(arms, func(arm storedPostingArm) bool { return arm.rootNames }) {
		name = fmt.Sprintf(storedRootName, name) // they share their kinds
	}
	base := "CASE WHEN a.coverage=1 THEN CASE p.tier WHEN 0 THEN 1000 WHEN 1 THEN 960 WHEN 2 THEN 840 WHEN 3 THEN 720 ELSE 570 END ELSE a.base END"
	rank := "p.impact"
	if franchise {
		rank = searchImpactRank("t")
	}
	score := "(" + base + "+" + rank + ")/1000.0"
	if count {
		score = "CASE WHEN a.coverage=1 THEN CASE WHEN p.tier<=2 THEN 1.0 ELSE 0.5 END WHEN a.tier<=" +
			strconv.Itoa(postingNameStart) + " THEN 1.0 ELSE 0.5 END"
	}
	if franchise && count {
		// Each matching posting for a collection has the same members.
		// Take the two count ranks' maxima before walking the member index.
		// The root count takes those same maxima across each member's hits.
		where, bind := tail("'movie'")
		args = append(args, bind...)
		return "SELECT member.key,collections.name_rank,collections.score FROM (" +
			"SELECT r.key,MAX(r.name_rank) AS name_rank,MAX(r.score) AS score FROM " + from +
			" CROSS JOIN LATERAL (SELECT p.key," + name + " AS name_rank," + score + " AS score" +
			" FROM catalog_search_postings p WHERE " + postgresArmGram("p") + " AND " + where + " OFFSET 0) AS r GROUP BY r.key" +
			") AS collections CROSS JOIN LATERAL (SELECT key FROM catalog_search_franchise_members" +
			" WHERE collection_id=collections.key OFFSET 0) AS member", args
	}
	// Rows are looked up per posting by key (OFFSET 0 keeps each lookup a
	// probe): the arm's gram is a parameter of the row, so the planner cannot
	// see how short its range is, and would otherwise join whole tables.
	join, key, kind := " CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=p.key OFFSET 0) AS t", "t.key", "p.kind"
	if count || boundedTitleRead {
		join, key = "", "p.key"
	}
	if franchise {
		join = " CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE collection_id=p.key OFFSET 0) AS t"
		kind = "t.type"
	}
	columns := "SELECT " + key + " AS key," + name + " AS name_rank," + score + " AS score"
	if count || prefix <= 0 {
		where, bind := tail(kind)
		args = append(args, bind...)
		return "SELECT r.key,r.name_rank,r.score FROM " + from + " CROSS JOIN LATERAL (" + columns +
			" FROM catalog_search_postings p" + join + " WHERE " + postgresArmGram("p") + " AND " + where + " OFFSET 0) AS r", args
	}
	if franchise {
		where, bind := tail(kind)
		args = append(args, bind...)
		args = append(args, prefix)
		return "SELECT r.key,r.name_rank,r.score FROM " + from + " CROSS JOIN LATERAL (" + columns +
			" FROM catalog_search_postings p" + join + " WHERE " + postgresArmGram("p") + " AND " + where +
			" GROUP BY 1,2,3 ORDER BY score DESC,key LIMIT ?) AS r", args
	}
	// Retain the bounded probe's posting facts for the complete branch.
	// A longer list still walks the same tiers in stored rank order.
	read := max(storedPostingCompleteRead, prefix)
	where, bind := tail(kind)
	probeRows := "page_postings"
	if picker {
		probeRows = "picker_postings"
	}
	args = append(args, read+1, read)
	args = append(args, bind...)
	args = append(args, prefix, read)
	args = append(args, bind...)
	args = append(args, prefix, prefix)
	return "SELECT r.key,r.name_rank,r.score FROM " + from + " CROSS JOIN LATERAL (WITH " + probeRows + " AS MATERIALIZED (" +
		"SELECT c.key,c.tier,c.impact,c.kind,c.year FROM catalog_search_postings c WHERE " + postgresArmGram("c") +
		" LIMIT ?) SELECT matches.* FROM (SELECT COUNT(*) AS n FROM " + probeRows + ") AS probe CROSS JOIN LATERAL (" +
		"SELECT * FROM (" + columns + " FROM (SELECT * FROM " + probeRows + " WHERE probe.n<=? OFFSET 0) AS p" +
		join + " WHERE " + where + " GROUP BY 1,2,3 ORDER BY score DESC,key LIMIT ?) AS posting_complete" +
		" UNION ALL SELECT * FROM (SELECT w.key,w.name_rank,w.score FROM (SELECT tier FROM generate_series(0," +
		strconv.Itoa(len(storedPostingBase)-1) + ") AS tier WHERE probe.n>? AND a.driver<>'' AND (a.tiers>>tier)&1=1) AS tiers" +
		" CROSS JOIN LATERAL (" + columns + " FROM catalog_search_postings p" + join +
		" WHERE p.gram=a.driver AND p.tier=tiers.tier AND (a.ranged=0 OR EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=p.key AND " +
		postgresArmGram("x") + " LIMIT 1 OFFSET 0)) AND " + where +
		" ORDER BY p.impact DESC,p.key LIMIT ?) AS w ORDER BY w.score DESC,w.key LIMIT ?) AS posting_walk) AS matches) AS r", args
}
