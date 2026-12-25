package overlays

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/ratings"
	"github.com/braedonsaunders/ether/internal/store"
)

type studioFakeImages struct {
	poster []byte
	logo   []byte
	paths  []string
}

func (f *studioFakeImages) Get(_ context.Context, path string, _ int) ([]byte, string, error) {
	f.paths = append(f.paths, path)
	if strings.Contains(path, "logo") && len(f.logo) > 0 {
		return f.logo, "image/png", nil
	}
	return f.poster, "image/jpeg", nil
}

func makeTestPosterJPEG(t *testing.T, w, h int, fill color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(fill), image.Point{}, draw.Src)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTestLogoPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, image.Rect(10, 10, w-10, h-10), image.NewUniform(color.RGBA{255, 255, 255, 255}), image.Point{}, draw.Src)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestStudioPresetsCatalogAndEndpoint(t *testing.T) {
	presets := Presets()
	if len(presets) < 8 {
		t.Fatalf("expected at least 8 curated presets, got %d", len(presets))
	}
	seen := make(map[string]bool, len(presets))
	for _, p := range presets {
		if p.ID == "" || p.Name == "" {
			t.Fatalf("preset missing id or name: %+v", p)
		}
		if seen[p.ID] {
			t.Fatalf("duplicate preset id: %s", p.ID)
		}
		seen[p.ID] = true
		applied, ok := ApplyPreset(Settings{}, p.ID)
		if !ok {
			t.Fatalf("ApplyPreset(%q) returned false", p.ID)
		}
		if !applied.UsesStudioCompositor() {
			t.Fatalf("preset %q must route through studio compositor", p.ID)
		}
		if err := validateSettings(applied); err != nil {
			t.Fatalf("preset %q invalid: %v", p.ID, err)
		}
	}

	s := New(nil, Options{})
	w := httptest.NewRecorder()
	s.Router(nil, nil).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/presets", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /presets = %d %s", w.Code, w.Body.String())
	}
	var payload struct {
		Presets []Preset `json:"presets"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil || len(payload.Presets) != len(presets) {
		t.Fatalf("unexpected /presets payload: len=%d err=%v", len(payload.Presets), err)
	}
}

func TestStudioValidationRejectsInvalidFieldsAndRules(t *testing.T) {
	s := New(nil, Options{})
	router := s.Router(nil, nil)
	badPayloads := []string{
		`{"artworkMode":"ocr"}`,
		`{"logoSize":"giant"}`,
		`{"vignette":"rainbow"}`,
		`{"ratingLayout":"marquee"}`,
		`{"ratingPalette":"neon"}`,
		`{"ribbonShape":"star"}`,
		`{"ribbonFinish":"gloss"}`,
		`{"qualityStyle":"banner"}`,
		`{"rules":[{"id":"r1"}]}`,
		`{"rules":[{"id":"r1","client":"kodi"}]}`,
		`{"rules":[{"id":"r1","library":"Kids","preset":"does_not_exist"}]}`,
		`{"rules":[{"id":"dup","library":"Kids"},{"id":"dup","client":"stremio"}]}`,
	}
	for _, body := range badPayloads {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/settings", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d: %s", body, w.Code, w.Body.String())
		}
	}
}

func TestStudioRuleSpecificityAndScopedVersionInvalidation(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	base, _ := ApplyPreset(Settings{}, "frosted_notch")
	base.Rules = []StyleRule{
		{ID: "client-stremio", Client: "stremio", Preset: "tinted_sash"},
		{ID: "lib-kids", Library: "Kids", Preset: "clean_posters"},
		{ID: "both", Library: "TV Shows", Client: "mediabrowser", Preset: "scorebar_notch"},
	}

	if err := validateSettings(base); err != nil {
		t.Fatalf("valid rules rejected: %v", err)
	}
	if got := ResolveSettings(base, "Movies", "plex"); got.RatingLayout != RatingLayoutFrostedBar {
		t.Fatalf("unmatched scope got %q, want frosted_bar", got.RatingLayout)
	}
	if got := ResolveSettings(base, "Movies", "stremio"); got.RatingLayout != RatingLayoutMinimalist || got.RibbonShape != RibbonShapeSash {
		t.Fatalf("client rule got layout=%q ribbon=%q", got.RatingLayout, got.RibbonShape)
	}
	if got := ResolveSettings(base, "Kids", "stremio"); got.RatingLayout != RatingLayoutOff {
		t.Fatalf("library rule must beat client-only rule, got layout=%q", got.RatingLayout)
	}
	if got := ResolveSettings(base, "TV Shows", "mediabrowser"); got.RatingLayout != RatingLayoutScoreBar {
		t.Fatalf("library+client rule must win, got layout=%q", got.RatingLayout)
	}

	s := New(db, Options{
		Facts: func(context.Context, *core.User, *core.Title) Facts {
			return Facts{NewSeason: true, Width: 3840, Height: 2160, HDR: true}
		},
	})
	if err := s.SaveSettings(ctx, base); err != nil {
		t.Fatal(err)
	}
	title := &core.Title{Key: core.ShowKey(42), Type: core.TypeShow, PosterPath: "/poster.jpg", Rating: 8.6, VoteCount: 1000, Year: 2024}
	vDefault := s.Version(ctx, nil, title, "en")
	vKids := s.Version(WithScope(ctx, "Kids", "plex"), nil, title, "en")
	vStremio := s.Version(WithScope(ctx, "Movies", "stremio"), nil, title, "en")
	if vDefault == vKids || vDefault == vStremio || vKids == vStremio {
		t.Fatalf("scoped versions must differ: default=%s kids=%s stremio=%s", vDefault, vKids, vStremio)
	}
}

func TestStudioRenderModesAndClearlogoComposite(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	posterBytes := makeTestPosterJPEG(t, 500, 750, color.RGBA{45, 72, 105, 255})
	logoBytes := makeTestLogoPNG(t, 280, 90)
	images := &studioFakeImages{poster: posterBytes, logo: logoBytes}

	s := New(db, Options{
		Images: images,
		Facts: func(context.Context, *core.User, *core.Title) Facts {
			return Facts{NewSeason: true, Width: 3840, Height: 2160, DolbyVision: true, Atmos: true}
		},
	})

	title := &core.Title{
		Key:           core.ShowKey(7),
		Type:          core.TypeShow,
		PosterPath:    "/poster.jpg",
		LogoPath:      "/logo.png",
		Year:          2025,
		Runtime:       48 * time.Minute,
		ContentRating: "TV-MA",
		Rating:        8.7,
		VoteCount:     500,
	}

	rendered := make(map[string][]byte)
	for _, id := range []string{"frosted_notch", "tinted_sash", "scorebar_notch", "clean_sash", "original_min", "cinema_glass", "spotlight_solid"} {
		cfg, ok := ApplyPreset(Settings{}, id)
		if !ok {
			t.Fatalf("missing preset %s", id)
		}
		if err := s.SaveSettings(ctx, cfg); err != nil {
			t.Fatalf("save %s: %v", id, err)
		}
		out, ct, err := s.Poster(ctx, nil, title, "en")
		if err != nil || ct != "image/jpeg" {
			t.Fatalf("render %s failed: ct=%q err=%v", id, ct, err)
		}
		if bytes.Equal(out, posterBytes) {
			t.Fatalf("preset %s did not composite poster", id)
		}
		img, err := jpeg.Decode(bytes.NewReader(out))
		if err != nil || img.Bounds().Dx() != 500 || img.Bounds().Dy() != 750 {
			t.Fatalf("preset %s invalid output dimensions: %v", id, err)
		}
		rendered[id] = out
	}
	if bytes.Equal(rendered["frosted_notch"], rendered["tinted_sash"]) {
		t.Fatal("frosted_notch and tinted_sash rendered identical pixels")
	}
	if bytes.Equal(rendered["frosted_notch"], rendered["scorebar_notch"]) {
		t.Fatal("frosted_notch and scorebar_notch rendered identical pixels")
	}
	if bytes.Equal(rendered["cinema_glass"], rendered["spotlight_solid"]) {
		t.Fatal("cinema_glass and spotlight_solid rendered identical pixels")
	}

	// Landscape 16:9 rendering path must also succeed cleanly.
	widePoster := makeTestPosterJPEG(t, 960, 540, color.RGBA{30, 50, 75, 255})
	images.poster = widePoster
	cfg, _ := ApplyPreset(Settings{}, "frosted_notch")
	cfg.Landscape = true
	if err := s.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	wideOut, _, err := s.PosterSized(ctx, nil, title, "en", 960)
	if err != nil {
		t.Fatalf("landscape render failed: %v", err)
	}
	wideImg, err := jpeg.Decode(bytes.NewReader(wideOut))
	if err != nil || wideImg.Bounds().Dx() != 960 || wideImg.Bounds().Dy() != 540 {
		t.Fatalf("landscape dimensions mismatch: %v", err)
	}
}

func TestStudioTopZoneNeverOverlapsAcrossAllPresets(t *testing.T) {
	s := New(nil, Options{})
	elements := PosterElements{
		StatusLabels:  []string{"Leaving Dec 16"},
		QualityTokens: []string{"4K", "DV", "ATMOS"},
		RatingLabels:  []string{"8.6"},
		DetailParts:   []string{"2024", "48m"},
		NumericScore:  8.6,
		ContentRating: "PG-13",
		Year:          2024,
		Frame:         &frameMark{Label: "Newly added"},
	}
	for _, w := range []int{342, 500} {
		h := w * 3 / 2
		scale := float64(w) / 500.0
		for _, p := range Presets() {
			cfg, _ := ApplyPreset(Settings{}, p.ID)
			plan, err := s.planTopZone(w, h, elements, cfg, scale)
			if err != nil {
				t.Fatalf("planTopZone(%s, %d): %v", p.ID, w, err)
			}
			if !plan.ribbonRect.Empty() && !plan.qualityRect.Empty() {
				if plan.ribbonRect.Overlaps(plan.qualityRect) {
					t.Fatalf("preset %s at %dpx overlaps: ribbon=%v quality=%v", p.ID, w, plan.ribbonRect, plan.qualityRect)
				}
			}
			if cfg.Quality && cfg.QualityStyle != QualityStyleOff {
				if len(plan.qualityTokens) == 0 || plan.qualityTokens[0] != "4K" {
					t.Fatalf("preset %s at %dpx missing resolution in quality mark: %+v", p.ID, w, plan.qualityTokens)
				}
			}
			if cfg.StatusFrame.active() && cfg.StatusFrame.Banner == "top" {
				sc := func(v float64) int { return max(1, int(math.Round(v*scale))) }
				frame := cfg.StatusFrame.layout(image.Rect(0, 0, w, h), sc, scale)
				if plan.qualityRect.Min.Y < frame.band.Max.Y || plan.qualityRect.Max.X > w-frame.inset {
					t.Fatalf("preset %s at %dpx did not clear the frame: banner=%v inset=%d quality=%v", p.ID, w, frame.band, frame.inset, plan.qualityRect)
				}
			}
		}
	}
}

func TestStudioContentRatingShownAtMostOnceAndCleanSashShowsQuality(t *testing.T) {
	s := New(nil, Options{})
	cases := []struct {
		name     string
		elements PosterElements
	}{
		{
			name: "4K DV Atmos PG-13",
			elements: PosterElements{
				StatusLabels:  []string{"Leaving Dec 16"},
				QualityTokens: []string{"4K", "DV", "ATMOS"},
				RatingLabels:  []string{"8.6"},
				DetailParts:   []string{"2024", "48m"},
				NumericScore:  8.6,
				ContentRating: "PG-13",
				Year:          2024,
			},
		},
		{
			name: "SD TV-14",
			elements: PosterElements{
				StatusLabels:  []string{"New Season"},
				QualityTokens: []string{"SD"},
				RatingLabels:  []string{"7.8"},
				DetailParts:   []string{"2025", "48m"},
				NumericScore:  7.8,
				ContentRating: "TV-14",
				Year:          2025,
			},
		},
	}

	for _, tc := range cases {
		for _, p := range Presets() {
			cfg, _ := ApplyPreset(Settings{}, p.ID)
			plan, err := s.planTopZone(500, 750, tc.elements, cfg, 1.0)
			if err != nil {
				t.Fatalf("%s / %s: %v", tc.name, p.ID, err)
			}
			bottom := bottomDetailParts(tc.elements, cfg, plan.showsAge)
			bottomHasAge := false
			for _, part := range bottom {
				if part == tc.elements.ContentRating {
					bottomHasAge = true
				}
			}
			if plan.showsAge && bottomHasAge {
				t.Fatalf("%s / %s duplicated content rating %q in both top corner and bottom bar", tc.name, p.ID, tc.elements.ContentRating)
			}
			if p.ID == "clean_sash" && len(plan.qualityTokens) == 0 {
				t.Fatalf("%s / clean_sash failed to show verified quality", tc.name)
			}
		}
	}
}

func TestStudioCinemaAndSpotlightSingleCompactRowAndCleanLabels(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	title := &core.Title{
		Key:           core.MovieKey(55),
		Type:          core.TypeMovie,
		Year:          2024,
		Runtime:       48 * time.Minute,
		ContentRating: "PG-13",
	}
	facts := Facts{
		LastChance:  time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC),
		Width:       3840,
		Height:      2160,
		DolbyVision: true,
		Atmos:       true,
	}
	scores := []ratings.Badge{
		{Source: "tomatoes", Value: 94.0, Scale: 100},
		{Source: "imdb", Value: 7.2, Scale: 10},
		{Source: "metacritic", Value: 88.0, Scale: 100},
	}

	s := New(nil, Options{})
	for _, id := range []string{"cinema_glass", "spotlight_solid"} {
		cfg, _ := ApplyPreset(Settings{}, id)
		plan := posterPlan(title, cfg, now, facts, scores, nil, nil, "en-US")
		joined := strings.Join(plan.Labels, " | ")
		if strings.Contains(joined, "PLAYED") || strings.Contains(joined, "ROW") || strings.Contains(joined, "/100") {
			t.Fatalf("%s emitted raw internal labels: %q", id, joined)
		}
		if !strings.Contains(joined, "RT 94%") || !strings.Contains(joined, "IMDb 7.2") || !strings.Contains(joined, "Leaving Dec 16") {
			t.Fatalf("%s missing expected studio-formatted labels: %q", id, joined)
		}

		items, _, _, _, err := s.planStudioPillRow(500, 750, plan.Elements, cfg, false, 1.0)
		if err != nil {
			t.Fatalf("%s pill row error: %v", id, err)
		}
		if len(items) < 3 {
			t.Fatalf("%s expected all 3 rating sources on one row, got %d (%+v)", id, len(items), items)
		}
		rowY := items[0].rect.Min.Y
		for _, it := range items {
			if it.rect.Min.Y != rowY {
				t.Fatalf("%s wrapped pills onto multiple rows: %+v", id, items)
			}
			if it.rect.Max.X > 500-12 {
				t.Fatalf("%s pill overflowed poster width: %+v", id, it.rect)
			}
		}
	}
}

func TestStudioLocaleLeavingDateAndQualityDropOrder(t *testing.T) {
	when := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	if got := formatLeavingDate(when, "en-US"); got != "Leaving Dec 16" {
		t.Fatalf("en-US leaving date = %q, want %q", got, "Leaving Dec 16")
	}
	if got := formatLeavingDate(when, "en-GB"); got != "Leaving 16 Dec" {
		t.Fatalf("en-GB leaving date = %q, want %q", got, "Leaving 16 Dec")
	}
	if got := formatLeavingDate(when, "ja-JP"); got != "Leaving 12/16" {
		t.Fatalf("ja-JP leaving date = %q, want %q", got, "Leaving 12/16")
	}

	cands := qualityDropCandidates([]string{"4K", "DV", "ATMOS"}, "PG-13")
	if len(cands) < 3 {
		t.Fatalf("expected >= 3 drop candidates, got %+v", cands)
	}
	if strings.Join(cands[0].tokens, ",") != "4K,DV,ATMOS" {
		t.Fatalf("cand[0] = %v, want [4K DV ATMOS]", cands[0].tokens)
	}
	if strings.Join(cands[1].tokens, ",") != "4K,DV" {
		t.Fatalf("cand[1] must drop Atmos first, got %v", cands[1].tokens)
	}
	if strings.Join(cands[2].tokens, ",") != "4K" {
		t.Fatalf("cand[2] must drop HDR second and keep resolution, got %v", cands[2].tokens)
	}

	// All overlay presets must include all 3 quality tokens at 500px when space permits.
	s := New(nil, Options{})
	elements := PosterElements{
		StatusLabels:  []string{"New Season"},
		QualityTokens: []string{"4K", "DV", "ATMOS"},
		RatingLabels:  []string{"8.6"},
		DetailParts:   []string{"2025", "48m"},
		NumericScore:  8.6,
		ContentRating: "PG-13",
		Year:          2025,
		Frame:         &frameMark{Label: "Newly added"},
	}
	for _, p := range Presets() {
		cfg, _ := ApplyPreset(Settings{}, p.ID)
		if !cfg.Quality || cfg.QualityStyle == QualityStyleOff {
			continue
		}
		plan, err := s.planTopZone(500, 750, elements, cfg, 1.0)
		if err != nil {
			t.Fatalf("%s: %v", p.ID, err)
		}
		if strings.Join(plan.qualityTokens, ",") != "4K,DV,ATMOS" {
			t.Fatalf("preset %s showed inconsistent quality tokens %v, want [4K DV ATMOS]", p.ID, plan.qualityTokens)
		}
	}
}

func TestStudioTextlessPreferenceAndTruthfulFacts(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	s := New(db, Options{
		Facts: func(context.Context, *core.User, *core.Title) Facts {
			return Facts{} // Unplayed: quality tokens MUST stay empty.
		},
	})
	cfg, _ := ApplyPreset(Settings{}, "frosted_notch")
	cfg.Localize = true
	if err := s.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	title := &core.Title{
		Key:        core.MovieKey(99),
		Type:       core.TypeMovie,
		PosterPath: "/default.jpg",
		LogoPath:   "/logo.png",
		Year:       2024,
	}
	if err := s.SaveArtwork(ctx, title.Key, Artwork{
		Posters: []Variant{
			{Path: "/en.jpg", Language: "en"},
			{Path: "/textless.jpg", Language: ""},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Textless mode with a clearlogo selects the language-less poster.
	poster, _ := s.Paths(ctx, nil, title, "en")
	if poster != "/textless.jpg" {
		t.Fatalf("textless mode selected %q, want /textless.jpg", poster)
	}

	// Without a clearlogo, falls back to localized poster so title text isn't lost.
	noLogo := *title
	noLogo.LogoPath = ""
	poster, _ = s.Paths(ctx, nil, &noLogo, "en")
	if poster != "/en.jpg" {
		t.Fatalf("without clearlogo selected %q, want /en.jpg", poster)
	}

	// Truthful quality invariant: unobserved playback emits zero quality tokens.
	report, err := s.Inspect(ctx, nil, title)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Elements.QualityTokens) != 0 {
		t.Fatalf("fabricated quality tokens for unplayed title: %+v", report.Elements.QualityTokens)
	}
}

func TestStudioClearlogoOnlyPaintedOnConfirmedTextlessArtwork(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	posterBytes := makeTestPosterJPEG(t, 500, 750, color.RGBA{32, 48, 72, 255})
	wideBytes := makeTestPosterJPEG(t, 960, 540, color.RGBA{26, 42, 64, 255})
	logoBytes := makeTestLogoPNG(t, 280, 90)

	var providerArtwork Artwork
	images := &studioFakeImages{poster: posterBytes, logo: logoBytes}
	var ownerStamp string
	s := New(db, Options{
		Images: images,
		Variants: func(context.Context, *core.Title, string) (Artwork, error) {
			return providerArtwork, nil
		},
		OwnerPosterVersion: func(*core.Title) string {
			return ownerStamp
		},
	})

	// Textless mode with no other overlays so any compositing comes solely from clearlogo.
	cfg := Settings{
		Enabled:      true,
		ArtworkMode:  ArtworkModeTextless,
		Vignette:     VignetteNone,
		RatingLayout: RatingLayoutOff,
		RibbonShape:  RibbonShapeOff,
		QualityStyle: QualityStyleOff,
	}
	if err := s.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	title := &core.Title{
		Key:          core.ShowKey(77),
		Type:         core.TypeShow,
		PosterPath:   "/titled-en.jpg",
		BackdropPath: "/backdrop-en.jpg",
		LogoPath:     "/logo.png",
	}

	hasLogoLayer := func(cp *canvasPreview) bool {
		for _, layer := range cp.Layers {
			if layer.ID == "logo" {
				return true
			}
		}
		return false
	}
	findLogoReport := func(rep Presentation) *LayerReport {
		for i := range rep.Layers {
			if rep.Layers[i].Key == "logo" {
				return &rep.Layers[i]
			}
		}
		return nil
	}

	// 1. Only titled variants exist -> clearlogo MUST be skipped everywhere.
	providerArtwork = Artwork{
		Posters:   []Variant{{Path: "/titled-en.jpg", Language: "en"}},
		Backdrops: []Variant{{Path: "/backdrop-en.jpg", Language: "en"}},
	}
	images.paths = nil
	out, _, err := s.Poster(ctx, nil, title, "en")
	if err != nil {
		t.Fatalf("titled fallback Poster failed: %v", err)
	}
	if !bytes.Equal(out, posterBytes) {
		t.Fatal("clearlogo was painted onto a titled poster")
	}
	cp := &canvasPreview{}
	if _, _, err := s.Poster(context.WithValue(ctx, canvasPreviewKey{}, cp), nil, title, "en"); err != nil {
		t.Fatalf("titled fallback canvas preview failed: %v", err)
	}
	if hasLogoLayer(cp) {
		t.Fatal("canvas preview included logo layer over titled poster")
	}
	rep, err := s.InspectWithLang(ctx, nil, title, "en")
	if err != nil {
		t.Fatalf("InspectWithLang failed: %v", err)
	}
	if lr := findLogoReport(rep); lr == nil || lr.State != "unavailable" {
		t.Fatalf("expected logo layer report unavailable for titled poster, got %+v", lr)
	}

	// 2. Provider has a textless poster -> selects textless poster and paints clearlogo.
	providerArtwork = Artwork{
		Posters: []Variant{
			{Path: "/titled-en.jpg", Language: "en"},
			{Path: "/textless-poster.jpg", Language: ""},
		},
		Backdrops: []Variant{
			{Path: "/backdrop-en.jpg", Language: "en"},
			{Path: "/textless-backdrop.jpg", Language: ""},
		},
	}
	images.paths = nil
	out, _, err = s.Poster(ctx, nil, title, "en")
	if err != nil {
		t.Fatalf("textless Poster failed: %v", err)
	}
	if bytes.Equal(out, posterBytes) {
		t.Fatal("expected clearlogo composite over textless poster")
	}
	fetchedTextless := false
	for _, p := range images.paths {
		if p == "/textless-poster.jpg" {
			fetchedTextless = true
		}
	}
	if !fetchedTextless {
		t.Fatalf("expected /textless-poster.jpg fetch, got %v", images.paths)
	}
	cp = &canvasPreview{}
	if _, _, err := s.Poster(context.WithValue(ctx, canvasPreviewKey{}, cp), nil, title, "en"); err != nil {
		t.Fatalf("textless canvas preview failed: %v", err)
	}
	if !hasLogoLayer(cp) {
		t.Fatal("canvas preview omitted logo layer for confirmed textless poster")
	}
	rep, err = s.InspectWithLang(ctx, nil, title, "en")
	if err != nil {
		t.Fatalf("InspectWithLang failed: %v", err)
	}
	if lr := findLogoReport(rep); lr == nil || lr.State != "ready" {
		t.Fatalf("expected logo layer report ready for textless poster, got %+v", lr)
	}

	// 3. LandscapeCard prefers textless backdrop + clearlogo, and skips logo when only titled exists.
	images.poster = wideBytes
	images.paths = nil
	cp = &canvasPreview{}
	if _, _, err := s.LandscapeCard(context.WithValue(ctx, canvasPreviewKey{}, cp), nil, title, "en", 960); err != nil {
		t.Fatalf("textless LandscapeCard failed: %v", err)
	}
	if !hasLogoLayer(cp) {
		t.Fatal("landscape canvas preview omitted logo layer for confirmed textless backdrop")
	}
	providerArtwork.Backdrops = []Variant{{Path: "/backdrop-en.jpg", Language: "en"}}
	cp = &canvasPreview{}
	if _, _, err := s.LandscapeCard(context.WithValue(ctx, canvasPreviewKey{}, cp), nil, title, "en", 960); err != nil {
		t.Fatalf("titled LandscapeCard failed: %v", err)
	}
	if hasLogoLayer(cp) {
		t.Fatal("landscape canvas preview included logo layer over titled backdrop")
	}

	// 4. Owner custom poster override must skip clearlogo even if TMDB has textless art.
	images.poster = posterBytes
	ownerStamp = "owner-v1"
	cp = &canvasPreview{}
	if _, _, err := s.Poster(context.WithValue(ctx, canvasPreviewKey{}, cp), nil, title, "en"); err != nil {
		t.Fatalf("owner override canvas preview failed: %v", err)
	}
	if hasLogoLayer(cp) {
		t.Fatal("canvas preview included logo layer over owner-uploaded poster")
	}
	ownerStamp = ""

	// 5. Pinned titled poster must skip clearlogo; pinned textless poster keeps clearlogo.
	if err := s.SaveArtwork(ctx, title.Key, Artwork{
		PinnedPoster: "/titled-en.jpg",
		Posters:      []Variant{{Path: "/titled-en.jpg", Language: "en"}, {Path: "/textless-poster.jpg", Language: ""}},
	}); err != nil {
		t.Fatal(err)
	}
	cp = &canvasPreview{}
	if _, _, err := s.Poster(context.WithValue(ctx, canvasPreviewKey{}, cp), nil, title, "en"); err != nil {
		t.Fatalf("pinned titled canvas preview failed: %v", err)
	}
	if hasLogoLayer(cp) {
		t.Fatal("canvas preview included logo layer over pinned titled poster")
	}

	if err := s.SaveArtwork(ctx, title.Key, Artwork{
		PinnedPoster: "/textless-poster.jpg",
		Posters:      []Variant{{Path: "/titled-en.jpg", Language: "en"}, {Path: "/textless-poster.jpg", Language: ""}},
	}); err != nil {
		t.Fatal(err)
	}
	cp = &canvasPreview{}
	if _, _, err := s.Poster(context.WithValue(ctx, canvasPreviewKey{}, cp), nil, title, "en"); err != nil {
		t.Fatalf("pinned textless canvas preview failed: %v", err)
	}
	if !hasLogoLayer(cp) {
		t.Fatal("canvas preview omitted logo layer for pinned textless poster")
	}
}

// TMDB keeps some logos only as SVG (Heat, 1995) and serves each one as PNG
// under the same name. The poster takes the PNG, and its report only says
// ready for a logo that can be drawn.
func TestStudioClearlogoFromSVG(t *testing.T) {
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	poster := makeTestPosterJPEG(t, 500, 750, color.RGBA{32, 48, 72, 255})
	images := &svgLogoImages{png: makeTestLogoPNG(t, 280, 90)}
	images.poster = poster
	s := New(db, Options{Images: images, Variants: func(context.Context, *core.Title, string) (Artwork, error) {
		return Artwork{Posters: []Variant{{Path: "/titled.jpg", Language: "en"}, {Path: "/textless.jpg"}}}, nil
	}})
	cfg := Settings{Enabled: true, ArtworkMode: ArtworkModeTextless, Vignette: VignetteNone, RatingLayout: RatingLayoutOff, RibbonShape: RibbonShapeOff, QualityStyle: QualityStyleOff}
	if err := s.SaveSettings(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	title := &core.Title{Key: core.MovieKey(949), Type: core.TypeMovie, Title: "Heat", PosterPath: "/titled.jpg", LogoPath: "/logo.svg"}
	look := func() (*canvasPreview, string) {
		t.Helper()
		cp := &canvasPreview{}
		if _, _, err := s.Poster(context.WithValue(t.Context(), canvasPreviewKey{}, cp), nil, title, "en"); err != nil {
			t.Fatal(err)
		}
		report := s.inspectWithAspect(context.WithValue(t.Context(), studioExplainKey{}, true), nil, title, cfg, "en", false)
		for _, layer := range report.Layers {
			if layer.Key == "logo" {
				return cp, layer.State
			}
		}
		return cp, ""
	}
	painted := func(cp *canvasPreview) bool {
		return slices.ContainsFunc(cp.Layers, func(layer CanvasLayer) bool { return layer.ID == "logo" })
	}
	if cp, state := look(); !painted(cp) || state != "ready" {
		t.Fatalf("SVG logo painted %v, reported %q", painted(cp), state)
	}
	images.png = nil
	if cp, state := look(); painted(cp) || state != "unavailable" {
		t.Fatalf("logo that can't be read painted %v, reported %q", painted(cp), state)
	}
}

type svgLogoImages struct {
	studioFakeImages
	png []byte
}

func (f *svgLogoImages) Get(ctx context.Context, path string, w int) ([]byte, string, error) {
	switch path {
	case "/logo.svg":
		return []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 4 1"><style>.a{fill:#fff}</style><path class="a" d="M0 0h4v1z"/></svg>`), "image/svg+xml", nil
	case "/logo.png":
		return f.png, "image/png", nil
	}
	return f.studioFakeImages.Get(ctx, path, w)
}
