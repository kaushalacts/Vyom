package cloudfront

import (
	"strings"
	"testing"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

func cfg(opts map[string]string, creds models.SecretRefs) models.ProviderConfig {
	return models.ProviderConfig{Kind: models.KindCDN, Type: models.ProviderCloudFront, Name: "cf", Options: opts, Credentials: creds}
}

var staticCreds = models.SecretRefs{AccessKeyIDEnv: "CF_ID", SecretAccessKeyEnv: "CF_SECRET"}

func TestParseSettingsDefaults(t *testing.T) {
	s, err := ParseSettings(cfg(map[string]string{
		"bucket": "my-logs.s3.amazonaws.com", "distribution_ids": " E2QWRUHAPOMQZL,E2QWRUHAPOMQZL , E1ABCDEFGHIJKL",
	}, models.SecretRefs{}))
	if err != nil {
		t.Fatal(err)
	}
	if s.Source != SourceS3 || s.Bucket != "my-logs" || s.Auth != AuthDefault || s.URLScheme != "https" || s.Concurrency != 8 {
		t.Errorf("settings = %+v", s)
	}
	if strings.Join(s.DistributionIDs, ",") != "E2QWRUHAPOMQZL,E1ABCDEFGHIJKL" {
		t.Errorf("distribution IDs = %v", s.DistributionIDs)
	}
	if s.RequiredEnv() != nil {
		t.Errorf("default auth needs no env, got %v", s.RequiredEnv())
	}
}

func TestParseSettingsStatic(t *testing.T) {
	s, err := ParseSettings(cfg(map[string]string{
		"bucket": "my-logs", "region": "eu-west-1", "distribution_ids": "E2QWRUHAPOMQZL",
		"public_base_url": "https://img.example.com/", "url_scheme": "HTTP",
	}, staticCreds))
	if err != nil {
		t.Fatal(err)
	}
	if s.Auth != AuthStatic || s.PublicBaseURL.String() != "https://img.example.com" || s.URLScheme != "http" {
		t.Errorf("settings = %+v", s)
	}
	if got := strings.Join(s.RequiredEnv(), ","); got != "CF_ID,CF_SECRET" {
		t.Errorf("required env = %s", got)
	}
}

func TestParseSettingsErrors(t *testing.T) {
	base := func(extra map[string]string) map[string]string {
		o := map[string]string{"bucket": "my-logs", "region": "eu-west-1", "distribution_ids": "E2QWRUHAPOMQZL"}
		for k, v := range extra {
			if v == "<unset>" {
				delete(o, k)
				continue
			}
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
		{"no bucket", base(map[string]string{"bucket": "<unset>"}), staticCreds, `"bucket" is required`},
		{"bad bucket", base(map[string]string{"bucket": "My_Logs"}), staticCreds, "not a valid bucket"},
		{"no distributions", base(map[string]string{"distribution_ids": " , "}), staticCreds, `"distribution_ids" is required`},
		{"bad distribution", base(map[string]string{"distribution_ids": "e2qw-bad"}), staticCreds, "not a CloudFront distribution ID"},
		{"kinesis", base(map[string]string{"source": "kinesis"}), staticCreds, "not supported yet"},
		{"unknown source", base(map[string]string{"source": "ftp"}), staticCreds, "unknown source"},
		{"bad scheme", base(map[string]string{"url_scheme": "ftp"}), staticCreds, "http or https"},
		{"bad base url", base(map[string]string{"public_base_url": "img.example.com"}), staticCreds, "absolute http(s) URL"},
		{"base url query", base(map[string]string{"public_base_url": "https://img.example.com/?a=1"}), staticCreds, "query"},
		{"http endpoint", base(map[string]string{"endpoint": "http://s3.example.com"}), staticCreds, "only allowed for localhost"},
		{"slash prefix", base(map[string]string{"prefix": "/logs/"}), staticCreds, "must not start"},
		{"static no region", base(map[string]string{"region": "<unset>"}), staticCreds, `"region" is required`},
		{"static half creds", base(nil), models.SecretRefs{AccessKeyIDEnv: "CF_ID"}, "secret_access_key_env"},
		{"default with keys", base(map[string]string{"auth": "default"}), staticCreds, "remove the access key"},
		{"static with profile", base(map[string]string{"profile": "prod"}), staticCreds, "only applies"},
		{"concurrency zero", base(map[string]string{"concurrency": "0"}), staticCreds, "between 1 and 64"},
		{"concurrency huge", base(map[string]string{"concurrency": "500"}), staticCreds, "between 1 and 64"},
		{"bad auth", base(map[string]string{"auth": "magic"}), staticCreds, "unknown auth mode"},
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
