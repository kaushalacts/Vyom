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

	s3 := models.ProviderConfig{Kind: models.KindStorage, Type: models.ProviderS3, Name: "s3"}
	if _, err := NewStorage(ctx, storage.FactoryOptions{Config: s3}); !providererr.Is(err, providererr.KindUnsupported) {
		t.Errorf("s3: err = %v, want unsupported", err)
	}

	cdn := models.ProviderConfig{Kind: models.KindCDN, Type: models.ProviderAkamai, Name: "ak"}
	if _, err := NewStorage(ctx, storage.FactoryOptions{Config: cdn}); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("cdn: err = %v, want configuration", err)
	}

	if !StorageImplemented(models.ProviderAzureBlob) || StorageImplemented(models.ProviderGCS) {
		t.Error("StorageImplemented is wrong")
	}
}

func TestValidate(t *testing.T) {
	bad := models.ProviderConfig{Kind: models.KindStorage, Type: models.ProviderAzureBlob,
		Options: map[string]string{"account": "Bad_Name", "container": "images"}}
	if err := Validate(bad); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("err = %v, want configuration", err)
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
	cf := models.ProviderConfig{Kind: models.KindCDN, Type: models.ProviderCloudflare}
	if _, err := NewCDN(ctx, cdn.FactoryOptions{Config: cf}); !providererr.Is(err, providererr.KindUnsupported) {
		t.Errorf("cloudflare: err = %v, want unsupported", err)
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
