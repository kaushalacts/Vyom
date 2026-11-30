package akamai

import (
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

// Option keys accepted in models.ProviderConfig.Options.
const (
	// OptHost is the EdgeGrid API hostname from the API client's .edgerc,
	// e.g. akab-xxxx.luna.akamaiapis.net (required).
	OptHost = "host"
	// OptCPCodes is a comma-separated list of CP codes to report on (required:
	// URL reports are scoped to CP codes).
	OptCPCodes = "cp_codes"
	// OptAccountSwitchKey lets a partner or multi-account API client act on
	// another account.
	OptAccountSwitchKey = "account_switch_key"
	// OptURLScheme is prepended to report rows, which Akamai returns as
	// "hostname/path" without a scheme. Defaults to https.
	OptURLScheme = "url_scheme"
	// OptRowLimit caps rows per report request (Akamai's maximum is 25000,
	// which is also the most URLs a URL report can return).
	OptRowLimit = "row_limit"
)

// Settings is the validated, non-secret configuration of a connector.
type Settings struct {
	// APIBase is scheme://host of the EdgeGrid API, no path or trailing slash.
	APIBase          *url.URL
	CPCodes          []string
	AccountSwitchKey string
	URLScheme        string
	RowLimit         int

	ClientTokenEnv  string
	ClientSecretEnv string
	AccessTokenEnv  string
}

// ParseSettings validates cfg and returns the connector settings.
func ParseSettings(cfg models.ProviderConfig) (Settings, error) {
	fail := func(format string, args ...any) (Settings, error) {
		return Settings{}, providererr.Configuration(ProviderName, "ParseSettings", fmt.Sprintf(format, args...))
	}
	opt := func(k string) string { return strings.TrimSpace(cfg.Options[k]) }

	s := Settings{
		AccountSwitchKey: opt(OptAccountSwitchKey),
		URLScheme:        "https",
		RowLimit:         maxRowLimit,
		ClientTokenEnv:   cfg.Credentials.ClientTokenEnv,
		ClientSecretEnv:  cfg.Credentials.ClientSecretEnv,
		AccessTokenEnv:   cfg.Credentials.AccessTokenEnv,
	}

	host := opt(OptHost)
	if host == "" {
		return fail("option %q is required (the API hostname from your .edgerc, e.g. akab-xxxx.luna.akamaiapis.net)", OptHost)
	}
	u, err := parseAPIHost(host)
	if err != nil {
		return fail("option %q: %v", OptHost, err)
	}
	s.APIBase = u

	for _, c := range strings.Split(opt(OptCPCodes), ",") {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if _, err := strconv.ParseUint(c, 10, 32); err != nil {
			return fail("option %q: %q is not a numeric CP code", OptCPCodes, c)
		}
		s.CPCodes = append(s.CPCodes, c)
	}
	if len(s.CPCodes) == 0 {
		return fail("option %q is required: a comma-separated list of CP codes, e.g. 123456,234567", OptCPCodes)
	}

	switch sc := strings.ToLower(opt(OptURLScheme)); sc {
	case "":
	case "http", "https":
		s.URLScheme = sc
	default:
		return fail("option %q: must be http or https", OptURLScheme)
	}

	if raw := opt(OptRowLimit); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxRowLimit {
			return fail("option %q: must be an integer between 1 and %d", OptRowLimit, maxRowLimit)
		}
		s.RowLimit = n
	}

	var missing []string
	for ref, v := range map[string]string{
		"client_token_env": s.ClientTokenEnv, "client_secret_env": s.ClientSecretEnv, "access_token_env": s.AccessTokenEnv,
	} {
		if v == "" {
			missing = append(missing, ref)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fail("EdgeGrid credentials are required: set %s", strings.Join(missing, ", "))
	}
	return s, nil
}

// RequiredEnv returns the environment variables the connector reads.
func (s Settings) RequiredEnv() []string {
	return []string{s.ClientTokenEnv, s.ClientSecretEnv, s.AccessTokenEnv}
}

// parseAPIHost accepts a bare hostname (as written in .edgerc) or an
// absolute URL.
//
// Every request carries the client and access tokens plus a signature, so
// requests may only go to Akamai's API domain, or to a loopback address for
// local testing.
func parseAPIHost(raw string) (*url.URL, error) {
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("not a valid hostname")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return nil, fmt.Errorf("must be a hostname only, without a path, query or user info")
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case isLoopback(host):
		if u.Scheme != "http" && u.Scheme != "https" {
			return nil, fmt.Errorf("scheme must be https")
		}
	case strings.HasSuffix(host, ".akamaiapis.net"):
		if u.Scheme != "https" {
			return nil, fmt.Errorf("scheme must be https")
		}
	default:
		return nil, fmt.Errorf("%q is not an Akamai API host (expected *.akamaiapis.net)", host)
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
