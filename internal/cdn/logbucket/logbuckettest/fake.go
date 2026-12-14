// Package logbuckettest provides a fake S3 service for testing connectors
// that read logs through package logbucket.
package logbuckettest

import (
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Credentials the fake accepts. The secret looks like a real one so tests
// can check that it never appears in an error.
const (
	Bucket    = "cdn-logs"
	KeyID     = "AKIAFAKEFAKEFAKE0001"
	SecretKey = "s3cr3t/Key+Value=ShouldNeverLeak0000000000"
)

// S3 implements the two S3 calls package logbucket makes, ListObjectsV2
// (with prefix, max-keys and continuation tokens) and GetObject, over
// path-style URLs. It accepts any request signed with KeyID; it does not
// verify signatures.
type S3 struct {
	srv     *httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
	// PageSize is the listing page size, small to exercise pagination.
	PageSize int
	// DenyGet answers every GetObject with 403 AccessDenied.
	DenyGet bool
	lists   []string
}

// New starts a fake S3 service, closed when the test ends.
func New(t testing.TB) *S3 {
	t.Helper()
	f := &S3{objects: map[string][]byte{}, PageSize: 2}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// URL is the service endpoint, for option endpoint.
func (f *S3) URL() string { return f.srv.URL }

// Put stores an object in Bucket.
func (f *S3) Put(key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = data
}

// Listed returns the prefixes listed so far.
func (f *S3) Listed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lists...)
}

func (f *S3) serve(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential="+KeyID+"/") {
		s3Error(w, http.StatusForbidden, "InvalidAccessKeyId")
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != Bucket {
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
		limit := f.PageSize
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
		}{Name: Bucket, Prefix: prefix}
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
	if f.DenyGet {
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

// Gzip compresses data the way CDNs deliver log files.
func Gzip(t testing.TB, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
