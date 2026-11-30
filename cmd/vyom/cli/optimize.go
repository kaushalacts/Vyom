package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/kaushalacts/vyom/internal/config"
	"github.com/kaushalacts/vyom/internal/logging"
	"github.com/kaushalacts/vyom/internal/optimize"
	"github.com/kaushalacts/vyom/internal/optimizer"
	"github.com/kaushalacts/vyom/internal/optimizer/imgopt"
	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/internal/transport"
	"github.com/kaushalacts/vyom/pkg/models"
)

func newOptimizeCmd(log *logging.Logger, db repository.DB, cfg config.Config) *cobra.Command {
	var (
		scanID, policyName string
		limit              int
		keys               []string
		apply, yes         bool
	)
	cmd := &cobra.Command{
		Use:   "optimize",
		Short: "Optimize a scan's top opportunities (dry run unless --apply)",
		Long: `Re-encode the highest-priority opportunities from a scan and measure the result.

DRY RUN IS THE DEFAULT: images are downloaded, encoded and measured, but
nothing is written. With --apply, each accepted image is written as a NEW
object next to the original (hero.jpg -> hero.webp); originals are never
modified, and an existing object is never replaced.

Each image is skipped if it changed since the scan, and rejected if it fails
the policy's quality floor (SSIM, PSNR) or saves too little. Every outcome is
recorded in a manifest ('vyom optimize show <job>'), and applied jobs can be
undone with 'vyom optimize rollback <job>'.

Writing needs a storage credential that can create blobs (SAS permissions c
and w, or the 'Storage Blob Data Contributor' role).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			if apply && !yes && !stdinIsTerminal() {
				return providererr.Configuration("cli", "optimize", "--apply needs confirmation; pass --yes to apply non-interactively")
			}
			if policyName == "" {
				policyName = cfg.Policy.Name
			}
			pol, err := loadPolicy(ctx, db, policyName)
			if err != nil {
				return err
			}
			stores, closeAll, err := openScanStorage(ctx, log, db, cfg, scanID)
			if err != nil {
				return err
			}
			defer closeAll()

			if apply && !yes {
				fmt.Fprintf(os.Stderr, "This writes up to %d optimized copies to storage (originals are not modified).\n", limit)
				if !confirm("Continue?") {
					fmt.Fprintln(os.Stderr, "Aborted.")
					return nil
				}
			}

			opt, err := imgopt.New(ctx, optimizer.DefaultOptions())
			if err != nil {
				return err
			}
			defer opt.Close()

			quiet := jsonFlag(cmd)
			if !quiet {
				mode := "DRY RUN (nothing is written)"
				if apply {
					mode = "APPLY (writing new copies)"
				}
				fmt.Fprintf(os.Stderr, "Optimizing up to %d assets with policy %q, %s\n\n", limit, pol.Name, mode)
			}
			job, entries, runErr := optimize.Run(ctx, optimize.Deps{
				DB: db, Storage: stores, Optimizer: opt, Policy: pol, Log: transport.Slog(log),
				Progress: func(e models.ManifestEntry) {
					if !quiet {
						fmt.Fprintf(os.Stderr, "  %-8s %s\n", entryLabel(e), entryLine(e))
					}
				},
			}, optimize.Options{
				ScanID: scanID, Limit: limit, Keys: keys, Apply: apply,
				Concurrency:  cfg.Optimization.Concurrency,
				KeyTemplate:  cfg.Optimization.OutputKeyTemplate,
				CacheControl: cfg.Optimization.CacheControl,
			})
			if job == nil {
				return runErr
			}
			if quiet {
				if err := printJSON(map[string]any{"job": job, "manifest": entries}); err != nil {
					return err
				}
				return runErr
			}
			printJobSummary(os.Stderr, job)
			return runErr
		},
	}
	cmd.Flags().StringVar(&scanID, "scan", "", "scan ID (default: latest completed scan)")
	cmd.Flags().StringVar(&policyName, "policy", "", "optimization policy (default: policy.name)")
	cmd.Flags().IntVar(&limit, "limit", 20, "number of top opportunities to process")
	cmd.Flags().StringArrayVar(&keys, "key", nil, "only this storage key (repeatable)")
	cmd.Flags().BoolVar(&apply, "apply", false, "write optimized copies (asks for confirmation)")
	cmd.Flags().BoolVar(&yes, "yes", false, "skip the confirmation for --apply")
	cmd.AddCommand(newOptimizeShowCmd(db), newOptimizeListCmd(db), newOptimizeRollbackCmd(log, db, cfg))
	return cmd
}

func newOptimizeShowCmd(db repository.DB) *cobra.Command {
	return &cobra.Command{
		Use:   "show <job-id>",
		Short: "Show an optimization job and its manifest",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			job, err := db.GetOptimizationJob(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			entries, err := db.GetManifest(cmd.Context(), job.ID)
			if err != nil {
				return err
			}
			if jsonFlag(cmd) {
				return printJSON(map[string]any{"job": job, "manifest": entries})
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "RESULT\tORIGINAL\tOPTIMIZED\tSAVED\tSSIM\tPSNR\tKEY\tDETAIL")
			for _, e := range entries {
				orig, opt, saved, ssim, psnr, detail := "-", "-", "-", "-", "-", e.Reason
				if e.OriginalSize > 0 && e.OptimizedSize > 0 {
					orig, opt = policy.FormatBytes(e.OriginalSize), policy.FormatBytes(e.OptimizedSize)
					saved = policy.FormatPercent(e.ReductionPercent())
					ssim, psnr = fmt.Sprintf("%.4f", e.SSIM), fmt.Sprintf("%.1f", e.PSNR)
				}
				if detail == "" && e.OptimizedKey != "" {
					detail = "-> " + e.OptimizedKey
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", entryLabel(e), orig, opt, saved, ssim, psnr, e.Asset, detail)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			printJobSummary(os.Stdout, job)
			return nil
		},
	}
}

func newOptimizeListCmd(db repository.DB) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List optimization jobs",
		RunE: func(cmd *cobra.Command, args []string) error {
			page, err := db.ListOptimizationJobs(cmd.Context(), models.PageRequest{Limit: 50})
			if err != nil {
				return err
			}
			if jsonFlag(cmd) {
				return printJSON(page.Items)
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "JOB\tSTARTED\tMODE\tSTATUS\tWRITTEN\tACCEPTED\tSKIPPED\tFAILED")
			for _, j := range page.Items {
				mode := "apply"
				if j.DryRun {
					mode = "dry-run"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\n", j.ID, j.StartedAt.Format("2006-01-02 15:04"), mode, j.Status,
					j.Counts.Written, j.Counts.Candidates, j.Counts.Skipped, j.Counts.Failed)
			}
			return tw.Flush()
		},
	}
}

func newOptimizeRollbackCmd(log *logging.Logger, db repository.DB, cfg config.Config) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "rollback <job-id>",
		Short: "Delete the copies an applied job wrote (only if unchanged since)",
		Long: `Delete the optimized copies written by a job. Each copy is deleted only if its
ETag still matches the one recorded when Vyom wrote it; copies changed since are
kept. Originals are never touched.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			job, err := db.GetOptimizationJob(ctx, args[0])
			if err != nil {
				return err
			}
			if !yes {
				if !stdinIsTerminal() {
					return providererr.Configuration("cli", "rollback", "rollback needs confirmation; pass --yes to run non-interactively")
				}
				fmt.Fprintf(os.Stderr, "This deletes up to %d copies written by job %s.\n", job.Counts.Written, job.ID)
				if !confirm("Continue?") {
					fmt.Fprintln(os.Stderr, "Aborted.")
					return nil
				}
			}
			stores, closeAll, err := openScanStorage(ctx, log, db, cfg, job.ScanID)
			if err != nil {
				return err
			}
			defer closeAll()
			job, res, err := optimize.Rollback(ctx, optimize.Deps{DB: db, Storage: stores}, job.ID)
			if err != nil {
				return err
			}
			if jsonFlag(cmd) {
				return printJSON(map[string]any{"job": job, "rollback": res})
			}
			fmt.Fprintf(os.Stderr, "Deleted %d copies; %d were already gone; %d kept because they changed since; %d failed.\n",
				res.Deleted, res.AlreadyGone, res.KeptModified, res.Failed)
			if job.Status == models.OptStatusRolledBack {
				fmt.Fprintf(os.Stderr, "Job %s is rolled back.\n", job.ID)
			} else {
				fmt.Fprintf(os.Stderr, "Rollback of %s is incomplete: copies listed as kept or failed are still in storage ('vyom optimize show %s').\n", job.ID, job.ID)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "skip the confirmation")
	return cmd
}

// openScanStorage opens every storage provider a scan's assets live in.
func openScanStorage(ctx context.Context, log *logging.Logger, db repository.DB, cfg config.Config, scanID string) (map[string]storage.Provider, func(), error) {
	if scanID == "" {
		s, err := db.LatestReportableScan(ctx)
		if providererr.Is(err, providererr.KindNotFound) {
			return nil, nil, providererr.NotFound("cli", "optimize", "no completed scan yet; run 'vyom scan' first")
		}
		if err != nil {
			return nil, nil, err
		}
		scanID = s.ID
	}
	s, err := db.GetScan(ctx, scanID)
	if err != nil {
		return nil, nil, err
	}
	stores := map[string]storage.Provider{}
	closeAll := func() {
		for _, sp := range stores {
			_ = sp.Close()
		}
	}
	for _, id := range strings.Split(s.StorageProvider, ",") {
		if id == "" {
			continue
		}
		pc, err := db.GetProvider(ctx, id)
		if err != nil {
			closeAll()
			return nil, nil, err
		}
		sp, err := openStorage(ctx, log, cfg, *pc)
		if err != nil {
			closeAll()
			return nil, nil, err
		}
		stores[pc.ID] = sp
	}
	return stores, closeAll, nil
}

func entryLabel(e models.ManifestEntry) string {
	switch {
	case e.Operation == models.OpDeleteCopy && e.Status == models.ManifestStatusRolledBack:
		return "deleted"
	case e.Status == models.ManifestStatusFailed:
		return "FAILED"
	case e.Status == models.ManifestStatusSkipped && strings.HasPrefix(e.Reason, "quality gate"):
		return "rejected"
	case e.Status == models.ManifestStatusSkipped:
		return "skipped"
	case e.DryRun:
		return "would"
	default:
		return "written"
	}
}

func entryLine(e models.ManifestEntry) string {
	if e.Status != models.ManifestStatusSuccess || e.OptimizedKey == "" {
		return fmt.Sprintf("%s: %s", e.Asset, e.Reason)
	}
	return fmt.Sprintf("%s -> %s  %s -> %s (%s smaller, %dx%d, SSIM %.4f, PSNR %.1f dB)",
		e.Asset, e.OptimizedKey, policy.FormatBytes(e.OriginalSize), policy.FormatBytes(e.OptimizedSize),
		policy.FormatPercent(e.ReductionPercent()), e.EncodedWidth, e.EncodedHeight, e.SSIM, e.PSNR)
}

func printJobSummary(w io.Writer, j *models.OptimizationJob) {
	c := j.Counts
	mode := "applied"
	if j.DryRun {
		mode = "dry run"
	}
	fmt.Fprintf(w, "\nJob %s (%s): %s\n", j.ID, mode, j.Status)
	fmt.Fprintf(w, "  Considered %d: %d accepted, %d rejected by the quality gate, %d skipped, %d failed",
		c.Considered, c.Candidates, c.Rejected, c.Skipped-c.Rejected, c.Failed)
	if !j.DryRun {
		fmt.Fprintf(w, ", %d written", c.Written)
	}
	fmt.Fprintln(w)
	if c.BytesBefore > 0 {
		fmt.Fprintf(w, "  Objects:   %s -> %s (%s smaller)\n", policy.FormatBytes(c.BytesBefore), policy.FormatBytes(c.BytesAfter),
			policy.FormatPercent(100*float64(c.BytesSaved)/float64(c.BytesBefore)))
	}
	if c.DeliveredBytesBefore > 0 {
		fmt.Fprintf(w, "  Traffic:   %s -> %s per scan window, if the CDN serves the copies (measured, not projected)\n",
			policy.FormatBytes(c.DeliveredBytesBefore), policy.FormatBytes(c.DeliveredBytesAfter))
	}
	if j.Error != "" {
		fmt.Fprintf(w, "  Note:      %s\n", j.Error)
	}
	if j.DryRun && c.Candidates > 0 {
		fmt.Fprintf(w, "\nTo write these copies: vyom optimize --apply --scan %s --limit %d\n", j.ScanID, c.Considered)
	}
}

// stdinIsTerminal reports whether a person can answer a prompt. A character
// device is not enough: /dev/null is one.
func stdinIsTerminal() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}
