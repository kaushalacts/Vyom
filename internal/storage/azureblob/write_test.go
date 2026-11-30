package azureblob

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
)

func TestPutCreatesOnlyAndDeleteIsConditional(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer(t)
	f.put("img/a.jpg", fakeBlob{data: []byte("original"), contentType: "image/jpeg"})
	p := newSharedKeyProvider(t, f, nil)

	data := []byte("optimized-webp-bytes")
	m, err := p.Put(ctx, "img/a.webp", bytes.NewReader(data), int64(len(data)), storage.PutOptions{
		ContentType: "image/webp", CacheControl: "public, max-age=31536000",
		Metadata: map[string]string{"vyom_source_key": "img/a.jpg", "vyom_job": "opt_1"},
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	stored, ok := f.get("img/a.webp")
	if !ok || string(stored.data) != string(data) || stored.contentType != "image/webp" ||
		stored.metadata["vyom_source_key"] != "img/a.jpg" {
		t.Fatalf("stored = %+v", stored)
	}
	if m.ETag != stored.etag || m.SizeBytes != int64(len(data)) || !strings.HasSuffix(m.URL, "/media/img/a.webp") {
		t.Errorf("metadata = %+v (etag want %s)", m, stored.etag)
	}

	// The original must never be replaced.
	_, err = p.Put(ctx, "img/a.jpg", bytes.NewReader(data), int64(len(data)), storage.PutOptions{ContentType: "image/jpeg"})
	if !providererr.Is(err, providererr.KindConflict) {
		t.Fatalf("overwrite attempt: err = %v, want conflict", err)
	}
	if orig, _ := f.get("img/a.jpg"); string(orig.data) != "original" {
		t.Fatal("original was modified")
	}

	// Declared size must match the data.
	if _, err := p.Put(ctx, "img/b.webp", bytes.NewReader(data), 3, storage.PutOptions{}); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("size mismatch: %v", err)
	}
	if _, err := p.Put(ctx, "img/b.webp", bytes.NewReader(data), int64(len(data)), storage.PutOptions{Metadata: map[string]string{"bad-name": "x"}}); err == nil {
		t.Error("invalid metadata name accepted")
	}

	// A copy changed after Vyom wrote it is left alone.
	if err := p.DeleteIfMatch(ctx, "img/a.webp", "0x8DSTALE"); !providererr.Is(err, providererr.KindConflict) {
		t.Fatalf("stale etag: err = %v, want conflict", err)
	}
	if _, ok := f.get("img/a.webp"); !ok {
		t.Fatal("blob deleted despite etag mismatch")
	}
	if err := p.DeleteIfMatch(ctx, "img/a.webp", ""); !providererr.Is(err, providererr.KindConfiguration) {
		t.Fatalf("empty etag must be refused: %v", err)
	}
	if err := p.DeleteIfMatch(ctx, "img/a.webp", m.ETag); err != nil {
		t.Fatalf("DeleteIfMatch: %v", err)
	}
	if _, ok := f.get("img/a.webp"); ok {
		t.Fatal("blob not deleted")
	}
	if err := p.DeleteIfMatch(ctx, "img/a.webp", m.ETag); !providererr.Is(err, providererr.KindNotFound) {
		t.Errorf("second delete: err = %v, want not_found", err)
	}
}
