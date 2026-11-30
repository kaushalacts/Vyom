package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/kaushalacts/vyom/internal/config"
	"github.com/kaushalacts/vyom/internal/logging"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/report"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/internal/version"
)

func newReportCmd(log *logging.Logger, db repository.DB, cfg config.Config) *cobra.Command {
	var (
		scanID, format string
		limit          int
	)
	cmd := &cobra.Command{
		Use:   "report",
		Short: "Show a scan's top bandwidth consumers and projected savings",
		Long: `Report the results of a saved scan: traffic matched to storage, projected
savings, and the assets ranked by priority.

Formats: text (default), json, csv. CSV lists the ranked assets only and is
safe to open in a spreadsheet. Set pricing.bandwidth_per_gb in vyom.yaml to
see the estimated value of the savings.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if jsonFlag(cmd) {
				format = "json"
			}
			r, err := report.Build(cmd.Context(), db, report.Options{
				ScanID: scanID, Limit: limit, Pricing: cfg.Pricing, VyomVersion: version.Get().Version,
			})
			if err != nil {
				return err
			}
			switch format {
			case "text", "":
				return r.WriteText(os.Stdout)
			case "json":
				return r.WriteJSON(os.Stdout)
			case "csv":
				return r.WriteCSV(os.Stdout)
			default:
				return providererr.Configuration("cli", "report", fmt.Sprintf("unknown format %q (text, json, csv)", format))
			}
		},
	}
	cmd.Flags().StringVar(&scanID, "scan", "", "scan ID (default: latest completed scan)")
	cmd.Flags().StringVar(&format, "format", "text", "output format: text, json, csv")
	cmd.Flags().IntVar(&limit, "limit", 20, "number of top assets to include")
	return cmd
}
