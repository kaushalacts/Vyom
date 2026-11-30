package azureblob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/internal/transport"
	"github.com/kaushalacts/vyom/pkg/models"
)

// testAccountKey is base64 for a dummy key; the fake server does not verify
// signatures, it only checks that a SharedKey header was sent.
const testAccountKey = "ZmFrZS1hY2NvdW50LWtleS1mb3ItdGVzdHMtb25seQ=="

type mapResolver map[string]string

func (m mapResolver) Lookup(name string) (string, bool) { v, ok := m[name]; return v, ok }

func config(f *fakeServer, opts map[string]string, creds models.SecretRefs) models.ProviderConfig {
	o := map[string]string{
		OptAccount:   f.account,
		OptContainer: f.container,
		OptEndpoint:  f.endpoint(),
	}
	for k, v := range opts {
		o[k] = v
	}
	return models.ProviderConfig{
		Kind: models.KindStorage, Type: models.ProviderAzureBlob, Name: "test",
		Options: o, Credentials: creds,
	}
}

func newSharedKeyProvider(t *testing.T, f *fakeServer, opts map[string]string) *Provider {
	t.Helper()
	p, err := New(context.Background(), storage.FactoryOptions{
		Config:     config(f, opts, models.SecretRefs{AccountKeyEnv: "TEST_AZ_KEY"}),
		Resolver:   mapResolver{"TEST_AZ_KEY": testAccountKey},
		HTTPClient: transport.NewClient(transport.ClientOptions{}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*Provider)
}

func seed(f *fakeServer) {
	f.put("img/a.jpg", fakeBlob{data: bytes.Repeat([]byte("a"), 700), contentType: "image/jpeg", tier: "Hot"})
	f.put("img/b.png", fakeBlob{data: bytes.Repeat([]byte("b"), 300), contentType: "image/png", tier: "Cool"})
	f.put("img/sub dir/c.webp", fakeBlob{data: []byte("ccc"), contentType: "image/webp"})
	f.put("img/folder", fakeBlob{directory: true})
	f.put("docs/readme.txt", fakeBlob{data: []byte("hi"), contentType: "text/plain"})
}

func TestWalkPaginatesFiltersAndMaps(t *testing.T) {
	f := newFakeServer(t)
	seed(f)
	p := newSharedKeyProvider(t, f, map[string]string{OptPrefix: "img/", OptPageSize: "2"})

	var got []models.ObjectMetadata
	if err := p.Walk(context.Background(), func(m models.ObjectMetadata) error {
		got = append(got, m)
		return nil
	}); err != nil {
		t.Fatalf("Walk: %v", err)
	}

	var keys []string
	for _, m := range got {
		keys = append(keys, m.Key)
	}
	want := []string{"img/a.jpg", "img/b.png", "img/sub dir/c.webp"} // directory skipped, docs/ filtered
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("keys = %v, want %v", keys, want)
	}

	a := got[0]
	if a.SizeBytes != 700 || a.ContentType != "image/jpeg" || a.StorageClass != "Hot" ||
		a.BlobType != "BlockBlob" || a.Provider != ProviderName || a.Container != "media" {
		t.Errorf("unexpected metadata: %+v", a)
	}
	if a.LastModified.IsZero() || a.LastModified.Location().String() != "UTC" {
		t.Errorf("LastModified = %v, want non-zero UTC", a.LastModified)
	}
	if a.ETag == "" || strings.Contains(a.ETag, `"`) {
		t.Errorf("ETag = %q, want unquoted value", a.ETag)
	}
	if want := f.endpoint() + "media/img/sub%20dir/c.webp"; got[2].URL != want {
		t.Errorf("URL = %q, want %q", got[2].URL, want)
	}

	// 4 matching blobs (incl. the directory) at page size 2 => 2 list calls.
	lists := 0
	for _, r := range f.seen() {
		if r.URL.Query().Get("comp") == "list" {
			lists++
			if r.URL.Query().Get("prefix") != "img/" {
				t.Errorf("list request without prefix: %s", r.URL)
			}
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "SharedKey "+f.account+":") {
			t.Errorf("request not signed with SharedKey: %q", r.Header.Get("Authorization"))
		}
	}
	if lists != 2 {
		t.Errorf("list calls = %d, want 2", lists)
	}
}

func TestListObjectsAndPublicBaseURL(t *testing.T) {
	f := newFakeServer(t)
	seed(f)
	p := newSharedKeyProvider(t, f, map[string]string{OptPublicBaseURL: "https://cdn.example.com/assets"})
	objs, err := p.ListObjects(context.Background())
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if len(objs) != 4 {
		t.Fatalf("len = %d, want 4", len(objs))
	}
	if objs[0].URL != "https://cdn.example.com/assets/docs/readme.txt" {
		t.Errorf("URL = %q", objs[0].URL)
	}
}

func TestWalkStopsOnCallbackError(t *testing.T) {
	f := newFakeServer(t)
	seed(f)
	p := newSharedKeyProvider(t, f, nil)
	stop := errors.New("stop")
	n := 0
	err := p.Walk(context.Background(), func(models.ObjectMetadata) error { n++; return stop })
	if !errors.Is(err, stop) || n != 1 {
		t.Fatalf("err = %v, n = %d; want stop after 1", err, n)
	}
}

func TestWalkCancelledContext(t *testing.T) {
	f := newFakeServer(t)
	seed(f)
	p := newSharedKeyProvider(t, f, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := p.Walk(ctx, func(models.ObjectMetadata) error { return nil })
	if !providererr.Is(err, providererr.KindCancelled) {
		t.Fatalf("err = %v, want cancelled", err)
	}
}

func TestGetMetadata(t *testing.T) {
	f := newFakeServer(t)
	seed(f)
	p := newSharedKeyProvider(t, f, nil)

	m, err := p.GetMetadata(context.Background(), "img/b.png")
	if err != nil {
		t.Fatalf("GetMetadata: %v", err)
	}
	if m.SizeBytes != 300 || m.ContentType != "image/png" || m.StorageClass != "Cool" || m.BlobType != "BlockBlob" {
		t.Errorf("unexpected metadata: %+v", m)
	}

	_, err = p.GetMetadata(context.Background(), "img/missing.jpg")
	if !providererr.Is(err, providererr.KindNotFound) {
		t.Fatalf("missing blob: err = %v, want not_found", err)
	}

	if _, err := p.GetMetadata(context.Background(), ""); !providererr.Is(err, providererr.KindConfiguration) {
		t.Fatalf("empty key: err = %v, want configuration", err)
	}
}

func TestDownload(t *testing.T) {
	f := newFakeServer(t)
	seed(f)
	ctx := context.Background()

	t.Run("whole object", func(t *testing.T) {
		p := newSharedKeyProvider(t, f, nil)
		rc, err := p.Download(ctx, "img/a.jpg", storage.DefaultDownloadOptions())
		if err != nil {
			t.Fatalf("Download: %v", err)
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil || len(b) != 700 {
			t.Fatalf("read %d bytes, err %v; want 700", len(b), err)
		}
	})

	t.Run("range", func(t *testing.T) {
		p := newSharedKeyProvider(t, f, nil)
		rc, err := p.Download(ctx, "img/b.png", storage.DownloadOptions{Offset: 10, Length: 5})
		if err != nil {
			t.Fatalf("Download: %v", err)
		}
		defer rc.Close()
		b, _ := io.ReadAll(rc)
		if string(b) != "bbbbb" {
			t.Fatalf("got %q, want 5 bytes", b)
		}
	})

	t.Run("over limit is rejected before reading", func(t *testing.T) {
		p := newSharedKeyProvider(t, f, nil)
		_, err := p.Download(ctx, "img/a.jpg", storage.DownloadOptions{MaxDownloadSize: 500})
		if !providererr.Is(err, providererr.KindUnsupported) || !strings.Contains(err.Error(), "700 bytes") {
			t.Fatalf("err = %v, want unsupported mentioning 700 bytes", err)
		}
	})

	t.Run("range longer than limit", func(t *testing.T) {
		p := newSharedKeyProvider(t, f, nil)
		_, err := p.Download(ctx, "img/a.jpg", storage.DownloadOptions{MaxDownloadSize: 10, Length: 20})
		if !providererr.Is(err, providererr.KindUnsupported) {
			t.Fatalf("err = %v, want unsupported", err)
		}
	})

	t.Run("missing blob", func(t *testing.T) {
		p := newSharedKeyProvider(t, f, nil)
		_, err := p.Download(ctx, "nope.jpg", storage.DefaultDownloadOptions())
		if !providererr.Is(err, providererr.KindNotFound) {
			t.Fatalf("err = %v, want not_found", err)
		}
	})
}

func TestLimitedBodyRejectsOversizedStream(t *testing.T) {
	// Simulates a body longer than its Content-Length claimed.
	lb := &limitedBody{rc: io.NopCloser(bytes.NewReader(make([]byte, 100))), remaining: 64, key: "k", limit: 64}
	n, err := io.Copy(io.Discard, lb)
	if !providererr.Is(err, providererr.KindUnsupported) {
		t.Fatalf("err = %v, want unsupported", err)
	}
	if n != 64 {
		t.Fatalf("read %d bytes before failing, want exactly the 64 byte limit", n)
	}

	exact := &limitedBody{rc: io.NopCloser(bytes.NewReader(make([]byte, 64))), remaining: 64, key: "k", limit: 64}
	if n, err := io.Copy(io.Discard, exact); err != nil || n != 64 {
		t.Fatalf("exact-size body: n=%d err=%v", n, err)
	}
}

func TestPing(t *testing.T) {
	f := newFakeServer(t)
	seed(f)
	p := newSharedKeyProvider(t, f, nil)
	if err := p.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	bad := newSharedKeyProvider(t, f, map[string]string{OptContainer: "does-not-exist"})
	err := bad.Ping(context.Background())
	if !providererr.Is(err, providererr.KindNotFound) || !strings.Contains(err.Error(), `container "does-not-exist" does not exist`) {
		t.Fatalf("err = %v, want not_found with container hint", err)
	}
}

func TestSASAuthAndNoTokenLeak(t *testing.T) {
	f := newFakeServer(t)
	f.sasSig = "c2VjcmV0LXNpZ25hdHVyZQ"
	seed(f)
	good := "sv=2024-11-04&sp=rl&sr=c&se=2030-01-01T00:00:00Z&sig=" + f.sasSig

	mk := func(token string) *Provider {
		p, err := New(context.Background(), storage.FactoryOptions{
			Config:   config(f, nil, models.SecretRefs{SASTokenEnv: "TEST_AZ_SAS"}),
			Resolver: mapResolver{"TEST_AZ_SAS": token},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return p.(*Provider)
	}

	if p := mk("?" + good); p.Settings().Auth != AuthSAS {
		t.Fatalf("auth = %s, want sas (inferred)", p.Settings().Auth)
	} else if err := p.Ping(context.Background()); err != nil {
		t.Fatalf("Ping with valid SAS: %v", err)
	}

	wrongSig := "d3Jvbmctc2lnbmF0dXJlLXZhbHVl"
	p := mk(strings.Replace(good, f.sasSig, wrongSig, 1))
	err := p.Ping(context.Background())
	if !providererr.Is(err, providererr.KindAuthentication) {
		t.Fatalf("err = %v, want authentication", err)
	}
	for _, s := range []string{err.Error(), providererr.Summarize(err).Message} {
		if strings.Contains(s, wrongSig) {
			t.Fatalf("SAS signature leaked into error text: %s", s)
		}
	}
	if !strings.Contains(err.Error(), "TEST_AZ_SAS") {
		t.Errorf("error should name the env var to fix: %v", err)
	}
	// The public URL must never carry the token.
	if u := p.PublicURL("img/a.jpg"); strings.Contains(u, "sig=") || strings.Contains(u, "?") {
		t.Errorf("PublicURL leaks query: %s", u)
	}
}

func TestNewCredentialErrors(t *testing.T) {
	f := newFakeServer(t)

	_, err := New(context.Background(), storage.FactoryOptions{
		Config:   config(f, nil, models.SecretRefs{AccountKeyEnv: "UNSET_VAR"}),
		Resolver: mapResolver{},
	})
	if !providererr.Is(err, providererr.KindConfiguration) || !strings.Contains(err.Error(), "UNSET_VAR") {
		t.Fatalf("missing env: err = %v", err)
	}

	const notBase64 = "this is !!! not base64 secret"
	_, err = New(context.Background(), storage.FactoryOptions{
		Config:   config(f, nil, models.SecretRefs{AccountKeyEnv: "K"}),
		Resolver: mapResolver{"K": notBase64},
	})
	if !providererr.Is(err, providererr.KindConfiguration) || strings.Contains(err.Error(), notBase64) {
		t.Fatalf("bad key: err = %v (must be configuration and not echo the key)", err)
	}

	_, err = New(context.Background(), storage.FactoryOptions{
		Config:   config(f, nil, models.SecretRefs{SASTokenEnv: "S"}),
		Resolver: mapResolver{"S": "not-a-sas"},
	})
	if !providererr.Is(err, providererr.KindConfiguration) {
		t.Fatalf("bad SAS: err = %v", err)
	}
}

func TestNetworkErrorDoesNotLeakSAS(t *testing.T) {
	// A transport failure is reported by net/http as *url.Error, whose text
	// is the full request URL, SAS query included.
	const sig = "c2VjcmV0LXNpZ25hdHVyZS12YWx1ZQ"
	token := "sv=2024-11-04&sp=rl&sr=c&sig=" + sig
	p := &Provider{
		settings: Settings{Account: "a", Container: "c", Auth: AuthSAS, SASTokenEnv: "S",
			ServiceURL: &url.URL{Scheme: "https", Host: "a.blob.core.windows.net", Path: "/"}},
		redactor: providererr.NewRedactor(token, sig),
	}
	raw := &url.Error{Op: "Get", URL: "https://a.blob.core.windows.net/c?comp=list&" + token,
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}

	err := p.classify(raw, "Ping", "")
	if !providererr.Is(err, providererr.KindUnavailable) {
		t.Fatalf("kind = %s, want unavailable", providererr.KindOf(err))
	}
	if !errors.Is(err, raw) {
		t.Error("original error should stay reachable via errors.Is")
	}
	for _, s := range []string{err.Error(), providererr.Summarize(err).Message, fmt.Sprintf("%v", errors.Unwrap(err))} {
		if strings.Contains(s, sig) {
			t.Fatalf("SAS signature leaked: %s", s)
		}
	}
}
