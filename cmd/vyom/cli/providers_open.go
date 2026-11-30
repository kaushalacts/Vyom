package cli

import (
	"context"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/config"
	"github.com/kaushalacts/vyom/internal/logging"
	"github.com/kaushalacts/vyom/internal/provider"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/internal/transport"
	"github.com/kaushalacts/vyom/internal/version"
	"github.com/kaushalacts/vyom/pkg/models"
)

// openStorage constructs the storage connector for a persisted provider
// config, using the shared HTTP client and the process environment for
// secrets.
func openStorage(ctx context.Context, log *logging.Logger, cfg config.Config, p models.ProviderConfig) (storage.Provider, error) {
	ua := "vyom/" + version.Version
	return provider.NewStorage(ctx, storage.FactoryOptions{
		Config:          p,
		Resolver:        provider.EnvResolver{},
		HTTPClient:      transport.NewClient(transport.ClientOptions{UserAgent: ua}),
		UserAgent:       ua,
		Log:             transport.Slog(log),
		Concurrency:     cfg.Optimization.Concurrency,
		MaxDownloadSize: storage.DefaultMaxDownloadBytes,
	})
}

// openCDN constructs the CDN connector for a persisted provider config.
func openCDN(ctx context.Context, log *logging.Logger, cfg config.Config, p models.ProviderConfig) (cdn.Provider, error) {
	ua := "vyom/" + version.Version
	return provider.NewCDN(ctx, cdn.FactoryOptions{
		Config:      p,
		Resolver:    provider.EnvResolver{},
		HTTPClient:  transport.NewClient(transport.ClientOptions{UserAgent: ua}),
		UserAgent:   ua,
		Log:         transport.Slog(log),
		Concurrency: cfg.Optimization.Concurrency,
	})
}
