package schema

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shinession/gophant/internal/config"
)

// The table of contents and the --verbose output of a PostgreSQL 18 pg_restore of post-data, taken
// from real runs (serial, and with --jobs=2; the lines of the two comments come from a second run
// with --jobs=2).
const sampleTOC = `;
; Archive created at 2026-12-09 21:40:12
;
225; 1255 16420 FUNCTION public trg() postgres
221; 1259 16395 TABLE public Mixed Case postgres
219; 1259 16387 TABLE public big postgres
4876; 0 0 TABLE ATTACH public part_1 postgres
4882; 2606 16402 CONSTRAINT public Mixed Case Mixed Case_pkey postgres
4880; 2606 16405 CONSTRAINT public big big_pkey postgres
4885; 2606 16428 CONSTRAINT public part part_pkey postgres
4888; 2606 16433 CONSTRAINT public part_1 part_1_pkey postgres
4877; 1259 16406 INDEX public big_grp_idx postgres
4878; 1259 16407 INDEX public big_note_idx postgres
4883; 1259 16436 INDEX public part_k_idx postgres
4886; 1259 16437 INDEX public part_1_k_idx postgres
4889; 0 0 INDEX ATTACH public part_1_k_idx postgres
4890; 0 0 INDEX ATTACH public part_1_pkey postgres
4892; 2620 16421 TRIGGER public child child_trg postgres
4891; 2606 16408 FK CONSTRAINT public child child_big_fk postgres
5047; 0 0 COMMENT public CONSTRAINT big_pkey ON big postgres
5048; 0 0 COMMENT public INDEX big_grp_idx postgres
;4893; 1259 16409 INDEX public already_there postgres
`

const parallelOutput = `pg_restore: connecting to database for restore
pg_restore: executing SELECT pg_catalog.set_config('search_path', '', false);
pg_restore: processing item 5043 ENCODING ENCODING
pg_restore: processing item 219 TABLE big
pg_restore: processing item 4876 TABLE ATTACH part_1
pg_restore: entering main parallel loop
pg_restore: launching item 4877 INDEX big_grp_idx
pg_restore: launching item 4878 INDEX big_note_idx
pg_restore: creating INDEX "public.big_grp_idx"
pg_restore: creating INDEX "public.big_note_idx"
pg_restore: finished item 4877 INDEX big_grp_idx
pg_restore: launching item 4882 CONSTRAINT Mixed Case Mixed Case_pkey
pg_restore: creating CONSTRAINT "public.Mixed Case Mixed Case_pkey"
pg_restore: finished item 4882 CONSTRAINT Mixed Case Mixed Case_pkey
pg_restore: launching item 4885 CONSTRAINT part part_pkey
pg_restore: finished item 4885 CONSTRAINT part part_pkey
pg_restore: launching item 4888 CONSTRAINT part_1 part_1_pkey
pg_restore: finished item 4888 CONSTRAINT part_1 part_1_pkey
pg_restore: launching item 4890 INDEX ATTACH part_1_pkey
pg_restore: finished item 4890 INDEX ATTACH part_1_pkey
pg_restore: launching item 4892 TRIGGER child child_trg
pg_restore: finished item 4892 TRIGGER child child_trg
pg_restore: launching item 5048 COMMENT INDEX big_grp_idx
pg_restore: creating COMMENT "public.INDEX big_grp_idx"
pg_restore: finished item 5048 COMMENT INDEX big_grp_idx
pg_restore: launching item 4883 INDEX part_k_idx
pg_restore: finished item 4883 INDEX part_k_idx
pg_restore: launching item 4886 INDEX part_1_k_idx
pg_restore: finished item 4886 INDEX part_1_k_idx
pg_restore: launching item 4889 INDEX ATTACH part_1_k_idx
pg_restore: finished item 4889 INDEX ATTACH part_1_k_idx
pg_restore: finished item 4878 INDEX big_note_idx
pg_restore: launching item 4880 CONSTRAINT big big_pkey
pg_restore: finished item 4880 CONSTRAINT big big_pkey
pg_restore: launching item 4891 FK CONSTRAINT child child_big_fk
pg_restore: launching item 5047 COMMENT CONSTRAINT big_pkey ON big
pg_restore: creating COMMENT "public.CONSTRAINT big_pkey ON big"
pg_restore: creating FK CONSTRAINT "public.child child_big_fk"
pg_restore: finished item 5047 COMMENT CONSTRAINT big_pkey ON big
pg_restore: finished item 4891 FK CONSTRAINT child child_big_fk
pg_restore: finished main parallel loop
`

const serialOutput = `pg_restore: connecting to database for restore
pg_restore: executing SELECT pg_catalog.set_config('search_path', '', false);
pg_restore: creating CONSTRAINT "public.Mixed Case Mixed Case_pkey"
pg_restore: creating CONSTRAINT "public.big big_pkey"
pg_restore: creating CONSTRAINT "public.part part_pkey"
pg_restore: creating CONSTRAINT "public.part_1 part_1_pkey"
pg_restore: creating INDEX "public.big_grp_idx"
pg_restore: creating INDEX "public.big_note_idx"
pg_restore: creating INDEX "public.part_k_idx"
pg_restore: creating INDEX "public.part_1_k_idx"
pg_restore: creating INDEX ATTACH "public.part_1_k_idx"
pg_restore: creating INDEX ATTACH "public.part_1_pkey"
pg_restore: creating COMMENT "public.INDEX big_grp_idx"
pg_restore: creating TRIGGER "public.child child_trg"
pg_restore: creating FK CONSTRAINT "public.child child_big_fk"
`

// clock is a fake time source that moves by step on every reading.
type clock struct {
	t    time.Time
	step time.Duration
}

func (c *clock) now() time.Time {
	c.t = c.t.Add(c.step)
	return c.t
}

// syncBuffer is a log buffer that the test may read while a goroutine writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func captureLogger() (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

func TestPostDataItems(t *testing.T) {
	items := postDataItems(sampleTOC)
	want := map[int]bool{4882: true, 4880: true, 4885: true, 4888: true, 4877: true, 4878: true, 4883: true,
		4886: true, 4889: true, 4890: true, 4892: true, 4891: true}
	if !reflect.DeepEqual(items, want) {
		t.Errorf("postDataItems = %v\nwant %v", items, want)
	}
	if n := countActivePostData(sampleTOC); n != len(items) {
		t.Errorf("countActivePostData = %d, postDataItems has %d", n, len(items))
	}
}

func feed(tr *tracker, output string) {
	w := &lineWriter{fn: tr.line}
	_, _ = io.WriteString(w, output)
	w.Flush()
}

func TestTrackerParallel(t *testing.T) {
	logger, logs := captureLogger()
	items := postDataItems(sampleTOC)
	c := &clock{t: time.Date(2026, 12, 9, 18, 59, 0, 0, time.UTC), step: 20 * time.Second}
	tr := newTracker(step{name: "post-data import", parallel: true, items: items, total: len(items), counts: isPostDataDesc}, logger, c.now)

	// Up to the first two launches: nothing is done, both indexes run.
	head := parallelOutput[:strings.Index(parallelOutput, "pg_restore: creating INDEX")]
	feed(tr, head)
	attrs := attrMap(tr.summary())
	if attrs["done"] != "0" || attrs["total"] != "12" {
		t.Errorf("summary = %v", attrs)
	}
	if r := attrs["running"]; !strings.Contains(r, "INDEX big_grp_idx (") || !strings.Contains(r, "INDEX big_note_idx (") {
		t.Errorf("running = %q", r)
	}

	feed(tr, parallelOutput[len(head):])
	tr.end()
	if done, _ := tr.counts(); done != 12 {
		t.Errorf("done = %d, want 12 (TABLE, ENCODING, the comments and the creating lines of the workers are not counted)", done)
	}
	if r := attrMap(tr.summary())["running"]; r != "" {
		t.Errorf("running after the end = %q", r)
	}
	if out := tr.output(); out != "" {
		t.Errorf("progress lines were kept as tool output: %q", out)
	}
	// Every clock reading moves 20 s: big_note_idx ran across many lines and is slow, big_grp_idx not.
	text := logs.String()
	if !strings.Contains(text, `level=INFO msg="post-data import: item finished" item="INDEX big_note_idx"`) {
		t.Errorf("the slow item is not logged at INFO:\n%s", text)
	}
	if !strings.Contains(text, `level=INFO msg="post-data import: item finished" item="INDEX big_grp_idx" took=1m0s done=1 total=12`) {
		t.Errorf("an item of exactly slowItem is not logged at INFO with its numbers:\n%s", text)
	}
	if !strings.Contains(text, `level=DEBUG msg="post-data import: item finished" item="CONSTRAINT part part_pkey" took=20s done=3 total=12`) {
		t.Errorf("the quick item is not logged at DEBUG with its numbers:\n%s", text)
	}
}

func TestTrackerSerial(t *testing.T) {
	logger, logs := captureLogger()
	items := postDataItems(sampleTOC)
	c := &clock{t: time.Date(2026, 12, 9, 18, 59, 0, 0, time.UTC), step: time.Second}
	tr := newTracker(step{name: "post-data import", items: items, total: len(items), counts: isPostDataDesc}, logger, c.now)

	head := serialOutput[:strings.Index(serialOutput, `pg_restore: creating INDEX "public.big_note_idx"`)]
	feed(tr, head)
	attrs := attrMap(tr.summary())
	if attrs["done"] != "4" || attrs["running"] == "" || !strings.HasPrefix(attrs["running"], `INDEX "public.big_grp_idx" (`) {
		t.Errorf("summary = %v", attrs)
	}
	feed(tr, serialOutput[len(head):])
	if done, _ := tr.counts(); done != 11 {
		t.Errorf("done before the end = %d, want 11 (the last item runs until the tool ends)", done)
	}
	tr.end()
	if done, _ := tr.counts(); done != 12 {
		t.Errorf("done = %d, want 12 (the COMMENT is not counted)", done)
	}
	if strings.Contains(logs.String(), "COMMENT") {
		t.Errorf("an uncounted item was logged:\n%s", logs.String())
	}
}

func TestTrackerMissedItems(t *testing.T) {
	// Items that the parallel loop could not run are restored by the leader one after the other.
	logger, _ := captureLogger()
	c := &clock{t: time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC), step: time.Second}
	tr := newTracker(step{name: "post-data import", parallel: true, items: map[int]bool{5: true, 6: true}, total: 2}, logger, c.now)
	feed(tr, "pg_restore: finished main parallel loop\n"+
		"pg_restore: processing missed item 5 INDEX a_idx\n"+
		"pg_restore: creating INDEX \"public.a_idx\"\n"+
		"pg_restore: processing missed item 9 COMMENT INDEX a_idx\n")
	if got := attrMap(tr.summary()); got["done"] != "0" || !strings.HasPrefix(got["running"], "INDEX a_idx (") {
		t.Errorf("summary = %v", got)
	}
	feed(tr, "pg_restore: processing missed item 6 TRIGGER t trg\n")
	if got := attrMap(tr.summary()); got["done"] != "1" || !strings.HasPrefix(got["running"], "TRIGGER t trg (") {
		t.Errorf("summary = %v", got)
	}
	tr.end()
	if done, _ := tr.counts(); done != 2 {
		t.Errorf("done = %d, want 2", done)
	}
}

func TestTrackerKeepsProblems(t *testing.T) {
	logger, _ := captureLogger()
	tr := newTracker(step{name: "post-data import", parallel: true, items: map[int]bool{1: true}}, logger, time.Now)
	feed(tr, "pg_restore: launching item 1 INDEX a\r\n"+
		"pg_restore: creating INDEX \"public.a\"\r\n"+
		"pg_restore: error: could not execute query: ERROR:  relation \"a\" already exists\r\n"+
		"Command was: CREATE INDEX a ON public.t USING btree (x);\r\n"+
		"pg_restore: detail: something\r\n"+
		"pg_restore.exe: warning: errors ignored on restore: 1")
	want := "pg_restore: error: could not execute query: ERROR:  relation \"a\" already exists\n" +
		"Command was: CREATE INDEX a ON public.t USING btree (x);\n" +
		"pg_restore: detail: something\n" +
		"pg_restore.exe: warning: errors ignored on restore: 1\n"
	if got := tr.output(); got != want {
		t.Errorf("kept output =\n%q\nwant\n%q", got, want)
	}
}

func TestTrackerWithoutItems(t *testing.T) {
	// The schema dump has no items: the progress line only says how long it runs.
	logger, _ := captureLogger()
	c := &clock{t: time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC), step: 90 * time.Second}
	tr := newTracker(step{name: "schema dump"}, logger, c.now)
	if got := attrMap(tr.summary()); !reflect.DeepEqual(got, map[string]string{"elapsed": "1m30s"}) {
		t.Errorf("summary = %v", got)
	}
	// The pre-data import counts every object it creates, without a total.
	tr = newTracker(step{name: "pre-data import"}, logger, c.now)
	feed(tr, "pg_restore: creating TABLE \"public.a\"\npg_restore: creating TABLE \"public.b\"\n")
	if got := attrMap(tr.summary()); got["done"] != "1" || got["total"] != "" || got["running"] == "" {
		t.Errorf("summary = %v", got)
	}
}

func TestTrackerKeepsOnlyTheEndOfLongOutput(t *testing.T) {
	logger, _ := captureLogger()
	tr := newTracker(step{name: "x"}, logger, time.Now)
	line := strings.Repeat("w", 99)
	for range 2000 {
		tr.line("pg_restore: warning: " + line)
	}
	if n := len(tr.output()); n > keptOutputLimit {
		t.Errorf("kept %d bytes", n)
	}
}

func TestWatch(t *testing.T) {
	old := progressInterval
	progressInterval = 20 * time.Millisecond
	t.Cleanup(func() { progressInterval = old })

	// The target cannot be reached: the progress line is still logged, without the server part, and
	// the failure only goes to the debug log.
	logger, logs := captureLogger()
	cfg := &config.Config{Target: config.Target{DSN: "host=127.0.0.1 port=1 user=nobody dbname=none connect_timeout=2"}}
	r := NewRunner(cfg, logger)
	tr := newTracker(step{name: "post-data import", parallel: true, items: map[int]bool{7: true}, total: 1, appName: restoreAppName}, logger, time.Now)
	tr.line("pg_restore: launching item 7 INDEX public_x")
	stop := r.watch(context.Background(), tr)
	deadline := time.Now().Add(20 * time.Second)
	for strings.Count(logs.String(), "still running") < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	text := logs.String()
	if n := strings.Count(text, `level=INFO msg="post-data import still running"`); n < 2 {
		t.Fatalf("%d progress lines:\n%s", n, text)
	}
	if !strings.Contains(text, `done=0 total=1 running="INDEX public_x (`) || strings.Contains(text, "server=") {
		t.Errorf("progress line:\n%s", text)
	}
	if !strings.Contains(text, `level=DEBUG msg="could not read the sessions of the tool on the target"`) {
		t.Errorf("the failure of the server query is not logged at DEBUG:\n%s", text)
	}
	// After stop nothing more is logged.
	n := len(logs.String())
	time.Sleep(5 * progressInterval)
	if len(logs.String()) != n {
		t.Errorf("logged after stop:\n%s", logs.String()[n:])
	}
}

func TestSessionString(t *testing.T) {
	for _, c := range []struct {
		s    session
		want string
	}{
		{session{pid: 4711, table: "public.big", phase: "building index: scanning table", blocksTotal: 200, blocksDone: 127, seconds: 760,
			query: "CREATE INDEX big_note_idx ON public.big USING btree (note);"},
			"pid 4711 (12m40s): CREATE INDEX big_note_idx ON public.big USING btree (note); - building index: scanning table 63%"},
		{session{pid: 1, phase: "building index: loading tuples in tree", blocksTotal: 10, blocksDone: 10, tuplesTotal: 400, tuplesDone: 100, seconds: 5, query: "ALTER TABLE ONLY public.big ADD CONSTRAINT big_pkey PRIMARY KEY (id);"},
			"pid 1 (5s): ALTER TABLE ONLY public.big ADD CONSTRAINT big_pkey PRIMARY KEY (id); - building index: loading tuples in tree 25%"},
		{session{pid: 2, waitType: "Lock", wait: "relation", seconds: 3725, query: "ALTER TABLE ONLY public.child ADD CONSTRAINT child_big_fk FOREIGN KEY ..."},
			"pid 2 (1h2m5s): ALTER TABLE ONLY public.child ADD CONSTRAINT child_big_fk FOREIGN KEY ... - waiting for a lock (relation)"},
		{session{pid: 3, waitType: "IO", wait: "DataFileRead", query: "q"}, "pid 3 (0s): q"},
	} {
		if got := c.s.String(); got != c.want {
			t.Errorf("String() =\n%s\nwant\n%s", got, c.want)
		}
	}
}

func TestLineWriter(t *testing.T) {
	var got []string
	w := &lineWriter{fn: func(s string) { got = append(got, s) }}
	for _, chunk := range []string{"pg_rest", "ore: a\nb", "\n\nc\r\n", "tail"} {
		if n, err := w.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if want := []string{"pg_restore: a", "b", "", "c\r"}; !reflect.DeepEqual(got, want) {
		t.Errorf("lines = %q, want %q", got, want)
	}
	w.Flush()
	w.Flush()
	if got[len(got)-1] != "tail" || len(got) != 5 {
		t.Errorf("after Flush: %q", got)
	}
}

func TestRestoreSessionName(t *testing.T) {
	r := newTestRunner(t)
	name, env := r.restoreSessionName()
	if name != restoreAppName || !reflect.DeepEqual(env, []string{"PGAPPNAME=" + restoreAppName}) {
		t.Errorf("default: %q %v", name, env)
	}
	for _, dsn := range []string{
		"host=s3 port=5432 user=postgres password=dstsecret dbname=appdb application_name=nightly",
		"postgres://postgres:dstsecret@s3:5432/appdb?application_name=nightly",
	} {
		cfg := &config.Config{Target: config.Target{DSN: dsn}}
		name, env := NewRunner(cfg, slog.New(slog.NewTextHandler(io.Discard, nil))).restoreSessionName()
		if name != "nightly" || env != nil {
			t.Errorf("%s: %q %v, want the name of the connection string and no environment", dsn, name, env)
		}
	}
}

// attrMap turns slog key/value pairs into strings.
func attrMap(kv []any) map[string]string {
	m := make(map[string]string)
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i].(string)] = strings.TrimSpace(strings.Trim(slog.AnyValue(kv[i+1]).String(), `"`))
	}
	return m
}
