package livetv

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// oldGuideDB is a server whose guide has the lean tables but was not copied
// into them yet: every read uses the old form, an import writes both.
func oldGuideDB(t *testing.T) *sql.DB {
	t.Helper()
	after := programmesRetiredAfter
	programmesRetiredAfter = 1
	t.Cleanup(func() { programmesRetiredAfter = after })
	ctx := store.WithMigrationCeiling(context.Background(), map[string]int{airingsComponent: 1, programmesRetired: 0})
	var db *sql.DB
	var err error
	if url := os.Getenv(store.TestPostgresEnv); url != "" {
		db, err = store.OpenTestPostgres(ctx, url)
	} else {
		db, err = store.OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// variedGuide has what a guide of a provider can have: gaps, airings that
// overlap or last for days, one without a genre and with several, films and
// episodes, ratings, and a length that is not the time on air.
func variedGuide(now time.Time, seed uint64) ([]Channel, XMLGuide) {
	r := rand.New(rand.NewPCG(seed, 7))
	pick := func(from ...string) string { return from[r.IntN(len(from))] }
	g := XMLGuide{Channels: map[string]Channel{}, Names: map[string][]string{}}
	var cs []Channel
	for i := range 14 {
		id := fmt.Sprintf("guide.%02d", i)
		c := Channel{ID: fmt.Sprintf("c%02d", i), Name: fmt.Sprintf("Channel %02d", i), Number: fmt.Sprint(i + 1), Kind: "iptv", Enabled: true,
			GuideID: id, StreamURL: "https://example.invalid/" + id}
		if i%3 == 0 {
			c.Archive = &ChannelArchive{Days: 2, Mode: "append", Source: "?start={utc}"}
		}
		if i != 13 { // the last one is known from its programmes only
			g.Channels[id] = Channel{GuideID: id, Name: c.Name}
			g.Names[id] = []string{c.Name, "Sender " + fmt.Sprint(i)}
		}
		cs = append(cs, c)
		at := now.Add(-20*time.Hour + time.Duration(r.IntN(90))*time.Minute)
		if i == 5 {
			g.Programmes = append(g.Programmes, Programme{ChannelID: id, Start: now.Add(-23 * time.Hour), End: now.Add(60 * time.Hour), Item: Item{Title: "No information"}})
		}
		for at.Before(now.Add(50 * time.Hour)) {
			length := time.Duration(5+r.IntN(170)) * time.Minute
			item := Item{Title: pick("News", "The Match", "Été Show", "Bakery Wars", "Night Film", "Harbor Lights", "Reds vs Blues") + pick("", "", " 2", " Extra"),
				Summary: pick("", "A baker wins.", "Two teams meet in Rome & Paris <live>."), DurationMS: length.Milliseconds(), Rating: pick("", "TV-G", "TV-MA", "PG-13")}
			if r.IntN(3) == 0 {
				item.MediaType, item.EpisodeTitle, item.Season, item.Episode = "episode", pick("Pilot", "The End"), 1, 1+r.IntN(9)
			} else if r.IntN(3) == 0 {
				item.MediaType, item.DurationMS = "movie", 95*60_000
			}
			for range r.IntN(3) {
				item.Genres = append(item.Genres, pick("News", "Sports", "Movie", "Kids", "Comedy", " drama "))
			}
			if r.IntN(6) == 0 {
				item.DurationMS = 0
			}
			g.Programmes = append(g.Programmes, Programme{ChannelID: id, Start: at, End: at.Add(length), Item: item, GuideRepeat: r.IntN(5) == 0})
			switch r.IntN(8) {
			case 0:
				at = at.Add(length + 25*time.Minute)
			case 1:
				at = at.Add(length - 4*time.Minute)
			default:
				at = at.Add(length)
			}
		}
	}
	return cs, g
}

// guideAnswers asks every read of the stored guide.
func guideAnswers(t *testing.T, s *Service, now time.Time) map[string]string {
	t.Helper()
	ctx := t.Context()
	out := map[string]string{}
	add := func(name string, answer any, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		b, err := json.MarshalIndent(answer, "", " ")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(b) < 5 {
			t.Fatalf("%s answers nothing: %s", name, b)
		}
		out[name] = string(b)
	}
	owner, child := &core.User{ID: 1, IsOwner: true}, &core.User{ID: 2, MaxContentRating: "TV-G"}
	h := liveTVHost{s: s}
	channels, err := s.Channels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	wanted, keys, used := map[guideKey][]Channel{}, map[guideKey]bool{}, map[string]bool{}
	for _, c := range channels {
		k := guideKey{guideSource(c), c.GuideID}
		ids, wanted[k], keys[k], used[c.GuideID] = append(ids, c.ID), append(wanted[k], c), true, true
	}
	stringKeys := func(m map[guideKey][]Programme) map[string][]Programme {
		byName := map[string][]Programme{}
		for k, v := range m {
			byName[k.source+"/"+k.guide] = v
		}
		return byName
	}
	byStart := func(ps []Programme) []Programme {
		slices.SortStableFunc(ps, func(a, b Programme) int {
			return strings.Compare(a.ChannelID+a.Start.UTC().Format(time.RFC3339), b.ChannelID+b.Start.UTC().Format(time.RFC3339))
		})
		return ps
	}

	form, err := s.guideForm(ctx)
	if err != nil {
		t.Fatal(err)
	}
	slots, err := loadAutoBackupSchedules(ctx, s.o.DB, form, slices.Collect(func(yield func(guideKey) bool) {
		for k := range keys {
			if !yield(k) {
				return
			}
		}
	}), now, now.Add(autoBackupWindow))
	add("schedules for backup streams", fmt.Sprint(slots), err)
	for name, q := range map[string]frontend.CatchUpQuery{
		"home": {Home: true}, "home, episodes": {Home: true, Recursive: true}, "home, started": {Home: true, InProgress: true},
		"shows": {Rollup: true}, "episodes": {Recursive: true, Limit: 100}, "search": {Search: "bakery"}, "by title": {Sort: frontend.CatchUpSortTitle},
	} {
		page, err := h.CatchUpItems(ctx, owner, q)
		add("catch-up "+name, page, err)
		page, err = h.CatchUpItems(ctx, child, q)
		add("catch-up for a child "+name, page, err)
	}
	group := frontend.CatchUpGroupID(frontend.TypeShow, "Bakery Wars")
	item, err := h.CatchUpItem(ctx, owner, group)
	add("catch-up show", item, err)
	watch, err := h.CatchUpGroupWatch(ctx, owner, group)
	add("catch-up show watched", watch, err)
	found, err := s.GuideChannels(ctx, "sender", "", 50)
	add("guide channels", found, err)
	found, err = s.GuideChannels(ctx, "guide.13", "", 50)
	add("guide channels by id", found, err)
	if _, err := s.readGuideEnds(ctx, nil); err != nil {
		t.Fatal(err)
	}
	sources, err := s.Sources(ctx)
	add("sources", sources, err)
	stats, err := s.guideStats(ctx, now, now.Add(coverageWindow))
	add("guide stats", fmt.Sprint(stats), err)
	ends, err := s.lastProgrammeEnds(ctx, keys)
	add("where the guide ends", fmt.Sprint(ends), err)
	for name, u := range map[string]*core.User{"owner": owner, "child": child} {
		var scanned []Programme
		err = s.ScanGuide(ctx, u, channels, now.Add(-3*time.Hour), now.Add(40*time.Hour), time.Time{}, false, func(p Programme) error {
			scanned = append(scanned, p)
			return nil
		})
		add("whole guide for the "+name, scanned, err)
		for _, category := range []string{"tonight", "movie", "series", "sports", "news", "kids", "Drama", "Comedy"} {
			_, shelf, err := s.GuideShelf(ctx, u, now, now.Add(12*time.Hour), category, 20)
			add("shelf "+category+" for the "+name, shelf, err)
		}
	}
	window, err := s.GuideWindowForChannels(ctx, owner, now.Add(-time.Hour), now.Add(2*time.Hour), ids)
	for i := range window.Channels {
		byStart(window.Channels[i].Programmes)
	}
	window.ValidUntil = time.Time{} // depends on the clock
	add("guide window", window, err)
	for _, export := range []bool{false, true} {
		schedules, err := s.programmesForKeys(ctx, wanted, now.Add(-time.Hour), now.Add(9*time.Hour), export)
		add(fmt.Sprint("schedules by channel, export ", export), stringKeys(schedules), err)
	}
	for _, at := range []time.Time{now, now.Add(-7 * time.Hour), now.Add(17*time.Hour + 13*time.Minute)} {
		at := at
		all, err := s.programmesAt(ctx, channels, at)
		add("on at once "+at.Format(time.Kitchen), all, err)
		next, err := s.guideNowNext(ctx, channels, at, at.Add(6*time.Hour))
		add("now and next "+at.Format(time.Kitchen), next, err)
		one := map[string][]Programme{}
		for _, c := range channels {
			p, ok, err := s.programmeAt(ctx, c, at)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				one[c.ID] = append(one[c.ID], p)
			}
			live, err := s.LiveProgrammes(ctx, c, at)
			if err != nil {
				t.Fatal(err)
			}
			some, err := s.programmes(ctx, c, at, at.Add(5*time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			one[c.ID] = append(append(one[c.ID], live...), some...)
		}
		add("on one channel "+at.Format(time.Kitchen), one, nil)
	}
	var matched []Programme
	err = s.matchImportedProgrammes(ctx, wanted, now, now.Add(3*time.Hour), func(string) bool { return true }, func(_ Channel, p Programme) error {
		matched = append(matched, p)
		return nil
	})
	add("programmes by id", byStart(matched), err)
	rest, err := s.unexpiredGuideProgrammes(ctx, "varied", now, used)
	add("kept from the last refresh", byStart(rest), err)
	src, err := s.storedSourceByID(ctx, "varied")
	if err != nil {
		t.Fatal(err)
	}
	last, err := s.cachedPrimaryLineup(ctx, &src, errors.New("expired"))
	add("last lineup of a login that expired", byStart(last.Guide.Programmes), err)
	for _, q := range []string{"bakery", "ete", "rome paris", "pilot"} {
		hits, err := h.SearchLiveTV(ctx, owner, q, 100)
		add("search "+q, hits, err)
	}
	entries, _, err := s.WatchCandidatesQuery(ctx, owner, WatchQuery{From: now, Until: now.Add(12 * time.Hour), EventWindows: []WatchWindow{{now, now.Add(3 * time.Hour)}},
		EventQueries: []WatchEventQuery{{SideA: []string{"reds"}, SideB: []string{"blues"}}, {Phrases: [][]string{{"the", "match"}}}}})
	add("candidates for a game", entries, err)
	pg := store.DialectOf(s.o.DB) == store.Postgres
	raw := func(name string, read func(func(string, []byte)) error) {
		t.Helper()
		var all []Programme
		err := read(func(id string, data []byte) {
			var p Programme
			if err := decodeAiring(data, &p); err != nil {
				t.Fatal(err)
			}
			p.ID, p.ChannelID = "", id
			all = append(all, p)
		})
		add(name, byStart(all), err)
	}
	from, until := now.UnixMilli(), now.Add(20*time.Hour).UnixMilli()
	raw("head to head", func(emit func(string, []byte)) error {
		return s.searchWatchProgrammesHeadToHead(ctx, pg, []string{"reds"}, []string{"blues"}, from, until, 500, emit)
	})
	raw("by phrase", func(emit func(string, []byte)) error {
		return s.searchWatchProgrammesByPhrase(ctx, pg, []string{"night", "film"}, from, until, 500, emit)
	})
	for _, asc := range []bool{true, false} {
		raw(fmt.Sprint("time slice ", asc), func(emit func(string, []byte)) error {
			return s.scanWatchTimeSliceJoined(ctx, pg, from, until, from, asc, 5000, emit)
		})
	}
	return out
}

func compareGuideAnswers(t *testing.T, what string, want, got map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d answers, want %d", what, len(got), len(want))
	}
	for name, a := range want {
		if b := got[name]; a != b {
			la, lb := strings.Split(a, "\n"), strings.Split(b, "\n")
			i := 0
			for i < len(la) && i < len(lb) && la[i] == lb[i] {
				i++
			}
			t.Errorf("%s, %s: line %d differs\nold:  %s\nlean: %s", what, name, i, strings.Join(la[max(0, i-4):min(i+4, len(la))], "\n"), strings.Join(lb[max(0, i-4):min(i+4, len(lb))], "\n"))
		}
	}
}

// Every read of the guide gives the same answer from the old form, from the
// copy of it, and from a guide that was only ever imported into the lean form.
// Runs on PostgreSQL too with ETHER_TEST_POSTGRES set.
func TestLeanGuideAnswersLikeTheOldForm(t *testing.T) {
	now := time.Date(2026, 11, 25, 20, 10, 0, 0, time.UTC)
	for seed := range uint64(3) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			fill := func(db *sql.DB) *Service {
				t.Helper()
				s := testService(t, Options{DB: db, Now: func() time.Time { return now }})
				cs, g := variedGuide(now, seed)
				for i := range cs {
					cs[i].SourceID = "varied"
				}
				form, err := s.guideForm(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				plan := planProgrammes(g.Programmes)
				src := Source{ID: "varied", Name: "Varied", PlaylistURL: "https://example.invalid/list.m3u"}
				if _, err := s.saveSourceImport(t.Context(), src, Fetched{Channels: cs, Guide: g}, form, plan, nil); err != nil {
					t.Fatal(err)
				}
				owner := &core.User{ID: 1, IsOwner: true}
				h := liveTVHost{s: s}
				page, err := h.CatchUpItems(t.Context(), owner, frontend.CatchUpQuery{Recursive: true, Limit: 8})
				if err != nil || len(page.Items) == 0 {
					t.Fatalf("no catch-up: %v", err)
				}
				for i, item := range page.Items {
					if err := h.CatchUpProgress(t.Context(), owner, item.ID, time.Duration(i+3)*time.Minute, time.Hour, "stopped", time.Minute); err != nil {
						t.Fatal(err)
					}
				}
				if err := h.CatchUpProgress(t.Context(), &core.User{ID: 2}, page.Items[0].ID, 4*time.Minute, time.Hour, "stopped", time.Minute); err != nil && !errors.Is(err, core.ErrNotFound) {
					t.Fatal(err)
				}
				if err := s.buildSearchIndex(t.Context(), true); err != nil {
					t.Fatal(err)
				}
				return s
			}
			db := oldGuideDB(t)
			s := fill(db)
			if form, err := s.guideForm(t.Context()); err != nil || form.lean {
				t.Fatalf("the old form is not read: %v", err)
			}
			old := guideAnswers(t, s, now)
			s.Close()

			if err := store.Migrate(context.Background(), db); err != nil {
				t.Fatal(err)
			}
			s = testService(t, Options{DB: db, Now: func() time.Time { return now }})
			if form, err := s.guideForm(t.Context()); err != nil || !form.lean {
				t.Fatalf("the lean form is not read: %v", err)
			}
			compareGuideAnswers(t, "copied", old, guideAnswers(t, s, now))
			compareGuideAnswers(t, "imported", old, guideAnswers(t, fill(store.OpenTest(t)), now))
		})
	}
}

// guideRows is a stored form of the guide, an airing a line.
func guideRows(t *testing.T, db *sql.DB, form guideForm) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `SELECT source_id,channel_id,start_ms,end_ms,title_key,data FROM `+form.view())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var source, guide string
		var start, end int64
		var key, data []byte
		if err := rows.Scan(&source, &guide, &start, &end, &key, &data); err != nil {
			t.Fatal(err)
		}
		if form.lean {
			key = fmt.Appendf(nil, "%x", key)
		}
		var p Programme
		if err := decodeAiring(data, &p); err != nil {
			t.Fatal(err)
		}
		if p.ChannelID = guide; p.Start.UnixMilli() != start || p.End.UnixMilli() != end {
			t.Fatalf("%s/%s at %d: columns and data disagree", source, guide, start)
		}
		p.ID, p.Start, p.End = "", p.Start.UTC(), p.End.UTC() // every reader names it itself
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s/%s %d-%d %s %s", source, guide, start, end, key, b))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// The copy goes on while a refresh with other times writes both forms. Whichever
// page and turn come after each other, and wherever either is cut off, the copy
// ends as the guide on show.
func TestCopyBesideARefreshThatIsCutOff(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour)
	const channels, each = 12, 200
	parse := func(moved time.Duration, rating string) []Programme {
		_, xml := bigGuide(base.Add(moved), channels, each, func(ch, i int) string {
			if (ch+i)%3 == 0 {
				return rating
			}
			return "TV-G"
		})
		g, err := ParseXMLTV(strings.NewReader(xml))
		if err != nil {
			t.Fatal(err)
		}
		return g.Programmes
	}
	killed := errors.New("killed")
	r := rand.New(rand.NewPCG(3, 1))
	for run := range 12 {
		db := oldGuideDB(t)
		old := guideForm{}
		if _, err := db.ExecContext(t.Context(), `INSERT INTO livetv_sources(id,data) VALUES('big','{"id":"big"}'),('other','{"id":"other"}')`); err != nil {
			t.Fatal(err)
		}
		inTx := func(write func(*sql.Tx) error) error {
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := write(tx); err != nil {
				return err
			}
			return tx.Commit()
		}
		// refresh runs turns turns of an import, or all of them.
		refresh := func(source string, ps []Programme, turns int) {
			t.Helper()
			plan := planProgrammes(slices.Clone(ps))
			_, err := guideImport{source: source, storage: source, form: old, plan: plan, now: base}.apply(t.Context(), db, func(_ int, write func(*sql.Tx) error) error {
				if turns--; turns == -1 {
					return killed
				}
				return inTx(write)
			}, fixedGuideBatch(70), 1000)
			if err != nil && !errors.Is(err, killed) {
				t.Fatal(err)
			}
		}
		refresh("big", parse(0, "TV-PG"), 1000)
		refresh("other", parse(time.Minute, "TV-PG"), 1000)
		// What a server upgraded from before has: nothing in the lean form.
		for _, q := range []string{`DELETE FROM livetv_airings`, `DELETE FROM livetv_airing_channels`} {
			if _, err := db.ExecContext(t.Context(), q); err != nil {
				t.Fatal(err)
			}
		}
		page := copyAirings(store.DialectOf(db))
		cursor, done := "{}", false
		for !done {
			if err := inTx(func(tx *sql.Tx) (err error) {
				cursor, done, err = page(t.Context(), tx, cursor)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if r.IntN(2) == 0 {
				refresh([]string{"big", "other"}[r.IntN(2)], parse(time.Duration(r.IntN(3)*7)*time.Minute, []string{"TV-MA", "TV-14"}[r.IntN(2)]), 1+r.IntN(40))
			}
		}
		want, got := guideRows(t, db, old), guideRows(t, db, guideForm{lean: true})
		if len(want) == 0 || !slices.Equal(want, got) {
			t.Fatalf("run %d: the copy has %d airings, the guide on show %d", run, len(got), len(want))
		}
		var short int
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM livetv_airings a JOIN livetv_airing_channels k ON k.id=a.channel WHERE a.end_ms-a.start_ms>k.longest_ms`).Scan(&short); err != nil || short != 0 {
			t.Fatalf("run %d: %d airings are longer than their channel's longest, %v", run, short, err)
		}
	}
}

// A server from beta 9 or 10 can hold many old guides beside the current one.
// Only the current one is copied. Then the old form is empty, its indexes and
// search are gone, and refreshes and deletions go on in the lean form.
func TestOldGuidesGoWithTheOldForm(t *testing.T) {
	db := oldGuideDB(t)
	now := time.Now().UTC().Truncate(time.Hour)
	s := testService(t, Options{DB: db})
	m3u, xml := bigGuide(now, 3, 60, func(int, int) string { return "TV-G" })
	src := Source{ID: "big", Name: "big", Playlist: m3u, Guide: xml}
	if _, err := s.ImportSource(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	if err := s.buildSearchIndex(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	s.Close()
	for _, q := range []string{
		`INSERT INTO livetv_guide_generations(storage_id,source_id,active) VALUES('current','big',1),('big','big',0),('older','big',0)`,
		`INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data,title_key) SELECT 'current',channel_id,start_ms,end_ms,data,title_key FROM livetv_programmes WHERE source_id='big'`,
		`INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data,title_key) SELECT 'older',channel_id,start_ms+1,end_ms,data,title_key FROM livetv_programmes WHERE source_id='big'`,
		`UPDATE livetv_programmes SET data=REPLACE(data,'Show','Old show') WHERE source_id<>'current'`,
		// More than a turn empties at once.
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<80) INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data,title_key)
			SELECT 'older',channel_id || '-' || i,start_ms,end_ms,data,title_key FROM livetv_programmes CROSS JOIN n WHERE source_id='older'`,
		`INSERT INTO livetv_guide_channels(source_id,guide_id,name) SELECT 'current',guide_id,name FROM livetv_guide_channels WHERE source_id='big'`,
		`DELETE FROM livetv_airings`, `DELETE FROM livetv_airing_channels`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	want := guideRows(t, db, guideForm{})
	if err := store.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if got := guideRows(t, db, guideForm{lean: true}); len(want) != 3*60 || !slices.Equal(want, got) {
		t.Fatalf("%d airings copied, %d on show before", len(got), len(want))
	}
	count := func(query string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), query).Scan(&n); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return n
	}
	if n := count(`SELECT COUNT(*) FROM livetv_programmes`); n != 0 {
		t.Fatalf("%d airings left in the old form", n)
	}
	if store.DialectOf(db) == store.SQLite {
		if n := count(`SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'livetv_search_programme%' OR name LIKE 'livetv_guide_bucket%' OR name LIKE 'livetv_home_bucket%' OR (tbl_name='livetv_programmes' AND sql IS NOT NULL AND type<>'table')`); n != 0 {
			t.Fatalf("%d parts of the old form left", n)
		}
	}
	s = testService(t, Options{DB: db})
	if _, err := s.ImportSource(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT COUNT(*) FROM livetv_active_airings WHERE source_id='big'`); n != 3*60 {
		t.Fatalf("%d airings after a refresh", n)
	}
	if err := s.DeleteSource(t.Context(), "big"); err != nil {
		t.Fatal(err)
	}
	waitGuideCleanup(t, s)
	if n := count(`SELECT COUNT(*) FROM livetv_airings`); n != 0 {
		t.Fatalf("%d airings left of a deleted source", n)
	}
}

// A backup from any time brings its guide back.
func TestGuideComesBackFromEveryBackup(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	for name, prepare := range map[string]string{"before the copy": `DELETE FROM livetv_airings`, "during the copy": `DELETE FROM livetv_airings WHERE id>40`, "after it": ""} {
		t.Run(name, func(t *testing.T) {
			db := oldGuideDB(t)
			if prepare == "" {
				db = store.OpenTest(t)
			}
			s := testService(t, Options{DB: db})
			m3u, xml := bigGuide(now, 3, 60, func(int, int) string { return "TV-G" })
			if _, err := s.ImportSource(t.Context(), Source{ID: "big", Name: "big", Playlist: m3u, Guide: xml}); err != nil {
				t.Fatal(err)
			}
			form, err := s.guideForm(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			s.Close()
			if prepare != "" {
				if _, err := db.ExecContext(t.Context(), prepare); err != nil {
					t.Fatal(err)
				}
			}
			want := guideRows(t, db, form)
			var dump bytes.Buffer
			if err := store.ExportLogical(t.Context(), db, &dump); err != nil {
				t.Fatal(err)
			}
			target := store.OpenTest(t)
			if err := store.ImportLogical(t.Context(), target, bytes.NewReader(dump.Bytes())); err != nil {
				t.Fatal(err)
			}
			if got := guideRows(t, target, guideForm{lean: true}); len(want) != 3*60 || !slices.Equal(want, got) {
				t.Fatalf("%d of %d airings came back", len(got), len(want))
			}
			hits, err := (liveTVHost{s: testService(t, Options{DB: target})}).SearchLiveTV(t.Context(), &core.User{ID: 1, IsOwner: true}, "show 7", 20)
			if err != nil {
				t.Fatal(err)
			}
			_ = hits // the channels' index can still be building; it must not fail
			var old int
			if err := target.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM livetv_programmes`).Scan(&old); err != nil || old != 0 {
				t.Fatalf("%d airings in the old form, %v", old, err)
			}
		})
	}
}

// storedBytes is what the lean guide takes in the database.
func storedBytes(t *testing.T, db *sql.DB) (n int64) {
	t.Helper()
	query := `SELECT (SELECT page_count FROM pragma_page_count)-(SELECT freelist_count FROM pragma_freelist_count)`
	unit := int64(4096)
	if store.DialectOf(db) == store.Postgres {
		query, unit = `SELECT pg_total_relation_size('livetv_airings')+pg_total_relation_size('livetv_airing_channels')`, 1
	}
	if err := db.QueryRowContext(t.Context(), query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n * unit
}

// The TV guide was 33 of the 36 GB of an owner's database. What an airing
// takes, everything that finds it included, has a ceiling, and refreshes that
// change a twentieth of the guide do not let the database grow.
func TestGuideStaysSmall(t *testing.T) {
	var db *sql.DB
	if os.Getenv(store.TestPostgresEnv) != "" {
		db = store.OpenTest(t)
	} else {
		var err error
		if db, err = store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "ether.db")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
	}
	now := time.Now().UTC().Truncate(time.Hour)
	s := testService(t, Options{DB: db, Now: func() time.Time { return now }})
	r := rand.New(rand.NewPCG(11, 1))
	words := strings.Fields(`after the storm a detective returns home and finds her brother gone while two rivals open their kitchens in an old harbour town near the northern border`)
	text := func(n int) string {
		var b strings.Builder
		for b.Len() < n {
			fmt.Fprintf(&b, "%s%d ", words[r.IntN(len(words))], r.IntN(4000))
		}
		return b.String()
	}
	g := XMLGuide{Channels: map[string]Channel{}, Names: map[string][]string{}}
	var cs []Channel
	const channels, each = 150, 100
	for i := range channels {
		id := fmt.Sprintf("channel-%04d.provider.example", i)
		g.Channels[id], g.Names[id] = Channel{GuideID: id, Name: id}, []string{id}
		cs = append(cs, Channel{ID: fmt.Sprintf("c%04d", i), Name: id, Kind: "iptv", GuideID: id, Enabled: true, StreamURL: "https://example.invalid/" + id})
		for j := range each {
			at := now.Add(time.Duration(j) * time.Hour)
			g.Programmes = append(g.Programmes, Programme{ChannelID: id, Start: at, End: at.Add(time.Hour),
				Item: Item{Title: text(20), Summary: text(170), DurationMS: 3600_000, Rating: "TV-PG", Genres: []string{"Series", "Drama"}}})
		}
	}
	refresh := func() {
		t.Helper()
		plan := planProgrammes(slices.Clone(g.Programmes))
		if _, err := s.saveSourceImport(t.Context(), Source{ID: "provider", Name: "Provider"}, Fetched{Channels: cs, Guide: g}, guideForm{lean: true}, plan, nil); err != nil {
			t.Fatal(err)
		}
	}
	empty := storedBytes(t, db)
	refresh()
	full := storedBytes(t, db)
	per := (full - empty) / (channels * each)
	t.Logf("%d bytes an airing", per)
	// The texts themselves are 200 of them. PostgreSQL's rows and text index
	// take more, and its indexes start large.
	ceiling := int64(800)
	if store.DialectOf(db) == store.Postgres {
		ceiling = 1400
	}
	if per > ceiling {
		t.Fatalf("an airing takes %d bytes, at most %d", per, ceiling)
	}
	for round := range 14 {
		for i := range g.Programmes {
			if i%20 == round {
				g.Programmes[i].Item.Summary = text(170)
			}
		}
		refresh()
		if store.DialectOf(db) == store.Postgres {
			// Its own cleaning comes when it finds the time.
			if _, err := db.ExecContext(t.Context(), `VACUUM livetv_airings`); err != nil {
				t.Fatal(err)
			}
		}
	}
	after := storedBytes(t, db)
	t.Logf("%d KB, after 14 refreshes %d KB", (full-empty)>>10, (after-empty)>>10)
	if grown := after - full; grown > (full-empty)*2/5 {
		t.Fatalf("refreshes let the guide grow from %d to %d KB", (full-empty)>>10, (after-empty)>>10)
	}
}

// A channel nobody can watch has the next day of its guide and no more: one
// that is switched off, and one of a guide that no channel follows. Switching
// it on makes the source due, and the refresh brings the rest.
func TestOnlyChannelsInUseHaveTheirWholeGuide(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	var later atomic.Int64
	clock := func() time.Time { return now.Add(time.Duration(later.Load())) }
	_, xml := bigGuide(now, 3, 5*48, func(int, int) string { return "TV-G" }) // five days
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(xml)) }))
	defer up.Close()
	s := testService(t, Options{DB: store.OpenTest(t), Now: clock, HTTPClient: up.Client()})
	playlist := "#EXTM3U\n#EXTINF:-1 tvg-id=\"ch0\",Zero\nhttps://owner.invalid/0.ts\n#EXTINF:-1 tvg-id=\"ch1\",One\nhttps://owner.invalid/1.ts\n"
	src := Source{ID: "own", Name: "Own", Playlist: playlist}
	if _, err := s.ImportSource(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	channels, err := s.Channels(t.Context())
	if err != nil || len(channels) != 2 {
		t.Fatalf("%d channels, %v", len(channels), err)
	}
	for i := range channels {
		channels[i].GuideSourceID = "epg"
		channels[i].Enabled = channels[i].Name == "Zero"
		if channels[i], err = s.SaveChannel(t.Context(), channels[i]); err != nil {
			t.Fatal(err)
		}
	}
	epg := Source{ID: "epg", Name: "Guide", GuideURL: up.URL + "/guide.xml", RefreshHours: 12}
	if _, err := s.ImportSource(t.Context(), epg); err != nil {
		t.Fatal(err)
	}
	stored := func(guide string) (n int) {
		t.Helper()
		if err := s.o.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM livetv_active_airings WHERE source_id='epg' AND channel_id=?`, guide).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	next := func() time.Time {
		t.Helper()
		src, err := s.storedSourceByID(t.Context(), "epg")
		if err != nil {
			t.Fatal(err)
		}
		plan := []Source{src}
		if err := s.planRefresh(t.Context(), plan); err != nil || plan[0].NextRefresh == nil {
			t.Fatalf("no next refresh, %v", err)
		}
		return *plan[0].NextRefresh
	}
	if in, off, unused := stored("ch0"), stored("ch1"), stored("ch2"); in != 5*48 || off != 72 || unused != 72 {
		t.Fatalf("%d airings of a channel in use, %d of one switched off, %d of one nobody has", in, off, unused)
	}
	if at := next(); at.Before(now.Add(11 * time.Hour)) {
		t.Fatalf("due at %v with nothing to bring", at)
	}
	for _, c := range channels {
		if c.Name == "One" {
			c.Enabled = true
			if _, err := s.SaveChannel(t.Context(), c); err != nil {
				t.Fatal(err)
			}
		}
	}
	if at := next(); !at.Equal(now.Add(minRefreshInterval)) {
		t.Fatalf("a channel was switched on, next refresh %v, want half an hour after the last", at)
	}
	later.Store(int64(time.Hour))
	if _, err := s.RefreshSource(t.Context(), "epg"); err != nil {
		t.Fatal(err)
	}
	if n := stored("ch1"); n != 5*48 {
		t.Fatalf("%d airings after the refresh", n)
	}
	if at := next(); at.Before(clock().Add(11 * time.Hour)) {
		t.Fatalf("due again at %v", at)
	}
	// Refreshed every other day, it has more than two days of every channel.
	epg.RefreshHours = 48
	if _, err := s.ImportSource(t.Context(), epg); err != nil {
		t.Fatal(err)
	}
	if n := stored("ch2"); n != 2*61 {
		t.Fatalf("%d airings of a channel nobody has, want those of the next 60 hours", n)
	}
}

// A due refresh waits for the copy of the guide while there is a day of it left,
// and comes when the copy is through or the guide runs out.
func TestDueRefreshWaitsForTheCopy(t *testing.T) {
	db := oldGuideDB(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("PostgreSQL has more than one writer")
	}
	now := time.Now().UTC().Truncate(time.Hour)
	var later atomic.Int64
	var s *Service
	start := func(at time.Duration) { // a service that starts so long after now
		t.Helper()
		later.Store(int64(at))
		s = testService(t, Options{DB: db, Now: func() time.Time { return now.Add(time.Duration(later.Load())) }})
	}
	start(0)
	m3u, xml := bigGuide(now, 3, 3*48, func(int, int) string { return "TV-G" }) // three days
	if _, err := s.ImportSource(t.Context(), Source{ID: "big", Name: "big", Playlist: m3u, Guide: xml}); err != nil {
		t.Fatal(err)
	}
	waits := func() bool {
		t.Helper()
		srcs := []Source{{ID: "big", PlaylistURL: "https://owner.invalid/list.m3u", RefreshHours: 1, UpdatedAt: s.o.Now().Add(-48 * time.Hour)}}
		if err := s.planRefresh(t.Context(), srcs); err != nil {
			t.Fatal(err)
		}
		return srcs[0].NextRefresh.After(s.o.Now())
	}
	later.Store(int64(2 * time.Hour)) // it was read an hour too long ago
	if !waits() {
		t.Error("a refresh runs beside the copy with a day of guide left")
	}
	// A guide that no channel uses waits, unless it was never read.
	unused := []Source{{ID: "epg", GuideURL: "https://owner.invalid/epg.xml", RefreshHours: 1, UpdatedAt: s.o.Now().Add(-48 * time.Hour)}, {ID: "new", GuideURL: "https://owner.invalid/new.xml", RefreshHours: 1}}
	if err := s.planRefresh(t.Context(), unused); err != nil {
		t.Fatal(err)
	}
	if !unused[0].NextRefresh.After(s.o.Now()) {
		t.Error("a guide that no channel uses is refreshed beside the copy")
	}
	list := []Source{{ID: "list", PlaylistURL: "https://owner.invalid/other.m3u", RefreshHours: 1, UpdatedAt: s.o.Now().Add(-48 * time.Hour)}}
	if err := s.planRefresh(t.Context(), list); err != nil {
		t.Fatal(err)
	}
	if list[0].NextRefresh.After(s.o.Now()) {
		t.Error("a list whose channels have their guide elsewhere waits")
	}
	if at := unused[1].NextRefresh; at != nil && at.After(s.o.Now()) {
		t.Errorf("a new source waits until %v", at)
	}
	later.Store(int64(guideCopyWait))
	if waits() {
		t.Error("a refresh waits for a copy that has stood for a day")
	}
	start(guideCopyWait) // again
	if !waits() {
		t.Error("a refresh runs beside the copy after another start")
	}
	// The guide ends after three days. In the first half hour after a start the
	// copy goes first unless it runs out soon, and later only with a day of it.
	for _, tc := range []struct {
		left, started time.Duration
		waits         bool
	}{{3 * time.Hour, time.Minute, true}, {time.Hour, time.Minute, false}, {3 * time.Hour, 31 * time.Minute, false}, {25 * time.Hour, 31 * time.Minute, true}} {
		start(72*time.Hour - tc.left - tc.started)
		later.Store(int64(72*time.Hour - tc.left))
		if waits() != tc.waits {
			t.Errorf("%v after the start with %v of guide left: waits %t", tc.started, tc.left, !tc.waits)
		}
	}
	// On a slow disk the copy goes first for hours, as long as it moves.
	turn := 0
	moves := func() {
		t.Helper()
		turn++
		if _, err := db.ExecContext(t.Context(), `INSERT INTO schema_migration_progress(component,version,cursor) VALUES(?,?,?) ON CONFLICT(component,version) DO UPDATE SET cursor=excluded.cursor`,
			airingsComponent, airingsCopied, fmt.Sprintf(`{"Source":"big","Channel":"turn %d"}`, turn)); err != nil {
			t.Fatal(err)
		}
	}
	const began = 72*time.Hour - 6*time.Hour // six hours of guide are left then
	start(began)
	for at := time.Duration(0); at < 4*time.Hour; at += 5 * time.Minute {
		later.Store(int64(began + at))
		moves()
		if got, want := waits(), at < guideCopyLong; got != want {
			t.Errorf("%v after the start the copy moves: waits %t", at, got)
		}
	}
	start(began)
	for at := time.Duration(0); at < time.Hour; at += 5 * time.Minute {
		later.Store(int64(began + at))
		if at <= 40*time.Minute {
			moves()
		}
		if got, want := waits(), at < 50*time.Minute; got != want {
			t.Errorf("%v after the start the copy stands since 40 minutes: waits %t", at, got)
		}
	}
	start(72*time.Hour - 150*time.Minute) // two and a half hours are left
	for at := time.Duration(0); at < time.Hour; at += 5 * time.Minute {
		later.Store(int64(72*time.Hour - 150*time.Minute + at))
		moves()
		if got, want := waits(), at < 30*time.Minute; got != want {
			t.Errorf("with %v of guide left: waits %t", 150*time.Minute-at, got)
		}
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE schema_migration_progress SET cursor='{}' WHERE component=? AND version=?`, airingsComponent, airingsCopied); err != nil {
		t.Fatal(err)
	}
	start(0)
	later.Store(int64(2 * time.Hour))
	if err := store.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if waits() {
		t.Error("a refresh waits after the copy")
	}
}

// On a disk with little space left the copy takes the room of old guides
// first. Without any it stops, says so, and goes on when there is space.
func TestCopyOnADiskWithLittleSpace(t *testing.T) {
	db, err := store.OpenPath(store.WithMigrationCeiling(context.Background(), map[string]int{airingsComponent: 1, programmesRetired: 0}), filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	insert := func(source, title string, n int) {
		t.Helper()
		for i := range n {
			if _, err := db.ExecContext(t.Context(), `INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data) VALUES(?,'ch',?,?,?)`,
				source, i*60000, (i+1)*60000, `{"item":{"title":"`+title+`"}}`); err != nil {
				t.Fatal(err)
			}
		}
	}
	insert("big", "Current", 700)
	insert("older", "Old", 700)
	for _, q := range []string{`INSERT INTO livetv_sources(id,data) VALUES('big','{}')`, `INSERT INTO livetv_guide_generations(storage_id,source_id,active) VALUES('older','big',0)`} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	free, usage := int64(100<<20), airingDiskFree
	airingDiskFree = func(string) (int64, error) { return free, nil }
	defer func() { airingDiskFree = usage }()
	page := copyAirings(store.SQLite)
	cursor, done := "{}", false
	turn := func() error {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		next, end, err := page(t.Context(), tx, cursor)
		if err != nil {
			return err
		}
		if next == cursor && !end {
			t.Fatal("the cursor stands still")
		}
		cursor, done = next, end
		return tx.Commit()
	}
	count := func(table string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for err = nil; err == nil && !done; err = turn() {
	}
	if err == nil || !strings.Contains(err.Error(), "100 MB free") || !strings.Contains(err.Error(), "when it has 128 MB") {
		t.Fatalf("the copy did not stop: %v", err)
	}
	if old, copied := count("livetv_programmes"), count("livetv_airings"); old != 700 || copied != 0 {
		t.Fatalf("%d airings in the old form, want the 700 on show; %d copied", old, copied)
	}
	free = 130 << 20 // enough for a guide this small
	for !done {
		if err := turn(); err != nil {
			t.Fatal(err)
		}
	}
	if n := count("livetv_airings"); n != 700 {
		t.Fatalf("%d of 700 airings copied", n)
	}
}
