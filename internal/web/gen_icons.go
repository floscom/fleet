//go:build ignore

// gen_icons draws the dashboard's favicons, app icons and iOS launch
// screens into static/ from the fleet mark, and lists the launch screens in
// index.html. Run `go generate ./internal/web` (or `make icons`) after
// changing it.
//
// The mark and the lockup are the fleet brand kit's (fleet-brand:
// scripts/lib/mark.mjs, logo/fleet-lockup.svg): "the rig", a sail of four
// lines of terminal output over a hull, on a grid of 14 × 14 units with
// every slope at 45°, so at 16 px (1 px a unit) and 32 px it is
// pixel-exact. The top line is the flag: amber while an agent needs you.
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type pt struct{ x, y float64 }

// box is the polygon of an axis-aligned rectangle.
func box(x, y, w, h float64) []pt { return []pt{{x, y}, {x + w, y}, {x + w, y + h}, {x, y + h}} }

// The mark in units: flagLine is the sail's top line, sail its other three
// lines and the hull. Each line is one step (3 units) longer than the one
// above; the hull's ends are cut at 45°.
var (
	flagLine = [][]pt{box(2, 0, 3, 2)}
	sail     = [][]pt{box(2, 3, 6, 2), box(2, 6, 9, 2), box(2, 9, 12, 2), {{0, 12}, {14, 12}, {12, 14}, {2, 14}}}
	mark     = append(append([][]pt{}, sail...), flagLine...)
)

// The brand's colours.
const (
	hull = "#161616" // ink on light grounds, the app icon's tile
	foam = "#EDEDED" // ink on dark grounds
	flag = "#FEB41F" // an agent needs you, and nothing else
)

func main() {
	files := map[string][]byte{
		"favicon.svg":      faviconSVG(),
		"favicon-flag.svg": faviconFlagSVG(),
		// Browsers without SVG favicons take these; 48 px is the mark at
		// 3 px a unit, still pixel-exact.
		"favicon.ico":      ico(favicon(1, false), favicon(2, false), favicon(3, false)),
		"favicon-flag.ico": ico(favicon(1, true), favicon(2, true), favicon(3, true)),
		// The app icon: the mark in Foam on a Hull tile, 56% of the icon.
		// Platforms that mask icons themselves get the tile full-bleed;
		// maskable icons keep the mark inside their safe zone (a centred
		// circle of 80%), at 44%.
		"icon-192.png":          encode(appIcon(192, 0.56, true, false)),
		"icon-512.png":          encode(appIcon(512, 0.56, true, false)),
		"icon-flag-192.png":     encode(appIcon(192, 0.56, true, true)),
		"apple-touch-icon.png":  encode(appIcon(180, 0.56, false, false)),
		"icon-maskable-512.png": encode(appIcon(512, 0.44, false, false)),
	}
	links := splashes(files)
	// Launch screens of sizes no longer made go.
	if err := os.RemoveAll(filepath.Join("static", "splash")); err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join("static", "splash"), 0o755); err != nil {
		log.Fatal(err)
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join("static", name), b, 0o644); err != nil {
			log.Fatal(err)
		}
	}
	writeLinks(filepath.Join("static", "index.html"), links)
}

// ------------------------------------------------------------------- SVG

// svgPath is polys as SVG path data.
func svgPath(polys [][]pt) string {
	var b strings.Builder
	for _, p := range polys {
		for i, q := range p {
			if i == 0 {
				b.WriteString("M")
			} else {
				b.WriteString("L")
			}
			b.WriteString(num(q.x) + " " + num(q.y))
		}
		b.WriteString("Z")
	}
	return b.String()
}

func num(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// faviconSVG is the mark with a unit of margin, Hull on light tabs and
// Foam on dark ones.
func faviconSVG() []byte {
	return []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="32" height="32" viewBox="-1 -1 16 16">` +
		`<style>path{fill:` + hull + `}@media (prefers-color-scheme: dark){path{fill:` + foam + `}}</style>` +
		`<path d="` + svgPath(mark) + `"/></svg>` + "\n")
}

// faviconFlagSVG is the "needs you" favicon: Flag is too faint on a white
// tab to carry the state, so the mark sits on a Hull tile in both themes,
// its top line amber.
func faviconFlagSVG() []byte {
	return []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="32" height="32" viewBox="-1 -1 16 16">` +
		`<rect x="-1" y="-1" width="16" height="16" rx="2" fill="` + hull + `"/>` +
		`<path fill="` + foam + `" d="` + svgPath(sail) + `"/>` +
		`<path fill="` + flag + `" d="` + svgPath(flagLine) + `"/></svg>` + "\n")
}

// ---------------------------------------------------------------- raster

// favicon draws the mark at u pixels a unit with a unit of margin: Hull on
// transparent, or with flag on a Hull tile (corners of 2 units), Foam with
// the top line amber.
func favicon(u int, withFlag bool) *image.NRGBA {
	s := float64(u)
	img := image.NewNRGBA(image.Rect(0, 0, 16*u, 16*u))
	if !withFlag {
		fill(img, mark, s, s, s, rgb(hull))
		return img
	}
	fill(img, [][]pt{roundBox(0, 0, 16, 16, 2)}, s, 0, 0, rgb(hull))
	fill(img, sail, s, s, s, rgb(foam))
	fill(img, flagLine, s, s, s, rgb(flag))
	return img
}

// appIcon draws a size×size icon: the mark in Foam, share of the size
// wide, centred on a Hull tile with corners of 22.37% (rounded) or
// full-bleed; withFlag turns the top line amber.
func appIcon(size int, share float64, rounded, withFlag bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	n := float64(size)
	r := 0.0
	if rounded {
		r = 0.2237 * n
	}
	fill(img, [][]pt{roundBox(0, 0, n, n, r)}, 1, 0, 0, rgb(hull))
	s := share * n / 14
	o := (n - 14*s) / 2
	top := foam
	if withFlag {
		top = flag
	}
	fill(img, sail, s, o, o, rgb(foam))
	fill(img, flagLine, s, o, o, rgb(top))
	return img
}

// roundBox is a rectangle with corners of radius r as a polygon.
func roundBox(x, y, w, h, r float64) []pt {
	if r == 0 {
		return box(x, y, w, h)
	}
	var p []pt
	corners := []struct{ cx, cy, a float64 }{
		{x + w - r, y + r, -90}, {x + w - r, y + h - r, 0}, {x + r, y + h - r, 90}, {x + r, y + r, 180},
	}
	const steps = 24
	for _, c := range corners {
		for i := 0; i <= steps; i++ {
			a := (c.a + 90*float64(i)/steps) * math.Pi / 180
			p = append(p, pt{c.cx + r*math.Cos(a), c.cy + r*math.Sin(a)})
		}
	}
	return p
}

// samples is the anti-aliasing: samples×samples points a pixel.
const samples = 16

// fill paints polys (in units, s pixels a unit, offset by ox, oy pixels)
// over img in c, by the nonzero rule. Each pixel is covered by the share
// of its sample points inside, found a row of samples at a time from
// where the edges cross it.
func fill(img *image.NRGBA, polys [][]pt, s, ox, oy float64, c color.NRGBA) {
	type edge struct {
		a, b pt
		dir  int
	}
	var edges []edge
	minY, maxY := math.Inf(1), math.Inf(-1)
	for _, p := range polys {
		for i := range p {
			a, b := p[i], p[(i+1)%len(p)]
			a, b = pt{ox + a.x*s, oy + a.y*s}, pt{ox + b.x*s, oy + b.y*s}
			minY, maxY = math.Min(minY, a.y), math.Max(maxY, a.y)
			if a.y == b.y {
				continue
			}
			d := 1
			if a.y > b.y {
				a, b, d = b, a, -1
			}
			edges = append(edges, edge{a, b, d})
		}
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	cov := make([]int, w)
	type cross struct {
		x   float64
		dir int
	}
	var xs []cross
	for py := max(0, int(minY)); py < min(h, int(maxY)+1); py++ {
		clear(cov)
		for j := 0; j < samples; j++ {
			sy := float64(py) + (float64(j)+0.5)/samples
			xs = xs[:0]
			for _, e := range edges {
				if sy < e.a.y || sy >= e.b.y {
					continue
				}
				xs = append(xs, cross{e.a.x + (sy-e.a.y)*(e.b.x-e.a.x)/(e.b.y-e.a.y), e.dir})
			}
			sort.Slice(xs, func(i, k int) bool { return xs[i].x < xs[k].x })
			wind, start := 0, 0.0
			for _, x := range xs {
				if wind == 0 {
					start = x.x
				}
				wind += x.dir
				if wind != 0 {
					continue
				}
				// Sample k sits at (k+0.5)/samples.
				k0 := max(0, int(math.Ceil(start*samples-0.5)))
				k1 := min(w*samples, int(math.Ceil(x.x*samples-0.5)))
				for k := k0; k < k1; k++ {
					cov[k/samples]++
				}
			}
		}
		for px, n := range cov {
			if n > 0 {
				over(img, px, py, c, float64(n)/(samples*samples))
			}
		}
	}
}

// over lays c with coverage f over pixel (x, y).
func over(img *image.NRGBA, x, y int, c color.NRGBA, f float64) {
	d := img.NRGBAAt(x, y)
	a, da := f, float64(d.A)/255
	oa := a + da*(1-a)
	if oa == 0 {
		return
	}
	ch := func(s, t uint8) uint8 {
		return uint8(math.Round((float64(s)*a + float64(t)*da*(1-a)) / oa))
	}
	img.SetNRGBA(x, y, color.NRGBA{ch(c.R, d.R), ch(c.G, d.G), ch(c.B, d.B), uint8(math.Round(oa * 255))})
}

// ico packs PNGs (each under 256 pixels) into an .ico file.
func ico(imgs ...*image.NRGBA) []byte {
	var head, data bytes.Buffer
	binary.Write(&head, binary.LittleEndian, [3]uint16{0, 1, uint16(len(imgs))})
	for _, img := range imgs {
		p, w := encode(img), img.Bounds().Dx()
		binary.Write(&head, binary.LittleEndian, struct {
			W, H, Colors, _ uint8
			Planes, BPP     uint16
			Size, Offset    uint32
		}{uint8(w), uint8(w), 0, 0, 1, 32, uint32(len(p)), uint32(6 + 16*len(imgs) + data.Len())})
		data.Write(p)
	}
	return append(head.Bytes(), data.Bytes()...)
}

func encode(img image.Image) []byte {
	var b bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&b, img); err != nil {
		log.Fatal(err)
	}
	return b.Bytes()
}

func rgb(hex string) color.NRGBA {
	var c color.NRGBA
	if _, err := fmt.Sscanf(hex, "#%02x%02x%02x", &c.R, &c.G, &c.B); err != nil {
		log.Fatal(err)
	}
	c.A = 255
	return c
}

// ------------------------------------------------------------ launch screens

// iOS shows a launch screen while a web app added to the home screen
// loads, but only an image made for the exact screen: one per screen
// size and orientation, picked by the media query of its link.
var screens = []struct{ w, h, dpr int }{ // portrait, in CSS pixels
	{320, 568, 2},   // iPhone SE (1st)
	{375, 667, 2},   // iPhone 6–8, SE (2nd, 3rd)
	{414, 736, 3},   // iPhone 6–8 Plus
	{375, 812, 3},   // iPhone X, XS, 11 Pro, 12 mini, 13 mini
	{414, 896, 2},   // iPhone XR, 11
	{414, 896, 3},   // iPhone XS Max, 11 Pro Max
	{390, 844, 3},   // iPhone 12–14, 16e
	{428, 926, 3},   // iPhone 12 and 13 Pro Max, 14 Plus
	{393, 852, 3},   // iPhone 14 Pro, 15, 15 Pro, 16
	{430, 932, 3},   // iPhone 14 Pro Max, 15 Plus, 15 Pro Max, 16 Plus
	{402, 874, 3},   // iPhone 16 Pro, 17, 17 Pro
	{420, 912, 3},   // iPhone Air
	{440, 956, 3},   // iPhone 16 Pro Max, 17 Pro Max
	{744, 1133, 2},  // iPad mini (6th, 7th)
	{768, 1024, 2},  // iPad (up to 6th), mini (up to 5th), Air (up to 2nd), Pro 9.7"
	{810, 1080, 2},  // iPad (7th–9th)
	{820, 1180, 2},  // iPad (10th, A16), Air (4th, 5th)
	{834, 1112, 2},  // iPad Air (3rd), Pro 10.5"
	{834, 1194, 2},  // iPad Pro 11" (1st–4th), Air 11" (M2, M3)
	{834, 1210, 2},  // iPad Pro 11" (M4, M5)
	{1024, 1366, 2}, // iPad Pro 12.9", Air 13" (M2, M3)
	{1032, 1376, 2}, // iPad Pro 13" (M4, M5)
}

// word is "fleet" in Archivo (weight 500), outlined: the kit's lockup
// draws it at (16.7552, 14) units, 0.1915 units a font unit, as tall as
// the mark from the f's top to the baseline. The lockup is 52.5822 ×
// 14.2298 units (the e's overshoot hangs below the keel).
const word = "M8.98 0V-43.99H1.28V-52.6H8.98V-60.2Q8.98 -63.47 10.02 -66.4Q11.06 -69.34 13.74 -71.22Q16.42 -73.1 21.25 -73.1Q22.68 -73.1 24.14 -72.93Q25.59 -72.76 26.9 -72.47Q28.22 -72.17 29.19 -71.79V-64.49H24.07Q21.72 -64.49 20.55 -63.29Q19.38 -62.09 19.38 -59.79V-52.6H29.19V-43.99H19.38V0Z" +
	"M34.79 0V-72.3H45.19V0Z" +
	"M79.17 1.2Q71.08 1.2 65.62 -1.75Q60.15 -4.7 57.39 -10.8Q54.62 -16.9 54.62 -26.3Q54.62 -35.8 57.39 -41.85Q60.15 -47.9 65.65 -50.85Q71.16 -53.8 79.36 -53.8Q86.86 -53.8 91.94 -50.94Q97.02 -48.08 99.59 -42.31Q102.17 -36.54 102.17 -27.65V-23.71H65.32Q65.48 -18.06 66.98 -14.34Q68.49 -10.63 71.53 -8.87Q74.57 -7.11 79.32 -7.11Q82.18 -7.11 84.47 -7.86Q86.76 -8.6 88.39 -10.04Q90.03 -11.47 90.93 -13.54Q91.82 -15.61 91.85 -18.16H102.05Q102.02 -13.55 100.4 -9.94Q98.77 -6.34 95.75 -3.87Q92.74 -1.39 88.54 -0.1Q84.34 1.2 79.17 1.2Z" +
	"M65.48 -31.27H91.34Q91.34 -35.15 90.46 -37.83Q89.58 -40.51 87.98 -42.21Q86.39 -43.92 84.19 -44.67Q81.98 -45.41 79.24 -45.41Q74.95 -45.41 72.01 -43.91Q69.07 -42.4 67.5 -39.27Q65.93 -36.15 65.48 -31.27Z" +
	"M133.37 1.2Q125.28 1.2 119.82 -1.75Q114.35 -4.7 111.59 -10.8Q108.82 -16.9 108.82 -26.3Q108.82 -35.8 111.59 -41.85Q114.35 -47.9 119.85 -50.85Q125.36 -53.8 133.56 -53.8Q141.06 -53.8 146.14 -50.94Q151.22 -48.08 153.79 -42.31Q156.37 -36.54 156.37 -27.65V-23.71H119.52Q119.68 -18.06 121.18 -14.34Q122.69 -10.63 125.73 -8.87Q128.77 -7.11 133.52 -7.11Q136.38 -7.11 138.67 -7.86Q140.96 -8.6 142.59 -10.04Q144.23 -11.47 145.13 -13.54Q146.02 -15.61 146.05 -18.16H156.25Q156.22 -13.55 154.6 -9.94Q152.97 -6.34 149.95 -3.87Q146.94 -1.39 142.74 -0.1Q138.54 1.2 133.37 1.2Z" +
	"M119.68 -31.27H145.54Q145.54 -35.15 144.66 -37.83Q143.78 -40.51 142.18 -42.21Q140.59 -43.92 138.39 -44.67Q136.18 -45.41 133.44 -45.41Q129.15 -45.41 126.21 -43.91Q123.27 -42.4 121.7 -39.27Q120.13 -36.15 119.68 -31.27Z" +
	"M178.87 1.18Q174.41 1.18 171.85 -0.54Q169.29 -2.26 168.24 -5.04Q167.19 -7.83 167.19 -10.88V-43.99H160.62V-52.6H167.41L169.32 -67.28H177.59V-52.6H187.08V-43.99H177.59V-12.13Q177.59 -9.81 178.58 -8.61Q179.57 -7.41 181.91 -7.41H187.08V-0.38Q186.08 0.05 184.66 0.39Q183.25 0.72 181.72 0.95Q180.19 1.18 178.87 1.18Z"

const lockupW = 52.5822

// lockup is the mark and the word as polygons in units.
func lockup() [][]pt {
	polys := append([][]pt{}, mark...)
	for _, p := range parsePath(word) {
		q := make([]pt, len(p))
		for i, v := range p {
			q[i] = pt{16.7552 + v.x*0.1915, 14 + v.y*0.1915}
		}
		polys = append(polys, q)
	}
	return polys
}

// parsePath reads SVG path data of absolute M, L, H, V, Q and Z commands
// (all the outlined word uses) into polygons, each curve as 16 lines.
func parsePath(d string) [][]pt {
	var polys [][]pt
	var cur []pt
	var p pt
	f := strings.FieldsFunc(strings.NewReplacer("M", " M ", "L", " L ", "H", " H ", "V", " V ", "Q", " Q ", "Z", " Z ").Replace(d),
		func(r rune) bool { return r == ' ' || r == ',' })
	i := 0
	next := func() float64 {
		v, err := strconv.ParseFloat(f[i], 64)
		if err != nil {
			log.Fatalf("path: %v", err)
		}
		i++
		return v
	}
	for i < len(f) {
		cmd := f[i]
		i++
		switch cmd {
		case "M":
			p = pt{next(), next()}
			cur = []pt{p}
		case "L":
			p = pt{next(), next()}
			cur = append(cur, p)
		case "H":
			p.x = next()
			cur = append(cur, p)
		case "V":
			p.y = next()
			cur = append(cur, p)
		case "Q":
			c, e := pt{next(), next()}, pt{next(), next()}
			for k := 1; k <= 16; k++ {
				t := float64(k) / 16
				cur = append(cur, pt{
					(1-t)*(1-t)*p.x + 2*(1-t)*t*c.x + t*t*e.x,
					(1-t)*(1-t)*p.y + 2*(1-t)*t*c.y + t*t*e.y,
				})
			}
			p = e
		case "Z":
			polys = append(polys, cur)
			cur = nil
		default:
			log.Fatalf("path: command %q", cmd)
		}
	}
	return polys
}

// themes are the launch screens' colours, those of the page's sidebar and
// text (app.css --bg-side, --fg), and the media feature that picks each.
var themes = []struct{ scheme, bg, ink string }{
	{"light", "#f4f4f4", hull},
	{"dark", "#121212", foam},
}

// splashes adds a launch screen per screen, orientation and colour scheme
// to files, and returns their links.
func splashes(files map[string][]byte) []string {
	logo := lockup()
	var links []string
	for _, th := range themes {
		for _, sc := range screens {
			for _, o := range []string{"portrait", "landscape"} {
				w, h := sc.w*sc.dpr, sc.h*sc.dpr
				if o == "landscape" {
					w, h = h, w
				}
				name := fmt.Sprintf("splash/%s-%dx%d.png", th.scheme, w, h)
				l := logo
				if sc.w >= 744 {
					// A tablet window can be any size (Stage Manager), and iOS then
					// stretches the nearest image: only a plain screen survives that.
					l = nil
				}
				files[name] = encode(splash(l, w, h, th.bg, th.ink))
				links = append(links, fmt.Sprintf(`<link rel="apple-touch-startup-image" href="/%s" media="(device-width: %dpx) and (device-height: %dpx) and (-webkit-device-pixel-ratio: %d) and (orientation: %s) and (prefers-color-scheme: %s)">`,
					name, sc.w, sc.h, sc.dpr, o, th.scheme))
			}
		}
	}
	return links
}

// splash draws a w×h launch screen: the lockup centred on bg, about two
// fifths of the shorter side wide, at a whole number of pixels a unit so
// the mark's edges fall on pixels.
func splash(logo [][]pt, w, h int, bg, ink string) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(rgb(bg)), image.Point{}, draw.Src)
	u := math.Round(0.4 * float64(min(w, h)) / lockupW)
	x0 := math.Round((float64(w) - lockupW*u) / 2)
	y0 := math.Round((float64(h) - 14*u) / 2)
	if logo != nil {
		fill(img, logo, u, x0, y0, rgb(ink))
	}
	return img
}

// writeLinks puts the launch screen links between the splash markers of
// the page.
func writeLinks(path string, links []string) {
	const begin, end = "<!-- splash:begin -->\n", "<!-- splash:end -->"
	b, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}
	page := string(b)
	i, j := strings.Index(page, begin), strings.Index(page, end)
	if i < 0 || j < i {
		log.Fatalf("%s: no %q ... %q", path, strings.TrimSpace(begin), end)
	}
	page = page[:i+len(begin)] + strings.Join(links, "\n") + "\n" + page[j:]
	if err := os.WriteFile(path, []byte(page), 0o644); err != nil {
		log.Fatal(err)
	}
}
