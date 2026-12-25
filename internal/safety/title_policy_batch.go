package safety

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
)

type titlePolicyBatchKey struct{ service *Service }

type titlePolicyBatch struct {
	viewer *core.User
	tags   *titlePolicyTags
	movies labelDecisions
	tv     labelDecisions
	facts  *titlePolicyFacts
}

// titlePolicyFacts are the genres and keywords the catalogue holds now. A
// title a caller brings can be older: recommendations keep theirs for hours.
type titlePolicyFacts struct {
	policy  Policy
	known   map[core.RatingKey]bool
	blocked map[core.RatingKey]bool
	failed  bool
}

// blocks reports a title that carries a genre or keyword of the policy now,
// itself or through its show. Without the stored facts it refuses.
func (f *titlePolicyFacts) blocks(t *core.Title) bool {
	return f != nil && f.known[t.Key] && (f.failed || f.blocked[t.Key] || f.blocked[t.ShowKey])
}

func (f *titlePolicyFacts) covers(titles []core.Title, p Policy) bool {
	if f == nil || !slices.Equal(f.policy.BlockedGenres, p.BlockedGenres) || !slices.Equal(f.policy.BlockedKeywords, p.BlockedKeywords) {
		return false
	}
	for i := range titles {
		if !f.known[titles[i].Key] || titles[i].ShowKey != 0 && !f.known[titles[i].ShowKey] {
			return false
		}
	}
	return true
}

// requestPolicyFacts keeps one request's titles, so its rows read each once.
type requestPolicyFacts struct {
	mu      sync.Mutex
	blocked map[core.RatingKey]bool // false: read, and carries none
}

func (s *Service) readPolicyFacts(ctx context.Context, p Policy, titles []core.Title) *titlePolicyFacts {
	memo := &requestPolicyFacts{blocked: map[core.RatingKey]bool{}}
	if reqmemo.Active(ctx) {
		memo, _ = reqmemo.Do(ctx, fmt.Sprintf("safety:policy-facts:%p:%q:%q", s, p.BlockedGenres, p.BlockedKeywords), func() (*requestPolicyFacts, error) {
			return memo, nil
		})
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	facts := &titlePolicyFacts{policy: p, known: make(map[core.RatingKey]bool, len(titles)), blocked: map[core.RatingKey]bool{}}
	var keys []core.RatingKey
	for i := range titles {
		for _, key := range [...]core.RatingKey{titles[i].Key, titles[i].ShowKey} {
			if key != 0 && !facts.known[key] {
				facts.known[key] = true
				if blocked, read := memo.blocked[key]; !read {
					keys = append(keys, key)
				} else if blocked {
					facts.blocked[key] = true
				}
			}
		}
	}
	for _, list := range [...]struct {
		table, column string
		bans          []string
	}{{"catalog_genres", "genre", p.BlockedGenres}, {"catalog_keywords", "keyword", p.BlockedKeywords}} {
		if len(list.bans) == 0 || len(keys) == 0 {
			continue
		}
		wanted, arg := store.IntegerKeyRows(store.DialectOf(s.db), keys)
		rows, err := s.db.QueryContext(ctx, `WITH wanted(key) AS (`+wanted+`) SELECT f.key,f.`+list.column+` FROM wanted JOIN `+list.table+` f ON f.key=wanted.key`, arg)
		if err != nil {
			facts.failed = true
			return facts
		}
		for rows.Next() {
			var key core.RatingKey
			var value string
			if err = rows.Scan(&key, &value); err != nil {
				break
			}
			if !facts.blocked[key] && blockedValue([]string{value}, list.bans) {
				facts.blocked[key] = true
			}
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			facts.failed = true
			return facts
		}
	}
	if s.pluginAncestors != nil && len(p.BlockedGenres) > 0 {
		plugin := slices.DeleteFunc(slices.Clone(keys), func(key core.RatingKey) bool { return !key.IsPluginKey() })
		if len(plugin) > 0 {
			below, err := s.pluginAncestors(ctx, plugin, p.BlockedGenres)
			if err != nil {
				facts.failed = true
				return facts
			}
			for key := range below {
				facts.blocked[key] = true
			}
		}
	}
	for _, key := range keys {
		memo.blocked[key] = facts.blocked[key]
	}
	return facts
}

// of reports whether the batch was read for u. A viewer is often loaded
// again during a request, so the batch matches on the viewer's id; what it
// read does not depend on anything else of the viewer, and share labels are
// matched against the viewer's filter when they are used (shareLabel).
func (p titlePolicyBatch) of(u *core.User) bool {
	return p.viewer != nil && u != nil && (p.viewer == u || p.viewer.ID == u.ID)
}

type titlePolicyTags struct {
	source OwnerTagSource
	tags   map[core.RatingKey][]string
	known  map[core.RatingKey]bool
}

func (p *titlePolicyTags) OwnerTagsOf(key, showKey core.RatingKey) ([]string, bool) {
	if !p.known[key] || !p.known[showKey] {
		return p.source.OwnerTagsOf(key, showKey)
	}
	if p.tags == nil {
		return nil, false
	}
	return append(slices.Clone(p.tags[key]), p.tags[showKey]...), true
}

type labelFacts struct {
	key, parent core.RatingKey
	name        string
}

type labelDecisions struct {
	allowLabels, denyLabels []string
	known                   map[labelFacts]bool
	complete                bool
}

func isTVLabel(t *core.Title) bool {
	return t.Type == core.TypeShow || t.Type == core.TypeSeason || t.Type == core.TypeEpisode
}

func (p titlePolicyBatch) shareLabel(t *core.Title, f compiledFilter) (bool, bool) {
	r := p.movies
	if isTVLabel(t) {
		r = p.tv
	}
	if !slices.Equal(r.allowLabels, f.allowLabels) || !slices.Equal(r.denyLabels, f.denyLabels) {
		return false, false
	}
	value, known := r.known[labelFacts{t.Key, t.ShowKey, t.CollectionName}]
	return value, known
}

func (p titlePolicyBatch) covers(titles []core.Title, tags bool, share compiledShare) bool {
	for i := range titles {
		title := &titles[i]
		if tags && (p.tags == nil || p.tags.tags == nil || !p.tags.known[title.Key] || !p.tags.known[title.ShowKey]) {
			return false
		}
		filter := share.movies
		if isTVLabel(title) {
			filter = share.tv
		}
		if len(filter.allowLabels)+len(filter.denyLabels) > 0 {
			decisions := p.movies
			if isTVLabel(title) {
				decisions = p.tv
			}
			if _, ok := p.shareLabel(title, filter); !ok || !decisions.complete {
				return false
			}
		}
	}
	return true
}

// PrepareTitlePolicy batches owner tags, Plex share label predicates and, for
// a viewer with blocked genres or keywords, the stored ones for the candidate
// window. Ratings and all other checks use the original title facts and
// viewer policy.
func (s *Service) PrepareTitlePolicy(ctx context.Context, u *core.User, titles []core.Title) context.Context {
	if u == nil || len(titles) == 0 {
		return ctx
	}
	policy := s.ForUser(u)
	if s.ownerTags == nil && len(policy.BlockedGenres)+len(policy.BlockedKeywords) == 0 {
		return ctx
	}
	share := s.compiledFor(u)
	tags := len(policy.AllowedTags)+len(policy.ExcludedTags) != 0
	if previous, ok := ctx.Value(titlePolicyBatchKey{s}).(titlePolicyBatch); ok && previous.of(u) && previous.covers(titles, tags, share) &&
		(len(policy.BlockedGenres)+len(policy.BlockedKeywords) == 0 || previous.facts.covers(titles, policy)) {
		return ctx
	}
	batch := titlePolicyBatch{viewer: u}
	if len(policy.BlockedGenres)+len(policy.BlockedKeywords) != 0 {
		batch.facts = s.readPolicyFacts(ctx, policy, titles)
	}
	if tags && s.ownerTags != nil {
		if reader, ok := s.ownerTags.(interface {
			OwnerTagsMany(context.Context, []core.RatingKey) (map[core.RatingKey][]string, error)
		}); ok {
			known := map[core.RatingKey]bool{0: true}
			var keys []core.RatingKey
			for _, t := range titles {
				for _, key := range [...]core.RatingKey{t.Key, t.ShowKey} {
					if !known[key] {
						known[key] = true
						keys = append(keys, key)
					}
				}
			}
			tags, err := reader.OwnerTagsMany(ctx, keys)
			if err != nil {
				tags = nil
			}
			batch.tags = &titlePolicyTags{s.ownerTags, tags, known}
		}
	}
	if s.ownerTags != nil && len(share.movies.allowLabels)+len(share.movies.denyLabels)+len(share.tv.allowLabels)+len(share.tv.denyLabels) != 0 {
		var movies, tv []labelFacts
		for i := range titles {
			t := &titles[i]
			facts := labelFacts{t.Key, t.ShowKey, t.CollectionName}
			if isTVLabel(t) {
				tv = append(tv, facts)
			} else {
				movies = append(movies, facts)
			}
			if t.ShowKey != 0 && t.ShowKey != t.Key {
				// A season or episode is checked with its show, and a show
				// has no collection of its own.
				tv = append(tv, labelFacts{key: t.ShowKey})
			}
		}
		batch.movies = s.readLabelDecisions(ctx, share.movies, movies)
		batch.tv = s.readLabelDecisions(ctx, share.tv, tv)
	}
	return context.WithValue(ctx, titlePolicyBatchKey{s}, batch)
}

// requestLabelDecisions keeps one request's label verdicts per share
// filter, so the page's sections, rows and admission checks read each title
// once rather than once per caller.
type requestLabelDecisions struct {
	mu    sync.Mutex
	known map[labelFacts]bool
}

func (s *Service) readLabelDecisions(ctx context.Context, f compiledFilter, titles []labelFacts) labelDecisions {
	if len(titles) == 0 || len(f.allowLabels)+len(f.denyLabels) == 0 {
		return labelDecisions{}
	}
	result := labelDecisions{allowLabels: f.allowLabels, denyLabels: f.denyLabels, known: make(map[labelFacts]bool, len(titles))}
	var memo *requestLabelDecisions
	if reqmemo.Active(ctx) {
		key := fmt.Sprintf("safety:label-decisions:%p:%t:%q:%q", s, s.ownerCollectionLabels, f.allowLabels, f.denyLabels)
		memo, _ = reqmemo.Do(ctx, key, func() (*requestLabelDecisions, error) {
			return &requestLabelDecisions{known: make(map[labelFacts]bool)}, nil
		})
	}
	var missing []labelFacts
	seen := make(map[labelFacts]bool, len(titles))
	if memo != nil {
		memo.mu.Lock()
		defer memo.mu.Unlock()
	}
	for _, facts := range titles {
		if seen[facts] {
			continue
		}
		seen[facts] = true
		if memo != nil {
			if passes, ok := memo.known[facts]; ok {
				result.known[facts] = passes
				continue
			}
		}
		missing = append(missing, facts)
	}
	result.complete = true
	if len(missing) == 0 {
		return result
	}
	read, err := s.queryLabelDecisions(ctx, f, missing)
	if err != nil {
		for _, facts := range missing {
			result.known[facts] = false
		}
		result.complete = false
		return result
	}
	for _, facts := range missing {
		passes, ok := read[facts]
		if !ok {
			continue
		}
		result.known[facts] = passes
		if memo != nil && len(memo.known) < 1<<14 {
			memo.known[facts] = passes
		}
	}
	return result
}

// labelBatchQuery keeps the JSON decoding and the live probes in one statement.
// Sibling episodes may have different names or direct tags but use the same
// show tag and collection key. Probe those keys once per label clause.
func (s *Service) labelBatchQuery(f compiledFilter, facts []labelFacts) (string, []any) {
	input := make([][3]any, 0, len(facts))
	tagKeys := make(map[core.RatingKey]struct{}, len(facts))
	memberKeys := make(map[core.RatingKey]struct{})
	for _, fact := range facts {
		input = append(input, [3]any{fact.name, int64(fact.key), int64(fact.parent)})
		tagKeys[fact.key] = struct{}{}
		tagKeys[fact.parent] = struct{}{}
		if s.ownerCollectionLabels {
			key := fact.parent
			if key == 0 {
				key = fact.key
			}
			memberKeys[key] = struct{}{}
		}
	}
	encodedFacts, _ := json.Marshal(input)
	encodedTags, _ := json.Marshal(slices.Sorted(maps.Keys(tagKeys)))
	args := []any{string(encodedFacts), string(encodedTags)}

	dialect := store.DialectOf(s.db)
	query := "WITH facts(name,title_key,show_key) AS ("
	keySource := `SELECT CAST(value AS BIGINT) FROM json_each(?)`
	if dialect == store.Postgres {
		query += `SELECT value->>0,CAST(value->>1 AS BIGINT),CAST(value->>2 AS BIGINT) FROM json_array_elements(CAST(? AS JSON))`
		keySource = `SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))`
	} else {
		query += `SELECT json_extract(value,'$[0]'),CAST(json_extract(value,'$[1]') AS BIGINT),CAST(json_extract(value,'$[2]') AS BIGINT) FROM json_each(?)`
	}
	query += `), requested AS MATERIALIZED (
		SELECT name, title_key, show_key, COALESCE(NULLIF(show_key,0),title_key) AS member_key FROM facts
	), tag_keys(key) AS (` + keySource + ")"
	if s.ownerCollectionLabels {
		query += ", member_keys(key) AS (" + keySource + ")"
		encodedMembers, _ := json.Marshal(slices.Sorted(maps.Keys(memberKeys)))
		args = append(args, string(encodedMembers))
	}
	var predicates []string
	var predicateArgs []any
	for _, part := range []struct {
		labels []string
		deny   bool
	}{{f.allowLabels, false}, {f.denyLabels, true}} {
		if len(part.labels) == 0 {
			continue
		}
		ctes, binds, predicate, predicateBinds := sharefilter.CollectionLabelBatchSQL(dialect, part.labels, part.deny, s.ownerCollectionLabels)
		query += ", " + ctes
		args = append(args, binds...)
		predicates = append(predicates, predicate)
		predicateArgs = append(predicateArgs, predicateBinds...)
	}
	args = append(args, predicateArgs...)
	query += " SELECT name,title_key,show_key," + strings.Join(predicates, " AND ") + " FROM requested facts"
	return query, args
}

func (s *Service) queryLabelDecisions(ctx context.Context, f compiledFilter, facts []labelFacts) (map[labelFacts]bool, error) {
	query, args := s.labelBatchQuery(f, facts)
	rows, err := sharefilter.RetryLabelProbe(query, func(query string) (*sql.Rows, error) {
		return s.db.QueryContext(ctx, query, args...)
	})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[labelFacts]bool, len(facts))
	for rows.Next() {
		var fact labelFacts
		var passes bool
		if err := rows.Scan(&fact.name, &fact.key, &fact.parent, &passes); err != nil {
			return nil, err
		}
		out[fact] = passes
	}
	return out, rows.Err()
}
