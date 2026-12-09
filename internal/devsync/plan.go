package devsync

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/shinession/gophant/internal/config"
	"github.com/shinession/gophant/internal/format"
)

// Action is what devsync will do for one table.
type Action string

const (
	ActionCreate       Action = "create"
	ActionRebuild      Action = "rebuild"
	ActionTruncateCopy Action = "truncate+copy"
	ActionIncremental  Action = "incremental"
	ActionDrop         Action = "drop"
	// ActionResume continues a chunked full copy that an earlier run left unfinished.
	ActionResume Action = "resume"
	// ActionFinish creates the missing indexes and constraints of a table whose rows an earlier run
	// copied completely; no row is copied again.
	ActionFinish Action = "finish"
)

// ProblemKind classifies why a large table failed pre-flight validation.
type ProblemKind string

const (
	ProblemNone              ProblemKind = ""
	ProblemMissingOrderCol   ProblemKind = "missing_order_column"
	ProblemColumnNotFound    ProblemKind = "order_column_not_found"
	ProblemNotOrderable      ProblemKind = "order_column_not_orderable"
	ProblemUnindexedOrderCol ProblemKind = "order_column_unindexed"
)

// TableProblem reports one table that cannot be synced until configured or fixed.
type TableProblem struct {
	Database        string
	Schema          string
	Table           string
	EstimatedRows   int64
	MaxRows         int64
	Kind            ProblemKind
	Column          string // chosen or configured column, if any
	ColumnType      string
	Detail          string
	IndexedColHints []string
}

// Key returns "db.schema.table" when Database is set, otherwise "schema.table".
func (p TableProblem) Key() string {
	if p.Database != "" {
		return p.Database + "." + p.Schema + "." + p.Table
	}
	return p.Schema + "." + p.Table
}

// TablePlan is the planned sync operation for one table.
type TablePlan struct {
	Database     string
	Source       TableDetail
	HasTarget    bool
	Target       TableDetail
	Meta         TableRecord
	HasMeta      bool
	Progress     ProgressRecord
	HasProgress  bool
	Mode         string // ModeFull | ModeRecent
	MaxRows      int64
	OrderColumn  string
	OrderColType string
	OrderNotNull bool
	OrderIndexed bool
	Action       Action
	Reason       string
	Diff         TableDiff
	Problem      *TableProblem
	// FillEmpty marks a full copy (ActionTruncateCopy) into an existing target table that is empty
	// and has no devsync_tables record, for example one left behind by an interrupted run of an
	// older version. It is copied like a new table: in chunks, and resumable.
	FillEmpty bool
}

// FullName returns schema.table.
func (p TablePlan) FullName() string {
	if p.Action == ActionDrop {
		return p.Meta.FullName()
	}
	return p.Source.Table.FullName()
}

// DBPlan is the complete execution plan for one database.
type DBPlan struct {
	Database          string
	TargetExists      bool
	FreshTarget       bool
	SourceStage       string // non-empty if source has gophant_meta.sync_state
	MissingExtensions []string
	NonTable          NonTableDiff
	Tables            []TablePlan
	Problems          []TableProblem
	SourceNonTable    *NonTableObjects
	TargetNonTable    *NonTableObjects
}

// LargeTables returns the planned tables whose sync mode is ModeRecent.
func (p *DBPlan) LargeTables() []TablePlan {
	var out []TablePlan
	for _, t := range p.Tables {
		if t.Action != ActionDrop && t.Mode == ModeRecent {
			out = append(out, t)
		}
	}
	return out
}

// Failed reports whether this database has any pre-flight blocking error.
func (p *DBPlan) Failed() bool {
	return len(p.Problems) > 0 || len(p.MissingExtensions) > 0
}

// PlanOptions controls how plans are built.
type PlanOptions struct {
	// Full forces full data reload (ignoring watermarks) for all tables.
	Full bool
	// OnlyTables limits planning/syncing to the named schema.table entries when non-empty.
	OnlyTables []string
}

// BuildDBPlan resolves order columns, checks indexes, compares DDL and determines the exact action
// for every table in one database. It is pure (no DB I/O) so it can be unit tested exhaustively.
func BuildDBPlan(
	dbName string,
	cfg *config.DevSync,
	srcTables []TableDetail,
	dstTables []TableDetail,
	metaRecords map[string]TableRecord,
	progress map[string]ProgressRecord,
	srcNonTable *NonTableObjects,
	dstNonTable *NonTableObjects,
	targetExists bool,
	targetAvailExts map[string]bool,
	opts PlanOptions,
) *DBPlan {
	plan := &DBPlan{
		Database:       dbName,
		TargetExists:   targetExists,
		SourceNonTable: srcNonTable,
		TargetNonTable: dstNonTable,
	}

	// Extension availability check.
	if srcNonTable != nil && targetAvailExts != nil {
		dstInstalled := make(map[string]bool)
		if dstNonTable != nil {
			for _, e := range dstNonTable.Extensions {
				dstInstalled[e.Name] = true
			}
		}
		for _, e := range srcNonTable.Extensions {
			if !dstInstalled[e.Name] && !targetAvailExts[e.Name] {
				plan.MissingExtensions = append(plan.MissingExtensions, e.Name)
			}
		}
		slices.Sort(plan.MissingExtensions)
	}

	onlySet := make(map[string]bool, len(opts.OnlyTables))
	for _, t := range opts.OnlyTables {
		onlySet[t] = true
	}

	dstMap := make(map[string]TableDetail, len(dstTables))
	for _, t := range dstTables {
		dstMap[t.Table.FullName()] = t
	}

	// FreshTarget: target DB does not exist yet, or has no user tables in scope and no devsync metadata.
	plan.FreshTarget = !targetExists || (len(dstTables) == 0 && len(metaRecords) == 0 && len(onlySet) == 0)

	if !plan.FreshTarget {
		plan.NonTable = DiffNonTable(srcNonTable, dstNonTable)
	}

	srcNames := make(map[string]bool, len(srcTables))
	for _, st := range srcTables {
		full := st.Table.FullName()
		srcNames[full] = true
		if !st.Table.IsPhysical() {
			continue
		}
		if len(onlySet) > 0 && !onlySet[full] {
			continue
		}

		tp := planOneTable(dbName, cfg, st, dstMap, metaRecords, progress, plan.FreshTarget, opts.Full)
		if tp.Problem != nil {
			plan.Problems = append(plan.Problems, *tp.Problem)
		}
		plan.Tables = append(plan.Tables, tp)
	}

	// Tables previously synced (or partly copied) by devsync that no longer exist on source.
	if !plan.FreshTarget && cfg.DropsRemovedTables() {
		var dropped []TableRecord
		consider := func(name string, rec TableRecord) {
			if srcNames[name] {
				return
			}
			if len(onlySet) > 0 && !onlySet[name] {
				return
			}
			if _, existsOnDst := dstMap[name]; existsOnDst {
				dropped = append(dropped, rec)
			}
		}
		for name, rec := range metaRecords {
			consider(name, rec)
		}
		for name, pr := range progress {
			if _, ok := metaRecords[name]; !ok {
				consider(name, TableRecord{Schema: pr.Schema, Name: pr.Name})
			}
		}
		slices.SortFunc(dropped, func(a, b TableRecord) int { return strings.Compare(a.FullName(), b.FullName()) })
		for _, rec := range dropped {
			plan.Tables = append(plan.Tables, TablePlan{
				Database: dbName,
				Meta:     rec,
				HasMeta:  true,
				Action:   ActionDrop,
				Reason:   "removed from source",
			})
		}
	}

	return plan
}

func planOneTable(
	dbName string,
	cfg *config.DevSync,
	src TableDetail,
	dstMap map[string]TableDetail,
	metaRecords map[string]TableRecord,
	progress map[string]ProgressRecord,
	freshTarget bool,
	forceFull bool,
) TablePlan {
	full := src.Table.FullName()
	tp := TablePlan{
		Database: dbName,
		Source:   src,
		MaxRows:  cfg.EffectiveMaxRows(dbName, src.Table.Schema, src.Table.Name),
	}
	if dt, ok := dstMap[full]; ok {
		tp.HasTarget = true
		tp.Target = dt
	}
	if mr, ok := metaRecords[full]; ok {
		tp.HasMeta = true
		tp.Meta = mr
	}
	if pr, ok := progress[full]; ok {
		tp.HasProgress = true
		tp.Progress = pr
	}

	// 1. Determine sync mode and resolve order column for large tables.
	rule, hasRule := cfg.RuleFor(dbName, src.Table.Schema, src.Table.Name)
	isLarge := !rule.Full && src.Table.EstimatedRows >= tp.MaxRows
	if !isLarge {
		tp.Mode = ModeFull
	} else {
		tp.Mode = ModeRecent
		resolveOrderColumn(dbName, cfg, src, rule, hasRule, &tp)
	}

	// 2. Determine action (Create / Rebuild / Incremental / TruncateCopy).
	switch {
	case freshTarget || !tp.HasTarget:
		tp.Action = ActionCreate
		if freshTarget {
			tp.Reason = "initial sync"
		} else {
			tp.Reason = "new table on source"
		}
	default:
		tp.Diff = DiffTable(src, tp.Target)
		if tp.HasProgress && !forceFull && tp.Mode == ModeFull && canResume(src, tp.Target, tp.Progress) {
			if tp.Progress.DataDone {
				tp.Action = ActionFinish
				tp.Reason = fmt.Sprintf("an earlier run copied all %s rows: create the missing indexes and constraints",
					format.Int(tp.Progress.RowsCopied))
			} else {
				tp.Action = ActionResume
				tp.Reason = fmt.Sprintf("continue the interrupted copy at source block %s (%s rows copied before)",
					format.Int(tp.Progress.NextBlock), format.Int(tp.Progress.RowsCopied))
			}
		} else if tp.Diff.StructChanged {
			tp.Action = ActionRebuild
			tp.Reason = strings.Join(tp.Diff.StructReasons, "; ")
		} else if tp.Mode == ModeFull {
			tp.Action = ActionTruncateCopy
			tp.Reason = "small table full refresh"
			if rule.Full {
				tp.Reason = "configured full refresh"
			}
			if !tp.HasMeta && tp.Target.Empty {
				// No rows to lose: copy it like a new table (in chunks, resumable).
				tp.FillEmpty = true
				tp.Reason = "the target table is empty and was never synced: copy it like a new table"
			}
			if tp.Diff.HasIndexOrTriggerChanges() {
				tp.Reason += " + " + tp.Diff.Summary()
			}
		} else {
			// Large table with matching structure on target.
			switch {
			case forceFull:
				tp.Action = ActionTruncateCopy
				tp.Reason = "--full reload latest rows"
			case len(src.PKColumns) == 0:
				tp.Action = ActionTruncateCopy
				tp.Reason = "no primary key: reload latest rows"
			case !tp.HasMeta || !tp.Meta.HasWatermark:
				tp.Action = ActionTruncateCopy
				tp.Reason = "no previous watermark: reload latest rows"
			case tp.Meta.SyncMode != ModeRecent:
				tp.Action = ActionTruncateCopy
				tp.Reason = "grew past max_rows: reload latest rows"
			case tp.Meta.OrderColumn != tp.OrderColumn:
				tp.Action = ActionTruncateCopy
				tp.Reason = fmt.Sprintf("order column changed (%s -> %s): reload latest rows", tp.Meta.OrderColumn, tp.OrderColumn)
			case tp.Target.Table.EstimatedRows > tp.MaxRows*2:
				tp.Action = ActionTruncateCopy
				tp.Reason = fmt.Sprintf("target (~%s rows) far exceeds max_rows (%s): reload to reclaim disk space",
					format.Int(tp.Target.Table.EstimatedRows), format.Int(tp.MaxRows))
			default:
				tp.Action = ActionIncremental
				tp.Reason = fmt.Sprintf("incremental upsert by %s + prune > %s", tp.OrderColumn, format.Int(tp.MaxRows))
			}
			if tp.Diff.HasIndexOrTriggerChanges() {
				tp.Reason += " + " + tp.Diff.Summary()
			}
		}
	}

	return tp
}

// canResume reports whether the rows that an earlier run copied into dst can be kept and the copy
// continued: the progress row belongs to this very target table, the source structure is the one the
// copy started with, and dst still has the pre-data structure of src. Indexes and constraints that
// dst lacks are expected (they are created after the rows); a constraint that dst has and src does not
// have, or has with another definition, is not.
func canResume(src, dst TableDetail, pr ProgressRecord) bool {
	if pr.SchemaHash != StructureHash(src) {
		return false
	}
	if pr.TargetOID != 0 && pr.TargetOID != dst.Table.OID {
		return false
	}
	if src.Table.Kind != dst.Table.Kind || src.Table.Persistence != dst.Table.Persistence ||
		src.PartKey != dst.PartKey || src.PartBound != dst.PartBound {
		return false
	}
	changed := false
	diffColumns(src.Columns, dst.Columns, func(string) { changed = true })
	if changed {
		return false
	}
	srcCons := make(map[string]ConstraintDef, len(src.Constraints))
	for _, c := range src.Constraints {
		srcCons[c.Name] = c
	}
	for _, c := range dst.Constraints {
		sc, ok := srcCons[c.Name]
		if !ok || sc.Type != c.Type || sc.Def != c.Def {
			return false
		}
	}
	return true
}

func resolveOrderColumn(dbName string, cfg *config.DevSync, src TableDetail, rule config.DevSyncTableRule, hasRule bool, tp *TablePlan) {
	hints := src.IndexedColumns()
	makeProblem := func(kind ProblemKind, col, colType, detail string) {
		tp.Problem = &TableProblem{
			Database:        dbName,
			Schema:          src.Table.Schema,
			Table:           src.Table.Name,
			EstimatedRows:   src.Table.EstimatedRows,
			MaxRows:         tp.MaxRows,
			Kind:            kind,
			Column:          col,
			ColumnType:      colType,
			Detail:          detail,
			IndexedColHints: hints,
		}
	}

	var chosen ColumnDetail
	var found bool

	if hasRule && rule.OrderColumn != "" {
		chosen, found = src.ColumnByName(rule.OrderColumn)
		if !found {
			makeProblem(ProblemColumnNotFound, rule.OrderColumn, "",
				fmt.Sprintf("configured order_column %q does not exist on table", rule.OrderColumn))
			return
		}
	} else {
		for _, cand := range cfg.OrderColumns {
			if c, ok := src.ColumnByName(cand); ok {
				chosen = c
				found = true
				break
			}
		}
		if !found && cfg.FallbackIdentityPK {
			if c, ok := identityPKColumn(src); ok {
				chosen = c
				found = true
			}
		}
		if !found {
			makeProblem(ProblemMissingOrderCol, "", "",
				fmt.Sprintf("no column matches devsync.order_columns (%s)", strings.Join(cfg.OrderColumns, ", ")))
			return
		}
	}

	tp.OrderColumn = chosen.Name
	tp.OrderColType = chosen.TypeName
	tp.OrderNotNull = chosen.NotNull
	tp.OrderIndexed = src.HasLeadingBTreeIndex(chosen.Name)

	if !chosen.BTreeOrderable {
		makeProblem(ProblemNotOrderable, chosen.Name, chosen.TypeName,
			fmt.Sprintf("column %q (%s) has no default B-tree ordering", chosen.Name, chosen.TypeName))
		return
	}
	if cfg.RequiresOrderIndex() && !rule.AllowUnindexed && !tp.OrderIndexed {
		makeProblem(ProblemUnindexedOrderCol, chosen.Name, chosen.TypeName,
			fmt.Sprintf("column %q has no valid non-partial leading B-tree index on source", chosen.Name))
	}
}

func identityPKColumn(t TableDetail) (ColumnDetail, bool) {
	if len(t.PKColumns) != 1 {
		return ColumnDetail{}, false
	}
	c, ok := t.ColumnByName(t.PKColumns[0])
	if !ok {
		return ColumnDetail{}, false
	}
	switch c.TypeName {
	case "smallint", "integer", "bigint":
	default:
		return ColumnDetail{}, false
	}
	if c.Identity != 0 || strings.HasPrefix(c.DefaultExpr, "nextval(") {
		return c, true
	}
	return ColumnDetail{}, false
}

// PrintPlans writes a clear human-readable pre-flight plan across all databases.
func PrintPlans(w io.Writer, plans []*DBPlan, maxRows int64, dryRun bool) {
	mode := "devsync plan"
	if dryRun {
		mode = "devsync plan (dry-run)"
	}
	fmt.Fprintf(w, "\n=== %s (max_rows = %s) ===\n", mode, format.Int(maxRows))

	var allProblems []TableProblem
	var allMissingExts []string
	var largeRows []TablePlan

	for _, p := range plans {
		var createN, rebuildN, resumeN, truncN, incN, dropN, largeN int
		for _, t := range p.Tables {
			switch t.Action {
			case ActionCreate:
				createN++
			case ActionRebuild:
				rebuildN++
			case ActionResume, ActionFinish:
				resumeN++
			case ActionTruncateCopy:
				truncN++
			case ActionIncremental:
				incN++
			case ActionDrop:
				dropN++
			}
			if t.Action != ActionDrop && t.Mode == ModeRecent {
				largeN++
				largeRows = append(largeRows, t)
			}
		}

		dbState := "existing"
		if !p.TargetExists {
			dbState = "new db"
		} else if p.FreshTarget {
			dbState = "fresh db"
		}
		fmt.Fprintf(w, "\nDatabase %s (%s): %d table(s) [create=%d, rebuild=%d, resume=%d, refresh=%d, incremental=%d, drop=%d, large=%d]\n",
			p.Database, dbState, len(p.Tables), createN, rebuildN, resumeN, truncN, incN, dropN, largeN)

		if p.SourceStage == "SNAPSHOT" {
			fmt.Fprintf(w, "  WARN: source gophant_meta.sync_state is in stage SNAPSHOT (indexes on s3 may be incomplete)\n")
		}
		for _, ext := range p.MissingExtensions {
			fmt.Fprintf(w, "  FAIL: extension %q is not available on target\n", ext)
			allMissingExts = append(allMissingExts, p.Database+": "+ext)
		}
		if len(p.NonTable.EnumAdditions) > 0 {
			fmt.Fprintf(w, "  DDL : %d enum value addition(s)\n", len(p.NonTable.EnumAdditions))
		}
		if len(p.NonTable.DropViews)+len(p.NonTable.DropMatViews)+len(p.NonTable.DropRoutines) > 0 {
			fmt.Fprintf(w, "  DDL : refresh %d changed view(s), %d matview(s), %d routine(s)\n",
				len(p.NonTable.DropViews), len(p.NonTable.DropMatViews), len(p.NonTable.DropRoutines))
		}
		for _, t := range p.Tables {
			if t.Action == ActionRebuild || t.Action == ActionDrop || t.Action == ActionResume || t.Action == ActionFinish ||
				t.FillEmpty || t.Diff.HasIndexOrTriggerChanges() {
				fmt.Fprintf(w, "  %-13s %-35s  %s\n", string(t.Action), t.FullName(), t.Reason)
			}
		}
		allProblems = append(allProblems, p.Problems...)
	}

	if len(largeRows) > 0 {
		fmt.Fprintf(w, "\nLarge tables (>= max_rows):\n")
		fmt.Fprintf(w, "  %-38s  %12s  %-18s  %-7s  %s\n", "TABLE", "EST_ROWS", "ORDER_COL", "INDEX", "ACTION")
		for _, t := range largeRows {
			label := t.FullName()
			if t.Database != "" {
				label = t.Database + "." + label
			}
			col := t.OrderColumn
			if col == "" {
				col = "<missing>"
			}
			idx := "yes"
			if t.OrderColumn == "" {
				idx = "-"
			} else if !t.OrderIndexed {
				idx = "NO"
			}
			action := string(t.Action)
			if t.Problem != nil {
				action = "FAIL: " + string(t.Problem.Kind)
			}
			fmt.Fprintf(w, "  %-38s  %12s  %-18s  %-7s  %s\n",
				label, format.Int(t.Source.Table.EstimatedRows), col, idx, action)
		}
	}

	if len(allProblems) > 0 {
		fmt.Fprintf(w, "\nFAIL: %d large table(s) need attention before devsync can run:\n", len(allProblems))
		for _, pr := range allProblems {
			fmt.Fprintf(w, "  - %s (~%s rows): %s\n", pr.Key(), format.Int(pr.EstimatedRows), pr.Detail)
			if len(pr.IndexedColHints) > 0 {
				fmt.Fprintf(w, "    indexed columns on source: %s\n", strings.Join(pr.IndexedColHints, ", "))
			}
		}
		fmt.Fprintf(w, "\nSuggested YAML entries under devsync.tables (review and adjust each table):\n")
		fmt.Fprintf(w, "devsync:\n  tables:\n")
		for _, pr := range allProblems {
			fmt.Fprintf(w, "    %q:\n", pr.Key())
			switch pr.Kind {
			case ProblemUnindexedOrderCol:
				fmt.Fprintf(w, "      order_column: %q\n", pr.Column)
				fmt.Fprintf(w, "      allow_unindexed: true  # or create a B-tree index on source / pick an indexed column\n")
			default:
				suggested := "<column_name>"
				if len(pr.IndexedColHints) > 0 {
					suggested = pr.IndexedColHints[0]
				}
				fmt.Fprintf(w, "      order_column: %q\n", suggested)
			}
		}
	}
	if len(allMissingExts) > 0 {
		fmt.Fprintf(w, "\nFAIL: install missing extensions on target first: %s\n", strings.Join(allMissingExts, ", "))
	}
	fmt.Fprintln(w)
}
