package applier

import (
	"reflect"
	"strings"
	"testing"

	"github.com/shinession/gophant/internal/cdc"
)

const tbl = `"public"."Defect Counts"`

func TestPlanAddColumnPlain(t *testing.T) {
	// What a legacy client does for every new reject code: ALTER TABLE ... ADD COLUMN "REJECT - 1234" integer.
	p := planAddColumn(tbl, SourceColumn{Name: "REJECT - 1234", Found: true, Type: "integer"})
	if want := `ALTER TABLE "public"."Defect Counts" ADD COLUMN IF NOT EXISTS "REJECT - 1234" integer`; p.Add != want {
		t.Errorf("Add = %s\nwant  %s", p.Add, want)
	}
	if len(p.FollowUps) != 0 || len(p.Warnings) != 0 {
		t.Errorf("a plain column needs nothing else: %+v", p)
	}
}

func TestPlanAddColumnConstantDefault(t *testing.T) {
	// ADD COLUMN qty integer NOT NULL DEFAULT 0: the old rows read 0 on s1 (attmissingval).
	p := planAddColumn(tbl, SourceColumn{Name: "qty", Found: true, Type: "integer", NotNull: true, Default: "0", HasMissing: true, Missing: "'0'"})
	if want := `ALTER TABLE "public"."Defect Counts" ADD COLUMN IF NOT EXISTS "qty" integer DEFAULT '0'`; p.Add != want {
		t.Errorf("Add = %s\nwant  %s", p.Add, want)
	}
	alter := "ALTER TABLE " + tbl + ` ALTER COLUMN "qty"`
	want := []columnChange{
		{SQL: alter + " SET DEFAULT 0", OnFail: alter + " DROP DEFAULT", What: "the default 0"},
		{SQL: alter + " SET NOT NULL", What: "NOT NULL"},
	}
	if !reflect.DeepEqual(p.FollowUps, want) {
		t.Errorf("FollowUps = %+v\nwant        %+v", p.FollowUps, want)
	}
	if len(p.Warnings) != 0 {
		t.Errorf("Warnings = %v, want none: the old rows get the value of s1", p.Warnings)
	}
}

func TestPlanAddColumnMissingValueWithoutCurrentDefault(t *testing.T) {
	// ADD COLUMN c text DEFAULT 'x', then ALTER COLUMN c DROP DEFAULT on s1: the old rows still read
	// 'x', new rows get NULL.
	p := planAddColumn(tbl, SourceColumn{Name: "c", Found: true, Type: "text", HasMissing: true, Missing: "'x'"})
	if !strings.HasSuffix(p.Add, ` "c" text DEFAULT 'x'`) {
		t.Errorf("Add = %s", p.Add)
	}
	if len(p.FollowUps) != 1 || p.FollowUps[0].SQL != "ALTER TABLE "+tbl+` ALTER COLUMN "c" DROP DEFAULT` {
		t.Errorf("FollowUps = %+v, want the DROP DEFAULT", p.FollowUps)
	}
}

func TestPlanAddColumnVolatileDefault(t *testing.T) {
	// ADD COLUMN at timestamptz DEFAULT now(): s1 rewrote the table, there is no missing value.
	p := planAddColumn(tbl, SourceColumn{Name: "at", Found: true, Type: "timestamp with time zone", Default: "now()"})
	if strings.Contains(p.Add, "DEFAULT") {
		t.Errorf("Add = %s: a volatile default must not fill the old rows of s3 with values of its own", p.Add)
	}
	if len(p.FollowUps) != 1 || !strings.HasSuffix(p.FollowUps[0].SQL, `ALTER COLUMN "at" SET DEFAULT now()`) || p.FollowUps[0].OnFail != "" {
		t.Errorf("FollowUps = %+v", p.FollowUps)
	}
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "hold NULL on s3") {
		t.Errorf("Warnings = %v", p.Warnings)
	}
}

func TestPlanAddColumnUnreadableMissingValue(t *testing.T) {
	p := planAddColumn(tbl, SourceColumn{Name: "m", Found: true, Type: "integer[]", HasMissing: true, Default: "'{1}'::integer[]"})
	if strings.Contains(p.Add, "DEFAULT") {
		t.Errorf("Add = %s", p.Add)
	}
	if len(p.FollowUps) != 1 || p.FollowUps[0].OnFail != "" {
		t.Errorf("FollowUps = %+v", p.FollowUps)
	}
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "could not be read") {
		t.Errorf("Warnings = %v", p.Warnings)
	}
}

func TestPlanAddColumnCollation(t *testing.T) {
	p := planAddColumn(tbl, SourceColumn{Name: "n", Found: true, Type: "character varying(20)", Collation: `"pg_catalog"."C"`})
	if want := `ALTER TABLE "public"."Defect Counts" ADD COLUMN IF NOT EXISTS "n" character varying(20) COLLATE "pg_catalog"."C"`; p.Add != want {
		t.Errorf("Add = %s\nwant  %s", p.Add, want)
	}
}

func TestPlanAddColumnIdentityAndGenerated(t *testing.T) {
	for _, c := range []SourceColumn{
		{Name: "id2", Found: true, Type: "bigint", NotNull: true, HasMissing: true, Missing: "'1'", Identity: "a"},
		{Name: "g", Found: true, Type: "integer", Generated: "s", HasMissing: true, Missing: "'1'"},
	} {
		p := planAddColumn(tbl, c)
		if want := "ALTER TABLE " + tbl + ` ADD COLUMN IF NOT EXISTS "` + c.Name + `" ` + c.Type; p.Add != want {
			t.Errorf("Add = %s\nwant  %s", p.Add, want)
		}
		if len(p.FollowUps) != 0 {
			t.Errorf("%s: FollowUps = %+v, want none", c.Name, p.FollowUps)
		}
		if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "plain column") {
			t.Errorf("%s: Warnings = %v", c.Name, p.Warnings)
		}
	}
}

func TestPlanAddColumnNotFoundOnSource(t *testing.T) {
	p := planAddColumn(tbl, SourceColumn{Name: "gone", Type: "character varying", NotNull: true, Default: "'x'"})
	if want := "ALTER TABLE " + tbl + ` ADD COLUMN IF NOT EXISTS "gone" character varying`; p.Add != want {
		t.Errorf("Add = %s\nwant  %s", p.Add, want)
	}
	if len(p.FollowUps) != 0 || len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "no longer has this column") {
		t.Errorf("plan = %+v", p)
	}
}

func TestPlanAddColumnQuotesTheName(t *testing.T) {
	p := planAddColumn(`"s"."t"`, SourceColumn{Name: `a"b; DROP TABLE x`, Found: true, Type: "text"})
	if want := `ALTER TABLE "s"."t" ADD COLUMN IF NOT EXISTS "a""b; DROP TABLE x" text`; p.Add != want {
		t.Errorf("Add = %s\nwant  %s", p.Add, want)
	}
}

func TestMissingAndUnpublishedColumns(t *testing.T) {
	rel := &cdc.Relation{Schema: "public", Name: "t", Columns: []cdc.RelColumn{{Name: "id", Key: true}, {Name: "a"}, {Name: "REJECT - 1234"}, {Name: "z"}}}
	tm := &TableMeta{Columns: map[string]ColumnMeta{"id": {}, "a": {}, "total": {Generated: true}}}
	if got, want := missingColumns(rel, tm), []int{2, 3}; !reflect.DeepEqual(got, want) {
		t.Errorf("missingColumns = %v, want %v", got, want)
	}
	if got := unpublishedColumns(rel, tm); len(got) != 0 {
		t.Errorf("unpublishedColumns = %v, want none: generated columns are never published", got)
	}
	tm.Columns["old_b"] = ColumnMeta{}
	tm.Columns["old_a"] = ColumnMeta{}
	if got, want := unpublishedColumns(rel, tm), []string{"old_a", "old_b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("unpublishedColumns = %v, want %v", got, want)
	}
	full := &TableMeta{Columns: map[string]ColumnMeta{"id": {}, "a": {}, "REJECT - 1234": {}, "z": {}}}
	if got := missingColumns(rel, full); got != nil {
		t.Errorf("missingColumns = %v, want nil", got)
	}
}

func TestDriftError(t *testing.T) {
	rel := &cdc.Relation{Schema: "public", Name: "t", Columns: []cdc.RelColumn{{Name: "id"}, {Name: "b"}}}
	err := driftError(rel, []int{1}, nil)
	if want := `schema drift: column(s) "b" of public.t exist on s1 but not on s3`; err.Error() != want {
		t.Errorf("error = %s\nwant    %s", err, want)
	}
	err = driftError(rel, []int{1}, []string{"a"})
	for _, part := range []string{`column(s) "b" of public.t exist on s1 but not on s3`, `s3 has column(s) "a" that s1 does not publish`, "renamed"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("error %q lacks %q", err, part)
		}
	}
}

func TestSameValue(t *testing.T) {
	s := func(v string) *string { return &v }
	for _, c := range []struct {
		in   []*string
		want string
	}{
		{nil, ""},
		{[]*string{s("'7'")}, "'7'"},
		{[]*string{s("'7'"), s("'7'"), s("'7'")}, "'7'"},
		{[]*string{s("'7'"), s("'8'")}, ""},
		{[]*string{s("'7'"), nil}, ""},
		{[]*string{nil, s("'7'")}, ""},
	} {
		if got := sameValue(c.in); got != c.want {
			t.Errorf("sameValue(%d values) = %q, want %q", len(c.in), got, c.want)
		}
	}
}
