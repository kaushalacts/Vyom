// Package cloudfront implements cdn.Provider for Amazon CloudFront.
//
// CloudFront has no API that reports traffic per URL, so the connector reads
// the distribution's standard access logs from the S3 bucket CloudFront
// delivers them to. A log file is named
//
//	<prefix><distribution ID>.<YYYY-MM-DD-HH>.<unique ID>.gz
//
// where the hour is the UTC hour of the requests it holds. A fetch lists the
// files for the hours of the window (and one hour either side, since a file
// can hold a few requests from a neighbouring hour), reads them concurrently
// and adds up requests and sc-bytes per URL, counting only requests whose
// timestamp falls inside the window.
//
// The URL is https://<viewer host><cs-uri-stem>: the hostname the viewer
// asked for (x-host-header), falling back to the distribution's domain
// (cs(Host)). The query string is ignored, so every variant of an image adds
// up to one URL. public_base_url replaces scheme and host.
//
// A file that cannot be read as a log is skipped; FetchTraffic then returns
// what it gathered together with a providererr.KindPagination error so the
// scan is marked partial.
package cloudfront

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/cdn/logbucket"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/transport"
	"github.com/kaushalacts/vyom/pkg/models"
)

// ProviderName is the value of Name() and of TrafficRecord.Provider.
const ProviderName = string(models.ProviderCloudFront)

const (
	// defaultConcurrency is how many log files are read at once. It is the
	// connector's own option rather than FactoryOptions.Concurrency, which
	// the CLI fills from the image optimizer's setting.
	defaultConcurrency = 8
	// deliveryDelay is how late CloudFront usually delivers a log file.
	deliveryDelay = time.Hour
)

// Provider reads CloudFront standard logs from S3.
type Provider struct {
	settings Settings
	bucket   *logbucket.Client
	log      transport.Logger
	now      func() time.Time
}

var (
	_ cdn.Provider     = (*Provider)(nil)
	_ cdn.Pinger       = (*Provider)(nil)
	_ cdn.Capabilities = (*Provider)(nil)
)

// New constructs a connector. It matches cdn.Factory and performs no network
// I/O; with default auth it reads the shared AWS config files.
func New(ctx context.Context, opts cdn.FactoryOptions) (cdn.Provider, error) {
	s, err := ParseSettings(opts.Config)
	if err != nil {
		return nil, err
	}
	bucket, err := logbucket.New(ctx, ProviderName, s.Settings, opts)
	if err != nil {
		return nil, err
	}
	s.Settings = bucket.Settings()
	p := &Provider{settings: s, bucket: bucket, log: opts.Log, now: time.Now}
	if p.log == nil {
		p.log = transport.NopLogger()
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

// Granularity implements cdn.Capabilities: log files are per hour.
func (p *Provider) Granularity() cdn.Granularity { return cdn.GranularityHourly }

// Ping lists one log file per distribution. It needs the same s3:ListBucket
// permission a fetch does, and fails when no log has been delivered yet.
func (p *Provider) Ping(ctx context.Context) error {
	for _, id := range p.settings.DistributionIDs {
		prefix := p.settings.Prefix + id + "."
		found, err := p.bucket.Any(ctx, prefix)
		if err != nil {
			return err
		}
		if !found {
			return providererr.New(providererr.KindNotFound, ProviderName, "Ping", nil, providererr.WithMessage(fmt.Sprintf(
				"no CloudFront logs under s3://%s/%s: check that standard logging is on for distribution %s, "+
					"with this bucket and prefix (logs arrive up to an hour after the first request)",
				p.settings.Bucket, prefix, id)))
		}
	}
	return nil
}

// FetchTraffic implements cdn.Provider. Records are aggregated over the
// window, one per URL, sorted by URL.
func (p *Provider) FetchTraffic(ctx context.Context, start, end time.Time) ([]models.TrafficRecord, error) {
	const op = "FetchTraffic"
	w := models.NewTimeWindow(start, end)
	if err := w.Validate(); err != nil {
		return nil, providererr.Configuration(ProviderName, op, err.Error())
	}
	if w.End.After(p.now().Add(-deliveryDelay)) {
		p.log.Warn("cloudfront delivers logs up to an hour late; the end of the window may be incomplete",
			"window_end", w.End.Format(time.RFC3339))
	}

	files, err := p.listFiles(ctx, w)
	if err != nil {
		return nil, err
	}

	agg := newAggregator(p.settings, w)
	var (
		mu      sync.Mutex
		skipped int
	)
	bad, err := p.bucket.ReadAll(ctx, files, p.settings.Concurrency, func(_ string, r io.Reader) error {
		// Each file goes into a fresh partial aggregate, so a file that
		// fails half way contributes nothing.
		part := map[string]*models.TrafficRecord{}
		st, err := parseLog(r, p.settings.PublicBaseURL == nil, func(e logEntry) { agg.add(part, e) })
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		agg.merge(part)
		skipped += st.skipped
		return nil
	})
	if err != nil {
		return nil, err
	}
	if skipped > 0 {
		p.log.Warn("skipped unreadable cloudfront log lines", "lines", skipped)
	}
	p.log.Debug("cloudfront logs read", "files", len(files), "urls", len(agg.byURL))

	records := agg.records()
	if len(bad) > 0 {
		sort.Strings(bad)
		return records, providererr.New(providererr.KindPagination, ProviderName, op, nil,
			providererr.WithMessage(fmt.Sprintf(
				"%d of %d CloudFront log files could not be read as standard logs (first: %s); "+
					"traffic in them is missing", len(bad), len(files), bad[0])))
	}
	return records, nil
}

// listFiles returns the log files whose hour overlaps the window, give or
// take an hour, for every distribution.
func (p *Provider) listFiles(ctx context.Context, w models.TimeWindow) ([]string, error) {
	first := w.Start.Truncate(time.Hour).Add(-time.Hour)
	last := w.End.Add(-time.Nanosecond).Truncate(time.Hour).Add(time.Hour)
	var files []string
	for _, id := range p.settings.DistributionIDs {
		for day := first.Truncate(24 * time.Hour); !day.After(last); day = day.Add(24 * time.Hour) {
			prefix := p.settings.Prefix + id + "." + day.Format("2006-01-02") + "-"
			err := p.bucket.List(ctx, prefix, func(key string) {
				rest, found := strings.CutPrefix(key, prefix)
				if !found {
					return
				}
				hour, ok := fileHour(day, rest)
				if ok && !hour.Before(first) && !hour.After(last) {
					files = append(files, key)
				}
			})
			if err != nil {
				return nil, err
			}
		}
	}
	return files, nil
}

// fileHour reads the hour from the part of a log key after "YYYY-MM-DD-".
func fileHour(day time.Time, rest string) (time.Time, bool) {
	hh, _, ok := strings.Cut(rest, ".")
	if !ok || len(hh) != 2 {
		return time.Time{}, false
	}
	h, err := strconv.Atoi(hh)
	if err != nil || h < 0 || h > 23 {
		return time.Time{}, false
	}
	return day.Add(time.Duration(h) * time.Hour), true
}

// aggregator adds log entries up per URL.
type aggregator struct {
	s     Settings
	w     models.TimeWindow
	byURL map[string]*models.TrafficRecord
}

func newAggregator(s Settings, w models.TimeWindow) *aggregator {
	return &aggregator{s: s, w: w, byURL: map[string]*models.TrafficRecord{}}
}

// url builds the URL an entry counts towards, or "" when it has no host.
func (a *aggregator) url(e logEntry) string {
	if a.s.PublicBaseURL != nil {
		return a.s.PublicBaseURL.String() + e.path
	}
	if e.host == "" {
		return ""
	}
	return a.s.URLScheme + "://" + e.host + e.path
}

// add counts e into part when it falls inside the window. It only reads the
// aggregator, so concurrent readers can call it.
func (a *aggregator) add(part map[string]*models.TrafficRecord, e logEntry) {
	if !a.w.Contains(e.when) {
		return
	}
	u := a.url(e)
	if u == "" {
		return
	}
	r, ok := part[u]
	if !ok {
		r = &models.TrafficRecord{URL: u, StartTime: a.w.Start, EndTime: a.w.End, Provider: ProviderName}
		if f := models.MediaFromPath(e.path); f.IsKnown() {
			r.Format = f.String()
		}
		part[u] = r
	}
	r.Requests++
	r.BytesDelivered += e.bytes
	if r.ContentType == "" {
		r.ContentType = e.contentType
	}
}

// merge folds a file's partial aggregate in. Callers serialize it.
func (a *aggregator) merge(part map[string]*models.TrafficRecord) {
	for u, r := range part {
		have, ok := a.byURL[u]
		if !ok {
			a.byURL[u] = r
			continue
		}
		have.Requests += r.Requests
		have.BytesDelivered += r.BytesDelivered
		if have.ContentType == "" {
			have.ContentType = r.ContentType
		}
	}
}

func (a *aggregator) records() []models.TrafficRecord {
	out := make([]models.TrafficRecord, 0, len(a.byURL))
	for _, r := range a.byURL {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].URL < out[j].URL })
	return out
}
