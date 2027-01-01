package web

// Thumbnails for the Media tab: its cells are small squares, and a long
// session holds thousands of images of some hundred KB each.

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	"image/png"
)

const (
	// thumbSize is the side of a thumbnail in pixels.
	thumbSize = 320
	// thumbPixels bounds the images decoded for one.
	thumbPixels = 50_000_000
)

// thumbSlots bounds the thumbnails made at once: they take CPU and memory
// the agents need.
var thumbSlots = make(chan struct{}, 2)

// thumbnail returns the square at the top of an image (as the page's cells
// crop it), scaled down. An image it cannot read (webp), that is small
// already, or that carries Exif data (a rotation would get lost) is
// returned as it is.
func thumbnail(typ string, data []byte) (string, []byte) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > thumbPixels/cfg.Height ||
		min(cfg.Width, cfg.Height) <= thumbSize && len(data) <= 64<<10 ||
		typ == "image/jpeg" && bytes.Contains(data[:min(len(data), 64<<10)], []byte("Exif\x00\x00")) {
		return typ, data
	}
	thumbSlots <- struct{}{}
	defer func() { <-thumbSlots }()
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return typ, data
	}
	b := src.Bounds()
	side := min(b.Dx(), b.Dy())
	sq := image.NewRGBA(image.Rect(0, 0, side, side))
	draw.Draw(sq, sq.Bounds(), src, image.Pt(b.Min.X+(b.Dx()-side)/2, b.Min.Y), draw.Src)
	small := shrink(sq, min(side, thumbSize))
	var out bytes.Buffer
	as := "image/jpeg"
	if small.Opaque() {
		err = jpeg.Encode(&out, small, &jpeg.Options{Quality: 78})
	} else {
		as, err = "image/png", png.Encode(&out, small)
	}
	if err != nil || out.Len() >= len(data) {
		return typ, data
	}
	return as, out.Bytes()
}

// shrink scales a square image down to n pixels a side, each the average
// of those it covers.
func shrink(src *image.RGBA, n int) *image.RGBA {
	side := src.Bounds().Dx()
	if side == n {
		return src
	}
	dst := image.NewRGBA(image.Rect(0, 0, n, n))
	for y := range n {
		y0, y1 := y*side/n, (y+1)*side/n
		for x := range n {
			x0, x1 := x*side/n, (x+1)*side/n
			var r, g, b, a int
			for sy := y0; sy < y1; sy++ {
				row := src.Pix[sy*src.Stride+4*x0 : sy*src.Stride+4*x1]
				for i := 0; i < len(row); i += 4 {
					r, g, b, a = r+int(row[i]), g+int(row[i+1]), b+int(row[i+2]), a+int(row[i+3])
				}
			}
			k := (y1 - y0) * (x1 - x0)
			dst.SetRGBA(x, y, color.RGBA{uint8(r / k), uint8(g / k), uint8(b / k), uint8(a / k)})
		}
	}
	return dst
}
