package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/livestat"
	"github.com/braedonsaunders/ether/internal/problems"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	databaseMoveFile     = "database-move-status.json"
	databaseMovePrevious = ".database-move-previous-config"
	// databaseMoveTarget holds an online move's PostgreSQL connection,
	// sealed with the credential key, from the start of the move until the
	// server confirms it runs there or the target has been emptied again.
	databaseMoveTarget = ".database-move-target"
)

type databaseMoveStatus struct {
	Kind    string `json:"kind,omitempty"`
	State   string `json:"state"`
	Stage   string `json:"stage,omitempty"`
	Message string `json:"message,omitempty"`
	// Params fills the message's {placeholders} (a table and row name).
	Params map[string]string `json:"params,omitempty"`
	Tables int               `json:"tables,omitempty"`
	// Cleaned counts text values the copy changed because PostgreSQL
	// cannot store them; Merged counts rows that then equalled another row.
	Cleaned int64 `json:"cleaned,omitempty"`
	Merged  int64 `json:"merged,omitempty"`
	Total   int   `json:"total,omitempty"`
	Rows    int64 `json:"rows,omitempty"`
	// FirstRun marks a switch chosen in the setup wizard, which has no
	// backup stage (see handleDatabaseTransition).
	FirstRun bool `json:"firstRun,omitempty"`
}

// databaseMove is the database change of this data folder: a move from
// SQLite to PostgreSQL, or enabling clustering on PostgreSQL.
//
// A move runs online (store.OnlineMove). The server keeps serving from
// SQLite while the move copies, replays and verifies in its background
// (stages prepare, copy, verify). When the copy is ready the switch
// (stage restart) holds every client at the front door, stops the App,
// cuts over on a pool of its own, points the settings at PostgreSQL and
// starts the next App in the same process, which releases the clients. A
// failure at any point leaves SQLite serving with nothing lost and empties
// the target again.
type databaseMove struct {
	mu       sync.Mutex
	onlineMu sync.Mutex // serializes a serving copy with startup cleanup
	// Guarded by mu. A new request can cancel an unreachable old target's
	// cleanup before the new copy waits for onlineMu.
	cancelCleanup context.CancelFunc
	dir           string
	status        databaseMoveStatus
	tracker       *startup.Tracker
	log           *slog.Logger
	// front holds clients during the switch.
	front *frontDoor
	// switching is the move whose copy is ready: the App stopped for it,
	// and Serve cuts over before the next App starts.
	switching *onlineSwitch
}

type onlineSwitch struct {
	move *store.OnlineMove
	url  string
}

// onlineStage reports whether a move in stage runs in the server's
// background, so a restart resumes it.
func onlineStage(stage string) bool {
	return stage == "prepare" || stage == "copy" || stage == "verify"
}

func (m *databaseMove) snapshot() databaseMoveStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *databaseMove) record(st databaseMoveStatus) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.recordLocked(st)
}

func (m *databaseMove) recordLocked(st databaseMoveStatus) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := atomicfile.Write(filepath.Join(m.dir, databaseMoveFile), raw, 0600); err != nil {
		return err
	}
	m.status = st
	m.publish()
	return nil
}

// The public startup endpoint only shows stages and counters during the
// restart. The outcome and the reason are available through the owner API.
func (m *databaseMove) publish() {
	var work *startup.DatabaseMove
	if m.status.State == "running" {
		work = &startup.DatabaseMove{Kind: m.status.Kind, Stage: m.status.Stage, Tables: m.status.Tables, Total: m.status.Total, Rows: m.status.Rows, FirstRun: m.status.FirstRun}
	}
	m.tracker.SetDatabaseMove(work)
}

func (m *databaseMove) stage(stage string) error {
	st := m.snapshot()
	st.Stage = stage
	return m.record(st)
}

// onlineProgress hears an online move. A new stage is saved, so a restart
// knows where the move was; counters are only published.
func (m *databaseMove) onlineProgress(p store.OnlineMoveProgress) {
	m.mu.Lock()
	m.status.Tables, m.status.Total, m.status.Rows = p.Tables, p.Total, p.Rows
	m.status.Cleaned = max(m.status.Cleaned, p.Cleaned)
	if m.status.State != "running" || m.status.Stage == p.Stage {
		m.publish()
		m.mu.Unlock()
		return
	}
	st := m.status
	st.Stage = p.Stage
	m.mu.Unlock()
	if err := m.record(st); err != nil {
		m.log.Warn("could not save database move progress", "err", err)
	}
}

func (m *databaseMove) recoverInterrupted() error {
	raw, err := os.ReadFile(filepath.Join(m.dir, databaseMoveFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &m.status); err != nil {
		return err
	}
	if m.status.State != "running" {
		return nil
	}
	if m.status.Kind == "move" && onlineStage(m.status.Stage) {
		if _, err := os.Stat(filepath.Join(m.dir, databaseMoveTarget)); err == nil {
			// The server resumes the copy where it stopped once it serves.
			m.publish()
			return nil
		}
	}
	if m.status.Kind == "move" && m.status.Stage == "restart" {
		// The target is emptied again once the server serves from SQLite.
		return m.fail(extend.T("Ether stopped while it switched to PostgreSQL. Try the move again.").Source)
	}
	return m.fail(extend.T("Ether stopped before the change finished. Check the Ether logs before trying again.").Source)
}

func (m *databaseMove) fail(reason string) error {
	return m.failWith(reason, nil)
}

// failWith records a failure whose message has placeholders.
func (m *databaseMove) failWith(reason string, params map[string]string) error {
	st := m.snapshot()
	if st.Stage == "restart" {
		previous, err := os.ReadFile(filepath.Join(m.dir, databaseMovePrevious))
		switch {
		case errors.Is(err, os.ErrNotExist) && st.Kind == "move":
			// The switch stopped before it changed the settings.
		case err != nil:
			return err
		default:
			if err := atomicfile.Write(filepath.Join(m.dir, "config.json"), previous, 0600); err != nil {
				return err
			}
		}
	}
	st.State, st.Message, st.Params = "failed", reason, params
	if err := m.record(st); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(m.dir, databaseMovePrevious))
	return nil
}

func (m *databaseMove) opening() bool {
	if m == nil {
		return false
	}
	st := m.snapshot()
	return st.State == "running" && st.Stage == "restart"
}

func (m *databaseMove) confirm(ctx context.Context, a *App) error {
	if !m.opening() {
		return nil
	}
	st := m.snapshot()
	if !a.dbConfig.IsPostgres() || a.clustered() != (st.Kind == "promote") {
		return errors.New("database switch did not take effect")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := a.db.PingContext(ctx); err != nil {
		return err
	}
	st.State = "complete"
	if err := m.record(st); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(m.dir, databaseMovePrevious))
	if st.Kind == "move" {
		// From here PostgreSQL is the database: nothing may empty it.
		if err := store.ConfirmOnlineMove(ctx, a.db); err != nil {
			m.log.Warn("could not remove the database move's records from PostgreSQL", "err", err)
		}
		_ = os.Remove(filepath.Join(m.dir, databaseMoveTarget))
	}
	return nil
}

// savePrevious keeps the settings a switch replaces, then marks the switch.
// A crash after the settings change undoes it until readiness is recorded.
func (m *databaseMove) savePrevious() error {
	b, err := os.ReadFile(filepath.Join(m.dir, "config.json"))
	if err != nil {
		return err
	}
	if err := atomicfile.Write(filepath.Join(m.dir, databaseMovePrevious), b, 0600); err != nil {
		return err
	}
	return m.stage("restart")
}

// saveOnlineStart publishes the status and encrypted destination together
// to the startup cleanup job. A restart needs both to resume a move.
func (m *databaseMove) saveOnlineStart(cfg *config.Store, url string, st databaseMoveStatus) error {
	sealed, err := cfg.SealField(url, "database-move", "target")
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := atomicfile.Write(filepath.Join(m.dir, databaseMoveTarget), []byte(sealed), 0600); err != nil {
		return err
	}
	if err := m.recordLocked(st); err != nil {
		m.dropTarget()
		return err
	}
	if m.cancelCleanup != nil {
		m.cancelCleanup()
	}
	return nil
}

func (m *databaseMove) readTarget(cfg *config.Store) (string, bool, error) {
	raw, err := os.ReadFile(filepath.Join(m.dir, databaseMoveTarget))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", true, err
	}
	url, _, err := cfg.OpenField(strings.TrimSpace(string(raw)), "database-move", "target")
	return url, true, err
}

func (m *databaseMove) dropTarget() { _ = os.Remove(filepath.Join(m.dir, databaseMoveTarget)) }

// serving runs when a server on SQLite starts serving: it resumes a move a
// restart interrupted, or cleans up after one that failed (the target
// emptied again, SQLite's change capture removed), or removes a change
// capture a restored backup brought back.
func (m *databaseMove) serving(a *App) {
	if a.dbConfig.IsPostgres() || a.db == nil {
		return
	}
	st := m.snapshot()
	url, saved, err := m.readTarget(a.cfg)
	if st.Kind == "move" && st.State == "running" && onlineStage(st.Stage) {
		if err == nil && saved {
			a.background.Start(func(ctx context.Context) { m.runOnline(ctx, a, url) })
			return
		}
		if ferr := m.fail(extend.T("Ether stopped before the change finished. Check the Ether logs before trying again.").Source); ferr != nil {
			m.log.Error("could not save database move failure", "err", ferr)
		}
	}
	if err != nil {
		m.log.Warn("could not read the earlier database move's connection", "err", err)
	}
	a.background.Start(func(ctx context.Context) {
		m.cleanEarlierMove(ctx, a.db, url, saved && err == nil)
	})
}

func (m *databaseMove) cleanEarlierMove(ctx context.Context, db *sql.DB, url string, saved bool) {
	m.onlineMu.Lock()
	defer m.onlineMu.Unlock()
	// The listener opened before this job was queued. A newly accepted move
	// may already own the journal and the saved destination.
	m.mu.Lock()
	if m.status.State == "running" {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	m.cancelCleanup = cancel
	m.mu.Unlock()
	defer func() {
		cancel()
		m.mu.Lock()
		m.cancelCleanup = nil
		m.mu.Unlock()
	}()
	if !saved {
		if err := store.RemoveMoveCapture(ctx, db); err != nil && ctx.Err() == nil {
			m.log.Warn("could not remove an earlier database move's change capture", "err", err)
		}
		return
	}
	if err := store.AbortOnlineMove(ctx, db, url, m.log); err != nil {
		if ctx.Err() == nil {
			m.log.Warn("could not empty the earlier database move's PostgreSQL database; Ether tries again at its next start", "err", err)
		}
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// A new request can save its destination while we finish the old one.
	if m.status.State != "running" {
		m.dropTarget()
	}
}

// runOnline copies, replays and verifies in the server's background, then
// starts the switch. A server that stops meanwhile leaves the move for the
// next start to resume.
func (m *databaseMove) runOnline(ctx context.Context, a *App, url string) {
	m.onlineMu.Lock()
	defer m.onlineMu.Unlock()
	if st := m.snapshot(); st.Kind != "move" || st.State != "running" || !onlineStage(st.Stage) || ctx.Err() != nil {
		return
	}
	err := waitForUpgrade(ctx, a.db)
	var mv *store.OnlineMove
	waiting := false
	defer func() {
		if waiting {
			m.reportWaiting(a, false)
		}
	}()
	if err == nil {
		o := store.OnlineMoveOptions{
			Source: a.db, TargetURL: url, Logger: m.log.With("component", "database-move"),
			Progress: func(p store.OnlineMoveProgress) {
				m.onlineProgress(p)
				if p.Waiting != waiting {
					waiting = p.Waiting
					m.reportWaiting(a, waiting)
				}
			},
			ChunkRows: a.opts.moveChunkRows,
		}
		if hook := a.opts.moveAfterChunk; hook != nil {
			o.AfterChunk = func(table string, rows int64) error { return hook(ctx, table, rows) }
		}
		mv, err = store.OpenOnlineMove(ctx, o)
	}
	if err == nil {
		err = mv.Run(ctx)
	}
	if ctx.Err() != nil {
		if mv != nil {
			mv.Close()
		}
		return
	}
	if err != nil {
		m.log.Error("database move stopped; Ether keeps using SQLite", "err", err)
		var cleanup error
		if mv != nil {
			cleanup = mv.Abort(ctx)
		} else {
			cleanup = store.AbortOnlineMove(ctx, a.db, url, m.log)
		}
		if cleanup == nil {
			m.dropTarget()
		} else {
			m.log.Warn("could not empty the PostgreSQL database after the move stopped; Ether tries again at its next start", "err", cleanup)
		}
		if ferr := m.failWith(clusterconfig.MoveError(err), clusterconfig.MoveErrorParams(err)); ferr != nil {
			m.log.Error("could not save database move failure", "err", ferr)
		}
		return
	}
	// The copy is ready: hold every client, stop this App and switch.
	m.mu.Lock()
	m.switching = &onlineSwitch{move: mv, url: url}
	front := m.front
	m.mu.Unlock()
	if err := m.stage("restart"); err != nil {
		m.log.Warn("could not save database move progress", "err", err)
	}
	if front != nil {
		front.hold()
	}
	select {
	case a.opts.clusterSetup.stop <- struct{}{}:
	default:
	}
}

// reportWaiting opens the owner's problem while the move cannot catch up
// with the database's writes, and resolves it once it can or the move ends.
func (m *databaseMove) reportWaiting(a *App, waiting bool) {
	svc := a.problemsService()
	if svc == nil {
		return
	}
	const subjectID = "database-move"
	ctx := context.WithoutCancel(context.Background())
	if waiting {
		svc.Report(ctx, problems.Occurrence{
			Type:    problems.TypeDatabaseMoveWaiting,
			Subject: problems.Subject{Kind: "database", ID: subjectID, Name: "PostgreSQL"},
			Text:    "The database move waits for writes to slow down",
		})
		return
	}
	svc.Recover(ctx, problems.TypeDatabaseMoveWaiting, subjectID, "The database move caught up")
}

// waitForUpgrade waits until SQLite has no online upgrade work left: the
// move copies the finished schema.
func waitForUpgrade(ctx context.Context, db *sql.DB) error {
	for {
		st := store.OnlineUpgrade(ctx, db)
		if !st.Pending() {
			return nil
		}
		if len(st.Failed) > 0 {
			return fmt.Errorf("%w: %s", store.ErrMoveUpgradePending, strings.Join(st.Failed, "; "))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// switchPending reports whether a move whose copy is ready waits for its
// switch (takeSwitch).
func (m *databaseMove) switchPending() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.switching != nil
}

// takeSwitch returns the move whose copy is ready, once.
func (m *databaseMove) takeSwitch() *onlineSwitch {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	sw := m.switching
	m.switching = nil
	return sw
}

// switchOnline cuts over once the App that served from SQLite has stopped:
// on a pool of its own nothing else writes, the rest of the changes are
// replayed and checked, then the settings point at PostgreSQL. Its work
// does not grow with the library. The next App starts on PostgreSQL and
// confirms the move once it can serve; until then a failure goes back to
// SQLite and empties the target again.
func (m *databaseMove) switchOnline(ctx context.Context, sw *onlineSwitch) error {
	start := time.Now()
	// The App that served from SQLite has stopped, its background work
	// with it; the hold the move took on that work would hold this open.
	sw.move.ReleaseBackgroundWriters()
	// Clients wait through this open, so it does nothing that grows with
	// the library: no statistics seeding, and a migration check still
	// pending stays for the next start on SQLite (the server opens so too).
	lite, _, err := store.OpenWith(ctx, store.Options{DataDir: m.dir, Logger: m.log, DeferPlannerStats: true, DeferMigrationScan: true})
	if err != nil {
		sw.move.Close()
		m.log.Error("database move: could not open SQLite for the switch", "err", err)
		// The next start on SQLite empties the target (databaseMoveTarget).
		return m.fail(clusterconfig.SetupError(err))
	}
	sw.move.UseSource(lite)
	report, err := sw.move.Cutover(ctx)
	if err != nil {
		defer lite.Close()
		m.log.Error("database move: the switch stopped; Ether keeps using SQLite", "err", err)
		if cleanup := sw.move.Abort(ctx); cleanup == nil {
			m.dropTarget()
		} else {
			m.log.Warn("could not empty the PostgreSQL database after the switch stopped; Ether tries again at its next start", "err", cleanup)
		}
		return m.failWith(clusterconfig.MoveError(err), clusterconfig.MoveErrorParams(err))
	}
	// The capture comes off SQLite after the pause, while the server starts
	// on PostgreSQL: nothing else uses the file now.
	go func() {
		if err := sw.move.RemoveSourceCapture(context.WithoutCancel(ctx)); err != nil {
			m.log.Warn("database move: could not remove the change capture from SQLite; Ether removes it at its next start on SQLite", "err", err)
		}
		sw.move.Close()
		lite.Close()
	}()
	var owned []string
	for _, t := range report.Tables {
		if t.Owned {
			owned = append(owned, t.Table)
		}
	}
	m.log.Info("database move: copy verified", "tables", len(report.Tables), "owned", strings.Join(owned, ","), "replayed", report.Replayed,
		"rechecked", report.Rechecked, "statements", report.Statements, "took", time.Since(start).Round(time.Millisecond))
	if err := clusterconfig.SwitchToPostgres(m.dir, sw.url, m.savePrevious); err != nil {
		m.log.Error("database move: could not save the PostgreSQL settings", "err", err)
		return m.fail(clusterconfig.SetupError(err))
	}
	return nil
}

// apply enables clustering on this server's PostgreSQL database once every
// writer has stopped. (A move to PostgreSQL runs online: runOnline and
// switchOnline.)
func (m *databaseMove) apply(ctx context.Context, req clusterconfig.SetupRequest) error {
	if p, err := backup.ReadPending(m.dir); err != nil || p != nil {
		return m.fail(extend.T("Finish or cancel the pending restore before changing databases.").Source)
	}
	if err := clusterconfig.EnableCluster(ctx, m.dir, req.DatabaseURL, m.savePrevious); err != nil {
		m.log.Error("could not enable clustering", "err", err)
		return m.fail(clusterconfig.SetupError(err))
	}
	return nil
}

// moveAvailable also holds during first-run setup: the wizard offers the same
// switch before any library data exists, so a large library never needs a move.
func (a *App) moveAvailable() bool {
	return a.opts.clusterSetup != nil && a.deployment == nil &&
		!a.dbConfig.IsPostgres() && strings.TrimSpace(os.Getenv(config.DatabaseURLEnv)) == "" &&
		!strings.EqualFold(strings.TrimSpace(os.Getenv(config.DatabaseModeEnv)), config.DatabaseModeCluster)
}

func (a *App) promoteAvailable() bool {
	return a.opts.clusterSetup != nil && a.deployment == nil && a.cfg.Get().SetupComplete &&
		a.dbConfig.IsPostgres() && !a.clustered() &&
		!strings.EqualFold(strings.TrimSpace(os.Getenv(config.DatabaseModeEnv)), config.DatabaseModeStandalone)
}

func (a *App) databaseHandler() http.Handler {
	mux := &route.Mux{}
	mux.HandleFunc("GET /{$}", a.databaseOwner(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		var bytes int64
		var size *int64
		if a.dbConfig.IsPostgres() {
			query := `SELECT COALESCE(SUM(pg_total_relation_size(c.oid)),0)::bigint FROM pg_class c
				JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=current_schema() AND c.relkind IN ('r','m')`
			if err := a.db.QueryRowContext(ctx, query).Scan(&bytes); err == nil {
				size = &bytes
			}
		} else if bytes, err := livestat.Size(filepath.Join(a.opts.DataDir, "ether.db")); err == nil {
			size = &bytes
		}
		st := databaseMoveStatus{State: "idle"}
		if s := a.opts.clusterSetup; s != nil && s.move != nil {
			st = s.move.snapshot()
		}
		var envURL string
		envDB := (config.Database{}).Effective(os.Getenv)
		if envDB.IsPostgres() && envDB.URL == a.dbConfig.URL {
			envURL = a.dbConfig.Redacted().URL
		}
		databaseReply(w, 200, map[string]any{
			"engine": a.dbConfig.Driver, "sizeBytes": size, "health": a.databaseHealth().State,
			"environmentUrl": envURL, "moveAvailable": a.moveAvailable(), "promoteAvailable": a.promoteAvailable(),
			"move": st,
		})
	}))
	mux.HandleFunc("POST /check", a.databaseOwner(a.handleDatabaseTransition("check")))
	mux.HandleFunc("POST /move", a.databaseOwner(a.handleDatabaseTransition("move")))
	mux.HandleFunc("POST /promote", a.databaseOwner(a.handleDatabaseTransition("promote")))
	return mux
}

// databaseOwner admits the owner and, until setup is complete, the setup
// wizard: requireAuth already limits setup access to the local network or a
// redeemed setup code, the same access that creates the owner account.
func (a *App) databaseOwner(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		access, _ := admin.RequestAccess(r.Context())
		if !access.Owner && (access.Admins || a.cfg.Get().SetupComplete) {
			databaseReply(w, http.StatusForbidden, map[string]any{"error": map[string]string{"code": "forbidden", "message": "Owner access required"}})
			return
		}
		next(w, r)
	}
}

func databaseReply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func databaseErrorReply(w http.ResponseWriter, status int, code, message string, params map[string]string) {
	body := map[string]any{"code": code, "message": message}
	if len(params) != 0 {
		body["params"] = params
	}
	databaseReply(w, status, map[string]any{"error": body})
}

func (a *App) handleDatabaseTransition(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		fail := func(status int, message string) {
			databaseErrorReply(w, status, "database_move", message, nil)
		}
		allowed := a.moveAvailable()
		if kind == "promote" {
			allowed = a.promoteAvailable()
		}
		if !allowed {
			fail(409, extend.T("This server's database settings do not allow this change.").Source)
			return
		}
		req := clusterconfig.SetupRequest{Mode: kind}
		if kind == "promote" {
			req.DatabaseURL = a.dbConfig.URL
		} else if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&req); err != nil {
			fail(400, extend.T("Check the PostgreSQL connection details and try again.").Source)
			return
		}
		req.Mode = kind
		s := a.opts.clusterSetup
		s.mu.Lock()
		busy := s.checking || s.request != nil || s.move.snapshot().State == "running"
		if !busy {
			s.checking = true
		}
		s.mu.Unlock()
		if busy {
			fail(409, extend.T("A database change is already running.").Source)
			return
		}
		defer func() {
			s.mu.Lock()
			s.checking = false
			s.mu.Unlock()
		}()
		if kind == "move" && a.cfg.Get().SetupComplete {
			if waits := moveWaitsFor(store.OnlineUpgrade(r.Context(), a.db)); waits != "" {
				fail(409, waits)
				return
			}
		}
		cctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		var err error
		if kind == "promote" {
			err = clusterconfig.CheckPromotion(cctx, a.db)
		} else {
			err = clusterconfig.CheckDestination(cctx, req.DatabaseURL)
		}
		cancel()
		if err != nil {
			databaseErrorReply(w, 400, "database_move", clusterconfig.SetupError(err), clusterconfig.SetupErrorParams(err))
			return
		}
		if kind == "check" {
			databaseReply(w, 200, map[string]bool{"ok": true})
			return
		}
		pending, err := backup.ReadPending(a.opts.DataDir)
		if err != nil || pending != nil {
			fail(409, extend.T("Finish or cancel the pending restore before changing databases.").Source)
			return
		}

		if kind == "move" {
			// The move runs in the background while the server keeps
			// serving, so it doesn't wait for streams. It needs no backup
			// first: SQLite stays complete as it was at the switch, nothing
			// writes to it afterwards, and Ether starts on it again
			// (TestDatabaseMoveKeepsTheWayBack).
			// FirstRun: chosen in the setup wizard, before setup finished.
			st := databaseMoveStatus{Kind: kind, State: "running", Stage: "prepare", FirstRun: !a.cfg.Get().SetupComplete}
			if err := s.move.saveOnlineStart(a.cfg, req.DatabaseURL, st); err != nil {
				fail(500, extend.T("Ether could not save the setup request. Check that its data folder is writable and has free space.").Source)
				return
			}
			url := req.DatabaseURL
			if !a.background.Start(func(ctx context.Context) { s.move.runOnline(ctx, a, url) }) {
				// The server is stopping; its next start resumes the move.
				a.log.Info("database move: the server is stopping; the move starts with the next start")
			}
			databaseReply(w, http.StatusAccepted, st)
			return
		}
		drain := &clusterUpdates{a: a}
		if a.nodeDraining() {
			fail(409, extend.T("Resume playback on this server before changing databases.").Source)
			return
		}
		drain.SetDraining(true)
		queued := false
		defer func() {
			if !queued {
				drain.SetDraining(false)
			}
		}()
		if a.activeSessionCount() > 0 {
			fail(409, extend.T("Wait for active streams to finish, then try again.").Source)
			return
		}
		st := databaseMoveStatus{Kind: kind, State: "running", Stage: "backup"}
		if err := s.move.record(st); err != nil {
			fail(500, extend.T("Ether could not save the setup request. Check that its data folder is writable and has free space.").Source)
			return
		}
		accept := func() {
			s.mu.Lock()
			s.request = &req
			s.mu.Unlock()
		}
		if err := a.createDatabaseChangeBackup(r.Context(), accept); err != nil {
			a.log.Warn("database move: automatic backup failed", "err", err)
			message := databaseChangeBackupMessage(err)
			if ferr := s.move.fail(message); ferr != nil {
				a.log.Error("could not save database move failure", "err", ferr)
			}
			fail(500, message)
			return
		}
		queued = true
		databaseReply(w, http.StatusAccepted, st)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		s.stop <- struct{}{}
	}
}

// moveWaitsFor says why a move can't begin while up is unfinished, or is empty.
// The move copies the finished schema, and an update of a large library takes
// hours.
func moveWaitsFor(up store.OnlineUpgradeStatus) string {
	switch {
	case !up.Pending():
		return ""
	case len(up.Failed) > 0:
		return clusterconfig.MoveError(store.ErrMoveUpgradePending)
	}
	return extend.T("Ether is still finishing an update. You can move when it is done.").Source
}

// The backup is independent of the response once database setup accepts it.
func (a *App) createDatabaseChangeBackup(ctx context.Context, accept func()) error {
	_, err := a.backups.CreateForDatabaseChange(ctx, accept)
	return err
}

func databaseChangeBackupMessage(err error) string {
	switch {
	case backup.IsInsufficientSpace(err):
		return extend.T("There is not enough free space for the automatic backup. Free up space on the backup drive and try again.").Source
	case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EROFS), errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.EEXIST):
		return extend.T("Ether cannot write to the backup folder. Check that it exists and that Ether can write to it, then try again.").Source
	case errors.Is(err, context.DeadlineExceeded):
		return extend.T("The automatic backup took too long to finish. Check that the backup drive is responding and try again.").Source
	case errors.Is(err, backup.ErrInProgress):
		return extend.T("Another backup is running. Wait for it to finish, then try again.").Source
	default:
		return extend.T("Ether could not finish the automatic backup. Check the Ether logs for details and try again.").Source
	}
}
