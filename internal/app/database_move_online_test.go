package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestStartupMoveCleanupPreservesNewCapture(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `INSERT INTO ether_move_capture(id,script,triggers) VALUES(1,'fixture','fixture');
		INSERT INTO ether_move_journal(tbl,k) VALUES('audit_log','7');`); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	oldCleanup, cancel := context.WithCancel(ctx)
	defer cancel()
	move := &databaseMove{dir: dir, log: quietLog(), tracker: startup.NewTracker("test", time.Now), cancelCleanup: cancel}
	status := databaseMoveStatus{Kind: "move", State: "running", Stage: "prepare"}
	if err := move.saveOnlineStart(cfg, "postgresql://localhost/fixture", status); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(oldCleanup.Err(), context.Canceled) {
		t.Fatal("new move did not cancel startup cleanup of the previous destination")
	}
	// The cleanup was queued before an owner accepted this move, when the
	// server had no saved destination. The new move now owns the journal.
	move.cleanEarlierMove(ctx, db, "", false)
	check := func(want int) {
		t.Helper()
		var captured, entries int
		if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM ether_move_capture),
			(SELECT COUNT(*) FROM ether_move_journal WHERE tbl='audit_log' AND k='7')`).Scan(&captured, &entries); err != nil || captured != want || entries != want {
			t.Fatalf("capture=%d journal=%d, want both=%d: %v", captured, entries, want, err)
		}
	}
	check(1)
	move.status.State = "failed"
	move.cleanEarlierMove(ctx, db, "", false)
	check(0)
}

// These tests run a whole server through Serve, with its real listeners,
// and move it from SQLite to PostgreSQL while clients keep calling it and
// every table keeps changing. They need a PostgreSQL server
// (ETHER_TEST_POSTGRES); each uses a schema of its own, dropped afterwards.

type moveHarness struct {
	t      *testing.T
	dir    string
	target string
	port   int
	logs   *syncBuffer
	// token is the owner's console session, made by signIn.
	token string

	mu          sync.Mutex
	constructed int
	// beforeConstruct runs before each App after the first is built.
	beforeConstruct func(n int)
	apps            chan *App
	tune            func(*Options)

	cancel context.CancelFunc
	done   chan error
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func moveTarget(t *testing.T) string {
	t.Helper()
	target, ok := store.NewTestPostgresTarget(t)
	if !ok {
		t.Skip(store.TestPostgresEnv + " is not set")
	}
	// pg_trgm comes from the test server's shared extension schema, as an
	// owner's database reaches it through public (see firstRunSchemaURL).
	if err := store.InstallTestPostgresExtensions(context.Background(), os.Getenv(store.TestPostgresEnv)); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", q.Get("search_path")+",ether_test_extensions")
	u.RawQuery = q.Encode()
	return u.String()
}

func newMoveHarness(t *testing.T, target string) *moveHarness {
	t.Helper()
	h := &moveHarness{t: t, dir: t.TempDir(), target: target, port: freePort(t), logs: &syncBuffer{}, apps: make(chan *App, 8)}
	cfg, err := config.Open(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Plex.Token = "test-owner"
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.Server.Port, c.Server.PortExplicit, c.Server.BindAddress = h.port, true, "127.0.0.1"
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "jellyfin": {Enabled: true, Settings: map[string]any{"discovery": false}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cfg.Close()
	t.Cleanup(func() {
		h.stop()
		if t.Failed() {
			t.Logf("server log:\n%s", h.logs.String())
		}
	})
	return h
}

// start runs Serve on the harness's data folder.
func (h *moveHarness) start() {
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel, h.done = cancel, make(chan error, 1)
	logger := slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	go func() {
		h.done <- serveWithConstructor(ctx, Options{DataDir: h.dir, Logger: logger}, func(ctx context.Context, opts Options) (*App, error) {
			h.mu.Lock()
			n := h.constructed
			h.constructed++
			hook, tune := h.beforeConstruct, h.tune
			h.mu.Unlock()
			if hook != nil && n > 0 {
				hook(n)
			}
			opts.plextvHTTP = &http.Client{Transport: fakePlexTVTransport{}}
			opts.diskUsage = func() (int64, int64, error) { return 1 << 40, 1 << 39, nil }
			opts.fixtureEphemeralFrontendPorts = true
			if tune != nil {
				tune(&opts)
			}
			a, err := New(ctx, opts)
			if err == nil {
				h.apps <- a
			}
			return a, err
		})
	}()
}

func (h *moveHarness) stop() {
	if h.cancel == nil {
		return
	}
	h.cancel()
	select {
	case err := <-h.done:
		if err != nil && !errors.Is(err, context.Canceled) {
			h.t.Errorf("Serve: %v", err)
		}
	case <-time.After(2 * time.Minute):
		h.t.Error("Serve did not stop")
	}
	h.cancel = nil
}

func (h *moveHarness) url(path string) string {
	return fmt.Sprintf("http://127.0.0.1:%d%s", h.port, path)
}

// waitApp waits for the next App and for the server to answer as ready.
func (h *moveHarness) waitApp() *App {
	h.t.Helper()
	var a *App
	select {
	case a = <-h.apps:
	case err := <-h.done:
		h.t.Fatalf("Serve stopped: %v", err)
	}
	for {
		resp, err := http.Get(h.url("/ether/api/startup-status"))
		if err == nil {
			var st struct {
				Ready bool `json:"ready"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&st)
			resp.Body.Close()
			if st.Ready {
				return a
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// signIn creates the owner account as the setup wizard does and then marks
// setup complete, so console calls carry a real owner session. The session
// lives in the database, so it moves to PostgreSQL with everything else.
func (h *moveHarness) signIn(a *App) {
	h.t.Helper()
	req, _ := http.NewRequest("POST", h.url("/ether/api/setup/local"), strings.NewReader(`{"username":"move-owner","password":"move-owner-test-password"}`))
	req.Header.Set("X-Ether-Request", "1")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var auth struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&auth); err != nil || auth.Token == "" {
		h.t.Fatalf("owner setup: %d %v", resp.StatusCode, err)
	}
	h.token = auth.Token
	if err := a.cfg.Update(func(c *config.Config) error { c.SetupComplete = true; return nil }); err != nil {
		h.t.Fatal(err)
	}
	// The Plex owner the clients' X-Plex-Token names; it lives in the
	// database too.
	if err := a.users.SetOwner(context.Background(), plextv.Account{ID: 42, Username: "move-owner"}, "test-owner"); err != nil {
		h.t.Fatal(err)
	}
}

func (h *moveHarness) owner(method, path, body string) (*http.Response, error) {
	req, err := http.NewRequest(method, h.url(path), strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Ether-Admin-Token", h.token)
	req.Header.Set("X-Ether-Request", "1")
	req.Header.Set("Content-Type", "application/json")
	return http.DefaultClient.Do(req)
}

type moveInfo struct {
	Engine string             `json:"engine"`
	Move   databaseMoveStatus `json:"move"`
}

func (h *moveHarness) info() moveInfo {
	h.t.Helper()
	resp, err := h.owner("GET", "/ether/api/database/", "")
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var info moveInfo
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		h.t.Fatalf("database status: %d %s", resp.StatusCode, b)
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		h.t.Fatal(err)
	}
	return info
}

func (h *moveHarness) startMove() {
	h.t.Helper()
	body, _ := json.Marshal(map[string]string{"databaseUrl": h.target})
	resp, err := h.owner("POST", "/ether/api/database/move", string(body))
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		b, _ := io.ReadAll(resp.Body)
		h.t.Fatalf("start move: %d %s", resp.StatusCode, b)
	}
}

// waitMove waits until the move is no longer running.
func (h *moveHarness) waitMove() moveInfo {
	h.t.Helper()
	for {
		info := h.info()
		if info.Move.State != "running" {
			return info
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// clients call the server continuously: Plex, the console API and the
// Jellyfin protocol on its own port. Every answer must be a success.
type moveClients struct {
	stop     chan struct{}
	wg       sync.WaitGroup
	total    atomic.Int64
	mu       sync.Mutex
	failures []string
	slowest  time.Duration
	// slowURL and slowAt are the slowest request's target and start.
	slowURL string
	slowAt  time.Time
}

func startMoveClients(h *moveHarness, jellyfin string) *moveClients {
	c := &moveClients{stop: make(chan struct{})}
	// Every goroutine keeps its connections, so the loop does not use up
	// local ports.
	client := &http.Client{Timeout: 3 * time.Minute, Transport: &http.Transport{MaxIdleConnsPerHost: 8}}
	targets := []struct {
		url     string
		headers map[string]string
	}{
		{h.url("/identity"), nil},
		{h.url("/library/sections"), map[string]string{"X-Plex-Token": "test-owner", "Accept": "application/json"}},
		{h.url("/ether/api/database/"), map[string]string{"X-Ether-Admin-Token": h.token, "X-Ether-Request": "1"}},
		{h.url("/ether/api/health"), nil},
		{"http://" + jellyfin + "/System/Info/Public", nil},
	}
	for i := range 4 {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			for n := i; ; n++ {
				select {
				case <-c.stop:
					return
				default:
				}
				target := targets[n%len(targets)]
				req, _ := http.NewRequest("GET", target.url, nil)
				for k, v := range target.headers {
					req.Header.Set(k, v)
				}
				start := time.Now()
				resp, err := client.Do(req)
				took := time.Since(start)
				c.total.Add(1)
				c.mu.Lock()
				if took > c.slowest {
					c.slowest, c.slowURL, c.slowAt = took, target.url, start
				}
				if err != nil {
					c.failures = append(c.failures, fmt.Sprintf("%s: %v", target.url, err))
				} else if resp.StatusCode >= 300 {
					c.failures = append(c.failures, fmt.Sprintf("%s: %d", target.url, resp.StatusCode))
				}
				c.mu.Unlock()
				if resp != nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}
		}()
	}
	return c
}

func (c *moveClients) halt(t *testing.T) {
	t.Helper()
	close(c.stop)
	c.wg.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.failures) > 0 {
		t.Errorf("%d of %d requests failed, first: %v", len(c.failures), c.total.Load(), c.failures[:min(10, len(c.failures))])
	}
	t.Logf("%d requests, 0 failed; slowest %s (%s, started %s)", c.total.Load(), c.slowest.Round(time.Millisecond), c.slowURL, c.slowAt.Format("15:04:05.000"))
}

// logSwitch logs the server's lines that time a switch, for the pause the
// clients saw: the cutover, the stop and the PostgreSQL server's start.
func logSwitch(t *testing.T, logs string) {
	t.Helper()
	after := false
	for _, line := range strings.Split(logs, "\n") {
		switch {
		case strings.Contains(line, `msg="database move: switched"`), strings.Contains(line, `msg="Ether listening"`),
			strings.Contains(line, `msg="database move: PostgreSQL triggers`), strings.Contains(line, `msg="database move: the ending wrote`),
			strings.Contains(line, `msg="database move: SQLite`), strings.Contains(line, `msg="database move stopped`),
			strings.Contains(line, `msg="Ether is starting`):
		case strings.Contains(line, `msg="database move: copy verified"`):
			after = true
		case after && strings.Contains(line, `msg="startup phase"`):
		default:
			continue
		}
		t.Log(strings.TrimSpace(line))
	}
}

func jellyfinAddress(t *testing.T, a *App) string {
	t.Helper()
	st := a.frontends.control.listeners.status(context.Background(), "jellyfin")
	if len(st.Addresses) == 0 {
		t.Fatalf("Jellyfin has no listener: %+v", st)
	}
	return st.Addresses[0]
}

// tableWriter inserts, updates and deletes rows in every table of the
// server's SQLite database that takes a generated row.
type tableWriter struct {
	db     *sql.DB
	tables []*writerTable
	seq    atomic.Int64
	rounds atomic.Int64
	stop   chan struct{}
	done   chan struct{}
}

type writerColumn struct {
	name, decl     string
	notNull, dflt  bool
	pk             int
	parent, parCol string
}

type writerTable struct {
	name     string
	cols     []writerColumn
	rowidPK  bool
	inserted [][]any // key values of rows this writer inserted, oldest first
	keyCols  []string
	ops      [3]int64 // inserts, updates, deletes that succeeded
}

func newTableWriter(t *testing.T, db *sql.DB) *tableWriter {
	t.Helper()
	ctx := context.Background()
	w := &tableWriter{db: db, stop: make(chan struct{}), done: make(chan struct{})}
	w.seq.Store(1 << 20)
	rows, err := db.QueryContext(ctx, `SELECT name, sql FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	type entry struct{ name, sql string }
	var all []entry
	for rows.Next() {
		var e entry
		var s sql.NullString
		if err := rows.Scan(&e.name, &s); err != nil {
			t.Fatal(err)
		}
		e.sql = s.String
		all = append(all, e)
	}
	rows.Close()
	var virtual []string
	for _, e := range all {
		if strings.HasPrefix(strings.ToUpper(e.sql), "CREATE VIRTUAL TABLE") {
			virtual = append(virtual, e.name)
		}
	}
	for _, e := range all {
		if strings.HasPrefix(e.name, "ether_move") || writerSkips[e.name] || slices.Contains(virtual, e.name) ||
			slices.ContainsFunc(virtual, func(v string) bool { return strings.HasPrefix(e.name, v+"_") }) {
			continue
		}
		wt := &writerTable{name: e.name}
		cols, err := db.QueryContext(ctx, `SELECT name, type, "notnull", dflt_value IS NOT NULL, pk, hidden FROM pragma_table_xinfo(?) ORDER BY cid`, e.name)
		if err != nil {
			t.Fatal(err)
		}
		for cols.Next() {
			var c writerColumn
			var hidden int
			if err := cols.Scan(&c.name, &c.decl, &c.notNull, &c.dflt, &c.pk, &hidden); err != nil {
				t.Fatal(err)
			}
			if hidden == 0 {
				wt.cols = append(wt.cols, c)
			}
		}
		cols.Close()
		fks, err := db.QueryContext(ctx, `SELECT "from", "table", "to" FROM pragma_foreign_key_list(?)`, e.name)
		if err != nil {
			t.Fatal(err)
		}
		for fks.Next() {
			var from, parent string
			var to sql.NullString
			if err := fks.Scan(&from, &parent, &to); err != nil {
				t.Fatal(err)
			}
			for i := range wt.cols {
				if wt.cols[i].name == from {
					wt.cols[i].parent, wt.cols[i].parCol = parent, to.String
				}
			}
		}
		fks.Close()
		pks := 0
		for _, c := range wt.cols {
			if c.pk > 0 {
				pks++
			}
		}
		for _, c := range wt.cols {
			if c.pk > 0 {
				wt.keyCols = append(wt.keyCols, c.name)
				if pks == 1 && strings.EqualFold(c.decl, "INTEGER") && !strings.Contains(strings.ToUpper(e.sql), "WITHOUT ROWID") {
					wt.rowidPK = true
				}
			}
		}
		if len(wt.keyCols) == 0 {
			continue
		}
		sort.SliceStable(wt.keyCols, func(i, j int) bool { return colPK(wt, wt.keyCols[i]) < colPK(wt, wt.keyCols[j]) })
		w.tables = append(w.tables, wt)
	}
	return w
}

// writerSkips are tables whose generated rows Ether itself cannot read:
// livetv_owner_groups.data is the owner's channel groups as a JSON array,
// which the server and PostgreSQL's triggers parse.
var writerSkips = map[string]bool{"livetv_owner_groups": true}

func colPK(t *writerTable, name string) int {
	for _, c := range t.cols {
		if c.name == name {
			return c.pk
		}
	}
	return 0
}

// value is a generated value for c: changed picks the value an update
// writes, small an integer that fits a flag.
func (c writerColumn) value(seq int64, changed, small bool) any {
	decl := strings.ToUpper(c.decl)
	switch {
	case strings.Contains(decl, "BOOL"):
		// A flag holds 0 or 1, in a key too: the other key columns keep
		// generated rows apart.
		if c.pk > 0 {
			return seq & 1
		}
		if changed {
			return int64(0)
		}
		return int64(1)
	case strings.Contains(decl, "TIME") || strings.Contains(decl, "DATE"):
		// Stored as the driver writes a time.
		if changed {
			return time.Unix(seq, 5000).UTC()
		}
		return time.Unix(seq, 0).UTC()
	case strings.Contains(decl, "INT"):
		if small && c.pk == 0 {
			if changed {
				return int64(0)
			}
			return int64(1)
		}
		return seq
	case strings.Contains(decl, "REAL") || strings.Contains(decl, "FLOA") || strings.Contains(decl, "DOUB"):
		if changed {
			return 2.5
		}
		return float64(seq) + 0.5
	case strings.Contains(decl, "BLOB"):
		return []byte{byte(seq), 0, byte(seq >> 8), 0xff}
	default:
		if changed {
			return fmt.Sprintf(`{"u":%d}`, seq)
		}
		return fmt.Sprintf(`{"w":%d}`, seq)
	}
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (w *tableWriter) insert(ctx context.Context, q execer, t *writerTable) error {
	seq := w.seq.Add(1)
	var lastErr error
	for _, small := range []bool{false, true} {
		var names, marks []string
		var args []any
		key := make([]any, len(t.keyCols))
		ok := true
		for _, c := range t.cols {
			if t.rowidPK && c.pk > 0 {
				continue
			}
			if !c.notNull && c.pk == 0 && c.parent == "" {
				continue
			}
			if c.dflt && c.pk == 0 {
				continue
			}
			var v any
			if c.parent != "" {
				col := c.parCol
				if col == "" {
					col = "rowid"
				}
				if err := q.QueryRowContext(ctx, `SELECT `+quoteIdentTest(col)+` FROM `+quoteIdentTest(c.parent)+` ORDER BY rowid DESC LIMIT 1`).Scan(&v); err != nil {
					if !c.notNull && c.pk == 0 {
						continue
					}
					ok = false
					break
				}
			} else {
				v = c.value(seq, false, small)
			}
			names = append(names, quoteIdentTest(c.name))
			marks = append(marks, "?")
			args = append(args, v)
			if c.pk > 0 {
				key[slices.Index(t.keyCols, c.name)] = v
			}
		}
		if !ok {
			return errors.New("no parent row")
		}
		stmt := `INSERT INTO ` + quoteIdentTest(t.name) + ` DEFAULT VALUES`
		if len(names) > 0 {
			stmt = `INSERT INTO ` + quoteIdentTest(t.name) + `(` + strings.Join(names, ",") + `) VALUES(` + strings.Join(marks, ",") + `)`
		}
		res, err := q.ExecContext(ctx, stmt, args...)
		if err != nil {
			lastErr = err
			continue
		}
		if t.rowidPK {
			id, err := res.LastInsertId()
			if err != nil {
				return err
			}
			key[0] = id
		}
		t.inserted = append(t.inserted, key)
		t.ops[0]++
		return nil
	}
	return lastErr
}

func (w *tableWriter) where(t *writerTable) string {
	parts := make([]string, len(t.keyCols))
	for i, c := range t.keyCols {
		parts[i] = quoteIdentTest(c) + "=?"
	}
	return strings.Join(parts, " AND ")
}

func (w *tableWriter) update(ctx context.Context, q execer, t *writerTable) error {
	if len(t.inserted) == 0 {
		return nil
	}
	key := t.inserted[len(t.inserted)-1]
	for _, c := range t.cols {
		if c.pk > 0 || c.parent != "" {
			continue
		}
		for _, small := range []bool{false, true} {
			res, err := q.ExecContext(ctx, `UPDATE `+quoteIdentTest(t.name)+` SET `+quoteIdentTest(c.name)+`=? WHERE `+w.where(t), append([]any{c.value(w.seq.Add(1), true, small)}, key...)...)
			if err != nil {
				continue
			}
			if n, _ := res.RowsAffected(); n > 0 {
				t.ops[1]++
			}
			return nil
		}
	}
	return nil
}

func (w *tableWriter) delete(ctx context.Context, q execer, t *writerTable) error {
	if len(t.inserted) < 3 {
		return nil
	}
	key := t.inserted[0]
	t.inserted = t.inserted[1:]
	res, err := q.ExecContext(ctx, `DELETE FROM `+quoteIdentTest(t.name)+` WHERE `+w.where(t), key...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		t.ops[2]++
	}
	return nil
}

// seed inserts rows rounds times into every table, in one transaction.
func (w *tableWriter) seed(t *testing.T, rounds int) {
	t.Helper()
	ctx := context.Background()
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for range rounds {
		for _, wt := range w.tables {
			if _, err := tx.ExecContext(ctx, `SAVEPOINT w`); err != nil {
				t.Fatal(err)
			}
			if w.insert(ctx, tx, wt) != nil {
				_, _ = tx.ExecContext(ctx, `ROLLBACK TO w`)
			}
			_, _ = tx.ExecContext(ctx, `RELEASE w`)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, wt := range w.tables {
		wt.ops = [3]int64{}
	}
}

// run changes every table in turn, as fast as SQLite takes the writes,
// until halted or the database closes. It writes as background work, like
// a catalogue import running flat out: such a writer outpaces the replay,
// and the move must still reach its switch (it holds background writers
// for its final convergence).
func (w *tableWriter) run() {
	go func() {
		defer close(w.done)
		// halt cancels a write the move holds.
		ctx, cancel := context.WithCancel(store.WithSQLiteBackgroundWriter(context.Background()))
		defer cancel()
		go func() { <-w.stop; cancel() }()
		for {
			for _, t := range w.tables {
				select {
				case <-w.stop:
					return
				default:
				}
				for _, op := range []func(context.Context, execer, *writerTable) error{w.insert, w.update, w.delete} {
					if err := op(ctx, w.db, t); err != nil && strings.Contains(err.Error(), "database is closed") {
						return
					}
				}
				time.Sleep(2 * time.Millisecond)
			}
			w.rounds.Add(1)
		}
	}()
}

func (w *tableWriter) halt() {
	select {
	case <-w.done:
	default:
		close(w.stop)
		<-w.done
	}
}

// summary is how many tables saw each kind of write.
func (w *tableWriter) summary() (tables, inserted, updated, deleted int) {
	for _, t := range w.tables {
		tables++
		if t.ops[0] > 0 {
			inserted++
		}
		if t.ops[1] > 0 {
			updated++
		}
		if t.ops[2] > 0 {
			deleted++
		}
	}
	return
}

func quoteIdentTest(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// compareFrozen checks the frozen SQLite file against the target, table
// by table: row counts and content checksums. Tables the move's ending
// owns (the "owned" list the switch logs) hold PostgreSQL's rows and are
// left out.
func compareFrozen(t *testing.T, dir, target, logs string) int {
	t.Helper()
	ctx := context.Background()
	lite, err := store.OpenSQLiteReader(filepath.Join(dir, "ether.db"), 2)
	if err != nil {
		t.Fatal(err)
	}
	defer lite.Close()
	pg, err := sql.Open(store.PostgresDriverName, target)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	mine, theirs, err := store.MoveChecksums(ctx, lite, pg)
	if err != nil {
		t.Fatal(err)
	}
	owned := map[string]bool{}
	if i := strings.LastIndex(logs, `msg="database move: copy verified"`); i >= 0 {
		line := logs[i:]
		if end := strings.IndexByte(line, '\n'); end >= 0 {
			line = line[:end]
		}
		if _, list, ok := strings.Cut(line, " owned="); ok {
			list, _, _ = strings.Cut(list, " ")
			for _, name := range strings.Split(strings.Trim(list, `"`), ",") {
				owned[name] = name != ""
			}
		}
	}
	var rows int64
	for i := range mine {
		if owned[mine[i].Table] {
			// PostgreSQL's own ending keeps these; shown, not failed.
			if mine[i] != theirs[i] {
				t.Logf("owned %s differs: SQLite %d rows (checksum %x), PostgreSQL %d rows (checksum %x)", mine[i].Table, mine[i].Rows, mine[i].Checksum, theirs[i].Rows, theirs[i].Checksum)
			}
			continue
		}
		if mine[i] != theirs[i] {
			t.Errorf("%s: SQLite %d rows (checksum %x), PostgreSQL %d rows (checksum %x)", mine[i].Table, mine[i].Rows, mine[i].Checksum, theirs[i].Rows, theirs[i].Checksum)
		}
		rows += mine[i].Rows
	}
	t.Logf("%d tables, %d rows: counts and checksums equal", len(mine), rows)
	return len(mine)
}

// A full move while clients call the server and every table changes: no
// request fails, and PostgreSQL ends with exactly the rows SQLite has.
func TestDatabaseMoveOnlineServesThroughout(t *testing.T) {
	target := moveTarget(t)
	h := newMoveHarness(t, target)
	var w *tableWriter
	copied := make(chan struct{})
	var once sync.Once
	h.tune = func(o *Options) {
		o.moveChunkRows = 25
		o.moveAfterChunk = func(ctx context.Context, table string, rows int64) error {
			// The first chunks wait for every table to change at least
			// twice, so the copy runs under writes.
			once.Do(func() {
				for w.rounds.Load() < 2 && ctx.Err() == nil {
					time.Sleep(5 * time.Millisecond)
				}
				close(copied)
			})
			return nil
		}
	}
	compared := make(chan int, 1)
	h.beforeConstruct = func(n int) {
		// Between the cutover and the PostgreSQL server's start.
		if n == 1 {
			w.halt()
			compared <- compareFrozen(t, h.dir, target, h.logs.String())
		}
	}
	h.start()
	a := h.waitApp()
	h.signIn(a)
	w = newTableWriter(t, a.db)
	w.seed(t, 30)
	clients := startMoveClients(h, jellyfinAddress(t, a))
	w.run()
	h.startMove()
	info := h.waitMove()
	select {
	case <-copied:
	default:
		t.Fatalf("the move ended before its first chunk: %+v", info.Move)
	}
	if info.Move.State != "complete" {
		t.Fatalf("move: %+v", info.Move)
	}
	b := h.waitApp()
	if info := h.info(); info.Engine != "postgres" {
		t.Fatalf("engine after the move: %s", info.Engine)
	}
	// Clients keep working on PostgreSQL, the Jellyfin port included.
	if got := jellyfinAddress(t, b); got == "" {
		t.Fatal("no Jellyfin listener after the move")
	}
	// Twenty more client answers on PostgreSQL.
	for after := clients.total.Load() + 20; clients.total.Load() < after; {
		time.Sleep(5 * time.Millisecond)
	}
	clients.halt(t)
	logSwitch(t, h.logs.String())
	tables := <-compared
	all, inserted, updated, deleted := w.summary()
	t.Logf("during the move the writer changed %d tables: inserts in %d, updates in %d, deletes in %d (%d rounds); its writes waited for the move's hold %d times",
		all, inserted, updated, deleted, w.rounds.Load(), store.BackgroundHoldWaits(context.Background(), w.db))
	if inserted == 0 || updated == 0 || deleted == 0 || tables == 0 {
		t.Fatal("the move ran without writes")
	}
	if _, err := os.Stat(filepath.Join(h.dir, databaseMoveTarget)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the move's connection file is still there: %v", err)
	}
	if !strings.Contains(h.logs.String(), "database move: copy verified") {
		t.Fatal("no cutover report in the log")
	}
}

// A server that stops part way through the copy resumes it at its next
// start, from where it stopped.
func TestDatabaseMoveOnlineResumesAfterRestart(t *testing.T) {
	target := moveTarget(t)
	h := newMoveHarness(t, target)
	var chunks atomic.Int64
	stopped := make(chan struct{})
	var once sync.Once
	h.tune = func(o *Options) {
		o.moveChunkRows = 25
		o.moveAfterChunk = func(ctx context.Context, table string, rows int64) error {
			if chunks.Add(1) == 8 {
				once.Do(func() { close(stopped) })
				<-ctx.Done() // the server stops here, as a crash would
				return ctx.Err()
			}
			return nil
		}
	}
	h.start()
	a := h.waitApp()
	h.signIn(a)
	w := newTableWriter(t, a.db)
	w.seed(t, 30)
	h.startMove()
	<-stopped
	h.stop()
	raw, err := os.ReadFile(filepath.Join(h.dir, databaseMoveFile))
	if err != nil {
		t.Fatal(err)
	}
	var st databaseMoveStatus
	if err := json.Unmarshal(raw, &st); err != nil || st.State != "running" || st.Stage != "copy" {
		t.Fatalf("status after the stop: %+v %v", st, err)
	}
	h.mu.Lock()
	h.tune = func(o *Options) { o.moveChunkRows = 25 }
	h.mu.Unlock()
	h.start()
	a = h.waitApp()
	clients := startMoveClients(h, jellyfinAddress(t, a))
	info := h.waitMove()
	if info.Move.State != "complete" {
		t.Fatalf("move: %+v", info.Move)
	}
	serving := h.waitApp()
	clients.halt(t)
	assertPostgresTransferInventory(t, serving.db, "")
	logSwitch(t, h.logs.String())
	if !strings.Contains(h.logs.String(), "database move: resuming the copy") {
		t.Fatal("the move started over instead of resuming")
	}
}

// A move that fails part way leaves the server on SQLite, serving, with
// nothing lost, and the target empty again: a new attempt works.
func TestDatabaseMoveOnlineFailureKeepsSQLite(t *testing.T) {
	target := moveTarget(t)
	h := newMoveHarness(t, target)
	var fail atomic.Bool
	fail.Store(true)
	var chunks atomic.Int64
	h.tune = func(o *Options) {
		o.moveChunkRows = 25
		o.moveAfterChunk = func(ctx context.Context, table string, rows int64) error {
			if fail.Load() && chunks.Add(1) == 6 {
				return errors.New("simulated failure")
			}
			return nil
		}
	}
	h.start()
	a := h.waitApp()
	h.signIn(a)
	w := newTableWriter(t, a.db)
	w.seed(t, 30)
	clients := startMoveClients(h, jellyfinAddress(t, a))
	w.run()
	h.startMove()
	info := h.waitMove()
	if info.Move.State != "failed" || info.Move.Message == "" || info.Engine != "sqlite" {
		t.Fatalf("after the failure: %+v", info)
	}
	// The target is emptied in the background after the failure.
	for {
		if _, err := os.Stat(filepath.Join(h.dir, databaseMoveTarget)); errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	pg, err := sql.Open(store.PostgresDriverName, target)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	if empty, err := store.EmptyEtherSchema(context.Background(), pg); err != nil || !empty {
		t.Fatalf("target after the failure: empty=%v err=%v", empty, err)
	}
	if installed, err := store.MoveCaptureInstalled(context.Background(), a.db); err != nil || installed {
		t.Fatalf("change capture left on SQLite: %v %v", installed, err)
	}
	w.halt()
	_, inserted, _, _ := w.summary()
	if inserted == 0 {
		t.Fatal("no writes during the failed move")
	}
	// Try again into the same database.
	fail.Store(false)
	h.startMove()
	if info := h.waitMove(); info.Move.State != "complete" {
		t.Fatalf("second attempt: %+v", info.Move)
	}
	h.waitApp()
	clients.halt(t)
	logSwitch(t, h.logs.String())
}

// The move copies the finished schema, so it isn't accepted before that.
func TestDatabaseMoveWaitsForAnUpdate(t *testing.T) {
	if waits := moveWaitsFor(store.OnlineUpgradeStatus{Steps: 2, Done: 1}); !strings.Contains(waits, "finishing an update") {
		t.Fatalf("while an update runs the move answers %q", waits)
	}
	if waits := moveWaitsFor(store.OnlineUpgradeStatus{}); waits != "" {
		t.Fatalf("without an update the move answers %q", waits)
	}
}

// The old SQLite file is the way back: complete as it was at the switch, and
// Ether starts on it again after one change in config.json, without
// PostgreSQL. Without the file a server on PostgreSQL goes on.
func TestDatabaseMoveKeepsTheWayBack(t *testing.T) {
	h := newMoveHarness(t, moveTarget(t))
	h.start()
	a := h.waitApp()
	h.signIn(a)
	w := newTableWriter(t, a.db)
	w.seed(t, 30)
	h.startMove()
	if info := h.waitMove(); info.Move.State != "complete" {
		t.Fatalf("move: %+v", info.Move)
	}
	h.waitApp()
	h.stop()
	path := filepath.Join(h.dir, "ether.db")
	atSwitch, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// A day on PostgreSQL doesn't touch the file.
	h.start()
	b := h.waitApp()
	if h.info().Engine != "postgres" {
		t.Fatal("not on PostgreSQL after a restart")
	}
	if err := b.cfg.Update(func(c *config.Config) error { c.Server.FriendlyName = "after"; return nil }); err != nil {
		t.Fatal(err)
	}
	h.stop()
	if after, err := os.Stat(path); err != nil || after.Size() != atSwitch.Size() || !after.ModTime().Equal(atSwitch.ModTime()) {
		t.Fatalf("the SQLite file changed on PostgreSQL: %v, %v", after, err)
	}

	config := filepath.Join(h.dir, "config.json")
	onPostgres, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(onPostgres, &settings); err != nil {
		t.Fatal(err)
	}
	settings["database"] = map[string]any{"driver": "sqlite"}
	back, _ := json.Marshal(settings)
	if err := os.WriteFile(config, back, 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	c := h.waitApp()
	if info := h.info(); info.Engine != "sqlite" { // with the owner's session from before
		t.Fatalf("after the way back: %+v", info)
	}
	var check string
	if err := c.db.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
		t.Fatalf("the old file: %q, %v", check, err)
	}
	for {
		installed, err := store.MoveCaptureInstalled(context.Background(), c.db)
		if err != nil {
			t.Fatal(err)
		}
		if !installed {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := c.db.Exec(`CREATE TABLE way_back(id INTEGER)`); err != nil {
		t.Fatalf("the old file doesn't take writes: %v", err)
	}
	h.stop()

	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(path + suffix)
	}
	if err := os.WriteFile(config, onPostgres, 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.waitApp()
	if h.info().Engine != "postgres" {
		t.Fatal("PostgreSQL doesn't start without the old file")
	}
}
