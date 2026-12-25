package resolver

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

func usenetRel(id, name string, sizeMB int64) core.Release {
	r := rel(id, name, sizeMB)
	r.Protocol, r.Info = core.ProtocolUsenet, releaseparse.Parse(name)
	return r
}

func fixedRowConfig() config.Config {
	cfg := testCfg()
	cfg.Resolver.SameQualityAlternatives = 2
	cfg.Resolver.AlternativesPerResolution = true
	return cfg
}

func fixedRowRequest() core.ResolveRequest {
	caps := appleTVCaps()
	caps.Protocol, caps.ClientID = "plex", "plex-client"
	return core.ResolveRequest{Title: matrixTitle(), Client: caps, User: &core.User{ID: 7}}
}

func tierRow(height int) string { return versionSlot{Kind: "tier", Height: height}.id() }

// The resolutions a viewer's profile offers stand in Plex's version list from
// the first opening of a title page on, without a search. A row keeps its
// place when a file fills it later.
func TestPlexListsProfileResolutionsWithoutSearch(t *testing.T) {
	uhd := usenetRel("uhd", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-GRP", 40000)
	uhdWeb := usenetRel("uhd-web", "The.Signal.1999.2160p.WEB-DL.H.265.DDP5.1-GRP", 20000)
	hd := usenetRel("hd", "The.Signal.1999.1080p.BluRay.x264.DTS-HD.MA.5.1-GRP", 12000)
	sd := usenetRel("sd", "The.Signal.1999.720p.BluRay.x264-GRP", 4000)
	empty := []plexRow{{tierRow(2160), ""}, {tierRow(1080), ""}, {tierRow(720), ""}}
	savedHD := slices.Clone(empty)
	savedHD[1].file = "hd"
	filled := []plexRow{{tierRow(2160), "uhd"}, {tierRow(1080), "hd"}, {tierRow(720), "sd"}}
	saved := func(rels ...core.Release) Options {
		return Options{SavedVersionCandidates: func(context.Context, *core.Title) []core.Release { return slices.Clone(rels) }}
	}
	for _, c := range []struct {
		name     string
		options  Options
		releases []core.Release
		search   bool
		later    func(*testing.T, *Service, *fakeClock, func() *Service) *Service
		auto     string
		rows     []plexRow
	}{
		{name: "never searched or played", rows: empty},
		// A title played before the update: Ether knows its file, but this
		// version's release set does not exist yet.
		{name: "one version stored earlier", options: saved(hd), auto: "hd", rows: savedHD},
		{name: "search found nothing", search: true, rows: empty},
		{name: "searched", search: true, releases: []core.Release{uhd, uhdWeb, hd, sd}, rows: filled},
		{name: "restarted", search: true, releases: []core.Release{uhd, uhdWeb, hd, sd}, rows: filled,
			later: func(t *testing.T, s *Service, _ *fakeClock, open func() *Service) *Service {
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				return open()
			}},
		{name: "a day later", search: true, releases: []core.Release{uhd, uhdWeb, hd, sd}, rows: filled,
			later: func(_ *testing.T, s *Service, clock *fakeClock, _ func() *Service) *Service {
				clock.add(24 * time.Hour)
				s.dropIdleReleaseSets()
				return s
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := store.OpenTest(t)
			clock := &fakeClock{t: time.Now()}
			indexer := &fakeIndexer{releases: c.releases}
			c.options.Now = clock.now
			open := func() *Service { return New(indexer, fakeHealth{}, db, fixedRowConfig(), c.options) }
			svc := open()
			defer func() { svc.Close() }()
			req := fixedRowRequest()
			if c.search {
				if done := svc.RefillSearchCache(req.Title); done != nil {
					<-done
				}
				if err := svc.flushBookkeeping(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if c.later != nil {
				svc = c.later(t, svc, clock, open)
			}
			searches := indexer.searches.Load()
			// The page reads with labels, the play queue without.
			for _, labels := range []bool{true, true, false} {
				versions, err := svc.VersionSlots(core.WithLocalResponse(t.Context()), req, core.MaxVariants, labels)
				if err != nil || len(versions) == 0 || !versions[0].Auto {
					t.Fatalf("labels %v: %+v, %v", labels, versions, err)
				}
				if got := versions[0].Release.ID; labels && c.auto != "" && got != c.auto {
					t.Fatalf("Auto presents %q, want %q", got, c.auto)
				}
				rows := plexRows(versions)
				if len(rows) < len(c.rows) {
					t.Fatalf("labels %v: rows %v, want %v first", labels, rows, c.rows)
				}
				for i, want := range c.rows {
					if rows[i].id != want.id || labels && rows[i].file != want.file {
						t.Fatalf("labels %v: rows %v, want %v first", labels, rows, c.rows)
					}
				}
				for _, v := range versions[1:] {
					if !labels || v.Release.ID != v.ID {
						continue
					}
					// An empty row names a resolution and nothing of a file.
					if v.Release.Info.Height == 0 || !fixedPositionalRow(v) {
						t.Fatalf("empty row without a resolution: %+v", v)
					}
					if v.Release.Size != 0 || v.Release.Info.VideoCodec != "" || len(v.Info.Streams) != 0 || v.Info.Container != "" || !v.Info.Estimated {
						t.Fatalf("empty row claims facts of a file: %+v", v)
					}
				}
			}
			if n := indexer.searches.Load() - searches; n != 0 {
				t.Fatalf("listing the versions searched %d times", n)
			}
		})
	}
}

// The rows stay within the viewer's profile, and a chosen resolution that no
// file has yet searches when it is played and never plays a higher one.
func TestPlayOfUnfilledPlexResolution(t *testing.T) {
	uhd := usenetRel("uhd", "The.Signal.1999.2160p.WEB-DL.H.265.DDP5.1-GRP", 20000)
	hd := usenetRel("hd", "The.Signal.1999.1080p.WEB-DL.H.264.DDP5.1-GRP", 7000)
	sd := usenetRel("sd", "The.Signal.1999.720p.WEB-DL.H.264.DDP5.1-GRP", 3000)
	onePer := fixedRowConfig()
	onePer.Resolver.OneVersionPerResolution, onePer.Resolver.AlternativesPerResolution, onePer.Resolver.SameQualityAlternatives = true, false, 0
	for _, c := range []struct {
		name     string
		releases []core.Release
		height   int
		want     string
	}{
		{"4K found", []core.Release{uhd, hd, sd}, 2160, "uhd"},
		{"1080p though 4K exists", []core.Release{uhd, hd, sd}, 1080, "hd"},
		{"720p though better ones exist", []core.Release{uhd, hd, sd}, 720, "sd"},
		{"no copy at all", nil, 2160, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			for row, cfg := range map[string]config.Config{
				tierRow(c.height): fixedRowConfig(),
				versionSlot{Kind: "resolution", Height: c.height}.id(): onePer,
			} {
				indexer := &fakeIndexer{releases: c.releases}
				svc := New(indexer, fakeHealth{}, store.OpenTest(t), cfg, Options{})
				defer svc.Close()
				req := fixedRowRequest()
				versions, err := svc.VersionSlots(core.WithLocalResponse(t.Context()), req, core.MaxVariants, true)
				if err != nil || !slices.ContainsFunc(versions, func(v core.ReleaseVariant) bool { return v.ID == row }) {
					t.Fatalf("row not listed: %v, %v", plexRows(versions), err)
				}
				if indexer.searches.Load() != 0 {
					t.Fatal("listing the versions searched")
				}
				// Playback asks for this row and nothing else.
				req.Prefer, req.PreferredOnly = row, true
				res, err := svc.Resolve(core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback), req)
				if c.want == "" {
					if err == nil {
						t.Fatalf("played %s without a copy", res.Release.ID)
					}
					continue
				}
				if err != nil || res.Release.ID != c.want || !res.AcceptsVersion(row) {
					t.Fatalf("Play = %+v, %v; want %s as the picked row", res, err, c.want)
				}
			}
		})
	}
	req := fixedRowRequest()
	req.Client = webCaps()
	req.Client.Protocol, req.Client.ClientID = "plex", "plex-web"
	svc := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), fixedRowConfig(), Options{})
	defer svc.Close()
	versions, err := svc.VersionSlots(core.WithLocalResponse(t.Context()), req, core.MaxVariants, true)
	if err != nil {
		t.Fatal(err)
	}
	checkSameRows(t, "1080p profile", plexRows(versions), []plexRow{{tierRow(1080), ""}, {tierRow(720), ""}})
}

// Vela names versions by handles and lists a resolution only with a file.
func TestVelaListsOnlyFilledResolutions(t *testing.T) {
	req := fixedRowRequest()
	req.Client.Protocol, req.Client.ClientID = "vela", "vela-client"
	svc := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), fixedRowConfig(), Options{})
	defer svc.Close()
	versions, err := svc.VersionSlots(core.WithLocalResponse(t.Context()), req, core.MaxVariants, true)
	if err != nil {
		t.Fatal(err)
	}
	checkSameRows(t, "nothing searched", plexRows(versions), nil)
}

// A server that has just started, or another one of a cluster, is asked to play
// a row by its place in a list that it did not give out. Its plan starts with
// the same rows as the list did.
func TestFreshServerPlansTheListedPlexResolutions(t *testing.T) {
	uhd := usenetRel("uhd", "The.Signal.1999.2160p.UHD.BluRay.x265.DTS-HD.MA.5.1-GRP", 40000)
	onePer := fixedRowConfig()
	onePer.Resolver.OneVersionPerResolution, onePer.Resolver.AlternativesPerResolution, onePer.Resolver.SameQualityAlternatives = true, false, 0
	for name, cfg := range map[string]config.Config{"alternatives per resolution": fixedRowConfig(), "one version per resolution": onePer} {
		for _, searched := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, searched %v", name, searched), func(t *testing.T) {
				db := store.OpenTest(t)
				open := func() *Service {
					return New(&fakeIndexer{releases: []core.Release{uhd}}, fakeHealth{}, db, cfg, Options{})
				}
				ids := func(svc *Service, labels bool) (ids []string) {
					versions, err := svc.VersionSlots(core.WithLocalResponse(t.Context()), fixedRowRequest(), core.MaxVariants, labels)
					if err != nil {
						t.Fatal(err)
					}
					for _, v := range versions {
						if v.Auto || fixedPositionalRow(v) {
							ids = append(ids, v.ID)
						}
					}
					return ids
				}
				svc := open()
				if searched {
					if done := svc.RefillSearchCache(fixedRowRequest().Title); done != nil {
						<-done
					}
					if err := svc.flushBookkeeping(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				listed := ids(svc, true)
				svc.Close()
				svc = open()
				defer svc.Close()
				if planned := ids(svc, false); len(listed) < 4 || !slices.Equal(planned, listed) {
					t.Fatalf("listed %q, planned after the start %q", listed, planned)
				}
			})
		}
	}
}

// The first Play of a resolution nobody searched plays what its own search
// finds, also while the list's rows have no file yet: an indexer has not answered,
// so what was found does not fill them.
func TestFirstPlayOfAResolutionWhileItsRowIsEmpty(t *testing.T) {
	uhd := usenetRel("uhd", "The.Signal.1999.2160p.WEB-DL.H.265.DDP5.1-GRP", 20000)
	hd := usenetRel("hd", "The.Signal.1999.1080p.WEB-DL.H.264.DDP5.1-GRP", 7000)
	onePer := fixedRowConfig()
	onePer.Resolver.OneVersionPerResolution, onePer.Resolver.AlternativesPerResolution, onePer.Resolver.SameQualityAlternatives = true, false, 0
	for row, cfg := range map[string]config.Config{
		tierRow(1080): fixedRowConfig(),
		versionSlot{Kind: "resolution", Height: 1080}.id(): onePer,
	} {
		svc := New(&partialIndexer{fakeIndexer: &fakeIndexer{releases: []core.Release{uhd, hd}}}, fakeHealth{}, store.OpenTest(t), cfg, Options{})
		defer svc.Close()
		req := fixedRowRequest()
		req.Prefer, req.PreferredOnly = row, true
		res, err := svc.Resolve(core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback), req)
		if err != nil || res.Release.ID != "hd" || !res.AcceptsVersion(row) {
			t.Errorf("%s: %+v, %v; want hd as the picked row", row, res, err)
		}
	}
}
