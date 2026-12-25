package overlays

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	ratingkit "github.com/braedonsaunders/ether/internal/frontend/kit/ratings"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/ratings"
)

// LayerReport describes exactly why a layer is or isn't present in the rendered
// poster. The designer and production compositor share this evaluation.
type LayerReport struct {
	Key      string   `json:"key"`
	State    string   `json:"state"` // ready, unavailable, off, overflow
	Labels   []string `json:"labels"`
	Reason   string   `json:"reason"`
	Overflow []string `json:"overflow,omitempty"`
}
type Presentation struct {
	Labels              []string      `json:"labels"`
	Layers              []LayerReport `json:"layers"`
	EpisodeBadgesOff    bool          `json:"episodeBadgesOff,omitempty"`
	ratingStart         int
	releaseLabel        string
	legacyCertification *legacyCertificationMark
	Elements            PosterElements `json:"elements,omitempty"`
}

func (s *Service) Inspect(ctx context.Context, u *core.User, t *core.Title) (Presentation, error) {
	return s.InspectWithLang(ctx, u, t, "")
}

func (s *Service) InspectWithLang(ctx context.Context, u *core.User, t *core.Title, lang string) (Presentation, error) {
	cfg, err := s.resolvedSettings(ctx)
	if err != nil {
		return Presentation{}, err
	}
	return s.inspectWithAspect(ctx, u, t, cfg, lang, cfg.Landscape), nil
}

type studioExplainKey struct{}

func (s *Service) inspectWithAspect(ctx context.Context, u *core.User, t *core.Title, cfg Settings, lang string, landscape bool) Presentation {
	cfg.landscapeTarget = landscape
	out := s.presentation(ctx, u, t, cfg, lang)
	if cfg.hasCreditsLayer() {
		out.Layers = append(out.Layers, creditsLayerReport(t, cfg, out.Elements.CreditsLabel, lang))
	}
	kind := studioArtworkKind(t, landscape)
	if kind == "backdrop" && s.OwnerArtworkVersion(ctx, t, kind) == "" && t.BackdropPath == "" {
		kind = "poster"
	}
	skipped := s.skipTitleLayers(ctx, t, kind)
	if skipped && kind == "poster" && ctx.Value(studioExplainKey{}) == true {
		if source := s.orderedStudioPosterSource(t); source != nil {
			image, _, err := s.orderedStudioPoster(ctx, source, u, t, cfg, lang, 342, false)
			skipped = err == nil && image.Source == "owner"
		}
	}
	if skipped {
		for _, key := range []string{"logo", "vignette"} {
			out.Layers = append(out.Layers, LayerReport{Key: key, State: "skipped", Labels: []string{}, Reason: "custom_artwork"})
		}
	} else if cfg.ArtworkMode == ArtworkModeTextless {
		out.Layers = append(out.Layers, s.logoLayerReport(ctx, u, t, cfg, lang, landscape))
	}
	return out
}

func (s *Service) logoLayerReport(ctx context.Context, u *core.User, t *core.Title, cfg Settings, lang string, landscape bool) LayerReport {
	l := LayerReport{Key: "logo", State: "off", Labels: []string{}, Reason: "Layer switched off"}
	if !cfg.Enabled {
		l.Reason = "Ether posters switched off"
		return l
	}
	if cfg.Canvas != nil && cfg.Canvas.isHidden("logo") {
		l.Reason = "Clearlogo layer is hidden"
		return l
	}
	if t == nil || t.Type == core.TypeEpisode {
		l.State = "unavailable"
		l.Reason = "Clearlogo is not added to episode stills"
		return l
	}
	if t.LogoPath == "" || ctx.Value(studioExplainKey{}) == true && len(s.loadClearlogo(ctx, t)) == 0 {
		l.State = "unavailable"
		l.Reason = "No clearlogo available for this title"
		return l
	}
	var isTextless bool
	if landscape {
		art := s.resolveArtwork(ctx, u, t, cfg, lang, true, artworkTargetLandscape)
		if art.Backdrop != "" {
			isTextless = art.BackdropTextless
		} else {
			isTextless = art.PosterTextless
		}
	} else if !s.usesExternalPosterOverride(ctx, t) {
		art := s.resolveArtwork(ctx, u, t, cfg, lang, true, artworkTargetPoster)
		isTextless = art.PosterTextless
	}
	if !isTextless {
		l.State = "unavailable"
		l.Reason = "Skipped clearlogo because selected artwork already carries a title"
		return l
	}
	l.State = "ready"
	l.Reason = "Textless artwork paired with clearlogo"
	return l
}

const maxPosterLabels = 6

// ArtworkRowFacts reports the catalogue facts outside the title row that
// active poster and landscape layers can use.
func (s *Service) ArtworkRowFacts(ctx context.Context) core.TitleFacts {
	if s == nil {
		return 0
	}
	cfg, err := s.resolvedSettings(ctx)
	if err != nil || !cfg.Enabled {
		return 0
	}
	var facts core.TitleFacts
	if cfg.showsPortraitGenre() || cfg.Details && cfg.Canvas != nil && cfg.Canvas.LandscapeLook != nil {
		facts |= core.FactGenres
	}
	if cfg.showsCreditsLayer() {
		facts |= core.FactKeywords
	}
	return facts
}

func (cfg Settings) showsPortraitGenre() bool {
	return cfg.RatingLayout != RatingLayoutOff && (cfg.Ratings || cfg.Details || cfg.RatingLayout == RatingLayoutInfoStrip && cfg.ShowAgeRating()) &&
		cfg.Layers != nil && cfg.Layers.Info != nil && slices.Contains(cfg.Layers.Info.Fields, "genre") &&
		(cfg.Canvas == nil || !cfg.Canvas.isHidden("ratings"))
}

func episodeBadgesOff(t *core.Title, cfg Settings) bool {
	return t.Type == core.TypeEpisode && !cfg.BadgesOnEpisodes()
}

func (s *Service) presentation(ctx context.Context, u *core.User, t *core.Title, cfg Settings, lang string) Presentation {
	if episodeBadgesOff(t, cfg) && ctx.Value(canvasPreviewKey{}) == nil {
		return posterPlan(t, cfg, time.Time{}, Facts{}, nil, nil, nil, lang)
	}
	evalCfg := cfg
	if preview, _ := ctx.Value(canvasPreviewKey{}).(*canvasPreview); preview != nil && cfg.Canvas != nil {
		evalCfg.Enabled = true
	}
	var f Facts
	wantQuality := evalCfg.Quality || (evalCfg.Status && evalCfg.RibbonTrigger == RibbonTriggerQuality)
	if evalCfg.Enabled && (evalCfg.Status || wantQuality) {
		if s.o.FactsFor != nil {
			f = s.o.FactsFor(ctx, u, t, evalCfg.Status, wantQuality)
		} else if s.o.Facts != nil {
			f = s.o.Facts(ctx, u, t)
		}
	}
	sets := s.PluginBadgeSets(ctx)
	var pluginLabels map[string][]string
	if evalCfg.Enabled && len(sets) > 0 {
		pluginLabels = s.pluginBadgeLabelsForTitle(ctx, t, evalCfg, sets)
	}
	var scores []ratings.Badge
	wantRatings := evalCfg.Ratings || (evalCfg.Status && evalCfg.RibbonTrigger == RibbonTriggerTopRated)
	if evalCfg.Enabled && wantRatings {
		scores = s.posterRatings(ctx, t, evalCfg.RatingSources, sets, pluginLabels)
	}
	regions, _ := contentrating.ViewerRegions(ctx)
	preview, _ := ctx.Value(canvasPreviewKey{}).(*canvasPreview)
	if len(regions) == 0 && (evalCfg.usesRegionalAgeRating() || preview != nil || (evalCfg.AgeStyle != "" && t.ContentRating == "")) {
		var serverRegion string
		if s.o.CatalogRegion != nil {
			serverRegion = s.o.CatalogRegion()
		}
		regions = contentrating.PreferredRegions(lang, serverRegion)
	}
	now := s.o.Now()
	if evalCfg.showsCreditsLayer() {
		page, _ := ctx.Value(creditsPageKey{}).(map[core.RatingKey]core.CreditsEvidence)
		if evidence, ok := page[t.Key]; ok {
			f.credits = &evidence
		}
	}
	result := posterPlan(t, evalCfg, now, f, scores, sets, pluginLabels, lang, regions...)
	if evalCfg.Enabled && !result.EpisodeBadgesOff && evalCfg.StatusFrame.active() {
		ctx = s.withFrameEvidence(ctx, []core.Title{*t})
		evidence, _ := ctx.Value(frameEvidenceKey{}).(map[core.RatingKey]frameEvidence)
		result.Elements.Frame = evalCfg.StatusFrame.mark(t, now, evidence[t.Key], lang)
		if mark := result.Elements.Frame; mark != nil && !mark.releaseDate.IsZero() {
			result.releaseLabel = rowtext.ReleaseDateLabel(mark.releaseDate, now, lang)
		}
	}
	if preview != nil {
		preview.creditsLang = lang
		preview.ageText, _ = posterAge(t, Settings{AgeStyle: AgeStyleShield}, lang, regions)
		preview.officialAgeText, preview.ageBadgeKey = posterAge(t, Settings{AgeRatingFormat: AgeRatingBadge, RatingLayout: RatingLayoutPills}, lang, regions)
		preview.numericAgeText, _ = posterAge(t, Settings{AgeRatingFormat: AgeRatingNumber}, lang, regions)
	}
	return result
}

func firstEnabledPluginLabel(cfg Settings, pluginSets []PluginBadgeSet, pluginLabels map[string][]string) string {
	for _, ps := range pluginSets {
		if cfg.IsBadgeSetDisabled(ps.PluginID, ps.Key) {
			continue
		}
		layerKey := ps.LayerKey
		if layerKey == "" {
			layerKey = "plugin:" + ps.PluginID + ":" + ps.Key
		}
		for _, label := range pluginLabels[layerKey] {
			if clean := sanitizeLabel(label); clean != "" {
				return clean
			}
		}
	}
	return ""
}

func ribbonQualityLabel(tokens []string) string {
	has4K, hasDV, hasHDR := false, false, false
	for _, tok := range tokens {
		switch strings.ToUpper(strings.TrimSpace(tok)) {
		case "4K":
			has4K = true
		case "DV":
			hasDV = true
		case "HDR", "HDR10", "HDR10+":
			hasHDR = true
		}
	}
	switch {
	case has4K:
		return "4K UHD"
	case hasDV:
		return "DOLBY VISION"
	case hasHDR:
		return "HDR"
	default:
		return ""
	}

}

func posterAge(t *core.Title, cfg Settings, lang string, regions []string) (age, badge string) {
	age = strings.TrimSpace(t.ContentRating)
	if !cfg.usesRegionalAgeRating() && (cfg.AgeStyle == "" || age != "") {
		return age, ""
	}
	if len(regions) == 0 {
		regions = contentrating.PreferredRegions(lang, "")
	}
	label, country := contentrating.Display(t.ContentRating, t.ContentRatings, regions...)
	switch cfg.AgeRatingFormat {
	case AgeRatingBadge:
		badge = certificationBadgeKey(country, label)
		if badge != "" || (cfg.UsesStudioCompositor() && age == "") {
			age = label
		}
	case AgeRatingNumber, AgeRatingCheck:
		age = numericAge(label, country)
	default:
		age = label
	}
	return age, badge
}

func posterPlan(t *core.Title, cfg Settings, now time.Time, f Facts, scores []ratings.Badge, pluginSets []PluginBadgeSet, pluginLabels map[string][]string, lang string, regions ...string) Presentation {
	out := Presentation{Labels: []string{}, Layers: []LayerReport{}, EpisodeBadgesOff: episodeBadgesOff(t, cfg)}
	enabled := cfg.Enabled && !out.EpisodeBadgesOff
	studio := cfg.UsesStudioCompositor()
	age, badge := strings.TrimSpace(t.ContentRating), ""
	if enabled && cfg.ShowAgeRating() {
		age, badge = posterAge(t, cfg, lang, regions)
	}
	add := func(key string, on bool, labels []string, ready, missing string) {
		l := LayerReport{Key: key, State: "off", Labels: []string{}, Reason: "Layer switched off"}
		switch {
		case out.EpisodeBadgesOff:
			l.Reason = "Episode badges are off"
		case !cfg.Enabled:
			l.Reason = "Ether posters switched off"
		case on:
			l.State = "unavailable"
			l.Reason = missing
			for _, label := range labels {
				label = strings.Map(func(r rune) rune {
					if r < 32 {
						return -1
					}
					return r
				}, label)
				if len(out.Labels) == maxPosterLabels {
					l.Overflow = append(l.Overflow, label)
					continue
				}
				l.Labels = append(l.Labels, label)
				out.Labels = append(out.Labels, label)
			}
			if len(l.Labels) > 0 {
				l.State = "ready"
				l.Reason = ready
			} else if len(l.Overflow) > 0 {
				l.State = "overflow"
				l.Reason = "No room on the poster"
			}
		}
		out.Layers = append(out.Layers, l)
	}

	var scoreAvg float64
	if enabled && len(scores) > 0 {
		var sum float64
		var count int
		for _, b := range scores {
			if b.Scale > 0 {
				sum += (b.Value / b.Scale) * 10
				count++
			}
		}
		if count > 0 {
			scoreAvg = sum / float64(count)
		}
	}

	var observedQuality []string
	if enabled && (cfg.Quality || (cfg.Status && cfg.RibbonTrigger == RibbonTriggerQuality)) {
		if f.Width > 0 || f.Height > 0 {
			label := "SD"
			if core.ResolutionTier(f.Width, f.Height) >= 720 {
				label = core.ResolutionLabel(f.Width, f.Height)
			}
			observedQuality = append(observedQuality, label)
		}
		if f.DolbyVision {
			observedQuality = append(observedQuality, "DV")
		} else if f.HDR {
			observedQuality = append(observedQuality, "HDR")
		}
		if f.Atmos {
			observedQuality = append(observedQuality, "ATMOS")
		}
	}

	var status []string
	var studioStatus []string
	if enabled && cfg.Status {
		var newLabel, studioNewLabel, leavingLabel string
		switch {
		case f.NewSeason:
			if studio {
				newLabel = "New Season"
			} else {
				newLabel = "NEW SEASON"
			}
			studioNewLabel = "New Season"
		case f.NewEpisode:
			if studio {
				newLabel = "New Episode"
			} else {
				newLabel = "NEW EPISODE"
			}
			studioNewLabel = "New Episode"
		case (t.Type == core.TypeMovie || t.Type == core.TypeShow) && !t.Released.IsZero() && !t.Released.After(now) && now.Sub(t.Released) < 30*24*time.Hour:
			if studio {
				newLabel = "New Release"
			} else {
				newLabel = "NEW RELEASE"
			}
			studioNewLabel = "New Release"
		}
		// Returning Series is a broad lifecycle status, not evidence of a recent
		// release. Never turn it into a time-sensitive badge.
		if !f.LastChance.IsZero() && f.LastChance.After(now) {
			leavingLabel = formatLeavingDate(f.LastChance, lang)
		}

		switch cfg.RibbonTrigger {
		case RibbonTriggerStatus:
			if label, _ := showRibbonStatus(t, lang); label != "" {
				status = []string{label}
				studioStatus = status
			}
		case "", RibbonTriggerAutomatic:
			if newLabel != "" {
				status = append(status, newLabel)
				studioStatus = append(studioStatus, studioNewLabel)
			}
			if leavingLabel != "" {
				status = append(status, leavingLabel)
				studioStatus = append(studioStatus, leavingLabel)
			}
		case RibbonTriggerNew:
			if newLabel != "" {
				status = []string{newLabel}
				studioStatus = []string{studioNewLabel}
			}
		case RibbonTriggerLeaving:
			if leavingLabel != "" {
				status = []string{leavingLabel}
				studioStatus = []string{leavingLabel}
			}
		case RibbonTriggerTopRated:
			if scoreAvg >= 8.0 {
				status = []string{"TOP RATED"}
				studioStatus = []string{"TOP RATED"}
			}
		case RibbonTriggerQuality:
			if ql := ribbonQualityLabel(observedQuality); ql != "" {
				status = []string{ql}
				studioStatus = []string{ql}
			}
		case RibbonTriggerCollection:
			label := sanitizeLabel(t.CollectionName)
			if label == "" {
				label = firstEnabledPluginLabel(cfg, pluginSets, pluginLabels)
			}
			if label != "" {
				status = []string{label}
				studioStatus = []string{label}
			}
		case RibbonTriggerCustom:
			if label := sanitizeLabel(cfg.RibbonText); label != "" {
				status = []string{label}
				studioStatus = []string{label}
			}
		}
	}
	add("status", cfg.Status && cfg.RibbonShape != RibbonShapeOff, status, "Recent releases, unwatched episodes or a scheduled row expiry", "No recent release or unwatched new episode")

	var quality []string
	var qualityTokens []string
	if enabled && cfg.Quality {
		if len(observedQuality) > 0 {
			qualityTokens = observedQuality
			if studio {
				quality = append(quality, strings.Join(observedQuality, " · "))
			} else {
				quality = append(quality, "PLAYED "+strings.Join(observedQuality, " · "))
			}
		}
		if cfg.ShowAgeRating() && strings.TrimSpace(age) != "" {
			age := strings.TrimSpace(age)
			switch cfg.QualityStyle {
			case QualityStyleAgeOnly:
				quality = []string{age}
			case QualityStyleQualityAge:
				if len(quality) == 0 {
					quality = []string{age}
				}
			}
		}
	}
	add("quality", cfg.Quality && cfg.QualityStyle != QualityStyleOff, quality, "Verified from this viewer's playback within 30 days; the next release may differ", "No verified playback yet; release-name guesses are excluded")

	var ratingLabels []string
	var studioRatings []string
	var numericScore float64
	ratingsReason := "Source-labelled catalogue or cached provider scores"
	if enabled && cfg.Ratings {
		if studio {
			ratingLabels, ratingsReason = formatStudioRatings(scores, cfg)
			studioRatings = ratingLabels
		} else {
			ratingLabels, ratingsReason = formatRatings(scores, cfg)
			studioRatings, _ = formatStudioRatings(scores, cfg)
		}
		numericScore = scoreAvg
	}
	out.ratingStart = len(out.Labels)
	add("ratings", cfg.Ratings, ratingLabels, ratingsReason, "No rated votes yet; optional rating providers can add more sources")
	var details []string
	var detailBase []string
	var genre string
	if enabled && len(t.Genres) != 0 && (cfg.usesLandscapeLook() && cfg.Details || !cfg.landscapeTarget && cfg.showsPortraitGenre()) {
		// Both row reads and full hydration aggregate genre facts without
		// an order. Use the same displayed genre and version on either path.
		genre = sanitizeLabel(slices.Min(t.Genres))
	}
	detailsReason := "Year, runtime and content rating from the catalogue"
	if enabled && cfg.Details {
		var parts []string
		if cfg.usesLandscapeLook() {
			detailsReason = "Genre and year from the catalogue"
			if genre != "" {
				parts = append(parts, genre)
			}
		}
		if t.Year > 0 {
			y := fmt.Sprint(t.Year)
			parts = append(parts, y)
			detailBase = append(detailBase, y)
		}
		if !cfg.usesLandscapeLook() && t.Runtime > 0 {
			rt := fmt.Sprintf("%dm", int(t.Runtime/time.Minute))
			parts = append(parts, rt)
			detailBase = append(detailBase, rt)
		}
		if !cfg.usesLandscapeLook() && age != "" {
			parts = append(parts, age)
		}
		if len(parts) > 0 {
			details = append(details, strings.Join(parts, " · "))
		}
	}
	detailIndex := len(out.Labels)
	add("details", cfg.Details, details, detailsReason, "No catalogue details available")
	if !studio && badge != "" && len(out.Labels) > detailIndex {
		out.legacyCertification = &legacyCertificationMark{
			Index: detailIndex, Key: badge, Details: strings.Join(detailBase, " · "),
		}
	}
	var allPluginLabels []string
	for _, ps := range pluginSets {
		if ps.RatingMark != "" {
			continue
		}
		layerKey := ps.LayerKey
		if layerKey == "" {
			layerKey = "plugin:" + ps.PluginID + ":" + ps.Key
		}
		on := !cfg.IsBadgeSetDisabled(ps.PluginID, ps.Key)
		setLabel := ps.Label
		if setLabel == "" {
			setLabel = ps.Key
		}
		pluginName := ps.PluginName
		if pluginName == "" {
			pluginName = ps.PluginID
		}
		readyReason := fmt.Sprintf("%s badges from %s", setLabel, pluginName)
		if ps.Description != "" {
			readyReason = fmt.Sprintf("%s (%s): %s", setLabel, pluginName, ps.Description)
		}
		missingReason := fmt.Sprintf("No %s badges pushed for this title by %s", setLabel, pluginName)
		add(layerKey, on, pluginLabels[layerKey], readyReason, missingReason)
		if enabled && on && len(pluginLabels[layerKey]) > 0 {
			allPluginLabels = append(allPluginLabels, pluginLabels[layerKey]...)
		}
	}
	if enabled {
		out.Elements = PosterElements{
			StatusLabels:       studioStatus,
			QualityTokens:      qualityTokens,
			RatingLabels:       studioRatings,
			DetailParts:        detailBase,
			Genre:              genre,
			PluginLabels:       allPluginLabels,
			NumericScore:       numericScore,
			ContentRating:      age,
			certificationBadge: badge,
			Year:               t.Year,
		}
		if cfg.showsCreditsLayer() && t.Type == core.TypeMovie {
			evidence := f.credits
			if evidence == nil {
				local := creditsFromTitle(t)
				evidence = &local
			}
			scene := creditsScene(*evidence, cfg.CreditsLocal)
			out.Elements.CreditsLabel = creditsLabel(scene, lang)
			out.Elements.CreditsFallback = creditsLabel(scene, "en")
		}
		if cfg.Status && cfg.RibbonTrigger == RibbonTriggerStatus {
			out.Elements.statusFallback, out.Elements.StatusColor = showRibbonStatus(t, "en")
		}
		if cfg.Ratings {
			out.Elements.ratingIcons = posterRatingIcons(scores, pluginSets, cfg)
		}
	}
	return out
}

func formatRatings(selected []ratings.Badge, cfg Settings) ([]string, string) {
	if cfg.RatingStyle == "combined" {
		if len(selected) == 0 {
			return nil, "Combined score from selected rating sources"
		}
		var sum float64
		parts := make([]string, 0, len(selected))
		for _, b := range selected {
			sum += (b.Value / b.Scale) * 10
			parts = append(parts, fmt.Sprintf("%s %.1f/%.0f", strings.ToUpper(b.Source), b.Value, b.Scale))
		}
		combined := fmt.Sprintf("%.1f", sum/float64(len(selected)))
		return []string{combined}, fmt.Sprintf("Combined %s from %s", combined, strings.Join(parts, ", "))
	}
	scores := make([]string, 0, len(selected))
	for _, b := range selected {
		name := strings.ToUpper(b.Source)
		if cfg.RatingSources != nil {
			name = ratingMark(b)
		}
		label := fmt.Sprintf("%s %.1f", name, b.Value)
		if !cfg.HideDenominator {
			label += fmt.Sprintf("/%.0f", b.Scale)
		}
		scores = append(scores, label)
	}
	return scores, "Source-labelled catalogue or cached provider scores"
}

func formatStudioRatings(selected []ratings.Badge, cfg Settings) ([]string, string) {
	if cfg.RatingStyle == "combined" {
		if len(selected) == 0 {
			return nil, "Combined score from selected rating sources"
		}
		var sum float64
		parts := make([]string, 0, len(selected))
		for _, b := range selected {
			sum += (b.Value / b.Scale) * 10
			parts = append(parts, formatStudioRatingBadge(b, true))
		}
		combined := fmt.Sprintf("%.1f", sum/float64(len(selected)))
		if cfg.RatingLayout == RatingLayoutInfoStrip {
			combined = fmt.Sprintf("%.0f%%", 10*sum/float64(len(selected)))
		}
		return []string{combined}, fmt.Sprintf("Combined %s from %s", combined, strings.Join(parts, ", "))
	}
	scores := make([]string, 0, len(selected))
	for _, b := range selected {
		if cfg.RatingLayout == RatingLayoutInfoStrip && b.Scale > 0 {
			scores = append(scores, fmt.Sprintf("%s %.0f%%", ratingMark(b), b.Value/b.Scale*100))
			continue
		}
		scores = append(scores, formatStudioRatingBadge(b, cfg.HideDenominator))
	}
	return scores, "Source-labelled catalogue or cached provider scores"
}

// posterRatings honors the selected sources in slot order, rather than provider
// response order. None disables a slot; a missing selected source only falls
// back to the honestly labelled catalogue score when the owner permits it.
func (s *Service) posterRatings(ctx context.Context, t *core.Title, selected []string, sets []PluginBadgeSet, labels map[string][]string) []ratings.Badge {
	catalogue := ratingkit.CatalogueBadge(t)
	var cfg ratings.Settings
	var badges []ratings.Badge
	if s.o.Ratings != nil {
		ctx = s.o.Ratings.WithSettingsSnapshot(ctx)
		var err error
		cfg, err = s.o.Ratings.Settings(ctx)
		if err != nil {
			return nil
		}
		if cfg.Enabled {
			badges, err = s.o.Ratings.Cached(ctx, t)
			if err != nil {
				return nil
			}
		}
	}
	if selected != nil {
		badges = ratings.CanonicalBadges(badges)
		if catalogue != nil {
			badges = append([]ratings.Badge{*catalogue}, badges...)
		}
		return selectPosterRatings(selected, append(badges, pluginRatings(sets, labels)...))
	}
	if !cfg.Enabled {
		if catalogue != nil {
			return []ratings.Badge{*catalogue}
		}
		return nil
	}
	badges = ratings.CanonicalBadges(badges)
	var out []ratings.Badge
	for _, source := range []string{cfg.Critic, cfg.Audience} {
		badge, _ := ratingkit.ResolveSlot(source, cfg.Missing, badges, catalogue)
		if badge != nil && (len(out) == 0 || out[0].Source != badge.Source) {
			out = append(out, *badge)
		}
	}
	return out
}
