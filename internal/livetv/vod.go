package livetv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/xtream"
)

func init() {
	store.Register("xtream_vod", 1, `CREATE TABLE xtream_vod(provider TEXT NOT NULL, kind TEXT NOT NULL, id TEXT NOT NULL, tmdb INTEGER NOT NULL, title TEXT NOT NULL, year INTEGER NOT NULL, revision TEXT NOT NULL, data TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '', PRIMARY KEY(provider,kind,id));
CREATE INDEX xtream_vod_identity ON xtream_vod(kind,tmdb);
CREATE INDEX xtream_vod_title ON xtream_vod(kind,title,year);
CREATE TABLE xtream_vod_refresh(provider TEXT PRIMARY KEY, refreshed INTEGER NOT NULL DEFAULT 0, next INTEGER NOT NULL DEFAULT 0, failures INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '');`)
	store.Register("xtream_vod", 2, `ALTER TABLE xtream_vod ADD COLUMN container_rank INTEGER NOT NULL DEFAULT 1;
ALTER TABLE xtream_vod ADD COLUMN detail_checked BIGINT NOT NULL DEFAULT 0;
ALTER TABLE xtream_vod ADD COLUMN detail_miss BIGINT NOT NULL DEFAULT 0;
CREATE INDEX xtream_vod_ranked_identity ON xtream_vod(kind,tmdb,container_rank,provider,id);
CREATE INDEX xtream_vod_ranked_title ON xtream_vod(kind,title,year,container_rank,provider,id);
CREATE INDEX xtream_vod_ranked_unknown ON xtream_vod(kind,title,year,tmdb,container_rank,provider,id);`)
	store.Register("xtream_vod", 3, `ALTER TABLE xtream_vod ADD COLUMN is_adult INTEGER NOT NULL DEFAULT 0;`)

}

var errVODSourceChanged = errors.New("provider changed during index refresh")

// Keep attempt identity private; Error exposes only the sanitized cause.
type vodRefreshFailure struct {
	error
	sourceData []byte
}

func (e *vodRefreshFailure) Unwrap() error { return e.error }

type VODStatus struct {
	Movies  int    `json:"movies"`
	Series  int    `json:"series"`
	Updated int64  `json:"updated"`
	Error   string `json:"error,omitempty"`
}

// AcquireProvider shares the live tap budget with each VOD HTTP request.
// A lease lasts until the response body closes, including cancelled seeks.
func (s *Service) AcquireProvider(ctx context.Context, id string) (func(), error) {
	ctx, done, err := s.admitWork(ctx)
	if err != nil {
		return nil, err
	}
	// The delivery caller owns the HTTP request. Cancel it when placement
	// closes and hold admission until the caller closes the response body.
	stop := func() bool { return false }
	if cancel := core.ProviderLeaseCancel(ctx); cancel != nil {
		stop = context.AfterFunc(ctx, cancel)
	}
	finish := func() { stop(); done() }
	src, err := s.storedSourceByID(ctx, id)
	if err != nil || src.Disabled || !src.VOD || src.Auth == nil || src.Auth.Type != "xtream" {
		finish()
		return nil, core.ErrSourceUnavailable
	}
	e, err := s.sourceEntry(ctx, id)
	if err != nil {
		finish()
		return nil, err
	}
	limit := e.limit
	if limit == 0 {
		limit = 1
	}
	release, err := s.reserveVODProvider(ctx, id, limit, core.SpeculativeIndexerWork(ctx))
	if err != nil {
		finish()
		return nil, err
	}
	return sync.OnceFunc(func() { release(); finish() }), nil
}

func (s *Service) vodClient(src Source, background bool) xtream.Client {
	a := src.Auth
	return xtream.Client{Base: a.Server, Username: a.Username, Password: a.Password, Open: func(ctx context.Context, raw string) (io.ReadCloser, error) {
		limit := 1
		if src.Account != nil && src.Account.MaxConnections > 0 {
			limit = src.Account.MaxConnections
		}
		if src.MaxConnections > 0 {
			limit = min(limit, src.MaxConnections)
		}
		requestCtx, cancel := context.WithCancel(ctx)
		requestCtx = core.WithProviderLeaseCancel(requestCtx, cancel)
		slot, err := s.reserveVODProvider(requestCtx, src.ID, limit, background)
		release := func() {
			if slot != nil {
				slot()
			}
			cancel()
		}
		if err != nil {
			cancel()
			return nil, xtream.ErrBusy
		}
		rc, err := s.openURL(requestCtx, raw, a.header())
		if err != nil {
			release()
			return nil, err
		}
		return &vodBody{ReadCloser: rc, release: release}, nil
	}}
}

type vodBody struct {
	io.ReadCloser
	release func()
	once    sync.Once
}

func (b *vodBody) Close() error { err := b.ReadCloser.Close(); b.once.Do(b.release); return err }

func (s *Service) wakeVODLoop() {
	if s.vodWake != nil {
		select {
		case s.vodWake <- struct{}{}:
		default:
		}
	}
}

func (s *Service) xtreamVODSources(ctx context.Context) ([]Source, error) {
	rows, err := s.o.DB.QueryContext(ctx, `SELECT data FROM livetv_sources ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Source
	for rows.Next() {
		var b []byte
		if err = rows.Scan(&b); err != nil {
			return nil, err
		}
		v, _, err := s.decodeSource(b)
		if err != nil {
			continue
		}
		if !v.Disabled && v.VOD && v.Auth != nil && v.Auth.Type == "xtream" {
			out = append(out, v)
		}
	}
	return out, rows.Err()
}

// waitVOD sleeps until the timer fires. A source-change wake re-arms the
// timer on the old one-minute cadence instead of running at once: an import
// must not race the owner's own immediate refresh or edit for the provider's
// single connection (RefreshVOD's TryLock / the stream limit).
func (s *Service) waitVOD(timer *time.Timer, d time.Duration) bool {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(d)
	for {
		select {
		case <-s.serviceContext().Done():
			return false
		case <-timer.C:
			return true
		case <-s.vodWake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(time.Minute)
		}
	}
}

func (s *Service) vodLoop() {
	defer s.wg.Done()
	timer := s.newTimer(time.Second)
	defer timer.Stop()
	select {
	case <-s.serviceContext().Done():
		return
	case <-timer.C:
	}
	for {
		sources, err := s.xtreamVODSources(s.serviceContext())
		if err != nil {
			if s.serviceContext().Err() != nil {
				return
			}
			if !s.waitVOD(timer, time.Minute) {
				return
			}
			continue
		}
		if len(sources) == 0 && store.DialectOf(s.o.DB) == store.SQLite {
			select {
			case <-s.serviceContext().Done():
				return
			case <-s.vodWake:
				if !s.waitVOD(timer, time.Minute) {
					return
				}
				continue
			}
		}
		var earliest int64
		for _, v := range sources {
			var next int64
			_ = s.o.DB.QueryRowContext(s.serviceContext(), `SELECT next FROM xtream_vod_refresh WHERE provider=?`, v.ID).Scan(&next)
			if next <= s.o.Now().Unix() {
				ctx, cancel := context.WithTimeout(s.serviceContext(), 10*time.Minute)
				err = s.RefreshVOD(ctx, v.ID)
				cancel()
				if err != nil && s.serviceContext().Err() == nil && !errors.Is(err, errVODSourceChanged) && !errors.Is(err, sql.ErrNoRows) {
					var attempt *vodRefreshFailure
					if errors.As(err, &attempt) {
						s.recordVODFailure(s.serviceContext(), v.ID, attempt.sourceData)
					}
				}
				next = 0
				_ = s.o.DB.QueryRowContext(s.serviceContext(), `SELECT next FROM xtream_vod_refresh WHERE provider=?`, v.ID).Scan(&next)
			}
			if next > 0 && (earliest == 0 || next < earliest) {
				earliest = next
			}
		}
		wait := 5 * time.Minute
		if earliest > 0 {
			wait = max(time.Minute, time.Unix(earliest, 0).Sub(s.o.Now()))
		}
		if !s.waitVOD(timer, wait) {
			return
		}
	}
}

// RefreshVOD streams large lists into a transaction. Unchanged revisions keep
// cached details; a failed refresh never removes the previous index.
func (s *Service) RefreshVOD(ctx context.Context, id string) (err error) {
	ctx, done, err := s.admitWork(ctx)
	if err != nil {
		return err
	}
	defer done()
	if !s.vodRefreshMu.TryLock() {
		return ErrProviderBusy
	}
	defer s.vodRefreshMu.Unlock()
	var sourceData []byte
	if err := s.o.DB.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE id=?`, id).Scan(&sourceData); err != nil {
		return err
	}
	src, _, err := s.decodeSource(sourceData)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = &vodRefreshFailure{error: err, sourceData: sourceData}
		}
	}()
	if !src.VOD || src.Auth == nil || src.Auth.Type != "xtream" {
		return nil
	}
	c := s.vodClient(src, true)
	var cats []xtream.Category
	if err = c.Get(ctx, "get_vod_categories", nil, &cats); err != nil {
		return err
	}
	// Stage streamed documents, their names read, before taking database locks.
	// This keeps a slow provider from blocking source edits, and uses bounded
	// memory. Reading 100,000 names takes seconds, and SQLite has one writer.
	staged, err := os.CreateTemp("", "ether-vod-index-*")
	if err != nil {
		return err
	}
	defer func() { staged.Close(); os.Remove(staged.Name()) }()
	type entry struct {
		Kind, ID, Title, Data string
		TMDB                  int64
		Year, Rank, Adult     int
	}
	enc := json.NewEncoder(staged)
	for _, kind := range []string{"movie", "series"} {
		action := "get_vod_streams"
		if kind == "series" {
			action = "get_series"
		}
		if err = c.Items(ctx, action, func(v xtream.Item) error {
			value := v.ID
			if kind == "series" {
				value = v.SeriesID
			}
			if n, e := strconv.ParseUint(string(value), 10, 64); e != nil || n == 0 {
				return errors.New("Provider sent an invalid media listing")
			}
			info := releaseparse.Parse(v.Name)
			title := releaseparse.NormalizeTitle(info.Title)
			if title == "" {
				title = releaseparse.NormalizeTitle(v.Name)
			}
			identity := vodListIdentity(v)
			b, _ := json.Marshal(v)
			row := entry{Kind: kind, ID: string(value), Title: title, Data: string(b), TMDB: identity.tmdb, Year: identity.year, Rank: 1}
			if kind == "movie" && v.Extension != "" {
				row.Rank = 2
				if xtream.PlayableContainer(v.Extension) {
					row.Rank = 0
				}
			}
			if v.Adult.Bool() {
				row.Adult = 1
			}
			return enc.Encode(row)
		}); err != nil {
			return err
		}
	}
	if _, err = staged.Seek(0, io.SeekStart); err != nil {
		return err
	}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Match CRUD lock ordering before writing any index rows.
	if err = s.lockSourceEdits(ctx, tx, []string{id}); err != nil {
		return err
	}
	var current []byte
	if err = tx.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE id=?`, id).Scan(&current); err != nil {
		return errVODSourceChanged
	}
	if !bytes.Equal(current, sourceData) {
		return errVODSourceChanged
	}
	if _, err = tx.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS xtream_vod_stage(kind TEXT,id TEXT,tmdb INTEGER,title TEXT,year INTEGER,revision TEXT,data TEXT,container_rank INTEGER,is_adult INTEGER,PRIMARY KEY(kind,id))`); err != nil {
		return err
	}
	stage, err := tx.PrepareContext(ctx, `INSERT INTO xtream_vod_stage VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(kind,id) DO UPDATE SET tmdb=excluded.tmdb,title=excluded.title,year=excluded.year,revision=excluded.revision,data=excluded.data,container_rank=excluded.container_rank,is_adult=excluded.is_adult`)
	if err != nil {
		return err
	}
	defer stage.Close()
	dec := json.NewDecoder(staged)
	for {
		var row entry
		err = dec.Decode(&row)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if _, err = stage.ExecContext(ctx, row.Kind, row.ID, row.TMDB, row.Title, row.Year, vodRevision(row.Kind, row.ID, []byte(row.Data)), row.Data, row.Rank, row.Adult); err != nil {
			return err
		}
	}
	// Last listing wins. Compare its fingerprint once, retaining enrichment
	// and cached detail only when the listing is unchanged.
	updated, err := tx.ExecContext(ctx, `INSERT INTO xtream_vod(provider,kind,id,tmdb,title,year,revision,data,container_rank,is_adult)
SELECT ?,kind,id,tmdb,title,year,revision,data,container_rank,is_adult FROM xtream_vod_stage WHERE 1=1
ON CONFLICT(provider,kind,id) DO UPDATE SET tmdb=excluded.tmdb,title=excluded.title,year=excluded.year,revision=excluded.revision,data=excluded.data,container_rank=excluded.container_rank,is_adult=excluded.is_adult,detail='',detail_checked=0,detail_miss=0
WHERE xtream_vod.revision<>excluded.revision OR xtream_vod.container_rank<>excluded.container_rank OR xtream_vod.is_adult<>excluded.is_adult`, id)
	if err != nil {
		return err
	}
	removed, err := tx.ExecContext(ctx, `DELETE FROM xtream_vod WHERE provider=? AND NOT EXISTS(SELECT 1 FROM xtream_vod_stage s WHERE s.kind=xtream_vod.kind AND s.id=xtream_vod.id)`, id)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DROP TABLE xtream_vod_stage`); err != nil {
		return err
	}
	changed, _ := updated.RowsAffected()
	deleted, _ := removed.RowsAffected()
	hours := src.RefreshHours
	if hours == 0 {
		hours = 6
	}
	next := s.o.Now().Add(time.Duration(hours) * time.Hour).Unix()
	if hours < 0 {
		next = 1 << 62
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO xtream_vod_refresh(provider,refreshed,next) VALUES(?,?,?) ON CONFLICT(provider) DO UPDATE SET refreshed=excluded.refreshed,next=excluded.next,failures=0,error=''`, id, s.o.Now().Unix(), next); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if changed+deleted > 0 {
		if s.o.VODChanged != nil {
			s.o.VODChanged()
		}
		if s.o.VODSourceChanged != nil {
			s.o.VODSourceChanged(id, false)
		}
	}
	return nil
}

func (s *Service) fillVODStatus(ctx context.Context, src *Source) {
	if !src.VOD {
		return
	}
	v := &VODStatus{}
	_ = s.o.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM xtream_vod WHERE provider=? AND kind='movie'`, src.ID).Scan(&v.Movies)
	_ = s.o.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM xtream_vod WHERE provider=? AND kind='series'`, src.ID).Scan(&v.Series)
	_ = s.o.DB.QueryRowContext(ctx, `SELECT refreshed,error FROM xtream_vod_refresh WHERE provider=?`, src.ID).Scan(&v.Updated, &v.Error)
	src.VODStatus = v
}

type vodIdentity struct {
	tmdb int64
	year int
}

func vodTMDB(primary, alternate xtream.Value) int64 {
	if id := primary.Int(); id > 0 {
		return id
	}
	return max(0, alternate.Int())
}

func vodListIdentity(item xtream.Item) vodIdentity {
	year := int(item.Year.Int())
	if year <= 0 {
		year = releaseparse.Parse(item.Name).Year
	}
	return vodIdentity{vodTMDB(item.TMDB, item.TMDBAlt), year}
}

func vodRevision(kind, id string, data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%s:%s:%s", kind, id, data)))
}

type vodMatch struct {
	provider, kind, id, detail, revision string
	data                                 string
	rank                                 int
	checked, miss                        int64
	item                                 xtream.Item
	vodIdentity
}

const (
	vodPageSize           = 16
	vodCandidateBudget    = 128
	vodSeriesMaxAge       = 15 * time.Minute
	vodEpisodeMissBackoff = 30 * time.Second
)

var (
	errVODLookup         = errors.New("Provider unavailable. Try again.")
	errVODBudget         = errors.New("Provider search did not finish. Try again.")
	errVODDetailShape    = errors.New("Provider sent unreadable media details")
	errVODDetailConflict = errors.New("Provider sent details for different media")
)

// Read ordered slices from each equality prefix of the lookup indexes.
// A single OR followed by ORDER BY can sort every match before applying LIMIT.
func (s *Service) vodPage(ctx context.Context, req core.SearchRequest, cursor vodMatch) ([]vodMatch, error) {
	type lookup struct {
		where string
		args  []any
	}
	var lookups []lookup
	if req.IDs.TMDB > 0 {
		lookups = append(lookups, lookup{"tmdb=?", []any{req.IDs.TMDB}})
	}
	if title := releaseparse.NormalizeTitle(req.Title); req.Year > 0 && title != "" {
		for _, year := range []int{req.Year, 0} {
			q := lookup{"title=? AND year=?", []any{title, year}}
			if req.IDs.TMDB > 0 {
				q.where += " AND tmdb=0"
			}
			lookups = append(lookups, q)
		}
	}
	if len(lookups) == 0 {
		return nil, nil
	}
	const columns = "provider,id,container_rank,data,detail,revision,detail_checked,detail_miss"
	var parts []string
	var allArgs []any
	for _, q := range lookups {
		parts = append(parts, `SELECT * FROM (SELECT `+columns+`
FROM xtream_vod WHERE kind=? AND is_adult=0 AND `+q.where+` AND (container_rank,provider,id)>(?,?,?)
ORDER BY container_rank,provider,id LIMIT ?) AS candidates`)
		allArgs = append(allArgs, cursor.kind)
		allArgs = append(allArgs, q.args...)
		allArgs = append(allArgs, cursor.rank, cursor.provider, cursor.id, vodPageSize)
	}
	allArgs = append(allArgs, vodPageSize)
	rows, err := s.o.DB.QueryContext(ctx, strings.Join(parts, " UNION ALL ")+
		` ORDER BY container_rank,provider,id LIMIT ?`, allArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var matches []vodMatch
	for rows.Next() {
		m := vodMatch{kind: cursor.kind}
		if err = rows.Scan(&m.provider, &m.id, &m.rank, &m.data, &m.detail, &m.revision, &m.checked, &m.miss); err != nil {
			return nil, err
		}
		matches = append(matches, m)
	}
	return matches, rows.Err()

}

func (s *Service) VODSearch(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return s.searchVOD(ctx, req, nil)
}

func (s *Service) searchVOD(ctx context.Context, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	if !s.WorkAllowed() && s.o.PlacedVODSearch != nil {
		return s.o.PlacedVODSearch(ctx, req, arrived)
	}
	return s.SearchVODLocal(ctx, req, arrived)
}

// SearchVODLocal streams batches from this worker after admission by the app.
func (s *Service) SearchVODLocal(ctx context.Context, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	ctx, done, err := s.admitWork(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	kind := "movie"
	if req.Type == core.TypeEpisode {
		kind = "series"
	}
	cursor := vodMatch{kind: kind, rank: -1}
	var out []core.Release
	var failure error
	var answered, visited int
	for {
		matches, err := s.vodPage(ctx, req, cursor)
		if err != nil {
			core.NoteSearchIncomplete(ctx)
			return out, err
		}
		if len(matches) == 0 {
			break
		}
		if visited >= vodCandidateBudget {
			core.NoteSearchIncomplete(ctx)
			if len(out) == 0 {
				return nil, errVODBudget
			}
			return out, nil
		}
		visited += len(matches)
		cursor = matches[len(matches)-1]
		for _, m := range matches {
			if ctx.Err() != nil {
				core.NoteSearchIncomplete(ctx)
				return out, ctx.Err()
			}
			if json.Unmarshal([]byte(m.data), &m.item) != nil {
				failure = errVODLookup
				continue
			}
			if m.item.Adult.Bool() {
				continue
			}
			var sourceData []byte
			err = s.o.DB.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE id=?`, m.provider).Scan(&sourceData)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				failure = errVODLookup
				continue
			}
			src, _, err := s.decodeSource(sourceData)
			if err != nil {
				failure = errVODLookup
				continue
			}
			if src.Disabled || !src.VOD || src.Auth == nil || src.Auth.Type != "xtream" {
				continue
			}
			c := s.vodClient(src, core.SpeculativeIndexerWork(ctx))
			detail, err := s.vodDetail(ctx, c, sourceData, m, req)
			if err != nil {
				if errors.Is(err, xtream.ErrBusy) {
					failure = ErrProviderBusy
				} else if failure == nil {
					failure = errVODLookup
				}
				continue
			}
			if kind == "movie" && !xtream.PlayableContainer(detail.extension) {
				continue
			}
			answered++
			m.vodIdentity = detail.identity
			before := len(out)
			if kind == "movie" {
				out = appendVODRelease(out, c, src, m, m.id, detail.extension, m.item.Name, detail.info, req)
			} else {
				for _, ep := range detail.episodes(req) {
					name := fmt.Sprintf("%s S%02dE%02d", m.item.Name, req.Season, req.Episode)
					out = appendVODRelease(out, c, src, m, string(ep.ID), ep.Extension, name, ep.Info, req)
				}
			}
			if arrived != nil && len(out) > before {
				arrived(append([]core.Release(nil), out[before:]...))
			}
		}
		if len(matches) < vodPageSize {
			break
		}
	}
	if ctx.Err() != nil {
		core.NoteSearchIncomplete(ctx)
		return out, ctx.Err()
	}
	if failure != nil {
		core.NoteSearchIncomplete(ctx)
		if answered == 0 {
			return out, failure
		}
	}
	return out, nil
}

type vodDetail struct {
	identity  vodIdentity
	info      xtream.MediaInfo
	extension string
	series    map[int][]xtream.Episode
}

func (d vodDetail) episodes(req core.SearchRequest) []xtream.Episode {
	var matches []xtream.Episode
	for _, ep := range d.series[req.Season] {
		if int(ep.Number.Int()) == req.Episode {
			matches = append(matches, ep)
		}
	}
	return matches
}

func normalizeVODDetail(m vodMatch, raw string) (vodDetail, error) {
	d := vodDetail{identity: vodListIdentity(m.item), extension: m.item.Extension}
	if !strings.HasPrefix(strings.TrimSpace(raw), "{") {
		return d, errVODDetailShape
	}
	if m.kind == "series" {
		var info xtream.SeriesInfo
		if json.Unmarshal([]byte(raw), &info) != nil || info.Episodes == nil {
			return d, errVODDetailShape
		}
		d.info = info.Info
		d.series = make(map[int][]xtream.Episode, len(info.Episodes))
		for key, episodes := range info.Episodes {
			season, _ := strconv.Atoi(key)
			for _, ep := range episodes {
				sn := int(ep.Season.Int())
				if sn == 0 {
					sn = season
				}
				d.series[sn] = append(d.series[sn], ep)
			}
		}
	} else {
		var info xtream.VODInfo
		if json.Unmarshal([]byte(raw), &info) != nil {
			return d, errVODDetailShape
		}
		if id := info.MovieData.ID; id != "" {
			listed, _ := strconv.ParseUint(m.id, 10, 64)
			actual, err := strconv.ParseUint(string(id), 10, 64)
			if err != nil || listed != actual {
				return d, errVODDetailConflict
			}
		}
		for _, id := range []int64{info.MovieData.TMDB.Int(), info.MovieData.TMDBAlt.Int(), info.Info.TMDB.Int(), info.Info.TMDBAlt.Int()} {
			if id <= 0 {
				continue
			}
			if d.identity.tmdb > 0 && d.identity.tmdb != id {
				return d, errVODDetailConflict
			}
			d.identity.tmdb = id
		}
		d.info = info.Info
		if info.MovieData.Extension != "" {
			d.extension = info.MovieData.Extension
		}
		if d.identity.year == 0 {
			d.identity.year = vodListIdentity(info.MovieData).year
		}
	}
	if d.identity.tmdb == 0 {
		d.identity.tmdb = vodTMDB(d.info.TMDB, d.info.TMDBAlt)
	}
	if d.identity.year == 0 && len(d.info.ReleaseDate) >= 4 {
		d.identity.year, _ = strconv.Atoi(d.info.ReleaseDate[:4])
	}
	if d.identity.year <= 0 {
		d.identity.year = releaseparse.Parse(d.info.Name).Year
	}
	return d, nil
}

func (s *Service) cachedVODDetail(m vodMatch, revision string, req core.SearchRequest) (vodDetail, bool) {
	if m.detail == "" || m.revision != revision {
		return vodDetail{}, false
	}
	d, err := normalizeVODDetail(m, m.detail)
	if err != nil {
		return vodDetail{}, false
	}
	if m.kind == "movie" {
		return d, true
	}
	now := s.o.Now()
	fresh := now.Before(time.Unix(m.checked, 0).Add(vodSeriesMaxAge))
	recentMiss := now.Before(time.Unix(m.miss, 0).Add(vodEpisodeMissBackoff))
	return d, fresh && (recentMiss || len(d.episodes(req)) > 0)
}

func (s *Service) vodDetail(ctx context.Context, c xtream.Client, sourceData []byte, m vodMatch, req core.SearchRequest) (vodDetail, error) {
	revision := vodRevision(m.kind, m.id, []byte(m.data))
	if d, ok := s.cachedVODDetail(m, revision, req); ok {
		return d, nil
	}
	key := fmt.Sprintf("%q/%s/%s/%x", m.provider, m.kind, revision, sha256.Sum256(sourceData))
	reply := s.vodDetailFetch.DoChan(key, func() (any, error) {
		return s.fetchVODDetail(ctx, c, sourceData, m, revision, req)
	})
	select {
	case <-ctx.Done():
		return vodDetail{}, ctx.Err()
	case result := <-reply:
		if result.Err != nil {
			return vodDetail{}, result.Err
		}
		return result.Val.(vodDetail), nil
	}
}

func (s *Service) fetchVODDetail(ctx context.Context, c xtream.Client, sourceData []byte, m vodMatch, revision string, req core.SearchRequest) (vodDetail, error) {
	key := []any{m.provider, m.kind, m.id}
	// Re-read after entering the flight so callers holding an older page
	// cannot repeat a repair that another search has just finished.
	err := s.o.DB.QueryRowContext(ctx, `SELECT revision,detail,detail_checked,detail_miss FROM xtream_vod WHERE provider=? AND kind=? AND id=? AND data=?`, append(key, m.data)...).
		Scan(&m.revision, &m.detail, &m.checked, &m.miss)
	if err != nil {
		return vodDetail{}, err
	}
	if d, ok := s.cachedVODDetail(m, revision, req); ok {
		return d, nil
	}
	where := ` WHERE provider=? AND kind=? AND id=? AND revision=? AND detail=? AND EXISTS(SELECT 1 FROM livetv_sources WHERE id=? AND CAST(data AS TEXT)=?)`
	guard := append(key, m.revision, m.detail, m.provider, string(sourceData))
	hadDetail := m.detail != ""
	if hadDetail {
		_, invalid := normalizeVODDetail(m, m.detail)
		if invalid != nil || m.revision != revision {
			list := vodListIdentity(m.item)
			res, err := s.o.DB.ExecContext(ctx, `UPDATE xtream_vod SET detail='',detail_checked=0,detail_miss=0,tmdb=?,year=?`+where,
				append([]any{list.tmdb, list.year}, guard...)...)
			if err != nil {
				return vodDetail{}, err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return vodDetail{}, errVODSourceChanged
			}
			guard[4] = ""
			hadDetail = false
		}
	}
	action, param := "get_vod_info", "vod_id"
	if m.kind == "series" {
		action, param = "get_series_info", "series_id"
	}
	var raw json.RawMessage
	var d vodDetail
	for attempt := 0; ; attempt++ {
		if err = c.Get(ctx, action, url.Values{param: {m.id}}, &raw); err != nil {
			return d, err
		}
		d, err = normalizeVODDetail(m, string(raw))
		if !errors.Is(err, errVODDetailShape) || attempt > 0 {
			break
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return d, ctx.Err()
		case <-timer.C:
		}
	}
	if err != nil {
		return d, err
	}
	now := s.o.Now().Unix()
	miss := int64(0)
	if m.kind == "series" && (hadDetail || len(d.episodes(req)) == 0) {
		miss = now
	}
	res, err := s.o.DB.ExecContext(ctx, `UPDATE xtream_vod SET revision=?,detail=?,detail_checked=?,detail_miss=?,tmdb=?,year=?`+where,
		append([]any{revision, string(raw), now, miss, d.identity.tmdb, d.identity.year}, guard...)...)
	if err == nil {
		if n, _ := res.RowsAffected(); n == 0 {
			err = errVODSourceChanged
		}
	}
	return d, err
}

func appendVODRelease(out []core.Release, c xtream.Client, src Source, m vodMatch, id, ext, name string, info xtream.MediaInfo, req core.SearchRequest) []core.Release {
	raw, err := c.StreamURL(m.kind, id, ext)
	if err != nil {
		return out
	}
	parsed := releaseparse.Parse(name)
	parsed.Container = strings.ToLower(ext)
	if m.kind == "series" {
		parsed.Seasons = []int{req.Season}
		parsed.Episodes = []int{req.Episode}
	}
	if !(req.IDs.TMDB > 0 && req.IDs.TMDB == m.tmdb) && (req.Year <= 0 || m.year <= 0 || req.Year != m.year) {
		return out
	}
	if req.IDs.TMDB > 0 && m.tmdb > 0 && req.IDs.TMDB != m.tmdb {
		return out
	}
	if parsed.Year == 0 {
		parsed.Year = m.year
	}
	if h := int(info.Video.Height.Int()); h > 0 {
		parsed.Height = h
	}
	if info.Video.Codec != "" {
		parsed.VideoCodec = strings.ToLower(info.Video.Codec)
		switch parsed.VideoCodec {
		case "h265":
			parsed.VideoCodec = "hevc"
		case "avc":
			parsed.VideoCodec = "h264"
		case "mpeg2video":
			parsed.VideoCodec = "mpeg2"
		}
	}
	if info.Audio.Codec != "" {
		parsed.AudioCodec = info.Audio.Codec
	}
	rid := "xtream:" + src.ID + ":" + m.kind + ":" + id
	headers := map[string]string{"User-Agent": sourceUserAgent}
	for k, vs := range src.Auth.header() {
		headers[k] = strings.Join(vs, ", ")
	}
	return append(out, core.Release{ID: rid, GUID: rid, Indexer: vodIndexerName, Name: name + "." + ext, Size: info.Size.Int(), Info: parsed, TitleIDs: core.IDs{TMDB: m.tmdb}, Protocol: core.ProtocolHTTP, StreamURL: raw, StreamOrigin: c.Base, StreamHeaders: headers, StreamProvider: src.ID, IndexerID: vodIndexerName})
}

// VODIndexer adds indexed provider files to the aggregate source contract.
type VODIndexer struct {
	Inner   core.Indexer
	Service func() *Service
}

func (v *VODIndexer) Name() string { return v.Inner.Name() }
func (v *VODIndexer) LocalFileReleases(ctx context.Context, req core.SearchRequest) ([]core.Release, bool) {
	if local, ok := v.Inner.(core.LocalFileIndexer); ok {
		return local.LocalFileReleases(ctx, req)
	}
	return nil, true
}

func (v *VODIndexer) MayHaveLocalFile(ctx context.Context, req core.SearchRequest) bool {
	if p, ok := v.Inner.(core.LocalFilePresence); ok {
		return p.MayHaveLocalFile(ctx, req)
	}
	_, hasFolders := v.Inner.(core.LocalFileIndexer)
	_, hasNative := v.Inner.(core.NativeLocalFileIndexer)
	return hasFolders || hasNative
}

func (v *VODIndexer) ResolveTorrent(ctx context.Context, r core.Release) (core.Release, error) {
	if inner, ok := v.Inner.(interface {
		ResolveTorrent(context.Context, core.Release) (core.Release, error)
	}); ok {
		return inner.ResolveTorrent(ctx, r)
	}
	return r, core.ErrSourceUnavailable
}
func (v *VODIndexer) StripLinkAuth(r core.Release) core.Release {
	if inner, ok := v.Inner.(interface {
		StripLinkAuth(core.Release) core.Release
	}); ok {
		return inner.StripLinkAuth(r)
	}
	return r
}
func (v *VODIndexer) SearchRescue(ctx context.Context, r core.SearchRequest) ([]core.Release, error) {
	if inner, ok := v.Inner.(core.RescueIndexer); ok {
		return inner.SearchRescue(ctx, r)
	}
	return nil, nil
}
func (v *VODIndexer) SearchRescueWith(ctx context.Context, r core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	if inner, ok := v.Inner.(core.StreamingRescueIndexer); ok {
		return inner.SearchRescueWith(ctx, r, arrived)
	}
	a, e := v.SearchRescue(ctx, r)
	if arrived != nil && len(a) > 0 {
		arrived(a)
	}
	return a, e
}
func (v *VODIndexer) hasVOD() bool {
	s := v.Service()
	if s == nil {
		return false
	}
	sources, err := s.xtreamVODSources(s.serviceContext())
	return err == nil && len(sources) > 0
}
func (v *VODIndexer) NativeLocalFileReleases(ctx context.Context, req core.SearchRequest) []core.Release {
	if inner, ok := v.Inner.(core.NativeLocalFileIndexer); ok {
		return inner.NativeLocalFileReleases(ctx, req)
	}
	return nil
}

func (v *VODIndexer) MissingSources() error {
	if v.hasVOD() {
		return nil
	}
	if inner, ok := v.Inner.(interface{ MissingSources() error }); ok {
		return inner.MissingSources()
	}
	return nil
}
func (v *VODIndexer) HasTorrentIndexer() bool {
	if inner, ok := v.Inner.(interface{ HasTorrentIndexer() bool }); ok {
		return inner.HasTorrentIndexer()
	}
	return false
}
func (v *VODIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	return v.Inner.FetchNZB(ctx, r)
}

func (v *VODIndexer) HasDirectSources() bool { return v.hasVOD() }

// On-demand reads share the provider cap with live input grants.
func (s *Service) reserveVODProvider(ctx context.Context, id string, limit int, background bool) (func(), error) {
	entry, err := s.sourceEntry(ctx, id)
	if err != nil {
		return nil, err
	}
	if entry.pool != nil && (entry.pool.LoginPool || len(entry.pool.Logins) > 0) {
		if background {
			s.loginPool.mu.Lock()
			playing := false
			for _, l := range s.loginPool.live {
				if l.source == id && !strings.HasPrefix(l.raw, "vod:") {
					playing = true
					break
				}
			}
			s.loginPool.mu.Unlock()
			if playing {
				return nil, ErrProviderBusy
			}
		}
		// VOD URLs belong to the primary login; a second live account must
		// never increase the primary account's VOD connection allowance.
		key := "vod:" + randomID()
		release, err := s.holdProviderInput(id, key, entry.limit)
		if err != nil {
			return nil, err
		}
		accepted := false
		defer func() {
			if !accepted {
				release()
			}
		}()
		lease, err := s.leaseLoginFor(ctx, entry, id, key, nil, key)
		if err != nil {
			return nil, err
		}
		if lease == nil {
			return nil, ErrProviderBusy
		}
		s.loginPool.mu.Lock()
		lease.onLost = core.ProviderLeaseCancel(ctx)
		s.loginPool.mu.Unlock()
		var once sync.Once
		accepted = true
		return func() {
			once.Do(func() {
				s.releaseLogin(lease)
				release()
			})
		}, nil
	}
	return s.inputRelay.taps.reserve(id, limit, background)
}

// Connection identity changes invalidate the previous account's catalogue in
// the same transaction as the source save. Regular refreshes retain details.
func (s *Service) invalidateVODConnection(ctx context.Context, tx *sql.Tx, src Source) (vodTurnedOn bool, vodStateChanged bool, err error) {
	newXtream := src.Auth != nil && src.Auth.Type == "xtream"
	var data []byte
	err = tx.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE id=?`, src.ID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		enabled := newXtream && src.VOD && !src.Disabled
		return enabled, enabled, nil
	}
	if err != nil {
		return false, false, err
	}
	old, _, err := s.decodeSource(data)
	if err != nil {
		return false, false, err
	}
	oldXtream := old.Auth != nil && old.Auth.Type == "xtream"
	a, _ := json.Marshal(old.Auth)
	b, _ := json.Marshal(src.Auth)
	authSame := bytes.Equal(a, b)
	vodTurnedOn = newXtream && src.VOD && !src.Disabled && (!oldXtream || !old.VOD || old.Disabled || !authSame)
	vodStateChanged = (oldXtream || newXtream) && (oldXtream != newXtream || old.VOD != src.VOD || old.Disabled != src.Disabled || old.Name != src.Name || !authSame)
	if src.VOD && authSame {
		return vodTurnedOn, vodStateChanged, nil
	}
	for _, q := range []string{`DELETE FROM xtream_vod WHERE provider=?`, `DELETE FROM xtream_vod_refresh WHERE provider=?`} {
		if _, err = tx.ExecContext(ctx, q, src.ID); err != nil {
			return false, false, err
		}
	}
	return vodTurnedOn, vodStateChanged, nil
}

// Use the CRUD lock when recording a failed attempt as well: deletion or
// disabling a provider must not be followed by a recreated status row.
func (s *Service) recordVODFailure(ctx context.Context, id string, attemptedSource []byte) {
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if s.lockSourceEdits(ctx, tx, []string{id}) != nil {
		return
	}
	var data []byte
	if tx.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE id=?`, id).Scan(&data) != nil {
		return
	}
	if !bytes.Equal(data, attemptedSource) {
		return
	}
	src, _, err := s.decodeSource(data)
	if err != nil || src.Disabled || !src.VOD || src.Auth == nil || src.Auth.Type != "xtream" {
		return
	}
	var failures int
	_ = tx.QueryRowContext(ctx, `SELECT failures FROM xtream_vod_refresh WHERE provider=?`, id).Scan(&failures)
	failures = min(failures+1, 8)
	_, err = tx.ExecContext(ctx, `INSERT INTO xtream_vod_refresh(provider,next,failures,error) VALUES(?,?,?,?) ON CONFLICT(provider) DO UPDATE SET next=excluded.next,failures=excluded.failures,error=excluded.error`, id, s.o.Now().Add(time.Minute*time.Duration(1<<failures)).Unix(), failures, "Provider unavailable; retry scheduled")
	if err == nil {
		if tx.Commit() == nil {
			if s.o.VODChanged != nil {
				s.o.VODChanged()
			}
			if s.o.VODSourceChanged != nil {
				s.o.VODSourceChanged(id, false)
			}
		}
	}
}

// VODSourceSummary describes an Xtream IPTV provider's VOD state for library
// source registration.
type VODSourceSummary struct {
	ID       string
	Name     string
	Enabled  bool
	VOD      bool
	Disabled bool
	Updated  int64
	Next     int64
	Stale    bool
	Error    string
}

// VODSources returns Xtream IPTV sources configured with "Use for movies & shows".
// Disabled providers are included only when includeDisabled is true.
func (s *Service) VODSources(ctx context.Context, includeDisabled bool) ([]VODSourceSummary, error) {
	rows, err := s.o.DB.QueryContext(ctx, `
		SELECT s.data, COALESCE(r.refreshed, 0), COALESCE(r.next, 0), COALESCE(r.error, '')
		FROM livetv_sources s
		LEFT JOIN xtream_vod_refresh r ON r.provider = s.id
		ORDER BY s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.o.Now().Unix()
	var out []VODSourceSummary
	for rows.Next() {
		var b []byte
		var updated, next int64
		var lastErr string
		if err = rows.Scan(&b, &updated, &next, &lastErr); err != nil {
			return nil, err
		}
		v, _, err := s.decodeSource(b)
		if err != nil {
			continue
		}
		if v.Auth == nil || v.Auth.Type != "xtream" || !v.VOD {
			continue
		}
		if v.Disabled && !includeDisabled {
			continue
		}
		out = append(out, VODSourceSummary{
			ID:       v.ID,
			Name:     v.Name,
			Enabled:  !v.Disabled && v.VOD,
			VOD:      v.VOD,
			Disabled: v.Disabled,
			Updated:  updated,
			Next:     next,
			Stale:    updated == 0 || next <= now,
			Error:    lastErr,
		})
	}
	return out, rows.Err()
}

// VODSource returns one Xtream IPTV source by ID, or found=false if missing or
// not an Xtream connection.
func (s *Service) VODSource(ctx context.Context, id string) (VODSourceSummary, bool, error) {
	var b []byte
	var updated, next int64
	var lastErr string
	err := s.o.DB.QueryRowContext(ctx, `
		SELECT s.data, COALESCE(r.refreshed, 0), COALESCE(r.next, 0), COALESCE(r.error, '')
		FROM livetv_sources s
		LEFT JOIN xtream_vod_refresh r ON r.provider = s.id
		WHERE s.id = ?`, id).Scan(&b, &updated, &next, &lastErr)
	if errors.Is(err, sql.ErrNoRows) {
		return VODSourceSummary{}, false, nil
	}
	if err != nil {
		return VODSourceSummary{}, false, err
	}
	v, _, err := s.decodeSource(b)
	if err != nil || v.Auth == nil || v.Auth.Type != "xtream" {
		return VODSourceSummary{}, false, nil
	}
	now := s.o.Now().Unix()
	return VODSourceSummary{
		ID:       v.ID,
		Name:     v.Name,
		Enabled:  !v.Disabled && v.VOD,
		VOD:      v.VOD,
		Disabled: v.Disabled,
		Updated:  updated,
		Next:     next,
		Stale:    updated == 0 || next <= now,
		Error:    lastErr,
	}, true, nil
}
