package akamai

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	fakeClientToken  = "akab-client-token-0123456789abcdef"
	fakeClientSecret = "c2VjcmV0LWNsaWVudC1zZWNyZXQtdmFsdWU="
	fakeAccessToken  = "akab-access-token-0123456789abcdef"
)

// fakeURL is one URL's traffic in the fake reports.
type fakeURL struct {
	bytes, hits int64
}

// fakeReporting implements the parts of Akamai's Reporting API v1 the
// connector uses, as documented at techdocs.akamai.com/reporting/v1:
//
//	POST /reporting-api/v1/reports/{urlbytes-by-url|urlhits-by-url}/versions/1/report-data?start=&end=
//	body {"objectIds": [...], "metrics": [...], "limit": N}
//
// It verifies every request's EdgeGrid signature, independently of the
// signer under test.
type fakeReporting struct {
	t       *testing.T
	cpCodes map[string]bool
	urls    map[string]fakeURL // key: "hostname/path", as Akamai reports it

	mu               sync.Mutex
	requests         []fakeRequest
	fail429          int    // answer the next N requests with 429
	availableDataEnd string // when set, reported as metadata.availableDataEnds
	malformed        bool   // omit hostname.url from rows
	srv              *httptest.Server
}

type fakeRequest struct {
	path  string
	query map[string][]string
	body  reportRequest
}

func newFakeReporting(t *testing.T) *fakeReporting {
	t.Helper()
	f := &fakeReporting{
		t:       t,
		cpCodes: map[string]bool{"123456": true, "234567": true},
		urls:    map[string]fakeURL{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeReporting) seen() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRequest(nil), f.requests...)
}

func (f *fakeReporting) problem(w http.ResponseWriter, status int, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "/reporting-api/error-types/fake", "title": title, "detail": detail, "status": status,
	})
}

func (f *fakeReporting) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)

	if err := verifyEdgeGrid(r, body); err != nil {
		f.problem(w, http.StatusUnauthorized, "Not authorized", err.Error())
		return
	}

	f.mu.Lock()
	if f.fail429 > 0 {
		f.fail429--
		f.mu.Unlock()
		w.Header().Set("Retry-After", "0")
		f.problem(w, http.StatusTooManyRequests, "Rate Limit Exceeded", "You reached the limit for request count of 120")
		return
	}
	f.mu.Unlock()

	if r.Method != http.MethodPost {
		f.problem(w, http.StatusMethodNotAllowed, "Method not allowed", "")
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		f.problem(w, http.StatusUnsupportedMediaType, "Unsupported Media Type", "")
		return
	}
	var name string
	if _, err := fmt.Sscanf(r.URL.Path, "/reporting-api/v1/reports/%s", &name); err != nil {
		f.problem(w, http.StatusNotFound, "Not Found", "")
		return
	}
	name, rest, _ := strings.Cut(name, "/")
	if rest != "versions/1/report-data" {
		f.problem(w, http.StatusNotFound, "Not Found", "unknown report version")
		return
	}
	var metric string
	switch name {
	case "urlbytes-by-url":
		metric = "allEdgeBytes"
	case "urlhits-by-url":
		metric = "allEdgeHits"
	default:
		f.problem(w, http.StatusNotFound, "Not Found", "unknown report "+name)
		return
	}

	var req reportRequest
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		f.problem(w, http.StatusBadRequest, "Bad Request", "invalid body: "+err.Error())
		return
	}
	q := r.URL.Query()
	start, err1 := time.Parse(time.RFC3339, q.Get("start"))
	end, err2 := time.Parse(time.RFC3339, q.Get("end"))
	if err1 != nil || err2 != nil || !end.After(start) {
		f.problem(w, http.StatusBadRequest, "Bad Request", "start and end must be ISO 8601 and start < end")
		return
	}
	if len(req.ObjectIDs) == 0 {
		f.problem(w, http.StatusBadRequest, "Bad Request", "objectIds is required")
		return
	}
	for _, id := range req.ObjectIDs {
		if !f.cpCodes[id] {
			f.problem(w, http.StatusForbidden, "Forbidden", "Access is forbidden for requested object IDs: "+id)
			return
		}
	}
	if req.Limit < 1 || req.Limit > 25000 {
		f.problem(w, http.StatusBadRequest, "Bad Request", "limit must be 1-25000")
		return
	}

	f.mu.Lock()
	f.requests = append(f.requests, fakeRequest{path: r.URL.Path, query: q, body: req})
	type kv struct {
		url string
		v   int64
	}
	var rows []kv
	for u, d := range f.urls {
		v := d.bytes
		if metric == "allEdgeHits" {
			v = d.hits
		}
		rows = append(rows, kv{u, v})
	}
	malformed, avail := f.malformed, f.availableDataEnd
	f.mu.Unlock()

	// Top-N by the requested metric, like Akamai.
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].v != rows[j].v {
			return rows[i].v > rows[j].v
		}
		return rows[i].url < rows[j].url
	})
	if len(rows) > req.Limit {
		rows = rows[:req.Limit]
	}

	data := make([]map[string]string, 0, len(rows))
	for _, row := range rows {
		d := map[string]string{metric: strconv.FormatInt(row.v, 10)} // Akamai quotes numbers
		if !malformed {
			d["hostname.url"] = row.url
		}
		data = append(data, d)
	}
	meta := map[string]any{
		"name": name, "version": "1", "outputType": "FLAT", "groupBy": []string{"hostname.url"},
		"start": q.Get("start"), "end": q.Get("end"), "rowCount": len(data),
		"objectType": "cpcode", "objectIds": req.ObjectIDs,
		"availableDataEnds": nil, "suggestedRetryTime": nil,
	}
	if avail != "" {
		meta["availableDataEnds"] = avail
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"metadata": meta, "data": data, "summaryStatistics": map[string]any{}})
}

// verifyEdgeGrid checks an EG1-HMAC-SHA256 Authorization header against the
// documented algorithm (techdocs.akamai.com/developer/docs/authenticate-with-edgegrid):
//
//	signingKey = base64(HMAC-SHA256(client_secret, timestamp))
//	data       = method \t scheme \t host \t path?query \t headers \t contentHash \t authHeaderWithoutSignature
//	signature  = base64(HMAC-SHA256(signingKey, data))
func verifyEdgeGrid(r *http.Request, body []byte) error {
	h := r.Header.Get("Authorization")
	const prefix = "EG1-HMAC-SHA256 "
	if !strings.HasPrefix(h, prefix) {
		return fmt.Errorf("missing EdgeGrid authorization")
	}
	unsigned, sig, ok := strings.Cut(h, "signature=")
	if !ok || sig == "" {
		return fmt.Errorf("missing signature")
	}
	fields := map[string]string{}
	for _, kv := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(unsigned, prefix), ";"), ";") {
		k, v, _ := strings.Cut(kv, "=")
		fields[k] = v
	}
	if fields["client_token"] != fakeClientToken || fields["access_token"] != fakeAccessToken {
		return fmt.Errorf("unknown client or access token")
	}
	ts, err := time.Parse("20060102T15:04:05-0700", fields["timestamp"])
	if err != nil {
		return fmt.Errorf("bad timestamp")
	}
	if d := time.Since(ts); d > 5*time.Minute || d < -5*time.Minute {
		return fmt.Errorf("timestamp outside the allowed clock skew")
	}
	if fields["nonce"] == "" {
		return fmt.Errorf("missing nonce")
	}

	contentHash := ""
	if r.Method == http.MethodPost && len(body) > 0 {
		sum := sha256.Sum256(body)
		contentHash = base64.StdEncoding.EncodeToString(sum[:])
	}
	data := strings.Join([]string{
		r.Method, "http", r.Host, r.URL.RequestURI(), "", contentHash, unsigned,
	}, "\t")
	mac := func(key, msg string) string {
		m := hmac.New(sha256.New, []byte(key))
		m.Write([]byte(msg))
		return base64.StdEncoding.EncodeToString(m.Sum(nil))
	}
	want := mac(mac(fakeClientSecret, fields["timestamp"]), data)
	if !hmac.Equal([]byte(want), []byte(sig)) {
		return fmt.Errorf("signature mismatch")
	}
	return nil
}
