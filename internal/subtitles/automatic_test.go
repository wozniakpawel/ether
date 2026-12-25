package subtitles

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

func automaticFixture() AutomaticPlayback {
	return AutomaticPlayback{Title: episode, Viewer: 1, Playing: true, Languages: []string{"de"}, UnderstoodAudio: []string{"de"}, SelectedAudio: "en", Preferences: Preferences{Mode: "always", Style: "normal"}, Release: "Show.S01E02.1080p.WEB"}
}

func TestAutomaticEligibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*AutomaticPlayback)
		want   string
		reason string
	}{
		{"always", func(*AutomaticPlayback) {}, "de", ""},
		{"Arabic preferred with only English subtitles", func(p *AutomaticPlayback) {
			p.Languages = []string{"ar"}
			p.Streams = []core.StreamInfo{
				{Type: "subtitle", Codec: "subrip", Language: "eng"},
				{Type: "subtitle", Codec: "subrip", Language: "eng", Title: "English SDH"},
				{Type: "subtitle", Codec: "subrip", Language: "eng", Title: "English SDH"},
			}
		}, "ar", ""},
		{"prepare", func(p *AutomaticPlayback) { p.Playing = false }, "", "not_playing"},
		{"manual", func(p *AutomaticPlayback) { p.Manual = true }, "", "manual_selection"},
		{"missing title", func(p *AutomaticPlayback) { p.Title = nil }, "", "missing_title"},
		{"invalid viewer", func(p *AutomaticPlayback) { p.Viewer = 0 }, "", "invalid_viewer"},
		{"missing release", func(p *AutomaticPlayback) { p.Release = "" }, "", "unknown_release"},
		{"off", func(p *AutomaticPlayback) { p.Preferences.Mode = "off" }, "", "subtitle_mode_off"},
		{"forced mode", func(p *AutomaticPlayback) { p.Preferences.Mode = "forced-only" }, "", "subtitle_mode_forced_only"},
		{"unknown mode", func(p *AutomaticPlayback) { p.Preferences.Mode = "" }, "", "unsupported_subtitle_mode"},
		{"forced style", func(p *AutomaticPlayback) { p.Preferences.Style = "forced" }, "", "forced_subtitle_style"},
		{"foreign", func(p *AutomaticPlayback) { p.Preferences.Mode = "foreign-only" }, "de", ""},
		{"foreign with embedded forced track still fetches full subtitles", func(p *AutomaticPlayback) {
			p.Preferences.Mode = "foreign-only"
			p.Streams = []core.StreamInfo{{Type: "subtitle", Codec: "srt", Language: "de", Forced: true}}
		}, "de", ""},
		{"understood", func(p *AutomaticPlayback) { p.Preferences.Mode = "foreign-only"; p.SelectedAudio = "de" }, "", "selected_audio_language_understood"},
		{"understood without embedded forced track does not fetch", func(p *AutomaticPlayback) {
			p.Preferences.Mode = "foreign-only"
			p.SelectedAudio = "de"
			p.Streams = nil
		}, "", "selected_audio_language_understood"},
		{"unknown audio", func(p *AutomaticPlayback) { p.Preferences.Mode = "foreign-only"; p.SelectedAudio = "" }, "", "unknown_selected_audio_language"},
		{"no understood languages", func(p *AutomaticPlayback) { p.Preferences.Mode = "foreign-only"; p.UnderstoodAudio = nil }, "", "no_understood_audio_languages"},
		{"no preferences", func(p *AutomaticPlayback) { p.Languages = nil }, "", "no_preferred_languages"},
		{"remembered language without configured preferences", func(p *AutomaticPlayback) {
			p.Languages = nil
			p.Remembered = &trackprefs.Choice{Language: "en"}
		}, "en", ""},
		{"invalid preferences", func(p *AutomaticPlayback) { p.Languages = []string{"und"} }, "", "no_valid_preferred_language"},
		{"covered", func(p *AutomaticPlayback) {
			p.Streams = []core.StreamInfo{{Type: "subtitle", Codec: "srt", Language: "de"}}
		}, "", "preferred_language_covered"},
		{"bitmap does not cover", func(p *AutomaticPlayback) {
			p.Streams = []core.StreamInfo{{Type: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "de"}}
		}, "de", ""},
		{"unknown codec does not cover", func(p *AutomaticPlayback) { p.Streams = []core.StreamInfo{{Type: "subtitle", Language: "de"}} }, "de", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := automaticFixture()
			tc.change(&p)
			languages, reason := automaticLanguages(p)
			if got := strings.Join(languages, ","); got != tc.want || reason != tc.reason {
				t.Fatalf("eligibility = (%q, %q), want (%q, %q)", got, reason, tc.want, tc.reason)
			}
		})
	}
}

func TestAutomaticRememberedSubtitleFromEarlierEpisode(t *testing.T) {
	ctx := context.Background()
	prefs := trackprefs.New(store.OpenTest(t))
	first, next := core.EpisodeKey(1, 1, 1), core.EpisodeKey(1, 1, 2)
	english := core.StreamInfo{Type: "subtitle", Codec: "srt", Language: "en"}
	forcedEnglish := english
	forcedEnglish.Forced = true
	for i, tc := range []struct {
		name     string
		remember bool
		track    *core.StreamInfo
		streams  []core.StreamInfo
		manual   bool
		want     string
		reason   string
	}{
		{name: "no memory keeps the effective language order", want: "de,en,ja"},
		{name: "missing remembered language", remember: true, track: &english, want: "en"},
		{name: "remembered language already covered", remember: true, track: &english, streams: []core.StreamInfo{english}, reason: "preferred_language_covered"},
		{name: "forced track does not cover normal preference", remember: true, track: &english, streams: []core.StreamInfo{forcedEnglish}, want: "en"},
		{name: "remembered off", remember: true, reason: "remembered_off"},
		{name: "current manual selection wins", remember: true, track: &english, manual: true, reason: "manual_selection"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := automaticFixture()
			p.Viewer = int64(i + 1)
			rules := trackprefs.Default()
			rules.SubtitleMode = "always"
			rules.SubtitleLanguages = []string{"de", "en"}
			if err := prefs.PutRules(ctx, p.Viewer, rules); err != nil {
				t.Fatal(err)
			}
			if tc.remember {
				if err := prefs.Remember(ctx, p.Viewer, first, "subtitle", tc.track); err != nil {
					t.Fatal(err)
				}
			}
			rules, _, remembered, err := prefs.AutomaticSubtitleRules(ctx, p.Viewer, next, "ja", trackprefs.Scope{})
			if err != nil {
				t.Fatal(err)
			}
			p.Languages, p.Streams, p.Manual, p.Remembered = rules.SubtitleLanguages, tc.streams, tc.manual, remembered
			p.Preferences = Preferences{Mode: rules.SubtitleMode, Style: rules.SubtitleStyle}
			languages, reason := automaticLanguages(p)
			if got := strings.Join(languages, ","); got != tc.want || reason != tc.reason {
				t.Fatalf("got language %q reason %q, want language %q reason %q", got, reason, tc.want, tc.reason)
			}
		})
	}
}

func TestAutomaticDownloadCacheAndManualVeto(t *testing.T) {
	ctx := context.Background()
	f := newOSFake(t)
	svc := newSvc(t, f, config.OpenSubtitles{}, t.TempDir())
	budget := NewAutomaticBudget(store.OpenTest(t))
	p := automaticFixture()
	var attached core.StreamInfo
	target := AutomaticTarget{Current: func(context.Context) (AutomaticPlayback, error) { return p, nil }, Attach: func(_ context.Context, _ AutomaticPlayback, st core.StreamInfo) error { attached = st; return nil }}
	if err := svc.RunAutomatic(ctx, budget, target); err != nil {
		t.Fatal(err)
	}
	if attached.Language != "de" || f.downloads.Load() != 1 || f.searches.Load() != 1 {
		t.Fatal(attached, f.downloads.Load(), f.searches.Load())
	}
	r, _, err := svc.OpenFormat(attached.ExternalURL, "vtt")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(r)
	r.Close()
	if err != nil || !strings.Contains(string(raw), "Hallo") {
		t.Fatal(string(raw), err)
	}
	if err = svc.RunAutomatic(ctx, NewAutomaticBudget(budget.db), target); err != nil {
		t.Fatal(err)
	}
	if f.downloads.Load() != 1 || f.searches.Load() != 1 {
		t.Fatal("cache consumed provider")
	}
	// A different viewer's current manual-off choice prevents even search.
	p.Viewer = 2
	p.Manual = true
	if err = svc.RunAutomatic(ctx, budget, target); err != nil {
		t.Fatal(err)
	}
	if f.searches.Load() != 1 {
		t.Fatal("manual choice searched")
	}
}

func TestAutomaticQuotaRestsAndManualStillWorks(t *testing.T) {
	ctx := context.Background()
	f := newOSFake(t)
	f.quota = true
	svc := newSvc(t, f, config.OpenSubtitles{}, t.TempDir())
	budget := NewAutomaticBudget(store.OpenTest(t))
	p := automaticFixture()
	target := AutomaticTarget{Current: func(context.Context) (AutomaticPlayback, error) { return p, nil }, Attach: func(context.Context, AutomaticPlayback, core.StreamInfo) error {
		t.Fatal("attached quota failure")
		return nil
	}}
	if err := svc.RunAutomatic(ctx, budget, target); !errors.Is(err, ErrQuota) {
		t.Fatal(err)
	}
	if err := svc.RunAutomatic(ctx, NewAutomaticBudget(budget.db), target); err != nil {
		t.Fatal(err)
	}
	if f.downloads.Load() != 1 {
		t.Fatal("quota retried", f.downloads.Load())
	}
	status, err := budget.Status(ctx, p.Viewer, p.Title.Key, "de")
	if err != nil || status.Spent || status.Status != "quota" || time.Until(status.RetryAt) < 5*time.Hour {
		t.Fatal(status, err)
	}
	// Manual search stays available even while the automatic provider pause is active.
	if _, err := svc.SearchOnDemand(ctx, p.Title, "fr", p.Release); err != nil {
		t.Fatal(err)
	}
	if f.searches.Load() != 2 {
		t.Fatal("manual search suppressed")
	}
}

func TestAutomaticDownloadsMissingPreferredLanguages(t *testing.T) {
	ctx := t.Context()
	f := newOSFake(t)
	svc := newSvc(t, f, config.OpenSubtitles{}, t.TempDir())
	budget := NewAutomaticBudget(store.OpenTest(t))
	p := automaticFixture()
	p.Languages = []string{"en", "hu", "de", "hun"}
	p.Streams = []core.StreamInfo{{Type: "subtitle", Codec: "srt", Language: "eng"}}
	var attached []string
	target := AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach: func(_ context.Context, _ AutomaticPlayback, track core.StreamInfo) error {
			attached = append(attached, track.Language)
			return nil
		},
	}
	if err := svc.RunAutomatic(ctx, budget, target); err != nil {
		t.Fatal(err)
	}
	if strings.Join(attached, ",") != "hu,de" || f.searches.Load() != 2 || f.downloads.Load() != 2 {
		t.Fatalf("attached %v, searches %d, downloads %d", attached, f.searches.Load(), f.downloads.Load())
	}
}

type automaticPlugin struct {
	searches, picks, downloads int
}

func (*automaticPlugin) ID() string { return "fixture" }

func (p *automaticPlugin) Search(_ context.Context, _ *core.Title, lang, hash string, size int64) ([]Candidate, error) {
	p.searches++
	return []Candidate{
		{FileID: 100, Language: lang, Release: "Different.Edition", Provider: "Fixture", PluginID: p.ID()},
		{FileID: 101, Language: lang, Release: "Fixture File", Provider: "Fixture", PluginID: p.ID(), HashMatch: hash == "0000000000000001" && size == 42},
	}, nil
}

type automaticPickKey struct{}

func (p *automaticPlugin) Pick(ctx context.Context, _ *core.Title, candidate Candidate) (context.Context, error) {
	p.picks++
	return context.WithValue(ctx, automaticPickKey{}, candidate.FileID), nil
}

func (p *automaticPlugin) Download(ctx context.Context, candidate Candidate) ([]byte, error) {
	p.downloads++
	if picked, _ := ctx.Value(automaticPickKey{}).(int64); picked != 101 || picked != candidate.FileID {
		return nil, errors.New("download did not use the matching provider offer")
	}
	return []byte("1\n00:00:01,000 --> 00:00:02,000\nSzia\n"), nil
}

func TestAutomaticUsesPluginAndCachesForReplay(t *testing.T) {
	ctx := t.Context()
	svc := New(Options{CacheDir: t.TempDir()})
	plugin := &automaticPlugin{}
	svc.RegisterPluginProvider(plugin)
	budget := NewAutomaticBudget(store.OpenTest(t))
	p := automaticFixture()
	p.Languages = []string{"en", "hu"}
	p.Streams = []core.StreamInfo{{Type: "subtitle", Codec: "srt", Language: "eng"}}
	const hash = "0000000000000001"
	svc.RememberVideoHash(p.Title.Key, p.Release, hash, 42)
	var attached core.StreamInfo
	target := AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach: func(_ context.Context, _ AutomaticPlayback, track core.StreamInfo) error {
			attached = track
			return nil
		},
	}
	if err := svc.RunAutomatic(ctx, budget, target); err != nil {
		t.Fatal(err)
	}
	tracks, err := svc.SidecarsWithHash(ctx, p.Title, &core.User{SubtitleLanguages: p.Languages}, p.Streams, p.Release, hash, p.Preferences)
	if err != nil || len(tracks) != 1 || tracks[0].Language != "hu" || tracks[0].ExternalURL != attached.ExternalURL || tracks[0].ProviderTitle != "Fixture" {
		t.Fatal("cached tracks", tracks, err)
	}
	if err := svc.RunAutomatic(ctx, NewAutomaticBudget(budget.db), target); err != nil {
		t.Fatal(err)
	}
	if plugin.searches != 1 || plugin.picks != 1 || plugin.downloads != 1 {
		t.Fatalf("provider calls: %+v", plugin)
	}
}

func TestAutomaticRetriesUnspentLanguageAfterProviderPause(t *testing.T) {
	ctx := t.Context()
	f := newOSFake(t)
	now := time.Now()
	svc := New(Options{Config: config.OpenSubtitles{Enabled: true, APIKey: "k"}, CacheDir: t.TempDir(), BaseURL: f.srv.URL, Now: func() time.Time { return now }})
	budget := NewAutomaticBudget(store.OpenTest(t))
	p := automaticFixture()
	target := AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach:  func(context.Context, AutomaticPlayback, core.StreamInfo) error { return nil },
	}
	if err := budget.Pause(ctx, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := svc.RunAutomatic(ctx, budget, target); err != nil || f.searches.Load() != 0 {
		t.Fatal("searched paused provider", f.searches.Load(), err)
	}
	now = now.Add(time.Minute)
	if err := svc.RunAutomatic(ctx, budget, target); err != nil || f.downloads.Load() != 1 {
		t.Fatal("pause retained after deadline", f.downloads.Load(), err)
	}
}

// A debrid or Usenet release rarely has a subtitle filed under its exact
// name. Automatic playback then takes the best-ranked subtitle of the same
// edition, which the caller aligns to the source, instead of none.
func TestAutomaticTakesNearestReleaseOfTheSameEdition(t *testing.T) {
	ctx := context.Background()
	f := newOSFake(t)
	svc := newSvc(t, f, config.OpenSubtitles{}, t.TempDir())
	svc.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	budget := NewAutomaticBudget(store.OpenTest(t))
	p := automaticFixture()
	p.Release = "Show.S01E02.2160p.WEBRip.x265-Group"
	var attached core.StreamInfo
	missed := ""
	target := AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach:  func(_ context.Context, _ AutomaticPlayback, st core.StreamInfo) error { attached = st; return nil },
		NoMatch: func(lang string) { missed = lang },
	}
	if err := svc.RunAutomatic(ctx, budget, target); err != nil {
		t.Fatal(err)
	}
	if attached.Language != "de" || f.searches.Load() != 1 || f.downloads.Load() != 1 || missed != "" {
		t.Fatalf("nearest release: track=%+v searches=%d downloads=%d missed=%q", attached, f.searches.Load(), f.downloads.Load(), missed)
	}
}

// A subtitle for the theatrical cut is never taken for an extended one, whose
// running time differs: the lookup still ends in no_match.
func TestAutomaticNearestReleaseKeepsTheEdition(t *testing.T) {
	ctx := context.Background()
	f := newOSFake(t)
	svc := newSvc(t, f, config.OpenSubtitles{}, t.TempDir())
	svc.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	budget := NewAutomaticBudget(store.OpenTest(t))
	p := automaticFixture()
	p.Release = "Show.S01E02.Extended.1080p.WEB-Group"
	attached := false
	missed := ""
	target := AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach:  func(context.Context, AutomaticPlayback, core.StreamInfo) error { attached = true; return nil },
		NoMatch: func(lang string) { missed = lang },
	}
	if err := svc.RunAutomatic(ctx, budget, target); err != nil {
		t.Fatal(err)
	}
	if attached || f.downloads.Load() != 0 || missed != "de" {
		t.Fatalf("theatrical subtitle taken for an extended cut: attached=%v downloads=%d missed=%q", attached, f.downloads.Load(), missed)
	}
}

func TestSameEdition(t *testing.T) {
	const unmarked = "Movie.2010.720p.WEB"
	for _, label := range []string{"Extended", "Unrated", "Uncut", "Directors.Cut", "Ultimate", "Redux", "IMAX", "Theatrical", "Final.Cut", "Special.Edition", "Remastered"} {
		t.Run(label, func(t *testing.T) {
			marked := "Movie.2010." + label + ".1080p.BluRay"
			if sameEdition(marked, Candidate{Release: unmarked}) || sameEdition(unmarked, Candidate{Release: marked}) {
				t.Fatal("explicit edition matched an unmarked release")
			}
			if !sameEdition(marked, Candidate{FileName: "Movie 2010 " + label + " DVDRip.srt"}) {
				t.Fatal("matching editions rejected")
			}
		})
	}

	for _, tc := range []struct {
		release, candidate string
		want               bool
	}{
		{"Movie.2010.1080p.WEB-DL", "Movie.2010.720p.BluRay.x264", true},
		{"Movie.2010.Extended.1080p.BluRay", "Movie 2010 EXTENDED BRRip", true},
		{"Movie.2010.Extended.1080p.BluRay", "Movie.2010.1080p.BluRay", false},
		{"Movie.2010.1080p.BluRay", "Movie.2010.Directors.Cut.1080p", false},
		{"Movie 2010 Director's Cut 1080p", "Movie.2010.Directors.Cut.720p", true},
		{"Movie 2010 Director’s Cut 1080p", "Movie.2010.Directors.Cut.720p", true},
		{"The.Final.Cut.2010.1080p", "The.Final.Cut.2010.Extended.720p", false},
		{"Movie.2010.Special.Feature.1080p", "Movie.2010.720p", true},
		{"Movie.2010.Unrated.1080p", "Movie.2010.Extended.1080p", false},
	} {
		if got := sameEdition(tc.release, Candidate{Release: tc.candidate}); got != tc.want {
			t.Errorf("sameEdition(%q, %q) = %v, want %v", tc.release, tc.candidate, got, tc.want)
		}
	}
}

func TestAutomaticCandidatePrefersExactRelease(t *testing.T) {
	const release = "Movie.2010.1080p.WEB"
	candidates := []Candidate{
		{FileID: 1, Language: "en", AITranslated: true, HashMatch: true},
		{FileID: 2, Language: "en", AITranslated: true, Release: "Movie.2010.720p"},
		{FileID: 3, Language: "en", Release: "Movie.2010.IMAX.720p"},
		{FileID: 4, Language: "en", Release: "Movie.2010.720p"},
		{FileID: 5, Language: "en", Releases: []string{"Movie.2010.WEB.1080p.srt"}},
	}
	for _, exact := range []Candidate{
		candidates[4],
		{FileID: 5, Language: "en", FileName: release + ".srt"},
		{FileID: 5, Language: "en", HashMatch: true},
	} {
		candidates[4] = exact
		if got, fallback := automaticCandidate(release, "en", Preferences{}, candidates); got != &candidates[4] || fallback {
			t.Fatalf("exact match %+v lost to %+v", exact, got)
		}
	}
	if got, fallback := automaticCandidate(release, "en", Preferences{}, candidates[:4]); got != &candidates[3] || !fallback {
		t.Fatalf("wrong fallback: %+v", got)
	}
}
