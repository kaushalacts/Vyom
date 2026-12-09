package cloudfront

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

// Option keys accepted in models.ProviderConfig.Options.
const (
	// OptSource selects where traffic is read from. Only "s3" (standard
	// access logs delivered to an S3 bucket) is implemented; real-time logs
	// through Kinesis are planned.
	OptSource = "source"
	// OptBucket is the bucket CloudFront delivers standard logs to (required).
	OptBucket = "bucket"
	// OptRegion is the log bucket's region. With the default credential
	// chain it may come from AWS_REGION or the profile instead.
	OptRegion = "region"
	// OptPrefix is the log prefix set on the distribution, used literally:
	// "cf-logs/" finds cf-logs/E2QWRUHAPOMQZL.2026-11-01-00.a1b2c3d4.gz.
	OptPrefix = "prefix"
	// OptDistributionIDs is a comma-separated list of distribution IDs whose
	// logs to read (required).
	OptDistributionIDs = "distribution_ids"
	// OptPublicBaseURL replaces scheme://host in every URL, for example when
	// the storage side knows the media under a different hostname.
	OptPublicBaseURL = "public_base_url"
	// OptURLScheme is the scheme of the URLs built from log lines (https or
	// http, default https). Requests over both schemes count towards one URL.
	OptURLScheme = "url_scheme"
	// OptEndpoint overrides the S3 service URL (testing, S3-compatible
	// stores). http is accepted only for localhost.
	OptEndpoint = "endpoint"
	// OptPathStyle selects path-style S3 addressing.
	OptPathStyle = "path_style"
	// OptAuth is static or default, as for the s3 storage connector.
	OptAuth = "auth"
	// OptProfile names a shared config profile for default auth.
	OptProfile = "profile"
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
type AuthMode string

// Auth modes, with the same meaning as in the s3 storage connector.
const (
	// AuthStatic signs with an access key read from the environment
	// variables named by access_key_id_env and secret_access_key_env.
	AuthStatic AuthMode = "static"
	// AuthDefault uses the AWS SDK default credential chain.
	AuthDefault AuthMode = "default"
)

// defaultCustomRegion is the signing region with a custom endpoint.
const defaultCustomRegion = "us-east-1"

// Settings is the validated, non-secret configuration of a connector.
type Settings struct {
	Source          Source
	Bucket          string
	Region          string
	Prefix          string
	DistributionIDs []string
	// PublicBaseURL, when set, replaces scheme://host of every URL. It has
	// no trailing slash.
	PublicBaseURL *url.URL
	URLScheme     string
	Endpoint      *url.URL
	PathStyle     bool
	Auth          AuthMode
	Profile       string
	Concurrency   int

	AccessKeyIDEnv     string
	SecretAccessKeyEnv string
	SessionTokenEnv    string
}

// RequiredEnv returns the environment variables the connector reads.
func (s Settings) RequiredEnv() []string {
	if s.Auth != AuthStatic {
		return nil
	}
	out := []string{s.AccessKeyIDEnv, s.SecretAccessKeyEnv}
	if s.SessionTokenEnv != "" {
		out = append(out, s.SessionTokenEnv)
	}
	return out
}

// Host returns the S3 host requests go to, for error messages.
func (s Settings) Host() string {
	if s.Endpoint != nil {
		return s.Endpoint.Host
	}
	if s.Region != "" {
		return "s3." + s.Region + ".amazonaws.com"
	}
	return "s3.amazonaws.com"
}

var (
	bucketRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	profileRe = regexp.MustCompile(`^[A-Za-z0-9_.@+-]{1,64}$`)
	// CloudFront distribution IDs are uppercase letters and digits, such as
	// E2QWRUHAPOMQZL.
	distributionRe = regexp.MustCompile(`^[A-Z0-9]{6,32}$`)
)

// ParseSettings validates cfg and returns the connector settings.
func ParseSettings(cfg models.ProviderConfig) (Settings, error) {
	fail := func(format string, args ...any) (Settings, error) {
		return Settings{}, providererr.Configuration(ProviderName, "ParseSettings", fmt.Sprintf(format, args...))
	}
	opt := func(k string) string { return strings.TrimSpace(cfg.Options[k]) }

	s := Settings{
		Source:             SourceS3,
		Bucket:             opt(OptBucket),
		Region:             opt(OptRegion),
		Prefix:             opt(OptPrefix),
		URLScheme:          "https",
		Profile:            opt(OptProfile),
		Concurrency:        defaultConcurrency,
		AccessKeyIDEnv:     cfg.Credentials.AccessKeyIDEnv,
		SecretAccessKeyEnv: cfg.Credentials.SecretAccessKeyEnv,
		SessionTokenEnv:    cfg.Credentials.SessionTokenEnv,
	}

	switch src := Source(strings.ToLower(opt(OptSource))); src {
	case "", SourceS3:
	case "kinesis":
		return fail("option %q: real-time logs through Kinesis are not supported yet; use %q (standard logs in S3)", OptSource, SourceS3)
	default:
		return fail("option %q: unknown source %q (use %q)", OptSource, src, SourceS3)
	}

	if s.Bucket == "" {
		return fail("option %q is required (the bucket CloudFront delivers standard logs to)", OptBucket)
	}
	// The console shows the log bucket as name.s3.amazonaws.com; accept that.
	s.Bucket = strings.TrimSuffix(s.Bucket, ".s3.amazonaws.com")
	if !bucketRe.MatchString(s.Bucket) || strings.Contains(s.Bucket, "..") || net.ParseIP(s.Bucket) != nil {
		return fail("option %q: %q is not a valid bucket name", OptBucket, s.Bucket)
	}
	if s.Region != "" && !regionRe.MatchString(s.Region) {
		return fail("option %q: %q is not a valid region (for example us-east-1)", OptRegion, s.Region)
	}
	if strings.HasPrefix(s.Prefix, "/") {
		return fail("option %q: must not start with \"/\"", OptPrefix)
	}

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

	if raw := opt(OptEndpoint); raw != "" {
		u, err := parseEndpoint(raw)
		if err != nil {
			return fail("option %q: %v", OptEndpoint, err)
		}
		s.Endpoint = u
		s.PathStyle = true
		if s.Region == "" {
			s.Region = defaultCustomRegion
		}
	}
	if raw := opt(OptPathStyle); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return fail("option %q: must be true or false", OptPathStyle)
		}
		s.PathStyle = v
	}

	if raw := opt(OptConcurrency); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxConcurrency {
			return fail("option %q: must be an integer between 1 and %d", OptConcurrency, maxConcurrency)
		}
		s.Concurrency = n
	}

	switch mode := AuthMode(opt(OptAuth)); mode {
	case "":
		if s.AccessKeyIDEnv != "" || s.SecretAccessKeyEnv != "" {
			s.Auth = AuthStatic
		} else {
			s.Auth = AuthDefault
		}
	case AuthStatic, AuthDefault:
		s.Auth = mode
	default:
		return fail("option %q: unknown auth mode %q (use static or default)", OptAuth, mode)
	}
	switch s.Auth {
	case AuthStatic:
		if s.AccessKeyIDEnv == "" || s.SecretAccessKeyEnv == "" {
			return fail("auth %q needs credentials access_key_id_env and secret_access_key_env", AuthStatic)
		}
		if s.Profile != "" {
			return fail("option %q only applies to auth %q", OptProfile, AuthDefault)
		}
		if s.Region == "" {
			return fail("option %q is required with auth %q (the log bucket's region)", OptRegion, AuthStatic)
		}
	case AuthDefault:
		if s.AccessKeyIDEnv != "" || s.SecretAccessKeyEnv != "" || s.SessionTokenEnv != "" {
			return fail("auth %q reads credentials from the AWS environment; remove the access key credentials or use auth %q", AuthDefault, AuthStatic)
		}
		if s.Profile != "" && !profileRe.MatchString(s.Profile) {
			return fail("option %q: %q is not a valid profile name", OptProfile, s.Profile)
		}
	}
	return s, nil
}

// parseEndpoint validates a custom S3 service URL. Requests to it are signed,
// so plain http is only accepted for loopback hosts.
func parseEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("not a valid URL")
	}
	if u.Host == "" {
		return nil, fmt.Errorf("must be an absolute URL with a host")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("must not contain user info, a query or a fragment")
	}
	if u.Path != "" && u.Path != "/" {
		return nil, fmt.Errorf("must not contain a path; set the bucket with option %q", OptBucket)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopback(u.Hostname()) {
			return nil, fmt.Errorf("plain http is only allowed for localhost; use https")
		}
	default:
		return nil, fmt.Errorf("scheme must be https")
	}
	u.Path = ""
	return u, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
