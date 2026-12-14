package scan_test

// Any CDN connector pairs with any storage connector, or with several at
// once. These tests run the real connectors, built through the provider
// registry exactly as the CLI and API build them, against small fake HTTP
// services, and run a full scan for every pairing.
//
// To cover a new connector, add a fake for it to cdnFakes or storageFakes;
// every pairing with it is then tested.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/correlate"
	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/internal/provider"
	"github.com/kaushalacts/vyom/internal/repository/sqlite"
	"github.com/kaushalacts/vyom/internal/scan"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

var pairWindow = models.NewTimeWindow(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC))

// pairObject is one stored image and the CDN traffic for it.
type pairObject struct {
	key   string
	data  []byte
	bytes int64 // delivered over the window
	hits  int64
}

// cdnFake starts a fake CDN serving traffic for host/<key> and returns the
// provider config and secrets that point the real connector at it.
type cdnFake struct {
	typ models.ProviderType
	// source names the connector's source when it has more than one.
	source string
	start  func(t *testing.T, host string, objs []pairObject) (models.ProviderConfig, provider.MapResolver)
}

func (c cdnFake) name() string {
	if c.source != "" {
		return string(c.typ) + "-" + c.source
	}
	return string(c.typ)
}

// storageFake starts a fake storage service holding objs.
type storageFake struct {
	typ   models.ProviderType
	start func(t *testing.T, objs []pairObject) (models.ProviderConfig, provider.MapResolver)
}

var cdnFakes = []cdnFake{
	{models.ProviderAkamai, "", startAkamai},
	{models.ProviderCloudFront, "", startCloudFront},
	{models.ProviderCloudflare, "graphql", startCloudflareGraphQL},
	{models.ProviderCloudflare, "logpush", startCloudflareLogpush},
}

var storageFakes = []storageFake{
	{models.ProviderAzureBlob, startAzure},
	{models.ProviderS3, startS3},
}

func TestEveryCDNPairsWithEveryStorage(t *testing.T) {
	for _, c := range cdnFakes {
		for _, s := range storageFakes {
			t.Run(fmt.Sprintf("%s+%s", c.name(), s.typ), func(t *testing.T) {
				runPairing(t, c, []storageFake{s})
			})
		}
		if len(storageFakes) > 1 {
			// One CDN in front of several storage accounts at once, as when a
			// company keeps media in more than one cloud.
			names := make([]string, len(storageFakes))
			for i, s := range storageFakes {
				names[i] = string(s.typ)
			}
			t.Run(fmt.Sprintf("%s+%s", c.name(), strings.Join(names, "+")), func(t *testing.T) {
				runPairing(t, c, storageFakes)
			})
		}
	}
}

func runPairing(t *testing.T, c cdnFake, stores []storageFake) {
	ctx := context.Background()
	const host = "img.shop.example"

	// Two images per store, plus a URL that matches no stored object.
	var all []pairObject
	byStore := make([][]pairObject, len(stores))
	for i, s := range stores {
		for j := range 2 {
			o := pairObject{
				key:  fmt.Sprintf("%s/product-%d.jpg", s.typ, j),
				data: pairJPEG(t, 1600+j*400, 1200),
				hits: int64(1_000_000 * (j + 1)),
			}
			o.bytes = int64(len(o.data)) * o.hits
			byStore[i] = append(byStore[i], o)
			all = append(all, o)
		}
	}
	traffic := append(append([]pairObject(nil), all...), pairObject{key: "missing/gone.jpg", bytes: 5_000, hits: 10})

	cdnCfg, cdnSecrets := c.start(t, host, traffic)
	cdnP, err := provider.NewCDN(ctx, cdn.FactoryOptions{Config: cdnCfg, Resolver: cdnSecrets, UserAgent: "vyom-test"})
	if err != nil {
		t.Fatalf("NewCDN(%s): %v", c.name(), err)
	}
	t.Cleanup(func() { _ = cdnP.Close() })

	stored := map[string]storage.Provider{}
	owner := map[string]string{} // storage key -> provider ID
	for i, s := range stores {
		cfg, secrets := s.start(t, byStore[i])
		cfg.ID = fmt.Sprintf("prv_%s", s.typ)
		sp, err := provider.NewStorage(ctx, storage.FactoryOptions{Config: cfg, Resolver: secrets, UserAgent: "vyom-test"})
		if err != nil {
			t.Fatalf("NewStorage(%s): %v", s.typ, err)
		}
		t.Cleanup(func() { _ = sp.Close() })
		stored[cfg.ID] = sp
		for _, o := range byStore[i] {
			owner[o.key] = cfg.ID
		}
	}

	db, err := sqlite.New(filepath.Join(t.TempDir(), "vyom.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	corr, err := correlate.New(correlate.Config{})
	if err != nil {
		t.Fatal(err)
	}

	job, _, err := scan.Run(ctx, scan.Deps{
		DB: db, CDN: cdnP, CDNID: "prv_" + string(c.typ), Storage: stored,
		Correlator: corr, Policy: policy.Default(), Weights: policy.DefaultWeights(), Source: "test",
	}, pairWindow)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if job.Status != models.ScanStatusCompleted {
		t.Fatalf("scan status = %s (%s)", job.Status, job.Error)
	}
	if job.Counts.Objects != int64(len(all)) {
		t.Errorf("objects listed = %d, want %d", job.Counts.Objects, len(all))
	}
	if job.Counts.TrafficRecords != int64(len(traffic)) {
		t.Errorf("traffic records = %d, want %d", job.Counts.TrafficRecords, len(traffic))
	}
	if job.Counts.Assets != int64(len(all)) {
		t.Errorf("assets matched = %d, want %d", job.Counts.Assets, len(all))
	}

	page, err := db.ListAssets(ctx, models.AssetFilter{}, models.PageRequest{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, a := range page.Items {
		want, ok := owner[a.StorageKey]
		if !ok {
			t.Errorf("asset %s matched unexpected key %q", a.URL, a.StorageKey)
			continue
		}
		if a.StorageProvider != want {
			t.Errorf("asset %s: storage provider = %q, want %q", a.StorageKey, a.StorageProvider, want)
		}
		got[a.StorageKey] = true
	}
	for k := range owner {
		if !got[k] {
			t.Errorf("stored object %s was not matched to its CDN traffic", k)
		}
	}
}

func pairJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 7)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// --- Akamai Reporting API v1 URL reports -----------------------------------

func startAkamai(t *testing.T, host string, objs []pairObject) (models.ProviderConfig, provider.MapResolver) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "EG1-HMAC-SHA256 ") {
			http.Error(w, "unsigned", http.StatusUnauthorized)
			return
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/reporting-api/v1/reports/"), "/")
		metric := map[string]string{"urlbytes-by-url": "allEdgeBytes", "urlhits-by-url": "allEdgeHits"}[name]
		if r.Method != http.MethodPost || metric == "" {
			http.NotFound(w, r)
			return
		}
		data := make([]map[string]string, 0, len(objs))
		for _, o := range objs {
			v := o.hits
			if metric == "allEdgeBytes" {
				v = o.bytes
			}
			data = append(data, map[string]string{"hostname.url": host + "/" + o.key, metric: strconv.FormatInt(v, 10)})
		}
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"metadata": map[string]any{
				"name": name, "version": "1", "outputType": "FLAT", "groupBy": []string{"hostname.url"},
				"start": q.Get("start"), "end": q.Get("end"), "rowCount": len(data),
				"objectType": "cpcode", "objectIds": []string{"123456"},
			},
			"data":              data,
			"summaryStatistics": map[string]any{},
		})
	}))
	t.Cleanup(srv.Close)
	return models.ProviderConfig{
		Kind: models.KindCDN, Type: models.ProviderAkamai, Name: "cdn",
		Options: map[string]string{"host": srv.URL, "cp_codes": "123456"},
		Credentials: models.SecretRefs{
			ClientTokenEnv: "AK_CT", ClientSecretEnv: "AK_CS", AccessTokenEnv: "AK_AT",
		},
	}, provider.MapResolver{
		"AK_CT": "akab-client-token-0123456789abcdef",
		"AK_CS": "c2VjcmV0LWNsaWVudC1zZWNyZXQtdmFsdWU=",
		"AK_AT": "akab-access-token-0123456789abcdef",
	}
}

// --- Amazon CloudFront standard logs in an S3 bucket -----------------------

// startCloudFront writes the traffic as one CloudFront standard log, the way
// CloudFront delivers it to S3, and serves it from the fake S3 service. Each
// URL is one request carrying all its bytes.
func startCloudFront(t *testing.T, host string, objs []pairObject) (models.ProviderConfig, provider.MapResolver) {
	t.Helper()
	const dist = "E2QWRUHAPOMQZL"
	when := pairWindow.Start.Add(9*24*time.Hour + 12*time.Hour)
	var log strings.Builder
	log.WriteString("#Version: 1.0\n#Fields: date time x-edge-location sc-bytes c-ip cs-method cs(Host) cs-uri-stem sc-status x-host-header\n")
	for _, o := range objs {
		fmt.Fprintf(&log, "%s\t%s\tFRA56-P1\t%d\t192.0.2.1\tGET\td111111abcdef8.cloudfront.net\t/%s\t200\t%s\n",
			when.Format("2006-01-02"), when.Format("15:04:05"), o.bytes, o.key, host)
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = io.WriteString(zw, log.String())
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	key := "cf-logs/" + dist + "." + when.Format("2006-01-02-15") + ".a1b2c3d4.gz"
	s3cfg, secrets := startS3(t, []pairObject{{key: key, data: gz.Bytes()}})
	return models.ProviderConfig{
		Kind: models.KindCDN, Type: models.ProviderCloudFront, Name: "cdn",
		Options: map[string]string{
			"bucket": s3cfg.Options["bucket"], "region": s3cfg.Options["region"], "endpoint": s3cfg.Options["endpoint"],
			"prefix": "cf-logs/", "distribution_ids": dist,
		},
		Credentials: s3cfg.Credentials,
	}, secrets
}

// --- Cloudflare GraphQL Analytics API -------------------------------------

// startCloudflareGraphQL serves the traffic from a fake GraphQL Analytics
// API. All of it falls on one day, so only the query covering that day
// returns groups.
func startCloudflareGraphQL(t *testing.T, host string, objs []pairObject) (models.ProviderConfig, provider.MapResolver) {
	t.Helper()
	// Zone IDs are not secret; this one is the example from Cloudflare's docs.
	const zone = "023e105f4ecef8ad9ca31a8372d0c353"
	const token = "cf-test-token"
	when := pairWindow.Start.Add(9*24*time.Hour + 12*time.Hour)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, `{"errors":[{"message":"Authentication error"}]}`, http.StatusUnauthorized)
			return
		}
		var req struct {
			Query     string `json:"query"`
			Variables struct {
				ZoneTag string `json:"zoneTag"`
				Filter  struct {
					Geq string `json:"datetime_geq"`
					Lt  string `json:"datetime_lt"`
				} `json:"filter"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Variables.ZoneTag != zone {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var zoneData map[string]any
		if strings.Contains(req.Query, "settings") {
			zoneData = map[string]any{"settings": map[string]any{"httpRequestsAdaptiveGroups": map[string]any{
				"enabled": true, "maxDuration": 86400, "maxPageSize": 10000, "notOlderThan": 0}}}
		} else {
			from, _ := time.Parse(time.RFC3339, req.Variables.Filter.Geq)
			to, _ := time.Parse(time.RFC3339, req.Variables.Filter.Lt)
			groups := []any{}
			if !when.Before(from) && when.Before(to) {
				for _, o := range objs {
					groups = append(groups, map[string]any{
						"count": o.hits, "sum": map[string]any{"edgeResponseBytes": o.bytes},
						"dimensions": map[string]any{"clientRequestHTTPHost": host, "clientRequestPath": "/" + o.key},
					})
				}
			}
			zoneData = map[string]any{"httpRequestsAdaptiveGroups": groups}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"viewer": map[string]any{"zones": []any{zoneData}}}})
	}))
	t.Cleanup(srv.Close)
	return models.ProviderConfig{
		Kind: models.KindCDN, Type: models.ProviderCloudflare, Name: "cdn",
		Options:     map[string]string{"zone_ids": zone, "api_url": srv.URL},
		Credentials: models.SecretRefs{APIKeyEnv: "CF_TOKEN"},
	}, provider.MapResolver{"CF_TOKEN": token}
}

// --- Cloudflare Logpush to an R2 or S3 bucket ------------------------------

// startCloudflareLogpush writes the traffic as one Logpush batch of the
// HTTP requests dataset, in a {DATE} folder, and serves it from the fake S3
// service. Each URL is one request carrying all its bytes.
func startCloudflareLogpush(t *testing.T, host string, objs []pairObject) (models.ProviderConfig, provider.MapResolver) {
	t.Helper()
	when := pairWindow.Start.Add(9*24*time.Hour + 12*time.Hour)
	var log strings.Builder
	for _, o := range objs {
		line, _ := json.Marshal(map[string]any{
			"EdgeStartTimestamp": when.Format(time.RFC3339), "ClientRequestHost": host,
			"ClientRequestURI": "/" + o.key + "?v=1", "EdgeResponseBytes": o.bytes,
		})
		log.Write(line)
		log.WriteByte('\n')
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = io.WriteString(zw, log.String())
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	stamp := when.Format("20060102T150405Z")
	key := "logpush/" + when.Format("20060102") + "/" + stamp + "_" + stamp + "_a1b2c3d4.log.gz"
	s3cfg, secrets := startS3(t, []pairObject{{key: key, data: gz.Bytes()}})
	return models.ProviderConfig{
		Kind: models.KindCDN, Type: models.ProviderCloudflare, Name: "cdn",
		Options: map[string]string{
			"source": "logpush", "bucket": s3cfg.Options["bucket"], "region": s3cfg.Options["region"],
			"endpoint": s3cfg.Options["endpoint"], "prefix": "logpush/",
		},
		Credentials: s3cfg.Credentials,
	}, secrets
}

// --- Azure Blob Storage (Azurite-style path URLs) --------------------------

func startAzure(t *testing.T, objs []pairObject) (models.ProviderConfig, provider.MapResolver) {
	t.Helper()
	const account, container = "devstoreaccount1", "media"
	blobs := map[string][]byte{}
	for _, o := range objs {
		blobs[o.key] = o.data
	}
	modified := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC).Format(http.TimeFormat)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := strings.CutPrefix(r.URL.Path, "/"+account+"/"+container)
		name = strings.TrimPrefix(name, "/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		if name == "" && r.URL.Query().Get("comp") == "list" {
			type props struct {
				LastModified  string `xml:"Last-Modified"`
				Etag          string `xml:"Etag"`
				ContentLength int    `xml:"Content-Length"`
				ContentType   string `xml:"Content-Type"`
				BlobType      string `xml:"BlobType"`
			}
			type item struct {
				Name       string `xml:"Name"`
				Properties props  `xml:"Properties"`
			}
			out := struct {
				XMLName    xml.Name `xml:"EnumerationResults"`
				Blobs      []item   `xml:"Blobs>Blob"`
				NextMarker string   `xml:"NextMarker"`
			}{}
			for _, k := range sortedKeys(blobs) {
				out.Blobs = append(out.Blobs, item{k, props{modified, `"0x8D` + strconv.Itoa(len(k)) + `"`, len(blobs[k]), "image/jpeg", "BlockBlob"}})
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, xml.Header)
			_ = xml.NewEncoder(w).Encode(out)
			return
		}
		data, found := blobs[name]
		if !found {
			w.Header().Set("x-ms-error-code", "BlobNotFound")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Last-Modified", modified)
		w.Header().Set("ETag", `"0x8D`+strconv.Itoa(len(name))+`"`)
		w.Header().Set("x-ms-blob-type", "BlockBlob")
		rng := r.Header.Get("x-ms-range")
		if rng == "" {
			rng = r.Header.Get("Range")
		}
		serveRange(w, r, data, rng)
	}))
	t.Cleanup(srv.Close)
	return models.ProviderConfig{
		Kind: models.KindStorage, Type: models.ProviderAzureBlob, Name: "azure",
		Options: map[string]string{
			"account": account, "container": container, "endpoint": srv.URL + "/" + account,
		},
		Credentials: models.SecretRefs{AccountKeyEnv: "AZ_KEY"},
	}, provider.MapResolver{
		"AZ_KEY": "ZmFrZS1hY2NvdW50LWtleS1mb3ItdGVzdHMtb25seQ==",
	}
}

// --- Amazon S3 and S3-compatible storage (path-style) ----------------------

func startS3(t *testing.T, objs []pairObject) (models.ProviderConfig, provider.MapResolver) {
	t.Helper()
	const bucket = "media"
	objects := map[string][]byte{}
	for _, o := range objs {
		objects[o.key] = o.data
	}
	modified := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			http.Error(w, "unsigned", http.StatusForbidden)
			return
		}
		b, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if b != bucket {
			http.NotFound(w, r)
			return
		}
		if key == "" && r.URL.Query().Get("list-type") == "2" {
			type entry struct {
				Key          string `xml:"Key"`
				LastModified string `xml:"LastModified"`
				ETag         string `xml:"ETag"`
				Size         int    `xml:"Size"`
				StorageClass string `xml:"StorageClass"`
			}
			out := struct {
				XMLName     xml.Name `xml:"ListBucketResult"`
				Name        string   `xml:"Name"`
				KeyCount    int      `xml:"KeyCount"`
				IsTruncated bool     `xml:"IsTruncated"`
				Contents    []entry  `xml:"Contents"`
			}{Name: bucket}
			for _, k := range sortedKeys(objects) {
				out.Contents = append(out.Contents, entry{k, modified.Format(time.RFC3339), `"etag-` + strconv.Itoa(len(k)) + `"`, len(objects[k]), "STANDARD"})
			}
			out.KeyCount = len(out.Contents)
			w.Header().Set("Content-Type", "application/xml")
			_ = xml.NewEncoder(w).Encode(out)
			return
		}
		data, found := objects[key]
		if !found {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Last-Modified", modified.Format(http.TimeFormat))
		w.Header().Set("ETag", `"etag-`+strconv.Itoa(len(key))+`"`)
		serveRange(w, r, data, r.Header.Get("Range"))
	}))
	t.Cleanup(srv.Close)
	return models.ProviderConfig{
		Kind: models.KindStorage, Type: models.ProviderS3, Name: "s3",
		Options: map[string]string{"bucket": bucket, "region": "us-east-1", "endpoint": srv.URL},
		Credentials: models.SecretRefs{
			AccessKeyIDEnv: "S3_ID", SecretAccessKeyEnv: "S3_SECRET",
		},
	}, provider.MapResolver{
		// The same fake values as the s3store tests (not a valid AWS key ID).
		"S3_ID": "AKIAFAKEFAKEFAKE0001", "S3_SECRET": "s3cr3t/Key+Value=ShouldNeverLeak0000000000",
	}
}

// serveRange writes data, or the part of it a "bytes=a-b" or "bytes=a-"
// range asks for. HEAD requests get headers only.
func serveRange(w http.ResponseWriter, r *http.Request, data []byte, rng string) {
	status := http.StatusOK
	if rng != "" {
		start, end := 0, len(data)-1
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
			_, _ = fmt.Sscanf(rng, "bytes=%d-", &start)
		}
		end = min(end, len(data)-1)
		if start <= end {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
			data, status = data[start:end+1], http.StatusPartialContent
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func sortedKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
