package devsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shinession/gophant/internal/config"
	"github.com/shinession/gophant/internal/format"
	"github.com/shinession/gophant/internal/pg"
	"github.com/shinession/gophant/internal/schema"
	"github.com/shinession/gophant/internal/sequence"
	"golang.org/x/sync/errgroup"
)

const maxTableAttempts = 3

// DBStats summarizes the result of syncing one database.
type DBStats struct {
	TablesCreated     int
	TablesRebuilt     int
	TablesResumed     int
	TablesRefreshed   int
	TablesIncremental int
	TablesSkipped     int
	TablesDropped     int
	RowsCopied        int64
	RowsPruned        int64
	BytesStreamed     int64
	SequencesSynced   int
	Duration          time.Duration
}

// DBSyncer executes one DBPlan against a pair of source/target database connections.
type DBSyncer struct {
	Cfg      *config.Config
	Src      *pgxpool.Pool
	Dst      *pgxpool.Pool
	Logger   *slog.Logger
	Out      io.Writer
	PlanOpts PlanOptions
	// SourceMajor is the major version of the source server (0 when unknown).
	SourceMajor int
}

// chunkBytes returns the chunk size of a full copy into a new or rebuilt table, or 0 when such a
// copy runs in one transaction. A chunk is a range of source blocks read with a TID range scan,
// which PostgreSQL has since version 14.
func (s *DBSyncer) chunkBytes() int64 {
	if s.SourceMajor > 0 && s.SourceMajor < 14 {
		return 0
	}
	return s.Cfg.DevSync.ChunkBytes()
}

// copiesInChunks reports whether tp is copied by copyChunked: every resumed copy, and, when chunking
// is on, a full copy into a new or rebuilt table or into an empty table that was never synced.
func copiesInChunks(tp TablePlan, chunkBytes int64) bool {
	switch tp.Action {
	case ActionResume:
		return true
	case ActionCreate, ActionRebuild:
		return chunkBytes > 0 && tp.Mode == ModeFull
	case ActionTruncateCopy:
		return chunkBytes > 0 && tp.Mode == ModeFull && tp.FillEmpty
	}
	return false
}

// Run executes plan against Dst using Src as a strictly read-only source.
func (s *DBSyncer) Run(ctx context.Context, plan *DBPlan) (DBStats, error) {
	started := time.Now()
	store := NewMetaStore(s.Cfg.Target.MetaSchema)
	if err := store.Ensure(ctx, s.Dst); err != nil {
		return DBStats{}, err
	}
	if s.Cfg.DevSync.ChunkBytes() > 0 && s.chunkBytes() == 0 {
		s.Logger.Info("full copies are not chunked: the source server has no TID range scan (PostgreSQL 14 or later)",
			"source_pg", s.SourceMajor)
	}
	// A progress row only stays valid for a table that this run resumes or finishes. Every other
	// planned table is copied from the start (or not copied at all), so its old progress row no longer
	// describes the target table and must not be resumed later.
	var stale []QualifiedName
	for _, tp := range plan.Tables {
		if tp.HasProgress && tp.Action != ActionResume && tp.Action != ActionFinish {
			stale = append(stale, QualifiedName{Schema: tp.Progress.Schema, Name: tp.Progress.Name})
		}
	}
	if err := store.DeleteProgress(ctx, s.Dst, stale, false); err != nil {
		return DBStats{}, err
	}

	schOpts := schema.RunnerOptions{
		ExcludeSchemas: ExcludedSchemas(s.Cfg),
		NoOwner:        s.Cfg.DevSync.DropsOwner(),
		NoPrivileges:   s.Cfg.DevSync.DropsPrivileges(),
	}
	if len(s.PlanOpts.OnlyTables) > 0 {
		schOpts.IncludeTables = s.PlanOpts.OnlyTables
	}
	schRunner := schema.NewRunnerWithOptions(s.Cfg, s.Logger, schOpts)

	archive, cleanup, err := schema.TempFile()
	if err != nil {
		return DBStats{}, err
	}
	defer cleanup()

	var stats DBStats
	if plan.FreshTarget {
		stats, err = s.runFresh(ctx, plan, store, schRunner, archive)
	} else {
		stats, err = s.runExisting(ctx, plan, store, schRunner, archive)
	}
	if err != nil {
		return stats, err
	}

	if s.Cfg.DevSync.SyncsSequences() && len(s.PlanOpts.OnlyTables) == 0 {
		res, err := sequence.SyncExcluding(ctx, s.Src, s.Dst, &s.Cfg.Filter, ExcludedSchemas(s.Cfg), s.Cfg.DevSync.EffectiveSequenceOffset(), s.Logger)
		if err != nil {
			return stats, fmt.Errorf("sync sequences: %w", err)
		}
		stats.SequencesSynced = res.Synced
	}

	stats.Duration = time.Since(started)
	s.printSummary(plan.Database, stats)
	return stats, nil
}

// runFresh handles a brand-new or empty target database: pre-data -> parallel copy -> post-data.
func (s *DBSyncer) runFresh(ctx context.Context, plan *DBPlan, store *MetaStore, schRunner *schema.Runner, archive string) (DBStats, error) {
	if err := schRunner.Dump(ctx, archive); err != nil {
		return DBStats{}, err
	}
	existingSchemas, err := pg.QueryStrings(ctx, s.Dst, `SELECT nspname FROM pg_namespace`)
	if err != nil {
		return DBStats{}, fmt.Errorf("list schemas on target: %w", err)
	}
	if err := schRunner.RestorePreData(ctx, archive, existingSchemas); err != nil {
		return DBStats{}, err
	}

	stats, err := s.copyTables(ctx, plan.Tables, store)
	if err != nil {
		return stats, err
	}

	if err := schRunner.RestorePostData(ctx, archive, s.Cfg.DevSync.Workers, nil); err != nil {
		return stats, err
	}
	if err := store.DeleteProgress(ctx, s.Dst, planTableNames(plan.Tables), true); err != nil {
		return stats, err
	}
	return stats, nil
}

// planTableNames returns the schema.table names of the planned tables.
func planTableNames(plans []TablePlan) []QualifiedName {
	out := make([]QualifiedName, 0, len(plans))
	for _, tp := range plans {
		if tp.Action == ActionDrop {
			out = append(out, QualifiedName{Schema: tp.Meta.Schema, Name: tp.Meta.Name})
		} else {
			out = append(out, QualifiedName{Schema: tp.Source.Table.Schema, Name: tp.Source.Table.Name})
		}
	}
	return out
}

// runExisting handles an already-populated target database: non-table/enum prep -> drop removed &
// rebuilt tables & changed views/routines -> restore missing pre-data -> parallel data sync ->
// drop changed indexes/triggers -> restore missing post-data.
func (s *DBSyncer) runExisting(ctx context.Context, plan *DBPlan, store *MetaStore, schRunner *schema.Runner, archive string) (DBStats, error) {
	needDump := s.needsSchemaDump(plan)
	if needDump {
		if err := schRunner.Dump(ctx, archive); err != nil {
			return DBStats{}, err
		}
	}

	// 1. Non-table prep (only on whole-database sync, not --table).
	if len(s.PlanOpts.OnlyTables) == 0 {
		for _, sch := range plan.NonTable.MissingSchemas {
			if _, err := s.Dst.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pg.Ident(sch)); err != nil {
				return DBStats{}, fmt.Errorf("create schema %s on target: %w", sch, err)
			}
		}
		// Enum additions must run outside an outer transaction block.
		for _, ea := range plan.NonTable.EnumAdditions {
			s.Logger.Info("adding enum value on target", "type", ea.Schema+"."+ea.Type, "value", ea.Value)
			if _, err := s.Dst.Exec(ctx, alterEnumSQL(ea)); err != nil {
				return DBStats{}, fmt.Errorf("add enum value %q to %s.%s: %w", ea.Value, ea.Schema, ea.Type, err)
			}
		}
		// Drop changed views, materialized views and routines so RestorePreDataMissing recreates
		// them in PostgreSQL dependency order.
		for _, v := range plan.NonTable.DropViews {
			s.Logger.Info("dropping changed view for refresh", "view", v.FullName())
			if _, err := s.Dst.Exec(ctx, "DROP VIEW IF EXISTS "+pg.Qualified(v.Schema, v.Name)+" CASCADE"); err != nil {
				return DBStats{}, fmt.Errorf("drop view %s: %w", v.FullName(), err)
			}
		}
		for _, mv := range plan.NonTable.DropMatViews {
			s.Logger.Info("dropping changed materialized view for refresh", "matview", mv.FullName())
			if _, err := s.Dst.Exec(ctx, "DROP MATERIALIZED VIEW IF EXISTS "+pg.Qualified(mv.Schema, mv.Name)+" CASCADE"); err != nil {
				return DBStats{}, fmt.Errorf("drop materialized view %s: %w", mv.FullName(), err)
			}
		}
		for _, r := range plan.NonTable.DropRoutines {
			s.Logger.Info("dropping changed routine for refresh", "routine", r.Key())
			if _, err := s.Dst.Exec(ctx, dropRoutineSQL(r)); err != nil {
				return DBStats{}, fmt.Errorf("drop routine %s: %w", r.Key(), err)
			}
		}
	}

	// 2. Drop tables removed from source and tables marked for structural rebuild.
	var droppedCount int
	var copyList []TablePlan
	for _, tp := range plan.Tables {
		switch tp.Action {
		case ActionDrop:
			s.Logger.Info("dropping table removed from source", "table", tp.Meta.FullName())
			if _, err := s.Dst.Exec(ctx, "DROP TABLE IF EXISTS "+pg.Qualified(tp.Meta.Schema, tp.Meta.Name)+" CASCADE"); err != nil {
				return DBStats{}, fmt.Errorf("drop removed table %s: %w", tp.Meta.FullName(), err)
			}
			if err := store.Delete(ctx, s.Dst, tp.Meta.Schema, tp.Meta.Name); err != nil {
				return DBStats{}, err
			}
			if err := store.DeleteProgress(ctx, s.Dst, []QualifiedName{{Schema: tp.Meta.Schema, Name: tp.Meta.Name}}, false); err != nil {
				return DBStats{}, err
			}
			droppedCount++
		case ActionRebuild:
			s.Logger.Info("dropping table for DDL rebuild", "table", tp.FullName(), "reason", tp.Reason)
			if _, err := s.Dst.Exec(ctx, "DROP TABLE IF EXISTS "+tp.Source.Table.Quoted()+" CASCADE"); err != nil {
				return DBStats{}, fmt.Errorf("drop rebuilt table %s: %w", tp.FullName(), err)
			}
			// Remove stale metadata so an interrupted rebuild never masquerades as incremental.
			if err := store.Delete(ctx, s.Dst, tp.Source.Table.Schema, tp.Source.Table.Name); err != nil {
				return DBStats{}, err
			}
			copyList = append(copyList, tp)
		default:
			copyList = append(copyList, tp)
		}
	}

	// 3. Restore all missing pre-data objects (new/rebuilt tables, sequences, defaults, types,
	//    views, materialized views and routines) in PostgreSQL topological order.
	if needDump {
		existingPre, err := schema.LoadExistingPreData(ctx, s.Dst)
		if err != nil {
			return DBStats{}, err
		}
		if _, err := schRunner.RestorePreDataMissing(ctx, archive, existingPre); err != nil {
			return DBStats{}, err
		}
	}

	// 4. Copy / refresh / incrementally merge table data.
	stats, err := s.copyTables(ctx, copyList, store)
	stats.TablesDropped = droppedCount
	if err != nil {
		return stats, err
	}

	// 5. Sync non-constraint indexes and triggers on unchanged tables, then restore all missing
	//    post-data objects (for new, rebuilt and index/trigger-changed tables, plus matview refreshes).
	for _, tp := range copyList {
		if tp.Action == ActionCreate || tp.Action == ActionRebuild {
			continue
		}
		for _, idx := range tp.Diff.DropIndexes {
			s.Logger.Info("dropping changed/removed index on target", "table", tp.FullName(), "index", idx)
			if _, err := s.Dst.Exec(ctx, "DROP INDEX IF EXISTS "+pg.Qualified(tp.Source.Table.Schema, idx)); err != nil {
				return stats, fmt.Errorf("drop index %s.%s: %w", tp.Source.Table.Schema, idx, err)
			}
		}
		for _, trg := range tp.Diff.DropTriggers {
			s.Logger.Info("dropping changed/removed trigger on target", "table", tp.FullName(), "trigger", trg)
			if _, err := s.Dst.Exec(ctx, "DROP TRIGGER IF EXISTS "+pg.Ident(trg)+" ON "+tp.Source.Table.Quoted()); err != nil {
				return stats, fmt.Errorf("drop trigger %s on %s: %w", trg, tp.FullName(), err)
			}
		}
	}

	if needDump {
		existingPost, err := schema.LoadExistingObjects(ctx, s.Dst)
		if err != nil {
			return stats, err
		}
		if err := schRunner.RestorePostData(ctx, archive, s.Cfg.DevSync.Workers, existingPost); err != nil {
			return stats, err
		}
		// The indexes and constraints of the tables whose rows are complete exist now.
		if err := store.DeleteProgress(ctx, s.Dst, planTableNames(copyList), true); err != nil {
			return stats, err
		}
	}

	return stats, nil
}

func (s *DBSyncer) needsSchemaDump(plan *DBPlan) bool {
	if plan.FreshTarget {
		return true
	}
	if len(s.PlanOpts.OnlyTables) == 0 {
		if len(plan.NonTable.MissingSchemas) > 0 ||
			len(plan.NonTable.DropViews) > 0 ||
			len(plan.NonTable.DropMatViews) > 0 ||
			len(plan.NonTable.DropRoutines) > 0 {
			return true
		}
		// Check if source has any extensions, views, matviews, enums or routines missing on target.
		if plan.SourceNonTable != nil && plan.TargetNonTable != nil {
			dstExts := make(map[string]bool, len(plan.TargetNonTable.Extensions))
			for _, e := range plan.TargetNonTable.Extensions {
				dstExts[e.Name] = true
			}
			for _, e := range plan.SourceNonTable.Extensions {
				if !dstExts[e.Name] {
					return true
				}
			}
			for k := range plan.SourceNonTable.Enums {
				if _, ok := plan.TargetNonTable.Enums[k]; !ok {
					return true
				}
			}
			for k := range plan.SourceNonTable.Views {
				if _, ok := plan.TargetNonTable.Views[k]; !ok {
					return true
				}
			}
			if len(plan.SourceNonTable.MatViews) > 0 {
				return true // refresh materialized views in post-data
			}
			for k := range plan.SourceNonTable.Routines {
				if _, ok := plan.TargetNonTable.Routines[k]; !ok {
					return true
				}
			}
		}
	}
	for _, tp := range plan.Tables {
		switch tp.Action {
		case ActionCreate, ActionRebuild, ActionResume, ActionFinish:
			return true
		}
		if tp.Diff.HasIndexOrTriggerChanges() {
			return true
		}
	}
	return false
}

// copyTables runs table data synchronization across devsync.workers concurrent workers.
func (s *DBSyncer) copyTables(ctx context.Context, plans []TablePlan, store *MetaStore) (DBStats, error) {
	var work []TablePlan
	for _, tp := range plans {
		if tp.Action != ActionDrop {
			work = append(work, tp)
		}
	}
	if len(work) == 0 {
		return DBStats{}, nil
	}

	// Largest tables first so workers do not finish with one giant table running alone.
	sort.SliceStable(work, func(i, j int) bool {
		if work[i].Source.Table.TotalBytes != work[j].Source.Table.TotalBytes {
			return work[i].Source.Table.TotalBytes > work[j].Source.Table.TotalBytes
		}
		return work[i].FullName() < work[j].FullName()
	})

	// Record every chunked copy before the first row moves: a table that this run does not reach is
	// then resumed from its first block by the next run instead of being dropped and created again.
	chunk := s.chunkBytes()
	for _, tp := range work {
		if tp.Action != ActionResume && copiesInChunks(tp, chunk) {
			t := tp.Source.Table
			if err := store.StartProgress(ctx, s.Dst, t.Schema, t.Name, StructureHash(tp.Source)); err != nil {
				return DBStats{}, err
			}
		}
	}

	srcCfg, err := sourceConnConfig(s.Cfg, "gophant-devsync")
	if err != nil {
		return DBStats{}, err
	}
	dstCfg, err := targetConnConfig(s.Cfg, "gophant-devsync")
	if err != nil {
		return DBStats{}, err
	}

	var (
		created, rebuilt, resumed, refreshed, incremental, skipped atomic.Int64
		rowsCopied, rowsPruned, bytesStreamed, done                atomic.Int64
	)

	workers := min(s.Cfg.DevSync.Workers, len(work))
	jobs := make(chan TablePlan)
	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		defer close(jobs)
		for _, tp := range work {
			select {
			case jobs <- tp:
			case <-gctx.Done():
				return nil
			}
		}
		return nil
	})

	for range workers {
		w := &copyWorker{
			cfg:        s.Cfg,
			store:      store,
			logger:     s.Logger,
			srcCfg:     srcCfg,
			dstCfg:     dstCfg,
			chunkBytes: chunk,
		}
		g.Go(func() error {
			defer w.reset()
			for tp := range jobs {
				res, err := w.syncTable(gctx, tp)
				if err != nil {
					return err
				}
				rowsCopied.Add(res.rowsCopied)
				rowsPruned.Add(res.rowsPruned)
				bytesStreamed.Add(res.bytes)
				switch res.kind {
				case resultCreated:
					created.Add(1)
				case resultRebuilt:
					rebuilt.Add(1)
				case resultResumed:
					resumed.Add(1)
				case resultRefreshed:
					refreshed.Add(1)
				case resultIncremental:
					incremental.Add(1)
				case resultSkipped:
					skipped.Add(1)
				}
				s.Logger.Info("table synced",
					"table", tp.FullName(),
					"action", res.kind,
					"mode", tp.Mode,
					"rows", res.rowsCopied,
					"pruned", res.rowsPruned,
					"bytes", res.bytes,
					"progress", fmt.Sprintf("%d/%d", done.Add(1), len(work)))
			}
			return nil
		})
	}

	err = g.Wait()
	return DBStats{
		TablesCreated:     int(created.Load()),
		TablesRebuilt:     int(rebuilt.Load()),
		TablesResumed:     int(resumed.Load()),
		TablesRefreshed:   int(refreshed.Load()),
		TablesIncremental: int(incremental.Load()),
		TablesSkipped:     int(skipped.Load()),
		RowsCopied:        rowsCopied.Load(),
		RowsPruned:        rowsPruned.Load(),
		BytesStreamed:     bytesStreamed.Load(),
	}, err
}

const (
	resultCreated     = "created"
	resultRebuilt     = "rebuilt"
	resultResumed     = "resumed"
	resultRefreshed   = "refreshed"
	resultIncremental = "incremental"
	resultSkipped     = "skipped"
)

type tableResult struct {
	kind       string
	rowsCopied int64
	rowsPruned int64
	bytes      int64
}

type copyWorker struct {
	cfg      *config.Config
	store    *MetaStore
	logger   *slog.Logger
	srcCfg   *pgx.ConnConfig
	dstCfg   *pgx.ConnConfig
	src, dst *pgx.Conn
	// chunkBytes is the chunk size of full copies into new or rebuilt tables (0: one transaction).
	chunkBytes int64
	// The chunks, rows and bytes that copyChunked committed for the current table, over all attempts.
	chunksCommitted               int
	rowsCommitted, bytesCommitted int64
}

func (w *copyWorker) open(ctx context.Context) error {
	if w.src == nil {
		conn, err := pgx.ConnectConfig(ctx, w.srcCfg)
		if err != nil {
			return fmt.Errorf("connect to source: %w", err)
		}
		w.src = conn
	}
	if w.dst == nil {
		conn, err := pgx.ConnectConfig(ctx, w.dstCfg)
		if err != nil {
			return fmt.Errorf("connect to target: %w", err)
		}
		if err := pg.SetReplicaRole(ctx, conn); err != nil {
			_ = conn.Close(context.WithoutCancel(ctx))
			return err
		}
		w.dst = conn
	}
	return nil
}

func (w *copyWorker) reset() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if w.src != nil {
		_ = w.src.Close(ctx)
		w.src = nil
	}
	if w.dst != nil {
		_ = w.dst.Close(ctx)
		w.dst = nil
	}
}

func (w *copyWorker) syncTable(ctx context.Context, tp TablePlan) (tableResult, error) {
	w.chunksCommitted, w.rowsCommitted, w.bytesCommitted = 0, 0, 0
	for attempt := 1; ; attempt++ {
		before := w.chunksCommitted
		res, err := w.syncOnce(ctx, tp, attempt > 1)
		if err == nil {
			return res, nil
		}
		w.reset()
		if w.chunksCommitted > before {
			// The failed attempt still moved a chunked copy forward: count the attempts afresh.
			attempt = 1
		}
		if ctx.Err() != nil || attempt >= maxTableAttempts || !pg.IsRetryable(err) {
			return tableResult{}, fmt.Errorf("sync %s: %w", tp.FullName(), err)
		}
		w.logger.Warn("syncing table failed, retrying", "table", tp.FullName(), "attempt", attempt, "error", err)
		select {
		case <-ctx.Done():
			return tableResult{}, ctx.Err()
		case <-time.After(time.Duration(attempt) * 2 * time.Second):
		}
	}
}

func (w *copyWorker) syncOnce(ctx context.Context, tp TablePlan, isRetry bool) (tableResult, error) {
	if err := w.open(ctx); err != nil {
		return tableResult{}, err
	}
	switch tp.Action {
	case ActionCreate:
		if copiesInChunks(tp, w.chunkBytes) {
			return w.copyChunked(ctx, tp, resultCreated)
		}
		return w.copyReplace(ctx, tp, isRetry, resultCreated)
	case ActionRebuild:
		if copiesInChunks(tp, w.chunkBytes) {
			return w.copyChunked(ctx, tp, resultRebuilt)
		}
		return w.copyReplace(ctx, tp, isRetry, resultRebuilt)
	case ActionResume:
		return w.copyChunked(ctx, tp, resultResumed)
	case ActionFinish:
		// The rows are complete; the missing indexes and constraints come with the post-data restore.
		return tableResult{kind: resultResumed}, nil
	case ActionTruncateCopy:
		if copiesInChunks(tp, w.chunkBytes) {
			return w.copyChunked(ctx, tp, resultRefreshed)
		}
		return w.copyReplace(ctx, tp, true, resultRefreshed)
	case ActionIncremental:
		return w.syncIncremental(ctx, tp)
	default:
		return tableResult{}, fmt.Errorf("unexpected table action %q", tp.Action)
	}
}

// copyReplace copies either the whole table (ModeFull) or the latest tp.MaxRows rows (ModeRecent)
// inside a short per-table REPEATABLE READ READ ONLY source transaction and one atomic target
// transaction, optionally truncating target first.
func (w *copyWorker) copyReplace(ctx context.Context, tp TablePlan, truncate bool, kind string) (tableResult, error) {
	if _, err := w.src.Exec(ctx, "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
		return tableResult{}, fmt.Errorf("begin read on source: %w", err)
	}
	defer func() { _, _ = w.src.Exec(context.WithoutCancel(ctx), "ROLLBACK") }()

	var (
		watermark     string
		hasWatermark  bool
		outSQL, inSQL string
	)
	if tp.Mode == ModeRecent {
		err := w.src.QueryRow(ctx, probeWatermarkSQL(tp)).Scan(&watermark)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return tableResult{}, fmt.Errorf("probe watermark on source: %w", err)
		}
		hasWatermark = err == nil
		outSQL, inSQL = copyRecentSQL(tp)
	} else {
		outSQL, inSQL = copyFullSQL(tp.Source.Table)
	}

	if _, err := w.dst.Exec(ctx, "BEGIN"); err != nil {
		return tableResult{}, fmt.Errorf("begin write on target: %w", err)
	}
	defer func() { _, _ = w.dst.Exec(context.WithoutCancel(ctx), "ROLLBACK") }()

	if truncate {
		if _, err := w.dst.Exec(ctx, "TRUNCATE ONLY "+tp.Source.Table.Quoted()); err != nil {
			return tableResult{}, fmt.Errorf("truncate target table: %w", err)
		}
	}

	rows, nbytes, err := streamCopy(ctx, w.src, w.dst, outSQL, inSQL)
	if err != nil {
		return tableResult{}, err
	}

	rec := TableRecord{
		Schema:        tp.Source.Table.Schema,
		Name:          tp.Source.Table.Name,
		SyncMode:      tp.Mode,
		OrderColumn:   tp.OrderColumn,
		OrderColType:  tp.OrderColType,
		WatermarkText: watermark,
		HasWatermark:  hasWatermark,
		SchemaHash:    StructureHash(tp.Source),
		RowsSynced:    rows,
		RowsPruned:    0,
	}
	if err := w.store.Upsert(ctx, w.dst, rec); err != nil {
		return tableResult{}, err
	}
	if _, err := w.dst.Exec(ctx, "COMMIT"); err != nil {
		return tableResult{}, fmt.Errorf("commit on target: %w", err)
	}
	if _, err := w.src.Exec(ctx, "COMMIT"); err != nil {
		return tableResult{}, fmt.Errorf("end read transaction on source: %w", err)
	}
	return tableResult{kind: kind, rowsCopied: rows, bytes: nbytes}, nil
}

// syncIncremental pulls only rows at or after the persisted source watermark, merges them into
// target via a TEMP staging table + ON CONFLICT DO UPDATE, prunes older rows beyond tp.MaxRows,
// updates devsync_tables atomically, and optionally runs non-blocking VACUUM.
//
// If the delta is at least tp.MaxRows (backlog too large), it automatically falls back to
// copyReplace (TRUNCATE + COPY latest tp.MaxRows).
func (w *copyWorker) syncIncremental(ctx context.Context, tp TablePlan) (tableResult, error) {
	if _, err := w.src.Exec(ctx, "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
		return tableResult{}, fmt.Errorf("begin read on source: %w", err)
	}
	srcCommitted := false
	defer func() {
		if !srcCommitted {
			_, _ = w.src.Exec(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	var newWatermark string
	err := w.src.QueryRow(ctx, probeWatermarkSQL(tp)).Scan(&newWatermark)
	if errors.Is(err, pgx.ErrNoRows) {
		// Source table is now empty; end source tx and reload (truncating target cleanly).
		_, _ = w.src.Exec(ctx, "COMMIT")
		srcCommitted = true
		return w.copyReplace(ctx, tp, true, resultRefreshed)
	}
	if err != nil {
		return tableResult{}, fmt.Errorf("probe watermark on source: %w", err)
	}

	var deltaCount int64
	if err := w.src.QueryRow(ctx, probeDeltaCountSQL(tp), tp.Meta.WatermarkText).Scan(&deltaCount); err != nil {
		return tableResult{}, fmt.Errorf("count delta rows on source: %w", err)
	}
	if deltaCount >= tp.MaxRows {
		w.logger.Info("delta exceeds max_rows, falling back to truncate+copy",
			"table", tp.FullName(), "delta_at_least", deltaCount, "max_rows", tp.MaxRows)
		_, _ = w.src.Exec(ctx, "COMMIT")
		srcCommitted = true
		return w.copyReplace(ctx, tp, true, resultRefreshed)
	}

	var quotedOldWM string
	if deltaCount > 0 {
		if err := w.src.QueryRow(ctx, `SELECT quote_literal($1::text)`, tp.Meta.WatermarkText).Scan(&quotedOldWM); err != nil {
			return tableResult{}, fmt.Errorf("quote watermark literal: %w", err)
		}
	}

	if _, err := w.dst.Exec(ctx, "BEGIN"); err != nil {
		return tableResult{}, fmt.Errorf("begin write on target: %w", err)
	}
	dstCommitted := false
	defer func() {
		if !dstCommitted {
			_, _ = w.dst.Exec(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	var rowsCopied, nbytes int64
	if deltaCount > 0 {
		if _, err := w.dst.Exec(ctx, createStageSQL(tp.Source.Table, stageTableName)); err != nil {
			return tableResult{}, fmt.Errorf("create staging table: %w", err)
		}
		outSQL, inSQL := copyDeltaSQL(tp, stageTableName, quotedOldWM)
		rowsCopied, nbytes, err = streamCopy(ctx, w.src, w.dst, outSQL, inSQL)
		if err != nil {
			return tableResult{}, err
		}
		if _, err := w.dst.Exec(ctx, upsertSQL(tp, stageTableName)); err != nil {
			return tableResult{}, fmt.Errorf("upsert delta rows: %w", err)
		}
	}

	rowsPruned, err := pruneOldRows(ctx, w.dst, tp)
	if err != nil {
		return tableResult{}, err
	}

	if deltaCount == 0 && rowsPruned == 0 {
		_, _ = w.dst.Exec(ctx, "ROLLBACK")
		dstCommitted = true
		_, _ = w.src.Exec(ctx, "COMMIT")
		srcCommitted = true
		return tableResult{kind: resultSkipped}, nil
	}

	rec := TableRecord{
		Schema:        tp.Source.Table.Schema,
		Name:          tp.Source.Table.Name,
		SyncMode:      ModeRecent,
		OrderColumn:   tp.OrderColumn,
		OrderColType:  tp.OrderColType,
		WatermarkText: newWatermark,
		HasWatermark:  true,
		SchemaHash:    StructureHash(tp.Source),
		RowsSynced:    rowsCopied,
		RowsPruned:    rowsPruned,
	}
	if err := w.store.Upsert(ctx, w.dst, rec); err != nil {
		return tableResult{}, err
	}
	if _, err := w.dst.Exec(ctx, "COMMIT"); err != nil {
		return tableResult{}, fmt.Errorf("commit incremental sync on target: %w", err)
	}
	dstCommitted = true
	if _, err := w.src.Exec(ctx, "COMMIT"); err != nil {
		return tableResult{}, fmt.Errorf("end read transaction on source: %w", err)
	}
	srcCommitted = true

	// Non-blocking VACUUM outside transaction so freed tuple space is reused by future syncs.
	if rowsPruned > 0 && w.cfg.DevSync.VacuumsAfterPrune() {
		if _, err := w.dst.Exec(ctx, "VACUUM "+tp.Source.Table.Quoted()); err != nil {
			w.logger.Warn("VACUUM after prune failed", "table", tp.FullName(), "error", err)
		}
	}
	return tableResult{
		kind:       resultIncremental,
		rowsCopied: rowsCopied,
		rowsPruned: rowsPruned,
		bytes:      nbytes,
	}, nil
}

// pruneOldRows deletes rows older than the tp.MaxRows-th most recent row inside the current target
// transaction. Returns the number of rows deleted.
func pruneOldRows(ctx context.Context, dst *pgx.Conn, tp TablePlan) (int64, error) {
	ties := tieBreakPKs(tp)
	vals := make([]string, 1+len(ties))
	ptrs := make([]any, len(vals))
	for i := range vals {
		ptrs[i] = &vals[i]
	}

	err := dst.QueryRow(ctx, pruneCutoffSQL(tp), tp.MaxRows-1).Scan(ptrs...)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("find prune cutoff on target: %w", err)
	}

	args := make([]any, len(vals))
	for i, v := range vals {
		args[i] = v
	}
	tag, err := dst.Exec(ctx, pruneDeleteSQL(tp), args...)
	if err != nil {
		return 0, fmt.Errorf("prune older rows on target: %w", err)
	}
	return tag.RowsAffected(), nil
}

// streamCopy pipes COPY TO STDOUT from src directly into COPY FROM STDIN on dst without disk I/O.
func streamCopy(ctx context.Context, src, dst *pgx.Conn, outSQL, inSQL string) (rows, nbytes int64, err error) {
	pr, pw := io.Pipe()
	counter := &countingWriter{w: pw}
	var outRows, inRows int64
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		tag, err := src.PgConn().CopyTo(gctx, counter, outSQL)
		pw.CloseWithError(err)
		outRows = tag.RowsAffected()
		return err
	})
	g.Go(func() error {
		tag, err := dst.PgConn().CopyFrom(gctx, pr, inSQL)
		pr.CloseWithError(err)
		inRows = tag.RowsAffected()
		return err
	})
	if err := g.Wait(); err != nil {
		return 0, 0, err
	}
	if outRows != inRows {
		return 0, 0, fmt.Errorf("source sent %d rows but target stored %d", outRows, inRows)
	}
	return inRows, counter.n.Load(), nil
}

type countingWriter struct {
	w io.Writer
	n atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	return n, err
}

// Server-side TCP keepalive of every devsync session: the server probes an idle connection after
// one minute and then every ten seconds. When gophant is killed, or its computer sleeps or loses the
// network, the server ends the orphaned session (and releases its locks and its source snapshot)
// within a few minutes instead of after the operating system default of two hours. The number of
// probes is left to the server's operating system: Windows does not let a program change it.
var serverKeepalive = map[string]string{
	"tcp_keepalives_idle":     "60",
	"tcp_keepalives_interval": "10",
}

// sourceConnConfig prepares a strictly read-only, deterministic-timezone connection config for source.
// standard_conforming_strings is on so that quoteLiteral produces valid literals for this session.
func sourceConnConfig(cfg *config.Config, appName string) (*pgx.ConnConfig, error) {
	cc, err := pg.ParseConfig(cfg.Source.DSN, appName)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	cc.RuntimeParams["default_transaction_read_only"] = "on"
	cc.RuntimeParams["datestyle"] = "ISO"
	cc.RuntimeParams["timezone"] = "UTC"
	cc.RuntimeParams["standard_conforming_strings"] = "on"
	for k, v := range serverKeepalive {
		cc.RuntimeParams[k] = v
	}
	if d := cfg.DevSync.SourceStatementTimeout.Std(); d > 0 {
		cc.RuntimeParams["statement_timeout"] = strconv.FormatInt(d.Milliseconds(), 10)
	}
	return cc, nil
}

// targetConnConfig prepares a deterministic-timezone connection config for target.
func targetConnConfig(cfg *config.Config, appName string) (*pgx.ConnConfig, error) {
	return targetConnConfigFor(cfg.Target.DSN, appName)
}

func targetConnConfigFor(dsn, appName string) (*pgx.ConnConfig, error) {
	cc, err := pg.ParseConfig(dsn, appName)
	if err != nil {
		return nil, fmt.Errorf("target: %w", err)
	}
	cc.RuntimeParams["datestyle"] = "ISO"
	cc.RuntimeParams["timezone"] = "UTC"
	for k, v := range serverKeepalive {
		cc.RuntimeParams[k] = v
	}
	return cc, nil
}

func (s *DBSyncer) printSummary(db string, st DBStats) {
	fmt.Fprintf(s.Out, "\ndevsync complete for %s (%s):\n", db, st.Duration.Round(time.Millisecond))
	fmt.Fprintf(s.Out, "  tables   : created=%d, rebuilt=%d, resumed=%d, refreshed=%d, incremental=%d, skipped=%d, dropped=%d\n",
		st.TablesCreated, st.TablesRebuilt, st.TablesResumed, st.TablesRefreshed, st.TablesIncremental, st.TablesSkipped, st.TablesDropped)
	fmt.Fprintf(s.Out, "  rows     : copied=%s, pruned=%s, streamed=%s\n",
		format.Int(st.RowsCopied), format.Int(st.RowsPruned), format.Bytes(st.BytesStreamed))
	if s.Cfg.DevSync.SyncsSequences() && len(s.PlanOpts.OnlyTables) == 0 {
		fmt.Fprintf(s.Out, "  sequences: %d synchronized\n", st.SequencesSynced)
	}
}
