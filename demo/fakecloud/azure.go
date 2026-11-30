package main

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Fake storage account. The key is the same obviously fake value the
// provider tests use, allow-listed by exact value in .gitleaks.toml.
const (
	fakeAccount    = "devstoreaccount1"
	fakeContainer  = "media"
	fakeAccountKey = "ZmFrZS1hY2NvdW50LWtleS1mb3ItdGVzdHMtb25seQ=="
)

type blob struct {
	data        []byte
	contentType string
	modified    time.Time
	etag        string
}

// azure implements the subset of the Azure Blob REST API Vyom uses, with
// Azurite's path-style URLs (http://host/<account>/<container>/<blob>):
// List Blobs, Get Blob Properties, Get Blob (with ranges), and Put Blob and
// Delete Blob so `vyom optimize --apply` and rollback work too. It does not
// check request signatures.
type azure struct {
	mu      sync.Mutex
	version int
	blobs   map[string]blob
}

func newAzure(objs []object) *azure {
	a := &azure{blobs: map[string]blob{}}
	modified := time.Date(2026, 9, 14, 9, 30, 0, 0, time.UTC)
	for _, o := range objs {
		a.version++
		a.blobs[o.key] = blob{o.data, o.contentType, modified, fmt.Sprintf("0x8DEMO%05d", a.version)}
	}
	return a
}

func azError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("x-ms-error-code", code)
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

func (a *azure) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/"+fakeAccount+"/")
	if !ok {
		azError(w, http.StatusBadRequest, "InvalidUri")
		return
	}
	container, name, _ := strings.Cut(rest, "/")
	if container != fakeContainer {
		azError(w, http.StatusNotFound, "ContainerNotFound")
		return
	}
	q := r.URL.Query()
	switch {
	case name == "" && q.Get("restype") == "container" && q.Get("comp") == "list":
		a.list(w, q.Get("prefix"), q.Get("marker"), q.Get("maxresults"))
	case name == "":
		azError(w, http.StatusBadRequest, "InvalidQueryParameterValue")
	case r.Method == http.MethodPut:
		a.put(w, r, name)
	case r.Method == http.MethodDelete:
		a.delete(w, r, name)
	case r.Method == http.MethodHead || r.Method == http.MethodGet:
		a.get(w, r, name)
	default:
		azError(w, http.StatusMethodNotAllowed, "UnsupportedHttpVerb")
	}
}

func (a *azure) get(w http.ResponseWriter, r *http.Request, name string) {
	a.mu.Lock()
	b, found := a.blobs[name]
	a.mu.Unlock()
	if !found {
		if r.Method == http.MethodHead {
			w.Header().Set("x-ms-error-code", "BlobNotFound")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		azError(w, http.StatusNotFound, "BlobNotFound")
		return
	}
	h := w.Header()
	h.Set("Content-Type", b.contentType)
	h.Set("Last-Modified", b.modified.Format(http.TimeFormat))
	h.Set("ETag", `"`+b.etag+`"`)
	h.Set("x-ms-blob-type", "BlockBlob")
	h.Set("x-ms-access-tier", "Hot")
	if r.Method == http.MethodHead {
		h.Set("Content-Length", strconv.Itoa(len(b.data)))
		w.WriteHeader(http.StatusOK)
		return
	}
	data, status := b.data, http.StatusOK
	rng := r.Header.Get("x-ms-range")
	if rng == "" {
		rng = r.Header.Get("Range")
	}
	if rng != "" && len(b.data) > 0 {
		start, end := 0, len(b.data)-1
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
			if _, err := fmt.Sscanf(rng, "bytes=%d-", &start); err != nil {
				azError(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange")
				return
			}
		}
		end = min(end, len(b.data)-1)
		if start < 0 || start > end {
			azError(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange")
			return
		}
		data, status = b.data[start:end+1], http.StatusPartialContent
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(b.data)))
	}
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// put implements Put Blob, honouring If-None-Match: * like Azure.
func (a *azure) put(w http.ResponseWriter, r *http.Request, name string) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 256<<20))
	if err != nil {
		azError(w, http.StatusBadRequest, "InvalidInput")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, exists := a.blobs[name]; exists && r.Header.Get("If-None-Match") == "*" {
		azError(w, http.StatusConflict, "BlobAlreadyExists")
		return
	}
	a.version++
	b := blob{body, r.Header.Get("x-ms-blob-content-type"), time.Now().UTC().Truncate(time.Second), fmt.Sprintf("0x8DEMO%05d", a.version)}
	a.blobs[name] = b
	w.Header().Set("ETag", `"`+b.etag+`"`)
	w.Header().Set("Last-Modified", b.modified.Format(http.TimeFormat))
	w.WriteHeader(http.StatusCreated)
}

// delete implements Delete Blob, honouring If-Match.
func (a *azure) delete(w http.ResponseWriter, r *http.Request, name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	b, found := a.blobs[name]
	if !found {
		azError(w, http.StatusNotFound, "BlobNotFound")
		return
	}
	if m := r.Header.Get("If-Match"); m != "" && m != `"`+b.etag+`"` {
		azError(w, http.StatusPreconditionFailed, "ConditionNotMet")
		return
	}
	delete(a.blobs, name)
	w.WriteHeader(http.StatusAccepted)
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
}

func (a *azure) list(w http.ResponseWriter, prefix, marker, maxStr string) {
	a.mu.Lock()
	var names []string
	for n := range a.blobs {
		if strings.HasPrefix(n, prefix) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	start, _ := strconv.Atoi(marker)
	start = min(max(start, 0), len(names))
	limit, _ := strconv.Atoi(maxStr)
	if limit <= 0 || limit > 5000 {
		limit = 5000
	}
	end := min(start+limit, len(names))
	out := xmlEnumeration{Prefix: prefix, MaxResults: limit}
	for _, n := range names[start:end] {
		b := a.blobs[n]
		out.Blobs = append(out.Blobs, xmlBlob{Name: n, Properties: xmlProperties{
			LastModified: b.modified.Format(http.TimeFormat), Etag: b.etag, ContentLength: len(b.data),
			ContentType: b.contentType, BlobType: "BlockBlob", AccessTier: "Hot",
		}})
	}
	if end < len(names) {
		out.NextMarker = strconv.Itoa(end)
	}
	a.mu.Unlock()

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, xml.Header)
	_ = xml.NewEncoder(w).Encode(out)
}
