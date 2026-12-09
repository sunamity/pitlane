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

// MaxPixels bounds the screenshots drawn on (width × height): larger ones are not decoded.
const MaxPixels = 40 << 20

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

// Draw returns a copy of img with marks drawn on it.
func Draw(img image.Image, marks []api.ApprovalMark) *image.RGBA {
	b := img.Bounds()
	out := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(out, out.Bounds(), img, b.Min, draw.Src)
	c := canvas{img: out, w: b.Dx(), h: b.Dy()}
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
	img   *image.RGBA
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

func (c *canvas) fill(r image.Rectangle, col color.RGBA) {
	draw.Draw(c.img, r.Intersect(c.img.Bounds()), &image.Uniform{C: col}, image.Point{}, draw.Src)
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

// line draws a segment of radius r (a disk stamped along it).
func (c *canvas) line(x0, y0, x1, y1 int, r float64, col color.RGBA) {
	steps := max(abs(x1-x0), abs(y1-y0), 1)
	for i := 0; i <= steps; i++ {
		t := float64(i) / float64(steps)
		c.disk(float64(x0)+t*float64(x1-x0), float64(y0)+t*float64(y1-y0), r, col)
	}
}

func (c *canvas) disk(cx, cy, r float64, col color.RGBA) {
	bounds := c.img.Bounds()
	for y := int(math.Floor(cy - r)); y <= int(math.Ceil(cy+r)); y++ {
		for x := int(math.Floor(cx - r)); x <= int(math.Ceil(cx+r)); x++ {
			dx, dy := float64(x)-cx, float64(y)-cy
			if dx*dx+dy*dy <= r*r && (image.Point{X: x, Y: y}).In(bounds) {
				c.img.SetRGBA(x, y, col)
			}
		}
	}
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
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
