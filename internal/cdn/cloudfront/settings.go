package cloudfront

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/kaushalacts/vyom/internal/cdn/logbucket"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

// Option keys accepted in models.ProviderConfig.Options, besides the log
// bucket's (logbucket.OptBucket and the rest).
const (
	// OptSource selects where traffic is read from. Only "s3" (standard
	// access logs delivered to an S3 bucket) is implemented; real-time logs
	// through Kinesis are planned.
	OptSource = "source"
	// OptBucket is the bucket CloudFront delivers standard logs to (required).
	OptBucket = logbucket.OptBucket
	// OptRegion is the log bucket's region.
	OptRegion = logbucket.OptRegion
	// OptPrefix is the log prefix set on the distribution, used literally:
	// "cf-logs/" finds cf-logs/E2QWRUHAPOMQZL.2026-11-01-00.a1b2c3d4.gz.
	OptPrefix = logbucket.OptPrefix
	// OptDistributionIDs is a comma-separated list of distribution IDs whose
	// logs to read (required).
	OptDistributionIDs = "distribution_ids"
	// OptPublicBaseURL replaces scheme://host in every URL, for example when
	// the storage side knows the media under a different hostname.
	OptPublicBaseURL = "public_base_url"
	// OptURLScheme is the scheme of the URLs built from log lines (https or
	// http, default https). Requests over both schemes count towards one URL.
	OptURLScheme = "url_scheme"
	// OptConcurrency is how many log files are read at once (1-64,
	// default 8).
	OptConcurrency = "concurrency"
)

// maxConcurrency bounds OptConcurrency.
const maxConcurrency = 64

// Source is where the connector reads traffic from.
type Source string

// Sources.
const (
	// SourceS3 reads CloudFront standard access logs from an S3 bucket.
	SourceS3 Source = "s3"
)

// AuthMode is how the connector authenticates to S3.
type AuthMode = logbucket.AuthMode

// Auth modes, with the same meaning as in the s3 storage connector.
const (
	AuthStatic  = logbucket.AuthStatic
	AuthDefault = logbucket.AuthDefault
)

// Settings is the validated, non-secret configuration of a connector.
type Settings struct {
	// Settings holds the log bucket: Bucket, Region, Prefix, auth.
	logbucket.Settings

	Source          Source
	DistributionIDs []string
	// PublicBaseURL, when set, replaces scheme://host of every URL. It has
	// no trailing slash.
	PublicBaseURL *url.URL
	URLScheme     string
	Concurrency   int
}

// CloudFront distribution IDs are uppercase letters and digits, such as
// E2QWRUHAPOMQZL.
var distributionRe = regexp.MustCompile(`^[A-Z0-9]{6,32}$`)

// ParseSettings validates cfg and returns the connector settings.
func ParseSettings(cfg models.ProviderConfig) (Settings, error) {
	fail := func(format string, args ...any) (Settings, error) {
		return Settings{}, providererr.Configuration(ProviderName, "ParseSettings", fmt.Sprintf(format, args...))
	}
	opt := func(k string) string { return strings.TrimSpace(cfg.Options[k]) }

	s := Settings{
		Source:      SourceS3,
		URLScheme:   "https",
		Concurrency: defaultConcurrency,
	}

	switch src := Source(strings.ToLower(opt(OptSource))); src {
	case "", SourceS3:
	case "kinesis":
		return fail("option %q: real-time logs through Kinesis are not supported yet; use %q (standard logs in S3)", OptSource, SourceS3)
	default:
		return fail("option %q: unknown source %q (use %q)", OptSource, src, SourceS3)
	}

	bucket, err := logbucket.ParseSettings(ProviderName, cfg, "the bucket CloudFront delivers standard logs to")
	if err != nil {
		return Settings{}, err
	}
	s.Settings = bucket

	seen := map[string]bool{}
	for _, id := range strings.Split(opt(OptDistributionIDs), ",") {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		if !distributionRe.MatchString(id) {
			return fail("option %q: %q is not a CloudFront distribution ID (for example E2QWRUHAPOMQZL)", OptDistributionIDs, id)
		}
		seen[id] = true
		s.DistributionIDs = append(s.DistributionIDs, id)
	}
	if len(s.DistributionIDs) == 0 {
		return fail("option %q is required: a comma-separated list of distribution IDs, e.g. E2QWRUHAPOMQZL", OptDistributionIDs)
	}

	switch sc := strings.ToLower(opt(OptURLScheme)); sc {
	case "":
	case "http", "https":
		s.URLScheme = sc
	default:
		return fail("option %q: must be http or https", OptURLScheme)
	}

	if raw := opt(OptPublicBaseURL); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fail("option %q: must be an absolute http(s) URL", OptPublicBaseURL)
		}
		if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return fail("option %q: must not contain a query, fragment or user info", OptPublicBaseURL)
		}
		u.Path = strings.TrimSuffix(u.Path, "/")
		u.RawPath = ""
		s.PublicBaseURL = u
	}

	if raw := opt(OptConcurrency); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxConcurrency {
			return fail("option %q: must be an integer between 1 and %d", OptConcurrency, maxConcurrency)
		}
		s.Concurrency = n
	}
	return s, nil
}
