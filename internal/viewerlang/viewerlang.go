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
type Store struct {
	db     *sql.DB
	server func() string
	gen    atomic.Uint64

	mu      sync.Mutex
	choices map[int64]string
	readAt  time.Time
	changed func()
}

// New returns a store. server is the catalogue language; a viewer who chose
// that same language needs no translation.
func New(db *sql.DB, server func() string) *Store {
	return &Store{db: db, server: server}
}

// OnChange registers a callback for a changed set of choices.
func (s *Store) OnChange(fn func()) {
	s.mu.Lock()
	s.changed = fn
	s.mu.Unlock()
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
	s.mu.Lock()
	s.readAt = time.Time{}
	s.mu.Unlock()
	s.load(ctx)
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
	var out []string
	for _, tag := range s.load(ctx) {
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

// load returns the current choices. A failed read keeps the last ones. The
// returned map is replaced, never written.
func (s *Store) load(ctx context.Context) map[int64]string {
	s.mu.Lock()
	if time.Since(s.readAt) < reloadAfter {
		defer s.mu.Unlock()
		return s.choices
	}
	s.readAt = time.Now()
	previous := s.choices
	next, err := s.read(context.WithoutCancel(ctx))
	if err != nil {
		s.mu.Unlock()
		return previous
	}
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
