package web

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

func TestThumbnail(t *testing.T) {
	// A tall page: red at the top, blue below, noise so it is not tiny.
	pic := func(w, h int, alpha uint8) *image.NRGBA {
		im := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := range h {
			for x := range w {
				c := color.NRGBA{200 + uint8((x*31+y*17)%50), uint8(x * y % 40), 0, alpha}
				if y >= w {
					c = color.NRGBA{0, 0, 255, alpha}
				}
				im.SetNRGBA(x, y, c)
			}
		}
		return im
	}
	enc := func(im image.Image, jpg bool) []byte {
		var b bytes.Buffer
		if jpg {
			jpeg.Encode(&b, im, nil)
		} else {
			png.Encode(&b, im)
		}
		return b.Bytes()
	}
	for _, tt := range []struct {
		name, typ, want string
		data            []byte
	}{
		{"png", "image/png", "image/jpeg", enc(pic(800, 2400, 255), false)},
		{"jpeg", "image/jpeg", "image/jpeg", enc(pic(1000, 1500, 255), true)},
		{"transparent", "image/png", "image/png", enc(pic(900, 900, 128), false)},
	} {
		typ, out := thumbnail(tt.typ, tt.data)
		im, _, err := image.Decode(bytes.NewReader(out))
		if err != nil || typ != tt.want || len(out) >= len(tt.data) || im.Bounds().Dx() != thumbSize || im.Bounds().Dy() != thumbSize {
			t.Fatalf("%s: %s, %d of %d bytes, %v", tt.name, typ, len(out), len(tt.data), err)
		}
		// All of it is the top square: red, down to its last row.
		if r, _, b, _ := im.At(thumbSize/2, thumbSize-1).RGBA(); r < b {
			t.Errorf("%s: not the top of the image", tt.name)
		}
	}
	for name, data := range map[string][]byte{
		"small":      enc(pic(40, 40, 255), false),
		"not images": []byte("RIFF....WEBP"),
		"exif":       append([]byte("\xff\xd8\xff\xe1\x00\x08Exif\x00\x00"), enc(pic(800, 800, 255), true)[2:]...),
	} {
		typ, out := thumbnail("image/jpeg", data)
		if typ != "image/jpeg" || !bytes.Equal(out, data) {
			t.Errorf("%s: changed", name)
		}
	}
}
