package cloudflare

// The Logpush source reads the http_requests dataset that a Logpush job
// delivers to an R2 or S3 bucket (developers.cloudflare.com/logs). Each file
// is gzipped NDJSON, one request per line, named
//
//	<prefix>[<YYYYMMDD>/]<first>_<last>_<random>.log.gz
//
// where first and last are the UTC times (20261102T000012Z) of the batch and
// the YYYYMMDD folder exists when the destination path ends in {DATE}. A fetch
// lists the folders of the days the window touches (one hour either side),
// keeps the files whose batch overlaps the window, reads them concurrently
// and adds up requests and EdgeResponseBytes per URL, counting only requests
// whose EdgeStartTimestamp falls inside the window.
//
// The job must include the fields EdgeStartTimestamp, EdgeResponseBytes,
// ClientRequestHost (unless public_base_url is set) and ClientRequestURI or
// ClientRequestPath. Any timestamp format the job offers is read.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kaushalacts/vyom/internal/cdn/logbucket"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

const (
	// batchTimeLayout is the time format in Logpush file names.
	batchTimeLayout = "20060102T150405Z"
	// logpushSlack widens the window when choosing files: a batch is named
	// after its own times, which can differ a little from the requests'.
	logpushSlack = time.Hour
	// logpushDelay is how late Logpush usually delivers a batch.
	logpushDelay = 10 * time.Minute
	// maxLineBytes bounds one log line.
	maxLineBytes = 1 << 20
)

// errMalformedLog marks a file that is not a Logpush http_requests log.
var errMalformedLog = fmt.Errorf("%w: not a Cloudflare Logpush HTTP requests log", logbucket.ErrMalformedLog)

func (p *Provider) pingLogpush(ctx context.Context) error {
	b := p.settings.Bucket
	found, err := p.bucket.Any(ctx, b.Prefix)
	if err != nil {
		return err
	}
	if !found {
		return providererr.New(providererr.KindNotFound, ProviderName, "Ping", nil, providererr.WithMessage(fmt.Sprintf(
			"no Logpush files under %s/%s: check that a Logpush job for the HTTP requests dataset "+
				"delivers to this bucket and path (the first batch arrives a few minutes after it starts)",
			b.Bucket, b.Prefix)))
	}
	return nil
}

func (p *Provider) fetchLogpush(ctx context.Context, w models.TimeWindow) ([]models.TrafficRecord, error) {
	const op = "FetchTraffic"
	if w.End.After(p.now().Add(-logpushDelay)) {
		p.log.Warn("logpush delivers batches a few minutes late; the end of the window may be incomplete",
			"window_end", w.End.Format(time.RFC3339))
	}
	files, err := p.listLogpush(ctx, w)
	if err != nil {
		return nil, err
	}

	total := newTally(w)
	var (
		mu      sync.Mutex
		skipped int
	)
	needHost := p.settings.PublicBaseURL == nil
	bad, err := p.bucket.ReadAll(ctx, files, p.settings.Concurrency, func(_ string, r io.Reader) error {
		// Each file goes into its own tally, so a file that fails half way
		// contributes nothing.
		part := newTally(w)
		n, err := parseLogpush(r, needHost, func(e request) {
			if !w.Contains(e.when) {
				return
			}
			if u := p.urlFor(e.host, e.path); u != "" {
				part.add(u, e.path, 1, e.bytes, e.contentType)
			}
		})
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		total.merge(part)
		skipped += n
		return nil
	})
	if err != nil {
		return nil, err
	}
	if skipped > 0 {
		p.log.Warn("skipped unreadable logpush lines", "lines", skipped)
	}
	p.log.Debug("cloudflare logpush files read", "files", len(files), "urls", len(total.byURL))

	records := total.records()
	if len(bad) > 0 {
		sort.Strings(bad)
		return records, providererr.New(providererr.KindPagination, ProviderName, op, nil,
			providererr.WithMessage(fmt.Sprintf(
				"%d of %d Logpush files could not be read as HTTP request logs (first: %s); traffic in them is missing",
				len(bad), len(files), bad[0])))
	}
	return records, nil
}

// listLogpush returns the files whose batch overlaps the window, give or
// take logpushSlack.
func (p *Provider) listLogpush(ctx context.Context, w models.TimeWindow) ([]string, error) {
	from, to := w.Start.Add(-logpushSlack), w.End.Add(logpushSlack)
	var files []string
	keep := func(key string) {
		first, last, ok := batchTimes(path.Base(key))
		// A file not named like a batch is read anyway: its lines are
		// filtered by timestamp.
		if !ok || (last.After(from) || last.Equal(from)) && first.Before(to) {
			files = append(files, key)
		}
	}
	prefix := p.settings.Bucket.Prefix
	if !p.settings.DateFolders {
		if err := p.bucket.List(ctx, prefix, keep); err != nil {
			return nil, err
		}
		return files, nil
	}
	for day := from.UTC().Truncate(24 * time.Hour); day.Before(to); day = day.Add(24 * time.Hour) {
		if err := p.bucket.List(ctx, prefix+day.Format("20060102")+"/", keep); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// batchTimes reads the batch times from a file name such as
// 20261102T000012Z_20261102T000043Z_7a8b9c0d.log.gz.
func batchTimes(name string) (first, last time.Time, ok bool) {
	parts := strings.SplitN(name, "_", 3)
	if len(parts) < 3 {
		return time.Time{}, time.Time{}, false
	}
	first, err1 := time.Parse(batchTimeLayout, parts[0])
	last, err2 := time.Parse(batchTimeLayout, parts[1])
	if err1 != nil || err2 != nil {
		return time.Time{}, time.Time{}, false
	}
	return first, last, true
}

// request is the part of one logged request that Vyom uses.
type request struct {
	when        time.Time
	host        string
	path        string
	contentType string
	bytes       int64
}

// logLine holds the fields read from one line. Pointers tell a field the
// job does not include from an empty value.
type logLine struct {
	EdgeStartTimestamp      json.RawMessage `json:"EdgeStartTimestamp"`
	EdgeResponseBytes       *int64          `json:"EdgeResponseBytes"`
	ClientRequestHost       *string         `json:"ClientRequestHost"`
	ClientRequestURI        *string         `json:"ClientRequestURI"`
	ClientRequestPath       *string         `json:"ClientRequestPath"`
	EdgeResponseContentType string          `json:"EdgeResponseContentType"`
	WorkerSubrequest        bool            `json:"WorkerSubrequest"`
}

// parseLogpush reads one NDJSON file and calls fn for every request. Lines
// that are not JSON, or whose values cannot be read, are counted and skipped.
// A line without a field the connector needs means the job was set up
// without it: the file is an error wrapping errMalformedLog that names the
// field to add.
func parseLogpush(r io.Reader, needHost bool, fn func(request)) (skipped int, err error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxLineBytes)
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var l logLine
		if err := json.Unmarshal(line, &l); err != nil {
			skipped++
			continue
		}
		var missing []string
		if l.EdgeStartTimestamp == nil {
			missing = append(missing, "EdgeStartTimestamp")
		}
		if l.EdgeResponseBytes == nil {
			missing = append(missing, "EdgeResponseBytes")
		}
		if l.ClientRequestURI == nil && l.ClientRequestPath == nil {
			missing = append(missing, "ClientRequestURI")
		}
		if needHost && l.ClientRequestHost == nil {
			missing = append(missing, "ClientRequestHost")
		}
		if len(missing) > 0 {
			return skipped, fmt.Errorf("%w: lines have no %s; add the field(s) to the Logpush job",
				errMalformedLog, strings.Join(missing, ", "))
		}
		if l.WorkerSubrequest {
			// A Worker's own request; the visitor's request is logged too.
			continue
		}
		when, ok := parseTimestamp(l.EdgeStartTimestamp)
		if !ok || *l.EdgeResponseBytes < 0 {
			skipped++
			continue
		}
		var p string
		if l.ClientRequestPath != nil {
			p = *l.ClientRequestPath
		} else {
			p, _, _ = strings.Cut(*l.ClientRequestURI, "?")
		}
		if !strings.HasPrefix(p, "/") {
			skipped++
			continue
		}
		var host string
		if l.ClientRequestHost != nil {
			host = *l.ClientRequestHost
		}
		fn(request{when: when, host: host, path: p, contentType: l.EdgeResponseContentType, bytes: *l.EdgeResponseBytes})
	}
	if err := sc.Err(); err != nil {
		return skipped, fmt.Errorf("%w: %v", errMalformedLog, err)
	}
	return skipped, nil
}

// parseTimestamp reads the timestamp formats a Logpush job can write:
// RFC 3339 strings, Unix seconds and Unix nanoseconds.
func parseTimestamp(raw json.RawMessage) (time.Time, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return time.Time{}, false
		}
		return t.UTC(), true
	}
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}, false
	}
	if n >= 1e15 {
		return time.Unix(0, n).UTC(), true
	}
	return time.Unix(n, 0).UTC(), true
}
