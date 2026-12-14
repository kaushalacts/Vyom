// Package cloudflare implements cdn.Provider for Cloudflare.
//
// Traffic per URL comes from one of two sources, chosen with option source:
//
//   - graphql (default): the GraphQL Analytics API, dataset
//     httpRequestsAdaptiveGroups, grouped by hostname and path. It works on
//     every plan that has the dataset, with one read-only API token. The
//     figures are Cloudflare's estimates from sampled data, which is enough
//     to rank the heaviest assets. A query returns at most a page of groups
//     and covers at most the plan's maximum duration, so a window is
//     queried in chunks, and a chunk that fills a page is split in two until
//     it does not (see graphql.go).
//   - logpush: HTTP request logs that a Logpush job delivers to an R2 or S3
//     bucket as gzipped NDJSON. Counts are exact, but the http_requests
//     dataset needs an Enterprise plan (see logpush.go).
//
// Either way the URL is https://<hostname><path>, without the query string,
// so every variant of an image adds up to one URL. public_base_url replaces
// scheme and host.
package cloudflare

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/cdn/logbucket"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/transport"
	"github.com/kaushalacts/vyom/pkg/models"
)

// ProviderName is the value of Name() and of TrafficRecord.Provider.
const ProviderName = string(models.ProviderCloudflare)

// defaultRetryDelays: three retries for rate limits, 5xx and network errors.
var defaultRetryDelays = []time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second}

// Provider is a Cloudflare connector.
type Provider struct {
	settings Settings
	log      transport.Logger
	now      func() time.Time

	// GraphQL source.
	http        transport.Doer
	token       string
	userAgent   string
	redactor    *providererr.Redactor
	retryDelays []time.Duration

	// Logpush source.
	bucket *logbucket.Client
}

var (
	_ cdn.Provider     = (*Provider)(nil)
	_ cdn.Pinger       = (*Provider)(nil)
	_ cdn.Capabilities = (*Provider)(nil)
)

// New constructs a connector. It matches cdn.Factory and performs no network
// I/O; with logpush and default auth it reads the shared AWS config files.
func New(ctx context.Context, opts cdn.FactoryOptions) (cdn.Provider, error) {
	s, err := ParseSettings(opts.Config)
	if err != nil {
		return nil, err
	}
	if opts.Resolver == nil {
		return nil, providererr.Internal(ProviderName, "New", fmt.Errorf("nil SecretResolver"))
	}
	p := &Provider{settings: s, log: opts.Log, now: time.Now}
	if p.log == nil {
		p.log = transport.NopLogger()
	}

	switch s.Source {
	case SourceGraphQL:
		v, ok := opts.Resolver.Lookup(s.APITokenEnv)
		if !ok || strings.TrimSpace(v) == "" {
			return nil, providererr.Configuration(ProviderName, "New",
				fmt.Sprintf("environment variable %s (credential api_key_env) is not set", s.APITokenEnv))
		}
		p.token = strings.TrimSpace(v)
		p.redactor = providererr.NewRedactor(p.token)
		p.retryDelays = defaultRetryDelays
		p.http = opts.HTTPClient
		if p.http == nil {
			p.http = transport.NewClient(transport.ClientOptions{UserAgent: opts.UserAgent})
		}
		p.userAgent = opts.UserAgent
		if p.userAgent == "" {
			p.userAgent = "vyom"
		}
	case SourceLogpush:
		bucket, err := logbucket.New(ctx, ProviderName, s.Bucket, opts)
		if err != nil {
			return nil, err
		}
		p.bucket = bucket
		p.settings.Bucket = bucket.Settings()
	}
	return p, nil
}

// Name implements cdn.Provider.
func (p *Provider) Name() string { return ProviderName }

// Settings returns the connector's validated settings.
func (p *Provider) Settings() Settings { return p.settings }

// Close implements io.Closer. Connections belong to the shared HTTP client.
func (p *Provider) Close() error { return nil }

// Capabilities implements cdn.Capabilities.
func (p *Provider) Capabilities() []cdn.Capability {
	return []cdn.Capability{cdn.CapabilityURLDetail}
}

// Granularity implements cdn.Capabilities. Both sources can resolve far
// finer than an hour; an hour is what Vyom needs.
func (p *Provider) Granularity() cdn.Granularity { return cdn.GranularityHourly }

// Ping checks the credentials and that traffic can be read: with graphql,
// that every zone is readable and has the dataset; with logpush, that the
// bucket holds at least one log file.
func (p *Provider) Ping(ctx context.Context) error {
	if p.settings.Source == SourceLogpush {
		return p.pingLogpush(ctx)
	}
	return p.pingGraphQL(ctx)
}

// FetchTraffic implements cdn.Provider. Records are aggregated over the
// window, one per URL, sorted by URL.
func (p *Provider) FetchTraffic(ctx context.Context, start, end time.Time) ([]models.TrafficRecord, error) {
	w := models.NewTimeWindow(start, end)
	if err := w.Validate(); err != nil {
		return nil, providererr.Configuration(ProviderName, "FetchTraffic", err.Error())
	}
	if p.settings.Source == SourceLogpush {
		return p.fetchLogpush(ctx, w)
	}
	return p.fetchGraphQL(ctx, w)
}

// urlFor builds the URL traffic for host and path counts towards, or "" when
// there is no host to build it from.
func (p *Provider) urlFor(host, path string) string {
	if p.settings.PublicBaseURL != nil {
		return p.settings.PublicBaseURL.String() + path
	}
	if host == "" {
		return ""
	}
	return p.settings.URLScheme + "://" + strings.ToLower(host) + path
}

// tally adds traffic up per URL over a window.
type tally struct {
	w     models.TimeWindow
	byURL map[string]*models.TrafficRecord
}

func newTally(w models.TimeWindow) *tally {
	return &tally{w: w, byURL: map[string]*models.TrafficRecord{}}
}

func (t *tally) add(u, path string, requests, bytes int64, contentType string) {
	r, ok := t.byURL[u]
	if !ok {
		r = &models.TrafficRecord{URL: u, StartTime: t.w.Start, EndTime: t.w.End, Provider: ProviderName}
		if f := models.MediaFromPath(path); f.IsKnown() {
			r.Format = f.String()
		}
		t.byURL[u] = r
	}
	r.Requests += requests
	r.BytesDelivered += bytes
	if r.ContentType == "" {
		r.ContentType = contentType
	}
}

// merge folds other in. Callers serialize it.
func (t *tally) merge(other *tally) {
	for u, r := range other.byURL {
		have, ok := t.byURL[u]
		if !ok {
			t.byURL[u] = r
			continue
		}
		have.Requests += r.Requests
		have.BytesDelivered += r.BytesDelivered
		if have.ContentType == "" {
			have.ContentType = r.ContentType
		}
	}
}

func (t *tally) records() []models.TrafficRecord {
	out := make([]models.TrafficRecord, 0, len(t.byURL))
	for _, r := range t.byURL {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].URL < out[j].URL })
	return out
}
