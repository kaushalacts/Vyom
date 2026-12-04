package s3store

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
)

func TestPutCreatesOnlyAndDeleteIsConditional(t *testing.T) {
	p, f := newTestProvider(t, nil, func(f *fakeS3) { f.add("img/a.jpg", []byte("original"), "STANDARD") })
	ctx := context.Background()
	data := []byte("webp-bytes")
	opts := storage.PutOptions{ContentType: "image/webp", CacheControl: "max-age=60",
		Metadata: map[string]string{"vyom_source_etag": "abc"}}

	m, err := p.Put(ctx, "img/a.webp", bytes.NewReader(data), int64(len(data)), opts)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if m.ETag != etagOf(data) || m.SizeBytes != int64(len(data)) || m.Key != "img/a.webp" {
		t.Fatalf("meta = %+v", m)
	}
	got := f.objects["img/a.webp"]
	if got.contentType != "image/webp" || got.metadata["vyom_source_etag"] != "abc" {
		t.Fatalf("stored = %+v", got)
	}
	// The returned ETag must match what a later listing or HEAD reports,
	// because rollback and calibration compare them.
	head, err := p.GetMetadata(ctx, "img/a.webp")
	if err != nil || head.ETag != m.ETag {
		t.Fatalf("HEAD ETag %q vs PUT ETag %q (%v)", head.ETag, m.ETag, err)
	}

	// Never overwrite: neither the new copy nor the original.
	for _, key := range []string{"img/a.webp", "img/a.jpg"} {
		_, err = p.Put(ctx, key, bytes.NewReader(data), int64(len(data)), opts)
		if !providererr.Is(err, providererr.KindConflict) {
			t.Fatalf("overwrite %s: err = %v, want conflict", key, err)
		}
	}
	if string(f.objects["img/a.jpg"].data) != "original" {
		t.Fatal("original was replaced")
	}

	// A changed copy is kept.
	if err := p.DeleteIfMatch(ctx, "img/a.webp", "not-the-etag"); !providererr.Is(err, providererr.KindConflict) {
		t.Fatalf("stale etag: err = %v, want conflict", err)
	}
	if _, ok := f.objects["img/a.webp"]; !ok {
		t.Fatal("changed copy was deleted")
	}
	if err := p.DeleteIfMatch(ctx, "img/a.webp", ""); !providererr.Is(err, providererr.KindConfiguration) {
		t.Fatalf("empty etag: err = %v", err)
	}

	// Quoted or not, the right ETag deletes it, and the DELETE is conditional.
	if err := p.DeleteIfMatch(ctx, "img/a.webp", `"`+m.ETag+`"`); err != nil {
		t.Fatalf("DeleteIfMatch: %v", err)
	}
	if _, ok := f.objects["img/a.webp"]; ok {
		t.Fatal("copy not deleted")
	}
	if err := p.DeleteIfMatch(ctx, "img/a.webp", m.ETag); !providererr.Is(err, providererr.KindNotFound) {
		t.Fatalf("second delete: err = %v, want not_found", err)
	}
}

func TestWritesSendServiceSideConditions(t *testing.T) {
	// The HEAD checks alone leave a race; the service must enforce too.
	p, f := newTestProvider(t, nil, nil)
	ctx := context.Background()
	m, err := p.Put(ctx, "a.webp", strings.NewReader("x"), 1, storage.PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteIfMatch(ctx, "a.webp", m.ETag); err != nil {
		t.Fatal(err)
	}
	want := []string{"PUT If-None-Match=*", `DELETE If-Match="` + m.ETag + `"`}
	if strings.Join(f.conditions, "|") != strings.Join(want, "|") {
		t.Fatalf("conditions = %q, want %q", f.conditions, want)
	}

	// Overwrite, which Vyom never sets, sends no condition and skips the HEAD.
	f.conditions = nil
	if _, err := p.Put(ctx, "b.webp", strings.NewReader("x"), 1, storage.PutOptions{Overwrite: true}); err != nil {
		t.Fatal(err)
	}
	if len(f.conditions) != 0 {
		t.Fatalf("overwrite sent %q", f.conditions)
	}
}

func TestPutWhenServiceIgnoresIfNoneMatch(t *testing.T) {
	p, f := newTestProvider(t, nil, func(f *fakeS3) {
		f.ignoreIfNoneMatch = true
		f.add("a.webp", []byte("existing"), "STANDARD")
	})
	_, err := p.Put(context.Background(), "a.webp", strings.NewReader("new"), 3, storage.PutOptions{})
	if !providererr.Is(err, providererr.KindConflict) {
		t.Fatalf("err = %v, want conflict from the HEAD check", err)
	}
	if string(f.objects["a.webp"].data) != "existing" {
		t.Fatal("object replaced")
	}
}

func TestDeleteFallsBackWhenConditionalDeleteUnsupported(t *testing.T) {
	p, f := newTestProvider(t, nil, func(f *fakeS3) {
		f.noConditionalDelete = true
		f.add("a.webp", []byte("copy"), "STANDARD")
	})
	ctx := context.Background()
	if err := p.DeleteIfMatch(ctx, "a.webp", "wrong"); !providererr.Is(err, providererr.KindConflict) {
		t.Fatalf("stale etag: err = %v", err)
	}
	if err := p.DeleteIfMatch(ctx, "a.webp", etagOf([]byte("copy"))); err != nil {
		t.Fatalf("DeleteIfMatch: %v", err)
	}
	if _, ok := f.objects["a.webp"]; ok {
		t.Fatal("not deleted")
	}
}

func TestPutValidation(t *testing.T) {
	p, _ := newTestProvider(t, nil, nil)
	ctx := context.Background()
	if _, err := p.Put(ctx, "a", strings.NewReader("abc"), 5, storage.PutOptions{}); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("short body: %v", err)
	}
	if _, err := p.Put(ctx, "a", strings.NewReader("abc"), 3, storage.PutOptions{Metadata: map[string]string{"bad-name": "x"}}); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("metadata name: %v", err)
	}
	if _, err := p.Put(ctx, "a", strings.NewReader(""), maxPutBytes+1, storage.PutOptions{}); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("oversize: %v", err)
	}
}
