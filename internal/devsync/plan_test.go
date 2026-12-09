package devsync

import (
	"bytes"
	"strings"
	"testing"

	"github.com/shinession/gophant/internal/catalog"
	"github.com/shinession/gophant/internal/config"
)

func defaultDevSyncConfig(t *testing.T) *config.DevSync {
	t.Helper()
	cfg, err := config.Parse([]byte("source:\n  dsn: a\ntarget:\n  dsn: b\n"))
	if err != nil {
		t.Fatal(err)
	}
	return &cfg.DevSync
}

func makeTable(name string, estRows int64, cols []ColumnDetail, pk []string, indexed []string) TableDetail {
	cCols := make([]catalog.Column, len(cols))
	for i, c := range cols {
		cCols[i] = c.Column
	}
	idxMap := make(map[string][]string)
	for _, ic := range indexed {
		idxMap[ic] = []string{"idx_" + name + "_" + ic}
	}
	return TableDetail{
		Table: catalog.Table{
			Schema:        "public",
			Name:          name,
			Kind:          catalog.KindTable,
			Persistence:   'p',
			HasPK:         len(pk) > 0,
			EstimatedRows: estRows,
			Columns:       cCols,
		},
		Columns:      cols,
		PKColumns:    pk,
		LeadingBTree: idxMap,
		Indexes:      map[string]string{},
		Triggers:     map[string]string{},
	}
}

func TestBuildDBPlanOrderColumnResolutionAndProblems(t *testing.T) {
	cfg := defaultDevSyncConfig(t)
	cfg.Tables = map[string]config.DevSyncTableRule{
		"appdb.public.custom_ok": {OrderColumn: "refresh_at"},
		"public.unindexed_ok":    {OrderColumn: "update_time", AllowUnindexed: true},
		"public.forced_full":     {Full: true},
	}

	idCol := ColumnDetail{Column: catalog.Column{Name: "id", TypeName: "bigint", NotNull: true, Identity: 'd'}, BTreeOrderable: true}
	updCol := ColumnDetail{Column: catalog.Column{Name: "update_time", TypeName: "timestamp with time zone", NotNull: true}, BTreeOrderable: true}
	refCol := ColumnDetail{Column: catalog.Column{Name: "refresh_at", TypeName: "timestamp without time zone"}, BTreeOrderable: true}
	dataCol := ColumnDetail{Column: catalog.Column{Name: "payload", TypeName: "text"}, BTreeOrderable: true}

	srcTables := []TableDetail{
		makeTable("small_tbl", 50000, []ColumnDetail{idCol, dataCol}, []string{"id"}, []string{"id"}),
		makeTable("auto_ok", 2000000, []ColumnDetail{idCol, updCol}, []string{"id"}, []string{"id", "update_time"}),
		makeTable("custom_ok", 1500000, []ColumnDetail{idCol, refCol}, []string{"id"}, []string{"id", "refresh_at"}),
		makeTable("unindexed_ok", 1200000, []ColumnDetail{idCol, updCol}, []string{"id"}, []string{"id"}),
		makeTable("forced_full", 1800000, []ColumnDetail{idCol, dataCol}, []string{"id"}, []string{"id"}),
		makeTable("missing_col", 3000000, []ColumnDetail{idCol, dataCol}, []string{"id"}, []string{"id"}),
		makeTable("unindexed_bad", 4000000, []ColumnDetail{idCol, updCol}, []string{"id"}, []string{"id"}),
	}

	plan := BuildDBPlan("appdb", cfg, srcTables, nil, map[string]TableRecord{}, nil, nil, nil, false, map[string]bool{}, PlanOptions{})
	if !plan.FreshTarget {
		t.Fatal("missing target DB must be FreshTarget")
	}
	if !plan.Failed() {
		t.Fatal("expected pre-flight failures for missing_col and unindexed_bad")
	}
	if len(plan.Problems) != 2 {
		t.Fatalf("got %d problems, want 2: %+v", len(plan.Problems), plan.Problems)
	}

	byName := map[string]TablePlan{}
	for _, tp := range plan.Tables {
		byName[tp.Source.Table.Name] = tp
	}
	if byName["small_tbl"].Mode != ModeFull || byName["forced_full"].Mode != ModeFull {
		t.Error("small_tbl and forced_full must be ModeFull")
	}
	if byName["auto_ok"].Mode != ModeRecent || byName["auto_ok"].OrderColumn != "update_time" || byName["auto_ok"].Problem != nil {
		t.Errorf("auto_ok wrong: %+v", byName["auto_ok"])
	}
	if byName["custom_ok"].OrderColumn != "refresh_at" || byName["custom_ok"].Problem != nil {
		t.Errorf("custom_ok wrong: %+v", byName["custom_ok"])
	}
	if byName["unindexed_ok"].Problem != nil {
		t.Errorf("unindexed_ok with allow_unindexed must pass: %+v", byName["unindexed_ok"].Problem)
	}
	if byName["missing_col"].Problem == nil || byName["missing_col"].Problem.Kind != ProblemMissingOrderCol {
		t.Errorf("missing_col problem wrong: %+v", byName["missing_col"].Problem)
	}
	if byName["unindexed_bad"].Problem == nil || byName["unindexed_bad"].Problem.Kind != ProblemUnindexedOrderCol {
		t.Errorf("unindexed_bad problem wrong: %+v", byName["unindexed_bad"].Problem)
	}

	// PrintPlans should include both offenders and ready-to-paste YAML snippets.
	var buf bytes.Buffer
	PrintPlans(&buf, []*DBPlan{plan}, cfg.MaxRows, true)
	out := buf.String()
	for _, want := range []string{"appdb.public.missing_col", "appdb.public.unindexed_bad", "allow_unindexed: true", "devsync:\n  tables:"} {
		if !strings.Contains(out, want) {
			t.Errorf("PrintPlans output missing %q:\n%s", want, out)
		}
	}
}

func TestBuildDBPlanExistingTargetActions(t *testing.T) {
	cfg := defaultDevSyncConfig(t)
	idCol := ColumnDetail{Column: catalog.Column{Name: "id", TypeName: "bigint", NotNull: true}, BTreeOrderable: true}
	updCol := ColumnDetail{Column: catalog.Column{Name: "update_time", TypeName: "timestamp with time zone", NotNull: true}, BTreeOrderable: true}
	extraCol := ColumnDetail{Column: catalog.Column{Name: "extra", TypeName: "text"}, BTreeOrderable: true}

	srcInc := makeTable("big_inc", 2000000, []ColumnDetail{idCol, updCol}, []string{"id"}, []string{"id", "update_time"})
	srcRebuild := makeTable("big_rebuild", 2000000, []ColumnDetail{idCol, updCol, extraCol}, []string{"id"}, []string{"id", "update_time"})
	dstRebuild := makeTable("big_rebuild", 1000000, []ColumnDetail{idCol, updCol}, []string{"id"}, []string{"id", "update_time"})
	srcNoWM := makeTable("big_nowm", 2000000, []ColumnDetail{idCol, updCol}, []string{"id"}, []string{"id", "update_time"})
	srcSmall := makeTable("small_cfg", 1000, []ColumnDetail{idCol}, []string{"id"}, []string{"id"})
	srcNew := makeTable("brand_new", 500, []ColumnDetail{idCol}, []string{"id"}, []string{"id"})

	dstDroppedTracked := makeTable("old_removed", 100, []ColumnDetail{idCol}, []string{"id"}, []string{"id"})
	dstLocalScratch := makeTable("dev_scratch", 100, []ColumnDetail{idCol}, []string{"id"}, []string{"id"})

	srcTables := []TableDetail{srcInc, srcRebuild, srcNoWM, srcSmall, srcNew}
	dstTables := []TableDetail{srcInc, dstRebuild, srcNoWM, srcSmall, dstDroppedTracked, dstLocalScratch}
	metas := map[string]TableRecord{
		"public.big_inc":     {Schema: "public", Name: "big_inc", SyncMode: ModeRecent, OrderColumn: "update_time", WatermarkText: "2026-11-29 00:00:00+00", HasWatermark: true},
		"public.big_rebuild": {Schema: "public", Name: "big_rebuild", SyncMode: ModeRecent, OrderColumn: "update_time", WatermarkText: "2026-11-29 00:00:00+00", HasWatermark: true},
		"public.small_cfg":   {Schema: "public", Name: "small_cfg", SyncMode: ModeFull},
		"public.old_removed": {Schema: "public", Name: "old_removed", SyncMode: ModeFull},
	}

	plan := BuildDBPlan("appdb", cfg, srcTables, dstTables, metas, nil, nil, nil, true, map[string]bool{}, PlanOptions{})
	if plan.FreshTarget {
		t.Fatal("existing populated target must not be FreshTarget")
	}
	if plan.Failed() {
		t.Fatalf("unexpected failures: %+v", plan.Problems)
	}

	actions := map[string]Action{}
	for _, tp := range plan.Tables {
		actions[tp.FullName()] = tp.Action
	}
	want := map[string]Action{
		"public.big_inc":     ActionIncremental,
		"public.big_rebuild": ActionRebuild,
		"public.big_nowm":    ActionTruncateCopy,
		"public.small_cfg":   ActionTruncateCopy,
		"public.brand_new":   ActionCreate,
		"public.old_removed": ActionDrop,
	}
	for k, w := range want {
		if got := actions[k]; got != w {
			t.Errorf("action[%s] = %q, want %q", k, got, w)
		}
	}
	if _, dropped := actions["public.dev_scratch"]; dropped {
		t.Error("local untracked dev table public.dev_scratch must never be dropped")
	}

	// With --full, big_inc becomes ActionTruncateCopy.
	fullPlan := BuildDBPlan("appdb", cfg, srcTables, dstTables, metas, nil, nil, nil, true, map[string]bool{}, PlanOptions{Full: true})
	for _, tp := range fullPlan.Tables {
		if tp.FullName() == "public.big_inc" && tp.Action != ActionTruncateCopy {
			t.Errorf("--full big_inc action = %q, want truncate+copy", tp.Action)
		}
	}
}

func TestBuildDBPlanResumesInterruptedCopies(t *testing.T) {
	cfg := defaultDevSyncConfig(t)
	idCol := ColumnDetail{Column: catalog.Column{Name: "id", TypeName: "text", NotNull: true}, BTreeOrderable: true}
	valCol := ColumnDetail{Column: catalog.Column{Name: "val", TypeName: "integer"}, BTreeOrderable: true}
	updCol := ColumnDetail{Column: catalog.Column{Name: "update_time", TypeName: "timestamp without time zone", NotNull: true}, BTreeOrderable: true}
	pkCon := ConstraintDef{Name: "pk", Type: "p", Def: "PRIMARY KEY (id)"}
	chkCon := ConstraintDef{Name: "val_check", Type: "c", Def: "CHECK (val > 0)"}

	// src has the primary key and a check constraint. The interrupted target table only has what
	// pre-data creates: the columns and the check constraint, no primary key and no index.
	src := func(name string, est int64, cols ...ColumnDetail) TableDetail {
		t := makeTable(name, est, cols, []string{"id"}, []string{"id"})
		t.Constraints = []ConstraintDef{pkCon, chkCon}
		return t
	}
	dst := func(s TableDetail, oid uint32) TableDetail {
		d := s
		d.Table.OID = oid
		d.Table.EstimatedRows = 0
		d.Constraints = []ConstraintDef{chkCon}
		d.LeadingBTree = map[string][]string{}
		return d
	}

	names := []string{"resume_me", "finish_me", "hash_changed", "oid_changed", "extra_con", "col_changed", "unknown_oid", "recent_tbl", "plain_new"}
	var srcTables, dstTables []TableDetail
	progress := map[string]ProgressRecord{}
	for i, name := range names {
		s := src(name, 1000, idCol, valCol, updCol)
		if name == "recent_tbl" {
			s = src(name, 5000000, idCol, valCol, updCol)
			s.LeadingBTree["update_time"] = []string{"idx_recent_update_time"}
		}
		srcTables = append(srcTables, s)
		if name == "plain_new" {
			continue // not on target yet, no progress: created
		}
		d := dst(s, uint32(100+i))
		pr := ProgressRecord{Schema: "public", Name: name, SchemaHash: StructureHash(s), TargetOID: d.Table.OID, NextBlock: 40, RowsCopied: 1234}
		switch name {
		case "finish_me":
			pr.DataDone = true
		case "hash_changed":
			pr.SchemaHash = "an older structure"
		case "oid_changed":
			pr.TargetOID = 999
		case "extra_con":
			d.Constraints = append(d.Constraints, ConstraintDef{Name: "local_only", Type: "u", Def: "UNIQUE (val)"})
		case "col_changed":
			d.Columns = []ColumnDetail{idCol, {Column: catalog.Column{Name: "val", TypeName: "bigint"}, BTreeOrderable: true}, updCol}
		case "unknown_oid":
			pr.TargetOID = 0
		}
		dstTables = append(dstTables, d)
		progress["public."+name] = pr
	}
	// A partly copied table that was removed from source: it has a progress row but no devsync_tables row.
	gone := dst(src("gone_tbl", 10, idCol), 200)
	dstTables = append(dstTables, gone)
	progress["public.gone_tbl"] = ProgressRecord{Schema: "public", Name: "gone_tbl", SchemaHash: "x", TargetOID: 200, NextBlock: 8}

	plan := BuildDBPlan("cdc", cfg, srcTables, dstTables, map[string]TableRecord{}, progress, nil, nil, true, map[string]bool{}, PlanOptions{})
	if plan.FreshTarget || plan.Failed() {
		t.Fatalf("unexpected plan state: fresh=%v problems=%+v", plan.FreshTarget, plan.Problems)
	}
	got := map[string]TablePlan{}
	for _, tp := range plan.Tables {
		got[tp.FullName()] = tp
	}
	want := map[string]Action{
		"public.resume_me":    ActionResume,
		"public.finish_me":    ActionFinish,
		"public.hash_changed": ActionRebuild,
		"public.oid_changed":  ActionRebuild,
		"public.extra_con":    ActionRebuild,
		"public.col_changed":  ActionRebuild,
		"public.unknown_oid":  ActionResume,
		"public.recent_tbl":   ActionRebuild, // only full copies resume
		"public.plain_new":    ActionCreate,
		"public.gone_tbl":     ActionDrop,
	}
	for name, w := range want {
		if a := got[name].Action; a != w {
			t.Errorf("action[%s] = %q, want %q (reason %q)", name, a, w, got[name].Reason)
		}
	}
	if r := got["public.resume_me"].Reason; !strings.Contains(r, "block 40") || !strings.Contains(r, "1,234 rows") {
		t.Errorf("resume reason = %q", r)
	}
	if !got["public.hash_changed"].HasProgress || got["public.plain_new"].HasProgress {
		t.Error("HasProgress must follow the progress rows")
	}

	var buf bytes.Buffer
	PrintPlans(&buf, []*DBPlan{plan}, cfg.MaxRows, true)
	out := buf.String()
	for _, w := range []string{"resume=3", "resume        public.resume_me", "finish        public.finish_me", "drop          public.gone_tbl"} {
		if !strings.Contains(out, w) {
			t.Errorf("PrintPlans output missing %q:\n%s", w, out)
		}
	}

	// --full gives up the progress: the table is built again from scratch.
	full := BuildDBPlan("cdc", cfg, srcTables, dstTables, map[string]TableRecord{}, progress, nil, nil, true, map[string]bool{}, PlanOptions{Full: true})
	for _, tp := range full.Tables {
		if tp.Action == ActionResume || tp.Action == ActionFinish {
			t.Errorf("--full: %s still has action %q", tp.FullName(), tp.Action)
		}
	}

	// A progress row is only honored on an existing target with the table already there.
	fresh := BuildDBPlan("cdc", cfg, srcTables, nil, map[string]TableRecord{}, progress, nil, nil, false, map[string]bool{}, PlanOptions{})
	for _, tp := range fresh.Tables {
		if tp.Action != ActionCreate {
			t.Errorf("fresh target: %s has action %q, want create", tp.FullName(), tp.Action)
		}
	}
}

func TestBuildDBPlanCopiesEmptyNeverSyncedTablesLikeNewOnes(t *testing.T) {
	cfg := defaultDevSyncConfig(t)
	idCol := ColumnDetail{Column: catalog.Column{Name: "id", TypeName: "text", NotNull: true}, BTreeOrderable: true}
	updCol := ColumnDetail{Column: catalog.Column{Name: "update_time", TypeName: "timestamp without time zone", NotNull: true}, BTreeOrderable: true}

	// Every table has the same structure on both sides (no primary key, so nothing is rebuilt).
	names := []string{"empty_no_record", "empty_with_record", "rows_no_record", "empty_large", "empty_index_missing"}
	var srcTables, dstTables []TableDetail
	for i, name := range names {
		est := int64(1000)
		if name == "empty_large" {
			est = 5000000
		}
		s := makeTable(name, est, []ColumnDetail{idCol, updCol}, nil, []string{"update_time"})
		if name == "empty_index_missing" {
			s.Indexes = map[string]string{"idx_x": "CREATE INDEX idx_x ON public.empty_index_missing USING btree (update_time)"}
		}
		srcTables = append(srcTables, s)
		d := makeTable(name, 0, []ColumnDetail{idCol, updCol}, nil, []string{"update_time"})
		d.Table.OID = uint32(300 + i)
		d.Empty = name != "rows_no_record"
		dstTables = append(dstTables, d)
	}
	metas := map[string]TableRecord{
		"public.empty_with_record": {Schema: "public", Name: "empty_with_record", SyncMode: ModeFull},
	}

	plan := BuildDBPlan("cdc", cfg, srcTables, dstTables, metas, nil, nil, nil, true, map[string]bool{}, PlanOptions{})
	got := map[string]TablePlan{}
	for _, tp := range plan.Tables {
		got[tp.FullName()] = tp
	}
	for name, want := range map[string]bool{
		"public.empty_no_record":     true,
		"public.empty_with_record":   false, // synced before: an ordinary refresh
		"public.rows_no_record":      false, // has rows: an ordinary refresh
		"public.empty_large":         false, // size-capped copy of a large table
		"public.empty_index_missing": true,
	} {
		tp := got[name]
		if tp.FillEmpty != want {
			t.Errorf("FillEmpty[%s] = %v, want %v (action %q, reason %q)", name, tp.FillEmpty, want, tp.Action, tp.Reason)
		}
		if want && (tp.Action != ActionTruncateCopy || !strings.Contains(tp.Reason, "empty and was never synced")) {
			t.Errorf("%s: action %q reason %q", name, tp.Action, tp.Reason)
		}
		if want != copiesInChunks(tp, 256<<20) {
			t.Errorf("copiesInChunks(%s) = %v, want %v", name, !want, want)
		}
	}
	if r := got["public.empty_index_missing"].Reason; !strings.Contains(r, "idx_x") {
		t.Errorf("the missing index must stay in the reason: %q", r)
	}

	var buf bytes.Buffer
	PrintPlans(&buf, []*DBPlan{plan}, cfg.MaxRows, true)
	out := buf.String()
	if !strings.Contains(out, "truncate+copy public.empty_no_record") || strings.Contains(out, "public.rows_no_record ") {
		t.Errorf("PrintPlans must list the empty never synced tables (and not the ordinary refreshes):\n%s", out)
	}
}

func TestCopiesInChunks(t *testing.T) {
	for _, tc := range []struct {
		action Action
		mode   string
		fill   bool
		chunk  int64
		want   bool
	}{
		{ActionCreate, ModeFull, false, 256 << 20, true},
		{ActionRebuild, ModeFull, false, 1, true},
		{ActionCreate, ModeFull, false, 0, false},
		{ActionCreate, ModeRecent, false, 256 << 20, false},
		{ActionResume, ModeFull, false, 0, true},
		{ActionTruncateCopy, ModeFull, false, 256 << 20, false},
		{ActionTruncateCopy, ModeFull, true, 256 << 20, true},
		{ActionTruncateCopy, ModeFull, true, 0, false},
		{ActionTruncateCopy, ModeRecent, true, 256 << 20, false},
		{ActionIncremental, ModeRecent, false, 256 << 20, false},
		{ActionFinish, ModeFull, false, 256 << 20, false},
	} {
		if got := copiesInChunks(TablePlan{Action: tc.action, Mode: tc.mode, FillEmpty: tc.fill}, tc.chunk); got != tc.want {
			t.Errorf("copiesInChunks(%s, %s, fill=%v, %d) = %v, want %v", tc.action, tc.mode, tc.fill, tc.chunk, got, tc.want)
		}
	}
}
