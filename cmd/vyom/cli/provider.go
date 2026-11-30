package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/kaushalacts/vyom/internal/config"
	"github.com/kaushalacts/vyom/internal/logging"
	"github.com/kaushalacts/vyom/internal/provider"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

func newProviderCmd(log *logging.Logger, db repository.DB, cfg config.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "provider",
		Short: "Manage provider configurations",
		Long: `Manage CDN and storage provider configurations.

Providers are stored in the database. Secrets are never stored; only the names
of environment variables that hold the secrets.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newProviderAddCmd(log, db))
	cmd.AddCommand(newProviderListCmd(log, db))
	cmd.AddCommand(newProviderRemoveCmd(log, db))
	cmd.AddCommand(newProviderShowCmd(log, db))
	cmd.AddCommand(newProviderObjectsCmd(log, db, cfg))
	return cmd
}

func newProviderAddCmd(log *logging.Logger, db repository.DB) *cobra.Command {
	var (
		kind         string
		providerType string
		name         string
		options      []string
		credentials  []string
	)
	cmd := &cobra.Command{
		Use:   "add [cdn|storage] <type>",
		Short: "Add a provider configuration",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			kind = args[0]
			providerType = args[1]

			if kind != "cdn" && kind != "storage" {
				return providererr.Configuration("cli", "provider add", "kind must be 'cdn' or 'storage'")
			}

			var kindEnum models.ProviderKind
			if kind == "cdn" {
				kindEnum = models.KindCDN
			} else {
				kindEnum = models.KindStorage
			}

			typeEnum := models.ProviderType(providerType)
			if !typeEnum.Valid() {
				return providererr.Configuration("cli", "provider add", fmt.Sprintf("unknown provider type %q", providerType))
			}
			if typeEnum.Kind() != kindEnum {
				return providererr.Configuration("cli", "provider add",
					fmt.Sprintf("type %s is not a %s provider", providerType, kind))
			}

			opts := parseKeyValues(options)
			creds := parseSecretRefs(credentials)

			p := models.ProviderConfig{
				Kind:        kindEnum,
				Type:        typeEnum,
				Name:        name,
				Enabled:     true,
				Options:     opts,
				Credentials: creds,
				Status:      models.ProviderUnconfigured,
			}

			if err := provider.Validate(p); err != nil {
				return err
			}

			if err := db.UpsertProvider(ctx, &p); err != nil {
				return providererr.Wrap(err, "cli", "provider add", providererr.KindInternal)
			}
			fmt.Fprintf(os.Stderr, "Provider added: %s (%s:%s)\n", p.Name, kind, providerType)
			fmt.Fprintf(os.Stderr, "ID: %s\n", p.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "provider name (required)")
	cmd.Flags().StringArrayVar(&options, "option", nil, "option key=value (repeatable)")
	cmd.Flags().StringArrayVar(&credentials, "credential", nil, "credential env var (repeatable): client_token_env=VAR, client_secret_env=VAR, access_token_env=VAR, account_key_env=VAR, sas_token_env=VAR")
	_ = cmd.MarkFlagRequired("name")
	return cmd
}

func newProviderListCmd(log *logging.Logger, db repository.DB) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List provider configurations",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			providers, err := db.ListProviders(ctx)
			if err != nil {
				return providererr.Wrap(err, "cli", "provider list", providererr.KindInternal)
			}
			if jsonFlag(cmd) {
				return printJSON(providers)
			}
			if len(providers) == 0 {
				fmt.Fprintln(os.Stderr, "No providers configured.")
				return nil
			}
			for _, p := range providers {
				statusIcon := "✓"
				if !p.Status.OK() {
					statusIcon = "✗"
				}
				fmt.Fprintf(os.Stderr, "%s %s (%s:%s) [%s] - %s\n",
					statusIcon, p.Name, p.Kind, p.Type, p.ID, p.Status)
			}
			return nil
		},
	}
	return cmd
}

func newProviderRemoveCmd(log *logging.Logger, db repository.DB) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remove <id>",
		Short: "Remove a provider configuration",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			id := args[0]
			if err := db.DeleteProvider(ctx, id); err != nil {
				return providererr.Wrap(err, "cli", "provider remove", providererr.KindInternal)
			}
			fmt.Fprintf(os.Stderr, "Provider removed: %s\n", id)
			return nil
		},
	}
	return cmd
}

func newProviderShowCmd(log *logging.Logger, db repository.DB) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show <id>",
		Short: "Show a provider configuration",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			id := args[0]
			p, err := db.GetProvider(ctx, id)
			if err != nil {
				return providererr.Wrap(err, "cli", "provider show", providererr.KindInternal)
			}
			if jsonFlag(cmd) {
				return printJSON(p)
			}
			fmt.Fprintf(os.Stderr, "ID: %s\n", p.ID)
			fmt.Fprintf(os.Stderr, "Kind: %s\n", p.Kind)
			fmt.Fprintf(os.Stderr, "Type: %s\n", p.Type)
			fmt.Fprintf(os.Stderr, "Name: %s\n", p.Name)
			fmt.Fprintf(os.Stderr, "Enabled: %v\n", p.Enabled)
			fmt.Fprintf(os.Stderr, "Status: %s\n", p.Status)
			fmt.Fprintf(os.Stderr, "Options: %v\n", p.Options)
			fmt.Fprintf(os.Stderr, "Credentials (env refs): %v\n", p.Credentials)
			return nil
		},
	}
	return cmd
}

func parseKeyValues(kvs []string) map[string]string {
	m := make(map[string]string)
	for _, kv := range kvs {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func parseSecretRefs(refs []string) models.SecretRefs {
	var s models.SecretRefs
	for _, ref := range refs {
		k, v, _ := strings.Cut(ref, "=")
		switch k {
		case "client_token_env":
			s.ClientTokenEnv = v
		case "client_secret_env":
			s.ClientSecretEnv = v
		case "access_token_env":
			s.AccessTokenEnv = v
		case "account_key_env":
			s.AccountKeyEnv = v
		case "subscription_env":
			s.SubscriptionEnv = v
		case "api_key_env":
			s.APIKeyEnv = v
		case "sas_token_env":
			s.SASTokenEnv = v
		}
	}
	return s
}

// errStopWalk ends a listing early once enough objects were printed.
var errStopWalk = errors.New("stop walk")

func newProviderObjectsCmd(log *logging.Logger, db repository.DB, cfg config.Config) *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "objects <id>",
		Short: "List objects in a storage provider (read-only)",
		Long: `List objects from a configured storage provider, to check that Vyom sees
the container you expect. Nothing is written to the database.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			p, err := db.GetProvider(ctx, args[0])
			if err != nil {
				return err
			}
			sp, err := openStorage(ctx, log, cfg, *p)
			if err != nil {
				return err
			}
			defer sp.Close()

			var objs []models.ObjectMetadata
			collect := func(m models.ObjectMetadata) error {
				objs = append(objs, m)
				if limit > 0 && len(objs) >= limit {
					return errStopWalk
				}
				return nil
			}
			if w, ok := sp.(storage.Walker); ok {
				err = w.Walk(ctx, collect)
			} else {
				var all []models.ObjectMetadata
				if all, err = sp.ListObjects(ctx); err == nil {
					for _, m := range all {
						if collect(m) != nil {
							break
						}
					}
				}
			}
			if err != nil && !errors.Is(err, errStopWalk) {
				return err
			}

			if jsonFlag(cmd) {
				if objs == nil {
					objs = []models.ObjectMetadata{}
				}
				return printJSON(objs)
			}
			if len(objs) == 0 {
				fmt.Fprintln(os.Stderr, "No objects found.")
				return nil
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "SIZE\tCONTENT TYPE\tLAST MODIFIED\tKEY")
			for _, m := range objs {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", humanBytes(m.SizeBytes), m.ContentType,
					m.LastModified.Format("2006-01-02 15:04"), m.Key)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			if limit > 0 && len(objs) >= limit {
				fmt.Fprintf(os.Stderr, "(showing first %d; use --limit 0 for all)\n", limit)
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 20, "maximum objects to list (0 = all)")
	return cmd
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
