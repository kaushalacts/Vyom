package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Fake EdgeGrid credentials. They are the same obviously fake values the
// provider tests use, allow-listed by exact value in .gitleaks.toml.
const (
	fakeClientToken  = "akab-client-token-0123456789abcdef"
	fakeClientSecret = "c2VjcmV0LWNsaWVudC1zZWNyZXQtdmFsdWU="
	fakeAccessToken  = "akab-access-token-0123456789abcdef"
	fakeCPCode       = "123456"
)

// akamai implements the two Reporting API v1 URL reports Vyom reads, as
// documented at techdocs.akamai.com/reporting/v1:
//
//	POST /reporting-api/v1/reports/{urlbytes-by-url|urlhits-by-url}/versions/1/report-data?start=&end=
//
// Every request must carry a valid EdgeGrid signature for the fake
// credentials, so the demo exercises Vyom's real signing code.
type akamai struct{ ds *dataset }

type reportRequest struct {
	ObjectIDs []string `json:"objectIds"`
	Metrics   []string `json:"metrics"`
	Limit     int      `json:"limit"`
}

func (a *akamai) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err := verifyEdgeGrid(r, body); err != nil {
		problem(w, http.StatusUnauthorized, "Not authorized", err.Error())
		return
	}
	if r.Method != http.MethodPost {
		problem(w, http.StatusMethodNotAllowed, "Method not allowed", "")
		return
	}
	name, ok := strings.CutPrefix(r.URL.Path, "/reporting-api/v1/reports/")
	name, rest, _ := strings.Cut(name, "/")
	if !ok || rest != "versions/1/report-data" {
		problem(w, http.StatusNotFound, "Not Found", "")
		return
	}
	var metric string
	switch name {
	case "urlbytes-by-url":
		metric = "allEdgeBytes"
	case "urlhits-by-url":
		metric = "allEdgeHits"
	default:
		problem(w, http.StatusNotFound, "Not Found", "unknown report "+name)
		return
	}

	var req reportRequest
	if err := json.Unmarshal(body, &req); err != nil {
		problem(w, http.StatusBadRequest, "Bad Request", "invalid body: "+err.Error())
		return
	}
	q := r.URL.Query()
	start, err1 := time.Parse(time.RFC3339, q.Get("start"))
	end, err2 := time.Parse(time.RFC3339, q.Get("end"))
	if err1 != nil || err2 != nil || !end.After(start) {
		problem(w, http.StatusBadRequest, "Bad Request", "start and end must be ISO 8601 and start < end")
		return
	}
	for _, id := range req.ObjectIDs {
		if id != fakeCPCode {
			problem(w, http.StatusForbidden, "Forbidden", "Access is forbidden for requested object IDs: "+id)
			return
		}
	}
	if len(req.ObjectIDs) == 0 || req.Limit < 1 || req.Limit > 25000 {
		problem(w, http.StatusBadRequest, "Bad Request", "objectIds is required and limit must be 1-25000")
		return
	}

	type row struct {
		url string
		v   int64
	}
	var rows []row
	for _, t := range a.ds.traffic {
		hits := a.ds.hitsIn(t, start, end)
		v := int64(math.Round(hits))
		if metric == "allEdgeBytes" {
			v = int64(math.Round(hits * t.bytesPerHit))
		}
		if v > 0 {
			rows = append(rows, row{t.url, v})
		}
	}
	// Top N by the requested metric, like Akamai.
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
	for _, rw := range rows {
		// Akamai returns numbers as strings.
		data = append(data, map[string]string{"hostname.url": rw.url, metric: strconv.FormatInt(rw.v, 10)})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"metadata": map[string]any{
			"name": name, "version": "1", "outputType": "FLAT", "groupBy": []string{"hostname.url"},
			"start": q.Get("start"), "end": q.Get("end"), "rowCount": len(data),
			"objectType": "cpcode", "objectIds": req.ObjectIDs,
		},
		"data":              data,
		"summaryStatistics": map[string]any{},
	})
}

func problem(w http.ResponseWriter, status int, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "/reporting-api/error-types/fake", "title": title, "detail": detail, "status": status,
	})
}

// verifyEdgeGrid checks an EG1-HMAC-SHA256 Authorization header against the
// documented algorithm (techdocs.akamai.com/developer/docs/authenticate-with-edgegrid).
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
	contentHash := ""
	if r.Method == http.MethodPost && len(body) > 0 {
		sum := sha256.Sum256(body)
		contentHash = base64.StdEncoding.EncodeToString(sum[:])
	}
	data := strings.Join([]string{r.Method, "http", r.Host, r.URL.RequestURI(), "", contentHash, unsigned}, "\t")
	mac := func(key, msg string) string {
		m := hmac.New(sha256.New, []byte(key))
		m.Write([]byte(msg))
		return base64.StdEncoding.EncodeToString(m.Sum(nil))
	}
	if want := mac(mac(fakeClientSecret, fields["timestamp"]), data); !hmac.Equal([]byte(want), []byte(sig)) {
		return fmt.Errorf("signature mismatch")
	}
	return nil
}
