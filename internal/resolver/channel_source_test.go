package resolver

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestReadyUHDChannelOpeningUsesAuthorizedNativeAndCachedSources(t *testing.T) {
	ctx := t.Context()
	title := matrixTitle()
	local := withParsed(rel("local-uhd", "The.Signal.1999.2160p.WEB-DL.H.265-GRP.mkv", 8000))
	local.Protocol, local.GUID = "direct", "local-file:42"
	local.TitleIDs, local.TitleIDsEchoed = title.IDs, true
	ordinary := withParsed(rel("ordinary", "The.Signal.1999.1080p.WEB-DL.H.264-GRP", 2400))
	remote := withParsed(rel("cached-uhd", "The.Signal.1999.2160p.WEB-DL.H.265-GRP", 8000))
	remote.Protocol, remote.InfoHash = core.ProtocolTorrent, hashA
	idx := &nativeLocalTestIndexer{localLib: 7, localRel: local, remote: remote}
	cfg := testCfg()
	cfg.Quality.Default = "4K"
	s := New(idx, fakeHealth{}, nil, cfg, Options{})
	defer s.Close()
	s.rememberSearchResults(searchRequestFor(title), []core.Release{ordinary, remote})
	s.markVerified(ctx, ordinary.ID)
	req := core.ResolveRequest{Title: title, User: &core.User{ID: 2, AllowedLibraries: []core.LibraryID{7}}, Client: webCaps()}
	req.Client.BroadcastBitrateKbps = 6000
	req.Client.BroadcastPreloadSource, req.Client.BroadcastSourceMaxHeight = true, 2160
	req.Client.MaxHeight, req.Client.MaxBitrateKbps = 2160, 0
	req.Client.VideoCodecs = []string{"h264", "hevc"}

	if got, ok := s.ReadyChannelRelease(ctx, req); !ok || got.ID != local.ID {
		t.Fatalf("authorized local inventory: %q (%v)", got.ID, ok)
	}
	req.Client.BroadcastReadyRelease = local.ID
	if got, err := s.ResolveReadyChannel(ctx, req); err != nil || got.Release.ID != local.ID {
		t.Fatalf("exact local source: %#v (%v)", got, err)
	}
	req.User = &core.User{ID: 2, AllowedLibraries: []core.LibraryID{8}}
	if got, err := s.ResolveReadyChannel(ctx, req); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("revoked local grant was still usable: %#v (%v)", got, err)
	}
	req.Client.BroadcastReadyRelease = ""
	if got, ok := s.ReadyChannelRelease(ctx, req); ok {
		t.Fatalf("unready remote or non-UHD source returned: %q", got.ID)
	}
	s.SetSourceSignals(cachedSet{hashA: true})
	if got, ok := s.ReadyChannelRelease(ctx, req); !ok || got.ID != remote.ID {
		t.Fatalf("cached debrid source: %q (%v)", got.ID, ok)
	}
	req.Client.BroadcastReadyRelease = remote.ID
	if got, err := s.ResolveReadyChannel(ctx, req); err != nil || got.Release.ID != remote.ID {
		t.Fatalf("exact debrid source: %#v (%v)", got, err)
	}
	s.ObserveSourceStall(remote, 100_000)
	if got, err := s.ResolveReadyChannel(ctx, req); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("stall should leave the ordinary tune in charge: %#v (%v)", got, err)
	}

	cfg.Resolver.SourcePreference, cfg.Resolver.SourceAlwaysFirst = PreferUsenet, true
	us := New(idx, fakeHealth{}, nil, cfg, Options{})
	defer us.Close()
	us.SetSourceSignals(cachedSet{hashA: true})
	news := withParsed(rel("usenet-uhd", "The.Signal.1999.2160p.WEB-DL.H.265-USENET", 8000))
	news.Protocol = core.ProtocolUsenet
	us.rememberSearchResults(us.titleSearchRequest(title), []core.Release{remote, news})
	us.markVerified(ctx, news.ID)
	req.User = &core.User{ID: 2, AllowedLibraries: []core.LibraryID{7}}
	req.Client.BroadcastReadyRelease = ""
	if got, ok := us.ReadyChannelRelease(ctx, req); !ok || got.ID != news.ID {
		t.Fatalf("Always Usenet ready 4K selected %q (%v), want %q", got.ID, ok, news.ID)
	}
	req.Client.BroadcastReadyRelease = local.ID
	if got, err := us.ResolveReadyChannel(ctx, req); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("ready opening ignored the new Usenet-only policy: %#v (%v)", got, err)
	}
}

// Broadcast selection must never promote a verified REMUX above a source
// that can actually feed the clock; throughput never relaxes the envelope.
func TestChannelSourceAdmission(t *testing.T) {
	idx := &accountThroughputIndexer{rate: 100_000}
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{Now: func() time.Time { return now }})
	defer svc.Close()
	title := matrixTitle()
	caps := webCaps()
	caps.BroadcastBitrateKbps = 6000
	caps.MaxBitrateKbps = 6000
	small := rel("small", "The.Signal.1999.1080p.WEB-DL.H.264-GRP", 3000)
	small.Protocol = core.ProtocolTorrent
	heavy := rel("remux", "The.Signal.1999.1080p.BluRay.REMUX.H.264-GRP", 39000)
	if !svc.ChannelSourceAllowed(t.Context(), small, caps, title) || svc.ChannelSourceAllowed(t.Context(), heavy, caps, title) {
		t.Fatal("passive account estimate changed the rendition envelope")
	}
	for range 3 {
		svc.ObserveSourceDelivery(small, 100_000)
		now = now.Add(3 * time.Second)
	}
	if !svc.ChannelSourceAllowed(t.Context(), small, caps, title) {
		t.Fatal("demand-limited release reads rejected a broadcast input")
	}
	idx.rate = 10_000_000
	if svc.ChannelSourceAllowed(t.Context(), heavy, caps, title) {
		t.Fatal("measured headroom admitted a forbidden remux")
	}
	svc.ObserveSourceStall(small, 100_000)
	if svc.ChannelSourceAllowed(t.Context(), small, caps, title) {
		t.Fatal("small source with a recent stall was admitted")
	}
	now = now.Add(3 * time.Minute)
	if !svc.ChannelSourceAllowed(t.Context(), small, caps, title) {
		t.Fatal("stale delivery poisoned selection")
	}

	t.Run("copies a channel doesn't open are told apart from none, and are its last resort", func(t *testing.T) {
		for _, tc := range []struct {
			release core.Release
			over    bool
			runtime time.Duration
		}{{rel("large", "The.Signal.1999.1080p.BluRay.H.264-GRP", 9000), true, title.Runtime}, {rel("remux", "The.Signal.1999.1080p.BluRay.REMUX.H.264-GRP", 30000), true, title.Runtime},
			{rel("length", "The.Signal.1999.1080p.BluRay.H.264-GRP", 9000), true, 0}, {rel("other", "Another.Film.2004.1080p.BluRay.H.264-GRP", 9000), false, title.Runtime}} {
			title := *title
			title.Runtime = tc.runtime
			cfg := testCfg()
			cfg.Quality.Default = "4K" // it allows a remux
			svc := New(&fakeIndexer{releases: []core.Release{tc.release}}, fakeHealth{}, nil, cfg, Options{})
			_, err := svc.Resolve(t.Context(), core.ResolveRequest{Title: &title, Client: caps})
			var limit *core.ChannelSourceLimitError
			if !errors.Is(err, core.ErrNotAvailable) || errors.As(err, &limit) != tc.over {
				t.Fatalf("%s: %v", tc.release.ID, err)
			}
			if tc.over {
				last := caps
				last.BroadcastBitrateKbps, last.MaxBitrateKbps, last.BroadcastLastResort = limit.NeedsKbps, limit.NeedsKbps, true
				if res, err := svc.Resolve(t.Context(), core.ResolveRequest{Title: &title, Client: last}); err != nil || res.Release.ID != tc.release.ID {
					t.Fatalf("%s as the last resort at %d kbps: %v", tc.release.ID, limit.NeedsKbps, err)
				}
			}
			svc.Close()
		}
	})

	t.Run("substitution requires fresh verified budget-fitting cached source", func(t *testing.T) {
		idx := &fakeIndexer{}
		svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
		ctx := context.Background()
		small.InfoHash = "cached-film"
		small.DebridCached = []string{"torbox"}
		svc.rememberSearchResults(searchRequestFor(title), []core.Release{heavy, small})
		req := core.ResolveRequest{Title: title, Client: caps}
		if _, ok := svc.ReadyChannelRelease(ctx, req); ok {
			t.Fatal("unverified source marked ready")
		}
		svc.markVerified(ctx, small.ID)
		svc.markVerified(ctx, heavy.ID)
		got, ok := svc.ReadyChannelRelease(ctx, req)
		if !ok || got.ID != small.ID {
			t.Fatalf("ready source=%s ok=%v", got.ID, ok)
		}
		entry := svc.verified[small.ID]
		entry.at = svc.now().Add(-6 * time.Minute)
		svc.verified[small.ID] = entry
		if _, ok := svc.ReadyChannelRelease(ctx, req); ok {
			t.Fatal("stale health evidence admitted substitute")
		}
		svc.markVerified(ctx, small.ID)
		req.Prefer = small.ID
		if _, err := svc.ResolveReadyChannel(ctx, req); err != nil {
			t.Fatal(err)
		}
		if idx.searches.Load() != 0 {
			t.Fatal("substitution spent discovery API calls")
		}
	})
}

func TestPreloadedChannelSourceRanksNormalProviders(t *testing.T) {
	for name, protocol := range map[string]string{"debrid": core.ProtocolTorrent, "usenet": core.ProtocolUsenet} {
		t.Run(name, func(t *testing.T) {
			s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
			defer s.Close()
			title := matrixTitle()
			caps := webCaps()
			caps.BroadcastBitrateKbps, caps.MaxBitrateKbps = 3000, 3000
			small := rel("cold", "The.Signal.1999.720p.WEB-DL.H.264-GRP", 1400)
			full := rel("full", "The.Signal.1999.1080p.WEB-DL.H.264-GRP", 8500)
			tied := rel("larger", "The.Signal.1999.1080p.WEB-DL.H.264-OTHER", 9000)
			hdr := rel("hdr", "The.Signal.1999.1080p.WEB-DL.HDR.H.265-GRP", 3200)
			unknown := rel("unknown", "The.Signal.1999.1080p.WEB-DL.H.264-UNSIZED", 0)
			for _, r := range []*core.Release{&small, &full, &tied, &hdr, &unknown} {
				r.Protocol, r.PubDate = protocol, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				r.Info = releaseparse.Parse(r.Name)
			}
			profile := SelectProfile(testCfg().Quality, caps, nil)
			profile.MinHeight, profile.MinSizeMBPerMin, profile.MaxSizeMBPerMin = 720, 0, 0
			req := core.ResolveRequest{Title: title, Client: caps}
			choices := []core.Release{tied, full, hdr, small}
			trace := Trace{}
			cold, _, err := s.rankCandidates(t.Context(), req, searchRequestFor(title), profile, choices, &trace, "")
			if err != nil || len(cold) != 1 || cold[0].rel.ID != small.ID {
				t.Fatalf("ordinary source envelope: %+v, %v, trace=%+v", cold, err, trace.Candidates)
			}
			req.Client.BroadcastPreloadSource = true
			for _, input := range [][]core.Release{{unknown, full, hdr, small, tied}, {tied, full, small, unknown, hdr}, {full, unknown, tied, hdr, small}} {
				early, _, err := s.rankCandidates(t.Context(), req, searchRequestFor(title), profile, input, nil, "")
				if err != nil || len(early) != 4 || early[0].rel.ID != tied.ID || early[1].rel.ID != full.ID || early[2].rel.ID != unknown.ID {
					t.Fatalf("expected normal movie ordering across known and unknown sizes: %+v, %v", early, err)
				}
			}
			if s.playShareKey(t.Context(), req, profile) == s.playShareKey(t.Context(), core.ResolveRequest{Title: title, Client: caps}, profile) {
				t.Fatal("cold and early source searches shared eligibility")
			}
			s.ObserveSourceStall(full, 100_000)
			if s.ChannelSourceAllowed(t.Context(), full, req.Client, title) {
				t.Fatal("recent provider stall was ignored during preparation")
			}
		})
	}
}

func TestUHDChannelPreloadUsesNormalProviderRankingAndHealth(t *testing.T) {
	for name, protocol := range map[string]string{"debrid": core.ProtocolTorrent, "usenet": core.ProtocolUsenet, "local": "direct"} {
		t.Run(name, func(t *testing.T) {
			s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
			defer s.Close()
			title := matrixTitle()
			caps := webCaps()
			caps.BroadcastBitrateKbps, caps.BroadcastPreloadSource, caps.BroadcastSourceMaxHeight = 6000, true, 2160
			caps.MaxHeight = 2160
			caps.VideoCodecs = []string{"h264", "hevc"}
			caps.HDR10, caps.DolbyVision = true, true
			profile := SelectProfile(testCfg().Quality, caps, nil)
			profile.MinHeight, profile.MaxHeight, profile.MinSizeMBPerMin, profile.MaxSizeMBPerMin = 720, 2160, 0, 0
			profile.AllowHDR, profile.AllowDolbyVision = true, true
			ordinary := rel("ordinary", "The.Signal.1999.1080p.WEB-DL.H.264-GRP", 1800)
			uhd := rel("uhd", "The.Signal.1999.2160p.BluRay.REMUX.HDR10.HEVC-GRP", 39000)
			disc := rel("disc", "The.Signal.1999.2160p.COMPLETE.BLURAY.BDMV-GRP", 45000)
			stereo := rel("stereo", "The.Signal.1999.2160p.3D.HSBS.HEVC-GRP", 18000)
			for _, release := range []*core.Release{&ordinary, &uhd, &disc, &stereo} {
				release.Protocol = protocol
				release.Info = releaseparse.Parse(release.Name)
			}
			if protocol == "direct" {
				ordinary.GUID, uhd.GUID, disc.GUID, stereo.GUID = "local-file:1", "local-file:2", "local-file:3", "local-file:4"
			}
			req := core.ResolveRequest{Title: title, Client: caps}
			ctx := t.Context()
			early, _, err := s.rankCandidates(ctx, req, searchRequestFor(title), profile, []core.Release{ordinary, disc, stereo, uhd}, nil, "")
			movie := req
			movie.Client.BroadcastBitrateKbps = 0
			normal, _, movieErr := s.rankCandidates(ctx, movie, searchRequestFor(title), profile, []core.Release{ordinary, uhd}, nil, "")
			if err != nil || movieErr != nil || len(early) != 2 || len(normal) != 2 {
				t.Fatalf("candidate counts channel=%d (%v) movie=%d (%v)", len(early), err, len(normal), movieErr)
			}
			if early[0].rel.ID != normal[0].rel.ID || early[1].rel.ID != normal[1].rel.ID {
				t.Fatalf("channel ordered %s and %s, movie ordered %s and %s", early[0].rel.ID, early[1].rel.ID, normal[0].rel.ID, normal[1].rel.ID)
			}
			sdr := req
			sdr.Client.BroadcastSourceMaxHeight = 0
			if s.playShareKey(ctx, req, profile) == s.playShareKey(ctx, sdr, profile) {
				t.Fatal("UHD and SDR source preparation reused the same search identity")
			}
			// The shared Usenet throughput still fits the smaller fallback.
			s.ObserveSourceStall(uhd, 1_000_000)
			if s.ChannelSourceAllowed(ctx, uhd, caps, title) || !s.ChannelSourceAllowed(ctx, ordinary, caps, title) {
				t.Fatal("recent source health failure did not leave the ordinary copy available")
			}
		})
	}
}

func TestChannelReadyUsenetSourceOrder(t *testing.T) {
	ctx := context.Background()
	title := matrixTitle()
	caps := webCaps()
	caps.BroadcastBitrateKbps = 6000
	caps.MaxBitrateKbps = 6000

	makeTorrent := func(id string) core.Release {
		r := rel(id, "The.Signal.1999.1080p.BluRay.H.264-TORRENT", 3200)
		r.Protocol = core.ProtocolTorrent
		r.InfoHash = hashA
		r.DebridCached = []string{"realdebrid"}
		return r
	}
	makeUsenet := func(id string) core.Release {
		// Lower quality tier (720p vs 1080p BluRay) so Usenet only wins when Usenet-first is honored.
		r := rel(id, "The.Signal.1999.720p.WEB-DL.H.264-USENET", 2400)
		r.Protocol = core.ProtocolUsenet
		return r
	}
	makeLocal := func(id string) core.Release {
		r := rel(id, "The.Signal.1999.720p.WEB-DL.H.264-LOCAL", 2400)
		r.Protocol = "direct"
		r.GUID = "local-file:1"
		r.NZBURL = ""
		return r
	}
	newSvc := func(alwaysFirst bool) *Service {
		cfg := testCfg()
		cfg.Resolver.SourcePreference = PreferUsenet
		cfg.Resolver.SourceAlwaysFirst = alwaysFirst
		svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
		svc.SetSourceSignals(cachedSet{hashA: true})
		return svc
	}

	t.Run("Usenet first prefers verified Usenet over higher-ranked cached torrent even past 32 torrents", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		var cached []core.Release
		for i := range 35 {
			tr := makeTorrent(fmt.Sprintf("torrent-%d", i))
			svc.markVerified(ctx, tr.ID)
			cached = append(cached, tr)
		}
		usenet := makeUsenet("usenet-1")
		svc.markVerified(ctx, usenet.ID)
		cached = append(cached, usenet)
		svc.rememberSearchResults(searchRequestFor(title), cached)

		got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps})
		if !ok || got.ID != usenet.ID {
			t.Fatalf("got (%s, %v), want (%s, true)", got.ID, ok, usenet.ID)
		}
	})

	t.Run("Usenet first defers to Resolve when viable unverified Usenet exists", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		torrent := makeTorrent("torrent-1")
		usenet := makeUsenet("usenet-unverified")
		svc.markVerified(ctx, torrent.ID)
		svc.rememberSearchResults(searchRequestFor(title), []core.Release{torrent, usenet})

		if got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps}); ok {
			t.Fatalf("got (%s, true), want false so Resolve tries unverified Usenet first", got.ID)
		}
	})

	t.Run("Usenet first falls back to cached torrent when no viable Usenet exists and ResolveReadyChannel opens it", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		torrent := makeTorrent("torrent-1")
		heavyUsenet := rel("usenet-remux", "The.Signal.1999.1080p.BluRay.REMUX.H.264-GRP", 39000)
		heavyUsenet.Protocol = core.ProtocolUsenet
		svc.markVerified(ctx, torrent.ID)
		svc.rememberSearchResults(searchRequestFor(title), []core.Release{heavyUsenet, torrent})

		got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps})
		if !ok || got.ID != torrent.ID {
			t.Fatalf("got (%s, %v), want (%s, true)", got.ID, ok, torrent.ID)
		}
		res, err := svc.ResolveReadyChannel(ctx, core.ResolveRequest{Title: title, Client: caps, Prefer: got.ID})
		if err != nil || res == nil || res.Release.ID != torrent.ID {
			t.Fatalf("ResolveReadyChannel = (%v, %v), want %s", res, err, torrent.ID)
		}
	})

	t.Run("Always Usenet never falls back to cached torrent", func(t *testing.T) {
		svc := newSvc(true)
		defer svc.Close()
		torrent := makeTorrent("torrent-1")
		svc.markVerified(ctx, torrent.ID)
		sreq := searchRequestFor(title)
		sreq.UsenetOnly = true
		svc.rememberSearchResults(sreq, []core.Release{torrent})
		if _, err := svc.Pin(ctx, title.Key, title.Title, torrent, "strict torrent"); err != nil {
			t.Fatal(err)
		}

		if got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps}); ok {
			t.Fatalf("got (%s, true), want false under Always Usenet", got.ID)
		}
	})

	t.Run("strict and preferred owner pins win under Usenet first", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		torrent := makeTorrent("torrent-pin")
		usenet := makeUsenet("usenet-1")
		svc.markVerified(ctx, usenet.ID)
		svc.rememberSearchResults(searchRequestFor(title), []core.Release{usenet, torrent})

		if _, err := svc.Pin(ctx, title.Key, title.Title, torrent, "strict"); err != nil {
			t.Fatal(err)
		}
		// Unverified strict pin must not fall back to verified Usenet.
		if got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps}); ok {
			t.Fatalf("unverified strict pin fell back to %s", got.ID)
		}
		// Verified strict pin wins over verified Usenet.
		svc.markVerified(ctx, torrent.ID)
		got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps})
		if !ok || got.ID != torrent.ID {
			t.Fatalf("strict pin got (%s, %v), want (%s, true)", got.ID, ok, torrent.ID)
		}

		// Preferred pin wins when ready, and falls back to Usenet when excluded.
		if _, err := svc.PinWithFallback(ctx, title.Key, title.Title, torrent, "preferred", true); err != nil {
			t.Fatal(err)
		}
		svc.markVerified(ctx, torrent.ID)
		got, ok = svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps})
		if !ok || got.ID != torrent.ID {
			t.Fatalf("preferred pin got (%s, %v), want (%s, true)", got.ID, ok, torrent.ID)
		}
		got, ok = svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps, Exclude: []string{torrent.ID}})
		if !ok || got.ID != usenet.ID {
			t.Fatalf("excluded preferred pin got (%s, %v), want (%s, true)", got.ID, ok, usenet.ID)
		}
	})

	t.Run("saved viewer version choice wins over Usenet under Usenet first", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		torrent := makeTorrent("torrent-choice")
		usenet := makeUsenet("usenet-1")
		svc.markVerified(ctx, torrent.ID)
		svc.markVerified(ctx, usenet.ID)
		svc.rememberSearchResults(searchRequestFor(title), []core.Release{usenet, torrent})
		if err := svc.RecordViewerChoice(ctx, 7, title, torrent.ID, torrent, nil); err != nil {
			t.Fatal(err)
		}

		got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, User: &core.User{ID: 7}, Client: caps})
		if !ok || got.ID != torrent.ID {
			t.Fatalf("got (%s, %v), want (%s, true)", got.ID, ok, torrent.ID)
		}
	})

	t.Run("LocalFirst keeps verified local release ahead of Usenet", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		local := makeLocal("local-1")
		usenet := makeUsenet("usenet-1")
		svc.markVerified(ctx, local.ID)
		svc.markVerified(ctx, usenet.ID)
		svc.rememberSearchResults(searchRequestFor(title), []core.Release{usenet, local})

		got, ok := svc.ReadyChannelRelease(ctx, core.ResolveRequest{Title: title, Client: caps})
		if !ok || got.ID != local.ID {
			t.Fatalf("got (%s, %v), want (%s, true)", got.ID, ok, local.ID)
		}
	})

	t.Run("ReadyRememberedChannelRelease matches Usenet-first resume rules", func(t *testing.T) {
		svc := newSvc(false)
		defer svc.Close()
		torrent := makeTorrent("torrent-rem")
		usenet := makeUsenet("usenet-rem")
		local := makeLocal("local-rem")
		svc.markVerified(ctx, torrent.ID)
		svc.markVerified(ctx, usenet.ID)
		svc.markVerified(ctx, local.ID)

		req := core.ResolveRequest{Title: title, User: &core.User{ID: 7}, Client: caps}
		if got, ok := svc.ReadyRememberedChannelRelease(ctx, req, torrent); ok {
			t.Fatalf("remembered torrent admitted under Usenet first: %s", got.ID)
		}
		if got, ok := svc.ReadyRememberedChannelRelease(ctx, req, usenet); !ok || got.ID != usenet.ID {
			t.Fatalf("remembered usenet = (%s, %v), want (%s, true)", got.ID, ok, usenet.ID)
		}
		if got, ok := svc.ReadyRememberedChannelRelease(ctx, req, local); !ok || got.ID != local.ID {
			t.Fatalf("remembered local = (%s, %v), want (%s, true)", got.ID, ok, local.ID)
		}
		if err := svc.RecordViewerChoice(ctx, 7, title, torrent.ID, torrent, nil); err != nil {
			t.Fatal(err)
		}
		if got, ok := svc.ReadyRememberedChannelRelease(ctx, req, torrent); !ok || got.ID != torrent.ID {
			t.Fatalf("remembered viewer-choice torrent = (%s, %v), want (%s, true)", got.ID, ok, torrent.ID)
		}
	})
}
