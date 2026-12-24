package tmdb

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"time"
)

// Endpoints the catalogue sync uses to fill and refresh its mirror. They
// bypass the response cache: a sync reads each answer once, and caching
// a million of them would only evict what interactive reads need.

// MovieSummary fetches summary fields plus title translations and aliases,
// without the heavy credits, images and recommendations of full details.
func (c *Client) MovieSummary(ctx context.Context, id int64) (*MovieDetails, error) {
	var out MovieDetails
	err := c.getUncachedJSON(ctx, fmt.Sprintf("/movie/%d", id), values("append_to_response", "translations,alternative_titles"), &out)
	return &out, err
}

// TVSummary fetches lean series metadata plus translations and aliases.
func (c *Client) TVSummary(ctx context.Context, id int64) (*TVDetails, error) {
	var out TVDetails
	err := c.getUncachedJSON(ctx, fmt.Sprintf("/tv/%d", id), values("append_to_response", "translations,alternative_titles"), &out)
	return &out, err
}

// SeasonDetailsInLanguage fetches a season's and its episodes' names and
// overviews in a language other than the client's.
func (c *Client) SeasonDetailsInLanguage(ctx context.Context, tvID int64, season int, language string) (*SeasonDetails, error) {
	var out SeasonDetails
	err := c.getUncachedJSON(ctx, fmt.Sprintf("/tv/%d/season/%d", tvID, season), url.Values{"language": {language}}, &out)
	return &out, err
}

// GenresInLanguage returns the genre list for "movie" or "tv" with its names in
// a language other than the client's.
func (c *Client) GenresInLanguage(ctx context.Context, mediaType, language string) ([]Genre, error) {
	var out GenreList
	err := c.getUncachedJSON(ctx, "/genre/"+mediaType+"/list", url.Values{"language": {language}}, &out)
	return out.Genres, err
}

// ChangedID is one entry of a /changes page.
type ChangedID struct {
	ID    int64 `json:"id"`
	Adult bool  `json:"adult"`
}

// ChangesMaxWindow is the longest start_date..end_date range /changes
// accepts ("Invalid date range: Should be a range no longer than 14 days",
// https://developer.themoviedb.org/reference/changes-movie-list).
const ChangesMaxWindow = 14 * 24 * time.Hour

// Changes pages /movie/changes or /tv/changes (tv true): the ids TMDB
// edited between start and end (UTC days, inclusive), 100 a page.
func (c *Client) Changes(ctx context.Context, tv bool, start, end time.Time, page int) (*Paged[ChangedID], error) {
	path := "/movie/changes"
	if tv {
		path = "/tv/changes"
	}
	return c.changes(ctx, path, start, end, page)
}

// PersonChanges pages the changed person IDs in an inclusive UTC window.
func (c *Client) PersonChanges(ctx context.Context, start, end time.Time, page int) (*Paged[ChangedID], error) {
	return c.changes(ctx, "/person/changes", start, end, page)
}

func (c *Client) changes(ctx context.Context, path string, start, end time.Time, page int) (*Paged[ChangedID], error) {
	q := url.Values{"start_date": {start.UTC().Format("2006-01-02")}, "end_date": {end.UTC().Format("2006-01-02")}}
	if page > 1 {
		q.Set("page", strconv.Itoa(page))
	}
	var out Paged[ChangedID]
	err := c.getUncachedJSON(ctx, path, q, &out)
	return &out, err
}

func (c *Client) getUncachedJSON(ctx context.Context, path string, q url.Values, out any) error {
	cfg := c.settings()
	if cfg.key == "" {
		return ErrNoKey
	}
	full, _ := c.buildURLs(path, q, cfg)
	body, _, _, err := c.doWithRetry(ctx, path, full, "", cfg)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("tmdb: decode %s: %w", path, err)
	}
	return nil
}
