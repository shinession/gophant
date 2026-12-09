package schema

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shinession/gophant/internal/config"
	"github.com/shinession/gophant/internal/pg"
)

// TestPGRestoreProgress runs the real pg_dump and pg_restore. It needs GOPHANT_TEST_PG, the connection
// string of a throwaway PostgreSQL whose role is a superuser, and GOPHANT_TEST_PG_BIN, the directory
// of pg_dump and pg_restore of the same major version or newer. It creates the databases
// gophant_it_src, gophant_it_dst1 and gophant_it_dst2 and drops them at the end.
func TestPGRestoreProgress(t *testing.T) {
	dsn, bin := os.Getenv("GOPHANT_TEST_PG"), os.Getenv("GOPHANT_TEST_PG_BIN")
	if dsn == "" || bin == "" {
		t.Skip("GOPHANT_TEST_PG and GOPHANT_TEST_PG_BIN are not set")
	}
	oldInterval, oldSlow := progressInterval, slowItem
	progressInterval, slowItem = 150*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { progressInterval, slowItem = oldInterval, oldSlow })

	ctx := context.Background()
	admin, err := pg.Connect(ctx, dsn, "gophant-test")
	if err != nil {
		t.Fatal(err)
	}
	dbs := []string{"gophant_it_src", "gophant_it_dst1", "gophant_it_dst2"}
	drop := func() {
		for _, db := range dbs {
			if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db+" WITH (FORCE)"); err != nil {
				t.Errorf("drop %s: %v", db, err)
			}
		}
	}
	drop()
	t.Cleanup(func() { drop(); _ = admin.Close(ctx) })
	dsnOf := map[string]string{}
	for _, db := range dbs {
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+db); err != nil {
			t.Fatal(err)
		}
		if dsnOf[db], err = pg.WithDatabase(dsn, db); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(db string, sqls ...string) {
		t.Helper()
		c, err := pg.Connect(ctx, dsnOf[db], "gophant-test")
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close(ctx)
		for _, sql := range sqls {
			if _, err := c.Exec(ctx, sql); err != nil {
				t.Fatalf("%s: %s: %v", db, sql, err)
			}
		}
	}
	exec("gophant_it_src",
		`CREATE TABLE big (id integer PRIMARY KEY, grp integer, note text)`,
		`CREATE INDEX big_grp_idx ON big (grp)`, `CREATE INDEX big_note_idx ON big (note)`,
		`CREATE TABLE child (id integer, big_id integer REFERENCES big)`,
		`CREATE TABLE part (id integer, k integer, PRIMARY KEY (id, k)) PARTITION BY RANGE (k)`,
		`CREATE TABLE part_1 PARTITION OF part FOR VALUES FROM (0) TO (10)`, `CREATE INDEX part_k_idx ON part (k)`)

	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}

	archive := filepath.Join(t.TempDir(), "schema.dump")
	r1, logs1 := runnerWithLogs(dsnOf["gophant_it_src"], dsnOf["gophant_it_dst1"], bin, exe)
	if err := r1.Dump(ctx, archive); err != nil {
		t.Fatal(err)
	}
	toc, err := r1.listTOC(ctx, archive)
	if err != nil {
		t.Fatal(err)
	}
	total := len(postDataItems(toc))
	if total < 8 {
		t.Fatalf("only %d post-data items in the archive", total)
	}

	for _, db := range []string{"gophant_it_dst1", "gophant_it_dst2"} {
		r, _ := runnerWithLogs(dsnOf["gophant_it_src"], dsnOf[db], bin, exe)
		if err := r.RestorePreData(ctx, archive, []string{"public"}); err != nil {
			t.Fatal(err)
		}
		exec(db, `INSERT INTO big SELECT g, g % 100, md5(g::text) FROM generate_series(1, 20000) g`,
			`INSERT INTO child SELECT g, g FROM generate_series(1, 100) g`)
	}

	// Parallel import while another session holds a lock on big: the progress line must show the
	// session of pg_restore waiting for it.
	locker, err := pg.Connect(ctx, dsnOf["gophant_it_dst1"], "gophant-test-locker")
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Close(ctx)
	lockTx, err := locker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockTx.Exec(ctx, "LOCK TABLE big IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(1500 * time.Millisecond)
		released <- lockTx.Rollback(ctx)
	}()
	if err := r1.RestorePostData(ctx, archive, 2, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	text := logs1.String()
	for _, want := range []string{
		`msg="importing post-data on s3"`, "items=" + strconv.Itoa(total),
		`msg="post-data import still running"`, "total=" + strconv.Itoa(total), "running=", "waiting for a lock (relation)", "server=",
		`msg="post-data import: item finished"`,
		`msg="post-data import finished"`, "items=" + strconv.Itoa(total),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("parallel import: the log lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, ";  - ") {
		t.Errorf("the query text of a session is not trimmed:\n%s", text)
	}
	if !strings.Contains(finishedLine(text, "post-data import finished"), "items="+strconv.Itoa(total)) {
		t.Errorf("parallel import: not every item was counted:\n%s", text)
	}

	// Serial import.
	r2, logs2 := runnerWithLogs(dsnOf["gophant_it_src"], dsnOf["gophant_it_dst2"], bin, exe)
	if err := r2.RestorePostData(ctx, archive, 1, nil); err != nil {
		t.Fatal(err)
	}
	if line := finishedLine(logs2.String(), "post-data import finished"); !strings.Contains(line, "items="+strconv.Itoa(total)) {
		t.Errorf("serial import: finished line %q, want items=%d:\n%s", line, total, logs2.String())
	}

	// Import again after two objects were dropped: these two are counted, and the two INDEX ATTACH
	// entries, which the restore list always keeps (attaching again succeeds).
	exec("gophant_it_dst2", `DROP INDEX big_note_idx`, `ALTER TABLE child DROP CONSTRAINT child_big_id_fkey`)
	c2, err := pg.Connect(ctx, dsnOf["gophant_it_dst2"], "gophant-test")
	if err != nil {
		t.Fatal(err)
	}
	existing, err := LoadExistingObjects(ctx, c2)
	_ = c2.Close(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r3, logs3 := runnerWithLogs(dsnOf["gophant_it_src"], dsnOf["gophant_it_dst2"], bin, exe)
	if err := r3.RestorePostData(ctx, archive, 2, existing); err != nil {
		t.Fatal(err)
	}
	text3 := logs3.String()
	if line := finishedLine(text3, "importing post-data on s3"); !strings.Contains(line, "skip_existing=true items=4") {
		t.Errorf("skip existing: start line %q, want items=4:\n%s", line, text3)
	}
	if line := finishedLine(text3, "post-data import finished"); !strings.Contains(line, "items=4") {
		t.Errorf("skip existing: finished line %q, want items=4:\n%s", line, text3)
	}
	for _, item := range []string{`item="INDEX big_note_idx"`, `item="FK CONSTRAINT child child_big_id_fkey"`,
		`item="INDEX ATTACH part_1_k_idx"`, `item="INDEX ATTACH part_1_pkey"`} {
		if !strings.Contains(text3, item) {
			t.Errorf("skip existing: %s is not logged as finished:\n%s", item, text3)
		}
	}

	// A failing import reports the error of pg_restore, without the progress lines.
	err = r2.RestorePostData(ctx, archive, 1, nil)
	if err == nil || !strings.Contains(err.Error(), "pg_restore: error: could not execute query") || !strings.Contains(err.Error(), "Command was:") {
		t.Fatalf("error = %v, want the error of pg_restore", err)
	}
	if strings.Contains(err.Error(), "creating ") || strings.Contains(err.Error(), "connecting to database") {
		t.Errorf("the error carries the progress output:\n%v", err)
	}
}

// runnerWithLogs returns a runner from src to dst that logs into the returned buffer.
func runnerWithLogs(src, dst, bin, exe string) (*Runner, *syncBuffer) {
	logger, buf := captureLogger()
	cfg := &config.Config{
		Source: config.Source{DSN: src},
		Target: config.Target{DSN: dst},
		Tools:  config.Tools{PgDumpBin: filepath.Join(bin, "pg_dump"+exe), PgRestoreBin: filepath.Join(bin, "pg_restore"+exe)},
		Filter: config.Filter{IncludeSchemas: []string{"public"}},
	}
	return NewRunner(cfg, logger), buf
}

// finishedLine returns the last log line with the message msg.
func finishedLine(logs, msg string) string {
	var last string
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, `msg="`+msg+`"`) {
			last = l
		}
	}
	return last
}
