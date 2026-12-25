package sessions

import (
	"context"
	"database/sql"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// fixedSlot is the ordinal of a configured slot whose number is worked out from
// its title, or zero.
func fixedSlot(ref VariantRef) int64 {
	if kind := ref.Key.Kind(); kind != core.KindMovie && kind != core.KindEpisode {
		return 0
	}
	return fixedSlotOrdinal(ref.ReleaseID)
}

func fixedSlotOrdinal(selector string) int64 {
	slot, ok := core.ParseVersionSlotSelector(selector)
	if !ok {
		return 0
	}
	n := int64(0)
	switch slot.Kind {
	case "alternative":
		if slot.Ordinal >= 0 && slot.Ordinal < 5 {
			n = 1 + int64(slot.Ordinal)
		}
	case "distinct":
		if slot.Ordinal >= 0 && slot.Ordinal < 3 {
			n = 6 + int64(slot.Ordinal)
		}
	case "language":
		n = languageSlotOrdinal(slot.Language)
	case "copy":
		n = 9
	case "stream":
		n = 10
	case "resolution":
		switch slot.Height {
		case 480, 720, 1080, 2160:
			n = 16 + int64(slices.Index([]int{480, 720, 1080, 2160}, slot.Height))
		}
	case "tier":
		height := tierHeightOrdinal(slot.Height)
		source := slices.Index([]string{"", "remux", "disc", "web"}, slot.Source)
		if height >= 0 && source >= 0 && slot.Ordinal >= 0 && slot.Ordinal <= 5 && (source == 0 || slot.Ordinal == 0) {
			choice := slot.Ordinal
			if source != 0 {
				choice = 5 + source
			}
			n = 128 + 9*height + int64(choice)
		}
	}
	if n == 0 || fixedSlotSelector(n) != selector {
		return 0
	}
	return n
}

func tierHeightOrdinal(height int) int64 {
	switch height {
	case 720:
		return 480
	case 1080:
		return 481
	case 2160:
		return 482
	default:
		if height >= 1 && height <= 480 {
			return int64(height - 1)
		}
		return -1
	}
}

func fixedSlotSelector(n int64) string {
	var v core.VersionSlotSelector
	switch {
	case n >= 1 && n <= 5:
		v.Kind, v.Ordinal = "alternative", int(n-1)
	case n >= 6 && n <= 8:
		v.Kind, v.Ordinal = "distinct", int(n-6)
	case n == 9:
		v.Kind = "copy"
	case n == 10:
		v.Kind = "stream"
	case n >= 16 && n <= 19:
		v.Kind, v.Height = "resolution", []int{480, 720, 1080, 2160}[n-16]
	case n >= 8192:
		v.Kind, v.Language = "language", languageForSlotOrdinal(n)
		if v.Language == "" {
			return ""
		}
	case n >= 128:
		height, choice := (n-128)/9, (n-128)%9
		v.Kind = "tier"
		switch height {
		case 480:
			v.Height = 720
		case 481:
			v.Height = 1080
		case 482:
			v.Height = 2160
		default:
			if height >= 480 {
				return ""
			}
			v.Height = int(height + 1)
		}
		if choice <= 5 {
			v.Ordinal = int(choice)
		} else {
			v.Source = []string{"remux", "disc", "web"}[choice-6]
		}
	default:
		return ""
	}
	return v.ID()
}

// Append new languages at the end. Issued Part IDs encode these ordinals.
var slotLanguageNames = []string{
	"afrikaans", "albanian", "arabic", "bengali", "bosnian", "bulgarian", "catalan",
	"chinese", "croatian", "czech", "danish", "dutch", "english", "estonian",
	"finnish", "french", "georgian", "german", "greek", "hebrew", "hindi",
	"hungarian", "icelandic", "indonesian", "irish", "italian", "japanese",
	"kannada", "korean", "latvian", "lithuanian", "macedonian", "malay",
	"malayalam", "marathi", "mongolian", "norwegian", "persian", "polish",
	"portuguese", "portuguese-brazil", "portuguese-portugal", "romanian",
	"romansh", "russian", "serbian", "slovak", "slovenian", "spanish",
	"spanish-latino", "spanish-spain", "swedish", "tagalog", "tamil", "telugu",
	"thai", "turkish", "ukrainian", "urdu", "vietnamese",
	"french-france", "french-canada",
}

func languageSlotOrdinal(lang string) int64 {
	if i := slices.Index(slotLanguageNames, lang); i >= 0 {
		return 8192 + int64(i)
	}
	// Canonical languages outside the release parser's name vocabulary
	// may still use their ISO primary code.
	if len(lang) != 2 && len(lang) != 3 {
		return 0
	}
	var n int64
	for i := range len(lang) {
		if lang[i] < 'a' || lang[i] > 'z' {
			return 0
		}
		n = n*26 + int64(lang[i]-'a')
	}
	if len(lang) == 3 {
		n += 26 * 26
	}
	return 9216 + n
}

func languageForSlotOrdinal(n int64) string {
	if i := n - 8192; i >= 0 && i < int64(len(slotLanguageNames)) {
		return slotLanguageNames[i]
	}
	n -= 9216
	width := 2
	if n >= 26*26 {
		n -= 26 * 26
		width = 3
	}
	if n < 0 || n >= 26*26*26 {
		return ""
	}
	var code [3]byte
	for i := width - 1; i >= 0; i-- {
		code[i] = 'a' + byte(n%26)
		n /= 26
	}
	return string(code[:width])
}

func configuredPartRef(db *sql.DB, id int64) (VariantRef, bool) {
	selector := fixedSlotSelector(id % core.ConfiguredVersionPartStride)
	if db == nil || !core.IsConfiguredVersionPartID(id) || selector == "" {
		return VariantRef{}, false
	}
	var key core.RatingKey
	ctx, cancel := context.WithTimeout(context.Background(), variantWriteTimeout)
	defer cancel()
	err := db.QueryRowContext(ctx, `SELECT rating_key FROM catalog_plex_part_anchors WHERE id=?`, id/core.ConfiguredVersionPartStride).Scan(&key)
	return VariantRef{Key: key, ReleaseID: selector}, err == nil
}
