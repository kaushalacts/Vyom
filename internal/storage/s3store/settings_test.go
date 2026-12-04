package s3store

import (
	"strings"
	"testing"

	"github.com/kaushalacts/vyom/pkg/models"
)

func TestParseSettings(t *testing.T) {
	static := models.SecretRefs{AccessKeyIDEnv: "K", SecretAccessKeyEnv: "S"}
	cases := []struct {
		name    string
		opts    map[string]string
		creds   models.SecretRefs
		wantErr string
		check   func(t *testing.T, s Settings)
	}{
		{name: "static on AWS", opts: map[string]string{"bucket": "media", "region": "eu-west-1"}, creds: static,
			check: func(t *testing.T, s Settings) {
				if s.Auth != AuthStatic || s.PathStyle || s.Endpoint != nil || s.PageSize != 1000 {
					t.Errorf("%+v", s)
				}
				if got := strings.Join(s.RequiredEnv(), ","); got != "K,S" {
					t.Errorf("RequiredEnv = %s", got)
				}
			}},
		{name: "default chain inferred", opts: map[string]string{"bucket": "media", "profile": "prod-sso"},
			check: func(t *testing.T, s Settings) {
				if s.Auth != AuthDefault || s.Profile != "prod-sso" || s.RequiredEnv() != nil {
					t.Errorf("%+v", s)
				}
			}},
		{name: "custom endpoint defaults", opts: map[string]string{"bucket": "media", "endpoint": "https://minio.example.com/"}, creds: static,
			check: func(t *testing.T, s Settings) {
				if !s.PathStyle || s.Region != "us-east-1" || s.Endpoint.String() != "https://minio.example.com" {
					t.Errorf("%+v endpoint=%s", s, s.Endpoint)
				}
			}},
		{name: "R2 region auto", opts: map[string]string{"bucket": "media", "region": "auto", "endpoint": "https://acct.r2.cloudflarestorage.com"}, creds: static,
			check: func(t *testing.T, s Settings) {
				if s.Region != "auto" {
					t.Errorf("region %q", s.Region)
				}
			}},
		{name: "session token", opts: map[string]string{"bucket": "media", "region": "eu-west-1"},
			creds: models.SecretRefs{AccessKeyIDEnv: "K", SecretAccessKeyEnv: "S", SessionTokenEnv: "T"},
			check: func(t *testing.T, s Settings) {
				if got := strings.Join(s.RequiredEnv(), ","); got != "K,S,T" {
					t.Errorf("RequiredEnv = %s", got)
				}
			}},
		{name: "localhost http", opts: map[string]string{"bucket": "media", "endpoint": "http://127.0.0.1:9000"}, creds: static},
		{name: "page size", opts: map[string]string{"bucket": "media", "region": "eu-west-1", "page_size": "10"}, creds: static,
			check: func(t *testing.T, s Settings) {
				if s.PageSize != 10 {
					t.Errorf("PageSize = %d", s.PageSize)
				}
			}},

		{name: "no bucket", opts: map[string]string{}, wantErr: `"bucket" is required`},
		{name: "uppercase bucket", opts: map[string]string{"bucket": "Media"}, wantErr: "not a valid bucket name"},
		{name: "underscore bucket", opts: map[string]string{"bucket": "my_media"}, wantErr: "not a valid bucket name"},
		{name: "ip bucket", opts: map[string]string{"bucket": "192.168.1.1"}, wantErr: "not a valid bucket name"},
		{name: "double dot", opts: map[string]string{"bucket": "a..b"}, wantErr: "not a valid bucket name"},
		{name: "bad region", opts: map[string]string{"bucket": "media", "region": "EU West"}, wantErr: "not a valid region"},
		{name: "http remote", opts: map[string]string{"bucket": "media", "endpoint": "http://minio.example.com"}, creds: static, wantErr: "only allowed for localhost"},
		{name: "endpoint path", opts: map[string]string{"bucket": "media", "endpoint": "https://minio.example.com/media"}, creds: static, wantErr: "must not contain a path"},
		{name: "endpoint userinfo", opts: map[string]string{"bucket": "media", "endpoint": "https://u:p@minio.example.com"}, creds: static, wantErr: "user info"},
		{name: "bad path_style", opts: map[string]string{"bucket": "media", "region": "eu-west-1", "path_style": "yes please"}, creds: static, wantErr: "true or false"},
		{name: "page size too big", opts: map[string]string{"bucket": "media", "region": "eu-west-1", "page_size": "5000"}, creds: static, wantErr: "between 1 and 1000"},
		{name: "static without region", opts: map[string]string{"bucket": "media"}, creds: static, wantErr: `"region" is required`},
		{name: "static half set", opts: map[string]string{"bucket": "media", "region": "eu-west-1"},
			creds: models.SecretRefs{AccessKeyIDEnv: "K"}, wantErr: "needs credentials access_key_id_env and secret_access_key_env"},
		{name: "default with keys", opts: map[string]string{"bucket": "media", "auth": "default"}, creds: static, wantErr: "remove the access key"},
		{name: "profile with static", opts: map[string]string{"bucket": "media", "region": "eu-west-1", "profile": "p"}, creds: static, wantErr: "only applies"},
		{name: "bad profile", opts: map[string]string{"bucket": "media", "profile": "a b"}, wantErr: "not a valid profile"},
		{name: "unknown auth", opts: map[string]string{"bucket": "media", "auth": "iam"}, wantErr: "unknown auth mode"},
		{name: "public base url query", opts: map[string]string{"bucket": "media", "region": "eu-west-1", "public_base_url": "https://cdn.example.com/?x=1"}, creds: static, wantErr: "must not contain a query"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := ParseSettings(models.ProviderConfig{Options: c.opts, Credentials: c.creds})
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.check != nil {
				c.check(t, s)
			}
		})
	}
}
