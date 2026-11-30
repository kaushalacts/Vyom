package probe

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

// memStore is an in-memory storage.Provider with ranged downloads.
type memStore struct {
	objs      map[string][]byte
	downloads atomic.Int64
}

func (m *memStore) Name() string { return "mem" }
func (m *memStore) Close() error { return nil }
func (m *memStore) ListObjects(context.Context) ([]models.ObjectMetadata, error) {
	return nil, nil
}
func (m *memStore) GetMetadata(context.Context, string) (*models.ObjectMetadata, error) {
	return nil, nil
}
func (m *memStore) Download(_ context.Context, key string, o storage.DownloadOptions) (io.ReadCloser, error) {
	m.downloads.Add(1)
	b, ok := m.objs[key]
	if !ok {
		return nil, providererr.NotFound("mem", "Download", key)
	}
	if o.Offset > int64(len(b)) {
		o.Offset = int64(len(b))
	}
	end := int64(len(b))
	if o.Length > 0 && o.Offset+o.Length < end {
		end = o.Offset + o.Length
	}
	return io.NopCloser(bytes.NewReader(b[o.Offset:end])), nil
}

func encodeJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		img.Set(x, x%h, color.RGBA{R: uint8(x), A: 255})
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encodePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// webpHeader builds a lossless (VP8L) WebP header, which is all
// image.DecodeConfig reads.
func webpHeader(w, h int) []byte {
	bits := uint32(w-1) | uint32(h-1)<<14
	payload := append([]byte{0x2f}, 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(payload[1:], bits)
	payload = append(payload, make([]byte, 64)...)
	chunk := append([]byte("VP8L"), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(chunk[4:], uint32(len(payload)))
	chunk = append(chunk, payload...)
	out := append([]byte("RIFF"), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(out[4:], uint32(4+len(chunk)))
	out = append(out, []byte("WEBP")...)
	return append(out, chunk...)
}

// withBigEXIF inserts ~120 KiB of APP1 segments after the JPEG SOI marker,
// pushing the frame header past the first 64 KiB read.
func withBigEXIF(j []byte) []byte {
	out := []byte{0xFF, 0xD8}
	for i := 0; i < 2; i++ {
		seg := make([]byte, 60000)
		out = append(out, 0xFF, 0xE1, byte((len(seg)+2)>>8), byte((len(seg)+2)&0xFF))
		out = append(out, seg...)
	}
	return append(out, j[2:]...)
}

func a(key, format string, size, delivered int64) models.Asset {
	return models.Asset{StorageKey: key, Format: format, SizeBytes: size, BytesDelivered: delivered, StorageProvider: "s"}
}

func TestDimensionsAllFormats(t *testing.T) {
	jpg := encodeJPEG(t, 640, 480)
	big := withBigEXIF(encodeJPEG(t, 1200, 800))
	st := &memStore{objs: map[string][]byte{
		"a.jpg": jpg, "b.png": encodePNG(t, 300, 200), "c.webp": webpHeader(4000, 2250),
		"exif.jpg": big, "bad.jpg": []byte("not an image at all"), "anim.gif": []byte("GIF89a"),
	}}
	assets := []models.Asset{
		a("a.jpg", "jpeg", int64(len(jpg)), 50),
		a("b.png", "png", 0, 40), // unknown size: probe still reads the head
		a("c.webp", "webp", 1_000_000, 30),
		a("exif.jpg", "jpeg", int64(len(big)), 20),
		a("bad.jpg", "jpeg", 19, 10),
		a("anim.gif", "gif", 6, 5),
		{StorageKey: "known.jpg", Format: "jpeg", Width: 10, Height: 10, BytesDelivered: 100, StorageProvider: "s"},
		{StorageKey: "orphan.jpg", Format: "jpeg", BytesDelivered: 1, StorageProvider: "missing"},
	}
	stats, err := Dimensions(context.Background(), assets, map[string]storage.Provider{"s": st}, Options{Coverage: 1, Concurrency: 3})
	if err != nil {
		t.Fatalf("Dimensions: %v", err)
	}
	want := map[string][2]int{"a.jpg": {640, 480}, "b.png": {300, 200}, "c.webp": {4000, 2250}, "exif.jpg": {1200, 800}, "known.jpg": {10, 10}}
	for _, as := range assets {
		if wh, ok := want[as.StorageKey]; ok && (as.Width != wh[0] || as.Height != wh[1]) {
			t.Errorf("%s = %dx%d, want %dx%d", as.StorageKey, as.Width, as.Height, wh[0], wh[1])
		}
	}
	if stats.Candidates != 5 || stats.Probed != 4 || stats.Failed != 1 {
		t.Errorf("stats = %+v (gif, known and orphan must be skipped)", stats)
	}
	if !strings.Contains(stats.FirstError, "bad.jpg") {
		t.Errorf("first error = %q", stats.FirstError)
	}
	// The big-EXIF JPEG needed the retry; everything else one read.
	if n := st.downloads.Load(); n != 6 {
		t.Errorf("downloads = %d, want 6 (5 assets + 1 retry)", n)
	}
	if stats.BytesRead > int64(len(jpg))+(1<<20)+64<<10+1000 {
		t.Errorf("read %d bytes; probing must not download whole objects", stats.BytesRead)
	}
}

func TestCoverageStopsEarly(t *testing.T) {
	jpg := encodeJPEG(t, 32, 32)
	st := &memStore{objs: map[string][]byte{"top.jpg": jpg, "mid.jpg": jpg, "tail.jpg": jpg}}
	assets := []models.Asset{
		a("tail.jpg", "jpeg", int64(len(jpg)), 1),
		a("top.jpg", "jpeg", int64(len(jpg)), 90),
		a("mid.jpg", "jpeg", int64(len(jpg)), 9),
	}
	stats, _ := Dimensions(context.Background(), assets, map[string]storage.Provider{"s": st}, Options{Coverage: 0.9})
	if stats.Probed != 1 || assets[1].Width != 32 || assets[0].Width != 0 {
		t.Fatalf("coverage 0.9 should probe only the top asset: %+v %+v", stats, assets)
	}
	stats, _ = Dimensions(context.Background(), assets, map[string]storage.Provider{"s": st}, Options{Coverage: 1, MaxAssets: 1})
	if stats.Probed != 1 || assets[2].Width != 32 {
		t.Fatalf("MaxAssets 1 should probe the next largest only: %+v", stats)
	}
}

func TestCancelled(t *testing.T) {
	jpg := encodeJPEG(t, 8, 8)
	st := &memStore{objs: map[string][]byte{"a.jpg": jpg}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Dimensions(ctx, []models.Asset{a("a.jpg", "jpeg", 10, 1)}, map[string]storage.Provider{"s": st}, Options{})
	if !providererr.Is(err, providererr.KindCancelled) {
		t.Fatalf("err = %v, want cancelled", err)
	}
}
