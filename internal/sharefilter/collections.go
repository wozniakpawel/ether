package sharefilter

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// OwnerCollectionsAvailable allows the catalogue and safety service to run
// in binaries that omit the collections module.
func OwnerCollectionsAvailable(ctx context.Context, db *sql.DB) (bool, error) {
	var available bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM schema_migrations WHERE component='collections' AND version=3
	)`).Scan(&available)
	return available, err
}

// OwnerCollectionMatchSQL matches only shared members of collections
// created by the owner. keySQL is a trusted SQL expression for a movie or show.
//
// Restricted listings evaluate this once per candidate row (per episode
// and again for its series on an allLeaves page). On SQLite a correlated
// join lets the planner start from collections_specs and parse every owner
// collection's spec_json per row, or scan collections_members when its
// statistics predate the collections (an imported 5k-title list made each
// probe ~0.3 ms: 4 s for one restricted allLeaves page). SQLite instead
// builds the labelled members once per statement, an uncorrelated IN list
// with its own index, and each row is one lookup in it. COALESCE keeps the
// EXISTS result for a NULL key. PostgreSQL keeps the keyed EXISTS probe,
// which it plans from current statistics without a per-row JSON parse.
func OwnerCollectionMatchSQL(d store.Dialect, keySQL string, labels []string) (string, []any) {
	name := "json_extract(cs.spec_json, '$.name')"
	if d == store.Postgres {
		name = "(cs.spec_json::jsonb->>'name')"
	}
	match, args := collectionMatchSQL(d, name, labels)
	if d != store.Postgres {
		return "COALESCE((" + keySQL + ") IN (SELECT cm.key FROM collections_members cm WHERE cm.shared=1" +
			" AND cm.spec_id IN (SELECT cs.id FROM collections_specs cs WHERE cs.owner_user_id=0 AND cs.builtin=0 AND " +
			match + ")),0)", args
	}
	return `EXISTS (
		SELECT 1 FROM collections_members cm JOIN collections_specs cs ON cs.id=cm.spec_id
		WHERE cm.key=` + keySQL + ` AND cm.shared=1
		AND cs.owner_user_id=0 AND cs.builtin=0 AND ` + match + " LIMIT 1 OFFSET 0)", args
}

// OwnerCollectionProbeSQL checks a bounded set of keys, such as one page of
// titles. On SQLite the outer probe seeks memberships by title key. The
// correlated inner probe reads each shared membership's spec by primary key
// and folds its name. The OFFSET keeps SQLite from flattening the EXISTS
// into a join that can start from the specs. Work follows memberships of
// the requested keys, independent of unrelated specs or members.
// RetryLabelProbe retries with the other key index or the unhinted predicate
// if the index is temporarily unavailable.
func OwnerCollectionProbeSQL(d store.Dialect, keySQL string, labels []string) (string, []any) {
	if d == store.Postgres {
		return OwnerCollectionMatchSQL(d, keySQL, labels)
	}
	match, args := collectionMatchSQL(d, "json_extract(cs.spec_json, '$.name')", labels)
	return `EXISTS (
		SELECT 1 FROM collections_members cm` + memberKeyHint + `
		WHERE cm.key=(` + keySQL + `) AND cm.shared=1 AND EXISTS (
			SELECT 1 FROM collections_specs cs NOT INDEXED
			WHERE cs.id=cm.spec_id AND cs.owner_user_id=0 AND cs.builtin=0 AND ` + match + `
			LIMIT 1 OFFSET 0
		) LIMIT 1 OFFSET 0
	)`, args
}

func collectionMatchSQL(d store.Dialect, name string, labels []string) (string, []any) {
	folded := make([]string, len(labels))
	for i, label := range labels {
		folded[i] = strings.ToLower(strings.TrimSpace(label))
	}
	return store.FoldInSQL(d, "TRIM("+name+")", folded)
}

// CollectionLabelPredicateSQL matches labels against TMDB collection names, owner
// tags and, when keySQL is available, owner collections. An allowed label admits
// only a title that carries it: one without a collection name, or whose labels
// nobody on this server uses, stays out. A denied label leaves such a title in.
func CollectionLabelPredicateSQL(d store.Dialect, name, keySQL string, labels []string, deny bool, tagKeys ...string) (string, []any) {
	return collectionLabelPredicateSQL(d, name, keySQL, labels, deny, OwnerCollectionMatchSQL, OwnerTagMatchSQL, tagKeys...)
}

// PostgresBrowseLabels describes the live label inputs to a candidate-first
// browse over catalog_titles t. Bind CTEArgs before PredicateArgs.
type PostgresBrowseLabels struct {
	CTEs          string
	CTEArgs       []any
	TagKeys       string
	MemberKeys    string
	Joins         string
	Predicate     string
	PredicateArgs []any
}

// PostgresBrowseLabelSQL collects the matching tags and shared collection
// members once per statement. Joining distinct keys lets PostgreSQL match
// both the title and its inherited grants without scanning tags or parsing
// collection names for each rejected catalogue candidate.
func PostgresBrowseLabelSQL(labels []string, deny, ownerCollections bool) PostgresBrowseLabels {
	prefix := "allow_label"
	if deny {
		prefix = "deny_label"
	}
	tagged := prefix + "_tags"
	titleTag, showTag := prefix+"_title_tag", prefix+"_show_tag"
	p := PostgresBrowseLabels{
		CTEs:    tagged + " AS MATERIALIZED (SELECT DISTINCT key FROM catalog_owner_tags WHERE tag IN (" + store.Placeholders(len(labels)) + "))",
		TagKeys: tagged,
		Joins: " LEFT JOIN " + tagged + " " + titleTag + " ON " + titleTag + ".key=t.key" +
			" LEFT JOIN " + tagged + " " + showTag + " ON " + showTag + ".key=t.show_key",
	}
	for _, label := range labels {
		p.CTEArgs = append(p.CTEArgs, strings.ToLower(strings.TrimSpace(label)))
	}
	tags := func(_, _ []string) (string, []any) {
		return "(" + titleTag + ".key IS NOT NULL OR " + showTag + ".key IS NOT NULL)", nil
	}
	memberKey := ""
	if ownerCollections {
		members := prefix + "_members"
		p.MemberKeys = members
		match, args := collectionMatchSQL(store.Postgres, "(cs.spec_json::jsonb->>'name')", labels)
		p.CTEs += ", " + members + ` AS MATERIALIZED (
			SELECT DISTINCT cm.key FROM collections_specs cs
			CROSS JOIN LATERAL (SELECT key FROM collections_members WHERE spec_id=cs.id AND shared=1 OFFSET 0) cm
			WHERE cs.owner_user_id=0 AND cs.builtin=0 AND ` + match + `)`
		p.CTEArgs = append(p.CTEArgs, args...)
		p.Joins += " LEFT JOIN " + members + " ON " + members + ".key=CASE WHEN t.show_key<>0 THEN t.show_key ELSE t.key END"
		memberKey = members + ".key"
	}
	member := func(_ store.Dialect, key string, _ []string) (string, []any) {
		return "(" + key + " IS NOT NULL)", nil
	}
	p.Predicate, p.PredicateArgs = collectionLabelPredicateSQL(store.Postgres, "t.collection_name", memberKey,
		labels, deny, member, tags, "t.key", "t.show_key")
	return p
}

// CollectionLabelProbeSQL is CollectionLabelPredicateSQL for a bounded set
// of rows: owner collection membership is probed per key
// (OwnerCollectionProbeSQL).
func CollectionLabelProbeSQL(d store.Dialect, name, keySQL string, labels []string, deny bool, tagKeys ...string) (string, []any) {
	tags := OwnerTagMatchSQL
	if d == store.SQLite {
		tags = ownerTagProbeSQL
	}
	return collectionLabelPredicateSQL(d, name, keySQL, labels, deny, OwnerCollectionProbeSQL, tags, tagKeys...)
}

func collectionLabelPredicateSQL(d store.Dialect, name, keySQL string, labels []string, deny bool, owner func(store.Dialect, string, []string) (string, []any), tags func([]string, []string) (string, []any), tagKeys ...string) (string, []any) {
	match, args := collectionMatchSQL(d, name, labels)
	predicate := "(" + match + ")"
	if deny {
		predicate = "(NOT " + predicate + " OR TRIM(" + name + ")='')"
	}
	if len(tagKeys) > 0 {
		tagMatch, tagArgs := tags(tagKeys, labels)
		predicate = joinLabelPredicate(predicate, tagMatch, deny)
		args = append(args, tagArgs...)
	}
	if keySQL != "" {
		ownerMatch, ownerArgs := owner(d, keySQL, labels)
		predicate = joinLabelPredicate(predicate, ownerMatch, deny)
		args = append(args, ownerArgs...)
	}
	return predicate, args
}

func joinLabelPredicate(predicate, match string, deny bool) string {
	if deny {
		return "(" + predicate + " AND NOT " + match + ")"
	}
	return "(" + predicate + " OR " + match + ")"
}

// OwnerTagMatchSQL probes the owner-tag index.
func OwnerTagMatchSQL(keys []string, labels []string) (string, []any) {
	var args []any
	for _, label := range labels {
		args = append(args, strings.ToLower(strings.TrimSpace(label)))
	}
	where := "ot.tag IN (?" + strings.Repeat(",?", len(labels)-1) + ") AND ot.key IN (" + strings.Join(keys, ",") + ")"
	return "EXISTS (SELECT 1 FROM catalog_owner_tags ot WHERE " + where + " LIMIT 1 OFFSET 0)", args
}

// Probe the primary key with one equality on each column. A correlated IN
// over title and show keys can instead visit every row carrying a popular
// label before finding that neither key matches.
func ownerTagProbeSQL(keys []string, labels []string) (string, []any) {
	var args []any
	var values, probes []string
	for _, label := range labels {
		values = append(values, "(?)")
		args = append(args, strings.ToLower(strings.TrimSpace(label)))
	}
	for _, key := range keys {
		probes = append(probes, "EXISTS (SELECT 1 FROM catalog_owner_tags ot"+tagKeyHint+
			" WHERE ot.key=("+key+") AND ot.tag=label.column1 LIMIT 1 OFFSET 0)")
	}
	return "EXISTS (SELECT 1 FROM (VALUES " + strings.Join(values, ",") + ") label WHERE " +
		strings.Join(probes, " OR ") + " LIMIT 1 OFFSET 0)", args
}

const (
	memberKeyIndex      = "collections_members_title"
	memberKeyMatchIndex = "collections_members_title_match"
	tagKeyIndex         = "sqlite_autoindex_catalog_owner_tags_1"
	memberKeyHint       = " INDEXED BY " + memberKeyIndex
	tagKeyHint          = " INDEXED BY " + tagKeyIndex
)

// RetryLabelProbe retries only when SQLite cannot find a named probe index.
// Each retry preserves the predicate and its bindings. A query can lose more
// than one hint while indexes are being rebuilt.
func RetryLabelProbe[T any](query string, run func(string) (T, error)) (T, error) {
	for {
		result, err := run(query)
		if err == nil {
			return result, nil
		}
		_, missing, ok := strings.Cut(err.Error(), "no such index: ")
		if !ok {
			return result, err
		}
		index, _, _ := strings.Cut(missing, " ")
		index = strings.Trim(index, `"`)
		var next string
		switch index {
		case memberKeyIndex:
			next = strings.ReplaceAll(query, memberKeyHint+"\n", " INDEXED BY "+memberKeyMatchIndex+"\n")
		case memberKeyMatchIndex, tagKeyIndex:
			next = strings.ReplaceAll(query, " INDEXED BY "+index, "")
		}
		if next == "" || next == query {
			return result, err
		}
		query = next
	}
}
