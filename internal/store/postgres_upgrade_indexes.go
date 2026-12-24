package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
)

type deferPostgresIndexesKey struct{}

type upgradeIndex struct {
	name       string
	definition string
	replace    bool
	optional   bool
	// drop removes the index (RegisterPostgresIndexDrop) instead.
	drop bool
}

// deferredPostgresPoll is how often RunDeferredPostgresIndexes looks again at
// a migration it cannot work on yet.
const deferredPostgresPoll = 15 * time.Second

var upgradeIndexDDL = regexp.MustCompile(`(?is)^CREATE INDEX (IF NOT EXISTS )?([a-z_][a-z_0-9]*)\s+ON\s+(.+)$`)
var dropUpgradeIndexDDL = regexp.MustCompile(`(?i)^DROP INDEX IF EXISTS ([a-z_][a-z_0-9]*)$`)

// RegisterPostgresIndexReplacementCheck marks a PostgreSQL migration of
// paired drops and creates for concurrent replacement on a live database.
// Both migration paths retain indexes that ready recognises as current.
func RegisterPostgresIndexReplacementCheck(component string, version int, ready func(context.Context, Querier, string) (bool, error)) {
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		m := &migrations[i]
		if m.component != component || m.version != version {
			continue
		}
		indexes := parseDeferredPostgresIndexes(*m)
		if ready == nil || m.pgIndexReplacementReady != nil || len(indexes) == 0 {
			break
		}
		for _, index := range indexes {
			if !index.replace || index.optional {
				panic("store: conditional PostgreSQL replacement requires paired drops and creates")
			}
		}
		m.pgIndexReplacementReady = ready
		return
	}
	panic("store: invalid conditional PostgreSQL index replacement")
}

// These migrations contain only optional query indexes. PostgreSQL never
// pins them by name, and subsequent schema migrations work without them.
func deferredPostgresIndexes(m migration) []upgradeIndex {
	if m.pgTrigram != nil {
		return []upgradeIndex{*m.pgTrigram}
	}
	if len(m.pgIndexDrops) != 0 {
		drops := make([]upgradeIndex, len(m.pgIndexDrops))
		for i, name := range m.pgIndexDrops {
			drops[i] = upgradeIndex{name: name, drop: true}
		}
		return drops
	}
	if m.pgIndexReplacementReady != nil {
		return parseDeferredPostgresIndexes(m)
	}
	switch m.component {
	case "catalog":
		if m.version != 109 {
			return nil
		}
	case "catalog_client_sort", "catalog_rating_weighted", "catalog_scoped_search", "catalog_latest_movie", "catalog_latest_movie_label", "catalog_discovery_episode_seek",
		"catalog_order_coordinate_seek", "catalog_person_credit_order", "catalog_search_identity",
		"state_completed_home_window", "livetv_home_guide_indexes", "state_playlist_home",
		"plugin_shelf_projection_seek", "plugin_projected_text_seek",
		"debrid_vault_health_index", "pluginitems_viewer_rating_index", "vault_library_indexes", "vault_list_indexes",
		"catalog_rule_rating", "collections_air_window", "collections_schedule_bound":
		if m.version != 1 {
			return nil
		}
	case "catalog_plex_client_cover":
		if m.version != 1 && m.version != 2 {
			return nil
		}
	case "catalog_union_added_order", "plugin_library_browse_order":
		if m.version != 1 && m.version != 2 {
			return nil
		}
	case "local_catalogue_latest", "collections_member_sort", "pluginitems_title_rank_popularity":
		if m.version != 2 {
			return nil
		}
	case "localmedia":
		if m.version != 36 {
			return nil
		}
	case "plugin_shelf_projection_order":
		if m.version != 1 && m.version != 2 && m.version != 3 {
			return nil
		}
	case "pluginitems":
		if m.version != 77 && m.version != 80 {
			return nil
		}
	case "catalog_rating_rank_scale":
		if m.version != 3 {
			return nil
		}
	case "markers_retention":
		if m.version != 4 {
			return nil
		}
	case "stats":
		if m.version != 39 {
			return nil
		}
	case "debrid":
		if m.version != 12 && m.version != 14 && m.version != 15 {
			return nil
		}
	default:
		return nil
	}
	return parseDeferredPostgresIndexes(m)
}

func parseDeferredPostgresIndexes(m migration) []upgradeIndex {
	if m.pgApply != nil || m.pgChunk != nil {
		return nil
	}
	var indexes []upgradeIndex
	replacements := make(map[string]bool)
	for _, statement := range strings.Split(m.sqlFor(Postgres), ";") {
		statement = strings.TrimSpace(statement)
		if statement == "" {
			continue
		}
		if drop := dropUpgradeIndexDDL.FindStringSubmatch(statement); drop != nil {
			replacements[drop[1]] = true
			continue
		}
		match := upgradeIndexDDL.FindStringSubmatch(statement)
		if match == nil {
			return nil
		}
		indexes = append(indexes, upgradeIndex{
			name: match[2], definition: match[3], replace: replacements[match[2]], optional: match[1] != "",
		})
		delete(replacements, match[2])
	}
	if len(replacements) != 0 {
		return nil
	}
	return indexes
}

func applyPostgresIndexReplacements(ctx context.Context, tx *sql.Tx, m migration) error {
	for _, index := range deferredPostgresIndexes(m) {
		ready, err := m.pgIndexReplacementReady(ctx, tx, index.name)
		if err != nil {
			return err
		}
		if ready {
			continue
		}
		// An offline open can finish a replacement interrupted online.
		if _, err := tx.ExecContext(ctx, "DROP INDEX IF EXISTS "+index.name+", "+upgradeIndexName(index.name)+";\n"+
			"CREATE INDEX "+index.name+" ON "+index.definition); err != nil {
			return err
		}
	}
	return nil
}

// firstInOrder moves the migrations that are to be first (RegisterOnlineFirst)
// to the front, each behind those of the components it was registered after, and
// to the end what nobody misses until it is there (OnlineLast), if no other waits
// for it.
func firstInOrder(all []migration) []migration {
	lead := make([]bool, len(all))
	for i, m := range all {
		if !onlineFirst[migrationVersion{m.component, m.version}] {
			continue
		}
		lead[i] = true
		closure := dependencyClosure(m.component)
		for j, before := range all[:i] {
			lead[j] = lead[j] || before.component == m.component || closure[before.component]
		}
	}
	last := make([]bool, len(all))
	for i, m := range all {
		last[i] = !lead[i] && onlinePlace(m.component) == OnlineLast && !slices.ContainsFunc(all, func(other migration) bool {
			return onlinePlace(other.component) != OnlineLast && dependencyClosure(other.component)[m.component]
		})
	}
	out := make([]migration, 0, len(all))
	for _, part := range []func(int) bool{
		func(i int) bool { return lead[i] },
		func(i int) bool { return !lead[i] && !last[i] },
		func(i int) bool { return last[i] },
	} {
		for i, m := range all {
			if part(i) {
				out = append(out, m)
			}
		}
	}
	return out
}

// RunDeferredPostgresIndexes builds indexes after readiness. Temporary names
// allow a previous binary to apply the original migration after interruption.
// Only the short final rename transaction records the migration as applied.
//
// The migrations are finished in their order, after those that are to be first
// (RegisterOnlineFirst) and what they wait for. One that fails is not recorded
// and is tried again for as long as the server runs, after a wait that
// doubles with each failure in a row up to a minute (onlineRetryDelay), and
// none after it starts before it is. Each failure is logged, and
// UpgradeProgress lists the migration (Failed) until it is finished.
func RunDeferredPostgresIndexes(ctx context.Context, primary *sql.DB, gate MigrationGate, log *slog.Logger) {
	// Clients write while these run: chunks give way to them.
	ctx = withOnlineChunks(ctx)
	db := BackgroundDB(primary)
	tally := upgradeTallyOf(primary)
	// An online open leaves out every migration of a chunked component and
	// of the components registered after it, not only the ones with a
	// backfill or an index of their own. A plain migration among them (a
	// trigger change that follows a backfill) is applied here in its turn;
	// it used to be skipped and was never recorded on an upgraded database.
	all := pendingFor(ctx)
	_, chunked := splitPostgresChunkMigrations(all)
	late := make(map[migrationVersion]bool, len(chunked))
	for _, m := range chunked {
		late[migrationVersion{m.component, m.version}] = true
	}
	recorded, recordedErr := recordedMigrations(ctx, db)
	// The open split these the same way (postgres_online_split.go): the
	// split is read from the registry alone.
	splits := postgresSplitPlan(all)
	deferred := func(m migration) ([]upgradeIndex, bool) {
		key := migrationVersion{m.component, m.version}
		indexes := deferredPostgresIndexes(m)
		if len(indexes) == 0 && !late[key] {
			if split, ok := splits[key]; ok {
				return split.indexes, true
			}
		}
		return indexes, len(indexes) != 0 || m.pgChunk != nil || late[key]
	}
	// One read tells the console how many of them this start has to see
	// finished (UpgradeProgress). The work does not depend on it.
	counted := map[migrationVersion]func(){}
	if recordedErr == nil {
		for _, m := range pendingFor(ctx) {
			key := migrationVersion{m.component, m.version}
			if _, ok := deferred(m); ok && !recorded[key] {
				counted[key] = TrackUpgradeWork(primary)
			}
		}
	}
	for _, m := range firstInOrder(all) {
		indexes, ok := deferred(m)
		if !ok {
			continue
		}
		_, split := splits[migrationVersion{m.component, m.version}]
		failures := 0 // of this migration, in a row
		var yields postgresYields
		step := UpgradeStep{Migration: fmt.Sprintf("%s/%d", m.component, m.version), Activity: UpgradeMigration}
		switch {
		case m.pgChunk != nil:
			step.Activity = UpgradeBackfill
		case len(indexes) != 0 && indexes[0].drop:
			step.Activity = UpgradeIndexDrop
		case len(indexes) != 0:
			step.Activity = UpgradeIndex
		}
		tally.step.Store(&step)
		building := func(index upgradeIndex) {
			at := step
			if index.name != "" {
				at.Activity, at.Index = UpgradeIndex, index.name
				if index.drop {
					at.Activity = UpgradeIndexDrop
				}
			}
			tally.step.Store(&at)
		}
		for ctx.Err() == nil {
			wait := deferredPostgresPoll
			var applied bool
			err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=?)`,
				m.component, m.version).Scan(&applied)
			if err == nil && applied {
				break
			}
			if err == nil {
				var held bool
				held, err = tryPostgresIndexBuild(ctx, db, func(conn *sql.Conn) error {
					return finishDeferredPostgresIndexes(ctx, conn, gate, m, indexes, split, yields, building, &tally.pgBuilds)
				})
				// Count the build attempt's outcomes: a lock
				// conflict puts the build off as no failure.
				finished := held && err == nil
				switch {
				case len(indexes) == 0 && m.pgChunk == nil && postgresChunkYielded(ctx, err):
					tally.pgBuilds.passedOver.Add(1)
					wait = yields.rest(m)
					yields.note(m, err)
					wait, err = max(wait, yields.rest(m)), nil
				case postgresLockConflict(err):
					tally.pgBuilds.passedOver.Add(1)
					err = nil
				case !held && err == nil:
					tally.pgBuilds.deferred.Add(1)
				}
				if finished {
					break
				}
			}
			// Another node builds it, this node waits for an older one, or
			// the database is away: look again in a while.
			if err != nil && ctx.Err() == nil {
				// A node that waits for an older one, and a database that is
				// away, say nothing about the migration. A migration that
				// failed waits as failed online work does.
				if !errors.Is(err, ErrMigrationDeferred) && !IsUnavailable(err) {
					failures++
					wait = onlineRetryDelay(failures)
					failed := fmt.Sprintf("%s/%d: %v", m.component, m.version, err)
					tally.failed.Store(&failed)
				}
				log.Warn("store: deferred PostgreSQL migration will retry", "component", m.component, "version", m.version, "err", err, "in", wait)
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		tally.step.Store(nil)
		if ctx.Err() == nil {
			tally.failed.Store(nil)
		}
		if recordedNow := counted[migrationVersion{m.component, m.version}]; recordedNow != nil && ctx.Err() == nil {
			recordedNow()
		}
	}
}

// building, when set, hears each index before it is built or dropped, and
// a zero upgradeIndex once they are. builds, when set, counts the indexes
// built and the builds that failed while ctx was live.
//
// split says m is a split migration (postgres_online_split.go) whose part
// before listening has run: its indexes are what is left. yields is how often the step has
// given way.
func finishDeferredPostgresIndexes(ctx context.Context, conn *sql.Conn, gate MigrationGate, m migration, indexes []upgradeIndex, split bool, yields postgresYields, building func(index upgradeIndex), builds *indexBuildCounts) error {
	var applied bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=?)`,
		m.component, m.version).Scan(&applied); err != nil || applied {
		return err
	}
	if gate != nil {
		if err := gate(ctx, conn, []string{fmt.Sprintf("%s/%d", m.component, m.version)}); err != nil {
			return err
		}
	}
	var built []upgradeIndex
	dropped := false
	for _, index := range indexes {
		if index.drop {
			if building != nil {
				building(index)
			}
			if err := DropPostgresIndex(ctx, conn, index.name); err != nil {
				return err
			}
			dropped = true
			continue
		}
		if m.pgIndexReplacementReady != nil {
			ready, err := m.pgIndexReplacementReady(ctx, conn, index.name)
			if err != nil {
				return err
			}
			if ready {
				continue
			}
		} else if index.optional {
			valid, err := PostgresIndexValid(ctx, conn, index.name)
			if err != nil {
				return err
			}
			if valid {
				continue
			}
		}
		if m.pgTrigram != nil {
			opclass, err := PostgresTrigramClass(ctx, conn)
			if err != nil {
				return err
			}
			if opclass == "" {
				continue
			}
			index.definition = strings.ReplaceAll(index.definition, "%1$s", opclass)
		}
		if building != nil {
			building(index)
		}
		holdCensusIndexBuild(ctx, index.name)
		if err := BuildPostgresIndex(ctx, conn, upgradeIndexName(index.name), index.definition); err != nil {
			if builds != nil && ctx.Err() == nil {
				builds.interrupted.Add(1)
			}
			return err
		}
		if builds != nil {
			builds.built.Add(1)
		}
		built = append(built, index)
	}
	if building != nil && (len(built) != 0 || dropped) {
		building(upgradeIndex{})
	}
	if m.pgChunk != nil {
		if err := runPostgresMigrationChunks(ctx, conn, m); err != nil {
			return err
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if m.pgChunk != nil || split {
		if _, err := tx.ExecContext(ctx, "DELETE FROM schema_migration_progress WHERE component=? AND version=?", m.component, m.version); err != nil {
			return err
		}
	} else if len(indexes) == 0 {
		if _, err := tx.ExecContext(ctx, postgresMigrationReadMode); err != nil {
			return err
		}
		if onlineChunks(ctx) {
			if err := yields.limit(ctx, tx, m); err != nil {
				return err
			}
		}
		if m.pgApply != nil {
			if err := m.pgApply(ctx, tx); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, m.sqlFor(Postgres)); err != nil {
			return err
		}
	}
	for _, index := range built {
		if index.replace || index.optional {
			if _, err := tx.ExecContext(ctx, "DROP INDEX IF EXISTS "+index.name); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "ALTER INDEX "+upgradeIndexName(index.name)+" RENAME TO "+index.name); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(component,version) VALUES(?,?)`, m.component, m.version); err != nil {
		return err
	}
	return tx.Commit()
}

func upgradeIndexName(name string) string {
	return fmt.Sprintf("ether_upgrade_%016x", uint64(LockHash(name)))
}
