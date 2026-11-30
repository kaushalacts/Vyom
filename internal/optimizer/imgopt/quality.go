package imgopt

import (
	"image"
	"math"
)

// Quality metrics compare a candidate against the reference it was encoded
// from, at the candidate's resolution: resizing is a policy decision, not a
// quality loss, so the reference is the original already scaled to the output
// size. Both images are flattened onto white first, so transparent regions
// compare by what a viewer sees.

// maxPSNR caps PSNR for identical images, where it is infinite.
const maxPSNR = 100.0

// planes holds an image as float32 planes on a white background.
type planes struct {
	w, h    int
	r, g, b []float32
	y       []float32 // BT.601 luma
}

func toPlanes(img image.Image) planes {
	rgba := toRGBA(img) // premultiplied 8-bit, packed
	w, h := rgba.Bounds().Dx(), rgba.Bounds().Dy()
	p := planes{w: w, h: h, r: make([]float32, w*h), g: make([]float32, w*h), b: make([]float32, w*h), y: make([]float32, w*h)}
	for i := 0; i < w*h; i++ {
		px := rgba.Pix[4*i : 4*i+4]
		bg := float32(255 - px[3]) // white showing through
		rf, gf, bf := float32(px[0])+bg, float32(px[1])+bg, float32(px[2])+bg
		p.r[i], p.g[i], p.b[i] = rf, gf, bf
		p.y[i] = 0.299*rf + 0.587*gf + 0.114*bf
	}
	return p
}

// PSNR is the peak signal-to-noise ratio over RGB, in dB. Higher is better;
// above ~40 dB differences are generally invisible.
func PSNR(ref, cand image.Image) float64 {
	a, b := toPlanes(ref), toPlanes(cand)
	if a.w != b.w || a.h != b.h || a.w == 0 {
		return 0
	}
	var sum float64
	for i := range a.r {
		dr, dg, db := float64(a.r[i]-b.r[i]), float64(a.g[i]-b.g[i]), float64(a.b[i]-b.b[i])
		sum += dr*dr + dg*dg + db*db
	}
	mse := sum / float64(3*len(a.r))
	if mse == 0 {
		return maxPSNR
	}
	return math.Min(maxPSNR, 10*math.Log10(255*255/mse))
}

// SSIM is the mean structural similarity of the luma channel (Wang et al.,
// 2004) over 8x8 windows with a stride of 4. 1.0 means identical; the default
// policy requires 0.95.
func SSIM(ref, cand image.Image) float64 {
	a, b := toPlanes(ref), toPlanes(cand)
	if a.w != b.w || a.h != b.h || a.w == 0 {
		return 0
	}
	return ssimLuma(a.y, b.y, a.w, a.h)
}

func ssimLuma(x, y []float32, w, h int) float64 {
	const (
		win    = 8
		stride = 4
		c1     = (0.01 * 255) * (0.01 * 255)
		c2     = (0.03 * 255) * (0.03 * 255)
	)
	ww, wh := win, win
	if w < win {
		ww = w
	}
	if h < win {
		wh = h
	}
	n := float64(ww * wh)
	var total float64
	var count int
	for oy := 0; oy+wh <= h; oy += stride {
		for ox := 0; ox+ww <= w; ox += stride {
			var sx, sy, sxx, syy, sxy float64
			for j := 0; j < wh; j++ {
				row := (oy+j)*w + ox
				for i := 0; i < ww; i++ {
					xv, yv := float64(x[row+i]), float64(y[row+i])
					sx += xv
					sy += yv
					sxx += xv * xv
					syy += yv * yv
					sxy += xv * yv
				}
			}
			mx, my := sx/n, sy/n
			vx := sxx/n - mx*mx
			vy := syy/n - my*my
			cov := sxy/n - mx*my
			total += ((2*mx*my + c1) * (2*cov + c2)) / ((mx*mx + my*my + c1) * (vx + vy + c2))
			count++
		}
		if oy+wh == h {
			break
		}
	}
	if count == 0 {
		return 0
	}
	return total / float64(count)
}
