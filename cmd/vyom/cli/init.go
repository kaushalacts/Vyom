package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kaushalacts/vyom/configs"
	"github.com/kaushalacts/vyom/internal/config"
	"github.com/kaushalacts/vyom/internal/logging"
	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository"
)

func newInitCmd(log *logging.Logger, db repository.DB, cfg config.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize a new Vyom project (config + database)",
		Long: `Create a default configuration file and initialize the database schema.

By default this creates ./vyom.yaml and ./vyom.db in the current directory.
Use --config to specify a different location.

After init, add one CDN and the storage your images live in. Any CDN works
with any storage; add several storage providers if you use more than one.

  Storage (one or more):
    vyom provider add storage azure_blob --name prod --option account=<account> --option container=<container>
    vyom provider add storage s3 --name prod --option bucket=<bucket> --option region=<region>
  CDN:
    vyom provider add cdn akamai --name prod --option host=<host> --option cp_codes=<code> \
      --credential client_token_env=VYOM_AKAMAI_CLIENT_TOKEN ...`,
		RunE: func(cmd *cobra.Command, args []string) error {
			configPath, _ := cmd.Flags().GetString("config")
			if configPath == "" {
				configPath = "./vyom.yaml"
			}
			configPath, _ = filepath.Abs(configPath)

			// Write config file if it doesn't exist
			if _, err := os.Stat(configPath); os.IsNotExist(err) {
				example := config.Default()
				example.Database.Path = filepath.Join(filepath.Dir(configPath), "vyom.db")
				if err := writeConfig(configPath, example); err != nil {
					return err
				}
				log.Info("created config file", "path", configPath)
			} else {
				log.Info("config file already exists", "path", configPath)
			}

			// Ensure database exists and is migrated
			if err := db.Migrate(cmd.Context()); err != nil {
				return providererr.Wrap(err, "cli", "init:migrate", providererr.KindInternal)
			}
			log.Info("database migrated", "path", cfg.Database.Path)

			// Insert default policy if not present
			if err := ensureDefaultPolicy(cmd.Context(), db); err != nil {
				return err
			}

			fmt.Fprintf(os.Stderr, "\nVyom initialized successfully.\n")
			fmt.Fprintf(os.Stderr, "Config: %s\n", configPath)
			fmt.Fprintf(os.Stderr, "Database: %s\n", cfg.Database.Path)
			fmt.Fprintf(os.Stderr, "\nNext steps:\n")
			fmt.Fprintf(os.Stderr, "  1. Edit %s to configure providers\n", configPath)
			fmt.Fprintf(os.Stderr, "  2. Run 'vyom doctor' to verify connectivity\n")
			fmt.Fprintf(os.Stderr, "  3. Run 'vyom scan' to analyze traffic\n")
			return nil
		},
	}

	cmd.Flags().String("config", "", "config file path (default: ./vyom.yaml)")
	return cmd
}

func writeConfig(path string, cfg config.Config) error {
	// Start from the embedded example file and substitute the database path.
	content := string(configs.Example)
	content = replaceLine(content, "path: \"vyom.db\"", fmt.Sprintf("path: %q", cfg.Database.Path))
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		return providererr.Wrap(err, "cli", "init:write_config", providererr.KindConfiguration)
	}
	return nil
}

func replaceLine(content, oldPrefix, newLine string) string {
	lines := splitLines(content)
	for i, line := range lines {
		if startsWith(strings.TrimSpace(line), oldPrefix) {
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			lines[i] = indent + newLine
			break
		}
	}
	return joinLines(lines)
}

func splitLines(s string) []string {
	var lines []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '\n' {
			lines = append(lines, s[start:i])
			start = i + 1
		}
	}
	return lines
}

func joinLines(lines []string) string {
	result := ""
	for i, line := range lines {
		if i > 0 {
			result += "\n"
		}
		result += line
	}
	return result
}

func startsWith(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

func ensureDefaultPolicy(ctx context.Context, db repository.DB) error {
	existing, err := db.GetPolicy(ctx, policy.DefaultName)
	if err == nil && existing != nil {
		return nil
	}
	if err != nil && !providererr.Is(err, providererr.KindNotFound) {
		return providererr.Wrap(err, "cli", "init:get_default_policy", providererr.KindInternal)
	}
	p := policy.Default()
	if err := db.UpsertPolicy(ctx, &p); err != nil {
		return providererr.Wrap(err, "cli", "init:create_default_policy", providererr.KindInternal)
	}
	return nil
}
