// Package akamai implements cdn.Provider using Akamai's Reporting API.
//
// Per-URL traffic is only available from the v1 URL reports; the v2 traffic
// reports have no URL dimension. A fetch therefore runs two reports over the
// same window and joins them by URL:
//
//   - urlbytes-by-url (metric allEdgeBytes): bytes served to end users
//   - urlhits-by-url  (metric allEdgeHits):  requests served to end users
//
// Both are top-N reports capped at 25,000 URLs with no paging. When a report
// hits the cap, FetchTraffic returns what it got together with a
// providererr.KindPagination error, so the scan can be marked partial.
//
// Requests are signed with EdgeGrid using Akamai's own signer.
package akamai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/akamai/AkamaiOPEN-edgegrid-golang/v12/pkg/edgegrid"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/transport"
	"github.com/kaushalacts/vyom/pkg/models"
)

// ProviderName is the value of Name() and of TrafficRecord.Provider.
const ProviderName = string(models.ProviderAkamai)

const (
	reportBytes   = "urlbytes-by-url"
	reportHits    = "urlhits-by-url"
	metricBytes   = "allEdgeBytes"
	metricHits    = "allEdgeHits"
	reportVersion = "1"
	urlDimension  = "hostname.url"

	// maxRowLimit is the most rows (URLs) a URL report returns.
	maxRowLimit = 25000
	// dataRetention is how far back URL report data exists.
	dataRetention = 92 * 24 * time.Hour
	// maxResponseBytes bounds a report body; 25k rows are a few MB at most.
	maxResponseBytes = 64 << 20
	// maxErrorBytes bounds how much of an error body is read.
	maxErrorBytes = 64 << 10
)

// defaultRetryDelays: three retries for rate limits, 5xx and network errors.
// Akamai blocks a client for up to a minute after a 429.
var defaultRetryDelays = []time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second}

// Provider is an Akamai Reporting API connector.
type Provider struct {
	settings    Settings
	signer      edgegrid.Config
	http        transport.Doer
	userAgent   string
	redactor    *providererr.Redactor
	log         transport.Logger
	now         func() time.Time
	retryDelays []time.Duration
}

var (
	_ cdn.Provider     = (*Provider)(nil)
	_ cdn.Pinger       = (*Provider)(nil)
	_ cdn.Capabilities = (*Provider)(nil)
)

// New constructs a connector. It matches cdn.Factory and performs no I/O.
func New(_ context.Context, opts cdn.FactoryOptions) (cdn.Provider, error) {
	s, err := ParseSettings(opts.Config)
	if err != nil {
		return nil, err
	}
	if opts.Resolver == nil {
		return nil, providererr.Internal(ProviderName, "New", fmt.Errorf("nil SecretResolver"))
	}
	lookup := func(ref, env string) (string, error) {
		v, ok := opts.Resolver.Lookup(env)
		if !ok || strings.TrimSpace(v) == "" {
			return "", providererr.Configuration(ProviderName, "New",
				fmt.Sprintf("environment variable %s (credential %s) is not set", env, ref))
		}
		return strings.TrimSpace(v), nil
	}
	clientToken, err := lookup("client_token_env", s.ClientTokenEnv)
	if err != nil {
		return nil, err
	}
	clientSecret, err := lookup("client_secret_env", s.ClientSecretEnv)
	if err != nil {
		return nil, err
	}
	accessToken, err := lookup("access_token_env", s.AccessTokenEnv)
	if err != nil {
		return nil, err
	}

	p := &Provider{
		settings: s,
		signer: edgegrid.Config{
			Host:         s.APIBase.Host,
			ClientToken:  clientToken,
			ClientSecret: clientSecret,
			AccessToken:  accessToken,
			AccountKey:   s.AccountSwitchKey,
			// Must be set: with 0 the signer hashes POST bodies as empty and
			// Akamai rejects every signature.
			MaxBody: edgegrid.MaxBodySize,
		},
		http:        opts.HTTPClient,
		userAgent:   opts.UserAgent,
		redactor:    providererr.NewRedactor(clientSecret, clientToken, accessToken),
		log:         opts.Log,
		now:         time.Now,
		retryDelays: defaultRetryDelays,
	}
	if p.http == nil {
		p.http = transport.NewClient(transport.ClientOptions{UserAgent: opts.UserAgent})
	}
	if p.log == nil {
		p.log = transport.NopLogger()
	}
	if p.userAgent == "" {
		p.userAgent = "vyom"
	}
	return p, nil
}

// Name implements cdn.Provider.
func (p *Provider) Name() string { return ProviderName }

// Settings returns the connector's validated settings.
func (p *Provider) Settings() Settings { return p.settings }

// Close implements io.Closer.
func (p *Provider) Close() error { return nil }

// Capabilities implements cdn.Capabilities.
func (p *Provider) Capabilities() []cdn.Capability {
	return []cdn.Capability{cdn.CapabilityURLDetail}
}

// Granularity implements cdn.Capabilities. URL reports support DAY, WEEK and
// MONTH intervals only.
func (p *Provider) Granularity() cdn.Granularity { return cdn.GranularityDaily }

// Ping requests one row of yesterday's hits report. It proves the
// credentials, the Reporting API grant and the CP codes in one call.
func (p *Provider) Ping(ctx context.Context) error {
	end := p.now().UTC().Truncate(24 * time.Hour)
	_, _, err := p.report(ctx, "Ping", reportHits, metricHits, end.Add(-24*time.Hour), end, 1)
	return err
}

// FetchTraffic implements cdn.Provider. Records are aggregated over the whole
// window, one per URL, sorted by URL.
func (p *Provider) FetchTraffic(ctx context.Context, start, end time.Time) ([]models.TrafficRecord, error) {
	const op = "FetchTraffic"
	w := models.NewTimeWindow(start, end)
	if err := w.Validate(); err != nil {
		return nil, providererr.Configuration(ProviderName, op, err.Error())
	}
	if oldest := p.now().UTC().Add(-dataRetention); w.Start.Before(oldest) {
		return nil, providererr.Configuration(ProviderName, op,
			fmt.Sprintf("Akamai keeps URL report data for 92 days; start %s is before %s",
				w.Start.Format(time.DateOnly), oldest.Format(time.DateOnly)))
	}

	bytesRows, bytesMeta, err := p.report(ctx, op, reportBytes, metricBytes, w.Start, w.End, p.settings.RowLimit)
	if err != nil {
		return nil, err
	}
	hitsRows, hitsMeta, err := p.report(ctx, op, reportHits, metricHits, w.Start, w.End, p.settings.RowLimit)
	if err != nil {
		return nil, err
	}

	byURL := make(map[string]*models.TrafficRecord, len(bytesRows))
	get := func(raw string) *models.TrafficRecord {
		u := p.absoluteURL(raw)
		r, ok := byURL[u]
		if !ok {
			r = &models.TrafficRecord{URL: u, StartTime: w.Start, EndTime: w.End, Provider: ProviderName}
			if f := models.MediaFromPath(pathOf(u)); f.IsKnown() {
				r.Format = f.String()
			}
			byURL[u] = r
		}
		return r
	}
	for _, row := range bytesRows {
		get(row.url).BytesDelivered += row.value
	}
	for _, row := range hitsRows {
		get(row.url).Requests += row.value
	}

	records := make([]models.TrafficRecord, 0, len(byURL))
	for _, r := range byURL {
		records = append(records, *r)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].URL < records[j].URL })

	for _, m := range []reportMetadata{bytesMeta, hitsMeta} {
		if m.AvailableDataEnds != nil && *m.AvailableDataEnds != "" {
			p.log.Warn("akamai report data is not final for the whole window",
				"report", m.Name, "available_data_ends", *m.AvailableDataEnds)
		}
	}

	limit := p.settings.RowLimit
	if len(bytesRows) >= limit || len(hitsRows) >= limit {
		return records, providererr.New(providererr.KindPagination, ProviderName, op, nil,
			providererr.WithMessage(fmt.Sprintf(
				"Akamai URL reports return at most the top %d URLs and this window reached that limit; "+
					"less-requested URLs are missing and a URL may lack its bytes or hits figure. "+
					"Use a shorter window or fewer CP codes per provider", limit)))
	}
	return records, nil
}

// row is one URL and one metric value from a report.
type row struct {
	url   string
	value int64
}

type reportMetadata struct {
	Name              string  `json:"name"`
	RowCount          int     `json:"rowCount"`
	AvailableDataEnds *string `json:"availableDataEnds"`
}

type reportResponse struct {
	Metadata reportMetadata               `json:"metadata"`
	Data     []map[string]json.RawMessage `json:"data"`
}

type reportRequest struct {
	ObjectIDs []string `json:"objectIds"`
	Metrics   []string `json:"metrics"`
	Limit     int      `json:"limit"`
}

// report runs one URL report and returns its rows.
func (p *Provider) report(ctx context.Context, op, name, metric string, start, end time.Time, limit int) ([]row, reportMetadata, error) {
	q := url.Values{}
	q.Set("start", start.UTC().Format(time.RFC3339))
	q.Set("end", end.UTC().Format(time.RFC3339))
	endpoint := p.settings.APIBase.String() + "/reporting-api/v1/reports/" + name +
		"/versions/" + reportVersion + "/report-data?" + q.Encode()
	body, err := json.Marshal(reportRequest{ObjectIDs: p.settings.CPCodes, Metrics: []string{metric}, Limit: limit})
	if err != nil {
		return nil, reportMetadata{}, providererr.Internal(ProviderName, op, err)
	}

	raw, err := p.post(ctx, op, endpoint, body)
	if err != nil {
		return nil, reportMetadata{}, err
	}

	var resp reportResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, reportMetadata{}, providererr.New(providererr.KindMalformedResponse, ProviderName, op, err,
			providererr.WithMessage(fmt.Sprintf("%s: response is not valid report JSON", name)))
	}
	if resp.Data == nil {
		return nil, reportMetadata{}, providererr.New(providererr.KindMalformedResponse, ProviderName, op, nil,
			providererr.WithMessage(fmt.Sprintf("%s: response has no data array", name)))
	}

	rows := make([]row, 0, len(resp.Data))
	for i, d := range resp.Data {
		var u string
		if err := json.Unmarshal(d[urlDimension], &u); err != nil || u == "" {
			return nil, reportMetadata{}, providererr.New(providererr.KindMalformedResponse, ProviderName, op, nil,
				providererr.WithMessage(fmt.Sprintf("%s: row %d has no %q", name, i, urlDimension)))
		}
		v, err := parseMetric(d[metric])
		if err != nil {
			return nil, reportMetadata{}, providererr.New(providererr.KindMalformedResponse, ProviderName, op, err,
				providererr.WithMessage(fmt.Sprintf("%s: row %d: %s: %v", name, i, metric, err)))
		}
		rows = append(rows, row{url: u, value: v})
	}
	if resp.Metadata.Name == "" {
		resp.Metadata.Name = name
	}
	return rows, resp.Metadata, nil
}

// parseMetric accepts Akamai's string-encoded numbers ("475") as well as
// plain JSON numbers, and treats a missing value as zero.
func parseMetric(raw json.RawMessage) (int64, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0, nil
	}
	s = strings.Trim(s, `"`)
	if s == "" {
		return 0, nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n < 0 {
			return 0, fmt.Errorf("negative value %d", n)
		}
		return n, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("not a non-negative number: %q", s)
	}
	return int64(f), nil
}

// post sends a signed POST, retrying rate limits, 5xx and network errors.
func (p *Provider) post(ctx context.Context, op, endpoint string, body []byte) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		data, retryAfter, err := p.postOnce(ctx, op, endpoint, body)
		if err == nil {
			return data, nil
		}
		if attempt >= len(p.retryDelays) || !providererr.Retryable(err) ||
			providererr.Is(err, providererr.KindMalformedResponse) {
			return nil, err
		}
		delay := p.retryDelays[attempt]
		if retryAfter > delay {
			delay = retryAfter
		}
		p.log.Warn("akamai request failed, retrying", "op", op, "attempt", attempt+1,
			"delay", delay.String(), "error", providererr.Summarize(err).Message)
		select {
		case <-ctx.Done():
			return nil, providererr.Wrap(ctx.Err(), ProviderName, op, providererr.KindCancelled)
		case <-time.After(delay):
		}
	}
}

func (p *Provider) postOnce(ctx context.Context, op, endpoint string, body []byte) ([]byte, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, 0, providererr.Internal(ProviderName, op, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", p.userAgent)
	p.signer.SignRequest(req)

	resp, err := p.http.Do(req)
	if err != nil {
		return nil, 0, p.transportError(op, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
		return nil, retryDelay(resp.Header, p.now()), p.httpError(op, resp.StatusCode, raw, resp.Header)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, 0, p.transportError(op, err)
	}
	if len(raw) > maxResponseBytes {
		return nil, 0, providererr.New(providererr.KindMalformedResponse, ProviderName, op, nil,
			providererr.WithMessage(fmt.Sprintf("response larger than %d bytes", maxResponseBytes)))
	}
	return raw, 0, nil
}

// absoluteURL turns a "hostname/path" report value into an absolute URL.
func (p *Provider) absoluteURL(raw string) string {
	if strings.Contains(raw, "://") {
		return raw
	}
	return p.settings.URLScheme + "://" + strings.TrimPrefix(raw, "/")
}

func pathOf(u string) string {
	if parsed, err := url.Parse(u); err == nil {
		return parsed.Path
	}
	return u
}
