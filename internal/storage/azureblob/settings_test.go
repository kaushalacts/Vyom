package azureblob

import (
	"strings"
	"testing"

	"github.com/kaushalacts/vyom/pkg/models"
)

func TestParseSettings(t *testing.T) {
	base := func() map[string]string {
		return map[string]string{OptAccount: "mediaprod01", OptContainer: "images"}
	}
	with := func(kv ...string) map[string]string {
		m := base()
		for i := 0; i+1 < len(kv); i += 2 {
			if kv[i+1] == "<delete>" {
				delete(m, kv[i])
			} else {
				m[kv[i]] = kv[i+1]
			}
		}
		return m
	}

	tests := []struct {
		name     string
		opts     map[string]string
		creds    models.SecretRefs
		wantErr  string
		wantAuth AuthMode
		wantURL  string
	}{
		{name: "defaults to entra id and public endpoint", opts: base(),
			wantAuth: AuthEntraID, wantURL: "https://mediaprod01.blob.core.windows.net/images"},
		{name: "account key infers shared_key", opts: base(), creds: models.SecretRefs{AccountKeyEnv: "K"}, wantAuth: AuthSharedKey},
		{name: "sas infers sas", opts: base(), creds: models.SecretRefs{SASTokenEnv: "S"}, wantAuth: AuthSAS},
		{name: "both creds need explicit auth", opts: base(),
			creds: models.SecretRefs{AccountKeyEnv: "K", SASTokenEnv: "S"}, wantErr: "choose one"},
		{name: "explicit auth with both creds", opts: with(OptAuth, "sas"),
			creds: models.SecretRefs{AccountKeyEnv: "K", SASTokenEnv: "S"}, wantAuth: AuthSAS},
		{name: "shared_key without ref", opts: with(OptAuth, "shared_key"), wantErr: "account_key_env"},
		{name: "unknown auth", opts: with(OptAuth, "password"), wantErr: "unknown auth mode"},
		{name: "missing account", opts: with(OptAccount, "<delete>"), wantErr: `"account" is required`},
		{name: "uppercase account", opts: with(OptAccount, "MediaProd"), wantErr: "not a valid storage account"},
		{name: "missing container", opts: with(OptContainer, "<delete>"), wantErr: `"container" is required`},
		{name: "bad container", opts: with(OptContainer, "Bad--Name"), wantErr: "not a valid container"},
		{name: "$web container", opts: with(OptContainer, "$web"), wantAuth: AuthEntraID},
		{name: "azurite endpoint over http", opts: with(OptEndpoint, "http://127.0.0.1:10000/devstoreaccount1"),
			creds: models.SecretRefs{AccountKeyEnv: "K"}, wantAuth: AuthSharedKey,
			wantURL: "http://127.0.0.1:10000/devstoreaccount1/images"},
		{name: "http to remote host rejected", opts: with(OptEndpoint, "http://evil.example.com/"), wantErr: "only allowed for localhost"},
		{name: "endpoint with query rejected", opts: with(OptEndpoint, "https://x.blob.core.windows.net/?sig=abc"), wantErr: "must not contain"},
		{name: "non-http scheme rejected", opts: with(OptEndpoint, "file:///etc/passwd"), wantErr: "must be an absolute URL"},
		{name: "entra over http rejected", opts: with(OptEndpoint, "http://localhost:10000/devstoreaccount1"), wantErr: "requires an https endpoint"},
		{name: "sovereign cloud endpoint", opts: with(OptEndpoint, "https://mediaprod01.blob.core.chinacloudapi.cn"),
			wantAuth: AuthEntraID, wantURL: "https://mediaprod01.blob.core.chinacloudapi.cn/images"},
		{name: "page size too big", opts: with(OptPageSize, "5001"), wantErr: "between 1 and 5000"},
		{name: "page size ok", opts: with(OptPageSize, "100"), wantAuth: AuthEntraID},
		{name: "public base url with query", opts: with(OptPublicBaseURL, "https://cdn.example.com/?x=1"), wantErr: "must not contain"},
		{name: "public base url relative", opts: with(OptPublicBaseURL, "/assets"), wantErr: "absolute http(s) URL"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := ParseSettings(models.ProviderConfig{Options: tt.opts, Credentials: tt.creds})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if s.Auth != tt.wantAuth {
				t.Errorf("auth = %s, want %s", s.Auth, tt.wantAuth)
			}
			if tt.wantURL != "" && s.ContainerURL() != tt.wantURL {
				t.Errorf("container URL = %s, want %s", s.ContainerURL(), tt.wantURL)
			}
		})
	}
}

func TestApplicationIDFitsAzureLimit(t *testing.T) {
	for _, ua := range []string{"", "vyom/0.1.0 (darwin)", strings.Repeat("x", 40)} {
		if id := applicationID(ua); id == "" || len(id) > 24 || strings.Contains(id, " ") {
			t.Errorf("applicationID(%q) = %q", ua, id)
		}
	}
}
