package plex

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
)

func TestAndroidMobileMappedSlotFactsAndStoppedExactChoice(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	key := fightClub.Key
	auto := mkVariant("mobile-auto", "Auto", "", true, 1080, "hevc", "truehd", false, 27400)
	auto.Info.SyntheticBitrate = true
	auto.Info.Streams[1].Language, auto.Info.Streams[1].Channels = "en", 8
	alternative := mkVariant("mobile-bluray", "Same-quality version 1", "", false, 1080, "h264", "dts", false, 32300)
	alternative.ID = core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUifQ"
	alternative.Info.SyntheticBitrate = true
	alternative.Info.Streams[1].Language = "en"
	alternative.Availability = core.VersionFetch
	exact := alternative
	exact.ID, exact.Label = releaseChoicePrefix+exact.Release.ID, "Blu-ray"
	edition := mkVariant("mobile-extended", "Extended Cut", "Extended Cut", false, 1080, "hevc", "ac3", false, 21000)
	edition.ID = core.VersionSelectorPrefix + "eyJrIjoiZWRpdGlvbiJ9"
	edition.Info.Streams[1].Language = "en"
	plan := []core.ReleaseVariant{auto, alternative, exact, edition}
	f.srv.setVariants(&listSlotVariants{byKey: map[core.RatingKey][]core.ReleaseVariant{key: plan}})
	pb := &listProbePlayback{Playback: f.playback, resumed: map[core.RatingKey]listResumedEntry{}}
	f.srv.setPlayback(pb)
	const clientID = "mobile-slot-detail"
	headers := []string{"X-Plex-Product", "Plex for Android (Mobile)", "X-Plex-Platform", "Android", "X-Plex-Client-Identifier", clientID}
	path := "/library/metadata/" + key.String() + "?checkFiles=1"
	type part struct {
		Bitrate   int    `xml:"bitrate,attr"`
		Container string `xml:"container,attr"`
		Selected  int    `xml:"selected,attr"`
		Streams   []struct {
			Title    string `xml:"displayTitle,attr"`
			Language string `xml:"languageCode,attr"`
			Codec    string `xml:"codec,attr"`
			Channels int    `xml:"channels,attr"`
		} `xml:"Stream"`
	}
	type media struct {
		ID         int64  `xml:"id,attr"`
		Bitrate    int    `xml:"bitrate,attr"`
		Resolution string `xml:"videoResolution,attr"`
		VideoCodec string `xml:"videoCodec,attr"`
		AudioCodec string `xml:"audioCodec,attr"`
		Channels   int    `xml:"audioChannels,attr"`
		Selected   int    `xml:"selected,attr"`
		Part       part   `xml:"Part"`
	}
	read := func() []media {
		t.Helper()
		rec := f.get(t, path, headers...)
		var body struct {
			Media []media `xml:"Video>Media"`
		}
		if err := xml.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK || len(body.Media) != len(plan) {
			t.Fatalf("detail HTTP %d: %v %s", rec.Code, err, rec.Body.String())
		}
		return body.Media
	}
	before := read()
	for i, variant := range plan {
		row := before[i]
		want := variant.Info
		if row.Bitrate != want.BitrateKbps || row.Part.Bitrate != want.BitrateKbps ||
			row.Resolution != "1080" || row.VideoCodec != want.Video().Codec ||
			row.AudioCodec != plexCodec(want.Streams[1].Codec) || row.Channels != want.Streams[1].Channels ||
			row.Part.Container != "mkv" || len(row.Part.Streams) != 2 {
			t.Fatalf("Media[%d] lost release facts: %+v", i, row)
		}
		video, audio := row.Part.Streams[0], row.Part.Streams[1]
		if video.Codec != row.VideoCodec || strings.Contains(video.Title, "()") ||
			audio.Language != "eng" || audio.Channels != row.Channels || !strings.Contains(audio.Title, "English") {
			t.Fatalf("Media[%d] lost stream facts: %+v", i, row.Part.Streams)
		}
	}
	// Exact release admission saves the release and probe without a logical
	// slot selector. The same file is also listed as the same-quality slot.
	ik := playIdentityKey{userID: ownerUser.ID, clientID: clientID, key: key}
	f.srv.playIDs.admit(ik, before[2].ID, "mobile-play", exact.Release.ID, true, f.srv.now())
	f.srv.endVersionFlow(context.Background(), ik)
	probed := core.CloneMediaInfo(exact.Info)
	probed.Estimated, probed.SyntheticBitrate, probed.BitrateKbps = false, false, 32800
	pb.resumed[key] = listResumedEntry{info: probed, rel: exact.Release}
	after := read()
	if after[0].VideoCodec != "hevc" || after[0].Bitrate != 27400 ||
		after[0].Selected != 0 || after[1].Selected != 0 || after[3].Selected != 0 ||
		after[2].ID != before[2].ID || after[2].Selected != 1 || after[2].Part.Selected != 1 || after[2].Bitrate != 32800 {
		t.Fatalf("detail lost Auto facts or the exact choice after Stop: %+v", after)
	}
}

func TestCompactPlexPickerSourceFactsAndMobileManualOffers(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	auto := mkVariant("auto-source", "Auto", "", true, 1080, "h264", "ac3", false, 12000)
	auto.ID = core.KindAutoVersionID
	auto.Availability = core.VersionCached
	offer := mkVariant("manual-source", "Alternate", "", false, 1080, "hevc", "ac3", true, 8000)
	offer.Release.Name = "Fight Club 2160p DV WEB-DL.mkv"
	offer.Release.Size = 6_255_000_000 // 6000 kbps across the 139-minute runtime.
	offer.Availability = core.VersionFetch
	offer.Info.SyntheticBitrate = true
	unknown := offer
	unknown.ID, unknown.Release.ID = "unknown-source", "unknown-source"
	unknown.Release.Size = 0
	reportedRate := unknown
	reportedRate.ID, reportedRate.Release.ID = "reported-rate", "reported-rate"
	reportedRate.Release.Name = "Fight.Club.2160p.DV.WEB-DL.42.5Mbps.mkv"
	cold := unknown
	cold.ID = core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUifQ"
	cold.Release = core.Release{ID: cold.ID, Info: core.ReleaseInfo{Height: 1080}}
	cold.Label = "Same-quality version 1"
	f.srv.setVariants(&listSlotVariants{byKey: map[core.RatingKey][]core.ReleaseVariant{
		fightClub.Key: {auto, cold, offer, unknown, reportedRate},
	}})
	for _, client := range []struct {
		product, platform string
		appendsRes        bool
		webPicker         bool
	}{
		{"Plex for Android (Mobile)", "Android", true, false},
		{"Plex for Android (TV)", "Android", true, false},
		{"Plex for Apple TV", "tvOS", true, false},
		{"Plex Web", "", true, true},
		{"Plex for Samsung", "Tizen", true, false},
		{"Plex for Roku", "Roku", false, false},
	} {
		t.Run(client.product, func(t *testing.T) {
			path := "/library/metadata/" + fightClub.Key.String()
			rec := f.get(t, path, "X-Plex-Product", client.product, "X-Plex-Platform", client.platform, "X-Plex-Client-Identifier", client.product)
			type row struct {
				ID         int64  `xml:"id,attr"`
				Title      string `xml:"title,attr"`
				Resolution string `xml:"videoResolution,attr"`
				Container  string `xml:"container,attr"`
				Bitrate    string `xml:"bitrate,attr"`
				Selected   int    `xml:"selected,attr"`
				Part       struct {
					Key       string     `xml:"key,attr"`
					Container string     `xml:"container,attr"`
					Bitrate   string     `xml:"bitrate,attr"`
					Streams   []struct{} `xml:"Stream"`
				} `xml:"Part"`
			}
			var body struct {
				Media []row `xml:"Video>Media"`
			}
			if err := xml.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK || len(body.Media) != 5 {
				t.Fatalf("picker: HTTP %d, %v, %s", rec.Code, err, rec.Body.String())
			}
			// The resolver lists a configured menu in its one layout; Plex
			// keeps that order (a row re-sorted by its facts would move).
			first, empty, pick, noRate, rate := body.Media[0], body.Media[1], body.Media[2], body.Media[3], body.Media[4]
			if first.Selected != 1 || first.Resolution != "1080" ||
				pick.Resolution != "4k" || noRate.Resolution != "4k" || rate.Resolution != "4k" || empty.Resolution != "1080" {
				t.Fatalf("expected Auto first and the rows in the order the resolver listed them, got %+v", body.Media)
			}
			for i, m := range body.Media {
				if utf8.RuneCountInString(m.Title) > 28 {
					t.Fatalf("Media[%d] title %q exceeds 28-rune phone budget", i, m.Title)
				}
				if strings.Contains(m.Title, "Needs download") || strings.Contains(m.Title, "Alt") || strings.Contains(m.Title, "Ready to play") {
					t.Fatalf("Media[%d] title %q retained banned legacy filler", i, m.Title)
				}
				if m.Bitrate == "0" || m.Part.Bitrate == "0" {
					t.Fatalf("Media[%d] emitted zero bitrate: %+v", i, m)
				}
			}
			if pick.Bitrate != "6000" || pick.Part.Bitrate != "6000" ||
				rate.Bitrate != "42500" || rate.Part.Bitrate != "42500" {
				t.Fatalf("unexpected source or reported bitrate facts: %+v", body.Media)
			}
			if client.webPicker {
				if noRate.Bitrate != "" || noRate.Part.Bitrate != "" || empty.Bitrate != "" || empty.Part.Bitrate != "" {
					t.Fatalf("Plex Web should omit unknown bitrates cleanly, got %+v", body.Media)
				}
			} else {
				noRateKbps, err1 := strconv.Atoi(noRate.Bitrate)
				emptyKbps, err2 := strconv.Atoi(empty.Bitrate)
				if err1 != nil || noRateKbps <= 0 || noRate.Part.Bitrate != noRate.Bitrate ||
					err2 != nil || emptyKbps <= 0 || empty.Part.Bitrate != empty.Bitrate {
					t.Fatalf("native/TV picker must get positive fallback bitrates to avoid '0 Kps': %+v", body.Media)
				}
			}
			if client.appendsRes {
				if first.Title != "Auto · Ready" || pick.Title != "5.8 GB" ||
					noRate.Title != "" || rate.Title != "Version 2" || empty.Title != "" {
					t.Fatalf("suffix-appending client got redundant or non-differential titles: %+v", body.Media)
				}
			} else {
				if first.Title != "Auto · 1080p · Ready" || pick.Title != "2160p · 5.8 GB" ||
					noRate.Title != "2160p" || rate.Title != "2160p · 2" || empty.Title != "1080p" {
					t.Fatalf("non-appending client must carry resolution once in Title: %+v", body.Media)
				}
			}
			if client.product == "Plex for Android (Mobile)" {
				if pick.ID == first.ID || pick.Part.Key == "" || pick.Container != "" || pick.Part.Container != "" || len(pick.Part.Streams) != 0 ||
					first.Container == "" || len(first.Part.Streams) != 2 {
					t.Fatalf("Mobile must keep the explicit Part and Auto's first-play facts: %+v", body.Media)
				}
			}
		})
	}
}

type starBlazersVariants struct {
	testEditions
	rs      *resolver.Service
	choices []core.ReleaseVariant
}

func (v starBlazersVariants) Variants(ctx context.Context, req core.ResolveRequest, max int) ([]core.ReleaseVariant, error) {
	return v.rs.Variants(ctx, req, max)
}

func (v starBlazersVariants) VersionSlots(ctx context.Context, req core.ResolveRequest, max int, labels bool) ([]core.ReleaseVariant, error) {
	return v.rs.VersionSlots(ctx, req, max, labels)
}

func (v starBlazersVariants) ReleaseChoices(_ context.Context, _ core.ResolveRequest, _ bool) ([]core.ReleaseVariant, error) {
	return append([]core.ReleaseVariant(nil), v.choices...), nil
}

func (v starBlazersVariants) CheckReleaseChoice(context.Context, core.ResolveRequest, core.Release, core.MediaInfo) error {
	return nil
}

func (v starBlazersVariants) LookupReleaseChoice(_ context.Context, _ core.RatingKey, id string) (core.Release, bool) {
	for _, c := range v.choices {
		if c.Release.ID == id {
			return c.Release, true
		}
	}
	return core.Release{}, false
}

func TestPlexWatchVersionStarBlazersMenuAndSelectionAcrossClients(t *testing.T) {
	hasResolutionWord := func(title string) bool {
		for _, tok := range []string{"2160p", "4K", "1080p", "720p", "480p", "SD"} {
			if strings.Contains(title, tok) {
				return true
			}
		}
		return false
	}
	resRank := func(res, title string) int {
		switch strings.ToLower(res) {
		case "4k", "2160":
			return 2160
		case "1080":
			return 1080
		case "720":
			return 720
		case "576", "480", "sd":
			return 480
		}
		switch {
		case strings.Contains(title, "2160p") || strings.Contains(title, "4K"):
			return 2160
		case strings.Contains(title, "1080p"):
			return 1080
		case strings.Contains(title, "720p"):
			return 720
		case strings.Contains(title, "SD") || strings.Contains(title, "480p"):
			return 480
		default:
			return 0
		}
	}

	rel2160WebName := "Boundary.Bay.S01E01.2160p.WEB-DL.HDR10.DDP5.1.H.265-GRP"
	rel1080WebName := "Boundary.Bay.S01E01.1080p.WEB-DL.AAC2.0.H.265-GRP"
	rel1080BluRayName := "Boundary.Bay.S01E01.1080p.BluRay.FLAC2.0.H.264-GRP"
	rel720WebName := "Boundary.Bay.S01E01.720p.WEB-DL.AAC2.0.H.264-GRP"

	rel2160Web := core.Release{
		ID: "idx-star2160", GUID: "idx-star2160", Indexer: "offline-usenet", IndexerID: "offline-usenet",
		Name: rel2160WebName, Size: 2_147_483_648, PubDate: fixedNow.Add(-24 * time.Hour),
		Protocol: core.ProtocolUsenet, NZBURL: "offline", Info: releaseparse.Parse(rel2160WebName),
	}
	rel1080Web := core.Release{
		ID: "vault-star1080", GUID: "vault:star1080", Indexer: "vault", IndexerID: "vault",
		Name: rel1080WebName, Size: 322_122_547, PubDate: fixedNow.Add(-24 * time.Hour),
		Protocol: core.ProtocolUsenet, NZBURL: "offline", Info: releaseparse.Parse(rel1080WebName),
	}
	rel1080WebRepost := core.Release{
		ID: "idx-star1080", GUID: "idx-star1080", Indexer: "offline-usenet", IndexerID: "offline-usenet",
		Name: rel1080WebName, Size: 322_122_547, PubDate: fixedNow.Add(-24 * time.Hour),
		Protocol: core.ProtocolUsenet, NZBURL: "offline", Info: releaseparse.Parse(rel1080WebName),
	}
	rel1080BluRay := core.Release{
		ID: "idx-star1080-bd", GUID: "idx-star1080-bd", Indexer: "offline-usenet", IndexerID: "offline-usenet",
		Name: rel1080BluRayName, Size: 1_503_238_554, PubDate: fixedNow.Add(-24 * time.Hour),
		Protocol: core.ProtocolUsenet, NZBURL: "offline", Info: releaseparse.Parse(rel1080BluRayName),
	}
	rel720Web := core.Release{
		ID: "idx-star720", GUID: "idx-star720", Indexer: "offline-usenet", IndexerID: "offline-usenet",
		Name: rel720WebName, Size: 429_496_730, PubDate: fixedNow.Add(-24 * time.Hour),
		Protocol: core.ProtocolUsenet, NZBURL: "offline", Info: releaseparse.Parse(rel720WebName),
	}

	vaultChoice := core.ReleaseVariant{
		ID:           rel1080Web.ID,
		Label:        "1080p WEB-DL",
		Release:      rel1080Web,
		Availability: core.VersionCached,
	}

	clients := []struct {
		product, platform string
		appendsRes        bool
		webPicker         bool
	}{
		{"Plex for Android (Mobile)", "Android", true, false},
		{"Plex for Android (TV)", "Android", true, false},
		{"Plex for Meta Quest", "Android", true, false},
		{"Plex for iOS", "iOS", true, false},
		{"Plex for Apple TV", "tvOS", true, false},
		{"Plex Web", "Chrome", true, true},
		{"Plex for Windows", "Windows", true, true},
		{"Plex for Samsung", "Tizen", true, false},
		{"Plex for Roku", "Roku", false, false},
	}

	for _, scenario := range []struct {
		name      string
		releases  []core.Release
		warm      bool
		wantCount int
		hasBluRay bool
	}{
		{
			name:     "star_blazers_single_1080p_copy",
			releases: []core.Release{rel2160Web, rel1080Web, rel1080WebRepost, rel720Web},
			warm:     true,
			// Auto (1080p Ready), 4K (fetch), 1080p (the same Ready copy:
			// a tier row is always listed, so its position never depends on
			// which file Auto shows), 720p (fetch).
			wantCount: 4,
			hasBluRay: false,
		},
		{
			name:     "same_resolution_distinct_source",
			releases: []core.Release{rel2160Web, rel1080Web, rel1080WebRepost, rel1080BluRay, rel720Web},
			warm:     true,
			// Auto, 4K, 1080p BluRay, 720p, and the Ready WEB copy on its own
			// exact row whichever file Auto shows (it never folds into Auto).
			wantCount: 5,
			hasBluRay: true,
		},
		{
			name:     "cold_cache_before_refill",
			releases: []core.Release{rel1080Web, rel720Web},
			warm:     false,
			// Before the search completes Auto (the Ready vault copy) is
			// followed by the resolutions of the profile, each empty or
			// filled by a copy already saved. Every later list starts with
			// the same rows.
			wantCount: 4,
			hasBluRay: false,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			for _, client := range clients {
				t.Run(client.product, func(t *testing.T) {
					dir := t.TempDir()
					cfg := config.Defaults(dir)
					cfg.Quality.Default = "hd1080"
					cfg.Quality.DefaultAway = ""
					cfg.Quality.Rules = nil
					cfg.Quality.Profiles = []core.QualityProfile{{Name: "hd1080", MaxHeight: 1080, AllowHDR: true}}
					cfg.Resolver.AlternativesPerResolution = true
					cfg.Resolver.SameQualityAlternatives = 1
					cfg.Resolver.OfferHigherVersions = true
					cfg.Cache.DisableSpeculation = true
					cfg.Cache.DetailWarmup = "off"

					// Every copy here is saved (verified, or the vault's). Plex
					// rows come from the title's release set (the completed
					// search), never from which copies are saved.
					saved := func(context.Context, *core.Title) []core.Release { return slices.Clone(scenario.releases) }
					rs := resolver.New(&plezyMultiReleaseIndexer{releases: scenario.releases}, nil, nil, cfg, resolver.Options{SavedVersionCandidates: saved})
					defer rs.Close()
					if scenario.warm {
						if done := rs.RefillSearchCache(&bbE1); done != nil {
							<-done
						}
					}

					f := newFixture(func(d *testServerDeps) {
						setDepsConfig(d, func() config.Config { return cfg })
						setDepsNow(d, func() time.Time { return fixedNow })
						d.DisableEnrichment = true
					})
					defer f.srv.Close()

					pb := &fakeVariantPlayback{fakePlayback: newFakePlayback(sampleInfo), variantProtocol: core.ProtocolHTTP}
					f.srv.setPlayback(pb)
					// The fake must itself be frontend.Editions so setVariants does not wrap
					// it and hide ReleaseChoiceSource (production binds h.Editions, which
					// implements both). Its src is the bare fake, as the wrapper used to
					// be, so search-cache refill and availability stay inert here.
					// The resolver ranks its choices over the completed search
					// only: a cold read has no exact rows.
					choice := vaultChoice
					choice.MenuRanked, choice.MenuKnown = true, scenario.warm
					if scenario.warm {
						choice.MenuRank = 1
					}
					choices := []core.ReleaseVariant{choice}
					f.srv.setVariants(starBlazersVariants{testEditions: testEditions{src: starBlazersVariants{rs: rs, choices: choices}}, rs: rs, choices: choices})
					f.srv.setTestPolicy(testReleaseChoicePolicy{})

					clientID := "sb-" + strings.ReplaceAll(strings.ToLower(client.product), " ", "-")
					headers := []string{
						"X-Plex-Product", client.product,
						"X-Plex-Platform", client.platform,
						"X-Plex-Client-Identifier", clientID,
					}
					detailPath := "/library/metadata/" + bbE1.Key.String()
					rec := f.get(t, detailPath+"?checkFiles=1&includeStreams=1", headers...)

					type xmlPart struct {
						ID      int64  `xml:"id,attr"`
						Key     string `xml:"key,attr"`
						Bitrate string `xml:"bitrate,attr"`
					}
					type xmlMedia struct {
						ID         int64     `xml:"id,attr"`
						Title      string    `xml:"title,attr"`
						Resolution string    `xml:"videoResolution,attr"`
						Bitrate    string    `xml:"bitrate,attr"`
						Selected   int       `xml:"selected,attr"`
						Part       []xmlPart `xml:"Part"`
					}
					var detail struct {
						Media []xmlMedia `xml:"Video>Media"`
					}
					if err := xml.Unmarshal(rec.Body.Bytes(), &detail); err != nil || rec.Code != http.StatusOK {
						t.Fatalf("detail HTTP %d: %v\n%s", rec.Code, err, rec.Body.String())
					}
					if len(detail.Media) != scenario.wantCount {
						t.Fatalf("got %d Media rows, want %d:\n%+v", len(detail.Media), scenario.wantCount, detail.Media)
					}

					// Where FLAC passes through, Auto keeps the uncached 1080p BluRay over
					// the cached 1080p WEB-DL (a remux never swaps for a web file), so its
					// row is not Ready; Quest and Samsung transcode FLAC and Auto takes the
					// cached WEB copy.
					bluRayAuto := scenario.hasBluRay && client.product != "Plex for Meta Quest" && client.product != "Plex for Samsung"

					// 1. Auto stays first and selected; remaining rows are ordered by resolution descending.
					if detail.Media[0].Selected != 1 || !strings.HasPrefix(detail.Media[0].Title, "Auto") ||
						(scenario.warm && !bluRayAuto && !strings.Contains(detail.Media[0].Title, "Ready")) {
						t.Fatalf("Media[0] must be Auto and selected: %+v", detail.Media[0])
					}
					if scenario.hasBluRay {
						wantAuto := "Auto · WEB · Ready"
						if bluRayAuto {
							wantAuto = "Auto · BluRay"
							if !client.appendsRes {
								wantAuto = "Auto · 1080p · BluRay"
							}
						}
						if detail.Media[0].Title != wantAuto {
							t.Fatalf("Media[0] title = %q, want %q: %+v", detail.Media[0].Title, wantAuto, detail.Media)
						}
					}
					if !scenario.warm {
						for i, m := range detail.Media {
							if len(m.Part) != 1 || m.Part[0].Key == "" || m.Bitrate == "0" || i == 0 && m.Bitrate == "" {
								t.Fatalf("cold Media[%d] has no playable Part or rate: %+v", i, m)
							}
						}
						return
					}
					// The resolution tiers come first, highest first; every
					// other row (an alternative, an exact release) follows them,
					// so a row that comes and goes never moves a tier.
					issued := f.srv.playIDs.pinned(playIdentityKey{userID: ownerUser.ID, clientID: clientID, key: bbE1.Key}, false, f.srv.now()).variants
					if len(issued) != len(detail.Media) {
						t.Fatalf("issued %d rows for %d Media", len(issued), len(detail.Media))
					}
					tiersEnd := 1
					for tiersEnd < len(issued) {
						slot, ok := core.ParseVersionSlotSelector(issued[tiersEnd].ID)
						if !ok || slot.Kind != "tier" || slot.Ordinal != 0 {
							break
						}
						tiersEnd++
					}
					if tiersEnd == 1 {
						t.Fatalf("no tier rows after Auto: %+v", issued)
					}
					for i := 2; i < tiersEnd; i++ {
						if resRank(detail.Media[i].Resolution, detail.Media[i].Title) > resRank(detail.Media[i-1].Resolution, detail.Media[i-1].Title) {
							t.Fatalf("tier rows out of descending resolution order at %d: %+v", i, detail.Media)
						}
					}
					for i := tiersEnd; i < len(issued); i++ {
						if slot, ok := core.ParseVersionSlotSelector(issued[i].ID); ok && slot.Kind == "tier" && slot.Ordinal == 0 {
							t.Fatalf("tier row %d after a row that is not a tier: %+v", i, issued)
						}
					}

					// 2. Check compact budget, status, no Alt, single resolution, and no zero bitrate.
					for i, m := range detail.Media {
						if utf8.RuneCountInString(m.Title) > 28 {
							t.Fatalf("Media[%d] title %q exceeds 28 runes", i, m.Title)
						}
						if strings.Contains(m.Title, "Needs download") || strings.Contains(m.Title, "Alt") || strings.Contains(m.Title, "Ready to play") {
							t.Fatalf("Media[%d] title %q contains banned filler", i, m.Title)
						}
						if i > 0 && strings.Contains(m.Title, "Ready") && (i >= len(issued) || issued[i].Release.Name != rel1080WebName) {
							t.Fatalf("Media[%d] showed Ready on a fetch copy: %+v", i, m)
						}
						if m.Bitrate == "0" || len(m.Part) != 1 || m.Part[0].Bitrate == "0" || m.Part[0].Key == "" {
							t.Fatalf("Media[%d] invalid Part or zero bitrate: %+v", i, m)
						}
						if client.appendsRes && m.Resolution != "" && m.Resolution != "unknown" {
							if hasResolutionWord(m.Title) {
								t.Fatalf("Media[%d] duplicated resolution in Title %q alongside videoResolution=%q", i, m.Title, m.Resolution)
							}
						} else if !hasResolutionWord(m.Title) {
							t.Fatalf("Media[%d] missing resolution in Title %q when client does not append videoResolution=%q", i, m.Title, m.Resolution)
						}
						if !client.webPicker {
							kbps, err := strconv.Atoi(m.Bitrate)
							if err != nil || kbps <= 0 {
								t.Fatalf("Media[%d] missing positive bitrate on %s: %+v", i, client.product, m)
							}
						}
					}

					if bluRayAuto {
						// Auto is the BluRay; exactly one other row (the cached vault WEB copy) is Ready.
						ready := 0
						for _, m := range detail.Media[1:] {
							if strings.Contains(m.Title, "Ready") {
								ready++
							}
						}
						if ready != 1 {
							t.Fatalf("expected exactly one Ready non-Auto row (the vault WEB copy), got %+v", detail.Media)
						}
					} else if scenario.hasBluRay {
						// Same-resolution 1080p rows distinguish WEB vs BluRay without "Alt".
						if !strings.Contains(detail.Media[0].Title, "WEB") || !strings.Contains(detail.Media[2].Title, "BluRay") {
							t.Fatalf("expected differential WEB vs BluRay source facts on 1080p rows: %+v", detail.Media)
						}
					} else if scenario.warm && client.appendsRes {
						if detail.Media[0].Title != "Auto · Ready" || detail.Media[1].Title != "" || detail.Media[2].Title != "Ready" || detail.Media[3].Title != "" {
							t.Fatalf("expected clean single-copy labels ('Auto · Ready', the 1080p row 'Ready', omitted 4K/720p titles), got %+v", detail.Media)
						}
					} else if !scenario.warm {
						// The cold menu is the saved rows: Auto is the Ready vault
						// copy, and no other row claims to be ready.
						if !strings.Contains(detail.Media[0].Title, "Ready") || slices.ContainsFunc(detail.Media[1:], func(m xmlMedia) bool {
							return strings.Contains(m.Title, "Ready")
						}) {
							t.Fatalf("expected Auto as the only Ready row, got %+v", detail.Media)
						}
					}

					// 3. PlayQueue preserves exact Media IDs and order from detail.
					epURI := url.QueryEscape("server://" + f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library/library/metadata/" + bbE1.Key.String())
					pq := f.request(t, http.MethodPost, "/playQueues?type=video&uri="+epURI, headerMap(headers...))
					var queue struct {
						Media []xmlMedia `xml:"Video>Media"`
					}
					if err := xml.Unmarshal(pq.Body.Bytes(), &queue); err != nil || pq.Code != http.StatusOK || len(queue.Media) != len(detail.Media) {
						t.Fatalf("POST /playQueues HTTP %d: %v\n%s", pq.Code, err, pq.Body.String())
					}
					for i := range detail.Media {
						if queue.Media[i].ID != detail.Media[i].ID {
							t.Fatalf("playQueue Media[%d].ID=%d, detail had %d", i, queue.Media[i].ID, detail.Media[i].ID)
						}
					}

					// 4. Plain Watch (mediaIndex=0) prepares Auto; explicit Watch Version opens each exact choice.
					ik := playIdentityKey{userID: ownerUser.ID, clientID: clientID, key: bbE1.Key}
					pin := f.srv.playIDs.pinned(ik, false, f.srv.now())
					if len(pin.variants) != len(detail.Media) {
						t.Fatalf("pinned %d variants, want %d", len(pin.variants), len(detail.Media))
					}
					if bluRayAuto {
						wantVault := "WEB · Ready"
						if !client.appendsRes {
							wantVault = "1080p · WEB · Ready"
						}
						found := false
						for i := 1; i < len(pin.variants); i++ {
							if pin.variants[i].Release.GUID == rel1080Web.GUID {
								found = true
								if detail.Media[i].Title != wantVault {
									t.Fatalf("vault:star1080 row Media[%d] title = %q, want %q: %+v", i, detail.Media[i].Title, wantVault, detail.Media)
								}
							}
						}
						if !found {
							t.Fatalf("no non-Auto row carries vault:star1080: %+v", pin.variants)
						}
					}

					decBase := "/video/:/transcode/universal/decision?path=" + url.QueryEscape(detailPath) + "&directPlay=1&directStream=1&protocol=hls"
					beforeAuto := pb.prepared
					autoDec := f.get(t, fmt.Sprintf("%s&mediaIndex=0&mediaID=%d&session=auto-watch", decBase, detail.Media[0].ID), headers...)
					if autoDec.Code != http.StatusOK || pb.prepared != beforeAuto+1 || len(pb.variantCalls) != 0 {
						t.Fatalf("Auto Watch failed or opened explicit variant: HTTP %d, prepared=%d, variantCalls=%v", autoDec.Code, pb.prepared, pb.variantCalls)
					}

					for i := 1; i < len(detail.Media); i++ {
						want := pin.variants[i].Release.ID
						if placeholderSlot(pin.variants[i]) {
							want = pin.variants[i].ID
						}
						q := fmt.Sprintf("%s&mediaIndex=%d&mediaID=%d&key=%s&session=pick-%d",
							decBase, i, detail.Media[i].ID, url.QueryEscape(detail.Media[i].Part[0].Key), i)
						dec := f.get(t, q, headers...)
						if dec.Code != http.StatusOK || len(pb.variantCalls) != i || pb.variantCalls[i-1] != want {
							t.Fatalf("pick Media[%d]: HTTP %d, variantCalls=%v, want %q", i, dec.Code, pb.variantCalls, want)
						}
					}
				})
			}
		})
	}
}

// This provider describes settings independently of its discovery cache.
// The Plex layer must project the supplied identities, not infer a count.
type configuredFakeVariants struct {
	*fakeVariantResolver
	plan []core.ReleaseVariant
}

func (v *configuredFakeVariants) VersionSlots(_ context.Context, req core.ResolveRequest, max int, labels bool) ([]core.ReleaseVariant, error) {
	out := append([]core.ReleaseVariant(nil), v.plan...)
	if labels {
		for i := range out {
			out[i].Label = fmt.Sprintf("Known release %d", i)
		}
	}
	return out, nil
}
func configuredVariantFixture(t *testing.T) (*variantFixture, *fakeVariantPlayback, *fakeVariantResolver) {
	f, p := newVariantPlaybackFixture(t)
	src := f.resolver
	plan := append([]core.ReleaseVariant(nil), testVariantLists()[fightClub.Key]...)
	f.srv.setVariants(&configuredFakeVariants{fakeVariantResolver: src, plan: plan})
	return f, p, src
}

type missingIssue1439Copy struct {
	*fakeVariantPlayback
	slot, missing, ready string
	attempts             []string
}

func (p *missingIssue1439Copy) PrepareExactVariant(ctx context.Context, u *core.User, k core.RatingKey, caps core.ClientCaps, release string) (*core.PlaySession, error) {
	p.attempts = append(p.attempts, release)
	if release == p.missing {
		return nil, core.ErrArticleMissing
	}
	offer := core.PlaybackVersionOfferDetails(ctx, release)
	if release != p.slot || !offer.SameTier || offer.Release.ID != p.missing {
		return nil, core.ErrVersionUnavailable
	}
	ps, err := p.fakeVariantPlayback.PrepareExactVariant(ctx, u, k, caps, p.ready)
	if err == nil {
		ps.Resolution.VersionSelector = p.slot
	}
	return ps, err
}

func TestPlexDecisionRetriesMissingCopyOnlyForQualitySlot(t *testing.T) {
	const slot = core.VersionSelectorPrefix + "eyJrIjoidGllciIsImgiOjEwODB9"
	const missing, ready = "missing-1080p", "ready-1080p"
	for _, tc := range []struct {
		name, selector string
		wantAttempts   []string
		wantCode       int
		wantRelease    string
	}{
		{"client picks quality slot", slot, []string{missing, slot}, codeDirectPlayOK, ready},
		{"pinned release", missing, []string{missing}, codeGeneralError, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pb := &missingIssue1439Copy{
				fakeVariantPlayback: &fakeVariantPlayback{fakePlayback: newFakePlayback(sampleInfo), variantProtocol: core.ProtocolHTTP},
				slot:                slot,
				missing:             missing,
				ready:               ready,
			}
			f := newVariantFixture(t, pb)
			auto := testVariantLists()[fightClub.Key][0]
			pick := mkVariant(missing, "1080p", "", false, 1080, "h264", "aac", false, 4000)
			pick.ID = tc.selector
			f.srv.setVariants(&configuredFakeVariants{fakeVariantResolver: f.resolver, plan: []core.ReleaseVariant{auto, pick}})

			path := "/library/metadata/" + fightClub.Key.String()
			headers := []string{"X-Plex-Product", "Plex Web", "Accept", "application/json"}
			media := configuredResponseMedia(t, f.get(t, path, headers...), fightClub.Key)
			if len(media) != 2 {
				t.Fatalf("expected Auto and the issued version, got %+v", media)
			}
			rec := f.get(t, "/video/:/transcode/universal/decision?path="+path+
				"&mediaIndex=1&mediaID="+fmt.Sprint(media[1].ID)+"&session=missing-article&directPlay=1&directStream=1&protocol=hls", headers...)
			if rec.Code != http.StatusOK || decodeJSON(t, rec)["generalDecisionCode"] != float64(tc.wantCode) {
				t.Fatalf("decision %d: %s", rec.Code, rec.Body.String())
			}
			if !slices.Equal(pb.attempts, tc.wantAttempts) {
				t.Fatalf("opens %v, want %v", pb.attempts, tc.wantAttempts)
			}
			ik := playIdentityKey{userID: ownerUser.ID, clientID: "client-1", key: fightClub.Key}
			got, ok := f.srv.playIDs.admittedPartRelease(ik, int64(media[1].ID))
			if got != tc.wantRelease || ok != (tc.wantRelease != "") {
				t.Fatalf("admitted release (%q, %t), want %q", got, ok, tc.wantRelease)
			}
		})
	}
}

type cachedAutoProbePlayback struct {
	*fakeVariantPlayback
	release string
	info    core.MediaInfo
}

func (p *cachedAutoProbePlayback) WithCachedVariantInfo(_ context.Context, _ *core.User, _ *core.Title, variants []core.ReleaseVariant) []core.ReleaseVariant {
	out := append([]core.ReleaseVariant(nil), variants...)
	for i := range out {
		if out[i].Release.ID == p.release {
			out[i].Info = p.info
		}
	}
	return out
}

func TestConfiguredAutoDetailUsesProbedReleaseWhilePickedSlotPlays(t *testing.T) {
	for _, source := range []string{"same playing release", "separately cached release"} {
		t.Run(source, func(t *testing.T) {
			pb := &fakeVariantPlayback{fakePlayback: newFakePlayback(sampleInfo)}
			pb.variantProtocol = core.ProtocolHTTP
			pb.info = issue624ProbedDualAudio("jpn")
			pb.info.Streams[1].Codec, pb.info.Streams[2].Codec = "flac", "flac"
			cached := &cachedAutoProbePlayback{fakeVariantPlayback: pb}
			f := newVariantFixture(t, cached)
			config := &configuredFakeVariants{fakeVariantResolver: f.resolver, plan: testVariantLists()[fightClub.Key]}
			f.srv.setVariants(config)
			config.plan[0].Info = issue624PlaceholderInfo()
			config.plan[0].Info.Streams[0].Width, config.plan[0].Info.Streams[0].Height = 3840, 2160
			if source == "same playing release" {
				config.plan[0].Release = config.plan[1].Release
			}
			headers := []string{"X-Plex-Product", "Plex Web"}
			path := "/library/metadata/" + fightClub.Key.String()
			before := mediaBlock(f.get(t, path, headers...).Body.String(), "Known release 0")
			if len(audioTags(before)) != 1 || !strings.Contains(before, `height="2160"`) {
				t.Fatalf("cold Auto should have the 4K placeholder: %s", before)
			}
			decision := f.get(t, "/video/:/transcode/universal/decision?path="+path+
				"&mediaIndex=1&session=picked&directPlay=1&directStream=1&protocol=hls", headers...)
			if decision.Code != 200 || !strings.Contains(decision.Body.String(), `decision="directplay"`) {
				t.Fatalf("picked version: %d %s", decision.Code, decision.Body.String())
			}
			if source == "separately cached release" {
				cached.release, cached.info = config.plan[0].Release.ID, pb.info
			}
			body := f.get(t, path, headers...).Body.String()
			_, auto, _ := strings.Cut(body, "<Media ")
			auto, _, _ = strings.Cut(auto, "</Media>")
			tracks := audioTags(auto)
			english := audioByLang(tracks, "eng")
			if !strings.Contains(auto, `height="1080"`) || len(tracks) != 2 ||
				streamAttr(english, "codec") != "flac" || streamAttr(english, "selected") != "1" {
				t.Fatalf("warm Auto should show 1080p and both real tracks with English selected: %s", auto)
			}
		})
	}

	t.Run("stable IDs beat stale positions with higher slots", func(t *testing.T) {
		f, pb, resolver := configuredVariantFixture(t)
		plan := testVariantLists()[fightClub.Key]
		plan[1].AboveProfileLimit = true
		plan[1].ID = core.VersionSelectorPrefix + "eyJrIjoidGllciIsImgiOjIxNjAsInMiOiJyZW11eCJ9"
		plan[2] = mkVariant("rel-1080-remux", "1080p Remux", "", false, 1080, "h264", "eac3", false, 9000)
		plan[2].ID = core.VersionSelectorPrefix + "eyJrIjoidGllciIsImgiOjEwODAsInMiOiJyZW11eCJ9"
		f.srv.setVariants(&configuredFakeVariants{fakeVariantResolver: resolver, plan: plan})
		path := "/library/metadata/" + fightClub.Key.String()
		headers := []string{"X-Plex-Product", "Plex for Apple TV", "Accept", "application/json"}
		media := configuredResponseMedia(t, f.get(t, path, headers...), fightClub.Key)
		if len(media) != 3 {
			t.Fatalf("expected Auto and two picks, got %+v", media)
		}
		if !media[0].Selected || media[1].Height != 0 || media[1].ID == media[0].ID || media[1].Part[0].Key == "" {
			t.Fatalf("expected Auto selected and the higher offer selectable without advertising its file facts: %+v", media)
		}
		base := "/video/:/transcode/universal/decision?path=" + path + "&mediaIndex=1"
		rec := f.get(t, base+"&session=auto&mediaID="+fmt.Sprint(media[0].ID), headers...)
		if rec.Code != http.StatusOK || pb.prepared != 1 || len(pb.variantCalls) != 0 {
			t.Fatalf("Auto opened a pick: HTTP %d, exact opens %v", rec.Code, pb.variantCalls)
		}
		rec = f.get(t, base+"&session=remux&key="+url.QueryEscape(media[2].Part[0].Key), headers...)
		if rec.Code != http.StatusOK || len(pb.variantCalls) != 1 || pb.variantCalls[0] != "rel-1080-remux" {
			t.Fatalf("1080p pick: HTTP %d, exact opens %v", rec.Code, pb.variantCalls)
		}
		start := httptest.NewRequest(http.MethodGet, strings.Replace(base, "/decision?", "/start.m3u8?", 1)+"&session=remux", nil)
		pr := &Request{User: &ownerUser, ClientID: "client-1"}
		play, err := f.srv.parsePlayRequest(start.WithContext(withRequest(start.Context(), pr)))
		// The Part names the file the row listed; while the issued row still
		// lists it, the pick opens as that row's slot.
		if err != nil || play.partReleaseID != plan[2].Release.ID {
			t.Fatalf("start with the same stale position: Part names %q, error %v", play.partReleaseID, err)
		}
		if got := f.srv.resolveVariantSelection(start.Context(), pr, &play); got != plan[2].ID {
			t.Fatalf("the Part for %s selects %q, want its row %q", plan[2].Release.ID, got, plan[2].ID)
		}
		rec = f.get(t, base+"&session=uhd&mediaID="+fmt.Sprint(media[1].ID), headers...)
		if rec.Code != http.StatusOK || len(pb.variantCalls) != 2 || pb.variantCalls[1] != plan[1].Release.ID {
			t.Fatalf("4K pick: HTTP %d, exact opens %v", rec.Code, pb.variantCalls)
		}
	})

}

func configuredResponseMedia(t *testing.T, r *httptest.ResponseRecorder, key core.RatingKey) []wireMedia {
	t.Helper()
	if r.Code != 200 {
		t.Fatalf("HTTP %d: %s", r.Code, r.Body.String())
	}
	var root any
	if e := json.Unmarshal(r.Body.Bytes(), &root); e != nil {
		t.Fatal(e)
	}
	var out []wireMedia
	var visit func(any)
	visit = func(x any) {
		switch v := x.(type) {
		case map[string]any:
			if v["ratingKey"] == key.String() {
				b, _ := json.Marshal(v["Media"])
				if e := json.Unmarshal(b, &out); e != nil {
					t.Fatal(e)
				}
				return
			}
			for _, child := range v {
				visit(child)
			}
		case []any:
			for _, child := range v {
				visit(child)
			}
		}
	}
	visit(root)
	if len(out) == 0 {
		t.Fatal("no playable Media")
	}
	return out
}
