// Package s3store implements storage.Provider for Amazon S3 and S3-compatible
// services (MinIO, Cloudflare R2, Ceph RGW).
//
// Scans need only list and read access. Writing optimized copies and rolling
// them back use conditional requests (If-None-Match on put, If-Match on
// delete), so an existing object is never replaced and a changed copy is
// never deleted. It authenticates with a static access key from the
// environment or the AWS SDK's default credential chain (see AuthMode).
package s3store

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/internal/transport"
	"github.com/kaushalacts/vyom/pkg/models"
)

// ProviderName is the value of Name() and of ObjectMetadata.Provider.
const ProviderName = string(models.ProviderS3)

// maxKeyLength is S3's limit on key length, in bytes.
const maxKeyLength = 1024

// Provider is an S3 connector for one bucket.
type Provider struct {
	settings    Settings
	client      *s3.Client
	maxDownload int64
	redactor    *providererr.Redactor
	log         transport.Logger
}

// Compile-time interface checks.
var (
	_ storage.Provider     = (*Provider)(nil)
	_ storage.Walker       = (*Provider)(nil)
	_ storage.Pinger       = (*Provider)(nil)
	_ storage.Capabilities = (*Provider)(nil)
)

// New constructs a connector. It matches storage.Factory.
//
// New performs no network I/O; use Ping to verify connectivity. With default
// auth it reads the shared config files, but credentials are fetched lazily on
// the first request.
func New(ctx context.Context, opts storage.FactoryOptions) (storage.Provider, error) {
	s, err := ParseSettings(opts.Config)
	if err != nil {
		return nil, err
	}
	if opts.Resolver == nil {
		return nil, providererr.Internal(ProviderName, "New", fmt.Errorf("nil SecretResolver"))
	}

	p := &Provider{
		settings:    s,
		maxDownload: opts.MaxDownloadSize,
		log:         opts.Log,
	}
	if p.maxDownload <= 0 {
		p.maxDownload = storage.DefaultMaxDownloadBytes
	}
	if p.log == nil {
		p.log = transport.NopLogger()
	}

	var cfg aws.Config
	switch s.Auth {
	case AuthStatic:
		id, err := secret(opts.Resolver, "access_key_id_env", s.AccessKeyIDEnv)
		if err != nil {
			return nil, err
		}
		key, err := secret(opts.Resolver, "secret_access_key_env", s.SecretAccessKeyEnv)
		if err != nil {
			return nil, err
		}
		var token string
		if s.SessionTokenEnv != "" {
			if token, err = secret(opts.Resolver, "session_token_env", s.SessionTokenEnv); err != nil {
				return nil, err
			}
		}
		p.redactor = providererr.NewRedactor(key, token)
		// Built by hand rather than with config.LoadDefaultConfig, so that
		// a static provider is not affected by AWS_* variables or
		// ~/.aws files on the host.
		cfg = aws.Config{
			Region:      s.Region,
			Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(id, key, token)),
		}

	case AuthDefault:
		loadOpts := []func(*config.LoadOptions) error{}
		if s.Region != "" {
			loadOpts = append(loadOpts, config.WithRegion(s.Region))
		}
		if s.Profile != "" {
			loadOpts = append(loadOpts, config.WithSharedConfigProfile(s.Profile))
		}
		cfg, err = config.LoadDefaultConfig(ctx, loadOpts...)
		if err != nil {
			return nil, providererr.Configuration(ProviderName, "New",
				"could not load the AWS configuration: "+providererr.Redact(err.Error()))
		}
		p.redactor = providererr.NewRedactor()
		if cfg.Region == "" {
			return nil, providererr.Configuration(ProviderName, "New",
				fmt.Sprintf("no region: set option %q, or AWS_REGION, or a region in the AWS profile", OptRegion))
		}
		s.Region = cfg.Region
		p.settings.Region = cfg.Region

	default:
		return nil, providererr.Internal(ProviderName, "New", fmt.Errorf("unhandled auth mode %q", s.Auth))
	}

	cfg.AppID = applicationID(opts.UserAgent)
	if opts.HTTPClient != nil {
		cfg.HTTPClient = opts.HTTPClient
	}

	p.client = s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = s.PathStyle
		if s.Endpoint != nil {
			o.BaseEndpoint = aws.String(s.Endpoint.String())
			// S3-compatible services differ in their support for the
			// SDK's default CRC checksums (sent as aws-chunked trailers).
			// Send and verify them only where the API requires it.
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		}
	})

	p.log.Debug("s3 provider ready",
		"bucket", s.Bucket, "region", s.Region, "prefix", s.Prefix, "auth", string(s.Auth), "custom_endpoint", s.Endpoint != nil)
	return p, nil
}

// secret resolves a credential reference, failing with a configuration error
// that names the variable but never its value.
func secret(r storage.SecretResolver, ref, envName string) (string, error) {
	v, ok := r.Lookup(envName)
	if !ok || strings.TrimSpace(v) == "" {
		return "", providererr.Configuration(ProviderName, "New",
			fmt.Sprintf("environment variable %s (credential %s) is not set", envName, ref))
	}
	return strings.TrimSpace(v), nil
}

// applicationID derives the SDK's app ID, which goes into the User-Agent.
func applicationID(userAgent string) string {
	id := strings.Fields(userAgent + " vyom")[0]
	if len(id) > 50 {
		id = id[:50]
	}
	return id
}

// Name implements storage.Provider.
func (p *Provider) Name() string { return ProviderName }

// Settings returns the connector's validated settings.
func (p *Provider) Settings() Settings { return p.settings }

// Close implements io.Closer. Connections belong to the shared HTTP client.
func (p *Provider) Close() error { return nil }

// SupportsServerSideCopy implements storage.Capabilities.
func (p *Provider) SupportsServerSideCopy() bool { return true }

// MaxDownloadSize implements storage.Capabilities.
func (p *Provider) MaxDownloadSize() int64 { return p.maxDownload }

// Ping lists at most one key. It needs the same s3:ListBucket permission a
// scan does, so a passing Ping means a scan can at least start.
func (p *Provider) Ping(ctx context.Context) error {
	_, err := p.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:  aws.String(p.settings.Bucket),
		Prefix:  p.prefix(),
		MaxKeys: aws.Int32(1),
	})
	if err != nil {
		return p.classify(err, "Ping", "")
	}
	return nil
}

// Walk implements storage.Walker. It streams the listing page by page and
// skips "folder" placeholder keys (ending in "/", created by the S3 console).
func (p *Provider) Walk(ctx context.Context, fn func(models.ObjectMetadata) error) error {
	pager := s3.NewListObjectsV2Paginator(p.client, &s3.ListObjectsV2Input{
		Bucket:  aws.String(p.settings.Bucket),
		Prefix:  p.prefix(),
		MaxKeys: aws.Int32(p.settings.PageSize),
	})
	pages := 0
	for pager.HasMorePages() {
		if err := ctx.Err(); err != nil {
			return providererr.Wrap(err, ProviderName, "ListObjects", providererr.KindCancelled)
		}
		resp, err := pager.NextPage(ctx)
		if err != nil {
			cerr := p.classify(err, "ListObjects", "")
			if pages > 0 {
				// Say where it failed; keep the kind for retry and auth handling.
				if pe, ok := asProviderErr(cerr); ok {
					pe.Message = fmt.Sprintf("%s (after %d pages)", pe.Message, pages)
				}
			}
			return cerr
		}
		pages++
		for _, item := range resp.Contents {
			meta, ok := p.fromListItem(item)
			if !ok {
				continue
			}
			if err := fn(meta); err != nil {
				return err
			}
		}
	}
	return nil
}

// ListObjects implements storage.Provider by collecting Walk. Prefer Walk for
// large buckets.
func (p *Provider) ListObjects(ctx context.Context) ([]models.ObjectMetadata, error) {
	var out []models.ObjectMetadata
	err := p.Walk(ctx, func(m models.ObjectMetadata) error {
		out = append(out, m)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetMetadata implements storage.Provider.
func (p *Provider) GetMetadata(ctx context.Context, key string) (*models.ObjectMetadata, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	resp, err := p.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(p.settings.Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, p.classify(err, "GetMetadata", key)
	}
	m := p.baseMetadata(key)
	m.SizeBytes = aws.ToInt64(resp.ContentLength)
	m.ContentType = aws.ToString(resp.ContentType)
	m.LastModified = utc(resp.LastModified)
	m.ETag = trimETag(resp.ETag)
	m.StorageClass = string(resp.StorageClass)
	if m.StorageClass == "" {
		// HEAD omits the header for STANDARD; the listing reports it.
		m.StorageClass = string(types.StorageClassStandard)
	}
	return &m, nil
}

// Download implements storage.Provider.
//
// The size limit is enforced twice: against the Content-Length S3 reports,
// before any body bytes are read, and again while streaming, in case the
// header and the body disagree.
func (p *Provider) Download(ctx context.Context, key string, opts storage.DownloadOptions) (io.ReadCloser, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	limit := opts.MaxDownloadSize
	if limit <= 0 || limit > p.maxDownload {
		limit = p.maxDownload
	}
	if opts.Offset < 0 || opts.Length < 0 {
		return nil, providererr.Configuration(ProviderName, "Download", "offset and length must not be negative")
	}
	if opts.Length > limit {
		return nil, tooLarge(key, opts.Length, limit)
	}

	in := &s3.GetObjectInput{
		Bucket: aws.String(p.settings.Bucket),
		Key:    aws.String(key),
	}
	switch {
	case opts.Length > 0:
		in.Range = aws.String(fmt.Sprintf("bytes=%d-%d", opts.Offset, opts.Offset+opts.Length-1))
	case opts.Offset > 0:
		in.Range = aws.String(fmt.Sprintf("bytes=%d-", opts.Offset))
	}
	resp, err := p.client.GetObject(ctx, in)
	if err != nil {
		return nil, p.classify(err, "Download", key)
	}
	if n := aws.ToInt64(resp.ContentLength); n > limit {
		_ = resp.Body.Close()
		return nil, tooLarge(key, n, limit)
	}
	return &limitedBody{rc: resp.Body, remaining: limit, key: key, limit: limit}, nil
}

func tooLarge(key string, size, limit int64) error {
	return providererr.New(providererr.KindUnsupported, ProviderName, "Download", nil,
		providererr.WithMessage(fmt.Sprintf("object %q is %d bytes, above the %d byte download limit", key, size, limit)))
}

// limitedBody fails, rather than silently truncating, once more than limit
// bytes have been read.
type limitedBody struct {
	rc        io.ReadCloser
	remaining int64
	key       string
	limit     int64
}

func (l *limitedBody) Read(b []byte) (int, error) {
	if l.remaining < 0 {
		return 0, tooLarge(l.key, l.limit+1, l.limit)
	}
	// Read at most one byte past the limit so that overflow is detectable.
	if int64(len(b)) > l.remaining+1 {
		b = b[:l.remaining+1]
	}
	n, err := l.rc.Read(b)
	l.remaining -= int64(n)
	if l.remaining < 0 {
		return n - int(-l.remaining), tooLarge(l.key, l.limit+1, l.limit)
	}
	return n, err
}

func (l *limitedBody) Close() error { return l.rc.Close() }

func (p *Provider) prefix() *string {
	if p.settings.Prefix == "" {
		return nil
	}
	return aws.String(p.settings.Prefix)
}

func (p *Provider) fromListItem(item types.Object) (models.ObjectMetadata, bool) {
	key := aws.ToString(item.Key)
	if key == "" || (strings.HasSuffix(key, "/") && aws.ToInt64(item.Size) == 0) {
		return models.ObjectMetadata{}, false
	}
	m := p.baseMetadata(key)
	m.SizeBytes = aws.ToInt64(item.Size)
	m.LastModified = utc(item.LastModified)
	m.ETag = trimETag(item.ETag)
	m.StorageClass = string(item.StorageClass)
	// ListObjectsV2 returns no content type; formats come from the key's
	// extension.
	return m, true
}

func (p *Provider) baseMetadata(key string) models.ObjectMetadata {
	return models.ObjectMetadata{
		Key:       key,
		URL:       p.PublicURL(key),
		Provider:  ProviderName,
		Container: p.settings.Bucket,
	}
}

// PublicURL returns the URL a client would use to fetch key, without any
// credentials. It uses public_base_url when configured.
func (p *Provider) PublicURL(key string) string {
	base := p.settings.BucketURL()
	if p.settings.PublicBaseURL != nil {
		base = p.settings.PublicBaseURL.String()
	}
	return base + escapeKey(key)
}

// escapeKey percent-encodes each path segment of a key, keeping "/".
func escapeKey(key string) string {
	parts := strings.Split(key, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

func validateKey(key string) error {
	if key == "" {
		return providererr.Configuration(ProviderName, "validateKey", "object key must not be empty")
	}
	if len(key) > maxKeyLength {
		return providererr.Configuration(ProviderName, "validateKey",
			fmt.Sprintf("object key is %d bytes, above S3's %d limit", len(key), maxKeyLength))
	}
	return nil
}

// trimETag returns the ETag without quotes, the form Vyom stores and
// compares. Listing, HEAD and PUT all return the same quoted value.
func trimETag(e *string) string { return strings.Trim(aws.ToString(e), `"`) }

func utc(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC()
}
