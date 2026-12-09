package markimg

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
)

// screenshot is a w×h image: the top half light, the bottom half dark, like a page with a dark
// panel, so a mark is drawn across both.
func screenshot(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBA{R: 0xf4, G: 0xf4, B: 0xf5, A: 0xff}
			if y >= h/2 {
				c = color.RGBA{R: 0x18, G: 0x18, B: 0x1b, A: 0xff}
			}
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func encode(t *testing.T, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func near(c color.Color, want color.RGBA) bool {
	r, g, b, _ := c.RGBA()
	return r>>8 == uint32(want.R) && g>>8 == uint32(want.G) && b>>8 == uint32(want.B)
}

// The rendered PNG has the box's outline at its border, the number's label above it, and every
// pixel away from the marks as the screenshot had it.
func TestRender(t *testing.T) {
	const w, h = 800, 500
	src := screenshot(w, h)
	marks := []api.ApprovalMark{
		{N: 1, Attachment: "at1", Shape: api.MarkRect, X: 0.25, Y: 0.3, W: 0.5, H: 0.4, Text: "the inbox box is a mess"},
		{N: 2, Attachment: "at1", Shape: api.MarkArrow, Points: [][2]float64{{0.1, 0.9}, {0.2, 0.8}}},
	}
	var out bytes.Buffer
	if err := Render(&out, bytes.NewReader(encode(t, src)), marks); err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(out.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds() != src.Bounds() {
		t.Fatalf("size %v, want %v", img.Bounds(), src.Bounds())
	}
	if dir := os.Getenv("MARKIMG_OUT"); dir != "" {
		os.WriteFile(dir+"/markimg-test.png", out.Bytes(), 0o644)
	}
	// The box's left edge at x = 200: the core there, on the light half and the dark half.
	for _, y := range []int{200, 300} {
		if !near(img.At(200, y), Core) {
			t.Errorf("(200,%d) = %v, want the core color", y, img.At(200, y))
		}
		if near(src.At(200, y), Core) {
			t.Fatal("the screenshot has the core color already")
		}
	}
	// Edged in white and black on both sides of the core: some of each near the edge.
	var white, black bool
	for x := 190; x <= 210; x++ {
		white = white || near(img.At(x, 210), White)
		black = black || near(img.At(x, 210), Black)
	}
	if !white || !black {
		t.Errorf("the edge at y=210 lacks white (%v) or black (%v)", white, black)
	}
	// Away from the marks: unchanged, inside the box and outside it.
	for _, p := range []image.Point{{400, 250}, {700, 50}, {10, 10}, {600, 450}, {300, 160}} {
		if img.At(p.X, p.Y) != src.At(p.X, p.Y) {
			t.Errorf("%v changed: %v, was %v", p, img.At(p.X, p.Y), src.At(p.X, p.Y))
		}
	}
	// The label of 1 above the box's top left corner: the core color with white digits.
	box := LabelBox(marks[0], w, h)
	if box.Max.Y > 150+2 || box.Min.X > 205 {
		t.Fatalf("label at %v, want above the box's corner (200,150)", box)
	}
	var core, digits int
	for y := box.Min.Y + 2; y < box.Max.Y-2; y++ {
		for x := box.Min.X + 2; x < box.Max.X-2; x++ {
			switch {
			case near(img.At(x, y), Core):
				core++
			case near(img.At(x, y), White):
				digits++
			}
		}
	}
	if core == 0 || digits < 10 {
		t.Errorf("label: %d core pixels, %d white digit pixels", core, digits)
	}
	// The arrow from (80,450) to (160,400): its core on its middle.
	if !near(img.At(120, 425), Core) {
		t.Errorf("arrow middle = %v", img.At(120, 425))
	}
}

// Every format attachments allow decodes (webp is covered by its decoder's own tests), and a
// file that is no image is an error.
func TestRenderFormats(t *testing.T) {
	marks := []api.ApprovalMark{{N: 1, Shape: api.MarkRect, X: 0.1, Y: 0.1, W: 0.5, H: 0.5}}
	if err := Render(&bytes.Buffer{}, bytes.NewReader(encode(t, screenshot(64, 48))), marks); err != nil {
		t.Fatal(err)
	}
	if err := Render(&bytes.Buffer{}, bytes.NewReader([]byte("not an image")), marks); err == nil {
		t.Fatal("not an image: want an error")
	}
}

// A box at the image's very edge is drawn inside it.
func TestRenderEdge(t *testing.T) {
	src := screenshot(300, 200)
	img := Draw(src, []api.ApprovalMark{{N: 12, Shape: api.MarkRect, X: 0, Y: 0, W: 1, H: 1}})
	if !near(img.At(150, 2), Core) && !near(img.At(150, 3), Core) {
		t.Errorf("top edge = %v %v", img.At(150, 2), img.At(150, 3))
	}
	if !near(img.At(297, 100), Core) && !near(img.At(296, 100), Core) {
		t.Errorf("right edge = %v %v", img.At(297, 100), img.At(296, 100))
	}
}
