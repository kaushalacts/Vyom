package cli

import (
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/kaushalacts/vyom/internal/calibrate"
	"github.com/kaushalacts/vyom/internal/repository"
)

func newCalibrateCmd(db repository.DB) *cobra.Command {
	return &cobra.Command{
		Use:   "calibrate",
		Short: "Show the size ratios learned from measured encodes",
		Long: `Show, per format conversion, the built-in size ratio and the ratio measured by
optimize jobs (dry runs count). A ratio is encoded/original size at quality 80
with no resizing; resizing and quality are factored out of each measurement.

Scans use the measured median once a conversion has enough samples, and use
an asset's own measured size when it was optimized at the current policy's
format and quality and has not changed since. Run 'vyom optimize' (a dry run
is enough) to add measurements, then re-run 'vyom scan'.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := calibrate.Load(cmd.Context(), db, calibrate.Options{})
			if err != nil {
				return err
			}
			if jsonFlag(cmd) {
				return printJSON(c)
			}
			if len(c.Pairs) == 0 {
				if c.Skipped > 0 {
					fmt.Fprintf(os.Stderr, "No usable measurements: %d recorded encode(s) predate the fields calibration needs.\n", c.Skipped)
				} else {
					fmt.Fprintln(os.Stderr, "No measurements yet.")
				}
				fmt.Fprintln(os.Stderr, "Run 'vyom optimize' (a dry run is enough) to measure real encodes.")
				return nil
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "CONVERSION\tSAMPLES\tBUILT-IN\tMEASURED MEDIAN\tMIDDLE 50%\tIN USE")
			for _, p := range c.Pairs {
				def := "-"
				if p.HasDefault {
					def = fmt.Sprintf("%.3f", p.Default)
				}
				use := "built-in"
				if p.Used {
					use = "measured"
				} else {
					use = fmt.Sprintf("built-in (needs %d samples)", c.MinSamples)
				}
				fmt.Fprintf(tw, "%s -> %s\t%d\t%s\t%.3f\t%.3f - %.3f\t%s\n", p.From, p.To, p.Samples, def, p.Median, p.P25, p.P75, use)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "\n%d measured encodes", c.Samples)
			if c.Skipped > 0 {
				fmt.Fprintf(os.Stdout, " (%d older records without dimensions ignored)", c.Skipped)
			}
			fmt.Fprintf(os.Stdout, "; %d blob versions have an exact measurement.\n", len(c.Measured))
			return nil
		},
	}
}
