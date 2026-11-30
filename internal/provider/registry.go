// Package provider wires provider types to their implementations.
//
// It is the only package that imports concrete provider packages, so the scan
// pipeline, the CLI and the API can construct a provider from its persisted
// configuration without learning which package implements it.
package provider

import (
	"context"
	"fmt"
	"os"
	"sort"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/internal/storage/azureblob"
	"github.com/kaushalacts/vyom/pkg/models"
)

// storageFactories lists the storage providers built into this binary.
var storageFactories = map[models.ProviderType]storage.Factory{
	models.ProviderAzureBlob: azureblob.New,
}

// StorageImplemented reports whether typ has an implementation in this binary.
func StorageImplemented(typ models.ProviderType) bool {
	_, ok := storageFactories[typ]
	return ok
}

// ImplementedStorageTypes returns the storage types this binary can construct.
func ImplementedStorageTypes() []models.ProviderType {
	out := make([]models.ProviderType, 0, len(storageFactories))
	for t := range storageFactories {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// NewStorage constructs the storage provider described by opts.Config.
// A nil Resolver defaults to reading the process environment.
func NewStorage(ctx context.Context, opts storage.FactoryOptions) (storage.Provider, error) {
	cfg := opts.Config
	if cfg.Kind != models.KindStorage {
		return nil, providererr.Configuration(string(cfg.Type), "NewStorage",
			fmt.Sprintf("provider %q is a %s provider, not storage", cfg.Name, cfg.Kind))
	}
	factory, ok := storageFactories[cfg.Type]
	if !ok {
		return nil, providererr.Unsupported(string(cfg.Type), "NewStorage",
			fmt.Sprintf("storage provider type %q is not implemented in this build", cfg.Type))
	}
	if opts.Resolver == nil {
		opts.Resolver = EnvResolver{}
	}
	return factory(ctx, opts)
}

// Validate checks a provider configuration without network access or secret
// values. Types without a connector in this binary are not checked here.
func Validate(cfg models.ProviderConfig) error {
	switch {
	case cfg.Kind == models.KindStorage && cfg.Type == models.ProviderAzureBlob:
		_, err := azureblob.ParseSettings(cfg)
		return err
	}
	return nil
}

// EnvResolver resolves secret references from the process environment.
type EnvResolver struct{}

// Lookup implements storage.SecretResolver.
func (EnvResolver) Lookup(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	return os.LookupEnv(name)
}

// MapResolver resolves secrets from a fixed map. Intended for tests.
type MapResolver map[string]string

// Lookup implements storage.SecretResolver.
func (m MapResolver) Lookup(name string) (string, bool) {
	v, ok := m[name]
	return v, ok
}
