// Package azureblob implements storage.Provider for Azure Blob Storage.
//
// The connector is read-only: it lists a container, reads blob properties and
// streams blob content for analysis. It authenticates with a storage account
// key, a SAS token or Microsoft Entra ID (see AuthMode).
package azureblob

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/internal/transport"
	"github.com/kaushalacts/vyom/pkg/models"
)

// ProviderName is the value of Name() and of ObjectMetadata.Provider.
const ProviderName = string(models.ProviderAzureBlob)

// maxKeyLength is Azure's limit on blob name length.
const maxKeyLength = 1024

// Provider is an Azure Blob Storage connector for one container.
type Provider struct {
	settings    Settings
	client      *container.Client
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
// New performs no network I/O; use Ping to verify connectivity.
func New(_ context.Context, opts storage.FactoryOptions) (storage.Provider, error) {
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

	clientOpts := azcore.ClientOptions{
		Telemetry: policy.TelemetryOptions{ApplicationID: applicationID(opts.UserAgent)},
	}
	if opts.HTTPClient != nil {
		clientOpts.Transport = opts.HTTPClient
	}
	containerOpts := &container.ClientOptions{ClientOptions: clientOpts}
	containerURL := s.ContainerURL()

	switch s.Auth {
	case AuthSharedKey:
		key, err := secret(opts.Resolver, "account_key_env", s.AccountKeyEnv)
		if err != nil {
			return nil, err
		}
		p.redactor = providererr.NewRedactor(key)
		cred, err := container.NewSharedKeyCredential(s.Account, key)
		if err != nil {
			// The SDK's message can echo the decode error but not the key.
			return nil, providererr.Configuration(ProviderName, "New",
				fmt.Sprintf("the value of %s is not a valid base64 account key", s.AccountKeyEnv))
		}
		p.client, err = container.NewClientWithSharedKeyCredential(containerURL, cred, containerOpts)
		if err != nil {
			return nil, providererr.Configuration(ProviderName, "New", "could not create client: "+p.redact(err.Error()))
		}

	case AuthSAS:
		token, err := secret(opts.Resolver, "sas_token_env", s.SASTokenEnv)
		if err != nil {
			return nil, err
		}
		token = strings.TrimPrefix(strings.TrimSpace(token), "?")
		q, perr := url.ParseQuery(token)
		if perr != nil || q.Get("sig") == "" {
			return nil, providererr.Configuration(ProviderName, "New",
				fmt.Sprintf("the value of %s is not a SAS token (expected a query string containing sig=)", s.SASTokenEnv))
		}
		p.redactor = providererr.NewRedactor(token, q.Get("sig"))
		p.client, err = container.NewClientWithNoCredential(containerURL+"?"+token, containerOpts)
		if err != nil {
			return nil, providererr.Configuration(ProviderName, "New", "could not create client: "+p.redact(err.Error()))
		}

	case AuthEntraID:
		cred, err := azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{ClientOptions: clientOpts})
		if err != nil {
			return nil, providererr.New(providererr.KindAuthentication, ProviderName, "New", err,
				providererr.WithMessage("could not set up Microsoft Entra ID credentials: "+p.redact(err.Error())))
		}
		p.redactor = providererr.NewRedactor()
		p.client, err = container.NewClient(containerURL, cred, containerOpts)
		if err != nil {
			return nil, providererr.Configuration(ProviderName, "New", "could not create client: "+p.redact(err.Error()))
		}

	default:
		return nil, providererr.Internal(ProviderName, "New", fmt.Errorf("unhandled auth mode %q", s.Auth))
	}

	p.log.Debug("azure blob provider ready",
		"account", s.Account, "container", s.Container, "prefix", s.Prefix, "auth", string(s.Auth))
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

// applicationID derives the SDK telemetry ID, which Azure caps at 24 chars.
func applicationID(userAgent string) string {
	id := strings.Fields(userAgent + " vyom")[0]
	if len(id) > 24 {
		id = id[:24]
	}
	return id
}

// Name implements storage.Provider.
func (p *Provider) Name() string { return ProviderName }

// Settings returns the connector's validated settings.
func (p *Provider) Settings() Settings { return p.settings }

// Close implements io.Closer. The SDK client holds no resources of its own;
// connections belong to the shared HTTP client.
func (p *Provider) Close() error { return nil }

// SupportsServerSideCopy implements storage.Capabilities.
func (p *Provider) SupportsServerSideCopy() bool { return true }

// MaxDownloadSize implements storage.Capabilities.
func (p *Provider) MaxDownloadSize() int64 { return p.maxDownload }

// Ping lists at most one blob. It needs the same "list" permission a scan does,
// so a passing Ping means a scan can at least start.
func (p *Provider) Ping(ctx context.Context) error {
	one := int32(1)
	pager := p.client.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{
		Prefix:     p.prefix(),
		MaxResults: &one,
	})
	if _, err := pager.NextPage(ctx); err != nil {
		return p.classify(err, "Ping", "")
	}
	return nil
}

// Walk implements storage.Walker. It streams the listing page by page and
// skips directory placeholders on hierarchical-namespace (ADLS Gen2) accounts.
func (p *Provider) Walk(ctx context.Context, fn func(models.ObjectMetadata) error) error {
	pageSize := p.settings.PageSize
	pager := p.client.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{
		Prefix:     p.prefix(),
		MaxResults: &pageSize,
	})
	pages := 0
	for pager.More() {
		if err := ctx.Err(); err != nil {
			return providererr.Wrap(err, ProviderName, "ListObjects", providererr.KindCancelled)
		}
		resp, err := pager.NextPage(ctx)
		if err != nil {
			cerr := p.classify(err, "ListObjects", "")
			if pages > 0 {
				// Annotate where it failed; keep the original kind so that
				// retry and auth handling still work.
				var pe *providererr.Error
				if errorsAs(cerr, &pe) {
					pe.Message = fmt.Sprintf("%s (after %d pages)", pe.Message, pages)
				}
			}
			return cerr
		}
		pages++
		if resp.Segment == nil {
			continue
		}
		for _, item := range resp.Segment.BlobItems {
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
// large containers.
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
	props, err := p.client.NewBlobClient(key).GetProperties(ctx, nil)
	if err != nil {
		return nil, p.classify(err, "GetMetadata", key)
	}
	m := p.baseMetadata(key)
	m.SizeBytes = deref(props.ContentLength)
	m.ContentType = deref(props.ContentType)
	m.LastModified = derefTime(props.LastModified)
	if props.ETag != nil {
		m.ETag = strings.Trim(string(*props.ETag), `"`)
	}
	if props.BlobType != nil {
		m.BlobType = string(*props.BlobType)
	}
	m.StorageClass = deref(props.AccessTier)
	return &m, nil
}

// Download implements storage.Provider.
//
// The size limit is enforced twice: against the Content-Length Azure reports,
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

	resp, err := p.client.NewBlobClient(key).DownloadStream(ctx, &blob.DownloadStreamOptions{
		Range: blob.HTTPRange{Offset: opts.Offset, Count: opts.Length},
	})
	if err != nil {
		return nil, p.classify(err, "Download", key)
	}
	if n := deref(resp.ContentLength); n > limit {
		_ = resp.Body.Close()
		return nil, tooLarge(key, n, limit)
	}
	return &limitedBody{rc: resp.Body, remaining: limit, key: key, limit: limit}, nil
}

func tooLarge(key string, size, limit int64) error {
	return providererr.New(providererr.KindUnsupported, ProviderName, "Download", nil,
		providererr.WithMessage(fmt.Sprintf("blob %q is %d bytes, above the %d byte download limit", key, size, limit)))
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
	s := p.settings.Prefix
	return &s
}

func (p *Provider) fromListItem(item *container.BlobItem) (models.ObjectMetadata, bool) {
	if item == nil || item.Name == nil || *item.Name == "" {
		return models.ObjectMetadata{}, false
	}
	m := p.baseMetadata(*item.Name)
	if pr := item.Properties; pr != nil {
		if pr.ResourceType != nil && strings.EqualFold(*pr.ResourceType, "directory") {
			return models.ObjectMetadata{}, false
		}
		m.SizeBytes = deref(pr.ContentLength)
		m.ContentType = deref(pr.ContentType)
		m.LastModified = derefTime(pr.LastModified)
		if pr.ETag != nil {
			m.ETag = strings.Trim(string(*pr.ETag), `"`)
		}
		if pr.BlobType != nil {
			m.BlobType = string(*pr.BlobType)
		}
		if pr.AccessTier != nil {
			m.StorageClass = string(*pr.AccessTier)
		}
	}
	return m, true
}

func (p *Provider) baseMetadata(key string) models.ObjectMetadata {
	return models.ObjectMetadata{
		Key:       key,
		URL:       p.PublicURL(key),
		Provider:  ProviderName,
		Container: p.settings.Container,
	}
}

// PublicURL returns the URL a client would use to fetch key, without any
// credentials. It uses public_base_url when configured.
func (p *Provider) PublicURL(key string) string {
	base := p.settings.ContainerURL() + "/"
	if p.settings.PublicBaseURL != nil {
		base = p.settings.PublicBaseURL.String()
	}
	return base + escapeKey(key)
}

// escapeKey percent-encodes each path segment of a blob name, keeping "/".
func escapeKey(key string) string {
	parts := strings.Split(key, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

func validateKey(key string) error {
	if key == "" {
		return providererr.Configuration(ProviderName, "validateKey", "blob key must not be empty")
	}
	if len(key) > maxKeyLength {
		return providererr.Configuration(ProviderName, "validateKey",
			fmt.Sprintf("blob key is %d characters, above Azure's %d limit", len(key), maxKeyLength))
	}
	return nil
}

func deref[T any](v *T) T {
	var zero T
	if v == nil {
		return zero
	}
	return *v
}

func derefTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC()
}
