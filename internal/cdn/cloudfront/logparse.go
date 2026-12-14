package cloudfront

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/kaushalacts/vyom/internal/cdn/logbucket"
)

// Field names used from a standard log. CloudFront writes them in a
// "#Fields:" header; legacyFields is the order when the header is absent.
const (
	fieldDate        = "date"
	fieldTime        = "time"
	fieldBytes       = "sc-bytes"
	fieldHost        = "cs(Host)"
	fieldStem        = "cs-uri-stem"
	fieldHostHeader  = "x-host-header"
	fieldContentType = "sc-content-type"
)

// legacyFields is the column order of a standard (legacy) log.
var legacyFields = strings.Fields(`date time x-edge-location sc-bytes c-ip cs-method cs(Host) cs-uri-stem
sc-status cs(Referer) cs(User-Agent) cs-uri-query cs(Cookie) x-edge-result-type x-edge-request-id
x-host-header cs-protocol cs-bytes time-taken x-forwarded-for ssl-protocol ssl-cipher
x-edge-response-result-type cs-protocol-version fle-status fle-encrypted-fields c-port
time-to-first-byte x-edge-detailed-result-type sc-content-type sc-content-len sc-range-start sc-range-end`)

// maxLineBytes bounds one log line; long cookies and user agents stay well
// below it.
const maxLineBytes = 1 << 20

// logEntry is the part of one request that Vyom uses.
type logEntry struct {
	when        time.Time
	host        string // the viewer's hostname, lower case
	path        string // as logged, URL-encoded, starting with "/"
	contentType string
	bytes       int64
}

// columns holds the index of each field used, or -1.
type columns struct {
	date, time, bytes, host, stem, hostHeader, contentType int
	n                                                      int
}

func columnsFor(fields []string) columns {
	c := columns{date: -1, time: -1, bytes: -1, host: -1, stem: -1, hostHeader: -1, contentType: -1, n: len(fields)}
	for i, f := range fields {
		switch f {
		case fieldDate:
			c.date = i
		case fieldTime:
			c.time = i
		case fieldBytes:
			c.bytes = i
		case fieldHost:
			c.host = i
		case fieldStem:
			c.stem = i
		case fieldHostHeader:
			c.hostHeader = i
		case fieldContentType:
			c.contentType = i
		}
	}
	return c
}

func (c columns) missing(needHost bool) []string {
	var out []string
	for name, i := range map[string]int{fieldDate: c.date, fieldTime: c.time, fieldBytes: c.bytes, fieldStem: c.stem} {
		if i < 0 {
			out = append(out, name)
		}
	}
	if needHost && c.host < 0 && c.hostHeader < 0 {
		out = append(out, fieldHostHeader+" or "+fieldHost)
	}
	return out
}

// parseStats counts what a parse saw.
type parseStats struct {
	rows    int // request lines used
	skipped int // request lines that could not be read
}

// errMalformedLog marks a file that is not a CloudFront standard log.
var errMalformedLog = fmt.Errorf("%w: not a CloudFront standard log", logbucket.ErrMalformedLog)

// parseLog reads one standard log, tab-separated with "#" header lines, and
// calls fn for every request line. needHost is false when public_base_url
// supplies the host, so logs without a host field still work.
//
// Lines that cannot be read are counted and skipped; a file whose header
// lacks a required field, or that cannot be read at all, is an error wrapping
// errMalformedLog.
func parseLog(r io.Reader, needHost bool, fn func(logEntry)) (parseStats, error) {
	var st parseStats
	cols := columnsFor(legacyFields)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxLineBytes)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		if line[0] == '#' {
			if rest, ok := strings.CutPrefix(line, "#Fields:"); ok {
				cols = columnsFor(strings.Fields(rest))
				if miss := cols.missing(needHost); len(miss) > 0 {
					return st, fmt.Errorf("%w: the #Fields header has no %s", errMalformedLog, strings.Join(miss, ", "))
				}
			}
			continue
		}
		e, ok := cols.entry(strings.Split(line, "\t"))
		if !ok {
			st.skipped++
			continue
		}
		st.rows++
		fn(e)
	}
	if err := sc.Err(); err != nil {
		return st, fmt.Errorf("%w: %v", errMalformedLog, err)
	}
	return st, nil
}

// entry reads one request line.
func (c columns) entry(f []string) (logEntry, bool) {
	if len(f) < c.n {
		return logEntry{}, false
	}
	get := func(i int) string {
		if i < 0 {
			return ""
		}
		if v := f[i]; v != "-" {
			return v
		}
		return ""
	}
	when, err := time.Parse("2006-01-02 15:04:05", get(c.date)+" "+get(c.time))
	if err != nil {
		return logEntry{}, false
	}
	n, err := strconv.ParseInt(get(c.bytes), 10, 64)
	if err != nil || n < 0 {
		return logEntry{}, false
	}
	path := get(c.stem)
	if !strings.HasPrefix(path, "/") {
		return logEntry{}, false
	}
	host := get(c.hostHeader)
	if host == "" {
		host = get(c.host)
	}
	return logEntry{
		when:        when.UTC(),
		host:        strings.ToLower(host),
		path:        path,
		contentType: get(c.contentType),
		bytes:       n,
	}, true
}
