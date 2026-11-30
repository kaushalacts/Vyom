// Package probe reads image dimensions from the first bytes of stored objects.
//
// Projected savings depend on pixel dimensions: a policy that caps width at
// 1920 px removes most of a 4000 px image. Dimensions live in the image header,
// so a ranged read of the first 64 KiB is usually enough, and it costs a tiny
// fraction of downloading the object. Only the assets that carry most of the
// traffic are probed.
package probe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // register decoders for image.DecodeConfig
	_ "image/png"
	"io"
	"sort"
	"sync"

	_ "golang.org/x/image/webp"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

// Options bounds a probe run.
type Options struct {
	// Coverage stops probing once the probed assets account for this share
	// of delivered bytes (0-1). Default 0.99.
	Coverage float64
	// MaxAssets caps how many assets are probed. Default 5000.
	MaxAssets int
	// Concurrency is the number of parallel reads. Default 8.
	Concurrency int
	// HeadBytes is the first read size. Default 64 KiB; JPEGs with large
	// EXIF or ICC blocks are retried once with RetryBytes (default 1 MiB).
	HeadBytes  int64
	RetryBytes int64
}

func (o Options) withDefaults() Options {
	if o.Coverage <= 0 || o.Coverage > 1 {
		o.Coverage = 0.99
	}
	if o.MaxAssets <= 0 {
		o.MaxAssets = 5000
	}
	if o.Concurrency <= 0 {
		o.Concurrency = 8
	}
	if o.HeadBytes <= 0 {
		o.HeadBytes = 64 << 10
	}
	if o.RetryBytes <= o.HeadBytes {
		o.RetryBytes = 1 << 20
	}
	return o
}

// Stats reports what a run did.
type Stats struct {
	Candidates int   `json:"candidates"`
	Probed     int   `json:"probed"`
	Failed     int   `json:"failed"`
	BytesRead  int64 `json:"bytes_read"`
	// FirstError is a sample failure message, for scan warnings.
	FirstError string `json:"first_error,omitempty"`
}

// probeable formats have a header decoder registered above.
var probeable = map[string]bool{"jpeg": true, "png": true, "webp": true}

// Dimensions fills Width and Height on assets that lack them, reading from
// the storage provider named by each asset's StorageProvider. Assets are
// visited by descending BytesDelivered. Per-asset failures are counted, not
// returned; only cancellation stops the run early.
func Dimensions(ctx context.Context, assets []models.Asset, providers map[string]storage.Provider, opts Options) (Stats, error) {
	opts = opts.withDefaults()

	var total int64
	idx := make([]int, 0, len(assets))
	for i, a := range assets {
		total += a.BytesDelivered
		if (a.Width <= 0 || a.Height <= 0) && probeable[a.Format] && providers[a.StorageProvider] != nil {
			idx = append(idx, i)
		}
	}
	sort.SliceStable(idx, func(x, y int) bool { return assets[idx[x]].BytesDelivered > assets[idx[y]].BytesDelivered })

	// Stop once the chosen assets cover the target share of all traffic.
	var covered int64
	chosen := idx[:0:0]
	for _, i := range idx {
		if len(chosen) >= opts.MaxAssets || (total > 0 && float64(covered) >= opts.Coverage*float64(total)) {
			break
		}
		chosen = append(chosen, i)
		covered += assets[i].BytesDelivered
	}

	st := Stats{Candidates: len(chosen)}
	var mu sync.Mutex
	work := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < opts.Concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				a := assets[i]
				width, height, n, err := readDimensions(ctx, providers[a.StorageProvider], a, opts)
				mu.Lock()
				st.BytesRead += n
				if err != nil {
					st.Failed++
					if st.FirstError == "" {
						st.FirstError = fmt.Sprintf("%s: %s", a.StorageKey, providererr.Summarize(err).Message)
					}
				} else {
					st.Probed++
					// Each worker writes a distinct index; the mutex also
					// orders these writes before the caller reads them.
					assets[i].Width, assets[i].Height = width, height
				}
				mu.Unlock()
			}
		}()
	}
	var err error
feed:
	for _, i := range chosen {
		// select picks randomly among ready cases, so check first: a
		// cancelled run must not start new reads.
		if ctx.Err() != nil {
			err = providererr.Wrap(ctx.Err(), "probe", "Dimensions", providererr.KindCancelled)
			break
		}
		select {
		case work <- i:
		case <-ctx.Done():
			err = providererr.Wrap(ctx.Err(), "probe", "Dimensions", providererr.KindCancelled)
			break feed
		}
	}
	close(work)
	wg.Wait()
	return st, err
}

// readDimensions decodes the image header from a ranged read, retrying once
// with a larger read when the header did not fit.
func readDimensions(ctx context.Context, sp storage.Provider, a models.Asset, opts Options) (w, h int, read int64, err error) {
	for _, n := range []int64{opts.HeadBytes, opts.RetryBytes} {
		if a.SizeBytes > 0 && n > a.SizeBytes {
			n = a.SizeBytes
		}
		data, rerr := readHead(ctx, sp, a.StorageKey, n)
		read += int64(len(data))
		if rerr != nil {
			return 0, 0, read, rerr
		}
		cfg, _, derr := image.DecodeConfig(bytes.NewReader(data))
		if derr == nil && cfg.Width > 0 && cfg.Height > 0 {
			return cfg.Width, cfg.Height, read, nil
		}
		err = derr
		truncated := errors.Is(derr, io.ErrUnexpectedEOF) || errors.Is(derr, io.EOF)
		if !truncated || int64(len(data)) < n || (a.SizeBytes > 0 && n >= a.SizeBytes) {
			break // a real decode error, or the whole object was read
		}
	}
	if err == nil {
		err = errors.New("no dimensions in header")
	}
	return 0, 0, read, providererr.New(providererr.KindMalformedResponse, "probe", "Dimensions", err,
		providererr.WithMessage("could not read image header: "+err.Error()))
}

func readHead(ctx context.Context, sp storage.Provider, key string, n int64) ([]byte, error) {
	rc, err := sp.Download(ctx, key, storage.DownloadOptions{Offset: 0, Length: n, MaxDownloadSize: n})
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, n))
}
