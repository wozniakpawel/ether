package catalog

import (
	"context"
	"maps"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/tmdb"
)

// genreText is TMDB's genre names in one viewer language.
type genreText struct {
	names   map[string]string // stored name -> name in the language; never written after it is published
	checked time.Time
}

// GenreNames maps the genre names titles are stored with to TMDB's names for
// the same genres in language. A stored name that is not in the map has no
// translation. It never waits: a language nobody asked for yet is fetched in
// the background, and until then the map is nil. The caller must not write to
// the map. The stored name stays the genre's identity in filters and links.
func (c *Catalog) GenreNames(language string) map[string]string {
	if c == nil || language == "" {
		return nil
	}
	s := &c.titleText
	s.init()
	s.mu.Lock()
	defer s.mu.Unlock()
	text, ok := s.genres[language]
	job, now := titleTextJob{language: language}, c.now()
	missing := !ok || now.Sub(text.checked) >= titleTextStale
	// As for titles, a refusal or an unusable reply is given its rest.
	if missing && !s.pending[job] && !now.Before(s.restUntil) && !s.skippedLocked(job, now) {
		select {
		case s.queue <- job:
			s.pending[job] = true
		default:
		}
	}
	return text.names
}

type genreTextSource interface {
	GenresInLanguage(ctx context.Context, mediaType, language string) ([]tmdb.Genre, error)
}

// fetchGenreNames reads TMDB's two genre lists in language and pairs them
// with the stored names by genre id.
func (c *Catalog) fetchGenreNames(ctx context.Context, language string) error {
	if !c.TMDBConfigured() {
		return tmdb.ErrNoKey
	}
	client, ok := c.tmdb().(genreTextSource)
	if !ok {
		return tmdb.ErrNoKey
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	names := map[string]string{}
	for _, list := range []struct {
		mediaType string
		english   map[int]string
	}{{"movie", tmdbSearchMovieGenres}, {"tv", tmdbSearchTVGenres}} {
		translated, err := client.GenresInLanguage(ctx, list.mediaType, language)
		if err != nil {
			return err
		}
		stored := c.genreMap(ctx, list.mediaType)
		for _, genre := range translated {
			name := strings.TrimSpace(genre.Name)
			if name == "" {
				continue
			}
			// A cold search stores the English name whatever the server's
			// language is.
			for _, known := range []string{stored[genre.ID], list.english[genre.ID]} {
				if known != "" && names[known] == "" {
					names[known] = name
				}
			}
		}
	}
	s := &c.titleText
	s.mu.Lock()
	changed := !maps.Equal(s.genres[language].names, names)
	s.genres[language] = genreText{names: names, checked: c.now()}
	s.mu.Unlock()
	if changed {
		s.gen.Add(1)
	}
	return nil
}
