package applier

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shinession/gophant/internal/cdc"
	"github.com/shinession/gophant/internal/config"
	"github.com/shinession/gophant/internal/meta"
	"github.com/shinession/gophant/internal/pg"
)

// These tests replay hand-built transactions against a real server. They need GOPHANT_TEST_PG, the
// connection string of a throwaway PostgreSQL 12 or later whose role is a superuser; they create
// the databases gophant_it_s1 (playing s1) and gophant_it_s3 (playing s3) there and drop them at the
// end. Without it they are skipped.
const envTestPG = "GOPHANT_TEST_PG"

type pgEnv struct {
	ctx   context.Context
	s1    *pgxpool.Pool
	s3    *pgx.Conn
	s3DSN string
	lsn   uint64
}

func newPGEnv(t *testing.T) *pgEnv {
	t.Helper()
	dsn := os.Getenv(envTestPG)
	if dsn == "" {
		t.Skip(envTestPG + " is not set")
	}
	ctx := context.Background()
	admin, err := pg.Connect(ctx, dsn, "gophant-test")
	if err != nil {
		t.Fatal(err)
	}
	dbs := []string{"gophant_it_s1", "gophant_it_s3"}
	drop := func() {
		for _, db := range dbs {
			if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db+" WITH (FORCE)"); err != nil {
				t.Errorf("drop %s: %v", db, err)
			}
		}
	}
	drop()
	for _, db := range dbs {
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+db); err != nil {
			t.Fatal(err)
		}
	}
	e := &pgEnv{ctx: ctx}
	s1DSN, err := pg.WithDatabase(dsn, dbs[0])
	if err != nil {
		t.Fatal(err)
	}
	if e.s3DSN, err = pg.WithDatabase(dsn, dbs[1]); err != nil {
		t.Fatal(err)
	}
	if e.s1, err = pg.NewPool(ctx, s1DSN, "gophant-test", 2); err != nil {
		t.Fatal(err)
	}
	if e.s3, err = pg.Connect(ctx, e.s3DSN, "gophant-test"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		e.s1.Close()
		_ = e.s3.Close(ctx)
		drop()
		_ = admin.Close(ctx)
	})
	store := meta.NewStore("gophant_meta")
	if err := store.Ensure(ctx, e.s3); err != nil {
		t.Fatal(err)
	}
	if err := store.InitState(ctx, e.s3, "slot", "pub"); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *pgEnv) exec(t *testing.T, on string, sqls ...string) {
	t.Helper()
	for _, sql := range sqls {
		var err error
		if on == "s1" {
			_, err = e.s1.Exec(e.ctx, sql)
		} else {
			_, err = e.s3.Exec(e.ctx, sql)
		}
		if err != nil {
			t.Fatalf("%s: %s: %v", on, sql, err)
		}
	}
}

// rows returns the rows of a table on s3 as text, sorted.
func (e *pgEnv) rows(t *testing.T, table string) string {
	t.Helper()
	var s *string
	if err := e.s3.QueryRow(e.ctx, "SELECT string_agg(r::text, ' ' ORDER BY r::text) FROM "+table+" r").Scan(&s); err != nil {
		t.Fatal(err)
	}
	if s == nil {
		return ""
	}
	return *s
}

// column returns the type, NOT NULL and default of a column on s3; "" when it does not exist.
func (e *pgEnv) column(t *testing.T, table, col string) string {
	t.Helper()
	var def string
	err := e.s3.QueryRow(e.ctx, `SELECT format_type(a.atttypid, a.atttypmod) || CASE WHEN a.attnotnull THEN ' NOT NULL' ELSE '' END ||
       COALESCE(' DEFAULT ' || pg_get_expr(d.adbin, d.adrelid), '')
FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
WHERE a.attrelid = $1::regclass AND a.attname = $2 AND NOT a.attisdropped`, table, col).Scan(&def)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return def
}

func (e *pgEnv) applier(t *testing.T, src SourceCatalog, logs *bytes.Buffer) (*Applier, *cdc.Progress) {
	t.Helper()
	cfg := &config.Config{
		Target: config.Target{DSN: e.s3DSN, MetaSchema: "gophant_meta"},
		CDC:    config.CDC{BatchMaxTxns: 100, BatchMaxDelay: config.Duration(20 * time.Millisecond)},
	}
	progress := &cdc.Progress{}
	a, err := New(cfg, src, progress, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return a, progress
}

func (e *pgEnv) tx(t *testing.T, changes ...cdc.Change) *cdc.Tx {
	t.Helper()
	buf := cdc.NewChangeBuffer(1<<20, t.TempDir())
	for _, c := range changes {
		if err := buf.Add(c); err != nil {
			t.Fatal(err)
		}
	}
	e.lsn += 0x1000
	return &cdc.Tx{CommitLSN: pglogrepl.LSN(e.lsn), EndLSN: pglogrepl.LSN(e.lsn + 0x10), Changes: buf}
}

// apply replays the changes as one transaction with a fresh applier and returns its error and log.
func (e *pgEnv) apply(t *testing.T, src SourceCatalog, changes ...cdc.Change) (error, string) {
	t.Helper()
	var logs bytes.Buffer
	a, _ := e.applier(t, src, &logs)
	events := make(chan cdc.Event, 1)
	events <- cdc.Event{Tx: e.tx(t, changes...)}
	close(events)
	err := a.Run(e.ctx, events)
	return err, logs.String()
}

func relOf(name string, identity byte, cols ...string) *cdc.Relation {
	rel := &cdc.Relation{ID: 1, Schema: "public", Name: name, ReplicaIdentity: identity}
	for _, c := range cols {
		key := strings.HasPrefix(c, "*")
		rel.Columns = append(rel.Columns, cdc.RelColumn{Name: strings.TrimPrefix(c, "*"), Key: key, TypeOID: 25})
	}
	return rel
}

func tup(vals ...string) cdc.Tuple {
	t := make(cdc.Tuple, len(vals))
	for i, v := range vals {
		if v == "NULL" {
			t[i] = null()
		} else {
			t[i] = txt(v)
		}
	}
	return t
}

func ins(rel *cdc.Relation, vals ...string) cdc.Change {
	return cdc.Change{Op: cdc.OpInsert, Rel: rel, New: tup(vals...)}
}

func TestPGAddColumnPlain(t *testing.T) {
	e := newPGEnv(t)
	// What a legacy client does for every new reject code: one more column, no default.
	e.exec(t, "s1", `CREATE TABLE t1 (id integer PRIMARY KEY, lot text)`, `ALTER TABLE t1 ADD COLUMN "REJECT - 1234" integer`)
	e.exec(t, "s3", `CREATE TABLE t1 (id integer PRIMARY KEY, lot text)`, `INSERT INTO t1 VALUES (1, 'a')`)
	rel := relOf("t1", 'd', "*id", "lot", "REJECT - 1234")
	// The UPDATE comes first: every kind of change has to add the column.
	err, logs := e.apply(t, e.s1,
		cdc.Change{Op: cdc.OpUpdate, Rel: rel, New: tup("1", "a", "9")},
		ins(rel, "2", "b", "5"))
	if err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
	if got := e.column(t, "t1", "REJECT - 1234"); got != "integer" {
		t.Errorf("column on s3 = %q, want integer", got)
	}
	if got, want := e.rows(t, "t1"), "(1,a,9) (2,b,5)"; got != want {
		t.Errorf("rows = %s, want %s", got, want)
	}
	if !strings.Contains(logs, "adding a column on s3") || strings.Contains(logs, "level=WARN") {
		t.Errorf("log:\n%s", logs)
	}
}

func TestPGAddColumnOldRowsReadTheValueOfS1(t *testing.T) {
	e := newPGEnv(t)
	// Without a primary key the full old row locates a row, the new column included: the old rows of
	// s3 must hold the value they read on s1, or the UPDATE and DELETE find nothing.
	e.exec(t, "s1", `CREATE TABLE t2 (lot text, a integer)`, `ALTER TABLE t2 REPLICA IDENTITY FULL`,
		`INSERT INTO t2 VALUES ('x', 1), ('y', 2)`, `ALTER TABLE t2 ADD COLUMN qty integer NOT NULL DEFAULT 0`)
	e.exec(t, "s3", `CREATE TABLE t2 (lot text, a integer)`, `INSERT INTO t2 VALUES ('x', 1), ('y', 2)`)
	rel := relOf("t2", 'f', "*lot", "*a", "*qty")
	err, logs := e.apply(t, e.s1,
		cdc.Change{Op: cdc.OpDelete, Rel: rel, Old: tup("x", "1", "0"), OldKind: cdc.OldFull},
		cdc.Change{Op: cdc.OpUpdate, Rel: rel, Old: tup("y", "2", "0"), OldKind: cdc.OldFull, New: tup("y", "2", "5")},
		ins(rel, "z", "3", "4"))
	if err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
	if got, want := e.rows(t, "t2"), "(y,2,5) (z,3,4)"; got != want {
		t.Errorf("rows = %s, want %s\n%s", got, want, logs)
	}
	if got, want := e.column(t, "t2", "qty"), "integer NOT NULL DEFAULT 0"; got != want {
		t.Errorf("column on s3 = %q, want %q", got, want)
	}
	if strings.Contains(logs, "level=WARN") {
		t.Errorf("unexpected warning:\n%s", logs)
	}
}

func TestPGAddColumnPartitionedRoot(t *testing.T) {
	e := newPGEnv(t)
	// The value of the old rows is stored in the partitions, not in the root.
	for _, on := range []string{"s1", "s3"} {
		e.exec(t, on, `CREATE TABLE tp (id integer, k integer, PRIMARY KEY (id, k)) PARTITION BY RANGE (k)`,
			`CREATE TABLE tp_1 PARTITION OF tp FOR VALUES FROM (0) TO (10)`,
			`CREATE TABLE tp_2 PARTITION OF tp FOR VALUES FROM (10) TO (20)`,
			`INSERT INTO tp VALUES (1, 1), (2, 15)`)
	}
	e.exec(t, "s1", `ALTER TABLE tp ADD COLUMN w integer DEFAULT 7`)
	err, logs := e.apply(t, e.s1, ins(relOf("tp", 'd', "*id", "*k", "w"), "3", "5", "8"))
	if err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
	if got, want := e.rows(t, "tp"), "(1,1,7) (2,15,7) (3,5,8)"; got != want {
		t.Errorf("rows = %s, want %s\n%s", got, want, logs)
	}
	if got, want := e.column(t, "tp", "w"), "integer DEFAULT 7"; got != want {
		t.Errorf("column on s3 = %q, want %q", got, want)
	}
}

func TestPGAddColumnKeepsTheOrderOfTheBatch(t *testing.T) {
	e := newPGEnv(t)
	// s1: ADD COLUMN c DEFAULT 'old', then SET DEFAULT 'new'. A row written before the column was
	// added reads 'old' on s1, so on s3 it must not be inserted after the default became 'new'.
	e.exec(t, "s1", `CREATE TABLE t8 (id integer PRIMARY KEY, a text)`, `INSERT INTO t8 VALUES (1, 'a'), (2, 'b')`,
		`ALTER TABLE t8 ADD COLUMN c text DEFAULT 'old'`, `ALTER TABLE t8 ALTER COLUMN c SET DEFAULT 'new'`)
	e.exec(t, "s3", `CREATE TABLE t8 (id integer PRIMARY KEY, a text)`, `INSERT INTO t8 VALUES (1, 'a')`)
	before := relOf("t8", 'd', "*id", "a")
	after := relOf("t8", 'd', "*id", "a", "c")
	err, logs := e.apply(t, e.s1, ins(before, "2", "b"), ins(after, "3", "c", "x"))
	if err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
	if got, want := e.rows(t, "t8"), "(1,a,old) (2,b,old) (3,c,x)"; got != want {
		t.Errorf("rows = %s, want %s", got, want)
	}
	if got, want := e.column(t, "t8", "c"), "text DEFAULT 'new'::text"; got != want {
		t.Errorf("column on s3 = %q, want %q", got, want)
	}
}

func TestPGAddColumnWithGeneratedColumn(t *testing.T) {
	e := newPGEnv(t)
	// A generated column is never published; it must not be taken for a renamed column.
	for _, on := range []string{"s1", "s3"} {
		e.exec(t, on, `CREATE TABLE tg (id integer PRIMARY KEY, a integer, g integer GENERATED ALWAYS AS (a * 2) STORED)`)
	}
	e.exec(t, "s1", `ALTER TABLE tg ADD COLUMN b text`)
	err, logs := e.apply(t, e.s1, ins(relOf("tg", 'd', "*id", "a", "b"), "1", "2", "bee"))
	if err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
	if got, want := e.rows(t, "tg"), "(1,2,4,bee)"; got != want {
		t.Errorf("rows = %s, want %s", got, want)
	}
}

func TestPGAddColumnRefusesARename(t *testing.T) {
	e := newPGEnv(t)
	e.exec(t, "s1", `CREATE TABLE tr (id integer PRIMARY KEY, a2 text)`)
	e.exec(t, "s3", `CREATE TABLE tr (id integer PRIMARY KEY, a text)`)
	err, _ := e.apply(t, e.s1, ins(relOf("tr", 'd', "*id", "a2"), "1", "x"))
	if err == nil || !strings.Contains(err.Error(), `"a2"`) || !strings.Contains(err.Error(), `"a"`) || !strings.Contains(err.Error(), "renamed") {
		t.Fatalf("error = %v, want the rename refusal", err)
	}
	if pg.IsRetryable(err) {
		t.Errorf("a rename must stop the stream, not be retried")
	}
	if got := e.column(t, "tr", "a2"); got != "" {
		t.Errorf("column a2 was added on s3: %s", got)
	}
	var applied *string
	if err := e.s3.QueryRow(e.ctx, "SELECT applied_lsn::text FROM gophant_meta.sync_state").Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != nil {
		t.Errorf("applied_lsn moved to %s", *applied)
	}
}

func TestPGAddColumnWithoutSource(t *testing.T) {
	e := newPGEnv(t)
	e.exec(t, "s1", `CREATE TABLE t1 (id integer PRIMARY KEY, b text)`)
	e.exec(t, "s3", `CREATE TABLE t1 (id integer PRIMARY KEY)`)
	err, _ := e.apply(t, nil, ins(relOf("t1", 'd', "*id", "b"), "1", "x"))
	if err == nil || !strings.Contains(err.Error(), `schema drift: column(s) "b" of public.t1 exist on s1 but not on s3`) {
		t.Fatalf("error = %v", err)
	}
	if got := e.column(t, "t1", "b"); got != "" {
		t.Errorf("column b was added: %s", got)
	}
}

func TestPGAddColumnAddedOnS3ByHand(t *testing.T) {
	e := newPGEnv(t)
	// The applier has read the table before the column was added on s3 by hand: it must read the
	// table again and leave that column alone.
	e.exec(t, "s1", `CREATE TABLE t1 (id integer PRIMARY KEY, a text)`)
	e.exec(t, "s3", `CREATE TABLE t1 (id integer PRIMARY KEY, a text)`)
	var logs bytes.Buffer
	a, progress := e.applier(t, e.s1, &logs)
	events := make(chan cdc.Event)
	done := make(chan error, 1)
	go func() { done <- a.Run(e.ctx, events) }()

	first := e.tx(t, ins(relOf("t1", 'd', "*id", "a"), "1", "a"))
	events <- cdc.Event{Tx: first}
	for deadline := time.Now().Add(10 * time.Second); progress.Flushed() < first.EndLSN; {
		if time.Now().After(deadline) {
			t.Fatal("the first transaction was not applied")
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.exec(t, "s3", `ALTER TABLE t1 ADD COLUMN extra text DEFAULT 'by hand'`)
	e.exec(t, "s1", `ALTER TABLE t1 ADD COLUMN extra varchar(3) NOT NULL DEFAULT 'abc'`)
	events <- cdc.Event{Tx: e.tx(t, ins(relOf("t1", 'd', "*id", "a", "extra"), "2", "b", "xyz"))}
	close(events)
	if err := <-done; err != nil {
		t.Fatalf("%v\n%s", err, logs.String())
	}
	if strings.Contains(logs.String(), "adding a column") {
		t.Errorf("the column was added again:\n%s", logs.String())
	}
	if got, want := e.column(t, "t1", "extra"), "text DEFAULT 'by hand'::text"; got != want {
		t.Errorf("column on s3 = %q, want %q (left as it was made)", got, want)
	}
	if got, want := e.rows(t, "t1"), `(1,a,"by hand") (2,b,xyz)`; got != want {
		t.Errorf("rows = %s, want %s", got, want)
	}
}

func TestPGAddColumnLockTimeoutIsRetried(t *testing.T) {
	e := newPGEnv(t)
	old := addColumnLockTimeout
	addColumnLockTimeout = "200ms"
	t.Cleanup(func() { addColumnLockTimeout = old })

	e.exec(t, "s1", `CREATE TABLE tl (id integer PRIMARY KEY)`, `ALTER TABLE tl ADD COLUMN b text`)
	e.exec(t, "s3", `CREATE TABLE tl (id integer PRIMARY KEY)`)
	reader, err := pg.Connect(e.ctx, e.s3DSN, "gophant-test-reader")
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close(e.ctx)
	lock, err := reader.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock.Exec(e.ctx, "LOCK TABLE tl IN ACCESS SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	rel := relOf("tl", 'd', "*id", "b")
	err, _ = e.apply(t, e.s1, ins(rel, "1", "x"))
	if err == nil || pg.SQLState(err) != "55P03" || !pg.IsRetryable(err) {
		t.Fatalf("error = %v, want a retryable lock timeout", err)
	}
	if err := lock.Rollback(e.ctx); err != nil {
		t.Fatal(err)
	}

	// The retry of sync replays the same transaction. The lock timeout only covers ADD COLUMN: an
	// INSERT later in the batch that waits longer for another transaction (here one that inserted the
	// same key and rolls back after 600 ms) must not fail.
	e.exec(t, "s3", `CREATE TABLE tw (id integer PRIMARY KEY)`)
	other, err := reader.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(e.ctx, "INSERT INTO tw VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(600 * time.Millisecond)
		released <- other.Rollback(e.ctx)
	}()
	err, logs := e.apply(t, e.s1, ins(rel, "1", "x"), ins(relOf("tw", 'd', "*id"), "1"))
	if rbErr := <-released; rbErr != nil {
		t.Fatal(rbErr)
	}
	if err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
	if got, want := e.rows(t, "tl"), "(1,x)"; got != want {
		t.Errorf("rows = %s, want %s", got, want)
	}
	if got, want := e.rows(t, "tw"), "(1)"; got != want {
		t.Errorf("rows = %s, want %s", got, want)
	}
}

func TestPGAddColumnQualifiesNames(t *testing.T) {
	e := newPGEnv(t)
	// s1 finds the type through its own search_path; s3 has another one. The definition must name the
	// schema, or s3 cannot resolve it.
	for _, on := range []string{"s1", "s3"} {
		e.exec(t, on, `CREATE SCHEMA app`, `CREATE TYPE app.mood AS ENUM ('ok', 'bad')`, `CREATE TABLE t1 (id integer PRIMARY KEY)`)
	}
	e.exec(t, "s1", `ALTER DATABASE gophant_it_s1 SET search_path = app, public`)
	e.s1.Reset() // new connections get the search_path of the database
	e.exec(t, "s1", `ALTER TABLE t1 ADD COLUMN m mood DEFAULT 'ok'::mood`)
	err, logs := e.apply(t, e.s1, ins(relOf("t1", 'd', "*id", "m"), "1", "bad"))
	if err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
	if got, want := e.column(t, "t1", "m"), "app.mood DEFAULT 'ok'::app.mood"; got != want {
		t.Errorf("column on s3 = %q, want %q", got, want)
	}
}

func TestPGAddColumnDefaultThatS3CannotTake(t *testing.T) {
	e := newPGEnv(t)
	// The default of s1 uses a sequence that s3 does not have. The column is still added, the old
	// rows still get the value they read on s1, the default is left out with a warning, and the value
	// used for the old rows does not stay behind as the default of new rows.
	e.exec(t, "s1", `CREATE SEQUENCE sq`, `CREATE TABLE t9 (id integer PRIMARY KEY)`, `INSERT INTO t9 VALUES (1)`,
		`ALTER TABLE t9 ADD COLUMN c integer DEFAULT 5`, `ALTER TABLE t9 ALTER COLUMN c SET DEFAULT nextval('sq')`)
	e.exec(t, "s3", `CREATE TABLE t9 (id integer PRIMARY KEY)`, `INSERT INTO t9 VALUES (1)`)
	err, logs := e.apply(t, e.s1, ins(relOf("t9", 'd', "*id", "c"), "2", "6"))
	if err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
	if got, want := e.rows(t, "t9"), "(1,5) (2,6)"; got != want {
		t.Errorf("rows = %s, want %s", got, want)
	}
	if got, want := e.column(t, "t9", "c"), "integer"; got != want {
		t.Errorf("column on s3 = %q, want %q", got, want)
	}
	if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "nextval") {
		t.Errorf("no warning about the default:\n%s", logs)
	}
}
