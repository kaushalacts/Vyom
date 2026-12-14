// Package logbucket reads CDN log files from an S3 or S3-compatible bucket
// (Amazon S3, Cloudflare R2, MinIO).
//
// Several CDNs can only report traffic per URL through their access logs,
// which they deliver to a bucket: CloudFront standard logs, Cloudflare
// Logpush. This package holds what their connectors share: the bucket
// options, the S3 client with its two authentication modes, error
// classification, and a bounded pool that reads many log files at once. The
// log formats themselves stay in each connector.
package logbucket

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

// Option keys a connector accepts for its log bucket.
const (
	// OptBucket is the bucket the CDN delivers logs to (required).
	OptBucket = "bucket"
	// OptRegion is the log bucket's region. With the default credential
	// chain it may come from AWS_REGION or the profile instead.
	OptRegion = "region"
	// OptPrefix is the folder the logs are delivered under, used literally.
	OptPrefix = "prefix"
	// OptEndpoint overrides the S3 service URL (S3-compatible stores,
	// testing). http is accepted only for localhost.
	OptEndpoint = "endpoint"
	// OptPathStyle selects path-style S3 addressing.
	OptPathStyle = "path_style"
	// OptAuth is static or default, as for the s3 storage connector.
	OptAuth = "auth"
	// OptProfile names a shared config profile for default auth.
	OptProfile = "profile"
)

// AuthMode is how the connector authenticates to the bucket.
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

// Settings is the validated, non-secret configuration of a log bucket.
type Settings struct {
	Bucket    string
	Region    string
	Prefix    string
	Endpoint  *url.URL
	PathStyle bool
	Auth      AuthMode
	Profile   string

	AccessKeyIDEnv     string
	SecretAccessKeyEnv string
	SessionTokenEnv    string
}

// RequiredEnv returns the environment variables the bucket client reads.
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
)

// ParseSettings validates the bucket options and credentials of cfg. provider
// names the connector in errors; bucketHint says, in a few words, which
// bucket is meant ("the bucket CloudFront delivers standard logs to").
func ParseSettings(provider string, cfg models.ProviderConfig, bucketHint string) (Settings, error) {
	fail := func(format string, args ...any) (Settings, error) {
		return Settings{}, providererr.Configuration(provider, "ParseSettings", fmt.Sprintf(format, args...))
	}
	opt := func(k string) string { return strings.TrimSpace(cfg.Options[k]) }

	s := Settings{
		Bucket:             opt(OptBucket),
		Region:             opt(OptRegion),
		Prefix:             opt(OptPrefix),
		Profile:            opt(OptProfile),
		AccessKeyIDEnv:     cfg.Credentials.AccessKeyIDEnv,
		SecretAccessKeyEnv: cfg.Credentials.SecretAccessKeyEnv,
		SessionTokenEnv:    cfg.Credentials.SessionTokenEnv,
	}

	if s.Bucket == "" {
		return fail("option %q is required (%s)", OptBucket, bucketHint)
	}
	// The AWS console shows a bucket as name.s3.amazonaws.com; accept that.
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

	if raw := opt(OptEndpoint); raw != "" {
		u, err := ParseEndpoint(raw)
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

// ParseEndpoint validates a custom S3 service URL. Requests to it are signed,
// so plain http is only accepted for loopback hosts.
func ParseEndpoint(raw string) (*url.URL, error) {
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
		if !IsLoopback(u.Hostname()) {
			return nil, fmt.Errorf("plain http is only allowed for localhost; use https")
		}
	default:
		return nil, fmt.Errorf("scheme must be https")
	}
	u.Path = ""
	return u, nil
}

// IsLoopback reports whether host is localhost or a loopback address.
func IsLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
