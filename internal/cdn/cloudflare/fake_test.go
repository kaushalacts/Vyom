package cloudflare

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const fakeToken = "cf-api-token-ShouldNeverLeak-0123456789abcdef"

// fakeHit is one request in the fake analytics data.
type fakeHit struct {
	zone   string
	when   time.Time
	host   string
	path   string
	bytes  int64
	source string // requestSource; "" means eyeball
}

// fakeGraphQL answers the two queries the connector sends, the settings
// query and the httpRequestsAdaptiveGroups query, the way the GraphQL
// Analytics API does: groups are filtered by zone, datetime and
// requestSource, ordered by bytes and cut to the query's limit.
type fakeGraphQL struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	limits   map[string]*datasetLimits // by zone; missing zone = not readable
	hits     []fakeHit
	fail429  int      // answer the next N requests with 429
	gqlError string   // answer every query with this GraphQL error
	garbage  bool     // answer with a body that is not JSON
	queries  []string // "settings" or "groups <from> <to>"
}

func newFakeGraphQL(t *testing.T, zones ...string) *fakeGraphQL {
	t.Helper()
	f := &fakeGraphQL{t: t, limits: map[string]*datasetLimits{}}
	for _, z := range zones {
		f.limits[z] = &datasetLimits{Enabled: true, MaxDuration: 86400, MaxPageSize: 10000, NotOlderThan: 30 * 86400}
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGraphQL) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.queries...)
}

var limitRe = regexp.MustCompile(`httpRequestsAdaptiveGroups\(limit: (\d+),`)

func (f *fakeGraphQL) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer "+fakeToken {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`))
		return
	}
	if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var req struct {
		Query     string `json:"query"`
		Variables struct {
			ZoneTag string `json:"zoneTag"`
			Filter  struct {
				Geq    string `json:"datetime_geq"`
				Lt     string `json:"datetime_lt"`
				Source string `json:"requestSource"`
			} `json:"filter"`
		} `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail429 > 0 {
		f.fail429--
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"errors":[{"message":"rate limiter budget depleted"}]}`))
		return
	}
	if f.garbage {
		_, _ = w.Write([]byte("<html>oops</html>"))
		return
	}
	if f.gqlError != "" {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "errors": []any{map[string]any{"message": f.gqlError}}})
		return
	}

	lim, readable := f.limits[req.Variables.ZoneTag]
	zones := []any{}
	switch {
	case strings.Contains(req.Query, "VyomDatasetLimits"):
		f.queries = append(f.queries, "settings")
		if readable {
			zones = append(zones, map[string]any{"settings": map[string]any{"httpRequestsAdaptiveGroups": lim}})
		}
	case strings.Contains(req.Query, "VyomTraffic"):
		from, err1 := time.Parse(time.RFC3339, req.Variables.Filter.Geq)
		to, err2 := time.Parse(time.RFC3339, req.Variables.Filter.Lt)
		m := limitRe.FindStringSubmatch(req.Query)
		if err1 != nil || err2 != nil || m == nil || req.Variables.Filter.Source != "eyeball" {
			f.t.Errorf("bad traffic query: %+v", req.Variables)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.queries = append(f.queries, "groups "+req.Variables.Filter.Geq+" "+req.Variables.Filter.Lt)
		if readable {
			limit, _ := strconv.Atoi(m[1])
			zones = append(zones, map[string]any{"httpRequestsAdaptiveGroups": f.groups(req.Variables.ZoneTag, from, to, limit)})
		}
	default:
		f.t.Errorf("unexpected query %q", req.Query)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"viewer": map[string]any{"zones": zones}}, "errors": nil})
}

func (f *fakeGraphQL) groups(zone string, from, to time.Time, limit int) []map[string]any {
	type key struct{ host, path string }
	type agg struct{ count, bytes int64 }
	byKey := map[key]*agg{}
	for _, h := range f.hits {
		if h.zone != zone || h.when.Before(from) || !h.when.Before(to) || (h.source != "" && h.source != "eyeball") {
			continue
		}
		k := key{h.host, h.path}
		if byKey[k] == nil {
			byKey[k] = &agg{}
		}
		byKey[k].count++
		byKey[k].bytes += h.bytes
	}
	keys := make([]key, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return byKey[keys[i]].bytes > byKey[keys[j]].bytes })
	if len(keys) > limit {
		keys = keys[:limit]
	}
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{
			"count":      byKey[k].count,
			"sum":        map[string]any{"edgeResponseBytes": byKey[k].bytes},
			"dimensions": map[string]any{"clientRequestHTTPHost": k.host, "clientRequestPath": k.path},
		})
	}
	return out
}
