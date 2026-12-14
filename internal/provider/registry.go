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
	"strings"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/cdn/akamai"
	"github.com/kaushalacts/vyom/internal/cdn/cloudflare"
	"github.com/kaushalacts/vyom/internal/cdn/cloudfront"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/internal/storage/azureblob"
	"github.com/kaushalacts/vyom/internal/storage/s3store"
	"github.com/kaushalacts/vyom/pkg/models"
)

// storageFactories lists the storage providers built into this binary.
var storageFactories = map[models.ProviderType]storage.Factory{
	models.ProviderAzureBlob: azureblob.New,
	models.ProviderS3:        s3store.New,
}

// cdnFactories lists the CDN providers built into this binary.
var cdnFactories = map[models.ProviderType]cdn.Factory{
	models.ProviderAkamai:     akamai.New,
	models.ProviderCloudFront: cloudfront.New,
	models.ProviderCloudflare: cloudflare.New,
}

// Implemented reports whether cfg's kind and type have a connector in this
// binary.
func Implemented(kind models.ProviderKind, typ models.ProviderType) bool {
	switch kind {
	case models.KindStorage:
		_, ok := storageFactories[typ]
		return ok
	case models.KindCDN:
		_, ok := cdnFactories[typ]
		return ok
	}
	return false
}

// NewCDN constructs the CDN provider described by opts.Config.
// A nil Resolver defaults to reading the process environment.
func NewCDN(ctx context.Context, opts cdn.FactoryOptions) (cdn.Provider, error) {
	cfg := opts.Config
	if cfg.Kind != models.KindCDN {
		return nil, providererr.Configuration(string(cfg.Type), "NewCDN",
			fmt.Sprintf("provider %q is a %s provider, not cdn", cfg.Name, cfg.Kind))
	}
	factory, ok := cdnFactories[cfg.Type]
	if !ok {
		return nil, providererr.Unsupported(string(cfg.Type), "NewCDN",
			fmt.Sprintf("CDN provider type %q is not implemented in this build", cfg.Type))
	}
	if opts.Resolver == nil {
		opts.Resolver = EnvResolver{}
	}
	return factory(ctx, opts)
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

// ImplementedCDNTypes returns the CDN types this binary can construct.
func ImplementedCDNTypes() []models.ProviderType {
	out := make([]models.ProviderType, 0, len(cdnFactories))
	for t := range cdnFactories {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// NotImplemented is the error for a type with no connector in this binary.
func NotImplemented(kind models.ProviderKind, typ models.ProviderType) error {
	return providererr.Unsupported(string(typ), "NewConfig", NotImplementedMessage(kind, typ))
}

// NotImplementedMessage explains that typ has no connector in this binary,
// and what to use instead. Any CDN works with any storage, so it lists every
// supported type of the requested kind.
func NotImplementedMessage(kind models.ProviderKind, typ models.ProviderType) string {
	supported := ImplementedStorageTypes()
	if kind == models.KindCDN {
		supported = ImplementedCDNTypes()
	}
	names := make([]string, len(supported))
	for i, t := range supported {
		names[i] = string(t)
	}
	msg := fmt.Sprintf("%s provider type %q is not supported yet; supported %s types: %s",
		kind, typ, kind, strings.Join(names, ", "))
	switch typ {
	case models.ProviderR2, models.ProviderMinIO:
		// Both speak the S3 API and are covered by the s3 connector.
		msg = fmt.Sprintf("%s storage uses the s3 connector: add it as type \"s3\" with option endpoint=<URL> (see docs/providers.md)", typ)
	}
	return msg
}

// NewConfig builds and validates a provider configuration from user input,
// the same way for the CLI and the API.
func NewConfig(kind, typ, name string, options map[string]string, creds models.SecretRefs) (models.ProviderConfig, error) {
	fail := func(msg string) (models.ProviderConfig, error) {
		return models.ProviderConfig{}, providererr.Configuration("provider", "NewConfig", msg)
	}
	k := models.ProviderKind(kind)
	if k != models.KindCDN && k != models.KindStorage {
		return fail("kind must be \"cdn\" or \"storage\"")
	}
	t := models.ProviderType(typ)
	if !t.Valid() {
		return fail(fmt.Sprintf("unknown provider type %q", typ))
	}
	if t.Kind() != k && t != models.ProviderMock {
		return fail(fmt.Sprintf("type %s is not a %s provider", typ, kind))
	}
	if !Implemented(k, t) {
		return models.ProviderConfig{}, NotImplemented(k, t)
	}
	if strings.TrimSpace(name) == "" {
		return fail("a provider name is required")
	}
	if options == nil {
		options = map[string]string{}
	}
	cfg := models.ProviderConfig{Kind: k, Type: t, Name: strings.TrimSpace(name), Enabled: true,
		Options: options, Credentials: creds, Status: models.ProviderUnconfigured}
	if err := Validate(cfg); err != nil {
		return models.ProviderConfig{}, err
	}
	return cfg, nil
}

// Validate checks a provider configuration without network access or secret
// values. Types without a connector in this binary are not checked here.
func Validate(cfg models.ProviderConfig) error {
	if err := cfg.Credentials.Validate(); err != nil {
		return providererr.Configuration(string(cfg.Type), "Validate", err.Error())
	}
	switch {
	case cfg.Kind == models.KindStorage && cfg.Type == models.ProviderAzureBlob:
		_, err := azureblob.ParseSettings(cfg)
		return err
	case cfg.Kind == models.KindStorage && cfg.Type == models.ProviderS3:
		_, err := s3store.ParseSettings(cfg)
		return err
	case cfg.Kind == models.KindCDN && cfg.Type == models.ProviderAkamai:
		_, err := akamai.ParseSettings(cfg)
		return err
	case cfg.Kind == models.KindCDN && cfg.Type == models.ProviderCloudFront:
		_, err := cloudfront.ParseSettings(cfg)
		return err
	case cfg.Kind == models.KindCDN && cfg.Type == models.ProviderCloudflare:
		_, err := cloudflare.ParseSettings(cfg)
		return err
	}
	return nil
}

// RequiredSecrets returns the environment variables a provider will read.
// noneNeeded is true when the provider authenticates without any secret
// reference (Azure with Microsoft Entra ID; S3, CloudFront and Cloudflare
// Logpush with the AWS default credential chain). The settings must be valid.
func RequiredSecrets(cfg models.ProviderConfig) (names []string, noneNeeded bool, err error) {
	switch {
	case cfg.Kind == models.KindStorage && cfg.Type == models.ProviderAzureBlob:
		s, err := azureblob.ParseSettings(cfg)
		if err != nil {
			return nil, false, err
		}
		switch s.Auth {
		case azureblob.AuthSharedKey:
			return []string{s.AccountKeyEnv}, false, nil
		case azureblob.AuthSAS:
			return []string{s.SASTokenEnv}, false, nil
		default:
			return nil, true, nil
		}
	case cfg.Kind == models.KindStorage && cfg.Type == models.ProviderS3:
		s, err := s3store.ParseSettings(cfg)
		if err != nil {
			return nil, false, err
		}
		names := s.RequiredEnv()
		return names, len(names) == 0, nil
	case cfg.Kind == models.KindCDN && cfg.Type == models.ProviderAkamai:
		s, err := akamai.ParseSettings(cfg)
		if err != nil {
			return nil, false, err
		}
		return s.RequiredEnv(), false, nil
	case cfg.Kind == models.KindCDN && cfg.Type == models.ProviderCloudFront:
		s, err := cloudfront.ParseSettings(cfg)
		if err != nil {
			return nil, false, err
		}
		names := s.RequiredEnv()
		return names, len(names) == 0, nil
	case cfg.Kind == models.KindCDN && cfg.Type == models.ProviderCloudflare:
		s, err := cloudflare.ParseSettings(cfg)
		if err != nil {
			return nil, false, err
		}
		names := s.RequiredEnv()
		return names, len(names) == 0, nil
	}
	return cfg.Credentials.Names(), false, nil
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
