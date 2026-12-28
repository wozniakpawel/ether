package sessions

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("sessions_subtitle_intent", 1, `CREATE TABLE sessions_subtitle_intent(viewer_id INTEGER NOT NULL,rating_key INTEGER NOT NULL,revision INTEGER NOT NULL,manual INTEGER NOT NULL,PRIMARY KEY(viewer_id,rating_key));`)
	store.RegisterViewerTable("sessions_subtitle_intent", "sessions_subtitle_intent", "viewer_id", store.ViewerMergeMove, "rating_key")
}

// SubtitleIntent is shared across a viewer's devices, preserving Plex's existing
// per-title manual selection scope. Device-specific choices may conservatively
// suppress automation on another device; they never grant extra download quota.
type SubtitleIntent struct {
	Revision int64
	Manual   bool
}

// SubtitleIntents fences manual changes against publication. The broker and
// adapters must authorize the title and validate selectors BEFORE recording an
// intent. The fence does not replace that authorization or store track choices.
type SubtitleIntents struct{ db *sql.DB }

func NewSubtitleIntents(db *sql.DB) *SubtitleIntents { return &SubtitleIntents{db: db} }

func (s *SubtitleIntents) Record(ctx context.Context, viewer int64, key core.RatingKey, manual bool) error {
	if s == nil || s.db == nil || viewer <= 0 || !key.Valid() {
		return core.ErrNotAvailable
	}
	value := 0
	if manual {
		value = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions_subtitle_intent(viewer_id,rating_key,revision,manual) VALUES(?,?,1,?) ON CONFLICT(viewer_id,rating_key) DO UPDATE SET revision=sessions_subtitle_intent.revision+1,manual=excluded.manual`, viewer, int64(key), value)
	return err
}

// BeginDownload invalidates earlier publication snapshots while preserving the
// last committed choice. A failed or abandoned download has nothing to undo.
func (s *SubtitleIntents) BeginDownload(ctx context.Context, viewer int64, key core.RatingKey) (frontend.CommitSubtitleDownload, error) {
	if s == nil || s.db == nil || viewer <= 0 || !key.Valid() {
		return nil, core.ErrNotAvailable
	}
	var revision int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO sessions_subtitle_intent(viewer_id,rating_key,revision,manual) VALUES(?,?,1,0) ON CONFLICT(viewer_id,rating_key) DO UPDATE SET revision=sessions_subtitle_intent.revision+1 RETURNING revision`, viewer, int64(key)).Scan(&revision)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		result, err := s.db.ExecContext(ctx, `UPDATE sessions_subtitle_intent SET revision=revision+1,manual=1 WHERE viewer_id=? AND rating_key=? AND revision=?`, viewer, int64(key), revision)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n != 1 {
			return core.ErrSourceChanged
		}
		return err
	}, nil
}

func (b *Broker) BeginAuthorizedSubtitleDownload(ctx context.Context, viewer int64, key core.RatingKey) (frontend.CommitSubtitleDownload, error) {
	if b == nil || b.deps.DB == nil {
		return func(context.Context) error { return nil }, nil
	}
	return NewSubtitleIntents(b.deps.DB).BeginDownload(ctx, viewer, key)
}

func (s *SubtitleIntents) Snapshot(ctx context.Context, viewer int64, key core.RatingKey) (SubtitleIntent, error) {
	if s == nil || s.db == nil || viewer <= 0 || !key.Valid() {
		return SubtitleIntent{}, core.ErrNotAvailable
	}
	// Create a stable row so an absent intent is also lockable across nodes.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO sessions_subtitle_intent(viewer_id,rating_key,revision,manual) VALUES(?,?,0,0) ON CONFLICT(viewer_id,rating_key) DO NOTHING`, viewer, int64(key)); err != nil {
		return SubtitleIntent{}, err
	}
	var out SubtitleIntent
	var manual int
	err := s.db.QueryRowContext(ctx, `SELECT revision,manual FROM sessions_subtitle_intent WHERE viewer_id=? AND rating_key=?`, viewer, int64(key)).Scan(&out.Revision, &manual)
	out.Manual = manual != 0
	return out, err
}

// Publish runs a short in-memory source attachment while holding the database
// row lock. No provider/network call or other database query belongs in fn.
// Manual writers wait until publication finishes; older snapshots fail closed.
func (s *SubtitleIntents) Publish(ctx context.Context, viewer int64, key core.RatingKey, expected SubtitleIntent, fn func() error) error {
	if expected.Manual {
		return core.ErrNotAvailable
	}
	return s.PublishListed(ctx, viewer, key, expected, fn)
}

// PublishListed is Publish for a track that is only listed. It never selects
// one, so it is also allowed beside a manual choice, while that is unchanged.
func (s *SubtitleIntents) PublishListed(ctx context.Context, viewer int64, key core.RatingKey, expected SubtitleIntent, fn func() error) error {
	if s == nil || s.db == nil || fn == nil {
		return core.ErrNotAvailable
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// UPDATE takes a row lock on PostgreSQL and the SQLite write lock. Unlike a
	// deferred SELECT this arbitrates manual intent even with concurrent writers.
	result, err := tx.ExecContext(ctx, `UPDATE sessions_subtitle_intent SET revision=revision WHERE viewer_id=? AND rating_key=? AND revision=?`, viewer, int64(key), expected.Revision)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return core.ErrSourceChanged
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = fn(); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordAuthorizedSubtitleIntent is for an adapter that has already authorized
// the viewer/title and validated the selector. This is deliberately not an HTTP
// endpoint. Missing DB keeps legacy fixtures working; automation fails closed
// without its store. Reset-default passes manual=false; explicit off passes true.
func (b *Broker) RecordAuthorizedSubtitleIntent(ctx context.Context, viewer int64, key core.RatingKey, manual bool) error {
	if b == nil || b.deps.DB == nil {
		return nil
	}
	intents := NewSubtitleIntents(b.deps.DB)
	if b.deliveryWrites == nil {
		return intents.Record(ctx, viewer, key, manual)
	}
	// The film goes on with the chosen subtitles. While something else holds the database's
	// only writer the choice waits in memory, where it keeps automatic ones away as well
	// (WithSubtitlePublication).
	b.subtitleIntentMu.Lock()
	defer b.subtitleIntentMu.Unlock()
	name := subtitleIntentKey(viewer, key)
	if _, waits := b.deliveryWrites.Pending(name); !waits {
		if err := intents.Record(store.WithoutSQLiteWriterWait(ctx), viewer, key, manual); !store.IsDatabaseWriteContention(err) {
			return err
		}
	}
	if !b.deliveryWrites.Enqueue(name, func(ctx context.Context) error { return intents.Record(ctx, viewer, key, manual) }) {
		return core.ErrNotAvailable
	}
	return nil
}

func (b *Broker) recordStartSubtitleIntent(ctx context.Context, viewer int64, key core.RatingKey) error {
	if b == nil || b.deps.DB == nil {
		return nil
	}
	if b.deliveryWrites == nil {
		return b.RecordAuthorizedSubtitleIntent(ctx, viewer, key, true)
	}
	if viewer <= 0 || !key.Valid() {
		return core.ErrNotAvailable
	}
	b.subtitleIntentMu.Lock()
	defer b.subtitleIntentMu.Unlock()
	var revision int64
	err := b.deps.DB.QueryRowContext(ctx, `SELECT COALESCE((SELECT revision FROM sessions_subtitle_intent WHERE viewer_id=? AND rating_key=?),0)`, viewer, int64(key)).Scan(&revision)
	if err != nil {
		return err
	}
	if !b.deliveryWrites.Enqueue(subtitleIntentKey(viewer, key), func(ctx context.Context) error {
		// A later explicit track choice takes precedence over a pending start.
		_, err := b.deps.DB.ExecContext(ctx, `INSERT INTO sessions_subtitle_intent(viewer_id,rating_key,revision,manual)
SELECT ?,?,1,1 WHERE COALESCE((SELECT revision FROM sessions_subtitle_intent WHERE viewer_id=? AND rating_key=?),0)=?
ON CONFLICT(viewer_id,rating_key) DO UPDATE SET revision=sessions_subtitle_intent.revision+1,manual=1
WHERE sessions_subtitle_intent.revision=?`, viewer, int64(key), viewer, int64(key), revision, revision)
		return err
	}) {
		return core.ErrNotAvailable
	}
	return nil
}

func subtitleIntentKey(viewer int64, key core.RatingKey) string {
	return "subtitle-intent/" + strconv.FormatInt(viewer, 10) + "/" + key.String()
}

// awaitQueuedSubtitleIntent waits until the choice that a play request carried
// is stored, or the play's own worker would be fenced off by it.
func (b *Broker) awaitQueuedSubtitleIntent(ctx context.Context, viewer int64, key core.RatingKey) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for b.deliveryWrites != nil {
		if _, pending := b.deliveryWrites.Pending(subtitleIntentKey(viewer, key)); !pending {
			return
		}
		select {
		case <-time.After(5 * time.Millisecond):
		case <-ctx.Done():
			return
		}
	}
}

// WithSubtitlePublication fences the same-node queued intent while the
// existing database lock fences committed changes and changes from peers.
func (b *Broker) WithSubtitlePublication(viewer int64, key core.RatingKey, publish func() error) error {
	b.subtitleIntentMu.Lock()
	defer b.subtitleIntentMu.Unlock()
	if b.deliveryWrites != nil {
		if _, pending := b.deliveryWrites.Pending(subtitleIntentKey(viewer, key)); pending {
			return core.ErrSourceChanged
		}
	}
	return publish()
}
