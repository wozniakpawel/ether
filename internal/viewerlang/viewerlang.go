// Package viewerlang keeps the language each viewer reads titles and
// descriptions in. A viewer without a row follows the server's language.
package viewerlang

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/text/language"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("viewer_language", "auth")
	store.Register("viewer_language", 1, `CREATE TABLE viewer_metadata_language (
		user_id BIGINT PRIMARY KEY REFERENCES auth_users(id) ON DELETE CASCADE,
		language TEXT NOT NULL
	);`)
	store.RegisterViewerTable("viewer_language", "viewer_metadata_language", "user_id", store.ViewerMergeMove)
}

// ErrLanguage reports a value that is not a language tag.
var ErrLanguage = errors.New("not a language")

// reloadAfter bounds how long a choice saved on another node, or removed with
// its viewer, can go unnoticed.
const reloadAfter = 15 * time.Second

// Store reads the choices from memory: every page a viewer opens asks for one.
// The database is read outside the lock, by one caller at a time. Pages that
// arrive meanwhile use the choices from the read before.
type Store struct {
	db     *sql.DB
	server func() string
	gen    atomic.Uint64
	query  func(context.Context) (map[int64]string, error) // read; tests replace it

	mu       sync.Mutex
	choices  map[int64]string
	readAt   time.Time // when the last read ended
	reading  bool      // a caller is reading the database
	sequence uint64    // reads begun
	applied  uint64    // the read the choices are from
	changed  func()
	bus      *clusterbus.Invalidator
}

// New returns a store. server is the catalogue language; a viewer who chose
// that same language needs no translation.
func New(db *sql.DB, server func() string) *Store {
	s := &Store{db: db, server: server}
	s.query = s.read
	return s
}

// OnChange registers a callback for a changed set of choices.
func (s *Store) OnChange(fn func()) {
	s.mu.Lock()
	s.changed = fn
	s.mu.Unlock()
}

// SetBus connects the nodes of a cluster: a choice saved on one of them is
// read by the others at once, where it changes the pages and reaches
// OnChange, instead of when they next look. Nil disconnects.
func (s *Store) SetBus(bus clusterbus.Bus) {
	if s == nil {
		return
	}
	iv := clusterbus.NewInvalidator(bus, "viewer_metadata_language", nil, func(ctx context.Context, _ []string, _ bool) {
		s.reload(ctx)
	})
	s.mu.Lock()
	old := s.bus
	s.bus = iv
	s.mu.Unlock()
	old.Close()
}

// Generation changes when a viewer's choice does.
func (s *Store) Generation() uint64 {
	if s == nil {
		return 0
	}
	return s.gen.Load()
}

// Normalize returns the canonical tag ("pl-PL"), or "" for the server default.
func Normalize(tag string) (string, error) {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return "", nil
	}
	if len(tag) > 35 {
		return "", ErrLanguage
	}
	parsed, err := language.Raw.Parse(tag)
	if err != nil || parsed.IsRoot() {
		return "", ErrLanguage
	}
	return parsed.String(), nil
}

// Choice is the saved setting: "" while the viewer follows the server.
func (s *Store) Choice(ctx context.Context, viewer int64) (string, error) {
	var tag string
	err := s.db.QueryRowContext(ctx, `SELECT language FROM viewer_metadata_language WHERE user_id=?`, viewer).Scan(&tag)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return tag, err
}

// Set saves a choice; "" returns the viewer to the server's language.
func (s *Store) Set(ctx context.Context, viewer int64, tag string) (string, error) {
	tag, err := Normalize(tag)
	if err != nil {
		return "", err
	}
	if tag == "" {
		_, err = s.db.ExecContext(ctx, `DELETE FROM viewer_metadata_language WHERE user_id=?`, viewer)
	} else {
		_, err = s.db.ExecContext(ctx, `INSERT INTO viewer_metadata_language(user_id,language) VALUES(?,?)
			ON CONFLICT(user_id) DO UPDATE SET language=excluded.language`, viewer, tag)
	}
	if err != nil {
		return "", err
	}
	s.reload(ctx)
	s.mu.Lock()
	bus := s.bus
	s.mu.Unlock()
	bus.Notify("")
	return tag, nil
}

// Language is the language to translate a viewer's titles into, or "" when
// the stored text already is what they read.
func (s *Store) Language(ctx context.Context, viewer int64) string {
	if s == nil || viewer <= 0 {
		return ""
	}
	return s.other(s.load(ctx)[viewer])
}

// Languages lists every language some viewer needs beyond the server's.
func (s *Store) Languages(ctx context.Context) []string {
	if s == nil {
		return nil
	}
	return s.others(s.load(ctx))
}

// ReadLanguages is Languages read from the database now, and it reports a
// read that failed. It is for the caller that removes what no viewer reads:
// the choices in memory may be older than a choice saved on another node, and
// are empty after a failed read, which is not nobody.
func (s *Store) ReadLanguages(ctx context.Context) ([]string, error) {
	if s == nil {
		return nil, errors.New("viewerlang: no store")
	}
	choices, err := s.query(ctx)
	if err != nil {
		return nil, err
	}
	return s.others(choices), nil
}

func (s *Store) others(choices map[int64]string) []string {
	var out []string
	for _, tag := range choices {
		if tag = s.other(tag); tag != "" && !slices.Contains(out, tag) {
			out = append(out, tag)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Store) other(tag string) string {
	if s.server != nil && strings.EqualFold(tag, strings.TrimSpace(s.server())) {
		return ""
	}
	return tag
}

// load returns the current choices. When they are older than reloadAfter the
// caller reads them again, unless another caller already does. The returned
// map is replaced, never written.
func (s *Store) load(ctx context.Context) map[int64]string {
	s.mu.Lock()
	if s.reading || time.Since(s.readAt) < reloadAfter {
		defer s.mu.Unlock()
		return s.choices
	}
	s.reading = true
	s.mu.Unlock()
	return s.reload(ctx)
}

// reload reads the choices from the database, without holding the lock, and
// returns the current ones. A failed read keeps the last ones.
func (s *Store) reload(ctx context.Context) map[int64]string {
	s.mu.Lock()
	s.sequence++
	sequence := s.sequence
	s.mu.Unlock()
	next, err := s.query(context.WithoutCancel(ctx))
	s.mu.Lock()
	s.reading = false
	s.readAt = time.Now()
	if err != nil || sequence <= s.applied {
		// A read that began later has already been stored.
		defer s.mu.Unlock()
		return s.choices
	}
	s.applied = sequence
	previous := s.choices
	same := len(next) == len(previous)
	for id, tag := range next {
		same = same && previous[id] == tag
	}
	s.choices = next
	changed := s.changed
	s.mu.Unlock()
	if !same {
		s.gen.Add(1)
		if changed != nil {
			changed()
		}
	}
	return next
}

func (s *Store) read(ctx context.Context) (map[int64]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, `SELECT user_id,language FROM viewer_metadata_language`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var tag string
		if err := rows.Scan(&id, &tag); err != nil {
			return nil, err
		}
		out[id] = tag
	}
	return out, rows.Err()
}
