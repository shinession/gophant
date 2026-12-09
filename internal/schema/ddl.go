// Package schema moves the table definitions from s1 to s3 with the PostgreSQL 18 pg_dump and
// pg_restore tools. The definitions are split in two sections: pre-data (tables, types, functions,
// sequences) is imported before the rows are copied, post-data (indexes, constraints, triggers,
// materialized view refreshes) afterwards, which makes the bulk load far faster.
package schema

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shinession/gophant/internal/config"
	"github.com/shinession/gophant/internal/pg"
)

// Section is a pg_dump section of a schema-only dump.
type Section string

// The two sections that are restored separately.
const (
	PreData  Section = "pre-data"
	PostData Section = "post-data"
)

// maxToolOutput bounds how much of the output of a failed tool is kept in an error message.
const maxToolOutput = 4096

// RunnerOptions adjusts how pg_dump and pg_restore are invoked. Zero values preserve the default
// migration behavior.
type RunnerOptions struct {
	// ExcludeSchemas adds --exclude-schema=<name> to pg_dump (for example to skip gophant_meta on
	// the source server during devsync).
	ExcludeSchemas []string
	// IncludeTables limits pg_dump to specific schema-qualified tables (--table=<name>), used when
	// devsync runs with --table.
	IncludeTables []string
	// NoOwner passes --no-owner to pg_dump and pg_restore.
	NoOwner bool
	// NoPrivileges passes --no-privileges to pg_dump and pg_restore.
	NoPrivileges bool
}

// Runner runs pg_dump and pg_restore against s1 and s3.
type Runner struct {
	cfg    *config.Config
	logger *slog.Logger
	opts   RunnerOptions
}

// NewRunner returns a runner configured from cfg.
func NewRunner(cfg *config.Config, logger *slog.Logger) *Runner {
	return NewRunnerWithOptions(cfg, logger, RunnerOptions{})
}

// NewRunnerWithOptions returns a runner configured from cfg and opts.
func NewRunnerWithOptions(cfg *config.Config, logger *slog.Logger, opts RunnerOptions) *Runner {
	return &Runner{cfg: cfg, logger: logger, opts: opts}
}

// Dump writes a schema-only archive (custom format) of s1 to file. One archive serves both
// restore steps, so pre-data and post-data come from the same catalog state.
func (r *Runner) Dump(ctx context.Context, file string) error {
	args, env, err := r.dumpArgs(file)
	if err != nil {
		return err
	}
	r.logger.Info("dumping the schema of s1", "tool", r.cfg.Tools.PgDumpBin)
	return r.run(ctx, r.cfg.Tools.PgDumpBin, args, env, step{name: "schema dump"})
}

// RestorePreData creates the tables, types, functions and sequences on s3 in one transaction, so a
// failure leaves s3 empty and the step can simply be repeated.
//
// existingSchemas lists the schemas that s3 already has (for example public). An archive made with
// an explicit --schema=public contains CREATE SCHEMA public, which would abort the import, so the
// creation of those schemas is removed from the restore list; their contents are still imported.
func (r *Runner) RestorePreData(ctx context.Context, file string, existingSchemas []string) error {
	skip := make(map[string]bool, len(existingSchemas))
	for _, s := range existingSchemas {
		skip[s] = true
	}
	list, skipped, cleanup, err := r.restoreList(ctx, file, func(toc string) (string, []string) { return filterTOC(toc, skip) })
	if err != nil {
		return err
	}
	defer cleanup()
	if len(skipped) > 0 {
		r.logger.Info("schemas that already exist on s3 are not created again", "schemas", skipped)
	}

	args, env, err := r.restoreArgs(file, PreData, 0)
	if err != nil {
		return err
	}
	args = append([]string{"--use-list=" + list}, args...)
	r.logger.Info("importing pre-data on s3", "tool", r.cfg.Tools.PgRestoreBin)
	return r.run(ctx, r.cfg.Tools.PgRestoreBin, args, env, r.restoreStep("pre-data import", false, nil, nil))
}

// RestorePreDataMissing restores only the pre-data entries from file that do not already exist in
// existing (schemas, extensions, types, domains, sequences, tables, defaults, views, materialized
// views and routines), in one transaction. When nothing is missing, pg_restore is skipped.
func (r *Runner) RestorePreDataMissing(ctx context.Context, file string, existing *ExistingPreData) (int, error) {
	var kept int
	list, skipped, cleanup, err := r.restoreList(ctx, file, func(toc string) (string, []string) {
		var filtered string
		var sk []string
		filtered, sk, kept = filterPreData(toc, existing)
		return filtered, sk
	})
	if err != nil {
		return 0, err
	}
	defer cleanup()
	if kept == 0 {
		r.logger.Debug("all pre-data objects already exist on target, skipping pre-data restore", "skipped", len(skipped))
		return 0, nil
	}

	args, env, err := r.restoreArgs(file, PreData, 0)
	if err != nil {
		return 0, err
	}
	args = append([]string{"--use-list=" + list}, args...)
	r.logger.Info("importing missing pre-data objects on target", "tool", r.cfg.Tools.PgRestoreBin, "restore", kept, "skipped", len(skipped))
	if err := r.run(ctx, r.cfg.Tools.PgRestoreBin, args, env, r.restoreStep("pre-data import", false, nil, nil)); err != nil {
		return 0, err
	}
	return kept, nil
}

// RestorePostData creates the indexes, constraints and triggers on s3 with the given parallelism.
//
// When a previous attempt may have created some of them (a restart, a failed attempt), existing lists
// what s3 already has: those entries are removed from the restore list and only the missing ones are
// created. Dropping and recreating is not an option, because an inherited constraint of a partition
// cannot be dropped on its own. Pass nil on a fresh target.
func (r *Runner) RestorePostData(ctx context.Context, file string, jobs int, existing *ExistingObjects) error {
	args, env, err := r.restoreArgs(file, PostData, jobs)
	if err != nil {
		return err
	}
	// The dump ids of the entries that will be restored, for the progress log.
	var items map[int]bool
	if existing != nil {
		var kept int
		list, skipped, cleanup, err := r.restoreList(ctx, file, func(toc string) (string, []string) {
			filtered, sk := filterPostData(toc, existing)
			kept = countActivePostData(filtered)
			items = postDataItems(filtered)
			return filtered, sk
		})
		if err != nil {
			return err
		}
		defer cleanup()
		if len(skipped) > 0 {
			r.logger.Info("post-data objects that already exist on s3 are not created again", "objects", len(skipped))
		}
		if kept == 0 {
			r.logger.Debug("all post-data objects already exist on target, skipping post-data restore")
			return nil
		}
		args = append([]string{"--use-list=" + list}, args...)
	} else {
		toc, err := r.listTOC(ctx, file)
		if err != nil {
			return err
		}
		items = postDataItems(toc)
	}
	r.logger.Info("importing post-data on s3", "tool", r.cfg.Tools.PgRestoreBin, "jobs", jobs, "skip_existing", existing != nil, "items", len(items))
	return r.run(ctx, r.cfg.Tools.PgRestoreBin, args, env, r.restoreStep("post-data import", jobs > 1, items, isPostDataDesc))
}

// restoreStep describes a run of pg_restore for the progress log.
func (r *Runner) restoreStep(name string, parallel bool, items map[int]bool, counts func(string) bool) step {
	appName, _ := r.restoreSessionName()
	return step{name: name, parallel: parallel, items: items, total: len(items), counts: counts, appName: appName}
}

// ExistingPreData are the pre-data objects that a database already has.
type ExistingPreData struct {
	Schemas    map[string]bool
	Extensions map[string]bool
	Types      map[string]bool
	Domains    map[string]bool
	Sequences  map[string]bool
	Tables     map[string]bool
	Views      map[string]bool
	MatViews   map[string]bool
	// Routines are keyed the way pg_dump names a function, procedure or aggregate in the table of
	// contents: schema.name(argument types), for example public.f(integer, text).
	Routines map[string]bool
	// RoutineComments are keyed the way a COMMENT entry names its routine: schema.name(identity
	// arguments) with argument names, for example public.f(x integer, y text).
	RoutineComments map[string]bool
}

// LoadExistingPreData reads the pre-data object names currently present in the database behind q.
func LoadExistingPreData(ctx context.Context, q pg.Querier) (*ExistingPreData, error) {
	load := func(sql string) (map[string]bool, error) {
		names, err := pg.QueryStrings(ctx, q, sql)
		if err != nil {
			return nil, err
		}
		set := make(map[string]bool, len(names))
		for _, n := range names {
			set[n] = true
		}
		return set, nil
	}
	var (
		ex  ExistingPreData
		err error
	)
	if ex.Schemas, err = load(`SELECT nspname FROM pg_namespace`); err != nil {
		return nil, fmt.Errorf("list schemas on target: %w", err)
	}
	if ex.Extensions, err = load(`SELECT extname FROM pg_extension`); err != nil {
		return nil, fmt.Errorf("list extensions on target: %w", err)
	}
	if ex.Types, err = load(`SELECT n.nspname || '.' || t.typname
FROM pg_type t
JOIN pg_namespace n ON n.oid = t.typnamespace
WHERE t.typtype IN ('e', 'c', 'r', 'm', 'b')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND NOT EXISTS (SELECT 1 FROM pg_class c WHERE c.oid = t.typrelid AND c.relkind IN ('r', 'p', 'v', 'm', 'f'))`); err != nil {
		return nil, fmt.Errorf("list types on target: %w", err)
	}
	if ex.Domains, err = load(`SELECT n.nspname || '.' || t.typname
FROM pg_type t
JOIN pg_namespace n ON n.oid = t.typnamespace
WHERE t.typtype = 'd'
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')`); err != nil {
		return nil, fmt.Errorf("list domains on target: %w", err)
	}
	if ex.Sequences, err = load(`SELECT n.nspname || '.' || c.relname
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'S' AND n.nspname NOT IN ('pg_catalog', 'information_schema')`); err != nil {
		return nil, fmt.Errorf("list sequences on target: %w", err)
	}
	if ex.Tables, err = load(`SELECT n.nspname || '.' || c.relname
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'f') AND n.nspname NOT IN ('pg_catalog', 'information_schema')`); err != nil {
		return nil, fmt.Errorf("list tables on target: %w", err)
	}
	if ex.Views, err = load(`SELECT n.nspname || '.' || c.relname
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'v' AND n.nspname NOT IN ('pg_catalog', 'information_schema')`); err != nil {
		return nil, fmt.Errorf("list views on target: %w", err)
	}
	if ex.MatViews, err = load(`SELECT n.nspname || '.' || c.relname
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'm' AND n.nspname NOT IN ('pg_catalog', 'information_schema')`); err != nil {
		return nil, fmt.Errorf("list materialized views on target: %w", err)
	}
	if ex.RoutineComments, err = load(`SELECT n.nspname || '.' || p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')'
FROM pg_proc p
JOIN pg_namespace n ON n.oid = p.pronamespace
WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')`); err != nil {
		return nil, fmt.Errorf("list routines on target: %w", err)
	}
	if ex.Routines, err = loadRoutineSignatures(ctx, q); err != nil {
		return nil, fmt.Errorf("list routines on target: %w", err)
	}
	return &ex, nil
}

// routineSignaturesSQL names every routine the way pg_dump does in the table of contents of an
// archive (format_function_signature and format_aggregate_signature in pg_dump.c): the argument
// types only, each formatted by format_type(type, NULL) while search_path is empty, so that every
// type outside pg_catalog is schema-qualified. An aggregate without arguments is name(*).
const routineSignaturesSQL = `
SELECT n.nspname || '.' || p.proname || '(' ||
       CASE WHEN p.prokind = 'a' AND p.pronargs = 0 THEN '*'
            ELSE COALESCE((SELECT pg_catalog.string_agg(pg_catalog.format_type(a.t, NULL), ', ' ORDER BY a.i)
                           FROM pg_catalog.unnest(p.proargtypes::pg_catalog.oid[]) WITH ORDINALITY AS a(t, i)), '')
       END || ')'
FROM pg_catalog.pg_proc p
JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')`

// loadRoutineSignatures runs routineSignaturesSQL in a transaction of its own with an empty
// search_path. q must be able to begin a transaction (a pool, a connection or a transaction).
func loadRoutineSignatures(ctx context.Context, q pg.Querier) (map[string]bool, error) {
	b, ok := q.(interface {
		Begin(ctx context.Context) (pgx.Tx, error)
	})
	if !ok {
		return nil, fmt.Errorf("%T cannot begin a transaction", q)
	}
	tx, err := b.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL search_path = ''"); err != nil {
		return nil, err
	}
	names, err := pg.QueryStrings(ctx, tx, routineSignaturesSQL)
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return set, nil
}

// ExistingObjects are the post-data objects that a database already has. Indexes are keyed by
// schema.name, constraints and triggers by schema.table.name.
type ExistingObjects struct {
	Indexes     map[string]bool
	Constraints map[string]bool
	Triggers    map[string]bool
}

// LoadExistingObjects reads the indexes, constraints and triggers of the database behind q.
func LoadExistingObjects(ctx context.Context, q pg.Querier) (*ExistingObjects, error) {
	load := func(sql string) (map[string]bool, error) {
		names, err := pg.QueryStrings(ctx, q, sql)
		if err != nil {
			return nil, err
		}
		set := make(map[string]bool, len(names))
		for _, n := range names {
			set[n] = true
		}
		return set, nil
	}
	var (
		ex  ExistingObjects
		err error
	)
	if ex.Indexes, err = load(`SELECT n.nspname || '.' || c.relname FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('i', 'I')`); err != nil {
		return nil, fmt.Errorf("list the indexes of s3: %w", err)
	}
	if ex.Constraints, err = load(`SELECT n.nspname || '.' || t.relname || '.' || con.conname FROM pg_constraint con
JOIN pg_class t ON t.oid = con.conrelid JOIN pg_namespace n ON n.oid = t.relnamespace`); err != nil {
		return nil, fmt.Errorf("list the constraints of s3: %w", err)
	}
	if ex.Triggers, err = load(`SELECT n.nspname || '.' || t.relname || '.' || tg.tgname FROM pg_trigger tg
JOIN pg_class t ON t.oid = tg.tgrelid JOIN pg_namespace n ON n.oid = t.relnamespace WHERE NOT tg.tgisinternal`); err != nil {
		return nil, fmt.Errorf("list the triggers of s3: %w", err)
	}
	return &ex, nil
}

// TempFile returns the path for the schema archive inside a fresh private directory and a cleanup
// function that removes the directory.
func TempFile() (path string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "gophant-schema-")
	if err != nil {
		return "", nil, fmt.Errorf("create temp dir for the schema dump: %w", err)
	}
	return filepath.Join(dir, "schema.dump"), func() { _ = os.RemoveAll(dir) }, nil
}

// listTOC returns the table of contents of an archive (pg_restore --list).
func (r *Runner) listTOC(ctx context.Context, archive string) (string, error) {
	env, err := r.targetEnv()
	if err != nil {
		return "", err
	}
	var toc, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, r.cfg.Tools.PgRestoreBin, "--list", archive)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = &toc
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s --list failed: %w\n%s", filepath.Base(r.cfg.Tools.PgRestoreBin), err, tail(stderr.String(), maxToolOutput))
	}
	return toc.String(), nil
}

// restoreList writes the table of contents of the archive to a temporary file after transform
// commented out the entries that must not be restored. It returns the file, the entries that were
// removed (as reported by transform) and a cleanup function.
func (r *Runner) restoreList(ctx context.Context, archive string, transform func(toc string) (string, []string)) (file string, skipped []string, cleanup func(), err error) {
	toc, err := r.listTOC(ctx, archive)
	if err != nil {
		return "", nil, nil, err
	}
	filtered, skipped := transform(toc)

	f, err := os.CreateTemp("", "gophant-restore-list-*.txt")
	if err != nil {
		return "", nil, nil, fmt.Errorf("create the restore list: %w", err)
	}
	cleanup = func() { _ = os.Remove(f.Name()) }
	if _, err := f.WriteString(filtered); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, nil, fmt.Errorf("write the restore list: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("write the restore list: %w", err)
	}
	return f.Name(), skipped, cleanup, nil
}

// tocWords returns the words of a pg_restore --list entry after the dump id and the two OIDs, or nil
// for a comment or a malformed line. An entry looks like
//
//	3489; 2606 16466 CONSTRAINT public orders orders_pkey postgres
func tocWords(line string) []string {
	if strings.HasPrefix(line, ";") {
		return nil
	}
	fields := strings.Fields(line)
	if len(fields) < 5 {
		return nil
	}
	return fields[3:]
}

// filterTOC comments out the "SCHEMA - <name>" entries of a pg_restore --list output for the schemas
// in skip. Entries of other types, such as the COMMENT or ACL of the schema, are kept: they apply to
// the schema that already exists.
func filterTOC(toc string, skip map[string]bool) (filtered string, skipped []string) {
	lines := strings.Split(toc, "\n")
	for i, line := range lines {
		w := tocWords(line)
		if len(w) >= 3 && w[0] == "SCHEMA" && w[1] == "-" && skip[w[2]] {
			lines[i] = ";" + line
			skipped = append(skipped, w[2])
		}
	}
	return strings.Join(lines, "\n"), skipped
}

// tocBody returns the portion of a pg_restore --list line after "dumpId; tableOID objOID ", or ""
// for comments and blank lines.
func tocBody(line string) string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, ";") {
		return ""
	}
	// Skip 3 space-separated tokens: dumpId;, tableOID, objOID.
	rest := trimmed
	for range 3 {
		i := strings.IndexAny(rest, " \t")
		if i < 0 {
			return ""
		}
		rest = strings.TrimLeft(rest[i+1:], " \t")
	}
	return rest
}

// tocRoutineKey parses "<DESC> <schema> <name(args)> <owner>" from body and returns "schema.name(args)".
func tocRoutineKey(body, desc string) (string, bool) {
	prefix := desc + " "
	if !strings.HasPrefix(body, prefix) {
		return "", false
	}
	rest := strings.TrimLeft(body[len(prefix):], " \t")
	sp := strings.IndexAny(rest, " \t")
	if sp < 0 {
		return "", false
	}
	schema := rest[:sp]
	rest = strings.TrimLeft(rest[sp+1:], " \t")
	closeParen := strings.LastIndexByte(rest, ')')
	if closeParen < 0 {
		return "", false
	}
	return schema + "." + rest[:closeParen+1], true
}

// isHeaderTOCEntry reports whether w starts with a pg_restore header pseudo-entry that does not
// create a database object on its own.
func isHeaderTOCEntry(w []string) bool {
	if len(w) == 0 {
		return false
	}
	switch w[0] {
	case "ENCODING", "STDSTRINGS", "SEARCHPATH":
		return true
	}
	return false
}

// isPostDataTOCEntry reports whether w starts with a post-data TOC entry description.
// pg_restore --list prints all sections regardless of --section, so filters must distinguish
// pre-data from post-data entries themselves.
func isPostDataTOCEntry(w []string) bool {
	if len(w) == 0 {
		return false
	}
	switch {
	case w[0] == "INDEX": // INDEX and INDEX ATTACH
		return true
	case w[0] == "CONSTRAINT":
		return true
	case w[0] == "FK" && len(w) >= 2 && w[1] == "CONSTRAINT":
		return true
	case w[0] == "TRIGGER", w[0] == "RULE", w[0] == "POLICY", w[0] == "STATISTICS":
		return true
	case w[0] == "ROW" && len(w) >= 2 && w[1] == "SECURITY":
		return true
	case w[0] == "MATERIALIZED" && len(w) >= 3 && w[1] == "VIEW" && w[2] == "DATA":
		return true
	}
	return false
}

// countActivePostData counts remaining uncommented post-data entries in a filtered TOC list.
func countActivePostData(toc string) int {
	n := 0
	for _, line := range strings.Split(toc, "\n") {
		body := tocBody(line)
		if body == "" {
			continue
		}
		if isPostDataTOCEntry(strings.Fields(body)) {
			n++
		}
	}
	return n
}

// filterPreData comments out pre-data TOC entries for objects that already exist in ex, as well as
// post-data entries (which pg_restore --list includes even when restoring --section=pre-data). It
// returns the filtered TOC, the list of skipped pre-data keys, and the number of remaining active
// pre-data entries.
func filterPreData(toc string, ex *ExistingPreData) (filtered string, skipped []string, kept int) {
	lines := strings.Split(toc, "\n")
	for i, line := range lines {
		body := tocBody(line)
		if body == "" {
			continue
		}
		w := strings.Fields(body)
		if isHeaderTOCEntry(w) {
			continue
		}
		if isPostDataTOCEntry(w) {
			lines[i] = ";" + line
			continue
		}
		if len(w) < 2 {
			kept++
			continue
		}
		var exists bool
		var name string
		switch {
		case w[0] == "SCHEMA" && len(w) >= 3 && w[1] == "-":
			name = w[2]
			exists = ex != nil && ex.Schemas[name]
		case w[0] == "EXTENSION" && len(w) >= 3 && w[1] == "-":
			name = w[2]
			exists = ex != nil && ex.Extensions[name]
		case w[0] == "TYPE" && len(w) >= 3:
			name = w[1] + "." + w[2]
			exists = ex != nil && ex.Types[name]
		case w[0] == "DOMAIN" && len(w) >= 3:
			name = w[1] + "." + w[2]
			exists = ex != nil && ex.Domains[name]
		case w[0] == "SEQUENCE" && len(w) >= 5 && w[1] == "OWNED" && w[2] == "BY":
			name = w[3] + "." + w[4]
			exists = ex != nil && ex.Sequences[name]
		case w[0] == "SEQUENCE" && len(w) >= 3:
			name = w[1] + "." + w[2]
			exists = ex != nil && ex.Sequences[name]
		case w[0] == "TABLE" && len(w) >= 4 && w[1] == "ATTACH":
			name = w[2] + "." + w[3]
			exists = ex != nil && ex.Tables[name]
		case w[0] == "TABLE" && len(w) >= 3:
			name = w[1] + "." + w[2]
			exists = ex != nil && ex.Tables[name]
		case w[0] == "FOREIGN" && len(w) >= 4 && w[1] == "TABLE":
			name = w[2] + "." + w[3]
			exists = ex != nil && ex.Tables[name]
		case w[0] == "DEFAULT" && len(w) >= 4:
			name = w[1] + "." + w[2]
			exists = ex != nil && ex.Tables[name]
		case w[0] == "VIEW" && len(w) >= 3:
			name = w[1] + "." + w[2]
			exists = ex != nil && ex.Views[name]
		case w[0] == "MATERIALIZED" && len(w) >= 4 && w[1] == "VIEW":
			name = w[2] + "." + w[3]
			exists = ex != nil && ex.MatViews[name]
		case w[0] == "FUNCTION" || w[0] == "PROCEDURE" || w[0] == "AGGREGATE":
			if k, ok := tocRoutineKey(body, w[0]); ok {
				name = k
				exists = ex != nil && ex.Routines[name]
			}
		case w[0] == "COMMENT" && len(w) >= 4:
			name, exists = commentTargetExists(body, w, ex)
		}
		if exists {
			lines[i] = ";" + line
			skipped = append(skipped, name)
		} else {
			kept++
		}
	}
	return strings.Join(lines, "\n"), skipped, kept
}

func commentTargetExists(body string, w []string, ex *ExistingPreData) (string, bool) {
	if ex == nil {
		return "", false
	}
	schema := w[1]
	switch {
	case schema == "-" && w[2] == "SCHEMA" && len(w) >= 4:
		return "comment:" + w[3], ex.Schemas[w[3]]
	case schema == "-" && w[2] == "EXTENSION" && len(w) >= 4:
		return "comment:" + w[3], ex.Extensions[w[3]]
	case schema == "-" && w[2] == "DATABASE":
		return "comment:database", true
	case w[2] == "TABLE" && len(w) >= 4:
		k := schema + "." + w[3]
		return "comment:" + k, ex.Tables[k]
	case w[2] == "COLUMN" && len(w) >= 4:
		tbl, _, ok := strings.Cut(w[3], ".")
		if ok {
			k := schema + "." + tbl
			return "comment:" + k, ex.Tables[k]
		}
	case w[2] == "VIEW" && len(w) >= 4:
		k := schema + "." + w[3]
		return "comment:" + k, ex.Views[k]
	case w[2] == "MATERIALIZED" && len(w) >= 5 && w[3] == "VIEW":
		k := schema + "." + w[4]
		return "comment:" + k, ex.MatViews[k]
	case w[2] == "SEQUENCE" && len(w) >= 4:
		k := schema + "." + w[3]
		return "comment:" + k, ex.Sequences[k]
	case w[2] == "TYPE" && len(w) >= 4:
		k := schema + "." + w[3]
		return "comment:" + k, ex.Types[k]
	case w[2] == "DOMAIN" && len(w) >= 4:
		k := schema + "." + w[3]
		return "comment:" + k, ex.Domains[k]
	case w[2] == "FUNCTION" || w[2] == "PROCEDURE" || w[2] == "AGGREGATE":
		// "COMMENT <schema> FUNCTION <sig(...)> <owner>"
		prefix := "COMMENT " + schema + " " + w[2] + " "
		if strings.HasPrefix(body, prefix) {
			rest := strings.TrimLeft(body[len(prefix):], " \t")
			if closeParen := strings.LastIndexByte(rest, ')'); closeParen >= 0 {
				k := schema + "." + rest[:closeParen+1]
				return "comment:" + k, ex.RoutineComments[k]
			}
		}
	}
	return "", false
}

// filterPostData comments out the INDEX, CONSTRAINT, FK CONSTRAINT and TRIGGER entries of objects that
// already exist. The other post-data entries (index attachments, rules, policies, materialized view
// refreshes) are kept: an index attachment can be repeated without harm.
func filterPostData(toc string, ex *ExistingObjects) (filtered string, skipped []string) {
	lines := strings.Split(toc, "\n")
	for i, line := range lines {
		w := tocWords(line)
		if len(w) == 0 {
			continue
		}
		var exists bool
		var name string
		switch {
		case w[0] == "INDEX" && len(w) >= 3 && w[1] != "ATTACH":
			name = w[1] + "." + w[2]
			exists = ex.Indexes[name]
		case w[0] == "CONSTRAINT" && len(w) >= 4:
			name = w[1] + "." + w[2] + "." + w[3]
			exists = ex.Constraints[name]
		case w[0] == "FK" && len(w) >= 5 && w[1] == "CONSTRAINT":
			name = w[2] + "." + w[3] + "." + w[4]
			exists = ex.Constraints[name]
		case w[0] == "TRIGGER" && len(w) >= 4:
			name = w[1] + "." + w[2] + "." + w[3]
			exists = ex.Triggers[name]
		}
		if exists {
			lines[i] = ";" + line
			skipped = append(skipped, name)
		}
	}
	return strings.Join(lines, "\n"), skipped
}

func (r *Runner) dumpArgs(file string) (args, env []string, err error) {
	dsn, password, err := pg.SplitPassword(r.cfg.Source.DSN)
	if err != nil {
		return nil, nil, fmt.Errorf("source.dsn: %w", err)
	}
	args = []string{
		"--schema-only",
		"--format=custom",
		"--no-publications",  // the migration publication belongs to s1 only
		"--no-subscriptions", // subscriptions of s1 must not be recreated on s3
		"--no-tablespaces",   // s3 has its own storage layout
	}
	if r.opts.NoOwner {
		args = append(args, "--no-owner")
	}
	if r.opts.NoPrivileges {
		args = append(args, "--no-privileges")
	}
	args = append(args, "--file="+file, "--dbname="+dsn)

	if len(r.opts.IncludeTables) > 0 {
		for _, t := range r.opts.IncludeTables {
			args = append(args, "--table="+t)
		}
		return args, passwordEnv(password), nil
	}

	excluded := make(map[string]bool, len(r.opts.ExcludeSchemas))
	for _, s := range r.opts.ExcludeSchemas {
		if s == "" || excluded[s] {
			continue
		}
		excluded[s] = true
		args = append(args, "--exclude-schema="+s)
	}
	for _, s := range r.cfg.Filter.IncludeSchemas {
		if excluded[s] {
			continue
		}
		args = append(args, "--schema="+s)
	}
	for _, t := range r.cfg.Filter.ExcludeTables {
		args = append(args, "--exclude-table="+t)
	}
	return args, passwordEnv(password), nil
}

// targetEnv returns the environment that carries the target password.
func (r *Runner) targetEnv() ([]string, error) {
	_, password, err := pg.SplitPassword(r.cfg.Target.DSN)
	if err != nil {
		return nil, fmt.Errorf("target.dsn: %w", err)
	}
	return passwordEnv(password), nil
}

func (r *Runner) restoreArgs(file string, section Section, jobs int) (args, env []string, err error) {
	dsn, password, err := pg.SplitPassword(r.cfg.Target.DSN)
	if err != nil {
		return nil, nil, fmt.Errorf("target.dsn: %w", err)
	}
	args = []string{
		"--section=" + string(section),
		"--exit-on-error",
		// One line per item: the progress log follows it (progress.go).
		"--verbose",
	}
	if r.opts.NoOwner {
		args = append(args, "--no-owner")
	}
	if r.opts.NoPrivileges {
		args = append(args, "--no-privileges")
	}
	args = append(args, "--dbname="+dsn)
	if section == PreData {
		args = append(args, "--single-transaction")
	}
	if jobs > 1 {
		args = append(args, "--jobs="+strconv.Itoa(jobs))
	}
	args = append(args, file)
	// The progress log reads the messages of pg_restore, so they must not be translated; and it finds
	// the sessions of pg_restore on the target by their application_name.
	env = append(passwordEnv(password), "LC_MESSAGES=C")
	_, appEnv := r.restoreSessionName()
	return args, append(env, appEnv...), nil
}

func passwordEnv(password string) []string {
	if password == "" {
		return nil
	}
	return []string{"PGPASSWORD=" + password}
}

// run executes a tool and returns its tail of output in the error when it fails. The password is
// passed through the environment so it is never part of the command line or of an error message.
func (r *Runner) run(ctx context.Context, bin string, args, env []string, st step) error {
	t := newTracker(st, r.logger, time.Now)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), env...)
	// The same writer for both: exec then writes from one goroutine only, in order.
	w := &lineWriter{fn: t.line}
	cmd.Stdout = w
	cmd.Stderr = w
	stop := r.watch(ctx, t)
	err := cmd.Run()
	stop()
	w.Flush()
	if err != nil {
		return fmt.Errorf("%s failed: %w\n%s", filepath.Base(bin), err, tail(t.output(), maxToolOutput))
	}
	t.end()
	if out := t.output(); out != "" {
		r.logger.Debug("tool output", "tool", filepath.Base(bin), "output", tail(out, maxToolOutput))
	}
	done, elapsed := t.counts()
	attrs := []any{"duration", roundDuration(elapsed)}
	if st.items != nil || st.counts != nil || done > 0 {
		attrs = append(attrs, "items", done)
	}
	r.logger.Info(st.name+" finished", attrs...)
	return nil
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}
