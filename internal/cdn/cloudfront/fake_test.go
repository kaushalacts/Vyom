package cloudfront

import (
	"bytes"
	"compress/gzip"
	"encoding/xml"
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
	fakeBucket    = "cf-logs"
	fakeKeyID     = "AKIAFAKEFAKEFAKE0001"
	fakeSecretKey = "s3cr3t/Key+Value=ShouldNeverLeak0000000000"
)

// fakeS3 implements the two S3 calls the connector makes, ListObjectsV2
// (with prefix and continuation tokens) and GetObject, over path-style URLs.
type fakeS3 struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
	// pageSize is the listing page size, small to exercise pagination.
	pageSize int
	// denyGet answers every GetObject with 403 AccessDenied.
	denyGet bool
	lists   []string // prefixes listed
	gets    []string // keys read
}

func newFakeS3(t *testing.T) *fakeS3 {
	t.Helper()
	f := &fakeS3{t: t, objects: map[string][]byte{}, pageSize: 2}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeS3) put(key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = data
}

func (f *fakeS3) serve(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential="+fakeKeyID+"/") {
		s3Error(w, http.StatusForbidden, "InvalidAccessKeyId")
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != fakeBucket {
		s3Error(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query()
	if key == "" && q.Get("list-type") == "2" {
		prefix := q.Get("prefix")
		f.lists = append(f.lists, prefix)
		var keys []string
		for k := range f.objects {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		start := 0
		if tok := q.Get("continuation-token"); tok != "" {
			start, _ = strconv.Atoi(tok)
		}
		limit := f.pageSize
		if mk, err := strconv.Atoi(q.Get("max-keys")); err == nil && mk < limit {
			limit = mk
		}
		end := min(start+limit, len(keys))
		type entry struct {
			Key  string `xml:"Key"`
			Size int    `xml:"Size"`
		}
		out := struct {
			XMLName               xml.Name `xml:"ListBucketResult"`
			Name                  string   `xml:"Name"`
			Prefix                string   `xml:"Prefix"`
			KeyCount              int      `xml:"KeyCount"`
			IsTruncated           bool     `xml:"IsTruncated"`
			NextContinuationToken string   `xml:"NextContinuationToken,omitempty"`
			Contents              []entry  `xml:"Contents"`
		}{Name: fakeBucket, Prefix: prefix}
		for _, k := range keys[start:end] {
			out.Contents = append(out.Contents, entry{k, len(f.objects[k])})
		}
		out.KeyCount = len(out.Contents)
		if end < len(keys) {
			out.IsTruncated = true
			out.NextContinuationToken = strconv.Itoa(end)
		}
		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(out)
		return
	}
	if r.Method != http.MethodGet || key == "" {
		s3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
		return
	}
	f.gets = append(f.gets, key)
	if f.denyGet {
		s3Error(w, http.StatusForbidden, "AccessDenied")
		return
	}
	data, ok := f.objects[key]
	if !ok {
		s3Error(w, http.StatusNotFound, "NoSuchKey")
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

func s3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>fake</Message></Error>", code)
}

func (f *fakeS3) listed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lists...)
}

// hit is one request line of a fake log.
type hit struct {
	when       time.Time
	host       string // cs(Host), the distribution domain
	hostHeader string // x-host-header, "-" when empty
	stem       string
	query      string
	bytes      int64
	ctype      string
}

// legacyLog renders a standard log the way CloudFront writes it.
func legacyLog(hits ...hit) []byte {
	var b strings.Builder
	b.WriteString("#Version: 1.0\n#Fields: " + strings.Join(legacyFields, " ") + "\n")
	for _, h := range hits {
		v := map[string]string{
			"date": h.when.UTC().Format("2006-01-02"), "time": h.when.UTC().Format("15:04:05"),
			"x-edge-location": "FRA56-P1", "sc-bytes": strconv.FormatInt(h.bytes, 10), "c-ip": "192.0.2.10",
			"cs-method": "GET", "cs(Host)": h.host, "cs-uri-stem": h.stem, "sc-status": "200",
			"cs(Referer)": "-", "cs(User-Agent)": "Mozilla/5.0%20(X11)", "cs-uri-query": orDash(h.query),
			"cs(Cookie)": "-", "x-edge-result-type": "Hit", "x-edge-request-id": "abc==",
			"x-host-header": orDash(h.hostHeader), "cs-protocol": "https", "cs-bytes": "300",
			"time-taken": "0.002", "sc-content-type": orDash(h.ctype),
		}
		cols := make([]string, len(legacyFields))
		for i, f := range legacyFields {
			cols[i] = orDash(v[f])
		}
		b.WriteString(strings.Join(cols, "\t") + "\n")
	}
	return []byte(b.String())
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func gz(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := io.Copy(zw, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
