package s3store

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
	// OptBucket is the bucket name (required).
	OptBucket = "bucket"
	// OptRegion is the bucket's region, for example eu-west-1. When it is
	// absent, the region comes from the AWS environment (AWS_REGION or the
	// shared config profile); with a custom endpoint it defaults to us-east-1.
	OptRegion = "region"
	// OptPrefix limits the inventory to keys that start with it.
	OptPrefix = "prefix"
	// OptEndpoint overrides the service URL for S3-compatible services
	// (MinIO, Cloudflare R2, Ceph). Defaults to AWS.
	OptEndpoint = "endpoint"
	// OptPathStyle selects path-style addressing (https://host/bucket/key)
	// instead of virtual-hosted style. Defaults to true with a custom
	// endpoint and false for AWS.
	OptPathStyle = "path_style"
	// OptPublicBaseURL is the base used to build ObjectMetadata.URL, for
	// example a CDN origin hostname. Defaults to the bucket URL.
	OptPublicBaseURL = "public_base_url"
	// OptAuth selects the auth mode: static or default. When it is absent,
	// the mode is inferred from whether access_key_id_env is set.
	OptAuth = "auth"
	// OptProfile names a shared config profile (~/.aws/config) for default
	// auth.
	OptProfile = "profile"
	// OptPageSize is the listing page size (1-1000, default 1000).
	OptPageSize = "page_size"
)

// AuthMode is how the connector authenticates.
type AuthMode string

// Supported auth modes.
const (
	// AuthStatic signs requests with an access key from the environment
	// variables named by access_key_id_env and secret_access_key_env (and
	// session_token_env for temporary credentials).
	AuthStatic AuthMode = "static"
	// AuthDefault uses the AWS SDK's default credential chain: AWS_*
	// environment variables, the shared config and SSO, web identity
	// (EKS IRSA / Pod Identity), and ECS or EC2 instance roles. No secret is
	// referenced in Vyom's configuration.
	AuthDefault AuthMode = "default"
)

// maxPageSize is the largest page ListObjectsV2 returns.
const maxPageSize = 1000

// defaultCustomRegion is the signing region used with a custom endpoint when
// none is configured. MinIO accepts it; R2 accepts it as an alias of "auto".
const defaultCustomRegion = "us-east-1"

// Settings is the validated, non-secret configuration of a connector.
type Settings struct {
	Bucket string
	Region string
	Prefix string
	// Endpoint is the custom service URL without a trailing slash, or nil
	// for AWS.
	Endpoint  *url.URL
	PathStyle bool
	// PublicBaseURL, when set, replaces the bucket URL in ObjectMetadata.URL.
	PublicBaseURL *url.URL
	Auth          AuthMode
	Profile       string
	PageSize      int32
	// Secret references, copied from the provider config.
	AccessKeyIDEnv     string
	SecretAccessKeyEnv string
	SessionTokenEnv    string
}

// BucketURL returns the bucket's URL without credentials, with a trailing
// slash. With AWS and no region yet it uses the global endpoint.
func (s Settings) BucketURL() string {
	if s.Endpoint != nil {
		if s.PathStyle {
			return s.Endpoint.String() + "/" + url.PathEscape(s.Bucket) + "/"
		}
		u := *s.Endpoint
		u.Host = s.Bucket + "." + u.Host
		return u.String() + "/"
	}
	host := "s3.amazonaws.com"
	if s.Region != "" {
		host = "s3." + s.Region + ".amazonaws.com"
	}
	if s.PathStyle || strings.Contains(s.Bucket, ".") {
		// Dotted bucket names break virtual-hosted TLS certificates.
		return "https://" + host + "/" + url.PathEscape(s.Bucket) + "/"
	}
	return "https://" + s.Bucket + "." + host + "/"
}

// Host returns the host requests are sent to, for error messages.
func (s Settings) Host() string {
	if s.Endpoint != nil {
		return s.Endpoint.Host
	}
	if s.Region != "" {
		return "s3." + s.Region + ".amazonaws.com"
	}
	return "s3.amazonaws.com"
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

var (
	// S3 general purpose buckets: 3-63 lowercase letters, digits, dots and
	// hyphens, starting and ending with a letter or digit. Underscores and
	// uppercase are rejected by AWS and by every compatible service we know.
	bucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	// Shared config profile names: no whitespace, brackets or quotes.
	profileRe = regexp.MustCompile(`^[A-Za-z0-9_.@+-]{1,64}$`)
)

// ParseSettings validates cfg and returns the connector settings.
func ParseSettings(cfg models.ProviderConfig) (Settings, error) {
	fail := func(format string, args ...any) (Settings, error) {
		return Settings{}, providererr.Configuration(ProviderName, "ParseSettings", fmt.Sprintf(format, args...))
	}

	opt := func(k string) string { return strings.TrimSpace(cfg.Options[k]) }
	s := Settings{
		Bucket:             opt(OptBucket),
		Region:             opt(OptRegion),
		Prefix:             cfg.Options[OptPrefix], // keys may legitimately contain spaces
		Profile:            opt(OptProfile),
		PageSize:           maxPageSize,
		AccessKeyIDEnv:     cfg.Credentials.AccessKeyIDEnv,
		SecretAccessKeyEnv: cfg.Credentials.SecretAccessKeyEnv,
		SessionTokenEnv:    cfg.Credentials.SessionTokenEnv,
	}

	if s.Bucket == "" {
		return fail("option %q is required (the bucket name)", OptBucket)
	}
	if !bucketRe.MatchString(s.Bucket) || strings.Contains(s.Bucket, "..") || net.ParseIP(s.Bucket) != nil {
		return fail("option %q: %q is not a valid bucket name (3-63 lowercase letters, digits, dots and hyphens)", OptBucket, s.Bucket)
	}
	if s.Region != "" && !regionRe.MatchString(s.Region) {
		return fail("option %q: %q is not a valid region (for example eu-west-1)", OptRegion, s.Region)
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

	if raw := opt(OptPublicBaseURL); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fail("option %q: must be an absolute http(s) URL", OptPublicBaseURL)
		}
		if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return fail("option %q: must not contain a query, fragment or user info", OptPublicBaseURL)
		}
		if !strings.HasSuffix(u.Path, "/") {
			u.Path += "/"
		}
		s.PublicBaseURL = u
	}

	if raw := opt(OptPageSize); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxPageSize {
			return fail("option %q: must be an integer between 1 and %d", OptPageSize, maxPageSize)
		}
		s.PageSize = int32(n)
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
			return fail("option %q is required with auth %q (for example eu-west-1)", OptRegion, AuthStatic)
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

// parseEndpoint validates a custom service URL.
//
// Every request to this URL is signed with the access key, so plain http is
// only accepted for loopback hosts (a local MinIO). Anything else would expose
// the signed requests, and the session token they carry, on the network.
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
