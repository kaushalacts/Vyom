package cli

import (
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/kaushalacts/vyom/internal/config"
	"github.com/kaushalacts/vyom/internal/correlate"
	"github.com/kaushalacts/vyom/internal/logging"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

// reasonHelp explains unmatched reasons in operator terms.
var reasonHelp = map[string]string{
	correlate.ReasonNoObject:      "no stored object has this file name (deleted, another container, or a different origin)",
	correlate.ReasonLowConfidence: "a file with this name exists, but no other URL confirms the mapping; add a rule if it is right",
	correlate.ReasonAmbiguous:     "several stored objects fit equally well; add a rule naming the prefix or storage provider",
	correlate.ReasonBadURL:        "the CDN reported a URL Vyom could not parse",
}

func newCorrelateCmd(log *logging.Logger, db repository.DB, cfg config.Config) *cobra.Command {
	var (
		cdnID      string
		storageIDs []string
		from, to   string
		limit      int
	)
	cmd := &cobra.Command{
		Use:   "correlate",
		Short: "Map CDN URLs to storage objects and report coverage (read-only)",
		Long: `Fetch CDN traffic and the storage inventory, map each URL to the object that
serves it, and report how much traffic was matched.

Mapping uses, in order: the rules under "correlation:" in vyom.yaml, the direct
mapping (URL path == storage key), and mappings learned per hostname from
matching file names. Learned mappings are printed as rules you can paste into
vyom.yaml to pin them.

Nothing is written to the database; 'vyom scan' persists results.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if cdnID == "" {
				cdnID = cfg.Providers.CDN.ID
			}
			if len(storageIDs) == 0 && cfg.Providers.Storage.ID != "" {
				storageIDs = []string{cfg.Providers.Storage.ID}
			}
			if cdnID == "" || len(storageIDs) == 0 {
				return providererr.Configuration("cli", "correlate",
					"pass --cdn <provider-id> and --storage <provider-id> (see 'vyom provider list')")
			}
			start, end, err := parseWindow(from, to, time.Now().UTC())
			if err != nil {
				return err
			}
			engine, err := correlate.New(cfg.Correlation)
			if err != nil {
				return providererr.Configuration("cli", "correlate", err.Error())
			}

			// 1. Traffic.
			cdnCfg, err := db.GetProvider(ctx, cdnID)
			if err != nil {
				return err
			}
			cp, err := openCDN(ctx, log, cfg, *cdnCfg)
			if err != nil {
				return err
			}
			defer cp.Close()
			progress(cmd, "Fetching %s traffic %s to %s...", cdnCfg.Name, start.Format(time.DateOnly), end.Format(time.DateOnly))
			traffic, err := cp.FetchTraffic(ctx, start, end)
			var partial error
			if providererr.Is(err, providererr.KindPagination) {
				partial, err = err, nil
			}
			if err != nil {
				return err
			}
			plan := engine.Plan(traffic)

			// 2. Inventory, keeping only objects that can match.
			scanned := 0
			for _, id := range storageIDs {
				stCfg, err := db.GetProvider(ctx, id)
				if err != nil {
					return err
				}
				sp, err := openStorage(ctx, log, cfg, *stCfg)
				if err != nil {
					return err
				}
				progress(cmd, "Listing %s...", stCfg.Name)
				add := func(o models.ObjectMetadata) error {
					scanned++
					plan.Add(stCfg.ID, o)
					return nil
				}
				if w, ok := sp.(storage.Walker); ok {
					err = w.Walk(ctx, add)
				} else {
					var objs []models.ObjectMetadata
					if objs, err = sp.ListObjects(ctx); err == nil {
						for _, o := range objs {
							_ = add(o)
						}
					}
				}
				_ = sp.Close()
				if err != nil {
					return err
				}
			}

			// 3. Resolve.
			res := plan.Resolve()
			if jsonFlag(cmd) {
				return printJSON(res)
			}
			printCorrelation(res, scanned, limit, partial)
			return nil
		},
	}
	cmd.Flags().StringVar(&cdnID, "cdn", "", "CDN provider ID (default: providers.cdn.id from config)")
	cmd.Flags().StringArrayVar(&storageIDs, "storage", nil, "storage provider ID, repeatable (default: providers.storage.id)")
	cmd.Flags().StringVar(&from, "from", "", "window start date, YYYY-MM-DD (default: 7 days before --to)")
	cmd.Flags().StringVar(&to, "to", "", "window end date, exclusive, YYYY-MM-DD (default: today)")
	cmd.Flags().IntVar(&limit, "limit", 10, "rows to show per section (0 = all)")
	return cmd
}

func progress(cmd *cobra.Command, format string, args ...any) {
	if !jsonFlag(cmd) {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	}
}

func printCorrelation(res correlate.Result, scanned, limit int, partial error) {
	s := res.Stats
	out := os.Stdout
	fmt.Fprintf(out, "\nCORRELATION\n===========\n")
	fmt.Fprintf(out, "CDN URLs:        %d (%d non-media skipped, %s)\n", s.URLs, s.SkippedURLs, humanBytes(s.SkippedBytes))
	fmt.Fprintf(out, "Media URLs:      %d, %s delivered\n", s.CandidateURLs, humanBytes(s.CandidateBytes))
	fmt.Fprintf(out, "Matched:         %d URLs -> %d assets, %s (%.1f%% of media bytes)\n",
		s.MatchedURLs, s.Assets, humanBytes(s.MatchedBytes), 100*s.MatchedBytesShare())
	fmt.Fprintf(out, "Objects listed:  %d (%d kept as candidates)\n", scanned, s.IndexedObjects)
	if len(s.ByMethod) > 0 {
		var parts []string
		for _, m := range []string{correlate.MethodDirect, correlate.MethodLearned, "rule"} {
			if n := s.ByMethod[m]; n > 0 {
				parts = append(parts, fmt.Sprintf("%s %d", m, n))
			}
		}
		fmt.Fprintf(out, "Matched by:      %s\n", strings.Join(parts, ", "))
	}
	if partial != nil {
		fmt.Fprintf(out, "\nWarning: traffic is incomplete: %s\n", providererr.Summarize(partial).Message)
	}

	if len(res.Learned) > 0 {
		fmt.Fprintf(out, "\nLEARNED MAPPINGS\n")
		tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "HOST\tCDN PATH\t\tSTORAGE KEY\tURLS\tEVIDENCE")
		for _, m := range res.Learned {
			fmt.Fprintf(tw, "%s\t%s/{path}\t->\t%s{path}\t%d\t%d\n", m.Host, m.StripPrefix, m.AddPrefix, m.URLs, m.Evidence)
		}
		_ = tw.Flush()
		rules := make([]correlate.Rule, 0, len(res.Learned))
		for _, m := range res.Learned {
			rules = append(rules, m.Rule())
		}
		var buf strings.Builder
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(map[string]any{"correlation": map[string]any{"rules": rules}}); err == nil {
			fmt.Fprintf(out, "\nTo pin these mappings, review and add to vyom.yaml:\n\n%s", indent(buf.String(), "  "))
		}
	}

	if len(res.Assets) > 0 {
		fmt.Fprintf(out, "\nTOP ASSETS BY BYTES DELIVERED\n")
		tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "DELIVERED\tREQUESTS\tOBJECT SIZE\tSTORAGE KEY\tCDN URL")
		for _, a := range head(res.Assets, limit) {
			fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\n", humanBytes(a.BytesDelivered), a.Requests, humanBytes(a.SizeBytes), a.StorageKey, a.URL)
		}
		_ = tw.Flush()
	}

	if len(res.Unmatched) > 0 {
		fmt.Fprintf(out, "\nTOP UNMATCHED URLS\n")
		tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "DELIVERED\tREASON\tURL")
		for _, u := range head(res.Unmatched, limit) {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", humanBytes(u.Bytes), u.Reason, u.URL)
		}
		_ = tw.Flush()
		fmt.Fprintln(out)
		for r, n := range s.ByReason {
			fmt.Fprintf(out, "  %s (%d): %s\n", r, n, reasonHelp[r])
		}
	}
}

func head[T any](xs []T, n int) []T {
	if n > 0 && len(xs) > n {
		return xs[:n]
	}
	return xs
}

func indent(s, pad string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = pad + l
	}
	return strings.Join(lines, "\n") + "\n"
}
