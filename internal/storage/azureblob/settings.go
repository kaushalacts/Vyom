package azureblob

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
	// OptAccount is the storage account name (required).
	OptAccount = "account"
	// OptContainer is the blob container name (required).
	OptContainer = "container"
	// OptPrefix limits the inventory to blobs whose names start with it.
	OptPrefix = "prefix"
	// OptEndpoint overrides the service URL, for Azurite or sovereign clouds.
	// Defaults to https://<account>.blob.core.windows.net/.
	OptEndpoint = "endpoint"
	// OptPublicBaseURL is the base used to build ObjectMetadata.URL, for
	// example a CDN origin hostname. Defaults to the container URL.
	OptPublicBaseURL = "public_base_url"
	// OptAuth selects the auth mode: shared_key, sas or entra_id. When it is
	// absent, the mode is inferred from which credential reference is set.
	OptAuth = "auth"
	// OptPageSize is the listing page size (1-5000, default 5000).
	OptPageSize = "page_size"
)

// AuthMode is how the connector authenticates to Azure.
type AuthMode string

// Supported auth modes.
const (
	// AuthSharedKey signs requests with the storage account key
	// (credential reference account_key_env).
	AuthSharedKey AuthMode = "shared_key"
	// AuthSAS appends a shared access signature to every request
	// (credential reference sas_token_env).
	AuthSAS AuthMode = "sas"
	// AuthEntraID uses Microsoft Entra ID through DefaultAzureCredential:
	// environment variables, workload identity, managed identity, or the
	// Azure CLI login. No secret is referenced in Vyom's configuration.
	AuthEntraID AuthMode = "entra_id"
)

// maxPageSize is the largest page Azure's List Blobs operation returns.
const maxPageSize = 5000

// Settings is the validated, non-secret configuration of a connector.
type Settings struct {
	Account   string
	Container string
	Prefix    string
	// ServiceURL is the account endpoint with a trailing slash and no query.
	ServiceURL *url.URL
	// PublicBaseURL, when set, replaces the container URL in ObjectMetadata.URL.
	PublicBaseURL *url.URL
	Auth          AuthMode
	PageSize      int32
	// Secret references, copied from the provider config.
	AccountKeyEnv string
	SASTokenEnv   string
}

// ContainerURL returns the container's URL without any credentials.
func (s Settings) ContainerURL() string {
	return s.ServiceURL.String() + url.PathEscape(s.Container)
}

var (
	// Azure: 3-24 lowercase letters and digits.
	accountRe = regexp.MustCompile(`^[a-z0-9]{3,24}$`)
	// Azure: 3-63 chars, lowercase letters, digits and single hyphens, starting
	// and ending with a letter or digit. $root and $web are special containers.
	containerRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9]|-[a-z0-9]){2,62}$`)
)

// ParseSettings validates cfg and returns the connector settings.
func ParseSettings(cfg models.ProviderConfig) (Settings, error) {
	fail := func(format string, args ...any) (Settings, error) {
		return Settings{}, providererr.Configuration(ProviderName, "ParseSettings", fmt.Sprintf(format, args...))
	}

	opt := func(k string) string { return strings.TrimSpace(cfg.Options[k]) }
	s := Settings{
		Account:       opt(OptAccount),
		Container:     opt(OptContainer),
		Prefix:        cfg.Options[OptPrefix], // prefixes may legitimately contain spaces
		AccountKeyEnv: cfg.Credentials.AccountKeyEnv,
		SASTokenEnv:   cfg.Credentials.SASTokenEnv,
		PageSize:      maxPageSize,
	}

	if s.Account == "" {
		return fail("option %q is required (the storage account name)", OptAccount)
	}
	if !accountRe.MatchString(s.Account) {
		return fail("option %q: %q is not a valid storage account name (3-24 lowercase letters and digits)", OptAccount, s.Account)
	}
	if s.Container == "" {
		return fail("option %q is required (the blob container name)", OptContainer)
	}
	if s.Container != "$root" && s.Container != "$web" && !containerRe.MatchString(s.Container) {
		return fail("option %q: %q is not a valid container name (3-63 lowercase letters, digits and single hyphens)", OptContainer, s.Container)
	}

	if raw := opt(OptEndpoint); raw != "" {
		u, err := parseEndpoint(raw)
		if err != nil {
			return fail("option %q: %v", OptEndpoint, err)
		}
		s.ServiceURL = u
	} else {
		s.ServiceURL = &url.URL{Scheme: "https", Host: s.Account + ".blob.core.windows.net", Path: "/"}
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
		switch {
		case s.SASTokenEnv != "" && s.AccountKeyEnv != "":
			return fail("both account_key_env and sas_token_env are set; set option %q to choose one", OptAuth)
		case s.SASTokenEnv != "":
			s.Auth = AuthSAS
		case s.AccountKeyEnv != "":
			s.Auth = AuthSharedKey
		default:
			s.Auth = AuthEntraID
		}
	case AuthSharedKey:
		if s.AccountKeyEnv == "" {
			return fail("auth %q needs credential account_key_env", mode)
		}
		s.Auth = mode
	case AuthSAS:
		if s.SASTokenEnv == "" {
			return fail("auth %q needs credential sas_token_env", mode)
		}
		s.Auth = mode
	case AuthEntraID:
		s.Auth = mode
	default:
		return fail("option %q: unknown auth mode %q (use shared_key, sas or entra_id)", OptAuth, mode)
	}

	if s.Auth == AuthEntraID && s.ServiceURL.Scheme != "https" {
		return fail("auth %q requires an https endpoint; use shared_key or sas with a local emulator", AuthEntraID)
	}
	return s, nil
}

// parseEndpoint validates a custom service URL.
//
// Credentials are attached to every request sent to this URL, so plain http is
// only accepted for loopback hosts (the Azurite emulator). Anything else would
// send an account key signature or SAS token in clear text.
func parseEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("not a valid URL")
	}
	if u.Host == "" {
		return nil, fmt.Errorf("must be an absolute URL with a host")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("must not contain user info, a query or a fragment (put SAS tokens in sas_token_env)")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopback(u.Hostname()) {
			return nil, fmt.Errorf("plain http is only allowed for localhost (Azurite); use https")
		}
	default:
		return nil, fmt.Errorf("scheme must be https")
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	return u, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
