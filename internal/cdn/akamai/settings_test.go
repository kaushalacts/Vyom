package akamai

import (
	"strings"
	"testing"

	"github.com/kaushalacts/vyom/pkg/models"
)

func TestParseSettings(t *testing.T) {
	full := models.SecretRefs{ClientTokenEnv: "T", ClientSecretEnv: "S", AccessTokenEnv: "A"}
	base := func(kv ...string) map[string]string {
		m := map[string]string{OptHost: "akab-abc123.luna.akamaiapis.net", OptCPCodes: "123456"}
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
		name    string
		opts    map[string]string
		creds   models.SecretRefs
		wantErr string
		check   func(t *testing.T, s Settings)
	}{
		{name: "bare edgerc host", opts: base(), creds: full, check: func(t *testing.T, s Settings) {
			if s.APIBase.String() != "https://akab-abc123.luna.akamaiapis.net" || s.RowLimit != 25000 || s.URLScheme != "https" {
				t.Errorf("settings = %+v", s)
			}
		}},
		{name: "https URL host", opts: base(OptHost, "https://akab-abc123.luna.akamaiapis.net/"), creds: full},
		{name: "loopback for tests", opts: base(OptHost, "http://127.0.0.1:8080"), creds: full},
		{name: "missing host", opts: base(OptHost, "<delete>"), creds: full, wantErr: `"host" is required`},
		{name: "non-akamai host", opts: base(OptHost, "evil.example.com"), creds: full, wantErr: "not an Akamai API host"},
		{name: "lookalike host", opts: base(OptHost, "akamaiapis.net.evil.com"), creds: full, wantErr: "not an Akamai API host"},
		{name: "http to akamai", opts: base(OptHost, "http://akab-abc123.luna.akamaiapis.net"), creds: full, wantErr: "must be https"},
		{name: "host with path", opts: base(OptHost, "akab-abc123.luna.akamaiapis.net/reporting-api"), creds: full, wantErr: "hostname only"},
		{name: "cp codes trimmed", opts: base(OptCPCodes, " 123 , 456 ,"), creds: full, check: func(t *testing.T, s Settings) {
			if strings.Join(s.CPCodes, ",") != "123,456" {
				t.Errorf("cp codes = %v", s.CPCodes)
			}
		}},
		{name: "missing cp codes", opts: base(OptCPCodes, "<delete>"), creds: full, wantErr: `"cp_codes" is required`},
		{name: "non-numeric cp code", opts: base(OptCPCodes, "123,abc"), creds: full, wantErr: "not a numeric CP code"},
		{name: "bad url scheme", opts: base(OptURLScheme, "ftp"), creds: full, wantErr: "http or https"},
		{name: "row limit too big", opts: base(OptRowLimit, "30000"), creds: full, wantErr: "between 1 and 25000"},
		{name: "row limit ok", opts: base(OptRowLimit, "1000"), creds: full, check: func(t *testing.T, s Settings) {
			if s.RowLimit != 1000 {
				t.Errorf("row limit = %d", s.RowLimit)
			}
		}},
		{name: "missing credentials", opts: base(), creds: models.SecretRefs{ClientTokenEnv: "T"},
			wantErr: "set access_token_env, client_secret_env"},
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
			if tt.check != nil {
				tt.check(t, s)
			}
		})
	}
}
