package quality

import (
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func versionReady(v core.ReleaseVariant) bool {
	return v.Availability == core.VersionInstant || v.Availability == core.VersionCached
}

func versionPlaceholder(v core.ReleaseVariant) bool {
	return v.Release.ID == "" || strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix)
}

func normalizeResolutionBucket(tier int) int {
	if tier > 0 && tier < 720 {
		return 480
	}
	return tier
}

func versionMenuHeight(v core.ReleaseVariant) int {
	if !v.Info.Estimated {
		if video := v.Info.Video(); video != nil && (video.Width > 0 || video.Height > 0) {
			return core.ResolutionTier(video.Width, video.Height)
		}
	}
	info := v.Release.Info
	if !versionPlaceholder(v) && info.Height == 0 && v.Release.Name != "" {
		info = releaseparse.Parse(v.Release.Name)
	}
	if tier := info.ResolutionTier(); tier > 0 {
		return tier
	}
	if video := v.Info.Video(); video != nil && (video.Width > 0 || video.Height > 0) {
		return core.ResolutionTier(video.Width, video.Height)
	}
	return 0
}

func versionOrderHeight(v core.ReleaseVariant) int {
	return normalizeResolutionBucket(versionMenuHeight(v))
}

// SameReleaseCopy reports whether two release descriptors refer to the same
// playable file copy (exact ID or corroborated same-size, same-cut repost).
func SameReleaseCopy(a, b core.Release) bool {
	if a.SelectedFileScope() != b.SelectedFileScope() {
		return false
	}
	if a.ID != "" && a.ID == b.ID {
		return true
	}
	if a.Size <= 0 || a.Size != b.Size {
		return false
	}
	infoA := a.Info
	if infoA.Height == 0 && infoA.Source == core.SourceUnknown && a.Name != "" {
		infoA = releaseparse.Parse(a.Name)
	}
	infoB := b.Info
	if infoB.Height == 0 && infoB.Source == core.SourceUnknown && b.Name != "" {
		infoB = releaseparse.Parse(b.Name)
	}
	if !core.SameReleaseCut(infoA, infoB) ||
		normalizeResolutionBucket(infoA.ResolutionTier()) != normalizeResolutionBucket(infoB.ResolutionTier()) ||
		core.SourceLabel(infoA.Source) != core.SourceLabel(infoB.Source) {
		return false
	}
	name := strings.TrimSpace(a.Name)
	return name != "" && strings.EqualFold(name, strings.TrimSpace(b.Name))
}

// StandardEdition is the cut MenuEdition names for a release that names
// none; menus list it before the other cuts.
const StandardEdition = releaseparse.DefaultVersionEdition

// MenuEdition is the cut a menu shows for a release: its edition, or the
// standard cut when the release names none.
func MenuEdition(rel core.Release) string {
	if rel.Info.Edition == "" {
		return StandardEdition
	}
	return releaseparse.VersionEditionLabel(rel.Info.Edition)
}

// AutoVersionLabel names the automatic choice before the file is known.
func AutoVersionLabel(language string) string {
	source := extend.T("Auto").Source
	return (&rowtext.Message{Source: source}).Render(rowtext.Locale(language), source)
}

// ReadyVersionLabel renders the localized "Ready" status word for a locale.
func ReadyVersionLabel(language string) string {
	locale := rowtext.Locale(language)
	source := extend.T("Ready").Source
	return (&rowtext.Message{Source: source}).Render(locale, source)
}

// TypicalVersionBitrateKbps returns a representative positive bitrate (kbps)
// for a version row whose exact file bitrate is not yet known, avoiding a 0
// attribute on native/TV pickers that parse omitted bitrates as "0 Kps".
func TypicalVersionBitrateKbps(v core.ReleaseVariant, resolution string) int {
	placeholder := versionPlaceholder(v)
	info := enrichedMenuReleaseInfo(v, placeholder)
	_, slotSource := core.VersionSlotPickerFacts(v.ID)
	source := core.SourceLabel(info.Source)
	if placeholder {
		switch slotSource {
		case "remux":
			source = "Remux"
		case "disc":
			source = "Blu-ray"
		case "web":
			source = "WEB-DL"
		}
	}
	switch strings.ToLower(strings.TrimSpace(resolution)) {
	case "4k", "2160", "2160p":
		switch source {
		case "Remux":
			return 60000
		case "Blu-ray":
			return 35000
		default:
			return 20000
		}
	case "2.7k", "2k", "1440":
		return 12000
	case "1080", "1080p":
		switch source {
		case "Remux":
			return 28000
		case "Blu-ray":
			return 12000
		default:
			return 8000
		}
	case "720", "720p":
		if source == "Blu-ray" || source == "Remux" {
			return 6000
		}
		return 4000
	case "576", "480", "sd":
		return 1500
	default:
		return 4000
	}
}

func enrichedMenuReleaseInfo(v core.ReleaseVariant, placeholder bool) core.ReleaseInfo {
	info := v.Release.Info
	if !placeholder && v.Release.Name != "" && (info.Height == 0 || (info.Source == core.SourceUnknown && info.AudioCodec == "")) {
		parsed := releaseparse.Parse(v.Release.Name)
		if info.Height == 0 {
			info.Height = parsed.Height
		}
		if info.Source == core.SourceUnknown {
			info.Source = parsed.Source
		}
		if info.AudioCodec == "" {
			info.AudioCodec = parsed.AudioCodec
			info.Atmos = info.Atmos || parsed.Atmos
			if info.Channels == "" {
				info.Channels = parsed.Channels
			}
		}
		if !info.DolbyVision && !info.HDR10 {
			info.DolbyVision = parsed.DolbyVision
			info.HDR10 = parsed.HDR10
		}
	}
	if !placeholder && info.AudioCodec == "" && !v.Info.Estimated {
		for _, st := range v.Info.Streams {
			if st.Type != "audio" || st.Codec == "" {
				continue
			}
			info.AudioCodec = strings.ToLower(strings.TrimSpace(st.Codec))
			if info.Channels == "" {
				switch st.Channels {
				case 8:
					info.Channels = "7.1"
				case 7:
					info.Channels = "6.1"
				case 6:
					info.Channels = "5.1"
				case 2:
					info.Channels = "2.0"
				case 1:
					info.Channels = "1.0"
				}
			}
			if st.Default {
				break
			}
		}
	}
	return info
}

func compactMenuSource(v core.ReleaseVariant, info core.ReleaseInfo, placeholder, upperRemux bool, word func(string) string) string {
	_, slotSource := core.VersionSlotPickerFacts(v.ID)
	source := core.SourceLabel(info.Source)
	if placeholder {
		switch slotSource {
		case "remux":
			source = "Remux"
		case "disc":
			source = "Blu-ray"
		case "web":
			source = "WEB-DL"
		default:
			source = ""
		}
	}
	switch source {
	case "Remux":
		if upperRemux {
			return "REMUX"
		}
		return "Remux"
	case "Blu-ray":
		return word(extend.T("BluRay").Source)
	case "WEB-DL", "WEBRip":
		return word(extend.T("WEB").Source)
	default:
		return source
	}
}

func compactMenuSize(v core.ReleaseVariant, locale string) string {
	size := VersionPayloadSize(v.Release.Size, v.Info)
	if size <= 0 {
		return ""
	}
	gb := strconv.FormatFloat(float64(size)/(1<<30), 'f', 1, 64)
	if gb == "0.0" {
		return VersionSizeLabel(size)
	}
	format := extend.T("{size} GB").Source
	return rowtext.Template(format, "size", gb).Render(locale, strings.ReplaceAll(format, "{size}", gb))
}

func compactMenuHDR(info core.ReleaseInfo) string {
	switch {
	case info.DolbyVision:
		return "DV"
	case info.HDR10:
		return "HDR"
	default:
		return ""
	}
}

func compactResolutionToken(height int, use2160p bool) string {
	if height <= 0 {
		return ""
	}
	if height >= 2160 && use2160p {
		return "2160p"
	}
	if height > 0 && height < 720 {
		return "SD"
	}
	return core.ResolutionLabel(0, height)
}

// VersionMenuRow pairs a variant with the resolution suffix the client's own
// version picker appends (or "" when the client does not append one).
type VersionMenuRow struct {
	Variant          core.ReleaseVariant
	ResolutionSuffix string
}

// CompactVersionMenuLabels builds a menu of compact version labels (~28 runes
// max before the client's suffix), emitting resolution only when the client
// does not append it, showing "Ready" / "Unavailable" (never "Needs download"
// or "Alt"), and showing source/audio/size facts only when they distinguish
// same-resolution rows.
func CompactVersionMenuLabels(rows []VersionMenuRow, language string) []string {
	if len(rows) == 0 {
		return nil
	}
	locale := rowtext.Locale(language)
	word := func(source string) string {
		return (&rowtext.Message{Source: source}).Render(locale, source)
	}
	readyWord := word(extend.T("Ready").Source)
	unavailableWord := word(extend.T("Unavailable").Source)
	autoWord := word(extend.T("Auto").Source)
	versionWord := word(extend.T("Version").Source)

	type rowFacts struct {
		special     bool
		placeholder bool
		height      int
		readiness   string
		source      string
		audio       string
		size        string
		hdr         string
	}
	facts := make([]rowFacts, len(rows))
	for i, row := range rows {
		v := row.Variant
		var readiness string
		switch {
		case versionReady(v):
			readiness = readyWord
		case v.Availability == core.VersionUnavailable:
			readiness = unavailableWord
		}
		if v.ID == core.MoreVersionsSelector || v.ID == core.VersionCopySelector {
			facts[i] = rowFacts{special: true, readiness: readiness}
			continue
		}
		placeholder := versionPlaceholder(v)
		info := enrichedMenuReleaseInfo(v, placeholder)
		f := rowFacts{
			placeholder: placeholder,
			height:      versionOrderHeight(v),
			readiness:   readiness,
			source:      compactMenuSource(v, info, placeholder, true, word),
			hdr:         compactMenuHDR(info),
		}
		if !placeholder {
			f.audio = VersionAudioLabel(info)
			f.size = compactMenuSize(v, locale)
		}
		facts[i] = f
	}

	hasDistinct := func(indices []int, val func(int) string) bool {
		if len(indices) < 2 {
			return false
		}
		first := val(indices[0])
		for _, idx := range indices[1:] {
			if val(idx) != first {
				return true
			}
		}
		return false
	}

	byHeightSourceEligible := map[int][]int{}
	byHeightFilled := map[int][]int{}
	for i, f := range facts {
		if f.special {
			continue
		}
		if !f.placeholder || f.source != "" {
			byHeightSourceEligible[f.height] = append(byHeightSourceEligible[f.height], i)
		}
		if !f.placeholder {
			byHeightFilled[f.height] = append(byHeightFilled[f.height], i)
		}
	}

	showSource := make([]bool, len(rows))
	for _, idxs := range byHeightSourceEligible {
		if hasDistinct(idxs, func(i int) string { return facts[i].source }) {
			for _, i := range idxs {
				if facts[i].source != "" {
					showSource[i] = true
				}
			}
		}
	}

	type audioGroupKey struct {
		height int
		source string
	}
	byAudioGroup := map[audioGroupKey][]int{}
	for _, idxs := range byHeightFilled {
		for _, i := range idxs {
			src := ""
			if showSource[i] {
				src = facts[i].source
			}
			k := audioGroupKey{height: facts[i].height, source: src}
			byAudioGroup[k] = append(byAudioGroup[k], i)
		}
	}
	showAudio := make([]bool, len(rows))
	for _, idxs := range byAudioGroup {
		if hasDistinct(idxs, func(i int) string { return facts[i].audio }) {
			for _, i := range idxs {
				if facts[i].audio != "" {
					showAudio[i] = true
				}
			}
		}
	}

	type sizeGroupKey struct {
		height int
		source string
		audio  string
	}
	bySizeGroup := map[sizeGroupKey][]int{}
	for _, idxs := range byHeightFilled {
		for _, i := range idxs {
			src := ""
			if showSource[i] {
				src = facts[i].source
			}
			aud := ""
			if showAudio[i] {
				aud = facts[i].audio
			}
			k := sizeGroupKey{height: facts[i].height, source: src, audio: aud}
			bySizeGroup[k] = append(bySizeGroup[k], i)
		}
	}
	showSize := make([]bool, len(rows))
	for _, idxs := range bySizeGroup {
		if hasDistinct(idxs, func(i int) string { return facts[i].size }) {
			for _, i := range idxs {
				if facts[i].size != "" {
					showSize[i] = true
				}
			}
		}
	}

	type hdrGroupKey struct {
		height int
		source string
		audio  string
		size   string
	}
	byHDRGroup := map[hdrGroupKey][]int{}
	for _, idxs := range byHeightFilled {
		for _, i := range idxs {
			src, aud, sz := "", "", ""
			if showSource[i] {
				src = facts[i].source
			}
			if showAudio[i] {
				aud = facts[i].audio
			}
			if showSize[i] {
				sz = facts[i].size
			}
			k := hdrGroupKey{height: facts[i].height, source: src, audio: aud, size: sz}
			byHDRGroup[k] = append(byHDRGroup[k], i)
		}
	}
	showHDR := make([]bool, len(rows))
	for _, idxs := range byHDRGroup {
		if hasDistinct(idxs, func(i int) string { return facts[i].hdr }) {
			for _, i := range idxs {
				if facts[i].hdr != "" {
					showHDR[i] = true
				}
			}
		}
	}

	const budget = 28
	used := make(map[string]bool, len(rows))
	out := make([]string, len(rows))

	for i, row := range rows {
		v := row.Variant
		f := facts[i]
		if f.special {
			label := VariantLabel(v)
			if v.ID == core.MoreVersionsSelector {
				label = MoreVersionsLabel(locale)
			}
			if f.readiness != "" {
				label += " · " + f.readiness
			}
			out[i] = label
			continue
		}

		var parts []string
		if v.Auto {
			parts = append(parts, autoWord)
		}
		if row.ResolutionSuffix == "" {
			if res := compactResolutionToken(f.height, true); res != "" {
				parts = append(parts, res)
			}
		}
		if v.MenuEdition != "" {
			parts = append(parts, v.MenuEdition)
		}
		if lang := core.VersionSlotLanguage(v.ID); lang != "" {
			if name := releaseparse.LanguageDisplayName(lang); name != "" {
				parts = append(parts, name)
			}
		}
		if layout := StereoLayout(v.Release, v.Info); layout != "" {
			parts = append(parts, layout)
		}

		required := len(parts)
		join := func(p []string, sep string) string {
			label := strings.Join(p, sep)
			if f.readiness == "" {
				return label
			}
			if label == "" {
				return f.readiness
			}
			return label + sep + f.readiness
		}
		separator := " · "
		add := func(part string) {
			if part == "" {
				return
			}
			candidate := append(slices.Clone(parts), part)
			if utf8.RuneCountInString(join(candidate, separator)) <= budget || (len(parts) == 0 && f.readiness == "") {
				parts = candidate
			} else if utf8.RuneCountInString(join(candidate, "·")) <= budget {
				separator, parts = "·", candidate
			}
		}

		if showSource[i] {
			add(f.source)
		} else if f.placeholder && f.source != "" {
			add(f.source)
		}
		if showHDR[i] {
			add(f.hdr)
		}
		if showAudio[i] {
			add(f.audio)
		}
		if showSize[i] {
			add(f.size)
		}

		if row.ResolutionSuffix == "" && len(parts) == 0 && f.readiness == "" {
			switch {
			case f.source != "":
				add(f.source)
			case f.audio != "":
				add(f.audio)
			case f.size != "":
				add(f.size)
			case f.hdr != "":
				add(f.hdr)
			default:
				parts = append(parts, versionWord)
			}
		}

		label := join(parts, separator)
		key := func(l string) string { return row.ResolutionSuffix + "\x00" + l }
		for n := 2; used[key(label)]; n++ {
			if join(parts, separator) == "" {
				label = versionWord + " " + strconv.Itoa(n)
				continue
			}
			suffix := " · " + strconv.Itoa(n)
			for len(parts) > max(1, required) && utf8.RuneCountInString(join(parts, separator)+suffix) > budget {
				parts = parts[:len(parts)-1]
			}
			if utf8.RuneCountInString(join(parts, separator)+suffix) > budget && utf8.RuneCountInString(join(parts, "·")+suffix) <= budget {
				separator = "·"
			}
			label = join(parts, separator) + suffix
		}
		used[key(label)] = true
		out[i] = label
	}
	return out
}

// CompactVersionMenuLabel formats a single compact version label when the full
// menu is not projected together (e.g. MediaBrowser version handles).
func CompactVersionMenuLabel(v core.ReleaseVariant, language, resolutionSuffix string, showReadiness bool, used map[string]bool) string {
	locale := rowtext.Locale(language)
	word := func(source string) string {
		return (&rowtext.Message{Source: source}).Render(locale, source)
	}
	var readiness string
	if showReadiness {
		switch {
		case versionReady(v):
			readiness = word(extend.T("Ready").Source)
		case v.Availability == core.VersionUnavailable:
			readiness = word(extend.T("Unavailable").Source)
		}
	}
	if v.ID == core.MoreVersionsSelector || v.ID == core.VersionCopySelector {
		label := VariantLabel(v)
		if v.ID == core.MoreVersionsSelector {
			label = MoreVersionsLabel(locale)
		}
		if readiness != "" {
			label += " · " + readiness
		}
		return label
	}
	placeholder := versionPlaceholder(v)
	info := enrichedMenuReleaseInfo(v, placeholder)
	var parts []string
	if v.Auto {
		parts = append(parts, word(extend.T("Auto").Source))
	}
	if resolutionSuffix == "" {
		height := versionOrderHeight(v)
		if res := compactResolutionToken(height, showReadiness); res != "" {
			parts = append(parts, res)
		}
	}
	if v.MenuEdition != "" {
		parts = append(parts, v.MenuEdition)
	}
	if lang := core.VersionSlotLanguage(v.ID); lang != "" {
		if name := releaseparse.LanguageDisplayName(lang); name != "" {
			parts = append(parts, name)
		}
	}
	if layout := StereoLayout(v.Release, v.Info); layout != "" {
		parts = append(parts, layout)
	}

	required := len(parts)
	const budget = 28
	join := func(p []string, sep string) string {
		label := strings.Join(p, sep)
		if readiness == "" {
			return label
		}
		if label == "" {
			return readiness
		}
		return label + sep + readiness
	}
	separator := " · "
	add := func(part string) {
		if part == "" {
			return
		}
		candidate := append(slices.Clone(parts), part)
		if utf8.RuneCountInString(join(candidate, separator)) <= budget || (len(parts) == 0 && readiness == "") {
			parts = candidate
		} else if utf8.RuneCountInString(join(candidate, "·")) <= budget {
			separator, parts = "·", candidate
		}
	}
	add(compactMenuSource(v, info, placeholder, showReadiness, word))
	if !placeholder {
		add(VersionAudioLabel(info))
		if showReadiness || !v.Auto {
			add(compactMenuSize(v, locale))
		}
	}
	if !showReadiness && versionReady(v) && !v.Auto {
		add(word(extend.T("Ready").Source))
	}
	if len(parts) == 0 && readiness == "" {
		parts = append(parts, word(extend.T("Version").Source))
	}

	label := join(parts, separator)
	key := func(l string) string { return resolutionSuffix + "\x00" + l }
	for n := 2; used[key(label)]; n++ {
		suffix := " · " + strconv.Itoa(n)
		for len(parts) > max(1, required) && utf8.RuneCountInString(join(parts, separator)+suffix) > budget {
			parts = parts[:len(parts)-1]
		}
		label = join(parts, separator) + suffix
	}
	used[key(label)] = true
	return label
}
