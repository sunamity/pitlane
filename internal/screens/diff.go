package screens

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
)

// diffThreshold: a channel must differ by more than this (of 255) for its pixel to count, so
// antialiasing noise from the GPU-less rasteriser does not.
const diffThreshold = 8

// Diff compares two PNGs: the percent of pixels that differ (pixels outside the smaller picture
// count as differing), and when any do a PNG of the new picture, dimmed, with those pixels red.
func Diff(basePNG, newPNG []byte) (pct float64, diffPNG []byte, err error) {
	a, err := png.Decode(bytes.NewReader(basePNG))
	if err != nil {
		return 0, nil, fmt.Errorf("baseline picture: %v", err)
	}
	b, err := png.Decode(bytes.NewReader(newPNG))
	if err != nil {
		return 0, nil, fmt.Errorf("picture: %v", err)
	}
	ab, bb := a.Bounds(), b.Bounds()
	w, h := max(ab.Dx(), bb.Dx()), max(ab.Dy(), bb.Dy())
	if w == 0 || h == 0 {
		return 0, nil, nil
	}
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	red := color.NRGBA{R: 255, A: 255}
	changed := 0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			inA := x < ab.Dx() && y < ab.Dy()
			inB := x < bb.Dx() && y < bb.Dy()
			var pb color.NRGBA
			if inB {
				pb = color.NRGBAModel.Convert(b.At(bb.Min.X+x, bb.Min.Y+y)).(color.NRGBA)
			}
			differs := inA != inB
			if inA && inB {
				pa := color.NRGBAModel.Convert(a.At(ab.Min.X+x, ab.Min.Y+y)).(color.NRGBA)
				differs = absDiff(pa.R, pb.R) > diffThreshold || absDiff(pa.G, pb.G) > diffThreshold ||
					absDiff(pa.B, pb.B) > diffThreshold || absDiff(pa.A, pb.A) > diffThreshold
			}
			if differs {
				changed++
				out.SetNRGBA(x, y, red)
				continue
			}
			// Dimmed toward white, so the red stands out.
			out.SetNRGBA(x, y, color.NRGBA{R: dim(pb.R), G: dim(pb.G), B: dim(pb.B), A: 255})
		}
	}
	pct = float64(changed) * 100 / float64(w*h)
	if changed == 0 {
		return 0, nil, nil
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, out); err != nil {
		return 0, nil, err
	}
	return pct, buf.Bytes(), nil
}

func absDiff(a, b uint8) uint8 {
	if a > b {
		return a - b
	}
	return b - a
}

func dim(v uint8) uint8 { return uint8(255 - (255-int(v))/4) }

// PNGSize reads a PNG's width and height from its header.
func PNGSize(b []byte) (int, int, error) {
	cfg, err := png.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return 0, 0, err
	}
	return cfg.Width, cfg.Height, nil
}
