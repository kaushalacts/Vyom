package cloudflare

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/kaushalacts/vyom/internal/cdn/logbucket"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

// Option keys accepted in models.ProviderConfig.Options. With source logpush
// the log bucket's options (logbucket.OptBucket and the rest) apply too.
const (
	// OptSource selects where traffic is read from: "graphql" (default) or
	// "logpush".
	OptSource = "source"
	// OptZoneIDs is a comma-separated list of zone IDs to report on
	// (graphql, required).
	OptZoneIDs = "zone_ids"
	// OptAPIURL overrides the GraphQL endpoint (graphql, testing only).
	OptAPIURL = "api_url"
	// OptR2AccountID points the log bucket at Cloudflare R2 for that
	// account: endpoint https://<id>.r2.cloudflarestorage.com, region auto
	// (logpush).
	OptR2AccountID = "r2_account_id"
	// OptDateFolders says the Logpush destination path ends in {DATE}, so
	// logs sit in one YYYYMMDD folder per day (logpush, default true).
	OptDateFolders = "date_folders"
	// OptConcurrency is how many log files are read at once (logpush, 1-64,
	// default 8).
	OptConcurrency = "concurrency"
	// OptPublicBaseURL replaces scheme://host in every URL.
	OptPublicBaseURL = "public_base_url"
	// OptURLScheme is the scheme of the URLs (https or http, default https).
	OptURLScheme = "url_scheme"
)

// Source is where the connector reads traffic from.
type Source string

// Sources.
const (
	// SourceGraphQL queries the GraphQL Analytics API.
	SourceGraphQL Source = "graphql"
	// SourceLogpush reads HTTP request logs that Logpush delivers to an R2
	// or S3 bucket.
	SourceLogpush Source = "logpush"
)

const (
	defaultAPIURL      = "https://api.cloudflare.com/client/v4/graphql"
	apiHost            = "api.cloudflare.com"
	defaultConcurrency = 8
	maxConcurrency     = 64
)

// Settings is the validated, non-secret configuration of a connector.
type Settings struct {
	Source Source
	// PublicBaseURL, when set, replaces scheme://host of every URL. It has
	// no trailing slash.
	PublicBaseURL *url.URL
	URLScheme     string

	// GraphQL source.
	ZoneIDs     []string
	APIURL      *url.URL
	APITokenEnv string

	// Logpush source.
	Bucket      logbucket.Settings
	DateFolders bool
	Concurrency int
}

// RequiredEnv returns the environment variables the connector reads.
func (s Settings) RequiredEnv() []string {
	if s.Source == SourceGraphQL {
		return []string{s.APITokenEnv}
	}
	return s.Bucket.RequiredEnv()
}

// Cloudflare zone and account IDs are 32 lowercase hex digits.
var idRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ParseSettings validates cfg and returns the connector settings.
func ParseSettings(cfg models.ProviderConfig) (Settings, error) {
	fail := func(format string, args ...any) (Settings, error) {
		return Settings{}, providererr.Configuration(ProviderName, "ParseSettings", fmt.Sprintf(format, args...))
	}
	opt := func(k string) string { return strings.TrimSpace(cfg.Options[k]) }
	only := func(src Source, keys ...string) error {
		for _, k := range keys {
			if opt(k) != "" {
				_, err := fail("option %q only applies to source %q", k, src)
				return err
			}
		}
		return nil
	}
	s := Settings{URLScheme: "https"}

	switch src := Source(strings.ToLower(opt(OptSource))); src {
	case "", SourceGraphQL:
		s.Source = SourceGraphQL
	case SourceLogpush:
		s.Source = SourceLogpush
	default:
		return fail("option %q: unknown source %q (use %q or %q)", OptSource, src, SourceGraphQL, SourceLogpush)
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

	if s.Source == SourceGraphQL {
		if err := only(SourceLogpush, logbucket.OptBucket, logbucket.OptRegion, logbucket.OptPrefix,
			logbucket.OptEndpoint, logbucket.OptPathStyle, logbucket.OptAuth, logbucket.OptProfile,
			OptR2AccountID, OptDateFolders, OptConcurrency); err != nil {
			return Settings{}, err
		}
		return parseGraphQLSettings(s, cfg, fail)
	}
	if err := only(SourceGraphQL, OptZoneIDs, OptAPIURL); err != nil {
		return Settings{}, err
	}
	return parseLogpushSettings(s, cfg, fail)
}

type failFunc func(format string, args ...any) (Settings, error)

func parseGraphQLSettings(s Settings, cfg models.ProviderConfig, fail failFunc) (Settings, error) {
	opt := func(k string) string { return strings.TrimSpace(cfg.Options[k]) }

	seen := map[string]bool{}
	for _, id := range strings.Split(opt(OptZoneIDs), ",") {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" || seen[id] {
			continue
		}
		if !idRe.MatchString(id) {
			return fail("option %q: %q is not a Cloudflare zone ID (32 hex digits, shown on the zone's Overview page)", OptZoneIDs, id)
		}
		seen[id] = true
		s.ZoneIDs = append(s.ZoneIDs, id)
	}
	if len(s.ZoneIDs) == 0 {
		return fail("option %q is required: a comma-separated list of zone IDs", OptZoneIDs)
	}

	raw := opt(OptAPIURL)
	if raw == "" {
		raw = defaultAPIURL
	}
	u, err := parseAPIURL(raw)
	if err != nil {
		return fail("option %q: %v", OptAPIURL, err)
	}
	s.APIURL = u

	c := cfg.Credentials
	if c.AccessKeyIDEnv != "" || c.SecretAccessKeyEnv != "" || c.SessionTokenEnv != "" {
		return fail("source %q authenticates with an API token; set credential api_key_env instead of access keys", SourceGraphQL)
	}
	s.APITokenEnv = c.APIKeyEnv
	if s.APITokenEnv == "" {
		return fail("source %q needs credential api_key_env: the environment variable holding an API token with Zone Analytics Read", SourceGraphQL)
	}
	return s, nil
}

func parseLogpushSettings(s Settings, cfg models.ProviderConfig, fail failFunc) (Settings, error) {
	opt := func(k string) string { return strings.TrimSpace(cfg.Options[k]) }
	if cfg.Credentials.APIKeyEnv != "" {
		return fail("source %q reads the log bucket with access keys; remove credential api_key_env", SourceLogpush)
	}

	if acct := strings.ToLower(opt(OptR2AccountID)); acct != "" {
		if !idRe.MatchString(acct) {
			return fail("option %q: %q is not a Cloudflare account ID (32 hex digits)", OptR2AccountID, acct)
		}
		if opt(logbucket.OptEndpoint) != "" {
			return fail("set option %q or %q, not both", OptR2AccountID, logbucket.OptEndpoint)
		}
		options := maps.Clone(cfg.Options)
		options[logbucket.OptEndpoint] = "https://" + acct + ".r2.cloudflarestorage.com"
		if opt(logbucket.OptRegion) == "" {
			options[logbucket.OptRegion] = "auto"
		}
		cfg.Options = options
	}
	bucket, err := logbucket.ParseSettings(ProviderName, cfg, "the R2 or S3 bucket Logpush delivers HTTP request logs to")
	if err != nil {
		return Settings{}, err
	}
	s.Bucket = bucket

	s.DateFolders = true
	if raw := opt(OptDateFolders); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return fail("option %q: must be true or false", OptDateFolders)
		}
		s.DateFolders = v
	}
	s.Concurrency = defaultConcurrency
	if raw := opt(OptConcurrency); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxConcurrency {
			return fail("option %q: must be an integer between 1 and %d", OptConcurrency, maxConcurrency)
		}
		s.Concurrency = n
	}
	return s, nil
}

// parseAPIURL accepts Cloudflare's GraphQL endpoint, or a loopback URL for
// testing. Every request carries the API token, so no other host is allowed.
func parseAPIURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("not an absolute URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("must not contain user info, a query or a fragment")
	}
	switch host := strings.ToLower(u.Hostname()); {
	case logbucket.IsLoopback(host):
		if u.Scheme != "http" && u.Scheme != "https" {
			return nil, fmt.Errorf("scheme must be https")
		}
	case host == apiHost:
		if u.Scheme != "https" {
			return nil, fmt.Errorf("scheme must be https")
		}
	default:
		return nil, fmt.Errorf("%q is not the Cloudflare API (%s)", host, apiHost)
	}
	return u, nil
}
