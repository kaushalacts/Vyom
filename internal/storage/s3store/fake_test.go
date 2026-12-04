package s3store

import (
	"crypto/md5"
	"encoding/hex"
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

// fakeObject is one object held by fakeS3.
type fakeObject struct {
	data         []byte
	contentType  string
	storageClass string
	modified     time.Time
	etag         string // without quotes
	metadata     map[string]string
}

// fakeS3 implements the subset of the S3 REST API the connector uses, with
// path-style addressing: ListObjectsV2, HeadObject, GetObject (with ranges),
// PutObject and DeleteObject (with conditional headers).
type fakeS3 struct {
	t      *testing.T
	bucket string

	mu      sync.Mutex
	objects map[string]*fakeObject
	// errCode, when set, makes every request fail with that S3 error code
	// and errStatus.
	errCode   string
	errStatus int
	// ignoreIfNoneMatch imitates a service that ignores If-None-Match on PUT.
	ignoreIfNoneMatch bool
	// noConditionalDelete imitates a service that answers a conditional
	// DELETE with 501 NotImplemented.
	noConditionalDelete bool
	// requests records "METHOD path?query" for every request.
	requests []string
	// unsigned counts requests without a SigV4 Authorization header.
	unsigned int
	// conditions records "METHOD header=value" for conditional headers.
	conditions []string
}

func newFakeS3(t *testing.T, bucket string) (*fakeS3, *httptest.Server) {
	t.Helper()
	f := &fakeS3{t: t, bucket: bucket, objects: map[string]*fakeObject{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeS3) add(key string, data []byte, class string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = &fakeObject{
		data: data, storageClass: class, contentType: "image/jpeg",
		modified: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC), etag: etagOf(data),
	}
}

func etagOf(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		f.unsigned++
	}
	for _, h := range []string{"If-None-Match", "If-Match"} {
		if v := r.Header.Get(h); v != "" {
			f.conditions = append(f.conditions, r.Method+" "+h+"="+v)
		}
	}
	if f.errCode != "" {
		f.fail(w, r, f.errStatus, f.errCode)
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(path, "/")
	if bucket != f.bucket {
		f.fail(w, r, http.StatusNotFound, "NoSuchBucket")
		return
	}
	switch {
	case key == "" && r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
		f.list(w, r)
	case key != "" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		f.get(w, r, key)
	case key != "" && r.Method == http.MethodPut:
		f.put(w, r, key)
	case key != "" && r.Method == http.MethodDelete:
		f.del(w, r, key)
	default:
		f.fail(w, r, http.StatusNotImplemented, "NotImplemented")
	}
}

func (f *fakeS3) fail(w http.ResponseWriter, r *http.Request, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return // HEAD errors have no body
	}
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>fake</Message><RequestId>req-1</RequestId></Error>`, code)
}

type listResult struct {
	XMLName               xml.Name    `xml:"ListBucketResult"`
	Name                  string      `xml:"Name"`
	Prefix                string      `xml:"Prefix"`
	KeyCount              int         `xml:"KeyCount"`
	MaxKeys               int         `xml:"MaxKeys"`
	IsTruncated           bool        `xml:"IsTruncated"`
	NextContinuationToken string      `xml:"NextContinuationToken,omitempty"`
	Contents              []listEntry `xml:"Contents"`
}

type listEntry struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int    `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
}

func (f *fakeS3) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	maxKeys := 1000
	if v := q.Get("max-keys"); v != "" {
		maxKeys, _ = strconv.Atoi(v)
	}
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
	end := min(start+maxKeys, len(keys))
	res := listResult{Name: f.bucket, Prefix: prefix, MaxKeys: maxKeys}
	for _, k := range keys[start:end] {
		o := f.objects[k]
		res.Contents = append(res.Contents, listEntry{
			Key: k, LastModified: o.modified.Format(time.RFC3339), ETag: `"` + o.etag + `"`,
			Size: len(o.data), StorageClass: o.storageClass,
		})
	}
	res.KeyCount = len(res.Contents)
	if end < len(keys) {
		res.IsTruncated = true
		res.NextContinuationToken = strconv.Itoa(end)
	}
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(res)
}

func (f *fakeS3) get(w http.ResponseWriter, r *http.Request, key string) {
	o, ok := f.objects[key]
	if !ok {
		code := "NoSuchKey"
		if r.Method == http.MethodHead {
			code = "NotFound"
		}
		f.fail(w, r, http.StatusNotFound, code)
		return
	}
	h := w.Header()
	h.Set("ETag", `"`+o.etag+`"`)
	h.Set("Last-Modified", o.modified.Format(http.TimeFormat))
	h.Set("Content-Type", o.contentType)
	if o.storageClass != "" && o.storageClass != "STANDARD" {
		h.Set("X-Amz-Storage-Class", o.storageClass)
	}
	body := o.data
	status := http.StatusOK
	if rg := r.Header.Get("Range"); rg != "" {
		spec := strings.TrimPrefix(rg, "bytes=")
		a, b, _ := strings.Cut(spec, "-")
		from, _ := strconv.Atoi(a)
		to := len(o.data) - 1
		if b != "" {
			to, _ = strconv.Atoi(b)
		}
		to = min(to, len(o.data)-1)
		body = o.data[from : to+1]
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(o.data)))
		status = http.StatusPartialContent
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method == http.MethodGet {
		_, _ = w.Write(body)
	}
}

func (f *fakeS3) put(w http.ResponseWriter, r *http.Request, key string) {
	if r.Header.Get("If-None-Match") == "*" && !f.ignoreIfNoneMatch {
		if _, exists := f.objects[key]; exists {
			f.fail(w, r, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("fake put: %v", err)
	}
	meta := map[string]string{}
	for name, v := range r.Header {
		if k, ok := strings.CutPrefix(strings.ToLower(name), "x-amz-meta-"); ok {
			meta[k] = v[0]
		}
	}
	o := &fakeObject{data: data, contentType: r.Header.Get("Content-Type"), storageClass: "STANDARD",
		modified: time.Now().UTC(), etag: etagOf(data), metadata: meta}
	f.objects[key] = o
	w.Header().Set("ETag", `"`+o.etag+`"`)
	w.WriteHeader(http.StatusOK)
}

func (f *fakeS3) del(w http.ResponseWriter, r *http.Request, key string) {
	if m := r.Header.Get("If-Match"); m != "" {
		if f.noConditionalDelete {
			f.fail(w, r, http.StatusNotImplemented, "NotImplemented")
			return
		}
		o, ok := f.objects[key]
		if !ok {
			f.fail(w, r, http.StatusNotFound, "NoSuchKey")
			return
		}
		if strings.Trim(m, `"`) != o.etag {
			f.fail(w, r, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
	}
	delete(f.objects, key)
	w.WriteHeader(http.StatusNoContent)
}
