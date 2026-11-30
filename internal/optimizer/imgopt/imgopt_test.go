package imgopt

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"strings"
	"testing"

	"github.com/gen2brain/webp"

	"github.com/kaushalacts/vyom/internal/optimizer"
	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/internal/providererr"
)

// photo renders smooth, photo-like content (gradients plus mild texture).
func photo(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			v := 128 + 60*math.Sin(float64(x)/90) + 40*math.Cos(float64(y)/70) + float64((x*7+y*13)%11)
			img.Set(x, y, color.RGBA{uint8(v), uint8(255 - v), uint8(v / 2), 255})
		}
	}
	return img
}

func encJPEG(t *testing.T, img image.Image, q int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: q}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func newOpt(t *testing.T, maxPixels int64) optimizer.Optimizer {
	t.Helper()
	o, err := New(context.Background(), optimizer.Options{MaxPixels: maxPixels})
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestJPEGToWebPResizedAndMeasured(t *testing.T) {
	src := encJPEG(t, photo(4000, 3000), 92)
	out, err := newOpt(t, 0).Optimize(context.Background(), bytes.NewReader(src), policy.Default())
	if err != nil {
		t.Fatalf("Optimize: %v", err)
	}
	r := out.Result
	if r.Rejected {
		t.Fatalf("rejected: %s", r.Reason)
	}
	if r.EncodedWidth != 1920 || r.EncodedHeight != 1440 || r.Width != 4000 || r.Height != 3000 {
		t.Errorf("dimensions %dx%d -> %dx%d", r.Width, r.Height, r.EncodedWidth, r.EncodedHeight)
	}
	if r.OptimizedFormat != "webp" || out.ContentType != "image/webp" || r.Quality != 80 {
		t.Errorf("format = %s / %s, q%d", r.OptimizedFormat, out.ContentType, r.Quality)
	}
	if r.ReductionPercent < 50 || r.SSIM < 0.95 || r.PSNR < 30 {
		t.Errorf("reduction %.1f%%, SSIM %.4f, PSNR %.1f", r.ReductionPercent, r.SSIM, r.PSNR)
	}
	if len(r.OriginalHash) != 64 || len(r.OptimizedHash) != 64 || r.OriginalHash == r.OptimizedHash {
		t.Errorf("hashes = %q / %q", r.OriginalHash, r.OptimizedHash)
	}
	cfg, err := webp.DecodeConfig(bytes.NewReader(out.Data))
	if err != nil || cfg.Width != 1920 || cfg.Height != 1440 || int64(len(out.Data)) != r.OptimizedSize {
		t.Fatalf("output is not the measured WebP: %+v, %v", cfg, err)
	}
}

func TestQualityGateRejects(t *testing.T) {
	p := policy.Default()
	p.Images.MinimumSSIM = 0.99999
	out, err := newOpt(t, 0).Optimize(context.Background(), bytes.NewReader(encJPEG(t, photo(800, 600), 92)), p)
	if err != nil {
		t.Fatalf("a rejection is a result, not an error: %v", err)
	}
	if !out.Result.Rejected || out.Data != nil || !strings.Contains(out.Result.Reason, "SSIM") {
		t.Fatalf("result = %+v", out.Result)
	}
	if out.Result.SSIM <= 0 || out.Result.OptimizedSize <= 0 {
		t.Error("a rejected candidate must still report its metrics")
	}
}

func TestTooLittleSavingRejected(t *testing.T) {
	// A small, already compressed WebP re-encoded to WebP saves little.
	var b bytes.Buffer
	if err := webp.Encode(&b, photo(300, 200), webp.Options{Quality: 60}); err != nil {
		t.Fatal(err)
	}
	out, err := newOpt(t, 0).Optimize(context.Background(), bytes.NewReader(b.Bytes()), policy.Default())
	if err != nil {
		t.Fatal(err)
	}
	if !out.Result.Rejected || !strings.Contains(out.Result.Reason, "size reduction") {
		t.Fatalf("result = %+v", out.Result)
	}
}

// withOrientation inserts an EXIF APP1 segment carrying the orientation tag.
func withOrientation(j []byte, o uint16, bo binary.ByteOrder) []byte {
	tiff := make([]byte, 8+2+12+4)
	if bo == binary.LittleEndian {
		copy(tiff, "II")
	} else {
		copy(tiff, "MM")
	}
	bo.PutUint16(tiff[2:], 42)
	bo.PutUint32(tiff[4:], 8)
	bo.PutUint16(tiff[8:], 1)       // one IFD entry
	bo.PutUint16(tiff[10:], 0x0112) // Orientation
	bo.PutUint16(tiff[12:], 3)      // SHORT
	bo.PutUint32(tiff[14:], 1)      // count
	bo.PutUint16(tiff[18:], o)
	seg := append([]byte("Exif\x00\x00"), tiff...)
	app1 := []byte{0xFF, 0xE1, byte((len(seg) + 2) >> 8), byte(len(seg) + 2)}
	return append(append(append([]byte{0xFF, 0xD8}, app1...), seg...), j[2:]...)
}

func TestEXIFOrientationApplied(t *testing.T) {
	// 80x40 source: left half red, right half blue. Orientation 6 means the
	// viewer rotates it 90 degrees clockwise, giving 40x80 with red on top.
	src := image.NewRGBA(image.Rect(0, 0, 80, 40))
	for y := 0; y < 40; y++ {
		for x := 0; x < 80; x++ {
			c := color.RGBA{220, 20, 20, 255}
			if x >= 40 {
				c = color.RGBA{20, 20, 220, 255}
			}
			src.Set(x, y, c)
		}
	}
	for _, bo := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		data := withOrientation(encJPEG(t, src, 95), 6, bo)
		if got := jpegOrientation(data); got != 6 {
			t.Fatalf("%v: orientation = %d", bo, got)
		}
		// The saturated red/blue edge is hard for lossy WebP (chroma
		// subsampling), so the default PSNR floor would reject it; this test
		// is about orientation only.
		p := policy.Default()
		p.Images.MinimumPSNR, p.Images.MinimumSSIM = 0, 0
		out, err := newOpt(t, 0).Optimize(context.Background(), bytes.NewReader(data), p)
		if err != nil {
			t.Fatal(err)
		}
		img, err := webp.Decode(bytes.NewReader(out.Data))
		if err != nil {
			t.Fatalf("result = %+v, %v", out.Result, err)
		}
		if b := img.Bounds(); b.Dx() != 40 || b.Dy() != 80 {
			t.Fatalf("oriented size = %v, want 40x80", b)
		}
		tr, _, tb, _ := img.At(20, 10).RGBA()
		br, _, bb, _ := img.At(20, 70).RGBA()
		if tr>>8 < 150 || tb>>8 > 100 || bb>>8 < 150 || br>>8 > 100 {
			t.Errorf("%v: top rgb(%d,_,%d) bottom rgb(%d,_,%d); want red on top, blue below", bo, tr>>8, tb>>8, br>>8, bb>>8)
		}
	}
}

func TestOrientAllEight(t *testing.T) {
	// 3x2 image with unique pixel values; check where pixel (0,0) lands.
	src := image.NewRGBA(image.Rect(0, 0, 3, 2))
	for i := range src.Pix {
		src.Pix[i] = byte(i)
	}
	corner := map[int][2]int{1: {0, 0}, 2: {2, 0}, 3: {2, 1}, 4: {0, 1}, 5: {0, 0}, 6: {1, 0}, 7: {1, 2}, 8: {0, 2}}
	for o, xy := range corner {
		d := orient(src, o)
		if got := d.RGBAAt(xy[0], xy[1]); got != src.RGBAAt(0, 0) {
			t.Errorf("orientation %d: (0,0) not at %v", o, xy)
		}
		if o >= 5 && (d.Bounds().Dx() != 2 || d.Bounds().Dy() != 3) {
			t.Errorf("orientation %d must swap axes", o)
		}
	}
}

func TestTransparentPNGToJPEGFlattensOnWhite(t *testing.T) {
	// Fully transparent, but with noisy colour values underneath: PNG stores
	// them (large file); flattening must ignore them and produce white.
	src := image.NewNRGBA(image.Rect(0, 0, 256, 256))
	for i := 0; i < len(src.Pix); i += 4 {
		src.Pix[i], src.Pix[i+1], src.Pix[i+2], src.Pix[i+3] = byte(i*7), byte(i*13), byte(i*31), 0
	}
	var b bytes.Buffer
	_ = png.Encode(&b, src)
	p := policy.Default()
	p.Images.TargetFormat = "jpeg"
	out, err := newOpt(t, 0).Optimize(context.Background(), bytes.NewReader(b.Bytes()), p)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(out.Data))
	if err != nil {
		t.Fatalf("result = %+v: %v", out.Result, err)
	}
	if r, g, bb, _ := img.At(128, 128).RGBA(); r>>8 < 240 || g>>8 < 240 || bb>>8 < 240 {
		t.Errorf("transparent pixel became %d,%d,%d; want white", r>>8, g>>8, bb>>8)
	}
}

func TestRejectsUnsafeOrUnsupportedInput(t *testing.T) {
	ctx := context.Background()
	big := encJPEG(t, photo(200, 200), 80)
	if _, err := newOpt(t, 10_000).Optimize(ctx, bytes.NewReader(big), policy.Default()); !providererr.Is(err, providererr.KindOptimization) ||
		!strings.Contains(err.Error(), "pixel safety limit") {
		t.Errorf("pixel limit: %v", err)
	}

	var g bytes.Buffer
	_ = gif.Encode(&g, image.NewPaletted(image.Rect(0, 0, 4, 4), color.Palette{color.Black, color.White}), nil)
	if _, err := newOpt(t, 0).Optimize(ctx, bytes.NewReader(g.Bytes()), policy.Default()); !providererr.Is(err, providererr.KindOptimization) {
		t.Errorf("gif: %v", err)
	}

	p := policy.Default()
	p.Images.MaxDownloadBytes = 100
	if _, err := newOpt(t, 0).Optimize(ctx, bytes.NewReader(big), p); !providererr.Is(err, providererr.KindOptimization) {
		t.Errorf("input size limit: %v", err)
	}

	if _, err := newOpt(t, 0).Optimize(ctx, strings.NewReader("not an image"), policy.Default()); !providererr.Is(err, providererr.KindOptimization) {
		t.Errorf("garbage: %v", err)
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := newOpt(t, 0).Optimize(cctx, bytes.NewReader(big), policy.Default()); !providererr.Is(err, providererr.KindCancelled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestMetrics(t *testing.T) {
	a := photo(64, 64)
	if s, p := SSIM(a, a), PSNR(a, a); s < 0.9999 || p != maxPSNR {
		t.Errorf("identical: SSIM %.4f PSNR %.1f", s, p)
	}
	noisy := image.NewRGBA(a.Bounds())
	copy(noisy.Pix, a.Pix)
	for i := 0; i < len(noisy.Pix); i += 4 {
		noisy.Pix[i] ^= byte(i % 64)
	}
	if s, p := SSIM(a, noisy), PSNR(a, noisy); s > 0.95 || p > 30 {
		t.Errorf("noisy: SSIM %.4f PSNR %.1f", s, p)
	}
	if SSIM(a, photo(32, 32)) != 0 {
		t.Error("different sizes must not compare")
	}
}

func TestFit(t *testing.T) {
	cases := []struct{ w, h, mw, mh, ew, eh int }{
		{4000, 3000, 1920, 1920, 1920, 1440},
		{3000, 4000, 1920, 1920, 1440, 1920},
		{800, 600, 1920, 1920, 800, 600}, // never upscale
		{5000, 100, 1920, 0, 1920, 38},
		{100, 5000, 0, 1000, 20, 1000},
	}
	for _, c := range cases {
		if w, h := fit(c.w, c.h, c.mw, c.mh); w != c.ew || h != c.eh {
			t.Errorf("fit(%d,%d,%d,%d) = %d,%d want %d,%d", c.w, c.h, c.mw, c.mh, w, h, c.ew, c.eh)
		}
	}
}
