package cloudflare

// The GraphQL source reads the httpRequestsAdaptiveGroups dataset of the
// GraphQL Analytics API (developers.cloudflare.com/analytics/graphql-api).
//
// A zone's plan decides how far back the dataset goes (notOlderThan), how
// long a window one query may cover (maxDuration) and how many groups a
// query returns (maxPageSize). The connector reads those limits from the
// zone's settings node first, then queries the window in chunks no longer
// than maxDuration, grouped by hostname and path and ordered by bytes. The
// API has no cursor: a chunk whose answer fills a page may be missing URLs,
// so it is split in half and each half queried again, down to
// minChunk. A chunk that still fills a page at that size keeps its top
// groups, and the fetch is marked partial.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

const (
	// maxPageSize is the most groups one query asks for; a plan may allow
	// fewer.
	maxPageSize = 10000
	// maxChunk is the longest window one query covers; a plan may allow
	// less.
	maxChunk = 24 * time.Hour
	// minChunk is the shortest window a full chunk is split down to.
	minChunk = 15 * time.Minute
	// maxResponseBytes bounds a response; 10,000 groups are a few MB.
	maxResponseBytes = 64 << 20
	// maxErrorBytes bounds how much of an error body is read.
	maxErrorBytes = 64 << 10
)

const settingsQuery = `query VyomDatasetLimits($zoneTag: string) {
  viewer {
    zones(filter: {zoneTag: $zoneTag}) {
      settings {
        httpRequestsAdaptiveGroups { enabled maxDuration maxPageSize notOlderThan }
      }
    }
  }
}`

// groupsQueryFormat takes the page size. requestSource "eyeball" keeps
// requests from visitors and leaves out Cloudflare's own (Workers
// subrequests, health checks).
const groupsQueryFormat = `query VyomTraffic($zoneTag: string, $filter: ZoneHttpRequestsAdaptiveGroupsFilter_InputObject) {
  viewer {
    zones(filter: {zoneTag: $zoneTag}) {
      httpRequestsAdaptiveGroups(limit: %d, filter: $filter, orderBy: [sum_edgeResponseBytes_DESC]) {
        count
        sum { edgeResponseBytes }
        dimensions { clientRequestHTTPHost clientRequestPath }
      }
    }
  }
}`

// datasetLimits is the httpRequestsAdaptiveGroups part of a zone's settings.
// Durations are in seconds.
type datasetLimits struct {
	Enabled      bool  `json:"enabled"`
	MaxDuration  int64 `json:"maxDuration"`
	MaxPageSize  int   `json:"maxPageSize"`
	NotOlderThan int64 `json:"notOlderThan"`
}

// group is one hostname and path with its traffic.
type group struct {
	Count int64 `json:"count"`
	Sum   struct {
		EdgeResponseBytes int64 `json:"edgeResponseBytes"`
	} `json:"sum"`
	Dimensions struct {
		Host string `json:"clientRequestHTTPHost"`
		Path string `json:"clientRequestPath"`
	} `json:"dimensions"`
}

func (p *Provider) pingGraphQL(ctx context.Context) error {
	for _, zone := range p.settings.ZoneIDs {
		lim, err := p.limits(ctx, "Ping", zone)
		if err != nil {
			return err
		}
		if !lim.Enabled {
			return notEnabled("Ping", zone)
		}
	}
	return nil
}

func notEnabled(op, zone string) error {
	return providererr.Unsupported(ProviderName, op, fmt.Sprintf(
		"zone %s has no httpRequestsAdaptiveGroups analytics on its plan; use source %q if the account has Logpush",
		zone, SourceLogpush))
}

func (p *Provider) fetchGraphQL(ctx context.Context, w models.TimeWindow) ([]models.TrafficRecord, error) {
	const op = "FetchTraffic"
	t := newTally(w)
	var capped []string
	for _, zone := range p.settings.ZoneIDs {
		lim, err := p.limits(ctx, op, zone)
		if err != nil {
			return nil, err
		}
		if !lim.Enabled {
			return nil, notEnabled(op, zone)
		}
		if lim.NotOlderThan > 0 {
			oldest := p.now().UTC().Add(-time.Duration(lim.NotOlderThan) * time.Second)
			if w.Start.Before(oldest) {
				return nil, providererr.Configuration(ProviderName, op, fmt.Sprintf(
					"zone %s's plan keeps request analytics for %s; start %s is before %s",
					zone, days(lim.NotOlderThan), w.Start.Format(time.RFC3339), oldest.Format(time.RFC3339)))
			}
		}
		chunk := maxChunk
		if d := time.Duration(lim.MaxDuration) * time.Second; d > 0 && d < chunk {
			chunk = d
		}
		page := maxPageSize
		if lim.MaxPageSize > 0 && lim.MaxPageSize < page {
			page = lim.MaxPageSize
		}
		for from := w.Start; from.Before(w.End); {
			to := from.Add(chunk)
			if to.After(w.End) {
				to = w.End
			}
			if err := p.queryRange(ctx, op, zone, from, to, page, t, &capped); err != nil {
				return nil, err
			}
			from = to
		}
	}

	records := t.records()
	if len(capped) > 0 {
		return records, providererr.New(providererr.KindPagination, ProviderName, op, nil,
			providererr.WithMessage(fmt.Sprintf(
				"%d stretch(es) of the window still had more URLs than Cloudflare returns per query (first: %s); "+
					"the most requested URLs are counted but less-requested ones there are missing", len(capped), capped[0])))
	}
	return records, nil
}

// queryRange adds the traffic of [from, to) to t, splitting the range while
// an answer fills a page.
func (p *Provider) queryRange(ctx context.Context, op, zone string, from, to time.Time, page int, t *tally, capped *[]string) error {
	rows, err := p.groups(ctx, op, zone, from, to, page)
	if err != nil {
		return err
	}
	if len(rows) >= page {
		if mid := from.Add(to.Sub(from) / 2).Truncate(time.Second); to.Sub(from) > minChunk && mid.After(from) {
			p.log.Debug("cloudflare query filled a page, splitting", "zone", zone,
				"from", from.Format(time.RFC3339), "to", to.Format(time.RFC3339))
			if err := p.queryRange(ctx, op, zone, from, mid, page, t, capped); err != nil {
				return err
			}
			return p.queryRange(ctx, op, zone, mid, to, page, t, capped)
		}
		*capped = append(*capped, fmt.Sprintf("zone %s %s to %s", zone, from.Format(time.RFC3339), to.Format(time.RFC3339)))
	}
	for _, g := range rows {
		path := g.Dimensions.Path
		if !strings.HasPrefix(path, "/") {
			continue
		}
		u := p.urlFor(g.Dimensions.Host, path)
		if u == "" {
			continue
		}
		t.add(u, path, g.Count, g.Sum.EdgeResponseBytes, "")
	}
	return nil
}

// limits reads the dataset's limits for zone. It is also the cheapest way to
// prove the token can read the zone.
func (p *Provider) limits(ctx context.Context, op, zone string) (datasetLimits, error) {
	var data struct {
		Viewer struct {
			Zones []struct {
				Settings struct {
					Groups *datasetLimits `json:"httpRequestsAdaptiveGroups"`
				} `json:"settings"`
			} `json:"zones"`
		} `json:"viewer"`
	}
	if err := p.graphql(ctx, op, settingsQuery, map[string]any{"zoneTag": zone}, &data); err != nil {
		return datasetLimits{}, err
	}
	if len(data.Viewer.Zones) == 0 {
		return datasetLimits{}, zoneNotReadable(op, zone)
	}
	if g := data.Viewer.Zones[0].Settings.Groups; g != nil {
		return *g, nil
	}
	return datasetLimits{}, nil
}

func (p *Provider) groups(ctx context.Context, op, zone string, from, to time.Time, page int) ([]group, error) {
	var data struct {
		Viewer struct {
			Zones []struct {
				Groups []group `json:"httpRequestsAdaptiveGroups"`
			} `json:"zones"`
		} `json:"viewer"`
	}
	vars := map[string]any{
		"zoneTag": zone,
		"filter": map[string]any{
			"datetime_geq":  from.UTC().Format(time.RFC3339),
			"datetime_lt":   to.UTC().Format(time.RFC3339),
			"requestSource": "eyeball",
		},
	}
	if err := p.graphql(ctx, op, fmt.Sprintf(groupsQueryFormat, page), vars, &data); err != nil {
		return nil, err
	}
	if len(data.Viewer.Zones) == 0 {
		return nil, zoneNotReadable(op, zone)
	}
	return data.Viewer.Zones[0].Groups, nil
}

func zoneNotReadable(op, zone string) error {
	return providererr.New(providererr.KindAuthorization, ProviderName, op, nil, providererr.WithMessage(fmt.Sprintf(
		"zone %s was not found, or the API token cannot read it: the token needs Zone > Analytics > Read on this zone", zone)))
}

func days(seconds int64) string {
	d := seconds / 86400
	if d == 1 {
		return "1 day"
	}
	if d > 1 {
		return fmt.Sprintf("%d days", d)
	}
	return (time.Duration(seconds) * time.Second).String()
}

// gqlResponse is a GraphQL response envelope.
type gqlResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []gqlError      `json:"errors"`
}

type gqlError struct {
	Message string `json:"message"`
}

// graphql runs one query and decodes its data into out, retrying rate
// limits, 5xx and network errors.
func (p *Provider) graphql(ctx context.Context, op, query string, vars map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return providererr.Internal(ProviderName, op, err)
	}
	for attempt := 0; ; attempt++ {
		retryAfter, err := p.postOnce(ctx, op, body, out)
		if err == nil {
			return nil
		}
		if attempt >= len(p.retryDelays) || !providererr.Retryable(err) ||
			providererr.Is(err, providererr.KindMalformedResponse) {
			return err
		}
		delay := max(p.retryDelays[attempt], retryAfter)
		p.log.Warn("cloudflare request failed, retrying", "op", op, "attempt", attempt+1,
			"delay", delay.String(), "error", providererr.Summarize(err).Message)
		select {
		case <-ctx.Done():
			return providererr.Wrap(ctx.Err(), ProviderName, op, providererr.KindCancelled)
		case <-time.After(delay):
		}
	}
}

func (p *Provider) postOnce(ctx context.Context, op string, body []byte, out any) (time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.settings.APIURL.String(), bytes.NewReader(body))
	if err != nil {
		return 0, providererr.Internal(ProviderName, op, err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", p.userAgent)

	resp, err := p.http.Do(req)
	if err != nil {
		return 0, p.transportError(op, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
		d := retryDelay(resp.Header, p.now())
		return d, p.httpError(op, resp.StatusCode, raw, d)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return 0, p.transportError(op, err)
	}
	if len(raw) > maxResponseBytes {
		return 0, providererr.New(providererr.KindMalformedResponse, ProviderName, op, nil,
			providererr.WithMessage(fmt.Sprintf("response larger than %d bytes", maxResponseBytes)))
	}
	var env gqlResponse
	if err := json.Unmarshal(raw, &env); err != nil {
		return 0, providererr.New(providererr.KindMalformedResponse, ProviderName, op, err,
			providererr.WithMessage("response is not valid GraphQL JSON"))
	}
	if len(env.Errors) > 0 {
		return 0, p.queryError(op, env.Errors)
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return 0, providererr.New(providererr.KindMalformedResponse, ProviderName, op, nil,
			providererr.WithMessage("response has no data"))
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return 0, providererr.New(providererr.KindMalformedResponse, ProviderName, op, err,
			providererr.WithMessage("response data does not have the expected shape: "+err.Error()))
	}
	return 0, nil
}
