package s3store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

type mapResolver map[string]string

func (m mapResolver) Lookup(name string) (string, bool) { v, ok := m[name]; return v, ok }

const (
	testKeyID  = "AKIAFAKEFAKEFAKE0001"
	testSecret = "s3cr3t/Key+Value=ShouldNeverLeak0000000000"
	testToken  = "FwoGZXIvYXdzSessionTokenShouldNeverLeak"
)

// newTestProvider returns a static-auth provider pointed at a fake S3.
func newTestProvider(t *testing.T, opts map[string]string, setup func(*fakeS3)) (*Provider, *fakeS3) {
	t.Helper()
	f, srv := newFakeS3(t, "media")
	if setup != nil {
		setup(f)
	}
	o := map[string]string{OptBucket: "media", OptEndpoint: srv.URL}
	for k, v := range opts {
		o[k] = v
	}
	cfg := models.ProviderConfig{
		Kind: models.KindStorage, Type: models.ProviderS3, Name: "test", Options: o,
		Credentials: models.SecretRefs{AccessKeyIDEnv: "K", SecretAccessKeyEnv: "S", SessionTokenEnv: "T"},
	}
	sp, err := New(context.Background(), storage.FactoryOptions{
		Config:     cfg,
		Resolver:   mapResolver{"K": testKeyID, "S": testSecret, "T": testToken},
		HTTPClient: srv.Client(),
		UserAgent:  "vyom-test/1.0",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return sp.(*Provider), f
}

func seed(f *fakeS3) {
	f.add("img/a.jpg", bytes.Repeat([]byte{'a'}, 100), "STANDARD")
	f.add("img/b.png", bytes.Repeat([]byte{'b'}, 200), "STANDARD_IA")
	f.add("img/c.webp", bytes.Repeat([]byte{'c'}, 300), "STANDARD")
	f.add("img/folder/", nil, "STANDARD") // console folder placeholder
	f.add("img/folder/d.jpg", bytes.Repeat([]byte{'d'}, 400), "GLACIER_IR")
	f.add("other/e.jpg", []byte("e"), "STANDARD")
}

func TestWalkPaginatesSkipsFoldersAndMaps(t *testing.T) {
	p, f := newTestProvider(t, map[string]string{OptPrefix: "img/", OptPageSize: "2"}, seed)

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
	want := "img/a.jpg,img/b.png,img/c.webp,img/folder/d.jpg"
	if strings.Join(keys, ",") != want {
		t.Fatalf("keys = %v, want %s", keys, want)
	}

	b := got[1]
	if b.SizeBytes != 200 || b.StorageClass != "STANDARD_IA" || b.Provider != "s3" || b.Container != "media" {
		t.Errorf("b = %+v", b)
	}
	if b.ETag != etagOf(bytes.Repeat([]byte{'b'}, 200)) || strings.Contains(b.ETag, `"`) {
		t.Errorf("ETag = %q, want unquoted MD5", b.ETag)
	}
	if b.LastModified.IsZero() || b.LastModified.Location().String() != "UTC" {
		t.Errorf("LastModified = %v", b.LastModified)
	}
	if !strings.HasSuffix(b.URL, "/media/img/b.png") {
		t.Errorf("URL = %q", b.URL)
	}

	lists := 0
	for _, r := range f.requests {
		if strings.Contains(r, "list-type=2") {
			lists++
		}
	}
	if lists != 3 { // 5 keys under img/ in pages of 2
		t.Errorf("list requests = %d, want 3", lists)
	}
	if f.unsigned != 0 {
		t.Errorf("%d unsigned requests", f.unsigned)
	}
}

func TestListObjects(t *testing.T) {
	p, _ := newTestProvider(t, nil, seed)
	objs, err := p.ListObjects(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 5 {
		t.Fatalf("got %d objects, want 5 (folder skipped)", len(objs))
	}
}

func TestWalkStopsOnCallbackErrorAndCancel(t *testing.T) {
	p, _ := newTestProvider(t, map[string]string{OptPageSize: "1"}, seed)
	stop := errors.New("stop")
	n := 0
	err := p.Walk(context.Background(), func(models.ObjectMetadata) error { n++; return stop })
	if !errors.Is(err, stop) || n != 1 {
		t.Fatalf("err = %v after %d calls", err, n)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = p.Walk(ctx, func(models.ObjectMetadata) error { return nil })
	if !providererr.Is(err, providererr.KindCancelled) {
		t.Fatalf("err = %v, want cancelled", err)
	}
}

func TestGetMetadata(t *testing.T) {
	p, _ := newTestProvider(t, nil, seed)
	m, err := p.GetMetadata(context.Background(), "img/a.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if m.SizeBytes != 100 || m.ContentType != "image/jpeg" || m.StorageClass != "STANDARD" || m.ETag == "" {
		t.Errorf("meta = %+v", m)
	}
	m, err = p.GetMetadata(context.Background(), "img/b.png")
	if err != nil || m.StorageClass != "STANDARD_IA" {
		t.Errorf("b: %+v, %v", m, err)
	}

	_, err = p.GetMetadata(context.Background(), "img/missing.jpg")
	if !providererr.Is(err, providererr.KindNotFound) {
		t.Fatalf("missing: err = %v, want not_found", err)
	}
	if _, err := p.GetMetadata(context.Background(), ""); !providererr.Is(err, providererr.KindConfiguration) {
		t.Fatalf("empty key: %v", err)
	}
}

func TestDownload(t *testing.T) {
	p, _ := newTestProvider(t, nil, func(f *fakeS3) {
		f.add("x.jpg", []byte("0123456789"), "STANDARD")
	})
	ctx := context.Background()
	read := func(opts storage.DownloadOptions) (string, error) {
		rc, err := p.Download(ctx, "x.jpg", opts)
		if err != nil {
			return "", err
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		return string(b), err
	}

	cases := []struct {
		name string
		opts storage.DownloadOptions
		want string
	}{
		{"whole", storage.DownloadOptions{}, "0123456789"},
		{"range", storage.DownloadOptions{Offset: 2, Length: 3}, "234"},
		{"from offset", storage.DownloadOptions{Offset: 7}, "789"},
		{"range past end", storage.DownloadOptions{Offset: 8, Length: 10}, "89"},
	}
	for _, c := range cases {
		got, err := read(c.opts)
		if err != nil || got != c.want {
			t.Errorf("%s: got %q, %v; want %q", c.name, got, err, c.want)
		}
	}

	_, err := read(storage.DownloadOptions{MaxDownloadSize: 5})
	if !providererr.Is(err, providererr.KindUnsupported) {
		t.Errorf("over limit: err = %v, want unsupported", err)
	}
	_, err = read(storage.DownloadOptions{Length: 10, MaxDownloadSize: 5})
	if !providererr.Is(err, providererr.KindUnsupported) {
		t.Errorf("range over limit: err = %v", err)
	}
	_, err = read(storage.DownloadOptions{Offset: -1})
	if !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("negative offset: err = %v", err)
	}
	if _, err := p.Download(ctx, "nope.jpg", storage.DownloadOptions{}); !providererr.Is(err, providererr.KindNotFound) {
		t.Errorf("missing: err = %v", err)
	}
}

func TestLimitedBodyRejectsOversizedStream(t *testing.T) {
	lb := &limitedBody{rc: io.NopCloser(bytes.NewReader(make([]byte, 100))), remaining: 64, key: "k", limit: 64}
	b, err := io.ReadAll(lb)
	if !providererr.Is(err, providererr.KindUnsupported) || len(b) != 64 {
		t.Fatalf("read %d bytes, err %v", len(b), err)
	}
	exact := &limitedBody{rc: io.NopCloser(bytes.NewReader(make([]byte, 64))), remaining: 64, key: "k", limit: 64}
	if b, err := io.ReadAll(exact); err != nil || len(b) != 64 {
		t.Fatalf("exact: %d, %v", len(b), err)
	}
}

func TestPingAndErrorClassification(t *testing.T) {
	p, _ := newTestProvider(t, nil, seed)
	if err := p.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	cases := []struct {
		code   string
		status int
		kind   providererr.Kind
		hint   string
	}{
		{"NoSuchBucket", 404, providererr.KindNotFound, `bucket "media" does not exist`},
		{"AccessDenied", 403, providererr.KindAuthorization, "s3:ListBucket"},
		{"InvalidAccessKeyId", 403, providererr.KindAuthentication, "check K and S"},
		{"SignatureDoesNotMatch", 403, providererr.KindAuthentication, "check K and S"},
		{"ExpiredToken", 400, providererr.KindAuthentication, "refresh T"},
		{"PermanentRedirect", 301, providererr.KindConfiguration, "set option \"region\""},
		{"AuthorizationHeaderMalformed", 400, providererr.KindConfiguration, "not in region"},
	}
	for _, c := range cases {
		p, _ := newTestProvider(t, nil, func(f *fakeS3) { f.errCode, f.errStatus = c.code, c.status })
		err := p.Ping(context.Background())
		if !providererr.Is(err, c.kind) {
			t.Errorf("%s: kind = %s, want %s (%v)", c.code, providererr.KindOf(err), c.kind, err)
			continue
		}
		msg := providererr.Summarize(err).Message
		if !strings.Contains(msg, c.hint) || !strings.Contains(msg, c.code) {
			t.Errorf("%s: message %q lacks %q", c.code, msg, c.hint)
		}
		assertNoSecrets(t, err)
	}
}

func TestNewCredentialErrors(t *testing.T) {
	cfg := models.ProviderConfig{
		Kind: models.KindStorage, Type: models.ProviderS3, Name: "x",
		Options:     map[string]string{OptBucket: "media", OptRegion: "eu-west-1"},
		Credentials: models.SecretRefs{AccessKeyIDEnv: "K", SecretAccessKeyEnv: "S"},
	}
	_, err := New(context.Background(), storage.FactoryOptions{Config: cfg, Resolver: mapResolver{"K": testKeyID}})
	if !providererr.Is(err, providererr.KindConfiguration) || !strings.Contains(err.Error(), "S (credential secret_access_key_env) is not set") {
		t.Fatalf("missing secret: %v", err)
	}

	cfg.Credentials.SessionTokenEnv = "T"
	_, err = New(context.Background(), storage.FactoryOptions{Config: cfg, Resolver: mapResolver{"K": testKeyID, "S": testSecret}})
	if err == nil || !strings.Contains(err.Error(), "T (credential session_token_env)") {
		t.Fatalf("missing token: %v", err)
	}
	if _, err := New(context.Background(), storage.FactoryOptions{Config: cfg}); err == nil {
		t.Fatal("nil resolver accepted")
	}
}

// isolateAWSEnv points the default credential chain at nothing on this host.
func isolateAWSEnv(t *testing.T) {
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE",
		"AWS_DEFAULT_PROFILE", "AWS_REGION", "AWS_DEFAULT_REGION", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI"} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", dir+"/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", dir+"/credentials")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

func TestDefaultAuthUsesEnvironment(t *testing.T) {
	isolateAWSEnv(t)
	t.Setenv("AWS_ACCESS_KEY_ID", testKeyID)
	t.Setenv("AWS_SECRET_ACCESS_KEY", testSecret)

	f, srv := newFakeS3(t, "media")
	seed(f)
	cfg := models.ProviderConfig{Kind: models.KindStorage, Type: models.ProviderS3, Name: "d",
		Options: map[string]string{OptBucket: "media", OptEndpoint: srv.URL}}
	sp, err := New(context.Background(), storage.FactoryOptions{Config: cfg, Resolver: mapResolver{}, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if err := sp.(storage.Pinger).Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if f.unsigned != 0 {
		t.Fatal("request was not signed")
	}
}

func TestDefaultAuthWithoutCredentials(t *testing.T) {
	isolateAWSEnv(t)
	f, srv := newFakeS3(t, "media")
	cfg := models.ProviderConfig{Kind: models.KindStorage, Type: models.ProviderS3, Name: "d",
		Options: map[string]string{OptBucket: "media", OptEndpoint: srv.URL}}
	sp, err := New(context.Background(), storage.FactoryOptions{Config: cfg, Resolver: mapResolver{}, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	err = sp.(storage.Pinger).Ping(context.Background())
	if !providererr.Is(err, providererr.KindAuthentication) || !strings.Contains(providererr.Summarize(err).Message, "no AWS credentials") {
		t.Fatalf("err = %v", err)
	}
	if len(f.requests) != 0 {
		t.Fatalf("sent %d requests without credentials", len(f.requests))
	}
}

func TestDefaultAuthNeedsRegionForAWS(t *testing.T) {
	isolateAWSEnv(t)
	cfg := models.ProviderConfig{Kind: models.KindStorage, Type: models.ProviderS3, Name: "d",
		Options: map[string]string{OptBucket: "media"}}
	_, err := New(context.Background(), storage.FactoryOptions{Config: cfg, Resolver: mapResolver{}})
	if !providererr.Is(err, providererr.KindConfiguration) || !strings.Contains(err.Error(), "no region") {
		t.Fatalf("err = %v", err)
	}

	t.Setenv("AWS_REGION", "ap-south-1")
	sp, err := New(context.Background(), storage.FactoryOptions{Config: cfg, Resolver: mapResolver{}})
	if err != nil {
		t.Fatal(err)
	}
	if got := sp.(*Provider).PublicURL("a b/c.jpg"); got != "https://media.s3.ap-south-1.amazonaws.com/a%20b/c.jpg" {
		t.Fatalf("PublicURL = %q", got)
	}
}

func TestPublicURL(t *testing.T) {
	cases := []struct {
		opts map[string]string
		want string
	}{
		{map[string]string{OptBucket: "media", OptRegion: "eu-west-1"}, "https://media.s3.eu-west-1.amazonaws.com/p/a%23b.jpg"},
		{map[string]string{OptBucket: "my.media", OptRegion: "eu-west-1"}, "https://s3.eu-west-1.amazonaws.com/my.media/p/a%23b.jpg"},
		{map[string]string{OptBucket: "media", OptRegion: "eu-west-1", OptPathStyle: "true"}, "https://s3.eu-west-1.amazonaws.com/media/p/a%23b.jpg"},
		{map[string]string{OptBucket: "media", OptEndpoint: "https://acct.r2.cloudflarestorage.com"}, "https://acct.r2.cloudflarestorage.com/media/p/a%23b.jpg"},
		{map[string]string{OptBucket: "media", OptEndpoint: "https://minio.example.com", OptPathStyle: "false"}, "https://media.minio.example.com/p/a%23b.jpg"},
		{map[string]string{OptBucket: "media", OptRegion: "eu-west-1", OptPublicBaseURL: "https://cdn.example.com/assets"}, "https://cdn.example.com/assets/p/a%23b.jpg"},
	}
	for _, c := range cases {
		cfg := models.ProviderConfig{Options: c.opts, Credentials: models.SecretRefs{AccessKeyIDEnv: "K", SecretAccessKeyEnv: "S"}}
		s, err := ParseSettings(cfg)
		if err != nil {
			t.Fatalf("%v: %v", c.opts, err)
		}
		p := &Provider{settings: s}
		if got := p.PublicURL("p/a#b.jpg"); got != c.want {
			t.Errorf("%v: got %q, want %q", c.opts, got, c.want)
		}
	}
}

func assertNoSecrets(t *testing.T, err error) {
	t.Helper()
	for _, s := range []string{testSecret, testToken} {
		if strings.Contains(err.Error(), s) || strings.Contains(providererr.Summarize(err).Message, s) {
			t.Fatalf("error leaks a secret: %v", err)
		}
	}
}
