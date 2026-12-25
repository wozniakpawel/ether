package overlays

import (
	"errors"
	"image"
	"image/color"
	"math"
	"strings"

	"github.com/braedonsaunders/ether/internal/overlays/posterink"

	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

// SashLayer draws the ribbon as a diagonal band across a top corner: a
// border, a gradient lip and a dark centre carrying the label.
type SashLayer struct {
	Side string `json:"side"` // "right" or "left"
	// Length and Thickness are fractions of the poster width.
	Length    float64 `json:"length"`
	Thickness float64 `json:"thickness"`
	// Fill "tone" colours the band by what the ribbon says, "poster" from
	// the art; "custom" uses Colors.
	Fill string `json:"fill"`
	// Vivid takes the poster colour at full strength in place of a pale cast.
	Vivid     bool        `json:"vivid,omitempty"`
	Colors    *SashColors `json:"colors,omitempty"`
	TextColor string      `json:"textColor,omitempty"`
	// Muted draws the band at 80% opacity on a blue-black centre.
	Muted bool `json:"muted,omitempty"`
}

// SashColors are the band's lip (bright middle, darker edges) and border.
type SashColors struct {
	Hi     string `json:"hi"`
	Lo     string `json:"lo"`
	Border string `json:"border"`
}

const sashDefaultText = "#e1e1e1"

// Sash tones: "alert" for timely lifecycle news, "prestige" for acclaim,
// "info" for everything else.
var sashTones = map[string]SashColors{
	"alert":    {Hi: "#c83737", Lo: "#911919", Border: "#f06464"},
	"info":     {Hi: "#3cbeb4", Lo: "#1e8278", Border: "#64dcd2"},
	"prestige": {Hi: "#a064e6", Lo: "#6437a0", Border: "#be8cff"},
}

func sashTone(label string) string {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "new season", "new episode", "returning", "ended", "canceled", "cancelled", "in production", "leaving", "last chance":
		return "alert"
	case "top rated":
		return "prestige"
	}
	return "info"
}

func normalizeSashLayer(v *SashLayer) {
	v.Side = strings.ToLower(strings.TrimSpace(v.Side))
	if v.Side == "" {
		v.Side = "right"
	}
	if v.Fill == "" {
		v.Fill = "tone"
	}
	if v.TextColor == "" {
		v.TextColor = sashDefaultText
	}
	v.TextColor = strings.ToLower(v.TextColor)
}

func validateSashLayer(v *SashLayer) error {
	if (v.Side != "right" && v.Side != "left") || !inRange(v.Length, .8, 1.5) || !inRange(v.Thickness, .06, .2) ||
		!validHex(v.TextColor) {
		return errors.New("sash is out of range")
	}
	switch v.Fill {
	case "tone", "poster":
	case "custom":
		if v.Colors == nil || !validHex(v.Colors.Hi) || !validHex(v.Colors.Lo) || !validHex(v.Colors.Border) {
			return errors.New("sash colours are not valid")
		}
	default:
		return errors.New("sash fill is not valid")
	}
	return nil
}

// sashGeometry is the band laid out on the poster: strip coordinates (u
// along, v across, in pixels) turn 45 degrees about centre.
type sashGeometry struct {
	length, thick float64
	centre        [2]float64
	cos, sin      float64
	canvas        image.Rectangle // the drawn region, poster coordinates
}

func (g sashGeometry) toPoster(u, v float64) (float64, float64) {
	du, dv := u-g.length/2, v-g.thick/2
	return g.centre[0] + du*g.cos - dv*g.sin, g.centre[1] + du*g.sin + dv*g.cos
}

func layoutSash(w, h int, v *SashLayer) sashGeometry {
	W := float64(w)
	k := W / 500
	length := math.Floor(W * v.Length)
	thick := math.Floor(W * v.Thickness)
	left := v.Side == "left"
	x, y := posterink.CornerBandAnchor(W, length, thick, 3, .68, .32, !left)
	g := sashGeometry{length: length, thick: thick, cos: math.Cos(math.Pi / 4), sin: math.Sin(math.Pi / 4)}
	if left {
		g.sin = -g.sin
	}
	g.centre = [2]float64{x, y}
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, c := range [][2]float64{{0, 0}, {length, 0}, {length, thick}, {0, thick}} {
		x, y := g.toPoster(c[0], c[1])
		minX, minY, maxX, maxY = min(minX, x), min(minY, y), max(maxX, x), max(maxY, y)
	}
	pad := math.Round(32 * k)
	g.canvas = image.Rect(
		int(max(math.Floor(minX), -pad)), int(max(math.Floor(minY), -pad)),
		int(min(math.Ceil(maxX), W+pad)), int(min(math.Ceil(maxY), float64(h)+pad)))
	return g
}

// premulCanvas is an RGBA float canvas with premultiplied colour.
type premulCanvas struct {
	r image.Rectangle
	c [][4]float64
}

func newPremulCanvas(r image.Rectangle) *premulCanvas {
	return &premulCanvas{r: r, c: make([][4]float64, r.Dx()*r.Dy())}
}

// coverage rasterises a closed polygon given in canvas coordinates.
func (p *premulCanvas) coverage(path func(z *vector.Rasterizer)) *image.Alpha {
	z := vector.NewRasterizer(p.r.Dx(), p.r.Dy())
	path(z)
	mask := image.NewAlpha(image.Rect(0, 0, p.r.Dx(), p.r.Dy()))
	z.Draw(mask, mask.Bounds(), image.Opaque, image.Point{})
	return mask
}

func (p *premulCanvas) quad(pts [4][2]float64) *image.Alpha {
	ox, oy := float64(p.r.Min.X), float64(p.r.Min.Y)
	return p.coverage(func(z *vector.Rasterizer) {
		z.MoveTo(float32(pts[0][0]-ox), float32(pts[0][1]-oy))
		for _, q := range pts[1:] {
			z.LineTo(float32(q[0]-ox), float32(q[1]-oy))
		}
		z.ClosePath()
	})
}

// replace puts src over the canvas as a replacing fill: where the shape
// covers c of a pixel, the pixel becomes src*c + old*(1-c).
func (p *premulCanvas) replace(mask *image.Alpha, src func(x, y int) [4]float64) {
	for y := range p.r.Dy() {
		for x := range p.r.Dx() {
			c := float64(mask.Pix[y*mask.Stride+x]) / 255
			if c == 0 {
				continue
			}
			s := src(x, y)
			d := &p.c[y*p.r.Dx()+x]
			for i := range 4 {
				d[i] = s[i]*c + d[i]*(1-c)
			}
		}
	}
}

// over composites src over the canvas through mask.
func (p *premulCanvas) over(mask *image.Alpha, s [4]float64) {
	for y := range p.r.Dy() {
		for x := range p.r.Dx() {
			c := float64(mask.Pix[y*mask.Stride+x]) / 255
			if c == 0 {
				continue
			}
			d := &p.c[y*p.r.Dx()+x]
			a := s[3] * c
			for i := range 4 {
				d[i] = s[i]*c + d[i]*(1-a)
			}
		}
	}
}

func premul(c color.NRGBA, alpha float64) [4]float64 {
	a := float64(c.A) / 255 * alpha
	return [4]float64{float64(c.R) / 255 * a, float64(c.G) / 255 * a, float64(c.B) / 255 * a, a}
}

// paintSash draws the exact sash with label at the poster's top corner.
func (s *Service) paintSash(dst *image.RGBA, l *DesignLayers, art *artColors, label string) error {
	v := l.Sash
	b := dst.Bounds()
	w, h := b.Dx(), b.Dy()
	k := float64(w) / 500
	g := layoutSash(w, h, v)
	cv := newPremulCanvas(g.canvas)

	colors := sashTones[sashTone(label)]
	if v.Fill == "custom" && v.Colors != nil {
		colors = *v.Colors
	}
	hi, lo, border := parseHexAccent(colors.Hi), parseHexAccent(colors.Lo), parseHexAccent(colors.Border)
	if v.Fill == "poster" {
		tone := "soft"
		if v.Vivid {
			tone = "vivid"
		}
		c := art.glassColor(tone, 1)
		border, hi, lo = c.nrgba(), c.mix(rgbf{}, .16).nrgba(), c.mix(rgbf{}, .37).nrgba()
	}
	const ss = 3.0
	sh := g.thick * ss
	margin := math.Floor(sh*.12) / ss
	edge := max(2*ss, math.Floor(sh/18)) / ss
	dark := color.NRGBA{8, 8, 8, 245}
	if v.Muted {
		dark = color.NRGBA{8, 8, 14, 245}
	}
	band := func(v0, v1 float64) [4][2]float64 {
		var out [4][2]float64
		for i, c := range [][2]float64{{0, v0}, {g.length, v0}, {g.length, v1}, {0, v1}} {
			out[i][0], out[i][1] = g.toPoster(c[0], c[1])
		}
		return out
	}
	cv.replace(cv.quad(band(0, g.thick)), func(int, int) [4]float64 { return premul(border, 1) })
	// The lip: lo at the band's edges rising to hi in its middle.
	inv := func(x, y int) float64 {
		px, py := float64(x+g.canvas.Min.X)+.5-g.centre[0], float64(y+g.canvas.Min.Y)+.5-g.centre[1]
		return -px*g.sin + py*g.cos + g.thick/2
	}
	cv.replace(cv.quad(band(edge, g.thick-edge)), func(x, y int) [4]float64 {
		t := math.Abs(inv(x, y)/g.thick*2 - 1)
		t = min(1, max(0, t))
		mix := func(a, b uint8) float64 { return (float64(b) + (float64(a)-float64(b))*t) / 255 }
		return [4]float64{mix(lo.R, hi.R), mix(lo.G, hi.G), mix(lo.B, hi.B), 1}
	})
	cv.replace(cv.quad(band(margin, g.thick-margin)), func(int, int) [4]float64 { return premul(dark, 1) })

	if err := s.paintSashLabel(cv, g, l, label, k, parseHexAccent(v.TextColor)); err != nil {
		return err
	}

	sashAlpha := 1.0
	if v.Muted {
		sashAlpha = .8
	}
	// The drop shadow: the band's silhouette at 110/255, blurred, falling
	// down and away from the corner.
	shadowAlpha := math.Round(110*sashAlpha) / 255
	sil := cv.quad(band(0, g.thick))
	sw, shh := g.canvas.Dx(), g.canvas.Dy()
	shadow := make([]float64, sw*shh)
	for i := range shadow {
		shadow[i] = math.Round(float64(sil.Pix[i]) * shadowAlpha)
	}
	shadow = gaussianBlurReplicate(shadow, sw, shh, 10*k)
	d := math.Round(6 * k)
	dx := d
	if v.Side == "left" {
		dx = -d
	}
	off := image.Pt(int(dx), int(d))
	for y := range shh {
		for x := range sw {
			a := math.Round(shadow[y*sw+x]) / 255
			px, py := x+g.canvas.Min.X+off.X+b.Min.X, y+g.canvas.Min.Y+off.Y+b.Min.Y
			if a == 0 || !image.Pt(px, py).In(b) {
				continue
			}
			i := dst.PixOffset(px, py)
			for c := range 3 {
				dst.Pix[i+c] = uint8(math.Round(float64(dst.Pix[i+c]) * (1 - a)))
			}
			dst.Pix[i+3] = uint8(math.Round(255*a + float64(dst.Pix[i+3])*(1-a)))
		}
	}
	for y := range shh {
		for x := range sw {
			p := cv.c[y*sw+x]
			a := p[3] * sashAlpha
			px, py := x+g.canvas.Min.X+b.Min.X, y+g.canvas.Min.Y+b.Min.Y
			if p[3] <= 0 || !image.Pt(px, py).In(b) {
				continue
			}
			// The layer is stored straight (unpremultiplied) at 8 bits.
			a8 := math.Round(a * 255)
			i := dst.PixOffset(px, py)
			for c := range 3 {
				straight := math.Round(min(255, p[c]/p[3]*255))
				dst.Pix[i+c] = uint8(math.Round((straight*a8 + float64(dst.Pix[i+c])*(255-a8)) / 255))
			}
			dst.Pix[i+3] = uint8(math.Round(a8 + float64(dst.Pix[i+3])*(255-a8)/255))
		}
	}
	return nil
}

// paintSashLabel draws the label turned with the band, centred as level
// text three times the size would be, with a soft offset shadow.
func (s *Service) paintSashLabel(cv *premulCanvas, g sashGeometry, l *DesignLayers, label string, k float64, ink color.NRGBA) error {
	if label == "" {
		return nil
	}
	const ss = 3.0
	n := math.Pow(float64(len([]rune(label))), .35)
	size := math.Floor(min(g.thick*.4, g.thick*.85/n)) * ss
	big, err := s.labelText(l, size)
	if err != nil {
		return err
	}
	asc, desc := float64(big.ascent), big.descent()
	cx, cy := g.length*ss/2, g.thick*ss/2
	tx := cx - big.width(label)/2
	ty := cy - (asc+desc)/2 - desc + math.Floor(asc*.22)
	x, baseline := tx/ss, (ty+asc)/ss
	small, err := s.labelText(l, size/ss)
	if err != nil {
		return err
	}
	for _, pass := range []struct {
		dx    float64
		color [4]float64
	}{
		{2 * k, premul(color.NRGBA{A: 180}, 1)},
		{0, premul(color.NRGBA{ink.R, ink.G, ink.B, 225}, 1)},
	} {
		mask := cv.coverage(func(z *vector.Rasterizer) {
			small.outline(z, label, x+pass.dx, baseline+pass.dx, func(u, v float64) (float32, float32) {
				px, py := g.toPoster(u, v)
				return float32(px - float64(cv.r.Min.X)), float32(py - float64(cv.r.Min.Y))
			})
		})
		cv.over(mask, pass.color)
	}
	return nil
}

// outline adds text's glyph outlines to z, pen starting at (x, baseline)
// and stepping by outline advances (no hinting), each point mapped by to.
func (t *labelText) outline(z *vector.Rasterizer, text string, x, baseline float64, to func(u, v float64) (float32, float32)) {
	pen := x
	for _, r := range text {
		g, err := t.font.GlyphIndex(&t.buf, r)
		if err != nil {
			continue
		}
		segs, err := t.font.LoadGlyph(&t.buf, g, t.ppem, nil)
		if err == nil {
			pt := func(p fixed.Point26_6) (float32, float32) {
				return to(pen+float64(p.X)/64, baseline+float64(p.Y)/64)
			}
			for _, seg := range segs {
				switch seg.Op {
				case sfnt.SegmentOpMoveTo:
					z.MoveTo(pt(seg.Args[0]))
				case sfnt.SegmentOpLineTo:
					z.LineTo(pt(seg.Args[0]))
				case sfnt.SegmentOpQuadTo:
					ax, ay := pt(seg.Args[0])
					bx, by := pt(seg.Args[1])
					z.QuadTo(ax, ay, bx, by)
				case sfnt.SegmentOpCubeTo:
					ax, ay := pt(seg.Args[0])
					bx, by := pt(seg.Args[1])
					cx, cy := pt(seg.Args[2])
					z.CubeTo(ax, ay, bx, by, cx, cy)
				}
			}
			z.ClosePath()
		}
		adv, err := t.font.GlyphAdvance(&t.buf, g, t.ppem, 0)
		if err == nil {
			pen += float64(adv) / 64
		}
	}
}

// gaussianBlurReplicate blurs a w×h plane with a Gaussian of sigma, edges
// repeating outward, with the kernel truncated at three sigma.
func gaussianBlurReplicate(src []float64, w, h int, sigma float64) []float64 {
	if sigma <= 0 {
		return src
	}
	size := int(math.Round(sigma*6+1)) | 1
	half := size / 2
	kernel := make([]float64, size)
	sum := 0.0
	for i := range kernel {
		d := float64(i - half)
		kernel[i] = math.Exp(-d * d / (2 * sigma * sigma))
		sum += kernel[i]
	}
	for i := range kernel {
		kernel[i] /= sum
	}
	clamp := func(v, hi int) int { return min(max(v, 0), hi-1) }
	tmp := make([]float64, len(src))
	for y := range h {
		for x := range w {
			acc := 0.0
			for i, kv := range kernel {
				acc += kv * src[y*w+clamp(x+i-half, w)]
			}
			tmp[y*w+x] = math.Round(acc)
		}
	}
	out := make([]float64, len(src))
	for y := range h {
		for x := range w {
			acc := 0.0
			for i, kv := range kernel {
				acc += kv * tmp[clamp(y+i-half, h)*w+x]
			}
			out[y*w+x] = acc
		}
	}
	return out
}
