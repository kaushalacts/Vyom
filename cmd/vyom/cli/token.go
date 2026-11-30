package cli

import (
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/kaushalacts/vyom/internal/auth"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository"
)

func newTokenCmd(db repository.DB) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "token",
		Short: "Manage API tokens",
		Long: `Create, list and revoke tokens for the REST API.

Scopes are cumulative: read (view results) < scan (start scans and dry runs)
< apply (write and roll back optimized copies). admin also manages providers
and policies. Give each integration its own token with the least scope it
needs. Tokens can only be created here, never over the API.`,
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	cmd.AddCommand(newTokenCreateCmd(db), newTokenListCmd(db), newTokenRevokeCmd(db))
	return cmd
}

func newTokenCreateCmd(db repository.DB) *cobra.Command {
	var (
		name, scopes string
		expires      time.Duration
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a token; it is shown once",
		RunE: func(cmd *cobra.Command, args []string) error {
			sc, err := auth.ParseScopes(scopes)
			if err != nil {
				return err
			}
			if expires < 0 {
				return providererr.Configuration("cli", "token", "--expires must be positive")
			}
			secret, tok, err := auth.Create(cmd.Context(), db, name, sc, expires, time.Now())
			if err != nil {
				return err
			}
			if jsonFlag(cmd) {
				return printJSON(map[string]any{"token": secret, "info": tok})
			}
			fmt.Fprintf(os.Stderr, "Created token %s (%s) with scopes: %s", tok.ID, tok.Name, strings.Join(tok.Scopes, ", "))
			if tok.ExpiresAt != nil {
				fmt.Fprintf(os.Stderr, "; expires %s", tok.ExpiresAt.Format(time.RFC3339))
			}
			fmt.Fprintln(os.Stderr, "\nStore it now; it cannot be shown again:")
			fmt.Fprintln(os.Stdout, secret)
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "what the token is for, e.g. ci-nightly (required)")
	cmd.Flags().StringVar(&scopes, "scope", "read", "comma-separated scopes: read, scan, apply, admin")
	cmd.Flags().DurationVar(&expires, "expires", 0, "lifetime, e.g. 720h (default: no expiry)")
	_ = cmd.MarkFlagRequired("name")
	return cmd
}

func newTokenListCmd(db repository.DB) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List tokens (never their secrets)",
		RunE: func(cmd *cobra.Command, args []string) error {
			toks, err := db.ListTokens(cmd.Context())
			if err != nil {
				return err
			}
			if jsonFlag(cmd) {
				return printJSON(toks)
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tNAME\tPREFIX\tSCOPES\tCREATED\tLAST USED\tSTATUS")
			now := time.Now()
			for _, t := range toks {
				used, status := "never", "active"
				if t.LastUsedAt != nil {
					used = t.LastUsedAt.Format("2006-01-02 15:04")
				}
				switch {
				case t.RevokedAt != nil:
					status = "revoked"
				case t.ExpiresAt != nil && !now.Before(*t.ExpiresAt):
					status = "expired"
				case t.ExpiresAt != nil:
					status = "active until " + t.ExpiresAt.Format("2006-01-02")
				}
				fmt.Fprintf(tw, "%s\t%s\t%s...\t%s\t%s\t%s\t%s\n", t.ID, t.Name, t.Prefix, strings.Join(t.Scopes, ","),
					t.CreatedAt.Format("2006-01-02"), used, status)
			}
			return tw.Flush()
		},
	}
}

func newTokenRevokeCmd(db repository.DB) *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <token-id>",
		Short: "Revoke a token immediately",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := db.RevokeToken(cmd.Context(), args[0], time.Now()); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "Revoked %s.\n", args[0])
			return nil
		},
	}
}
