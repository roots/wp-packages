package cmd

import (
	"github.com/roots/wp-packages/internal/telemetry"
	"github.com/spf13/cobra"
)

var aggregateInstallsCmd = &cobra.Command{
	Use:   "aggregate-installs",
	Short: "Recompute install counters (total, 30d, last_installed_at)",
	RunE: func(cmd *cobra.Command, args []string) error {
		result, err := telemetry.AggregateInstalls(cmd.Context(), application.DB)
		// Log step timings before checking err: on failure they show which
		// step was waiting on the write lock and for how long.
		for _, s := range result.Steps {
			application.Logger.Info("aggregation step",
				"step", s.Name,
				"write", s.Write,
				"failed", s.Failed,
				"lock_wait_ms", s.LockWait.Milliseconds(),
				"duration_ms", s.Duration.Milliseconds(),
			)
		}
		if err != nil {
			return err
		}
		application.Logger.Info("aggregation complete",
			"packages_updated", result.PackagesUpdated,
			"packages_reset", result.PackagesReset,
			"events_pruned", result.EventsPruned,
		)
		return nil
	},
}

func init() {
	appCommand(aggregateInstallsCmd)
	rootCmd.AddCommand(aggregateInstallsCmd)
}
