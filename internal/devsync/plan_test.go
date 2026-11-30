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

	plan := BuildDBPlan("appdb", cfg, srcTables, nil, map[string]TableRecord{}, nil, nil, false, map[string]bool{}, PlanOptions{})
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

	plan := BuildDBPlan("appdb", cfg, srcTables, dstTables, metas, nil, nil, true, map[string]bool{}, PlanOptions{})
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
	fullPlan := BuildDBPlan("appdb", cfg, srcTables, dstTables, metas, nil, nil, true, map[string]bool{}, PlanOptions{Full: true})
	for _, tp := range fullPlan.Tables {
		if tp.FullName() == "public.big_inc" && tp.Action != ActionTruncateCopy {
			t.Errorf("--full big_inc action = %q, want truncate+copy", tp.Action)
		}
	}
}
