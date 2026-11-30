package cli

import (
	"github.com/shinession/gophant/internal/devsync"
	"github.com/spf13/cobra"
)

func newDevSyncCommand(o *options) *cobra.Command {
	var (
		dryRun bool
		full   bool
		tables []string
	)
	cmd := &cobra.Command{
		Use:   "devsync",
		Short: "Sync schema and size-capped recent data from a server to a dev database",
		Long: `Synchronizes databases, schemas and data from a read-only source server (such as s3)
to a developer database with limited disk space, without replication slots or publications.

Tables with fewer than devsync.max_rows estimated rows (pg_class.reltuples) are synced in full.
Tables at or above devsync.max_rows keep only the latest devsync.max_rows rows ordered by a
configured or detected order column (e.g. update_time, refresh_at), pruning older rows on target.

Subsequent runs incrementally merge new and updated rows for large tables via primary-key UPSERT
and automatically rebuild any table whose DDL changed. Supports both single-database mode and
multi-database mode (databases.auto: true, with -d/--database to narrow the list).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := o.setup(cmd)
			if err != nil {
				return err
			}
			if err := o.requireAuto(env); err != nil {
				return err
			}
			return devsync.Run(cmd.Context(), env.cfg, env.logger, env.out, devsync.RunOptions{
				Databases:  o.databases,
				OnlyTables: tables,
				DryRun:     dryRun,
				Full:       full,
			})
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "scan databases, validate large tables and print the plan without modifying target")
	cmd.Flags().BoolVar(&full, "full", false, "force a full data reload, ignoring incremental watermarks")
	cmd.Flags().StringArrayVar(&tables, "table", nil, "sync only this schema.table (repeatable)")
	return cmd
}
