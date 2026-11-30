package provider

import (
	"context"
	"testing"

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
