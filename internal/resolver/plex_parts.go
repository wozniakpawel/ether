package resolver

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/store"
)

// Live and complete indexer answers publish their exact, normalized IDs
// before exposing the answer to detail readers. Availability observation is
// asynchronous and intentionally skips some otherwise selectable releases.
//
// Releases stay out of the search cache and pre-play offers until this
// succeeds (#1730). Most answers repeat releases that are already published,
// so it reads first and takes the writer only for the new ones. The write
// goes ahead of background chunks and can wait up to partsPublishWait.
func (s *Service) publishSearchParts(ctx context.Context, key core.RatingKey, results []core.Release) bool {
	if err := s.tryPublishSearchParts(ctx, key, results); err != nil {
		s.log.Warn("publish search release Parts", "err", err)
		return false
	}
	return true
}

// publishPlayParts is publishSearchParts for a play that has gone on without
// waiting: it tries again until the database takes the write.
func (s *Service) publishPlayParts(ctx context.Context, key core.RatingKey, results []core.Release) bool {
	for waiting := false; ; {
		err := s.tryPublishSearchParts(ctx, key, results)
		if err == nil {
			return true
		}
		if ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) && !store.IsDatabaseWriteContention(err) {
			s.log.Warn("publish search release Parts", "err", err)
			return false
		}
		if !waiting {
			waiting = true
			s.log.Info("the copies of a play wait for the database", "copies", len(results), "err", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

func (s *Service) tryPublishSearchParts(ctx context.Context, key core.RatingKey, results []core.Release) error {
	if s.db == nil || !key.Valid() || len(results) == 0 {
		return nil
	}
	ids := make([]string, 0, len(results))
	for _, release := range results {
		if !isNativeLocalFile(release) {
			ids = append(ids, release.ID)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, partsPublishWait)
	defer cancel()
	missing, err := partids.Unpublished(ctx, s.db, key, ids)
	if err == nil && len(missing) > 0 {
		err = partids.Publish(store.WithSQLiteWriterTurn(ctx), s.db, key, missing)
	}
	return err
}

// partsPublishWait bounds a Parts publish. A foreground writer goes ahead
// of the next background catalogue chunk, which holds the writer for a few
// tens of milliseconds, so no normal run comes near it: it is reached only
// when another process holds the database or the disk stalls.
const partsPublishWait = 10 * time.Second

func init() {
	const component = "resolver_plex_parts"
	store.RegisterAfter(component, "resolver", "plex_release_parts")
	// Publishing every pinned, chosen and played release is proportional to
	// the library, so it runs after the server listens, in chunks.
	backfill := store.BackfillPending(component + "_backfill")
	partids.RegisterPublishBackfill(component+"_backfill", component, 1, []partids.Source{
		{Table: "resolver_pins", Order: "rating_key", Key: "r.rating_key", Release: "r.release_id", Where: "r.release_id<>''"},
		{Table: "resolver_viewer_choices", Order: "user_id,rating_key", Key: "r.rating_key", Release: "r.release_id",
			Where: "r.scope='title' AND r.release_id<>''"},
		{Table: "resolver_history", Order: "id", Key: "r.rating_key", Release: "r.release_id", Where: "r.release_id<>'' AND r.rating_key>0"},
	})
	sqlite, postgres := backfill, backfill+`
	CREATE FUNCTION resolver_publish_plex_part() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		INSERT INTO plex_release_parts(rating_key,release_id) VALUES(NEW.rating_key,NEW.release_id)
			ON CONFLICT(rating_key,release_id) DO NOTHING;
		RETURN NEW;
	END; $$;`
	for _, table := range []string{"resolver_pins", "resolver_viewer_choices", "resolver_history"} {
		when := "NEW.release_id<>'' AND NEW.rating_key>0"
		if table == "resolver_viewer_choices" {
			when += " AND NEW.scope='title'"
		}
		sqlite += `
		CREATE TRIGGER ` + table + `_plex_part_insert AFTER INSERT ON ` + table + `
			WHEN ` + when + ` BEGIN
				INSERT INTO plex_release_parts(rating_key,release_id) VALUES(NEW.rating_key,NEW.release_id)
					ON CONFLICT(rating_key,release_id) DO NOTHING;
			END;
		CREATE TRIGGER ` + table + `_plex_part_update AFTER UPDATE OF rating_key,release_id ON ` + table + `
			WHEN ` + when + ` AND (NEW.rating_key<>OLD.rating_key OR NEW.release_id<>OLD.release_id) BEGIN
				INSERT INTO plex_release_parts(rating_key,release_id) VALUES(NEW.rating_key,NEW.release_id)
					ON CONFLICT(rating_key,release_id) DO NOTHING;
			END;`
		postgres += `
		CREATE TRIGGER ` + table + `_plex_part_insert AFTER INSERT ON ` + table + `
			FOR EACH ROW WHEN (` + when + `) EXECUTE FUNCTION resolver_publish_plex_part();
		CREATE TRIGGER ` + table + `_plex_part_update AFTER UPDATE OF rating_key,release_id ON ` + table + `
			FOR EACH ROW WHEN (` + when + ` AND (NEW.rating_key<>OLD.rating_key OR NEW.release_id<>OLD.release_id))
			EXECUTE FUNCTION resolver_publish_plex_part();`
	}
	store.Register(component, 1, sqlite)
	store.RegisterDialect(component, 1, store.Postgres, postgres)
}
