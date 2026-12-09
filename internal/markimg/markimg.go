// Package markimg draws a decision's marks on a screenshot: each mark's box or arrow with an
// outline readable on light and dark screenshots alike (a bright core between a white and a black
// edge), and its number in a label beside it. The server stores the result as a PNG next to the
// screenshot, so an agent reads the screenshot with the reviewer's marks on it.
package markimg

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"  // decoders of the screenshot types attachments allow
	_ "image/jpeg" //
	"image/png"
	"io"
	"math"
	"strconv"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
	_ "golang.org/x/image/webp"

	"github.com/sunamity/pitlane/internal/api"
)

// MaxPixels bounds the screenshots drawn on (width × height): larger ones are not decoded. A
// screenshot this large takes up to 8 bytes a pixel decoded (16-bit color), 128 MiB.
const MaxPixels = 16 << 20

// Colors of a mark: Core is the stroke and the label's fill, between a white and a black edge.
var (
	Core  = color.RGBA{R: 0xff, G: 0x1f, B: 0x6b, A: 0xff}
	White = color.RGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
	Black = color.RGBA{A: 0xff}
)

// ErrTooLarge is Render's error for a screenshot over MaxPixels.
var ErrTooLarge = errors.New("the screenshot is too large to draw on")

// Render decodes a screenshot (png, jpeg, gif or webp), draws marks on it (their coordinates are
// fractions of its size, as api.ApprovalMark has them) and writes it to w as a PNG.
func Render(w io.Writer, src io.ReadSeeker, marks []api.ApprovalMark) error {
	cfg, _, err := image.DecodeConfig(src)
	if err != nil {
		return fmt.Errorf("reading the screenshot: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > MaxPixels {
		return ErrTooLarge
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	img, _, err := image.Decode(src)
	if err != nil {
		return fmt.Errorf("decoding the screenshot: %w", err)
	}
	out := Draw(img, marks)
	return (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(w, out)
}

// Draw draws marks on img and returns the result: img itself when it is 8-bit RGBA or NRGBA,
// else a copy of it in RGBA (paletted, gray and YCbCr images cannot take the marks' colors, and
// 16-bit ones would only make the PNG larger and slower to write).
func Draw(img image.Image, marks []api.ApprovalMark) draw.Image {
	var out draw.Image
	switch i := img.(type) {
	case *image.RGBA, *image.NRGBA:
		out = i.(draw.Image)
	default:
		b := img.Bounds()
		rgba := image.NewRGBA(b)
		draw.Draw(rgba, b, img, b.Min, draw.Src)
		out = rgba
	}
	b := out.Bounds()
	c := canvas{img: out, min: b.Min, w: b.Dx(), h: b.Dy()}
	short := min(c.w, c.h)
	c.core = max(3, int(math.Round(float64(short)/240))) // the stroke's bright core, in pixels
	c.scale = max(2, int(math.Round(float64(short)/360)))
	// Every shape's edges first, then every core: a core is never covered by another mark's edge.
	for _, pass := range []int{2, 1, 0} {
		for _, m := range marks {
			c.shape(m, pass)
		}
	}
	for _, m := range marks {
		c.label(m)
	}
	return out
}

type canvas struct {
	img   draw.Image
	min   image.Point // the image's top left: its bounds need not start at 0,0
	w, h  int
	core  int // stroke width
	scale int // label text scale
}

// passColor is what a pass draws: 2 the black edge, 1 the white edge, 0 the core.
func passColor(pass int) color.RGBA {
	switch pass {
	case 2:
		return Black
	case 1:
		return White
	}
	return Core
}

func (c *canvas) px(x, y float64) (int, int) {
	return int(math.Round(x * float64(c.w))), int(math.Round(y * float64(c.h)))
}

// fill paints r, in coordinates from the image's top left.
func (c *canvas) fill(r image.Rectangle, col color.RGBA) {
	draw.Draw(c.img, r.Add(c.min).Intersect(c.img.Bounds()), &image.Uniform{C: col}, image.Point{}, draw.Src)
}

// shape draws pass of a mark's box or arrow: the edge passes widen the core by 1 or 2 pixels
// on each side.
func (c *canvas) shape(m api.ApprovalMark, pass int) {
	col := passColor(pass)
	if m.Shape == api.MarkArrow && len(m.Points) == 2 {
		x0, y0 := c.px(m.Points[0][0], m.Points[0][1])
		x1, y1 := c.px(m.Points[1][0], m.Points[1][1])
		r := float64(c.core)/2 + float64(pass)
		c.line(x0, y0, x1, y1, r, col)
		// The head: two wings back from the tip at ±28°.
		ang := math.Atan2(float64(y1-y0), float64(x1-x0))
		size := float64(c.core) * 5
		for _, d := range []float64{-0.49, 0.49} {
			wx := float64(x1) - size*math.Cos(ang+d)
			wy := float64(y1) - size*math.Sin(ang+d)
			c.line(x1, y1, int(math.Round(wx)), int(math.Round(wy)), r, col)
		}
		return
	}
	x0, y0 := c.px(m.X, m.Y)
	x1, y1 := c.px(m.X+m.W, m.Y+m.H)
	// The core straddles the box's edge (inside it where the box meets the image's border); each
	// edge pass is a wider band under it, so black and white show on both sides of the core.
	half := c.core / 2
	x0, y0 = max(x0, half+2), max(y0, half+2)
	x1, y1 = min(x1-1, c.w-c.core+half-3), min(y1-1, c.h-c.core+half-3)
	outer := image.Rect(x0-half-pass, y0-half-pass, x1-half+c.core+pass, y1-half+c.core+pass)
	c.ring(outer, c.core+2*pass, col)
}

// ring draws a band of width n inside r's border.
func (c *canvas) ring(r image.Rectangle, n int, col color.RGBA) {
	if r.Dx() <= 0 || r.Dy() <= 0 {
		return
	}
	c.fill(image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+n), col)
	c.fill(image.Rect(r.Min.X, r.Max.Y-n, r.Max.X, r.Max.Y), col)
	c.fill(image.Rect(r.Min.X, r.Min.Y, r.Min.X+n, r.Max.Y), col)
	c.fill(image.Rect(r.Max.X-n, r.Min.Y, r.Max.X, r.Max.Y), col)
}

// line draws a segment of radius r with round ends: the rectangle along it and a disk at each
// end, filled row by row, so the work is the pixels covered.
func (c *canvas) line(x0, y0, x1, y1 int, r float64, col color.RGBA) {
	ax, ay, bx, by := float64(x0)+0.5, float64(y0)+0.5, float64(x1)+0.5, float64(y1)+0.5
	if l := math.Hypot(bx-ax, by-ay); l > 0 {
		nx, ny := -(by-ay)/l*r, (bx-ax)/l*r // the normal, r long
		c.convex([][2]float64{{ax + nx, ay + ny}, {bx + nx, by + ny}, {bx - nx, by - ny}, {ax - nx, ay - ny}}, col)
	}
	c.disk(ax, ay, r, col)
	c.disk(bx, by, r, col)
}

// convex fills a convex polygon: the pixels whose centers are inside it.
func (c *canvas) convex(pts [][2]float64, col color.RGBA) {
	top, bottom := math.Inf(1), math.Inf(-1)
	for _, p := range pts {
		top, bottom = min(top, p[1]), max(bottom, p[1])
	}
	for y := max(0, int(math.Floor(top))); y <= min(c.h-1, int(math.Ceil(bottom))); y++ {
		cy := float64(y) + 0.5
		lo, hi := math.Inf(1), math.Inf(-1)
		for i, p := range pts {
			q := pts[(i+1)%len(pts)]
			if (p[1] <= cy) == (q[1] <= cy) {
				continue // the edge does not cross this row
			}
			x := p[0] + (cy-p[1])*(q[0]-p[0])/(q[1]-p[1])
			lo, hi = min(lo, x), max(hi, x)
		}
		c.span(y, lo, hi, col)
	}
}

// disk fills the pixels whose centers are within r of (cx, cy).
func (c *canvas) disk(cx, cy, r float64, col color.RGBA) {
	for y := max(0, int(math.Floor(cy-r))); y <= min(c.h-1, int(math.Ceil(cy+r))); y++ {
		dy := float64(y) + 0.5 - cy
		if dy*dy > r*r {
			continue
		}
		dx := math.Sqrt(r*r - dy*dy)
		c.span(y, cx-dx, cx+dx, col)
	}
}

// span fills row y's pixels whose centers lie in [lo, hi].
func (c *canvas) span(y int, lo, hi float64, col color.RGBA) {
	x0, x1 := int(math.Ceil(lo-0.5)), int(math.Floor(hi-0.5))
	if x0 > x1 {
		return
	}
	c.fill(image.Rect(x0, y, x1+1, y+1), col)
}

// LabelBox is where a mark's number label goes in an image of w×h pixels: above the box's top
// left corner (an arrow's tail), or below it when there is no room above, kept inside the image.
func LabelBox(m api.ApprovalMark, w, h int) image.Rectangle {
	c := canvas{w: w, h: h}
	short := min(w, h)
	c.core = max(3, int(math.Round(float64(short)/240)))
	c.scale = max(2, int(math.Round(float64(short)/360)))
	return c.labelBox(m)
}

func (c *canvas) labelBox(m api.ApprovalMark) image.Rectangle {
	text := strconv.Itoa(m.N)
	face := basicfont.Face7x13
	tw := (font.MeasureString(face, text).Ceil() + 1) * c.scale // + 1: bold
	th := 10 * c.scale                                          // the digits' height (cap height of the 7x13 face)
	pad := 3 * c.scale
	bw, bh := tw+2*pad, th+2*pad
	var x, y int
	if m.Shape == api.MarkArrow && len(m.Points) == 2 {
		x, y = c.px(m.Points[0][0], m.Points[0][1])
		x, y = x-bw/2, y-bh-c.core
		if y < 0 {
			y += bh + 2*c.core
		}
	} else {
		x, y = c.px(m.X, m.Y)
		x -= c.core / 2
		y -= bh + c.core/2 + 2
		if y < 0 {
			_, y1 := c.px(m.X, m.Y+m.H)
			if y1+bh+c.core+2 <= c.h {
				y = y1 + c.core/2 + 3
			} else {
				_, y = c.px(m.X, m.Y)
				y += c.core + 2 // inside the box, at its top
			}
		}
	}
	x = max(0, min(x, c.w-bw))
	y = max(0, min(y, c.h-bh))
	return image.Rect(x, y, x+bw, y+bh)
}

// label draws a mark's number: white digits on the core color, edged in black.
func (c *canvas) label(m api.ApprovalMark) {
	box := c.labelBox(m)
	c.fill(box, Black)
	c.fill(box.Inset(1), White)
	c.fill(box.Inset(2), Core)
	text := strconv.Itoa(m.N)
	face := basicfont.Face7x13
	// The digits at scale 1 into a mask, then scaled up pixel by pixel, each pixel doubled to
	// its right (bold).
	tw := font.MeasureString(face, text).Ceil()
	mask := image.NewAlpha(image.Rect(0, 0, tw, 13))
	d := font.Drawer{Dst: mask, Src: image.Opaque, Face: face, Dot: fixed.P(0, 11)}
	d.DrawString(text)
	pad := 3 * c.scale
	ox, oy := box.Min.X+pad, box.Min.Y+pad-1*c.scale // the 7x13 face's digits start one row down
	for y := 0; y < 13; y++ {
		for x := 0; x <= tw; x++ {
			if mask.AlphaAt(x, y).A < 0x80 && mask.AlphaAt(x-1, y).A < 0x80 {
				continue
			}
			c.fill(image.Rect(ox+x*c.scale, oy+y*c.scale, ox+(x+1)*c.scale, oy+(y+1)*c.scale), White)
		}
	}
}
