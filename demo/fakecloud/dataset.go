package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"math/rand/v2"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gen2brain/webp"
)

// The demo tells one story: a retailer's CDN traffic doubled in a month, from
// about 15 TB to about 30 TB. The cause is not big images. A homepage
// "bestsellers" carousel launched at the start of the current month, and its
// product tiles, each around 400 KB, are now requested millions of times.
//
// Everything is deterministic: the same seed gives the same images, sizes and
// traffic on every machine, so the numbers in a talk can be rehearsed.

const (
	imageHost = "img.shop.example" // serves /media/<storage key>: Vyom must learn the /media prefix
	wwwHost   = "www.shop.example" // serves /campaigns/<storage key> directly, plus pages and scripts

	bestsellerCount = 40
	tailCount       = 110
	tailWebPCount   = 8 // tail images already stored as WebP

	// Daily traffic targets (decimal bytes), before and after the carousel launch.
	beforeBytesPerDay = 0.5e12 // about 15 TB a month
	nonMediaShare     = 0.3    // of the pre-launch traffic: pages, scripts, styles, fonts
)

// object is one blob in the fake container.
type object struct {
	key         string
	data        []byte
	contentType string
}

// traffic is one URL's daily request rate before and after the launch.
type traffic struct {
	url           string // as Akamai reports it: host + path (+ query)
	bytesPerHit   float64
	before, after float64 // requests per day
}

// dataset is the fake container plus the fake CDN's traffic.
type dataset struct {
	launch  time.Time // start of the "after" period (UTC midnight)
	objects []object
	traffic []traffic
}

// imageSpec describes one generated image.
type imageSpec struct {
	key           string
	w, h          int
	format        string // jpeg, png, webp
	quality       int
	texture       float64 // strength of the photo-like texture; more is larger and safer to re-encode
	grain         float64 // per-pixel sensor noise
	seed          uint64
	before, after float64 // requests per day
	cdnURL        string
	variant       string // optional query variant URL sharing some of the traffic
}

func buildDataset(now time.Time) (*dataset, error) {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	ds := &dataset{launch: today.AddDate(0, 0, -30)}
	rng := rand.New(rand.NewPCG(2027, 2))

	var specs []imageSpec

	// The carousel: 40 product tiles, 1200 px square JPEGs of roughly 350-450 KB.
	// Tile 01 is the headline example: about 400 KB and 2 million requests a month.
	// Tiles 07 and 09 have finer, flatter texture that WebP at quality 80 cannot
	// keep, so the quality gate rejects them: the demo shows a rejection too.
	for i := 1; i <= bestsellerCount; i++ {
		key := fmt.Sprintf("products/bestseller-%02d.jpg", i)
		s := imageSpec{
			key: key, w: 1200, h: 1200, format: "jpeg", quality: 93,
			texture: 46 + rng.Float64()*6, grain: 3, seed: uint64(1000 + i),
			before: 1500,
			after:  66_667 * math.Pow(float64(i), -0.3),
			cdnURL: imageHost + "/media/" + key,
		}
		switch i {
		case 1:
			s.texture = 48
		case 7, 9:
			s.texture, s.quality = 22, 96
		}
		if i == 2 {
			s.variant = imageHost + "/media/" + key + "?imwidth=600"
		}
		specs = append(specs, s)
	}

	// The long tail: the rest of the catalog, steady traffic in both periods.
	for i := 1; i <= tailCount; i++ {
		format, ext := "jpeg", "jpg"
		if i%(tailCount/tailWebPCount) == 0 {
			format, ext = "webp", "webp"
		}
		side := 700 + rng.IntN(500)
		key := fmt.Sprintf("products/p-%04d.%s", 100+i*7, ext)
		rate := 9_000 * math.Pow(float64(i), -0.4) // scaled below to the target volume
		specs = append(specs, imageSpec{
			key: key, w: side, h: side, format: format, quality: 85 + rng.IntN(8),
			texture: 25 + rng.Float64()*40, grain: 3, seed: uint64(5000 + i),
			before: rate, after: rate,
			cdnURL: imageHost + "/media/" + key,
		})
	}

	// A large PNG banner with steady traffic: PNG to WebP saves a lot.
	specs = append(specs, imageSpec{
		key: "campaigns/2026/winter-sale-banner.png", w: 2400, h: 800, format: "png",
		texture: 12, grain: 1, seed: 7001, before: 6_000, after: 6_000,
		cdnURL: wwwHost + "/campaigns/2026/winter-sale-banner.png",
	})

	// The other headline example: a 20 MB original that almost nobody requests.
	specs = append(specs, imageSpec{
		key: "campaigns/2019/summer-lookbook-original.jpg", w: 7000, h: 4700, format: "jpeg",
		quality: 98, texture: 70, grain: 12, seed: 7002, before: 1, after: 1,
		cdnURL: wwwHost + "/campaigns/2019/summer-lookbook-original.jpg",
	})

	objs, err := renderAll(specs)
	if err != nil {
		return nil, err
	}
	ds.objects = objs

	// Scale the long tail so the pre-launch month comes to beforeBytesPerDay.
	size := map[string]float64{}
	for _, o := range objs {
		size[o.key] = float64(len(o.data))
	}
	var tailBytes, fixedBytes float64
	for _, s := range specs {
		b := s.before * size[s.key]
		if isTail(s.key) {
			tailBytes += b
		} else {
			fixedBytes += b
		}
	}
	unmatched := unmatchedURLs()
	for _, u := range unmatched {
		fixedBytes += u.before * u.bytesPerHit
	}
	media := beforeBytesPerDay * (1 - nonMediaShare)
	tailScale := (media - fixedBytes) / tailBytes

	for _, s := range specs {
		before, after := s.before, s.after
		if isTail(s.key) {
			before *= tailScale
			after *= tailScale
		}
		if s.variant != "" {
			// 15% of the tile's requests carry a width parameter (an image
			// service resizes those, so they cost about a quarter of the bytes).
			ds.traffic = append(ds.traffic, traffic{s.variant, size[s.key] / 4, before * 0.15, after * 0.15})
			before, after = before*0.85, after*0.85
		}
		ds.traffic = append(ds.traffic, traffic{s.cdnURL, size[s.key], before, after})
	}
	ds.traffic = append(ds.traffic, unmatched...)
	ds.traffic = append(ds.traffic, nonMediaURLs(beforeBytesPerDay*nonMediaShare)...)
	return ds, nil
}

// unmatchedURLs are images the CDN still serves (from its cache or an older
// origin) whose objects are no longer in the container.
func unmatchedURLs() []traffic {
	var out []traffic
	for i, rate := range []float64{3_200, 2_100, 1_400} {
		u := fmt.Sprintf("%s/media/products/discontinued-%02d.jpg", imageHost, i+1)
		out = append(out, traffic{u, 310_000, rate, rate})
	}
	return out
}

// nonMediaURLs split a daily byte budget across pages, scripts and fonts.
func nonMediaURLs(bytesPerDay float64) []traffic {
	type page struct {
		path  string
		size  float64
		share float64
	}
	pages := []page{
		{"/index.html", 95_000, 0.30}, {"/category/shoes.html", 120_000, 0.15}, {"/static/app.js", 410_000, 0.25},
		{"/static/app.css", 85_000, 0.10}, {"/fonts/brand-sans.woff2", 48_000, 0.08}, {"/api/catalog.json", 260_000, 0.12},
	}
	var out []traffic
	for _, p := range pages {
		rate := bytesPerDay * p.share / p.size
		out = append(out, traffic{wwwHost + p.path, p.size, rate, rate})
	}
	return out
}

// renderAll encodes every image, in parallel.
func renderAll(specs []imageSpec) ([]object, error) {
	out := make([]object, len(specs))
	errs := make([]error, len(specs))
	sem := make(chan struct{}, runtime.NumCPU())
	var wg sync.WaitGroup
	for i, s := range specs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			out[i], errs[i] = render(s)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func render(s imageSpec) (object, error) {
	img := photo(s.w, s.h, s.seed, s.texture, s.grain)
	var b bytes.Buffer
	var err error
	ct := ""
	switch s.format {
	case "jpeg":
		ct, err = "image/jpeg", jpeg.Encode(&b, img, &jpeg.Options{Quality: s.quality})
	case "png":
		ct, err = "image/png", png.Encode(&b, img)
	case "webp":
		ct, err = "image/webp", webp.Encode(&b, img, webp.Options{Quality: 80})
	default:
		err = fmt.Errorf("unknown format %q", s.format)
	}
	if err != nil {
		return object{}, fmt.Errorf("render %s: %w", s.key, err)
	}
	return object{key: s.key, data: b.Bytes(), contentType: ct}, nil
}

// photo draws product-photo-like content: a lit background, soft-edged
// shapes, spatially correlated texture (like fabric or skin, at 3-19 px
// scales) and a little sensor grain. It compresses like a real photo, unlike
// flat colors or per-pixel noise, so the quality gate behaves as it would on a
// real catalog.
func photo(w, h int, seed uint64, texture, grain float64) *image.RGBA {
	r := rand.New(rand.NewPCG(seed, seed*7+1))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	type shape struct{ x, y, rad, cr, cg, cb float64 }
	bg := [3]float64{150 + r.Float64()*90, 150 + r.Float64()*90, 150 + r.Float64()*90}
	fw, fh := float64(w), float64(h)
	shapes := make([]shape, 6)
	for i := range shapes {
		shapes[i] = shape{r.Float64() * fw, r.Float64() * fh, (0.1 + r.Float64()*0.3) * fw,
			60 + r.Float64()*150, 60 + r.Float64()*150, 60 + r.Float64()*150}
	}
	fine, mid, coarse := valueNoise(r, w, h, 3), valueNoise(r, w, h, 7), valueNoise(r, w, h, 19)
	clamp := func(v float64) uint8 { return uint8(math.Max(0, math.Min(255, v))) }
	for y := 0; y < h; y++ {
		fy := float64(y)
		for x := 0; x < w; x++ {
			fx := float64(x)
			c := [3]float64{bg[0] - 40*fy/fh, bg[1] - 30*fx/fw, bg[2] - 20*(fx+fy)/(fw+fh)}
			for _, s := range shapes {
				d := math.Hypot(fx-s.x, fy-s.y) / s.rad
				a := 1 / (1 + math.Exp((d-1)*12))
				shade := 1 - 0.35*d
				c[0] = c[0]*(1-a) + s.cr*shade*a
				c[1] = c[1]*(1-a) + s.cg*shade*a
				c[2] = c[2]*(1-a) + s.cb*shade*a
			}
			n := texture*(0.5*fine(x, y)+0.3*mid(x, y)+0.2*coarse(x, y)) + (r.Float64()-0.5)*grain
			img.SetRGBA(x, y, color.RGBA{clamp(c[0] + n), clamp(c[1] + n*0.9), clamp(c[2] + n*1.1), 255})
		}
	}
	return img
}

// valueNoise returns smooth noise in [-1, 1] with features about cell pixels wide.
func valueNoise(r *rand.Rand, w, h, cell int) func(x, y int) float64 {
	gw, gh := w/cell+2, h/cell+2
	g := make([]float64, gw*gh)
	for i := range g {
		g[i] = r.Float64()*2 - 1
	}
	smooth := func(t float64) float64 { return t * t * (3 - 2*t) }
	return func(x, y int) float64 {
		cx, cy := x/cell, y/cell
		tx, ty := smooth(float64(x%cell)/float64(cell)), smooth(float64(y%cell)/float64(cell))
		top := g[cy*gw+cx]*(1-tx) + g[cy*gw+cx+1]*tx
		bottom := g[(cy+1)*gw+cx]*(1-tx) + g[(cy+1)*gw+cx+1]*tx
		return top*(1-ty) + bottom*ty
	}
}

// hitsIn is a URL's requests in [start, end), at day granularity like
// Akamai's URL reports.
func (d *dataset) hitsIn(t traffic, start, end time.Time) float64 {
	days := func(a, b time.Time) float64 {
		if !b.After(a) {
			return 0
		}
		return b.Sub(a).Hours() / 24
	}
	beforeEnd := minTime(end, d.launch)
	afterStart := maxTime(start, d.launch)
	return t.before*days(start, beforeEnd) + t.after*days(afterStart, end)
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func isTail(key string) bool { return strings.HasPrefix(key, "products/p-") }
