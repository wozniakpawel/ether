package livetv

import (
	"testing"
	"time"
)

func waitFigures(t *testing.T, s *Service, source string) sourceFigures {
	t.Helper()
	for {
		figures, err := s.storedFigures(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if f, ok := figures[source]; ok {
			return f
		}
		time.Sleep(time.Millisecond)
	}
}

// The console's Live TV pages read nothing of the guide itself, however large it
// is: they answer without its table. What no refresh has stored yet is left out
// and counted behind the page, and comes to the same.
func TestLiveTVPagesDoNotReadTheGuide(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour)
	s := testService(t, Options{})
	m3u, xml := bigGuide(base, 3, 30, func(int, int) string { return "TV-G" })
	if _, err := s.ImportSource(t.Context(), Source{ID: "big", Name: "big", Playlist: m3u, Guide: xml}); err != nil {
		t.Fatal(err)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := s.o.DB.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	pages := func() Source {
		t.Helper()
		srcs, err := s.Sources(t.Context())
		if err != nil || len(srcs) != 1 {
			t.Fatalf("%d sources, %v", len(srcs), err)
		}
		coverage, err := s.Coverage(t.Context())
		if err != nil || len(coverage) != 3 || coverage[0].Programmes != nil || coverage[0].Until == nil || !coverage[0].Until.Equal(base.Add(15*time.Hour)) {
			t.Fatalf("coverage %+v, %v", coverage, err)
		}
		page, err := s.ChannelPage(t.Context(), ChannelPageQuery{})
		if err != nil || len(page.Channels) != 3 || page.Counts.Missing != 0 || !page.Coverage[page.Channels[0].ID] {
			t.Fatalf("channels %+v, %v", page, err)
		}
		return srcs[0]
	}
	stored := waitFigures(t, s, "big")
	exec(`ALTER TABLE livetv_airings RENAME TO away`)
	src := pages()
	if src.ProgrammeCount != 90 || src.GuideChannelCount != 3 || src.GuideFrom == nil || !src.GuideFrom.Equal(base) || src.GuideUntil == nil || !src.GuideUntil.Equal(base.Add(15*time.Hour)) || src.NextRefresh != nil && src.NextRefresh.Before(base) {
		t.Fatalf("the source shows %+v", src)
	}
	exec(`DELETE FROM livetv_source_refresh WHERE id LIKE 'figures:%'`)
	if src := pages(); src.ProgrammeCount != 0 || src.GuideUntil != nil {
		t.Fatalf("figures nobody has counted: %+v", src)
	}
	exec(`ALTER TABLE away RENAME TO livetv_airings`)
	pages() // has them counted
	for len(mustFigures(t, s)) == 0 {
		time.Sleep(time.Millisecond)
		pages()
	}
	if counted := waitFigures(t, s, "big"); counted != stored {
		t.Fatalf("counted %+v, the refresh stored %+v", counted, stored)
	}
	if err := s.DeleteSource(t.Context(), "big"); err != nil {
		t.Fatal(err)
	}
	if n := len(mustFigures(t, s)); n != 0 {
		t.Fatalf("figures of %d sources are left", n)
	}
}

func mustFigures(t *testing.T, s *Service) map[string]sourceFigures {
	t.Helper()
	figures, err := s.storedFigures(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return figures
}
