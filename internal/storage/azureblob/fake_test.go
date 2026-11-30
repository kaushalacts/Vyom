package azureblob

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBlob is one blob held by fakeServer.
type fakeBlob struct {
	data        []byte
	contentType string
	tier        string
	directory   bool // HNS directory placeholder
	modified    time.Time
}

// fakeServer implements the subset of the Azure Blob REST API the connector
// uses: List Blobs, Get Blob Properties and Get Blob (with ranges). It serves
// one account and one container using Azurite's path-style URLs:
// http://127.0.0.1:port/<account>/<container>/<blob>.
type fakeServer struct {
	t         *testing.T
	account   string
	container string
	sasSig    string // when set, requests must carry sig=<sasSig>

	mu       sync.Mutex
	blobs    map[string]fakeBlob
	requests []*http.Request
	srv      *httptest.Server
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	f := &fakeServer{t: t, account: "devstoreaccount1", container: "media", blobs: map[string]fakeBlob{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeServer) endpoint() string { return f.srv.URL + "/" + f.account + "/" }

func (f *fakeServer) put(name string, b fakeBlob) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b.modified.IsZero() {
		b.modified = time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	}
	f.blobs[name] = b
}

func (f *fakeServer) seen() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.requests...)
}

func (f *fakeServer) azError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("x-ms-error-code", code)
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><Error><Code>%s</Code><Message>fake</Message></Error>`, code)
}

func (f *fakeServer) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Clone(r.Context()))
	f.mu.Unlock()

	if f.sasSig != "" && r.URL.Query().Get("sig") != f.sasSig {
		f.azError(w, http.StatusForbidden, "AuthenticationFailed")
		return
	}

	rest, ok := strings.CutPrefix(r.URL.Path, "/"+f.account+"/")
	if !ok {
		f.azError(w, http.StatusBadRequest, "InvalidUri")
		return
	}
	containerName, blobName, _ := strings.Cut(rest, "/")
	if containerName != f.container {
		f.azError(w, http.StatusNotFound, "ContainerNotFound")
		return
	}

	q := r.URL.Query()
	if blobName == "" && q.Get("restype") == "container" && q.Get("comp") == "list" {
		f.list(w, q.Get("prefix"), q.Get("marker"), q.Get("maxresults"))
		return
	}

	f.mu.Lock()
	b, found := f.blobs[blobName]
	f.mu.Unlock()
	if !found {
		if r.Method == http.MethodHead {
			// HEAD responses carry no body; Azure puts the code in a header.
			w.Header().Set("x-ms-error-code", "BlobNotFound")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.azError(w, http.StatusNotFound, "BlobNotFound")
		return
	}

	h := w.Header()
	h.Set("Content-Type", b.contentType)
	h.Set("Last-Modified", b.modified.Format(http.TimeFormat))
	h.Set("ETag", `"0x8DFAKE`+strconv.Itoa(len(b.data))+`"`)
	h.Set("x-ms-blob-type", "BlockBlob")
	if b.tier != "" {
		h.Set("x-ms-access-tier", b.tier)
	}

	switch r.Method {
	case http.MethodHead:
		h.Set("Content-Length", strconv.Itoa(len(b.data)))
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		data, status := b.data, http.StatusOK
		rng := r.Header.Get("x-ms-range")
		if rng == "" {
			rng = r.Header.Get("Range")
		}
		if rng != "" {
			var start, end int
			if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
				fmt.Sscanf(rng, "bytes=%d-", &start)
				end = len(b.data) - 1
			}
			if end >= len(b.data) {
				end = len(b.data) - 1
			}
			data = b.data[start : end+1]
			status = http.StatusPartialContent
			h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(b.data)))
		}
		h.Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(status)
		_, _ = w.Write(data)
	default:
		f.azError(w, http.StatusMethodNotAllowed, "UnsupportedHttpVerb")
	}
}

type xmlEnumeration struct {
	XMLName    xml.Name  `xml:"EnumerationResults"`
	Prefix     string    `xml:"Prefix,omitempty"`
	MaxResults int       `xml:"MaxResults,omitempty"`
	Blobs      []xmlBlob `xml:"Blobs>Blob"`
	NextMarker string    `xml:"NextMarker"`
}

type xmlBlob struct {
	Name       string        `xml:"Name"`
	Properties xmlProperties `xml:"Properties"`
}

type xmlProperties struct {
	LastModified  string `xml:"Last-Modified"`
	Etag          string `xml:"Etag"`
	ContentLength int    `xml:"Content-Length"`
	ContentType   string `xml:"Content-Type,omitempty"`
	BlobType      string `xml:"BlobType"`
	AccessTier    string `xml:"AccessTier,omitempty"`
	ResourceType  string `xml:"ResourceType,omitempty"`
}

func (f *fakeServer) list(w http.ResponseWriter, prefix, marker, maxStr string) {
	f.mu.Lock()
	var names []string
	for n := range f.blobs {
		if strings.HasPrefix(n, prefix) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	start, _ := strconv.Atoi(marker)
	max, _ := strconv.Atoi(maxStr)
	if max <= 0 {
		max = 5000
	}
	end := min(start+max, len(names))

	out := xmlEnumeration{Prefix: prefix, MaxResults: max}
	for _, n := range names[start:end] {
		b := f.blobs[n]
		props := xmlProperties{
			LastModified:  b.modified.Format(http.TimeFormat),
			Etag:          "0x8DFAKE" + strconv.Itoa(len(b.data)),
			ContentLength: len(b.data),
			ContentType:   b.contentType,
			BlobType:      "BlockBlob",
			AccessTier:    b.tier,
		}
		if b.directory {
			props.ResourceType = "directory"
		}
		out.Blobs = append(out.Blobs, xmlBlob{Name: n, Properties: props})
	}
	if end < len(names) {
		out.NextMarker = strconv.Itoa(end)
	}
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(xml.Header))
	if err := xml.NewEncoder(w).Encode(out); err != nil {
		f.t.Errorf("encode list: %v", err)
	}
}
