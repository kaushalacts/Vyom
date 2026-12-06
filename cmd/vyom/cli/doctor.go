package cli

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/config"
	"github.com/kaushalacts/vyom/internal/logging"
	"github.com/kaushalacts/vyom/internal/provider"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

func newDoctorCmd(log *logging.Logger, db repository.DB, cfg config.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check provider connectivity and configuration",
		Long: `Verify that Vyom can reach configured providers and that credentials are valid.

This command:
  - Checks that provider configurations exist in the database
  - Validates that referenced environment variables are set
  - Attempts a lightweight connectivity test for each provider
  - Reports any configuration issues

Exit codes:
  0 = all checks passed
  1 = configuration error
  2 = one or more providers unhealthy`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			providers, err := db.ListProviders(ctx)
			if err != nil {
				return providererr.Wrap(err, "cli", "doctor:list_providers", providererr.KindInternal)
			}

			if len(providers) == 0 {
				if jsonFlag(cmd) {
					return printJSON([]models.ProviderHealth{})
				}
				fmt.Fprintln(os.Stderr, "No providers configured. Run 'vyom provider add' to configure.")
				return nil
			}

			if !jsonFlag(cmd) {
				fmt.Fprintln(os.Stderr, "VYOM DOCTOR")
				fmt.Fprintln(os.Stderr, "===========")
			}

			allHealthy := true
			results := make([]models.ProviderHealth, 0, len(providers))
			for _, p := range providers {
				if !p.Enabled {
					continue
				}
				health := checkProvider(ctx, log, cfg, p)
				results = append(results, health)
				if !jsonFlag(cmd) {
					printProviderHealth(health)
				}
				if !health.Status.OK() {
					allHealthy = false
				}

				// Record the outcome; `provider list` shows it.
				p.Status = health.Status
				p.LastChecked = time.Now().UTC()
				p.LastError = ""
				if !health.Status.OK() {
					p.LastError = health.Message
				}
				if err := db.UpsertProvider(ctx, &p); err != nil {
					log.Warn("could not save provider status", "provider", p.ID, "error", err)
				}
			}

			if jsonFlag(cmd) {
				if err := printJSON(results); err != nil {
					return err
				}
			} else if allHealthy {
				fmt.Fprintln(os.Stderr, "\nAll checks passed.")
			} else {
				fmt.Fprintln(os.Stderr, "\nSome checks failed. See details above.")
			}
			if !allHealthy {
				return providererr.Configuration("cli", "doctor", "one or more providers unhealthy")
			}
			return nil
		},
	}
	return cmd
}

// pingTimeout bounds a single provider connectivity check.
const pingTimeout = 20 * time.Second

func checkProvider(ctx context.Context, log *logging.Logger, cfg config.Config, p models.ProviderConfig) models.ProviderHealth {
	health := models.ProviderHealth{Config: p, Status: models.ProviderConfigured}
	fail := func(status models.ProviderStatus, c models.HealthCheck) {
		c.OK = false
		health.Checks = append(health.Checks, c)
		if health.Status == models.ProviderConfigured {
			health.Status = status
		}
	}
	pass := func(c models.HealthCheck) {
		c.OK = true
		health.Checks = append(health.Checks, c)
	}

	// 0. A connector for the type. Providers added before `provider add`
	// refused unsupported types can still be in the database.
	if !provider.Implemented(p.Kind, p.Type) {
		fail(models.ProviderUnavailable, models.HealthCheck{
			Name: "connector", Detail: provider.NotImplementedMessage(p.Kind, p.Type),
			Hint: fmt.Sprintf("Remove it with 'vyom provider remove %s'; scans cannot use it", p.ID),
		})
		health.Message = "Connector not available in this release"
		return health
	}

	// 1. Settings, validated by the connector itself.
	if err := provider.Validate(p); err != nil {
		fail(models.ProviderUnconfigured, models.HealthCheck{
			Name: "settings", Detail: providererr.Summarize(err).Message,
			Hint: fmt.Sprintf("Re-add the provider with corrected options: vyom provider remove %s, then vyom provider add ...", p.ID),
		})
		health.Message = "Configuration incomplete"
		return health
	}
	pass(models.HealthCheck{Name: "settings", Detail: "valid"})

	// 2. The credential environment variables this provider will read.
	required, noneNeeded, _ := provider.RequiredSecrets(p)
	switch {
	case noneNeeded:
		detail := "no secret needed (Microsoft Entra ID: AZURE_* env vars, managed identity, or 'az login')"
		if p.Type == models.ProviderS3 {
			detail = "no secret needed (AWS default credential chain: AWS_* env vars, profile or SSO, or an instance, task or pod role)"
		}
		pass(models.HealthCheck{Name: "credentials_present", Optional: true, Detail: detail})
	case len(required) == 0:
		fail(models.ProviderMissingCredentials, models.HealthCheck{
			Name: "credentials_present", Detail: "no credentials configured",
			Hint: "Add credential environment variable references to the provider",
		})
	default:
		if missing := missingEnv(required); len(missing) > 0 {
			fail(models.ProviderMissingCredentials, models.HealthCheck{
				Name: "credentials_present", Detail: fmt.Sprintf("missing env vars: %v", missing),
				Hint: "Set the environment variables referenced in the provider config",
			})
		} else {
			pass(models.HealthCheck{Name: "credentials_present", Detail: "all referenced env vars are set"})
		}
	}
	if !health.Status.OK() {
		health.Message = "Configuration incomplete"
		return health
	}

	// 3. Connectivity.
	pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	detail, err := ping(pingCtx, log, cfg, p)
	if err != nil {
		sum := providererr.Summarize(err)
		fail(models.ProviderError, models.HealthCheck{
			Name: "connectivity", Detail: sum.Message, Hint: providererr.Hint(providererr.KindOf(err)),
		})
		health.Message = "Connectivity check failed"
		return health
	}
	pass(models.HealthCheck{Name: "connectivity", Detail: detail})
	health.Status = models.ProviderHealthy
	health.Message = "Healthy"
	return health
}

// ping opens the provider and runs its cheapest read-only check.
func ping(ctx context.Context, log *logging.Logger, cfg config.Config, p models.ProviderConfig) (string, error) {
	switch p.Kind {
	case models.KindStorage:
		sp, err := openStorage(ctx, log, cfg, p)
		if err != nil {
			return "", err
		}
		defer sp.Close()
		if pg, ok := sp.(storage.Pinger); ok {
			return "listed the container successfully", pg.Ping(ctx)
		}
	case models.KindCDN:
		cp, err := openCDN(ctx, log, cfg, p)
		if err != nil {
			return "", err
		}
		defer cp.Close()
		if pg, ok := cp.(cdn.Pinger); ok {
			return "fetched a report row successfully", pg.Ping(ctx)
		}
	}
	return "connector created (no connectivity check available)", nil
}

func missingEnv(names []string) []string {
	var missing []string
	for _, name := range names {
		if v, ok := os.LookupEnv(name); !ok || v == "" {
			missing = append(missing, name)
		}
	}
	return missing
}

func printProviderHealth(h models.ProviderHealth) {
	statusIcon := "✓"
	if !h.Status.OK() {
		statusIcon = "✗"
	}
	fmt.Fprintf(os.Stderr, "\n%s %s (%s:%s) - %s\n",
		statusIcon, h.Config.Name, h.Config.Kind, h.Config.Type, h.Message)
	for _, c := range h.Checks {
		icon := "✓"
		if !c.OK {
			icon = "✗"
		}
		optional := ""
		if c.Optional {
			optional = " (optional)"
		}
		fmt.Fprintf(os.Stderr, "  %s %s: %s%s\n", icon, c.Name, c.Detail, optional)
		if c.Hint != "" {
			fmt.Fprintf(os.Stderr, "    → %s\n", c.Hint)
		}
	}
}
