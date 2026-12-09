package devsync

import (
	"strings"
	"testing"

	"github.com/shinession/gophant/internal/catalog"
)

func TestCopyAndUpsertSQL(t *testing.T) {
	tbl := TableDetail{
		Table: catalog.Table{
			Schema:     "public",
			Name:       "events",
			CopyFormat: catalog.FormatBinary,
			Columns: []catalog.Column{
				{Name: "id", TypeName: "bigint", NotNull: true, Identity: 'a'},
				{Name: "update_time", TypeName: "timestamp with time zone", NotNull: false},
				{Name: "payload", TypeName: "text"},
				{Name: "computed", TypeName: "text", Generated: 's'},
			},
		},
		Columns: []ColumnDetail{
			{Column: catalog.Column{Name: "id", TypeName: "bigint", NotNull: true, Identity: 'a'}, BTreeOrderable: true},
			{Column: catalog.Column{Name: "update_time", TypeName: "timestamp with time zone", NotNull: false}, BTreeOrderable: true},
			{Column: catalog.Column{Name: "payload", TypeName: "text"}, BTreeOrderable: true},
			{Column: catalog.Column{Name: "computed", TypeName: "text", Generated: 's'}},
		},
		PKColumns: []string{"id"},
	}

	tp := TablePlan{
		Source:       tbl,
		Mode:         ModeRecent,
		MaxRows:      1000000,
		OrderColumn:  "update_time",
		OrderColType: "timestamp with time zone",
		OrderNotNull: false,
	}

	outRecent, inRecent := copyRecentSQL(tp)
	if !strings.Contains(outRecent, `WHERE "update_time" IS NOT NULL ORDER BY "update_time" DESC LIMIT 1000000`) {
		t.Errorf("copyRecentSQL out = %s", outRecent)
	}
	if strings.Contains(outRecent, "computed") || strings.Contains(inRecent, "computed") {
		t.Errorf("generated column must be excluded: out=%s in=%s", outRecent, inRecent)
	}

	// NOT NULL order column omits IS NOT NULL filter.
	tp.OrderNotNull = true
	outRecentNN, _ := copyRecentSQL(tp)
	if strings.Contains(outRecentNN, "IS NOT NULL") {
		t.Errorf("NOT NULL order column should not add IS NOT NULL: %s", outRecentNN)
	}

	// Upsert with GENERATED ALWAYS AS IDENTITY includes OVERRIDING SYSTEM VALUE and omits generated col.
	up := upsertSQL(tp, stageTableName)
	for _, want := range []string{
		`INSERT INTO "public"."events" ("id", "update_time", "payload") OVERRIDING SYSTEM VALUE`,
		`ON CONFLICT ("id") DO UPDATE SET "update_time" = EXCLUDED."update_time", "payload" = EXCLUDED."payload"`,
	} {
		if !strings.Contains(up, want) {
			t.Errorf("upsertSQL missing %q:\n%s", want, up)
		}
	}

	// All-PK table uses DO NOTHING.
	allPK := tp
	allPK.Source.PKColumns = []string{"id", "update_time", "payload"}
	if got := upsertSQL(allPK, stageTableName); !strings.Contains(got, "DO NOTHING") {
		t.Errorf("all-PK table upsert must use DO NOTHING: %s", got)
	}
}

func TestPruneSQL(t *testing.T) {
	// Case 1: single tie-break PK, nullable order column.
	tp := TablePlan{
		Source: TableDetail{
			Table: catalog.Table{Schema: "public", Name: "events"},
			Columns: []ColumnDetail{
				{Column: catalog.Column{Name: "id", TypeName: "bigint", NotNull: true}},
				{Column: catalog.Column{Name: "update_time", TypeName: "timestamp with time zone"}},
			},
			PKColumns: []string{"id"},
		},
		MaxRows:      1000000,
		OrderColumn:  "update_time",
		OrderColType: "timestamp with time zone",
		OrderNotNull: false,
	}
	cutoff := pruneCutoffSQL(tp)
	if !strings.Contains(cutoff, `SELECT "update_time"::text, "id"::text FROM "public"."events" WHERE "update_time" IS NOT NULL ORDER BY "update_time" DESC, "id" DESC OFFSET $1 LIMIT 1`) {
		t.Errorf("pruneCutoffSQL = %s", cutoff)
	}
	del := pruneDeleteSQL(tp)
	if !strings.Contains(del, `("update_time" < $1::timestamp with time zone OR ("update_time" = $1::timestamp with time zone AND "id" < $2::bigint)) OR "update_time" IS NULL`) {
		t.Errorf("pruneDeleteSQL = %s", del)
	}

	// Case 2: order column IS the sole PK (NOT NULL).
	tpPK := tp
	tpPK.OrderColumn = "id"
	tpPK.OrderColType = "bigint"
	tpPK.OrderNotNull = true
	if got := pruneDeleteSQL(tpPK); got != `DELETE FROM "public"."events" WHERE "id" < $1::bigint` {
		t.Errorf("sole-PK pruneDeleteSQL = %s", got)
	}

	// Case 3: composite PK tie-breaker.
	tpComp := tp
	tpComp.OrderNotNull = true
	tpComp.Source.Columns = append(tpComp.Source.Columns, ColumnDetail{Column: catalog.Column{Name: "tenant_id", TypeName: "integer"}})
	tpComp.Source.PKColumns = []string{"tenant_id", "id"}
	if got := pruneDeleteSQL(tpComp); !strings.Contains(got, `("tenant_id", "id") < ($2::integer, $3::bigint)`) {
		t.Errorf("composite-PK pruneDeleteSQL = %s", got)
	}
}

func TestAlterEnumAndDropRoutineSQL(t *testing.T) {
	got := alterEnumSQL(EnumAddition{Schema: "public", Type: "st", Value: "it's_new", Before: "done"})
	want := `ALTER TYPE "public"."st" ADD VALUE IF NOT EXISTS 'it''s_new' BEFORE 'done'`
	if got != want {
		t.Errorf("alterEnumSQL = %q, want %q", got, want)
	}
	fn := dropRoutineSQL(RoutineSig{Schema: "public", Name: "f", IdentityArgs: "integer, text", Kind: 'f'})
	if fn != `DROP FUNCTION IF EXISTS "public"."f"(integer, text) CASCADE` {
		t.Errorf("dropRoutineSQL(f) = %q", fn)
	}
	pr := dropRoutineSQL(RoutineSig{Schema: "public", Name: "p", IdentityArgs: "", Kind: 'p'})
	if pr != `DROP PROCEDURE IF EXISTS "public"."p"() CASCADE` {
		t.Errorf("dropRoutineSQL(p) = %q", pr)
	}
}

func TestChunkAndDuplicateKeySQL(t *testing.T) {
	tbl := TableDetail{
		Table: catalog.Table{
			Schema:     "public",
			Name:       "qldt",
			CopyFormat: catalog.FormatText,
			Columns: []catalog.Column{
				{Name: "uid", TypeName: "text", NotNull: true},
				{Name: "line", TypeName: "character(17)", NotNull: true},
				{Name: "val", TypeName: "real"},
				{Name: "computed", TypeName: "text", Generated: 's'},
			},
		},
		Columns: []ColumnDetail{
			{Column: catalog.Column{Name: "uid", TypeName: "text", NotNull: true}},
			{Column: catalog.Column{Name: "line", TypeName: "character(17)", NotNull: true}},
			{Column: catalog.Column{Name: "val", TypeName: "real"}},
			{Column: catalog.Column{Name: "computed", TypeName: "text", Generated: 's'}},
		},
		PKColumns: []string{"line", "uid"},
	}

	out, in := copyBlocksSQL(tbl.Table, 1024, 2048)
	if out != `COPY (SELECT "uid", "line", "val" FROM ONLY "public"."qldt" WHERE ctid >= '(1024,0)'::tid AND ctid < '(2048,0)'::tid) TO STDOUT (FORMAT TEXT)` {
		t.Errorf("copyBlocksSQL out = %s", out)
	}
	if in != `COPY "public"."qldt" ("uid", "line", "val") FROM STDIN (FORMAT TEXT)` {
		t.Errorf("copyBlocksSQL in = %s", in)
	}
	if last, _ := copyBlocksSQL(tbl.Table, 4096, -1); !strings.HasSuffix(last, `WHERE ctid >= '(4096,0)'::tid) TO STDOUT (FORMAT TEXT)`) {
		t.Errorf("open-ended copyBlocksSQL = %s", last)
	}

	pk := pkColumnDetails(tbl)
	if len(pk) != 2 || pk[0].Name != "line" || pk[1].Name != "uid" {
		t.Fatalf("pkColumnDetails = %+v, want line, uid in key order", pk)
	}
	if got := duplicateKeysSQL(tbl.Table, pk); got != `SELECT "line"::text, "uid"::text FROM ONLY "public"."qldt" GROUP BY "line", "uid" HAVING count(*) > 1` {
		t.Errorf("duplicateKeysSQL = %s", got)
	}

	keys := [][]string{{"L1", "a'b"}, {"L2", `c\d`}}
	del, args := deleteKeysSQL(tbl.Table, pk, keys)
	if del != `DELETE FROM ONLY "public"."qldt" WHERE ("line", "uid") IN (SELECT k.c1::character(17), k.c2::text FROM unnest($1::text[], $2::text[]) AS k(c1, c2))` {
		t.Errorf("deleteKeysSQL = %s", del)
	}
	if len(args) != 2 || strings.Join(args[0].([]string), ",") != "L1,L2" || strings.Join(args[1].([]string), ",") != `a'b,c\d` {
		t.Errorf("deleteKeysSQL args = %#v", args)
	}

	kout, kin := copyKeysSQL(tbl.Table, pk, keys)
	wantOut := `COPY (SELECT "uid", "line", "val" FROM ONLY "public"."qldt" WHERE ("line", "uid") IN (VALUES ('L1'::character(17), 'a''b'::text), ('L2'::character(17), 'c\d'::text))) TO STDOUT (FORMAT TEXT)`
	if kout != wantOut {
		t.Errorf("copyKeysSQL out =\n%s\nwant\n%s", kout, wantOut)
	}
	if kin != in {
		t.Errorf("copyKeysSQL in = %s, want %s", kin, in)
	}
}
