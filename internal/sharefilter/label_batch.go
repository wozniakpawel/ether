package sharefilter

import "github.com/braedonsaunders/ether/internal/store"

// CollectionLabelBatchSQL builds one label clause over the facts alias.
// tag_keys contains distinct title and show keys. member_keys contains the
// distinct effective collection keys when owner collections are available.
// Each match set lives only for this statement.
func CollectionLabelBatchSQL(d store.Dialect, labels []string, deny, ownerCollections bool) (ctes string, cteArgs []any, predicate string, predicateArgs []any) {
	prefix := "allow_label"
	if deny {
		prefix = "deny_label"
	}
	tagged := prefix + "_tags"
	tagProbe := OwnerTagMatchSQL
	if d == store.SQLite {
		tagProbe = ownerTagProbeSQL
	}
	// A single key keeps PostgreSQL's probe an equality on the tag index key.
	tagMatch, tagArgs := tagProbe([]string{"tag_keys.key"}, labels)
	ctes = tagged + " AS MATERIALIZED (SELECT key FROM tag_keys WHERE " + tagMatch + ")"
	cteArgs = tagArgs
	tags := func(keys, _ []string) (string, []any) {
		return "(" + keys[0] + " IN (SELECT key FROM " + tagged + ") OR " +
			keys[1] + " IN (SELECT key FROM " + tagged + "))", nil
	}

	memberKey := ""
	members := prefix + "_members"
	if ownerCollections {
		memberMatch, memberArgs := batchOwnerCollectionProbeSQL(d, labels)
		ctes += ", " + members + " AS MATERIALIZED (SELECT key FROM member_keys WHERE " + memberMatch + ")"
		cteArgs = append(cteArgs, memberArgs...)
		memberKey = "facts.member_key"
	}
	member := func(_ store.Dialect, key string, _ []string) (string, []any) {
		return "(" + key + " IN (SELECT key FROM " + members + "))", nil
	}
	predicate, predicateArgs = collectionLabelPredicateSQL(d, "facts.name", memberKey, labels, deny, member, tags, "facts.title_key", "facts.show_key")
	return ctes, cteArgs, predicate, predicateArgs
}

func batchOwnerCollectionProbeSQL(d store.Dialect, labels []string) (string, []any) {
	if d == store.SQLite {
		return OwnerCollectionProbeSQL(d, "member_keys.key", labels)
	}
	match, args := collectionMatchSQL(d, "(cs.spec_json::jsonb->>'name')", labels)
	// Keep the spec lookup inside the membership probe. A join can start at
	// the matching specs and visit their unrelated members for each key.
	return `EXISTS (
		SELECT 1 FROM collections_members cm
		WHERE cm.key=member_keys.key AND cm.shared=1 AND EXISTS (
			SELECT 1 FROM collections_specs cs WHERE cs.id=cm.spec_id
			AND cs.owner_user_id=0 AND cs.builtin=0 AND ` + match + ` LIMIT 1 OFFSET 0
		) LIMIT 1 OFFSET 0
	)`, args
}
