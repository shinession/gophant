package schema

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shinession/gophant/internal/pg"
)

// The post-data import builds every index and constraint and can run for hours on a big database;
// the schema dump and the pre-data import can take minutes. Without output the log would stay
// silent all that time. The runner therefore asks pg_restore for --verbose output, follows it line
// by line (which items started and which finished), and logs every progressInterval what is done
// and what is running, together with what the sessions of the tool are doing on the target server
// (pg_stat_activity and pg_stat_progress_create_index).

// progressInterval is how often a running tool is reported. A variable so that tests can shorten it.
var progressInterval = time.Minute

// slowItem is how long a restore item must run before its end is logged at INFO; quicker items are
// logged at DEBUG. A variable so that tests can change it.
var slowItem = time.Minute

// restoreAppName is the application_name of the sessions of pg_restore on the target, unless the
// target connection string sets one. The progress line finds the sessions by it.
const restoreAppName = "gophant_pg_restore"

// maxShown bounds the items and sessions listed in one progress line.
const maxShown = 8

// keptOutputLimit bounds the tool output kept for an error message while the tool runs.
const keptOutputLimit = 64 << 10

// step describes one run of pg_dump or pg_restore for the progress log.
type step struct {
	// name is used in the messages, e.g. "post-data import".
	name string
	// parallel is set for pg_restore --jobs > 1: items are followed by their dump id.
	parallel bool
	// items are the dump ids of the counted entries of the restore list; total is their number, 0
	// when it is not known. A parallel restore counts only these items.
	items map[int]bool
	total int
	// counts decides in a serial restore which "creating <type>" lines are counted; nil counts all.
	counts func(desc string) bool
	// appName is the application_name of the tool's sessions on the target; "" leaves the server
	// out of the progress line.
	appName string
}

type runningItem struct {
	label   string
	started time.Time
}

// tracker follows the output of one tool run.
type tracker struct {
	st     step
	logger *slog.Logger
	now    func() time.Time

	mu      sync.Mutex
	started time.Time
	done    int
	// running are the items of a parallel restore by dump id; cur is the item that a serial restore
	// (or the leader of a parallel one) works on.
	running    map[int]runningItem
	cur        *runningItem
	curCounted bool
	// out keeps the lines that are not progress output (errors, warnings, details), for the error
	// message and the debug log.
	out bytes.Buffer
}

func newTracker(st step, logger *slog.Logger, now func() time.Time) *tracker {
	return &tracker{st: st, logger: logger, now: now, started: now(), running: make(map[int]runningItem)}
}

var (
	toolLine = regexp.MustCompile(`^(?:pg_restore|pg_dump)(?:\.exe)?: (.*)$`)
	itemLine = regexp.MustCompile(`^(launching|finished|processing missed) item (\d+) (.*)$`)
)

// line handles one line of output.
func (t *tracker) line(raw string) {
	s := strings.TrimRight(raw, "\r")
	t.mu.Lock()
	defer t.mu.Unlock()
	m := toolLine.FindStringSubmatch(s)
	if m == nil || isProblem(m[1]) {
		t.keep(s)
		return
	}
	msg := m[1]
	if im := itemLine.FindStringSubmatch(msg); im != nil {
		id, err := strconv.Atoi(im[2])
		if err != nil || !t.st.items[id] {
			return
		}
		now := t.now()
		switch im[1] {
		case "launching":
			t.running[id] = runningItem{label: im[3], started: now}
		case "finished":
			if it, ok := t.running[id]; ok {
				delete(t.running, id)
				t.finished(it, now)
			}
		case "processing missed":
			// Items that could not run in parallel are restored one by one by the leader.
			t.closeCurrent(now)
			t.cur, t.curCounted = &runningItem{label: im[3], started: now}, true
		}
		return
	}
	if rest, ok := strings.CutPrefix(msg, "creating "); ok && !t.st.parallel {
		// A serial restore names each item before it runs it; the next one ends it.
		now := t.now()
		t.closeCurrent(now)
		desc := rest
		if i := strings.Index(rest, ` "`); i >= 0 {
			desc = rest[:i]
		}
		t.cur = &runningItem{label: rest, started: now}
		t.curCounted = t.st.counts == nil || t.st.counts(desc)
	}
	// Every other line is progress output of --verbose and is not kept.
}

// isProblem reports whether a message of the tool is an error, a warning or belongs to one.
func isProblem(msg string) bool {
	for _, p := range []string{"error:", "warning:", "detail:", "hint:"} {
		if strings.HasPrefix(msg, p) {
			return true
		}
	}
	return false
}

func (t *tracker) keep(s string) {
	t.out.WriteString(s)
	t.out.WriteByte('\n')
	if t.out.Len() > keptOutputLimit {
		rest := append([]byte(nil), t.out.Bytes()[t.out.Len()-maxToolOutput:]...)
		t.out.Reset()
		t.out.Write(rest)
	}
}

func (t *tracker) closeCurrent(now time.Time) {
	if t.cur != nil && t.curCounted {
		t.finished(*t.cur, now)
	}
	t.cur = nil
}

func (t *tracker) finished(it runningItem, now time.Time) {
	t.done++
	took := now.Sub(it.started)
	level := slog.LevelDebug
	if took >= slowItem {
		level = slog.LevelInfo
	}
	attrs := []any{"item", it.label, "took", roundDuration(took), "done", t.done}
	if t.st.total > 0 {
		attrs = append(attrs, "total", t.st.total)
	}
	t.logger.Log(context.Background(), level, t.st.name+": item finished", attrs...)
}

// end closes the item of a serial restore after the tool succeeded.
func (t *tracker) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closeCurrent(t.now())
}

// output returns the kept lines.
func (t *tracker) output() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.out.String()
}

// counts returns the items done and the elapsed time.
func (t *tracker) counts() (done int, elapsed time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.done, t.now().Sub(t.started)
}

// summary returns the attributes of a progress line: elapsed time, items done and running.
func (t *tracker) summary() []any {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	attrs := []any{"elapsed", roundDuration(now.Sub(t.started))}
	if t.st.items != nil || t.st.counts != nil || t.cur != nil || t.done > 0 {
		attrs = append(attrs, "done", t.done)
		if t.st.total > 0 {
			attrs = append(attrs, "total", t.st.total)
		}
	}
	items := make([]runningItem, 0, len(t.running)+1)
	for _, it := range t.running {
		items = append(items, it)
	}
	if t.cur != nil {
		items = append(items, *t.cur)
	}
	if len(items) > 0 {
		sort.Slice(items, func(i, j int) bool { return items[i].started.Before(items[j].started) })
		parts := make([]string, 0, min(len(items), maxShown)+1)
		for i, it := range items {
			if i == maxShown {
				parts = append(parts, fmt.Sprintf("+%d more", len(items)-maxShown))
				break
			}
			parts = append(parts, fmt.Sprintf("%s (%s)", it.label, roundDuration(now.Sub(it.started))))
		}
		attrs = append(attrs, "running", strings.Join(parts, "; "))
	}
	return attrs
}

func roundDuration(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

// session is what one session of the tool is doing on the target server.
type session struct {
	pid                     int32
	table, phase            string
	blocksTotal, blocksDone int64
	tuplesTotal, tuplesDone int64
	waitType, wait          string
	seconds                 int64
	query                   string
}

// String describes the session for the progress line, e.g.
//
//	pid 4711 (12m40s): CREATE INDEX x ON public.t USING btree (a) - building index: scanning table 63%
func (s session) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "pid %d (%s): %s", s.pid, roundDuration(time.Duration(s.seconds)*time.Second), s.query)
	if s.phase != "" {
		b.WriteString(" - " + s.phase)
		switch {
		case s.tuplesTotal > 0:
			fmt.Fprintf(&b, " %d%%", s.tuplesDone*100/s.tuplesTotal)
		case s.blocksTotal > 0:
			fmt.Fprintf(&b, " %d%%", s.blocksDone*100/s.blocksTotal)
		}
	}
	if s.waitType == "Lock" {
		fmt.Fprintf(&b, " - waiting for a lock (%s)", s.wait)
	}
	return b.String()
}

// The sessions of the tool on the target and, while they build an index (also the index of a primary
// key or unique constraint), its phase and progress.
const toolSessionsSQL = `
SELECT a.pid,
       COALESCE(NULLIF(p.relid, 0)::regclass::text, ''),
       COALESCE(p.phase, ''),
       COALESCE(p.blocks_total, 0), COALESCE(p.blocks_done, 0),
       COALESCE(p.tuples_total, 0), COALESCE(p.tuples_done, 0),
       COALESCE(a.wait_event_type, ''), COALESCE(a.wait_event, ''),
       COALESCE(EXTRACT(epoch FROM clock_timestamp() - a.query_start), 0)::bigint,
       left(btrim(regexp_replace(a.query, '\s+', ' ', 'g')), 160)
FROM pg_stat_activity a
LEFT JOIN pg_stat_progress_create_index p ON p.pid = a.pid
WHERE a.datname = current_database() AND a.application_name = $1 AND a.state = 'active'
  AND a.pid <> pg_backend_pid()
ORDER BY a.query_start`

// toolSessions reads what the sessions named appName are doing on the target. conn is opened on
// the first call and kept; after an error it is closed, the next call opens it again.
func (r *Runner) toolSessions(ctx context.Context, conn **pgx.Conn, appName string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if *conn == nil {
		c, err := pg.Connect(ctx, r.cfg.Target.DSN, "gophant-progress")
		if err != nil {
			return nil, err
		}
		*conn = c
	}
	rows, err := (*conn).Query(ctx, toolSessionsSQL, appName)
	if err == nil {
		var out []string
		for rows.Next() {
			var s session
			if err = rows.Scan(&s.pid, &s.table, &s.phase, &s.blocksTotal, &s.blocksDone, &s.tuplesTotal, &s.tuplesDone,
				&s.waitType, &s.wait, &s.seconds, &s.query); err != nil {
				break
			}
			out = append(out, s.String())
		}
		rows.Close()
		if err == nil {
			err = rows.Err()
		}
		if err == nil {
			return out, nil
		}
	}
	closeQuietly(ctx, *conn)
	*conn = nil
	return nil, err
}

// closeQuietly closes the progress connection, also when ctx is already cancelled, and waits at
// most closeTimeout for the server.
func closeQuietly(ctx context.Context, conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	_ = conn.Close(ctx)
}

// closeTimeout bounds the close of the progress connection.
const closeTimeout = 5 * time.Second

// watch logs a progress line every progressInterval until stop is called.
func (r *Runner) watch(ctx context.Context, t *tracker) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		var conn *pgx.Conn
		defer func() {
			if conn != nil {
				closeQuietly(ctx, conn)
			}
		}()
		tick := time.NewTicker(progressInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			attrs := t.summary()
			if t.st.appName != "" {
				sessions, err := r.toolSessions(ctx, &conn, t.st.appName)
				switch {
				case ctx.Err() != nil:
					return
				case err != nil:
					r.logger.Debug("could not read the sessions of the tool on the target", "error", err)
				case len(sessions) > maxShown:
					attrs = append(attrs, "server", strings.Join(sessions[:maxShown], "; ")+fmt.Sprintf("; +%d more", len(sessions)-maxShown))
				case len(sessions) > 0:
					attrs = append(attrs, "server", strings.Join(sessions, "; "))
				}
			}
			r.logger.Info(t.st.name+" still running", attrs...)
		}
	}()
	return func() {
		cancel()
		<-finished
	}
}

// restoreSessionName returns the application_name that the sessions of pg_restore will have on the
// target, and the environment that sets it. A name set in the target connection string wins over
// the environment, so it is used as it is.
func (r *Runner) restoreSessionName() (string, []string) {
	dsn, _, err := pg.SplitPassword(r.cfg.Target.DSN)
	if err == nil && strings.Contains(strings.ToLower(dsn), "application_name") {
		if cfg, err := pgconn.ParseConfig(dsn); err == nil && cfg.RuntimeParams["application_name"] != "" {
			return cfg.RuntimeParams["application_name"], nil
		}
	}
	return restoreAppName, []string{"PGAPPNAME=" + restoreAppName}
}

// postDataItems returns the dump ids of the post-data entries that a restore list will restore
// (lines that are not commented out).
func postDataItems(toc string) map[int]bool {
	items := make(map[int]bool)
	for _, line := range strings.Split(toc, "\n") {
		body := tocBody(line)
		if body == "" || !isPostDataTOCEntry(strings.Fields(body)) {
			continue
		}
		id, ok := strings.CutSuffix(strings.Fields(line)[0], ";")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(id); err == nil {
			items[n] = true
		}
	}
	return items
}

// isPostDataDesc reports whether a "creating <desc>" line of a serial restore is a counted post-data
// item.
func isPostDataDesc(desc string) bool { return isPostDataTOCEntry(strings.Fields(desc)) }

// lineWriter splits what a tool writes into lines.
type lineWriter struct {
	buf []byte
	fn  func(string)
}

// maxLine bounds a line without end of line that is held back.
const maxLine = 1 << 20

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.fn(string(w.buf[:i]))
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > maxLine {
		w.fn(string(w.buf))
		w.buf = nil
	}
	return len(p), nil
}

// Flush hands over a last line without end of line.
func (w *lineWriter) Flush() {
	if len(w.buf) > 0 {
		w.fn(string(w.buf))
		w.buf = nil
	}
}
