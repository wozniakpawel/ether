package livetv

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/livetv/livetvtest"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestLastProgrammeEndsMatchTheWholeGuide(t *testing.T) {
	s := testService(t, Options{})
	ctx := t.Context()
	programme := func(storage, channel string, start, end int64) {
		t.Helper()
		if _, err := livetvtest.InsertAiring(ctx, s.o.DB, storage, channel, start, end, "{}"); err != nil {
			t.Fatal(err)
		}
	}
	now := guideTestNow.UnixMilli()
	const hour = int64(3600_000)
	programme("long", "news", now, now+2*hour)
	programme("long", "news", now-hour, now+3*hour) // ends last, does not start last
	programme("removed:1:long", "news", now, now+99*hour)
	// The same channel id in another source, and a guide that is over.
	programme("plain", "news", now, now+hour)
	programme("plain", "past", now-9*hour, now-8*hour)
	for i := range 50 {
		programme("plain", fmt.Sprint("unused", i), now, now+hour)
	}

	keys := map[guideKey]bool{{"long", "news"}: true, {"plain", "news"}: true, {"plain", "past"}: true,
		{"plain", "no programmes"}: true, {"no such source", "news"}: true, {"", ""}: true}
	want := map[guideKey]int64{}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT source_id, channel_id, MAX(end_ms) FROM livetv_active_airings GROUP BY source_id, channel_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k guideKey
		var end int64
		if err := rows.Scan(&k.source, &k.guide, &end); err != nil {
			t.Fatal(err)
		}
		if keys[k] {
			want[k] = end
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	got, err := s.lastProgrammeEnds(ctx, keys)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) || len(got) != 3 || got[guideKey{"long", "news"}] != now+3*hour {
		t.Fatalf("got %v, the whole guide says %v", got, want)
	}

	if store.DialectOf(s.o.DB) != store.SQLite {
		return
	}
	plan, err := s.o.DB.QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT `+guideForm{lean: true}.lastEnd("'plain'", "'news'"))
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	var steps strings.Builder
	for plan.Next() {
		var id, parent, unused int
		var detail string
		if err := plan.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		steps.WriteString(detail + "\n")
	}
	if !strings.Contains(steps.String(), "SEARCH p USING INDEX livetv_airings_channel (channel=? AND start_ms>?)") {
		t.Fatalf("a channel's last programme is not read from the index:\n%s", steps.String())
	}
}

func TestGuideRefreshPlanWaitsForTheStartToSettle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(xmltvFixture(4, "short=Short")))
	}))
	defer srv.Close()
	s := testService(t, Options{Now: func() time.Time { return guideTestNow }, HTTPClient: srv.Client()})
	if store.DialectOf(s.o.DB) != store.SQLite {
		// Ether only waits for the start with SQLite. A cluster node looks again
		// after refreshCheckInterval at the latest, plan or no plan.
		t.Skip("the wait for the start is for SQLite servers")
	}
	if _, err := s.ImportSource(t.Context(), Source{ID: "epg", Name: "Guide", GuideURL: srv.URL + "/epg.xml.gz"}); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		settled := make(chan struct{})
		s.o.Settled = settled
		planned := make(chan time.Duration, 1)
		go func() {
			wait, _ := s.nextSourceRefreshWait(t.Context())
			planned <- wait
		}()
		synctest.Wait()
		select {
		case wait := <-planned:
			t.Errorf("planned before the start settled: %v", wait)
			return
		default:
		}
		close(settled)
		if wait := <-planned; wait == refreshCheckInterval {
			t.Errorf("no plan after the start settled: %v", wait)
		}

		s.o.Settled = make(chan struct{})
		stopping, stop := context.WithCancel(t.Context())
		stop()
		if wait, armed := s.nextSourceRefreshWait(stopping); !armed || wait != refreshCheckInterval {
			t.Errorf("a stop while waiting: %v, %v", wait, armed)
		}
	})
}
