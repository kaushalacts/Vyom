package cloudflare

import (
	"strings"
	"testing"

	"github.com/kaushalacts/vyom/internal/cdn/logbucket"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

func cfg(opts map[string]string, creds models.SecretRefs) models.ProviderConfig {
	return models.ProviderConfig{Kind: models.KindCDN, Type: models.ProviderCloudflare, Name: "cf", Options: opts, Credentials: creds}
}

var (
	tokenCreds  = models.SecretRefs{APIKeyEnv: "CF_TOKEN"}
	staticCreds = models.SecretRefs{AccessKeyIDEnv: "R2_ID", SecretAccessKeyEnv: "R2_SECRET"}
)

func TestParseSettingsGraphQLDefaults(t *testing.T) {
	s, err := ParseSettings(cfg(map[string]string{"zone_ids": " " + strings.ToUpper(zoneA) + "," + zoneA + " , " + zoneB}, tokenCreds))
	if err != nil {
		t.Fatal(err)
	}
	if s.Source != SourceGraphQL || s.URLScheme != "https" || s.APIURL.String() != defaultAPIURL {
		t.Errorf("settings = %+v", s)
	}
	if strings.Join(s.ZoneIDs, ",") != zoneA+","+zoneB {
		t.Errorf("zone IDs = %v", s.ZoneIDs)
	}
	if strings.Join(s.RequiredEnv(), ",") != "CF_TOKEN" {
		t.Errorf("required env = %v", s.RequiredEnv())
	}
}

func TestParseSettingsLogpushR2(t *testing.T) {
	s, err := ParseSettings(cfg(map[string]string{
		"source": "LOGPUSH", "bucket": "cf-logs", "r2_account_id": zoneB, "prefix": "http_requests/",
		"public_base_url": "https://img.example.com/",
	}, staticCreds))
	if err != nil {
		t.Fatal(err)
	}
	b := s.Bucket
	if s.Source != SourceLogpush || b.Endpoint.String() != "https://"+zoneB+".r2.cloudflarestorage.com" ||
		b.Region != "auto" || !b.PathStyle || b.Prefix != "http_requests/" || b.Auth != logbucket.AuthStatic {
		t.Errorf("bucket = %+v", b)
	}
	if !s.DateFolders || s.Concurrency != 8 || s.PublicBaseURL.String() != "https://img.example.com" {
		t.Errorf("settings = %+v", s)
	}
	if strings.Join(s.RequiredEnv(), ",") != "R2_ID,R2_SECRET" {
		t.Errorf("required env = %v", s.RequiredEnv())
	}
}

func TestParseSettingsErrors(t *testing.T) {
	gql := func(extra map[string]string) map[string]string {
		o := map[string]string{"zone_ids": zoneA}
		for k, v := range extra {
			o[k] = v
		}
		return o
	}
	lp := func(extra map[string]string) map[string]string {
		o := map[string]string{"source": "logpush", "bucket": "cf-logs", "region": "auto"}
		for k, v := range extra {
			o[k] = v
		}
		return o
	}
	cases := []struct {
		name  string
		opts  map[string]string
		creds models.SecretRefs
		want  string
	}{
		{"unknown source", gql(map[string]string{"source": "ftp"}), tokenCreds, "unknown source"},
		{"no zones", map[string]string{"zone_ids": " , "}, tokenCreds, `"zone_ids" is required`},
		{"bad zone", gql(map[string]string{"zone_ids": "example.com"}), tokenCreds, "not a Cloudflare zone ID"},
		{"no token", gql(nil), models.SecretRefs{}, "api_key_env"},
		{"graphql with keys", gql(nil), staticCreds, "API token"},
		{"api url elsewhere", gql(map[string]string{"api_url": "https://evil.example/graphql"}), tokenCreds, "not the Cloudflare API"},
		{"api url http", gql(map[string]string{"api_url": "http://api.cloudflare.com/client/v4/graphql"}), tokenCreds, "https"},
		{"bucket option on graphql", gql(map[string]string{"bucket": "x"}), tokenCreds, "only applies to source \"logpush\""},
		{"zones on logpush", lp(map[string]string{"zone_ids": zoneA}), staticCreds, "only applies to source \"graphql\""},
		{"token on logpush", lp(nil), tokenCreds, "remove credential api_key_env"},
		{"no bucket", map[string]string{"source": "logpush"}, staticCreds, `"bucket" is required`},
		{"bad account", lp(map[string]string{"r2_account_id": "acct"}), staticCreds, "not a Cloudflare account ID"},
		{"account and endpoint", lp(map[string]string{"r2_account_id": zoneA, "endpoint": "https://x.example"}), staticCreds, "not both"},
		{"bad date folders", lp(map[string]string{"date_folders": "maybe"}), staticCreds, "true or false"},
		{"concurrency zero", lp(map[string]string{"concurrency": "0"}), staticCreds, "between 1 and 64"},
		{"bad scheme", gql(map[string]string{"url_scheme": "ftp"}), tokenCreds, "http or https"},
		{"bad base url", gql(map[string]string{"public_base_url": "img.example.com"}), tokenCreds, "absolute http(s) URL"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseSettings(cfg(c.opts, c.creds))
			if !providererr.Is(err, providererr.KindConfiguration) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want configuration error containing %q", err, c.want)
			}
		})
	}
}
