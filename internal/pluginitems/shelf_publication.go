package pluginitems

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

const (
	shelfPublicationLifetime = 7 * 24 * time.Hour
	shelfPublicationMaxBytes = 128 << 10
	shelfPublicationMaxRows  = 64
	shelfPublicationMaxItems = 20
)

func init() {
	store.RegisterAfterVersion("plugin_shelf_publications", 1, "pluginitems", 1)
	store.RegisterAfterVersion("plugin_shelf_publications", 1, "viewer_policy", 14)
	store.Register("plugin_shelf_publications", 1, `CREATE TABLE plugin_shelf_publications (
		scope TEXT PRIMARY KEY, viewer_id BIGINT NOT NULL, policy BIGINT NOT NULL, revision BIGINT NOT NULL,
		observed BIGINT NOT NULL, expires BIGINT NOT NULL, digest TEXT NOT NULL, refs TEXT NOT NULL
	);`)
	store.RegisterLocalTable("plugin_shelf_publications")
	store.RegisterViewerTable("plugin_shelf_publications", "plugin_shelf_publications", "viewer_id", store.ViewerMergeDrop)
}

type shelfPublishedItem struct {
	Ref core.ItemRef
	Key core.RatingKey
}

// BrowseShelfPages keeps only catalogue candidate identities. A recovering
// page still runs every current query predicate over those candidates.
func (s *Service) BrowseShelfPages(ctx context.Context, scope string, publish, retainedOnly bool, queries []BrowseQuery) ([]BrowsePage, error) {
	unavailable := func() ([]BrowsePage, error) {
		if retainedOnly {
			return make([]BrowsePage, len(queries)), nil
		}
		return s.BrowseBatch(ctx, queries)
	}
	if scope == "" || len(queries) == 0 || len(queries) > shelfPublicationMaxRows {
		return unavailable()
	}
	viewer := queries[0].ViewerID
	for _, q := range queries {
		if q.ShelfPolicy == nil || viewer <= 0 || q.ViewerID != viewer || q.Limit <= 0 || q.Limit > shelfPublicationMaxItems || !q.NoTotal || q.CheapTotal ||
			q.Cursor != "" || q.Offset != 0 || q.ParentRef != "" || q.MemberRefs != nil || q.Hidden {
			return unavailable()
		}
	}
	readCtx, done, err := s.beginCatalogueReadWithGenreReceipt(ctx, true)
	if err != nil {
		return nil, err
	}
	defer done()
	observed := time.Now().UnixMilli()
	var pages []BrowsePage
	if retainedOnly {
		pages = make([]BrowsePage, len(queries))
		for i, q := range queries {
			col, kind, _, _ := parseBrowseSort(q)
			pages[i].admissionPending = kind != "field" && kind != "last_viewed" && slices.Contains(shelfRatingSorts, col)
		}
	} else {
		readCtx = core.WithHomeWorkPending(readCtx, func() { core.ReportHomeWorkPending(ctx) })
		pages, err = s.BrowseBatch(readCtx, queries)
		if err != nil {
			return nil, err
		}
	}
	pending := retainedOnly || slices.ContainsFunc(pages, func(page BrowsePage) bool { return page.admissionPending })
	if !pending && !publish {
		return pages, nil
	}
	// The current compiled policy also fences local configuration, including
	// install-specific rating treatment, independently of the durable epoch.
	q := queries[0]
	rank := *q.ShelfPolicy
	rank.LibraryPolicy, rank.ScopePolicy, rank.CollectionID = q.Policy, q.ScopePolicy, q.CollectionID
	rank.TitleGenresIndexed, rank.GenresUnknown = s.titleGenresIndexed(readCtx), s.genresUnknownIn(readCtx, rank.Decl.Key)
	program := shelfStaticProgram(store.DialectOf(s.db), rank)
	scopeHash, _ := json.Marshal([]any{scope, program.hash, rank.Viewer.DigitalOnly, rank.Viewer.AllowUpcoming})
	sum := sha256.Sum256(scopeHash)
	scope = hex.EncodeToString(sum[:])
	var policy int64
	if !pending {
		var digest string
		err := s.catalogueReader(readCtx).QueryRowContext(readCtx, `SELECT g.generation,COALESCE(p.digest,'')
			FROM viewer_policy_generation g LEFT JOIN plugin_shelf_publications p
			ON p.scope=? AND p.viewer_id=? AND p.policy=g.generation AND p.expires>? WHERE g.id=1`,
			scope, viewer, observed+(shelfPublicationLifetime/2).Milliseconds()).Scan(&policy, &digest)
		if err == nil {
			s.queueShelfPublication(scope, viewer, policy, s.snapshot(readCtx).revision.data, observed, digest, pages)
		}
		return pages, nil
	}

	var raw string
	err = s.catalogueReader(readCtx).QueryRowContext(readCtx, `SELECT p.refs,g.generation
		FROM plugin_shelf_publications p JOIN viewer_policy_generation g ON g.id=1 AND p.policy=g.generation
		WHERE p.scope=? AND p.viewer_id=? AND p.expires>?`, scope, viewer, observed).Scan(&raw, &policy)
	if err != nil || len(raw) > shelfPublicationMaxBytes {
		return pages, nil
	}
	if retainedOnly {
		// An upgrade can defer an unindexed shelf even when its policy
		// is not building. Saved candidates are still bounded and checked
		// live. After the upgrade, leave ready shelves to the ordinary read.
		index, err := s.shelfIndex(readCtx, q.LibraryID, program)
		if err != nil {
			return pages, err
		}
		if !index.building {
			ready, err := s.catalogueApplied(readCtx, "pluginitems", hiddenIndexVersion)
			if err != nil || ready {
				return pages, err
			}
		}
	}
	var refs [][]shelfPublishedItem
	if json.Unmarshal([]byte(raw), &refs) != nil || len(refs) != len(queries) {
		return pages, nil
	}
	var bounded []BrowseQuery
	var slots []int
	for i, q := range queries {
		if !pages[i].admissionPending || len(refs[i]) == 0 {
			continue
		}
		if len(refs[i]) > q.Limit {
			return pages, nil
		}
		q.shelfRefs = make([]core.ItemRef, 0, len(refs[i]))
		for _, item := range refs[i] {
			ref := item.Ref
			if q.CollectionID > 0 && item.Key.IsPluginPartKey() {
				ref = core.ItemRef(item.Key.String())
			}
			q.shelfRefs = append(q.shelfRefs, ref)
		}
		bounded = append(bounded, q)
		slots = append(slots, i)
	}
	if len(bounded) == 0 {
		return pages, nil
	}
	fallback, err := s.BrowseBatch(readCtx, bounded)
	if err != nil {
		return nil, err
	}
	done()
	if s.snapshot(ctx) == nil {
		if current, err := viewerpolicy.Read(ctx, s.db); err != nil || current != policy {
			return pages, nil
		}
	}
	for n, page := range fallback {
		i := slots[n]
		byKey := make(map[core.RatingKey]core.KindItem, len(page.Items))
		for _, item := range page.Items {
			byKey[item.Key] = item
		}
		for _, saved := range refs[i] {
			if item, ok := byKey[saved.Key]; ok && item.Ref == saved.Ref {
				pages[i].Items = append(pages[i].Items, item)
				pages[i].Retained = true
			}
		}
	}
	return pages, nil
}

func (s *Service) queueShelfPublication(scope string, viewer, policy int64, revision uint64, observed int64, durableDigest string, pages []BrowsePage) {
	refs := make([][]shelfPublishedItem, len(pages))
	for i, page := range pages {
		for _, item := range page.Items {
			refs[i] = append(refs[i], shelfPublishedItem{Ref: item.Ref, Key: item.Key})
		}
	}
	raw, err := json.Marshal(refs)
	if err != nil || len(raw) > shelfPublicationMaxBytes {
		return
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if digest == durableDigest {
		return
	}
	// The random catalogue revision certifies the source snapshot by equality.
	// Only the committed publication can suppress another write of these refs.
	store.SubmitOnlineWork(s.db, "plugin-shelf-publication:"+scope, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		_, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_publications(scope,viewer_id,policy,revision,observed,expires,digest,refs)
			SELECT ?,?,g.generation,r.revision,?,?,?,? FROM viewer_policy_generation g
			JOIN plugin_catalogue_revision r ON r.id=1 AND r.revision=? WHERE g.id=1 AND g.generation=?
			ON CONFLICT(scope) DO UPDATE SET policy=excluded.policy,revision=excluded.revision,
			observed=excluded.observed,expires=excluded.expires,digest=excluded.digest,refs=excluded.refs
			WHERE excluded.policy>plugin_shelf_publications.policy OR (excluded.policy=plugin_shelf_publications.policy AND
			(excluded.revision<>plugin_shelf_publications.revision OR excluded.observed>=plugin_shelf_publications.observed))`,
			scope, viewer, observed, observed+shelfPublicationLifetime.Milliseconds(), digest, string(raw), revision, policy)
		return err == nil, err
	})
}

func (s *Service) PruneShelfPublications(ctx context.Context) (int64, error) {
	now := time.Now().UnixMilli()
	return store.PruneBatchedIfAny(ctx, store.BackgroundDB(s.db), `SELECT 1 FROM plugin_shelf_publications WHERE expires<=?`, []any{now},
		`DELETE FROM plugin_shelf_publications WHERE scope IN (SELECT scope FROM plugin_shelf_publications WHERE expires<=? LIMIT ?)`, now)
}
