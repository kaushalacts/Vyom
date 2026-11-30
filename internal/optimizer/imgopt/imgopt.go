// Package imgopt is Vyom's pure-Go image optimizer.
//
// It decodes JPEG, PNG and WebP, applies the JPEG EXIF orientation, resizes to
// the policy's dimension caps (never upscaling), and encodes to the policy's
// target format. WebP encoding uses libwebp transpiled to Go
// (github.com/gen2brain/webp), so builds need no cgo; with the build tag
// `nodynamic` it never loads a system libwebp either.
//
// Every candidate is decoded again and compared with the reference at the
// output size (SSIM on luma, PSNR on RGB). A candidate is rejected, with its
// metrics, when it misses the policy's quality floor or does not save enough.
// Metadata (EXIF, ICC profiles) is not carried over.
package imgopt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"strings"
	"time"

	"github.com/gen2brain/webp"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // register the WebP decoder for image.Decode

	"github.com/kaushalacts/vyom/internal/optimizer"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

// Name identifies this optimizer in manifests.
const Name = "go-image"

const (
	defaultQuality  = 80
	defaultMaxInput = 100 << 20
	webpMethod      = 4 // libwebp speed/size trade-off (0 fast .. 6 small)
)

// Optimizer implements optimizer.Optimizer.
type Optimizer struct {
	maxPixels int64
}

var (
	_ optimizer.Optimizer    = (*Optimizer)(nil)
	_ optimizer.Capabilities = (*Optimizer)(nil)
)

// New returns an optimizer. It matches optimizer.Factory.
func New(_ context.Context, opts optimizer.Options) (optimizer.Optimizer, error) {
	o := &Optimizer{maxPixels: opts.MaxPixels}
	if o.maxPixels <= 0 {
		o.maxPixels = optimizer.DefaultMaxPixels
	}
	return o, nil
}

// Name implements optimizer.Optimizer.
func (o *Optimizer) Name() string { return Name }

// Close implements io.Closer.
func (o *Optimizer) Close() error { return nil }

// Supports implements optimizer.Capabilities.
func (o *Optimizer) Supports(f models.MediaFormat) bool {
	return f == models.FormatJPEG || f == models.FormatPNG || f == models.FormatWebP
}

// Encodes implements optimizer.Capabilities.
func (o *Optimizer) Encodes(f models.MediaFormat) bool { return o.Supports(f) }

// Metrics implements optimizer.Capabilities.
func (o *Optimizer) Metrics() []optimizer.Metric {
	return []optimizer.Metric{optimizer.MetricSSIM, optimizer.MetricPSNR}
}

// Analyze runs the full optimization and returns only the result.
func (o *Optimizer) Analyze(ctx context.Context, input io.Reader, p optimizer.Policy) (*models.OptimizationResult, error) {
	out, err := o.Optimize(ctx, input, p)
	if err != nil {
		return nil, err
	}
	return &out.Result, nil
}

// Optimize encodes a candidate and measures it. A rejected candidate is not an
// error: Result.Rejected is set with the reason and Data is nil.
func (o *Optimizer) Optimize(ctx context.Context, input io.Reader, p optimizer.Policy) (*models.OptimizedAsset, error) {
	start := time.Now()
	img := p.Images
	fail := func(format string, args ...any) error {
		return providererr.New(providererr.KindOptimization, Name, "Optimize", nil,
			providererr.WithMessage(fmt.Sprintf(format, args...)))
	}

	maxInput := img.MaxDownloadBytes
	if maxInput <= 0 {
		maxInput = defaultMaxInput
	}
	data, err := io.ReadAll(io.LimitReader(input, maxInput+1))
	if err != nil {
		return nil, providererr.Wrap(err, Name, "Optimize:read", providererr.KindUnavailable)
	}
	if int64(len(data)) > maxInput {
		return nil, fail("input is larger than max_download_bytes (%d)", maxInput)
	}

	// Check dimensions before decoding: a small file can declare a huge image.
	cfg, srcFormat, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fail("not a decodable JPEG, PNG or WebP image: %v", err)
	}
	if int64(cfg.Width)*int64(cfg.Height) > o.maxPixels {
		return nil, fail("image is %dx%d, above the %d pixel safety limit", cfg.Width, cfg.Height, o.maxPixels)
	}
	srcFmt := models.MediaFromContentType(srcFormat)
	if !o.Supports(srcFmt) {
		return nil, fail("format %q is not supported", srcFormat)
	}
	target := models.MediaFromContentType(img.TargetFormat)
	if img.TargetFormat == "" {
		target = srcFmt
	}
	if !o.Encodes(target) {
		return nil, fail("target format %q is not supported", img.TargetFormat)
	}
	if err := ctx.Err(); err != nil {
		return nil, providererr.Wrap(err, Name, "Optimize", providererr.KindCancelled)
	}

	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fail("decode failed: %v", err)
	}
	src := toRGBA(decoded)
	if srcFmt == models.FormatJPEG {
		src = orient(src, jpegOrientation(data))
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()

	tw, th := fit(w, h, img.MaxWidth, img.MaxHeight)
	ref := src
	if tw != w || th != h {
		ref = image.NewRGBA(image.Rect(0, 0, tw, th))
		xdraw.CatmullRom.Scale(ref, ref.Bounds(), src, src.Bounds(), xdraw.Src, nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, providererr.Wrap(err, Name, "Optimize", providererr.KindCancelled)
	}

	quality := img.Quality
	if quality <= 0 || quality > 100 {
		quality = defaultQuality
	}
	var enc bytes.Buffer
	switch target {
	case models.FormatWebP:
		err = webp.Encode(&enc, ref, webp.Options{Quality: quality, Method: webpMethod})
	case models.FormatJPEG:
		err = jpeg.Encode(&enc, flattenOnWhite(ref), &jpeg.Options{Quality: quality})
	case models.FormatPNG:
		err = (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&enc, ref)
	}
	if err != nil {
		return nil, fail("encode to %s failed: %v", target, err)
	}

	candidate, _, err := image.Decode(bytes.NewReader(enc.Bytes()))
	if err != nil {
		return nil, fail("encoded %s does not decode: %v", target, err)
	}

	res := models.OptimizationResult{
		OriginalSize:    int64(len(data)),
		OptimizedSize:   int64(enc.Len()),
		OriginalFormat:  string(srcFmt),
		OptimizedFormat: string(target),
		SSIM:            SSIM(ref, candidate),
		PSNR:            PSNR(ref, candidate),
		Width:           w,
		Height:          h,
		EncodedWidth:    tw,
		EncodedHeight:   th,
		Quality:         quality,
		OriginalHash:    sha256Hex(data),
		OptimizedHash:   sha256Hex(enc.Bytes()),
	}
	if res.OriginalSize > 0 {
		res.ReductionPercent = 100 * float64(res.OriginalSize-res.OptimizedSize) / float64(res.OriginalSize)
	}
	res.Rejected, res.Reason = gate(res, img)
	res.DurationMS = time.Since(start).Milliseconds()

	out := &models.OptimizedAsset{ContentType: "image/" + string(target), Result: res}
	if !res.Rejected {
		out.Data = enc.Bytes()
	}
	return out, nil
}

// gate applies the policy's acceptance rules to a measured candidate.
func gate(r models.OptimizationResult, img models.ImagePolicy) (bool, string) {
	minReduction := img.MinReductionPercent
	if minReduction <= 0 {
		minReduction = models.MinMeaningfulReductionPercent
	}
	var reasons []string
	if img.MinimumSSIM > 0 && r.SSIM < img.MinimumSSIM {
		reasons = append(reasons, fmt.Sprintf("SSIM %.4f below minimum %.4f", r.SSIM, img.MinimumSSIM))
	}
	if img.MinimumPSNR > 0 && r.PSNR < img.MinimumPSNR {
		reasons = append(reasons, fmt.Sprintf("PSNR %.1f dB below minimum %.1f dB", r.PSNR, img.MinimumPSNR))
	}
	if r.ReductionPercent < minReduction {
		reasons = append(reasons, fmt.Sprintf("size reduction %.1f%% below minimum %.1f%%", r.ReductionPercent, minReduction))
	}
	if img.MaxBytes > 0 && r.OptimizedSize > img.MaxBytes {
		reasons = append(reasons, fmt.Sprintf("optimized size %d still above max_bytes %d", r.OptimizedSize, img.MaxBytes))
	}
	if len(reasons) == 0 {
		return false, ""
	}
	return true, strings.Join(reasons, "; ")
}

// fit scales (w, h) down to fit within the caps, preserving aspect ratio.
// A zero cap is unbounded. Images are never enlarged.
func fit(w, h, maxW, maxH int) (int, int) {
	scale := 1.0
	if maxW > 0 && w > maxW {
		scale = float64(maxW) / float64(w)
	}
	if maxH > 0 && float64(h)*scale > float64(maxH) {
		scale = float64(maxH) / float64(h)
	}
	if scale >= 1 {
		return w, h
	}
	nw, nh := int(float64(w)*scale+0.5), int(float64(h)*scale+0.5)
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	return nw, nh
}

// flattenOnWhite composites transparency onto white; JPEG has no alpha and
// the encoder would otherwise render transparent pixels black.
func flattenOnWhite(src *image.RGBA) *image.RGBA {
	opaque := true
	for i := 3; i < len(src.Pix); i += 4 {
		if src.Pix[i] != 0xff {
			opaque = false
			break
		}
	}
	if opaque {
		return src
	}
	out := image.NewRGBA(src.Bounds())
	for i := 0; i < len(src.Pix); i += 4 {
		bg := 255 - src.Pix[i+3]
		out.Pix[i], out.Pix[i+1], out.Pix[i+2], out.Pix[i+3] = src.Pix[i]+bg, src.Pix[i+1]+bg, src.Pix[i+2]+bg, 255
	}
	return out
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
