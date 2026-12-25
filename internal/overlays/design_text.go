package overlays

import (
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"math"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

var errLabelFont = errors.New("label font is not available")

// labelText lays out and draws one label font at one size. Labels step by
// whole-pixel advances, as hinted text does: each glyph's advance comes
// from the font's hinted advance table where it has one, or else its
// outline advance rounded. Label text is not kerned.
type labelText struct {
	face     font.Face
	font     *opentype.Font
	ppem     fixed.Int26_6
	ascent   int // pixels from the top of the line to the baseline
	advances map[rune]int8
	buf      sfnt.Buffer
}

func (s *Service) labelText(l *DesignLayers, size float64) (*labelText, error) {
	face, err := s.labelFace(l, size)
	if err != nil {
		return nil, err
	}
	pf, ok := face.(posterFace)
	if !ok {
		return nil, errLabelFont
	}
	t := &labelText{face: face, font: pf.source, ppem: fixed.Int26_6(math.Round(size * 64))}
	// The line's top sits a whole-pixel ascent above the baseline.
	t.ascent = int((pf.Metrics().Ascent + 63) / 64)
	if l != nil && size == math.Trunc(size) {
		t.advances = hintedAdvances(l.Font, int(size))
	}
	return t, nil
}

type advanceTable struct {
	min, max int
	chars    []rune
	deltas   []byte
}

var advanceTables sync.Map // font key -> *advanceTable (nil if unreadable)

// hintedAdvances returns the per-character advance corrections at ppem,
// read from the .adv file scripts/fonts/build_poster_label_fonts.py writes.
func hintedAdvances(key string, ppem int) map[rune]int8 {
	v, ok := advanceTables.Load(key)
	if !ok {
		v, _ = advanceTables.LoadOrStore(key, parseAdvanceTable(labelFontFile(key, ".adv")))
	}
	t := v.(*advanceTable)
	if t == nil || ppem < t.min || ppem > t.max {
		return nil
	}
	row := t.deltas[(ppem-t.min)*len(t.chars):]
	out := make(map[rune]int8, len(t.chars))
	for i, c := range t.chars {
		out[c] = int8(row[i])
	}
	return out
}

func parseAdvanceTable(b []byte) *advanceTable {
	if len(b) < 14 || string(b[:8]) != "ETHADV1\x00" {
		return nil
	}
	t := &advanceTable{min: int(binary.BigEndian.Uint16(b[8:])), max: int(binary.BigEndian.Uint16(b[10:]))}
	n := int(binary.BigEndian.Uint16(b[12:]))
	b = b[14:]
	if t.max < t.min || len(b) != n*4+n*(t.max-t.min+1) {
		return nil
	}
	for i := range n {
		t.chars = append(t.chars, rune(binary.BigEndian.Uint32(b[i*4:])))
	}
	t.deltas = b[n*4:]
	return t
}

// descent is the whole-pixel depth below the baseline.
func (t *labelText) descent() float64 {
	return float64((t.face.Metrics().Descent + 63) / 64)
}

// advance is r's pen step in whole pixels.
func (t *labelText) advance(r rune) int {
	g, err := t.font.GlyphIndex(&t.buf, r)
	if err != nil {
		return 0
	}
	adv, err := t.font.GlyphAdvance(&t.buf, g, fixed.Int26_6(t.font.UnitsPerEm()), font.HintingNone)
	if err != nil {
		return 0
	}
	// Outline advance at ppem, rounded half up, in whole pixels.
	upem := int64(t.font.UnitsPerEm())
	px := int((int64(adv)*int64(t.ppem)/64*2 + upem) / (2 * upem))
	if d, ok := t.advances[r]; ok {
		px += int(d)
	}
	return px
}

// width is the line's advance in pixels.
func (t *labelText) width(text string) float64 {
	w := 0
	for _, r := range text {
		w += t.advance(r)
	}
	return float64(w)
}

// draw paints text with its line top at top and its pen starting at x.
func (t *labelText) draw(dst *image.RGBA, x, top float64, text string, c color.NRGBA) {
	src := image.NewUniform(c)
	pen := fixed.Int26_6(math.Round(x * 64))
	base := fixed.Int26_6(math.Round(top*64)) + fixed.I(t.ascent)
	for _, r := range text {
		dr, mask, mp, _, ok := t.face.Glyph(fixed.Point26_6{X: pen, Y: base}, r)
		if ok || !dr.Empty() {
			draw.DrawMask(dst, dr, src, image.Point{}, mask, mp, draw.Over)
		}
		pen += fixed.I(t.advance(r))
	}
}

// inkSpan is the line's horizontal extent as a text box measures it: from
// the pen start (or further left, if the first glyph overhangs) to the
// advance end (or further right, if the last glyph overhangs).
func (t *labelText) inkSpan(text string) (float64, float64) {
	left, right := 0.0, t.width(text)
	pen := 0.0
	first := true
	for _, r := range text {
		g, err := t.font.GlyphIndex(&t.buf, r)
		if err == nil {
			if bounds, _, err := t.font.GlyphBounds(&t.buf, g, t.ppem, font.HintingNone); err == nil {
				if first {
					left = min(left, math.Floor(float64(bounds.Min.X)/64))
				}
				right = max(right, math.Ceil(pen+float64(bounds.Max.X)/64))
			}
		}
		first = false
		pen += float64(t.advance(r))
	}
	return left, right
}

// paintTurnedLabel draws text reading upward inside a side tab. x and
// baseline are the label's level position in the tab's own box.
func paintTurnedLabel(dst *image.RGBA, rect image.Rectangle, t *labelText, text string, x, baseline float64, ink color.NRGBA) {
	r := rect.Intersect(dst.Bounds())
	if r.Empty() {
		return
	}
	z := vector.NewRasterizer(r.Dx(), r.Dy())
	t.outline(z, text, x, baseline, func(u, v float64) (float32, float32) {
		return float32(float64(rect.Min.X-r.Min.X) + v), float32(float64(rect.Max.Y-r.Min.Y) - u)
	})
	z.Draw(dst, r, image.NewUniform(ink), image.Point{})
}
