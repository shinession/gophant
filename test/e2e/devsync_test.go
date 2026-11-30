//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	devsyncCompose = "docker-compose.devsync.yml"
	devsyncSrcPort = "55428"
	devsyncDstPort = "55429"
)

func devsyncComposeCmd(t *testing.T, args ...string) string {
	t.Helper()
	out, err := run(t, "docker", append([]string{"compose", "-f", devsyncCompose}, args...)...)
	if err != nil {
		t.Fatalf("docker compose -f %s %s failed: %v\n%s", devsyncCompose, strings.Join(args, " "), err, tail(out, 3000))
	}
	return out
}

func runDevSync(t *testing.T, configInPod string, args ...string) (string, error) {
	t.Helper()
	full := append([]string{"compose", "-f", devsyncCompose, "exec", "-T",
		"-e", "GOPHANT_E2E_PASSWORD=" + password(),
		"dev", "/gophant/" + binaryName, "devsync"}, args...)
	full = append(full, "-c", configInPod, "--log-format", "text")
	out, err := run(t, "docker", full...)
	t.Logf("gophant devsync %s:\n%s", strings.Join(args, " "), tail(out, 6000))
	return out, err
}

func connectDevSync(t *testing.T, port, db string) *pgx.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dsn := fmt.Sprintf("postgres://postgres:%s@127.0.0.1:%s/%s?sslmode=disable", password(), port, db)
	for {
		conn, err := pgx.Connect(ctx, dsn)
		if err == nil {
			t.Cleanup(func() { _ = conn.Close(context.Background()) })
			return conn
		}
		if ctx.Err() != nil {
			t.Fatalf("connect %s/%s: %v", port, db, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func buildLinuxBinary(t *testing.T) {
	t.Helper()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(repoRoot, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(binDir, binaryName)
	cmd := exec.Command("go", "build", "-trimpath", "-o", outPath, "./cmd/gophant")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build linux binary: %v\n%s", err, string(out))
	}
}

func TestDevSyncEndToEnd(t *testing.T) {
	buildLinuxBinary(t)

	devsyncComposeCmd(t, "down", "-v", "--remove-orphans")
	t.Cleanup(func() {
		if !t.Failed() {
			_, _ = run(t, "docker", "compose", "-f", devsyncCompose, "down", "-v", "--remove-orphans")
		}
	})
	devsyncComposeCmd(t, "up", "-d", "--wait")

	ctx := context.Background()
	srcAdmin := connectDevSync(t, devsyncSrcPort, "postgres")
	dstAdmin := connectDevSync(t, devsyncDstPort, "postgres")

	// ---- Seed source server (s3, PG 18) ---------------------------------------------------------
	// Create an owner role that deliberately does NOT exist on dev to verify --no-owner.
	mustExec := func(conn *pgx.Conn, sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("exec failed:\n%s\nerr: %v", sql, err)
		}
	}
	mustExec(srcAdmin, `CREATE ROLE biz_owner LOGIN`)
	mustExec(srcAdmin, `CREATE DATABASE appdb OWNER biz_owner`)
	mustExec(srcAdmin, `CREATE DATABASE analytics`)

	srcApp := connectDevSync(t, devsyncSrcPort, "appdb")
	srcAna := connectDevSync(t, devsyncSrcPort, "analytics")

	// Simulate an active s1 -> s3 migration's gophant_meta on s3; devsync must never touch or copy it.
	mustExec(srcApp, `
CREATE SCHEMA gophant_meta;
CREATE TABLE gophant_meta.sync_state (id int PRIMARY KEY, stage text NOT NULL);
INSERT INTO gophant_meta.sync_state VALUES (1, 'CDC_STREAM');
`)

	mustExec(srcApp, `
CREATE TYPE order_status AS ENUM ('pending', 'paid');

CREATE TABLE settings (
    id serial PRIMARY KEY,
    k text NOT NULL UNIQUE,
    v text NOT NULL
);
ALTER TABLE settings OWNER TO biz_owner;
INSERT INTO settings (k, v) SELECT 'k' || g, 'v' || g FROM generate_series(1, 50) g;

CREATE TABLE items (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name text NOT NULL
);
INSERT INTO items (name) SELECT 'item-' || g FROM generate_series(1, 30) g;

CREATE TABLE events (
    id bigserial PRIMARY KEY,
    status order_status NOT NULL DEFAULT 'pending',
    update_time timestamptz NOT NULL,
    payload text NOT NULL,
    summary text GENERATED ALWAYS AS (payload || ':' || status::text) STORED
);
CREATE INDEX idx_events_update_time ON events (update_time);
INSERT INTO events (status, update_time, payload)
SELECT CASE WHEN g % 2 = 0 THEN 'paid'::order_status ELSE 'pending'::order_status END,
       TIMESTAMPTZ '2026-01-01 00:00:00+00' + (g * interval '1 minute'),
       'ev-' || g
FROM generate_series(1, 1500) g;

CREATE TABLE sensor_log (
    id bigserial PRIMARY KEY,
    refresh_at timestamptz,
    reading int NOT NULL
);
CREATE INDEX idx_sensor_log_refresh_at ON sensor_log (refresh_at);
INSERT INTO sensor_log (refresh_at, reading)
SELECT CASE WHEN g <= 50 THEN NULL ELSE TIMESTAMPTZ '2026-06-01 00:00:00+00' + (g * interval '1 minute') END, g
FROM generate_series(1, 800) g;

CREATE TABLE bad_no_col (
    id bigserial PRIMARY KEY,
    body text NOT NULL
);
INSERT INTO bad_no_col (body) SELECT 'b' || g FROM generate_series(1, 800) g;

CREATE TABLE bad_no_idx (
    id bigserial PRIMARY KEY,
    update_time timestamptz NOT NULL,
    body text NOT NULL
);
INSERT INTO bad_no_idx (update_time, body)
SELECT TIMESTAMPTZ '2026-03-01 00:00:00+00' + (g * interval '1 minute'), 'u' || g
FROM generate_series(1, 800) g;

CREATE TABLE to_be_dropped (
    id serial PRIMARY KEY,
    note text
);
INSERT INTO to_be_dropped (note) SELECT 'drop-' || g FROM generate_series(1, 20) g;

CREATE VIEW v_events AS SELECT id, update_time, payload FROM events;

CREATE FUNCTION double_val(x integer) RETURNS integer LANGUAGE sql AS $$ SELECT x * 2 $$;

ANALYZE;
`)

	mustExec(srcAna, `
CREATE TABLE metrics (id serial PRIMARY KEY, label text NOT NULL);
ALTER TABLE metrics OWNER TO biz_owner;
INSERT INTO metrics (label) SELECT 'm' || g FROM generate_series(1, 100) g;
ANALYZE;
`)

	// ---- Step 1: Pre-flight catches ALL offending large tables at once without touching dev -----
	out, err := runDevSync(t, "/e2e/gophant.e2e.devsync.bad.yaml")
	if err == nil {
		t.Fatal("expected pre-flight failure for bad_no_col and bad_no_idx")
	}
	for _, want := range []string{"appdb.public.bad_no_col", "appdb.public.bad_no_idx", "allow_unindexed: true"} {
		if !strings.Contains(out, want) {
			t.Errorf("pre-flight output missing %q:\n%s", want, out)
		}
	}
	var dbExists bool
	if err := dstAdmin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'appdb')`).Scan(&dbExists); err != nil {
		t.Fatal(err)
	}
	if dbExists {
		t.Fatal("dev must not be modified when pre-flight fails")
	}

	// ---- Step 2: --dry-run prints plan and exits 0 without touching dev -------------------------
	if out, err := runDevSync(t, "/e2e/gophant.e2e.devsync.yaml", "--dry-run"); err != nil {
		t.Fatalf("--dry-run failed: %v\n%s", err, out)
	}
	if err := dstAdmin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'appdb')`).Scan(&dbExists); err != nil {
		t.Fatal(err)
	}
	if dbExists {
		t.Fatal("dev must not be modified on --dry-run")
	}

	// ---- Step 3: Initial multi-DB sync ----------------------------------------------------------
	if out, err := runDevSync(t, "/e2e/gophant.e2e.devsync.yaml"); err != nil {
		t.Fatalf("initial devsync failed: %v\n%s", err, out)
	}

	dstApp := connectDevSync(t, devsyncDstPort, "appdb")
	dstAna := connectDevSync(t, devsyncDstPort, "analytics")

	countRows := func(conn *pgx.Conn, tbl string) int64 {
		t.Helper()
		var n int64
		if err := conn.QueryRow(ctx, "SELECT count(*) FROM "+tbl).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		return n
	}

	if got := countRows(dstApp, "public.settings"); got != 50 {
		t.Errorf("settings rows = %d, want 50", got)
	}
	if got := countRows(dstApp, "public.items"); got != 30 {
		t.Errorf("items rows = %d, want 30", got)
	}
	if got := countRows(dstApp, "public.bad_no_col"); got != 800 {
		t.Errorf("bad_no_col (full: true) rows = %d, want 800", got)
	}
	if got := countRows(dstApp, "public.events"); got != 500 {
		t.Errorf("events rows = %d, want 500", got)
	}
	var minEvID, maxEvID int64
	if err := dstApp.QueryRow(ctx, `SELECT min(id), max(id) FROM public.events`).Scan(&minEvID, &maxEvID); err != nil {
		t.Fatal(err)
	}
	if minEvID != 1001 || maxEvID != 1500 {
		t.Errorf("events id range = %d..%d, want 1001..1500", minEvID, maxEvID)
	}
	if got := countRows(dstApp, "public.sensor_log"); got != 500 {
		t.Errorf("sensor_log rows = %d, want 500", got)
	}
	var nullSensor int64
	if err := dstApp.QueryRow(ctx, `SELECT count(*) FROM public.sensor_log WHERE refresh_at IS NULL`).Scan(&nullSensor); err != nil {
		t.Fatal(err)
	}
	if nullSensor != 0 {
		t.Errorf("sensor_log has %d NULL refresh_at rows, want 0", nullSensor)
	}
	if got := countRows(dstApp, "public.bad_no_idx"); got != 500 {
		t.Errorf("bad_no_idx rows = %d, want 500", got)
	}
	if got := countRows(dstAna, "public.metrics"); got != 100 {
		t.Errorf("analytics.metrics rows = %d, want 100", got)
	}

	// Verify source's gophant_meta.sync_state was NOT copied to dev.
	var syncStateCopied bool
	if err := dstApp.QueryRow(ctx, `SELECT to_regclass('gophant_meta.sync_state') IS NOT NULL`).Scan(&syncStateCopied); err != nil {
		t.Fatal(err)
	}
	if syncStateCopied {
		t.Error("source's gophant_meta.sync_state must not be copied to dev")
	}

	// Verify sequence synchronization allows new local INSERTs without PK collision.
	var nextID int64
	if err := dstApp.QueryRow(ctx, `INSERT INTO public.settings (k, v) VALUES ('local_test', 'local_val') RETURNING id`).Scan(&nextID); err != nil {
		t.Fatalf("local insert into settings failed (sequence not synced?): %v", err)
	}
	if nextID <= 50 {
		t.Errorf("inserted local settings id = %d, want > 50", nextID)
	}

	// ---- Step 4: Incremental large-table sync + pruning + local edit overwrite ------------------
	// Mutate dev locally + create a dev-only local table that must be preserved.
	mustExec(dstApp, `UPDATE public.settings SET v = 'dirty_local' WHERE k = 'k1'`)
	mustExec(dstApp, `CREATE TABLE public.dev_local_notes (id serial PRIMARY KEY, txt text); INSERT INTO public.dev_local_notes (txt) VALUES ('keep-me')`)

	// Mutate s3: insert 120 newer events, update an older event (id 1005) to latest update_time, edit settings.
	mustExec(srcApp, `
INSERT INTO public.events (status, update_time, payload)
SELECT 'paid'::order_status,
       TIMESTAMPTZ '2026-01-01 00:00:00+00' + (g * interval '1 minute'),
       'ev-' || g
FROM generate_series(1501, 1620) g;

UPDATE public.events
SET update_time = TIMESTAMPTZ '2026-02-01 00:00:00+00', payload = 'updated_old_row'
WHERE id = 1005;

UPDATE public.settings SET v = 'v1_updated' WHERE k = 'k1';
DELETE FROM public.settings WHERE k = 'k2';
ANALYZE;
`)

	if out, err := runDevSync(t, "/e2e/gophant.e2e.devsync.yaml"); err != nil {
		t.Fatalf("second devsync (incremental) failed: %v\n%s", err, out)
	} else if !strings.Contains(out, "incremental") {
		t.Errorf("expected incremental mode in second run output:\n%s", out)
	}

	// Events must remain capped at 500, include updated id=1005, and have pruned id=1001..1120.
	if got := countRows(dstApp, "public.events"); got != 500 {
		t.Errorf("after incremental sync, events rows = %d, want 500", got)
	}
	var updatedPayload string
	if err := dstApp.QueryRow(ctx, `SELECT payload FROM public.events WHERE id = 1005`).Scan(&updatedPayload); err != nil {
		t.Fatalf("updated id=1005 missing on dev: %v", err)
	}
	if updatedPayload != "updated_old_row" {
		t.Errorf("id=1005 payload = %q, want updated_old_row", updatedPayload)
	}
	var oldPresent bool
	if err := dstApp.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.events WHERE id = 1001)`).Scan(&oldPresent); err != nil {
		t.Fatal(err)
	}
	if oldPresent {
		t.Error("old event id=1001 should have been pruned")
	}
	// Small table settings must reflect s3 exactly (49 rows, local edit overwritten).
	if got := countRows(dstApp, "public.settings"); got != 49 {
		t.Errorf("settings rows after refresh = %d, want 49", got)
	}
	var k1v string
	if err := dstApp.QueryRow(ctx, `SELECT v FROM public.settings WHERE k = 'k1'`).Scan(&k1v); err != nil {
		t.Fatal(err)
	}
	if k1v != "v1_updated" {
		t.Errorf("settings k1 = %q, want v1_updated", k1v)
	}
	// Dev-only local table must remain intact.
	if got := countRows(dstApp, "public.dev_local_notes"); got != 1 {
		t.Errorf("dev_local_notes rows = %d, want 1", got)
	}

	// ---- Step 5: DDL diff (enum add, column add + view cascade, index add, routine update, drop table) ----
	mustExec(srcApp, `
ALTER TYPE public.order_status ADD VALUE 'shipped' BEFORE 'paid';
ALTER TABLE public.events ADD COLUMN severity integer NOT NULL DEFAULT 7;
CREATE OR REPLACE VIEW public.v_events AS SELECT id, update_time, severity FROM public.events;
CREATE OR REPLACE FUNCTION public.double_val(x integer) RETURNS integer LANGUAGE sql AS $$ SELECT x * 3 $$;
CREATE INDEX idx_settings_v ON public.settings (v);
DROP TABLE public.to_be_dropped;
ANALYZE;
`)

	if out, err := runDevSync(t, "/e2e/gophant.e2e.devsync.yaml"); err != nil {
		t.Fatalf("third devsync (DDL diff) failed: %v\n%s", err, out)
	} else if !strings.Contains(out, "rebuild") {
		t.Errorf("expected rebuild action for altered events table:\n%s", out)
	}

	// Rebuilt events has severity=7 and still 500 rows; dependent view v_events works with severity.
	if got := countRows(dstApp, "public.events"); got != 500 {
		t.Errorf("rebuilt events rows = %d, want 500", got)
	}
	var sev int
	if err := dstApp.QueryRow(ctx, `SELECT severity FROM public.v_events LIMIT 1`).Scan(&sev); err != nil {
		t.Fatalf("querying refreshed v_events failed: %v", err)
	}
	if sev != 7 {
		t.Errorf("v_events severity = %d, want 7", sev)
	}
	// Updated routine returns x * 3.
	var fnVal int
	if err := dstApp.QueryRow(ctx, `SELECT public.double_val(10)`).Scan(&fnVal); err != nil {
		t.Fatalf("double_val failed: %v", err)
	}
	if fnVal != 30 {
		t.Errorf("double_val(10) = %d, want 30", fnVal)
	}
	// Enum addition preserved order: pending, shipped, paid.
	enumRows, err := dstApp.Query(ctx, `SELECT e.enumlabel FROM pg_enum e JOIN pg_type t ON t.oid = e.enumtypid WHERE t.typname = 'order_status' ORDER BY e.enumsortorder`)
	if err != nil {
		t.Fatal(err)
	}
	var labels []string
	for enumRows.Next() {
		var l string
		if err := enumRows.Scan(&l); err != nil {
			t.Fatal(err)
		}
		labels = append(labels, l)
	}
	enumRows.Close()
	if got := strings.Join(labels, ","); got != "pending,shipped,paid" {
		t.Errorf("enum labels = %q, want pending,shipped,paid", got)
	}
	// Index-only addition on settings exists on dev.
	var idxExists bool
	if err := dstApp.QueryRow(ctx, `SELECT to_regclass('public.idx_settings_v') IS NOT NULL`).Scan(&idxExists); err != nil {
		t.Fatal(err)
	}
	if !idxExists {
		t.Error("new index public.idx_settings_v was not synced to dev")
	}
	// Dropped source table was dropped on dev, while dev_local_notes stays.
	var droppedStillThere bool
	if err := dstApp.QueryRow(ctx, `SELECT to_regclass('public.to_be_dropped') IS NOT NULL`).Scan(&droppedStillThere); err != nil {
		t.Fatal(err)
	}
	if droppedStillThere {
		t.Error("public.to_be_dropped should have been dropped on dev")
	}
	if got := countRows(dstApp, "public.dev_local_notes"); got != 1 {
		t.Errorf("dev_local_notes should still be intact, got %d rows", got)
	}

	// ---- Step 6: --full + --table + -d overwrites stale local edit in large table ---------------
	mustExec(dstApp, `UPDATE public.events SET payload = 'dirty_dev_only' WHERE id = 1600`)
	if out, err := runDevSync(t, "/e2e/gophant.e2e.devsync.yaml", "--full", "-d", "appdb", "--table", "public.events"); err != nil {
		t.Fatalf("--full --table devsync failed: %v\n%s", err, out)
	}
	var p1600 string
	if err := dstApp.QueryRow(ctx, `SELECT payload FROM public.events WHERE id = 1600`).Scan(&p1600); err != nil {
		t.Fatal(err)
	}
	if p1600 != "ev-1600" {
		t.Errorf("after --full, id=1600 payload = %q, want ev-1600", p1600)
	}
}
