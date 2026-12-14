package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

func TestNewStorage(t *testing.T) {
	ctx := context.Background()
	azure := models.ProviderConfig{
		Kind: models.KindStorage, Type: models.ProviderAzureBlob, Name: "prod",
		Options:     map[string]string{"account": "mediaprod01", "container": "images"},
		Credentials: models.SecretRefs{AccountKeyEnv: "K"},
	}

	p, err := NewStorage(ctx, storage.FactoryOptions{Config: azure, Resolver: MapResolver{"K": "ZmFrZQ=="}})
	if err != nil {
		t.Fatalf("azure: %v", err)
	}
	if p.Name() != "azure_blob" {
		t.Errorf("Name = %q", p.Name())
	}

	s3 := models.ProviderConfig{
		Kind: models.KindStorage, Type: models.ProviderS3, Name: "s3",
		Options:     map[string]string{"bucket": "media", "region": "eu-west-1"},
		Credentials: models.SecretRefs{AccessKeyIDEnv: "K", SecretAccessKeyEnv: "S"},
	}
	p, err = NewStorage(ctx, storage.FactoryOptions{Config: s3, Resolver: MapResolver{"K": "id", "S": "secret"}})
	if err != nil || p.Name() != "s3" {
		t.Errorf("s3: %v", err)
	}

	gcs := models.ProviderConfig{Kind: models.KindStorage, Type: models.ProviderGCS, Name: "gcs"}
	if _, err := NewStorage(ctx, storage.FactoryOptions{Config: gcs}); !providererr.Is(err, providererr.KindUnsupported) {
		t.Errorf("gcs: err = %v, want unsupported", err)
	}

	cdn := models.ProviderConfig{Kind: models.KindCDN, Type: models.ProviderAkamai, Name: "ak"}
	if _, err := NewStorage(ctx, storage.FactoryOptions{Config: cdn}); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("cdn: err = %v, want configuration", err)
	}

	if !StorageImplemented(models.ProviderAzureBlob) || !StorageImplemented(models.ProviderS3) || StorageImplemented(models.ProviderGCS) {
		t.Error("StorageImplemented is wrong")
	}
}

func TestValidate(t *testing.T) {
	bad := models.ProviderConfig{Kind: models.KindStorage, Type: models.ProviderAzureBlob,
		Options: map[string]string{"account": "Bad_Name", "container": "images"}}
	if err := Validate(bad); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("err = %v, want configuration", err)
	}
	badS3 := models.ProviderConfig{Kind: models.KindStorage, Type: models.ProviderS3,
		Options: map[string]string{"bucket": "Bad_Bucket"}}
	if err := Validate(badS3); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("s3: err = %v, want configuration", err)
	}
}

func TestRequiredSecretsS3(t *testing.T) {
	s3 := func(opts map[string]string, creds models.SecretRefs) models.ProviderConfig {
		opts["bucket"] = "media"
		return models.ProviderConfig{Kind: models.KindStorage, Type: models.ProviderS3, Options: opts, Credentials: creds}
	}
	names, none, err := RequiredSecrets(s3(map[string]string{}, models.SecretRefs{}))
	if err != nil || !none || len(names) != 0 {
		t.Errorf("default chain: %v %v %v", names, none, err)
	}
	names, none, err = RequiredSecrets(s3(map[string]string{"region": "eu-west-1"},
		models.SecretRefs{AccessKeyIDEnv: "K", SecretAccessKeyEnv: "S", SessionTokenEnv: "T"}))
	if err != nil || none || strings.Join(names, ",") != "K,S,T" {
		t.Errorf("static: %v %v %v", names, none, err)
	}
}

func TestCloudFrontConfig(t *testing.T) {
	opts := func() map[string]string {
		return map[string]string{"bucket": "cf-logs", "region": "us-east-1", "distribution_ids": "E2QWRUHAPOMQZL"}
	}
	cfg, err := NewConfig("cdn", "cloudfront", "cf", opts(), models.SecretRefs{})
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}
	names, none, err := RequiredSecrets(cfg)
	if err != nil || !none || len(names) != 0 {
		t.Errorf("default chain: %v %v %v", names, none, err)
	}
	cfg, err = NewConfig("cdn", "cloudfront", "cf", opts(), models.SecretRefs{AccessKeyIDEnv: "K", SecretAccessKeyEnv: "S"})
	if err != nil {
		t.Fatalf("NewConfig static: %v", err)
	}
	if names, none, err = RequiredSecrets(cfg); err != nil || none || strings.Join(names, ",") != "K,S" {
		t.Errorf("static: %v %v %v", names, none, err)
	}
	if _, err := NewConfig("cdn", "cloudfront", "cf", map[string]string{"bucket": "cf-logs"}, models.SecretRefs{}); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("missing distribution_ids: err = %v, want configuration", err)
	}
}

func TestCloudflareConfig(t *testing.T) {
	const zone = "023e105f4ecef8ad9ca31a8372d0c353"
	cfg, err := NewConfig("cdn", "cloudflare", "cf", map[string]string{"zone_ids": zone}, models.SecretRefs{APIKeyEnv: "CF_TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	if names, none, err := RequiredSecrets(cfg); err != nil || none || strings.Join(names, ",") != "CF_TOKEN" {
		t.Errorf("graphql: %v %v %v", names, none, err)
	}
	if _, err := NewConfig("cdn", "cloudflare", "cf", map[string]string{"zone_ids": zone}, models.SecretRefs{}); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("graphql without a token: err = %v, want configuration", err)
	}

	cfg, err = NewConfig("cdn", "cloudflare", "cf", map[string]string{"source": "logpush", "bucket": "cf-logs", "region": "us-east-1"}, models.SecretRefs{})
	if err != nil {
		t.Fatal(err)
	}
	if names, none, err := RequiredSecrets(cfg); err != nil || !none || len(names) != 0 {
		t.Errorf("logpush default auth: %v %v %v", names, none, err)
	}
	cfg, err = NewConfig("cdn", "cloudflare", "cf",
		map[string]string{"source": "logpush", "bucket": "cf-logs", "r2_account_id": zone},
		models.SecretRefs{AccessKeyIDEnv: "K", SecretAccessKeyEnv: "S"})
	if err != nil {
		t.Fatal(err)
	}
	if names, none, err := RequiredSecrets(cfg); err != nil || none || strings.Join(names, ",") != "K,S" {
		t.Errorf("logpush static: %v %v %v", names, none, err)
	}
}

func TestNewCDN(t *testing.T) {
	ctx := context.Background()
	ak := models.ProviderConfig{
		Kind: models.KindCDN, Type: models.ProviderAkamai, Name: "ak",
		Options:     map[string]string{"host": "akab-x.luna.akamaiapis.net", "cp_codes": "123"},
		Credentials: models.SecretRefs{ClientTokenEnv: "T", ClientSecretEnv: "S", AccessTokenEnv: "A"},
	}
	p, err := NewCDN(ctx, cdn.FactoryOptions{Config: ak, Resolver: MapResolver{"T": "t", "S": "s", "A": "a"}})
	if err != nil || p.Name() != "akamai" {
		t.Fatalf("akamai: %v", err)
	}
	fastly := models.ProviderConfig{Kind: models.KindCDN, Type: models.ProviderFastly}
	if _, err := NewCDN(ctx, cdn.FactoryOptions{Config: fastly}); !providererr.Is(err, providererr.KindUnsupported) {
		t.Errorf("fastly: err = %v, want unsupported", err)
	}
	if !Implemented(models.KindCDN, models.ProviderAkamai) || Implemented(models.KindCDN, models.ProviderFastly) {
		t.Error("Implemented is wrong for CDN")
	}
}

func TestRequiredSecrets(t *testing.T) {
	azure := func(creds models.SecretRefs) models.ProviderConfig {
		return models.ProviderConfig{Kind: models.KindStorage, Type: models.ProviderAzureBlob,
			Options: map[string]string{"account": "acct01", "container": "images"}, Credentials: creds}
	}
	if names, none, err := RequiredSecrets(azure(models.SecretRefs{})); err != nil || !none || len(names) != 0 {
		t.Errorf("entra: %v %v %v", names, none, err)
	}
	if names, _, _ := RequiredSecrets(azure(models.SecretRefs{SASTokenEnv: "SAS"})); len(names) != 1 || names[0] != "SAS" {
		t.Errorf("sas: %v", names)
	}
	ak := models.ProviderConfig{Kind: models.KindCDN, Type: models.ProviderAkamai,
		Options:     map[string]string{"host": "akab-x.luna.akamaiapis.net", "cp_codes": "1"},
		Credentials: models.SecretRefs{ClientTokenEnv: "T", ClientSecretEnv: "S", AccessTokenEnv: "A"}}
	if names, none, err := RequiredSecrets(ak); err != nil || none || len(names) != 3 {
		t.Errorf("akamai: %v %v %v", names, none, err)
	}
}

func TestValidateRejectsSecretValues(t *testing.T) {
	cfg := models.ProviderConfig{Kind: models.KindStorage, Type: models.ProviderAzureBlob,
		Options: map[string]string{"account": "acct01", "container": "images"}}
	for _, bad := range []string{"ZmFrZS1rZXk+/w==", "akab-abc-123", "sv=2024&sig=x", "lowercase_name", "1STARTS_WITH_DIGIT"} {
		cfg.Credentials = models.SecretRefs{AccountKeyEnv: bad}
		if err := Validate(cfg); !providererr.Is(err, providererr.KindConfiguration) || !strings.Contains(err.Error(), "NAME of an environment variable") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
	cfg.Credentials = models.SecretRefs{AccountKeyEnv: "VYOM_AZURE_KEY_2"}
	if err := Validate(cfg); err != nil {
		t.Errorf("valid name rejected: %v", err)
	}
}

func TestNewConfigRejectsUnimplementedTypes(t *testing.T) {
	akamaiOpts := map[string]string{"host": "akab-x.luna.akamaiapis.net", "cp_codes": "123"}
	akamaiCreds := models.SecretRefs{ClientTokenEnv: "T", ClientSecretEnv: "S", AccessTokenEnv: "A"}
	if _, err := NewConfig("cdn", "akamai", "ak", akamaiOpts, akamaiCreds); err != nil {
		t.Fatalf("akamai: %v", err)
	}
	if _, err := NewConfig("storage", "s3", "s3", map[string]string{"bucket": "media", "region": "eu-west-1"}, models.SecretRefs{}); err != nil {
		t.Fatalf("s3: %v", err)
	}
	if _, err := NewConfig("storage", "azure_blob", "az", map[string]string{"account": "acct01", "container": "img"}, models.SecretRefs{SASTokenEnv: "SAS"}); err != nil {
		t.Fatalf("azure_blob: %v", err)
	}

	for _, tc := range []struct {
		kind, typ string
		want      []string
	}{
		{"cdn", "fastly", []string{`"fastly" is not supported yet`, "supported cdn types: akamai, cloudflare, cloudfront"}},
		{"storage", "gcs", []string{`"gcs" is not supported yet`, "supported storage types: azure_blob, s3"}},
		{"storage", "r2", []string{`type "s3"`, "endpoint="}},
		{"storage", "minio", []string{`type "s3"`, "endpoint="}},
	} {
		_, err := NewConfig(tc.kind, tc.typ, "x", nil, models.SecretRefs{})
		if !providererr.Is(err, providererr.KindUnsupported) {
			t.Errorf("%s %s: err = %v, want unsupported", tc.kind, tc.typ, err)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s %s: %q does not mention %q", tc.kind, tc.typ, err, w)
			}
		}
	}

	// A type of the wrong kind is still a configuration error, not "unsupported".
	if _, err := NewConfig("cdn", "s3", "x", nil, models.SecretRefs{}); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("cdn s3: err = %v, want configuration", err)
	}
}
