package devsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shinession/gophant/internal/config"
	"github.com/shinession/gophant/internal/format"
	"github.com/shinession/gophant/internal/multidb"
	"github.com/shinession/gophant/internal/pg"
)

// RunOptions controls a gophant devsync invocation.
type RunOptions struct {
	// Databases limits multi-database mode to the named databases (-d/--database).
	Databases []string
	// OnlyTables limits synchronization to the named schema.table entries (--table).
	OnlyTables []string
	// DryRun prints the complete pre-flight plan and exits without modifying target.
	DryRun bool
	// Full forces a full reload (ignoring incremental watermarks).
	Full bool
}

// Run orchestrates single-database or multi-database server-to-dev synchronization.
//
// Phase 1 performs cluster-wide planning and validation across all selected databases without
// writing anything to target. If any large table lacks a valid or indexed order column, or if any
// required extension is missing on target, Run prints the full problem list and exits with an error.
// Phase 2 executes the plans (up to databases.parallel databases concurrently).
func Run(ctx context.Context, cfg *config.Config, logger *slog.Logger, out io.Writer, opts RunOptions) error {
	if err := validateOnlyTables(opts.OnlyTables); err != nil {
		return err
	}

	srcAdmin, err := newReadOnlyPool(ctx, cfg, cfg.Source.DSN, "gophant-devsync", 4)
	if err != nil {
		return err
	}
	defer srcAdmin.Close()

	dstAdmin, err := newTargetPool(ctx, cfg.Target.DSN, "gophant-devsync", 4)
	if err != nil {
		return err
	}
	defer dstAdmin.Close()

	srcMajor, err := checkClusterPrereqs(ctx, cfg, srcAdmin, dstAdmin, logger)
	if err != nil {
		return err
	}

	targets, targetDBs, err := selectDatabases(ctx, cfg, srcAdmin, dstAdmin, opts.Databases, logger)
	if err != nil {
		return err
	}

	availExts, err := AvailableExtensions(ctx, dstAdmin)
	if err != nil {
		return err
	}

	planOpts := PlanOptions{Full: opts.Full, OnlyTables: opts.OnlyTables}

	// Phase 1: Plan every selected database before modifying anything on target.
	type plannedDB struct {
		target dbTarget
		plan   *DBPlan
		skip   string
	}
	var planned []plannedDB
	var allPlans []*DBPlan

	for _, t := range targets {
		if !t.canConnect {
			return fmt.Errorf("source role cannot connect to database %q: exclude it in databases.exclude or grant CONNECT", t.name)
		}
		p, skipReason, err := planDatabase(ctx, t, targetDBs[t.name], availExts, planOpts)
		if err != nil {
			return fmt.Errorf("plan database %q: %w", t.name, err)
		}
		planned = append(planned, plannedDB{target: t, plan: p, skip: skipReason})
		if p != nil {
			allPlans = append(allPlans, p)
		}
	}

	if len(opts.OnlyTables) > 0 {
		if err := ensureOnlyTablesFound(allPlans, opts.OnlyTables); err != nil {
			return err
		}
	}

	PrintPlans(out, allPlans, cfg.DevSync.MaxRows, opts.DryRun)

	// Abort before writing anything if any database has blocking pre-flight failures.
	var failedDBs []string
	for _, p := range allPlans {
		if p.Failed() {
			failedDBs = append(failedDBs, p.Database)
		}
	}
	if len(failedDBs) > 0 {
		return fmt.Errorf("devsync pre-flight failed for %d database(s) (%s): resolve the issues above and run again",
			len(failedDBs), strings.Join(failedDBs, ", "))
	}

	if opts.DryRun {
		return nil
	}

	// Phase 2: Execute sync across databases.
	type outcome struct {
		name string
		note string
		err  error
	}
	outcomes := make([]outcome, len(planned))
	var outMu sync.Mutex

	parallel := 1
	if cfg.Databases.Auto {
		parallel = max(cfg.Databases.Parallel, 1)
	}
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup

	for i, item := range planned {
		if item.skip != "" {
			outcomes[i] = outcome{name: item.target.name, note: "skipped: " + item.skip}
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			outcomes[i] = outcome{name: item.target.name, err: ctx.Err()}
			continue
		}
		wg.Add(1)
		go func(idx int, pdb plannedDB) {
			defer wg.Done()
			defer func() { <-sem }()

			var dbBuf bytes.Buffer
			stats, err := executeDatabase(ctx, cfg, srcAdmin, dstAdmin, pdb.target, pdb.plan, planOpts, srcMajor, &dbBuf)
			outMu.Lock()
			if dbBuf.Len() > 0 {
				if cfg.Databases.Auto {
					writePrefixed(out, pdb.target.name, dbBuf.String())
				} else {
					_, _ = out.Write(dbBuf.Bytes())
				}
			}
			outMu.Unlock()

			if err != nil {
				pdb.target.logger.Error("database devsync failed", "error", err)
				outcomes[idx] = outcome{name: pdb.target.name, err: err}
				return
			}
			note := fmt.Sprintf("ok (created=%d rebuilt=%d resumed=%d refreshed=%d inc=%d dropped=%d, rows=%s pruned=%s)",
				stats.TablesCreated, stats.TablesRebuilt, stats.TablesResumed, stats.TablesRefreshed, stats.TablesIncremental, stats.TablesDropped,
				format.Int(stats.RowsCopied), format.Int(stats.RowsPruned))
			outcomes[idx] = outcome{name: pdb.target.name, note: note}
		}(i, item)
	}
	wg.Wait()

	if cfg.Databases.Auto || len(outcomes) > 1 {
		width := 0
		failed := 0
		var bad []string
		for _, o := range outcomes {
			width = max(width, len(o.name))
			if o.err != nil {
				failed++
				bad = append(bad, o.name)
			}
		}
		fmt.Fprintf(out, "\nSummary of devsync: %d database(s), %d ok, %d failed\n", len(outcomes), len(outcomes)-failed, failed)
		for _, o := range outcomes {
			if o.err != nil {
				line, _, _ := strings.Cut(o.err.Error(), "\n")
				fmt.Fprintf(out, "  %-*s  FAILED: %s\n", width, o.name, line)
			} else {
				fmt.Fprintf(out, "  %-*s  %s\n", width, o.name, o.note)
			}
		}
		if failed > 0 {
			return fmt.Errorf("devsync failed for %d of %d database(s): %s", failed, len(outcomes), strings.Join(bad, ", "))
		}
		return nil
	}

	if len(outcomes) == 1 && outcomes[0].err != nil {
		return outcomes[0].err
	}
	return nil
}

type dbTarget struct {
	name       string
	canConnect bool
	cfg        *config.Config
	logger     *slog.Logger
}

func selectDatabases(ctx context.Context, cfg *config.Config, srcAdmin, dstAdmin *pgxpool.Pool, only []string, logger *slog.Logger) ([]dbTarget, map[string]bool, error) {
	names, err := pg.QueryStrings(ctx, dstAdmin, `SELECT datname FROM pg_database`)
	if err != nil {
		return nil, nil, fmt.Errorf("list target databases: %w", err)
	}
	targetDBs := make(map[string]bool, len(names))
	for _, n := range names {
		targetDBs[n] = true
	}

	if !cfg.Databases.Auto {
		var dbName string
		if err := srcAdmin.QueryRow(ctx, `SELECT current_database()`).Scan(&dbName); err != nil {
			return nil, nil, fmt.Errorf("read current source database name: %w", err)
		}
		var dstName string
		if err := dstAdmin.QueryRow(ctx, `SELECT current_database()`).Scan(&dstName); err != nil {
			return nil, nil, fmt.Errorf("read current target database name: %w", err)
		}
		targetDBs[dbName] = true // single-DB mode already connected directly to target DB
		return []dbTarget{{name: dbName, canConnect: true, cfg: cfg, logger: logger}}, targetDBs, nil
	}

	found, err := multidb.Discover(ctx, srcAdmin)
	if err != nil {
		return nil, nil, err
	}
	sel, err := multidb.Select(found, &cfg.Databases, only)
	if err != nil {
		return nil, nil, err
	}
	targets := make([]dbTarget, 0, len(sel.Selected))
	for _, s := range sel.Selected {
		dbCfg, err := multidb.DatabaseConfig(cfg, s.Name)
		if err != nil {
			return nil, nil, fmt.Errorf("database %q: %w", s.Name, err)
		}
		targets = append(targets, dbTarget{
			name:       s.Name,
			canConnect: s.CanConnect,
			cfg:        dbCfg,
			logger:     logger.With("db", s.Name),
		})
	}
	logger.Info("discovered source databases", "selected", len(targets), "left_out", len(sel.LeftOut))
	return targets, targetDBs, nil
}

func planDatabase(ctx context.Context, t dbTarget, targetExists bool, availExts map[string]bool, opts PlanOptions) (*DBPlan, string, error) {
	srcPool, err := newReadOnlyPool(ctx, t.cfg, t.cfg.Source.DSN, "gophant-devsync-plan", 2)
	if err != nil {
		return nil, "", err
	}
	defer srcPool.Close()

	excludeSchemas := ExcludedSchemas(t.cfg)
	srcTables, err := LoadDatabaseTables(ctx, srcPool, &t.cfg.Filter, excludeSchemas)
	if err != nil {
		return nil, "", err
	}
	hasPhysical := false
	for _, st := range srcTables {
		if st.Table.IsPhysical() {
			hasPhysical = true
			break
		}
	}
	if !hasPhysical {
		return nil, "no table in scope", nil
	}
	srcNonTable, err := LoadNonTableObjects(ctx, srcPool, &t.cfg.Filter, excludeSchemas)
	if err != nil {
		return nil, "", err
	}
	srcStage := SourceMigrationStage(ctx, srcPool)

	var (
		dstTables   []TableDetail
		dstNonTable *NonTableObjects
		metaRecords map[string]TableRecord
		progress    map[string]ProgressRecord
	)
	if targetExists {
		dstPool, err := newTargetPool(ctx, t.cfg.Target.DSN, "gophant-devsync-plan", 2)
		if err != nil {
			return nil, "", err
		}
		defer dstPool.Close()

		dstTables, err = LoadDatabaseTables(ctx, dstPool, &t.cfg.Filter, excludeSchemas)
		if err != nil {
			return nil, "", err
		}
		dstNonTable, err = LoadNonTableObjects(ctx, dstPool, &t.cfg.Filter, excludeSchemas)
		if err != nil {
			return nil, "", err
		}
		store := NewMetaStore(t.cfg.Target.MetaSchema)
		metaRecords, err = store.List(ctx, dstPool)
		if err != nil {
			return nil, "", err
		}
		progress, err = store.ListProgress(ctx, dstPool)
		if err != nil {
			return nil, "", err
		}
		if err := markEmptyTargets(ctx, dstPool, srcTables, dstTables, metaRecords, opts.OnlyTables); err != nil {
			return nil, "", err
		}
	} else {
		metaRecords = make(map[string]TableRecord)
		progress = make(map[string]ProgressRecord)
	}

	plan := BuildDBPlan(t.name, &t.cfg.DevSync, srcTables, dstTables, metaRecords, progress, srcNonTable, dstNonTable, targetExists, availExts, opts)
	plan.SourceStage = srcStage
	if len(plan.Tables) == 0 && len(opts.OnlyTables) > 0 {
		return nil, "no matching table in --table", nil
	}
	return plan, "", nil
}

// markEmptyTargets sets Empty on every target table that this run may copy, that has no
// devsync_tables record and that holds no rows. Such a table (for example one that an interrupted
// run of an older version created but did not fill) has nothing to lose and is copied like a new
// table. Tables with a record are not read.
func markEmptyTargets(
	ctx context.Context,
	q pg.Querier,
	srcTables, dstTables []TableDetail,
	metaRecords map[string]TableRecord,
	only []string,
) error {
	onSource := make(map[string]bool, len(srcTables))
	for _, st := range srcTables {
		onSource[st.Table.FullName()] = true
	}
	for i := range dstTables {
		t := dstTables[i].Table
		name := t.FullName()
		if !t.IsPhysical() || !onSource[name] {
			continue
		}
		if _, ok := metaRecords[name]; ok {
			continue
		}
		if len(only) > 0 && !slices.Contains(only, name) {
			continue
		}
		var empty bool
		if err := q.QueryRow(ctx, "SELECT NOT EXISTS (SELECT 1 FROM ONLY "+t.Quoted()+")").Scan(&empty); err != nil {
			return fmt.Errorf("check whether target table %s is empty: %w", name, err)
		}
		dstTables[i].Empty = empty
	}
	return nil
}

func executeDatabase(
	ctx context.Context,
	rootCfg *config.Config,
	srcAdmin, dstAdmin *pgxpool.Pool,
	t dbTarget,
	plan *DBPlan,
	planOpts PlanOptions,
	srcMajor int,
	out io.Writer,
) (DBStats, error) {
	if !plan.TargetExists {
		if !rootCfg.Databases.CreatesTarget() {
			return DBStats{}, fmt.Errorf("database %q does not exist on target and databases.create_target is false", t.name)
		}
		if err := createTargetDatabase(ctx, srcAdmin, dstAdmin, t.name, rootCfg.DevSync.DropsOwner(), t.logger); err != nil {
			return DBStats{}, err
		}
	}

	srcPool, err := newReadOnlyPool(ctx, t.cfg, t.cfg.Source.DSN, "gophant-devsync", 4)
	if err != nil {
		return DBStats{}, err
	}
	defer srcPool.Close()

	dstPool, err := newTargetPool(ctx, t.cfg.Target.DSN, "gophant-devsync", 4)
	if err != nil {
		return DBStats{}, err
	}
	defer dstPool.Close()

	syncer := &DBSyncer{
		Cfg:         t.cfg,
		Src:         srcPool,
		Dst:         dstPool,
		Logger:      t.logger,
		Out:         out,
		PlanOpts:    planOpts,
		SourceMajor: srcMajor,
	}
	return syncer.Run(ctx, plan)
}

// createTargetDatabase creates database name on target matching source's encoding, collation and
// locale provider, omitting OWNER when noOwner is true (or when the owner role does not exist).
func createTargetDatabase(ctx context.Context, srcAdmin, dstAdmin *pgxpool.Pool, name string, noOwner bool, logger *slog.Logger) error {
	var row map[string]any
	err := srcAdmin.QueryRow(ctx, `SELECT to_jsonb(d) || jsonb_build_object(
    'gophant_encoding', pg_encoding_to_char(d.encoding), 'gophant_owner', pg_get_userbyid(d.datdba))
FROM pg_database d WHERE d.datname = $1`, name).Scan(&row)
	if err != nil {
		return fmt.Errorf("read settings of database %q on source: %w", name, err)
	}
	text := func(keys ...string) string {
		for _, k := range keys {
			if s, ok := row[k].(string); ok {
				return s
			}
		}
		return ""
	}
	encoding := text("gophant_encoding")
	collate := text("datcollate")
	ctype := text("datctype")
	provider := text("datlocprovider")
	icuLocale := text("daticulocale", "datlocale")
	owner := text("gophant_owner")
	if provider == "" {
		provider = "c"
	}

	withOwner := false
	if !noOwner && owner != "" {
		if err := dstAdmin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, owner).Scan(&withOwner); err != nil {
			return fmt.Errorf("check role %q on target: %w", owner, err)
		}
	}

	pattern := "CREATE DATABASE %I TEMPLATE template0 ENCODING %L LC_COLLATE %L LC_CTYPE %L"
	args := []string{name, encoding, collate, ctype}
	if provider == "i" {
		pattern += " LOCALE_PROVIDER icu ICU_LOCALE %L"
		args = append(args, icuLocale)
	}
	if withOwner {
		pattern += " OWNER %I"
		args = append(args, owner)
	}
	var stmt string
	if err := dstAdmin.QueryRow(ctx, `SELECT format($1::text, VARIADIC $2::text[])`, pattern, args).Scan(&stmt); err != nil {
		return fmt.Errorf("build CREATE DATABASE statement for %q: %w", name, err)
	}
	logger.Info("creating target database", "encoding", encoding, "collate", collate, "ctype", ctype, "owner_kept", withOwner)
	if _, err := dstAdmin.Exec(ctx, stmt); err != nil {
		return fmt.Errorf("create database %q on target: %w", name, err)
	}
	return nil
}

// checkClusterPrereqs checks the server versions and the client tools and returns the major version
// of the source server.
func checkClusterPrereqs(ctx context.Context, cfg *config.Config, src, dst *pgxpool.Pool, logger *slog.Logger) (int, error) {
	srcVer, err := pg.ServerVersionNum(ctx, src)
	if err != nil {
		return 0, fmt.Errorf("source version: %w", err)
	}
	dstVer, err := pg.ServerVersionNum(ctx, dst)
	if err != nil {
		return 0, fmt.Errorf("target version: %w", err)
	}
	srcMajor, dstMajor := srcVer/10000, dstVer/10000
	if dstMajor < srcMajor {
		return 0, fmt.Errorf("target PostgreSQL %d is older than source PostgreSQL %d", dstMajor, srcMajor)
	}
	for _, tool := range []struct {
		name, bin string
	}{
		{"pg_dump", cfg.Tools.PgDumpBin},
		{"pg_restore", cfg.Tools.PgRestoreBin},
	} {
		ver, err := toolMajorVersion(ctx, tool.bin)
		if err != nil {
			return 0, fmt.Errorf("tools.%s_bin (%s) is not usable: %w", tool.name, tool.bin, err)
		}
		if ver < srcMajor {
			return 0, fmt.Errorf("%s is version %d, older than source PostgreSQL %d", filepath.Base(tool.bin), ver, srcMajor)
		}
	}
	logger.Info("cluster prerequisites ok", "source_pg", srcMajor, "target_pg", dstMajor)
	return srcMajor, nil
}

var toolVersionPattern = regexp.MustCompile(`\b(\d+)(?:\.\d+)?\b`)

func toolMajorVersion(ctx context.Context, bin string) (int, error) {
	out, err := exec.CommandContext(ctx, bin, "--version").CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	m := toolVersionPattern.FindStringSubmatch(string(out))
	if m == nil {
		return 0, fmt.Errorf("cannot parse version from %q", strings.TrimSpace(string(out)))
	}
	return strconv.Atoi(m[1])
}

func newReadOnlyPool(ctx context.Context, cfg *config.Config, dsn, appName string, maxConns int32) (*pgxpool.Pool, error) {
	cc, err := sourceConnConfig(cfg, appName)
	if err != nil {
		return nil, err
	}
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse source connection string %s: %w", pg.Redact(dsn), err)
	}
	pc.ConnConfig = cc
	pc.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("open source pool for %s: %w", pg.Redact(dsn), err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("source: connect to %s: %w", pg.Redact(dsn), err)
	}
	return pool, nil
}

func newTargetPool(ctx context.Context, dsn, appName string, maxConns int32) (*pgxpool.Pool, error) {
	cc, err := targetConnConfigFor(dsn, appName)
	if err != nil {
		return nil, err
	}
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse target connection string %s: %w", pg.Redact(dsn), err)
	}
	pc.ConnConfig = cc
	pc.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("open target pool for %s: %w", pg.Redact(dsn), err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to target %s: %w", pg.Redact(dsn), err)
	}
	return pool, nil
}

func validateOnlyTables(tables []string) error {
	for _, t := range tables {
		sch, tbl, ok := strings.Cut(t, ".")
		if !ok || sch == "" || tbl == "" || strings.Contains(tbl, ".") || strings.ContainsAny(t, "*?") {
			return fmt.Errorf("--table %q is invalid: use schema.table without wildcards (for example public.orders)", t)
		}
	}
	return nil
}

func ensureOnlyTablesFound(plans []*DBPlan, only []string) error {
	found := make(map[string]bool)
	for _, p := range plans {
		for _, t := range p.Tables {
			found[t.FullName()] = true
		}
	}
	var missing []string
	for _, name := range only {
		if !found[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return errors.New("table(s) named in --table were not found in scope: " + strings.Join(missing, ", "))
	}
	return nil
}

func writePrefixed(w io.Writer, prefix, text string) {
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		fmt.Fprintf(w, "[%s] %s\n", prefix, line)
	}
}
