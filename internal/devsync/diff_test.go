package devsync

import (
	"strings"
	"testing"

	"github.com/shinession/gophant/internal/catalog"
)

func sampleTable() TableDetail {
	return TableDetail{
		Table: catalog.Table{
			Schema:      "public",
			Name:        "orders",
			Kind:        catalog.KindTable,
			Persistence: 'p',
		},
		Columns: []ColumnDetail{
			{Column: catalog.Column{Name: "id", TypeName: "bigint", NotNull: true, Identity: 'd'}, BTreeOrderable: true},
			{Column: catalog.Column{Name: "update_time", TypeName: "timestamp with time zone", NotNull: true}, BTreeOrderable: true},
			{Column: catalog.Column{Name: "amount", TypeName: "integer", NotNull: false}, BTreeOrderable: true},
		},
		PKColumns: []string{"id"},
		Constraints: []ConstraintDef{
			{Name: "orders_pkey", Type: "p", Def: "PRIMARY KEY (id)"},
		},
		Indexes: map[string]string{
			"idx_orders_update_time": "CREATE INDEX idx_orders_update_time ON public.orders USING btree (update_time)",
		},
		Triggers: map[string]string{
			"trg_audit": "CREATE TRIGGER trg_audit AFTER INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION audit()",
		},
	}
}

func TestDiffTableIdentical(t *testing.T) {
	a, b := sampleTable(), sampleTable()
	d := DiffTable(a, b)
	if d.StructChanged || d.HasIndexOrTriggerChanges() {
		t.Fatalf("expected no diff, got %+v", d)
	}
	if StructureHash(a) != StructureHash(b) {
		t.Fatal("identical tables must produce the same structure hash")
	}
}

func TestDiffTableStructChanges(t *testing.T) {
	src := sampleTable()
	dst := sampleTable()
	src.Columns[2].TypeName = "bigint"
	src.Columns = append(src.Columns, ColumnDetail{
		Column: catalog.Column{Name: "note", TypeName: "text"},
	})
	src.Constraints = append(src.Constraints, ConstraintDef{Name: "orders_amount_pos", Type: "c", Def: "CHECK ((amount >= 0))"})

	d := DiffTable(src, dst)
	if !d.StructChanged {
		t.Fatal("expected StructChanged = true")
	}
	summary := d.Summary()
	for _, want := range []string{"column type changed: amount", "column added: note", "constraint added: orders_amount_pos"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary %q missing %q", summary, want)
		}
	}
	if StructureHash(src) == StructureHash(dst) {
		t.Error("different structures must produce different hashes")
	}
}

func TestDiffTableIndexAndTriggerOnlyDoesNotRebuild(t *testing.T) {
	src := sampleTable()
	dst := sampleTable()
	src.Indexes["idx_orders_amount"] = "CREATE INDEX idx_orders_amount ON public.orders USING btree (amount)"
	dst.Indexes["idx_old"] = "CREATE INDEX idx_old ON public.orders USING btree (amount)"
	src.Triggers["trg_audit"] = "CREATE TRIGGER trg_audit BEFORE UPDATE ON public.orders FOR EACH ROW EXECUTE FUNCTION audit()"

	d := DiffTable(src, dst)
	if d.StructChanged {
		t.Fatalf("index/trigger-only change must not mark StructChanged: %+v", d)
	}
	if !d.HasIndexOrTriggerChanges() {
		t.Fatal("expected HasIndexOrTriggerChanges = true")
	}
	if len(d.DropIndexes) != 1 || d.DropIndexes[0] != "idx_old" {
		t.Errorf("DropIndexes = %v, want [idx_old]", d.DropIndexes)
	}
	if len(d.AddIndexes) != 1 || d.AddIndexes[0] != "idx_orders_amount" {
		t.Errorf("AddIndexes = %v, want [idx_orders_amount]", d.AddIndexes)
	}
	if len(d.DropTriggers) != 1 || d.DropTriggers[0] != "trg_audit" || len(d.AddTriggers) != 1 || d.AddTriggers[0] != "trg_audit" {
		t.Errorf("modified trigger must be dropped and re-added: drop=%v add=%v", d.DropTriggers, d.AddTriggers)
	}
}

func TestDiffNonTable(t *testing.T) {
	src := &NonTableObjects{
		Schemas: []string{"public", "analytics"},
		Enums: map[string][]string{
			"public.status": {"pending", "review", "paid", "archived"},
			"public.new_t":  {"a", "b"},
		},
		Views: map[string]string{
			"public.v_same": "SELECT 1",
			"public.v_mod":  "SELECT 2",
		},
		MatViews: map[string]string{
			"public.mv_mod": "SELECT count(*) FROM orders",
		},
		Routines: map[string]RoutineSig{
			"public.fn(integer)": {Schema: "public", Name: "fn", IdentityArgs: "integer", Kind: 'f', Def: "CREATE FUNCTION fn(int) ... v2"},
		},
	}
	dst := &NonTableObjects{
		Schemas: []string{"public"},
		Enums: map[string][]string{
			"public.status": {"pending", "paid"},
		},
		Views: map[string]string{
			"public.v_same": "SELECT 1",
			"public.v_mod":  "SELECT 1",
		},
		MatViews: map[string]string{
			"public.mv_mod": "SELECT 1",
		},
		Routines: map[string]RoutineSig{
			"public.fn(integer)": {Schema: "public", Name: "fn", IdentityArgs: "integer", Kind: 'f', Def: "CREATE FUNCTION fn(int) ... v1"},
		},
	}

	diff := DiffNonTable(src, dst)
	if len(diff.MissingSchemas) != 1 || diff.MissingSchemas[0] != "analytics" {
		t.Errorf("MissingSchemas = %v, want [analytics]", diff.MissingSchemas)
	}
	if len(diff.EnumAdditions) != 2 {
		t.Fatalf("EnumAdditions = %+v, want 2", diff.EnumAdditions)
	}
	if diff.EnumAdditions[0].Value != "review" || diff.EnumAdditions[0].Before != "paid" {
		t.Errorf("first enum addition wrong: %+v", diff.EnumAdditions[0])
	}
	if diff.EnumAdditions[1].Value != "archived" || diff.EnumAdditions[1].Before != "" {
		t.Errorf("second enum addition wrong: %+v", diff.EnumAdditions[1])
	}
	if len(diff.DropViews) != 1 || diff.DropViews[0].FullName() != "public.v_mod" {
		t.Errorf("DropViews = %+v", diff.DropViews)
	}
	if len(diff.DropMatViews) != 1 || diff.DropMatViews[0].FullName() != "public.mv_mod" {
		t.Errorf("DropMatViews = %+v", diff.DropMatViews)
	}
	if len(diff.DropRoutines) != 1 || diff.DropRoutines[0].Key() != "public.fn(integer)" {
		t.Errorf("DropRoutines = %+v", diff.DropRoutines)
	}
}
