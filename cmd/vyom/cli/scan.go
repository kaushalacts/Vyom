package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/kaushalacts/vyom/internal/config"
	"github.com/kaushalacts/vyom/internal/correlate"
	"github.com/kaushalacts/vyom/internal/logging"
	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/internal/scan"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/internal/transport"
	"github.com/kaushalacts/vyom/pkg/models"
)

func newScanCmd(log *logging.Logger, db repository.DB, cfg config.Config) *cobra.Command {
	var (
		cdnID      string
		storageIDs []string
		from, to   string
		policyName string
		noProbe    bool
		noCal      bool
	)
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Run a scan: fetch traffic and inventory, correlate, score impact, save results",
		Long: `Run the complete pipeline and save the results:

1. Fetch per-URL CDN traffic for the window
2. List the storage inventory
3. Map URLs to stored objects (see 'vyom correlate')
4. Read image dimensions from the first bytes of the top-traffic images
5. Score each asset's impact and projected savings under the policy
6. Save assets and impacts; view them with 'vyom report'

Nothing in storage is modified. The window defaults to the last scan.days_back
days (UTC). Ctrl-C stops the scan and records it as cancelled.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			if cdnID == "" {
				cdnID = cfg.Providers.CDN.ID
			}
			if len(storageIDs) == 0 && cfg.Providers.Storage.ID != "" {
				storageIDs = []string{cfg.Providers.Storage.ID}
			}
			if cdnID == "" || len(storageIDs) == 0 {
				return providererr.Configuration("cli", "scan",
					"pass --cdn <provider-id> and --storage <provider-id>, or set providers.cdn.id and providers.storage.id in vyom.yaml (see 'vyom provider list')")
			}
			start, end, err := parseWindowDays(from, to, time.Now().UTC(), cfg.Scan.DaysBack)
			if err != nil {
				return err
			}
			if policyName == "" {
				policyName = cfg.Policy.Name
			}
			pol, err := loadPolicy(ctx, db, policyName)
			if err != nil {
				return err
			}
			corr, err := correlate.New(cfg.Correlation)
			if err != nil {
				return providererr.Configuration("cli", "scan", err.Error())
			}

			cdnCfg, err := db.GetProvider(ctx, cdnID)
			if err != nil {
				return err
			}
			cp, err := openCDN(ctx, log, cfg, *cdnCfg)
			if err != nil {
				return err
			}
			defer cp.Close()
			stores := map[string]storage.Provider{}
			for _, id := range storageIDs {
				stCfg, err := db.GetProvider(ctx, id)
				if err != nil {
					return err
				}
				sp, err := openStorage(ctx, log, cfg, *stCfg)
				if err != nil {
					return err
				}
				defer sp.Close()
				stores[stCfg.ID] = sp
			}

			quiet := jsonFlag(cmd)
			job, out, runErr := scan.Run(ctx, scan.Deps{
				DB: db, CDN: cp, CDNID: cdnCfg.ID, Storage: stores, Correlator: corr,
				Policy: pol, Weights: policy.DefaultWeights(), SkipProbe: noProbe, NoCalibration: noCal,
				Log: transport.Slog(log), Source: "cli",
				Progress: func(_ models.ScanStage, msg string) {
					if !quiet {
						fmt.Fprintf(os.Stderr, "  %s\n", msg)
					}
				},
			}, models.NewTimeWindow(start, end))
			if job == nil {
				return runErr
			}
			if quiet {
				if err := printJSON(map[string]any{"scan": job, "outcome": out}); err != nil {
					return err
				}
				return runErr
			}
			printScanSummary(job, out)
			return runErr
		},
	}
	cmd.Flags().StringVar(&cdnID, "cdn", "", "CDN provider ID (default: providers.cdn.id)")
	cmd.Flags().StringArrayVar(&storageIDs, "storage", nil, "storage provider ID, repeatable (default: providers.storage.id)")
	cmd.Flags().StringVar(&from, "from", "", "window start date, YYYY-MM-DD (default: scan.days_back before --to)")
	cmd.Flags().StringVar(&to, "to", "", "window end date, exclusive, YYYY-MM-DD (default: today)")
	cmd.Flags().StringVar(&policyName, "policy", "", "optimization policy name (default: policy.name)")
	cmd.Flags().BoolVar(&noProbe, "no-probe", false, "do not read image headers; savings then exclude resizing")
	cmd.Flags().BoolVar(&noCal, "no-calibration", false, "use built-in format ratios only, ignoring earlier optimize measurements")
	return cmd
}

// loadPolicy reads a stored policy, falling back to the built-in default.
func loadPolicy(ctx context.Context, db repository.DB, name string) (models.OptimizationPolicy, error) {
	if name == "" {
		name = policy.DefaultName
	}
	p, err := db.GetPolicy(ctx, name)
	switch {
	case err == nil:
		return *p, nil
	case providererr.Is(err, providererr.KindNotFound) && name == policy.DefaultName:
		return policy.Default(), nil
	case providererr.Is(err, providererr.KindNotFound):
		return models.OptimizationPolicy{}, providererr.Configuration("cli", "policy",
			fmt.Sprintf("policy %q does not exist (see 'vyom policy list')", name))
	default:
		return models.OptimizationPolicy{}, err
	}
}

func printScanSummary(job *models.ScanJob, out *scan.Outcome) {
	c := job.Counts
	fmt.Fprintf(os.Stderr, "\nScan %s: %s", job.ID, job.Status)
	if job.FinishedAt != nil {
		fmt.Fprintf(os.Stderr, " in %s", job.FinishedAt.Sub(job.StartedAt).Round(time.Second))
	}
	fmt.Fprintln(os.Stderr)
	if job.Error != "" {
		fmt.Fprintf(os.Stderr, "Error: %s (during %s)\n", job.Error, job.CurrentStage)
		return
	}
	fmt.Fprintf(os.Stderr, "  Traffic:    %d URLs, %s\n", c.TrafficRecords, policy.FormatBytes(c.BytesDelivered))
	if out != nil {
		fmt.Fprintf(os.Stderr, "  Matched:    %s\n", out.Correlation.String())
	}
	fmt.Fprintf(os.Stderr, "  Savings:    %s projected across %d opportunities\n",
		policy.FormatBytes(c.PotentialSavings), c.Opportunities)
	if c.MeasuredAssets > 0 || c.CalibratedPairs > 0 {
		fmt.Fprintf(os.Stderr, "  Basis:      %d measured assets; %d calibrated format conversion(s) from %d encodes\n",
			c.MeasuredAssets, c.CalibratedPairs, c.CalibrationSamples)
	}
	for _, w := range job.Warnings {
		fmt.Fprintf(os.Stderr, "  Warning:    %s\n", w)
	}
	fmt.Fprintf(os.Stderr, "\nNext: vyom report --scan %s\n", job.ID)
}
