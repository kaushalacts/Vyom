package cloudfront

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kaushalacts/vyom/internal/cdn/logbucket/logbuckettest"
)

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

func gz(t *testing.T, data []byte) []byte { return logbuckettest.Gzip(t, data) }
