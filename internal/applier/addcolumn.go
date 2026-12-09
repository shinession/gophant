package applier

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/shinession/gophant/internal/cdc"
	"github.com/shinession/gophant/internal/pg"
)

// A column that s1 adds while the stream runs (ALTER TABLE ... ADD COLUMN) is not part of logical
// replication: the next change of that table simply carries one more column. Instead of stopping
// with "schema drift", the applier adds the column on s3 with the definition that s1 has, inside the
// s3 transaction of the batch, and goes on. What cannot be reproduced on s3 (values that s1 wrote
// into the existing rows when the column was added, identity and generated columns) is added as a
// plain column and logged as a warning; gophant verify shows the rows that differ. A column that may
// have been renamed or replaced on s1 is never guessed: the replay stops as before.

// addColumnLockTimeout bounds the wait for the lock that ADD COLUMN needs on s3. A long query on s3
// would otherwise hold up the stream, and every later reader of the table would queue behind the
// waiting ALTER. The timeout (SQLSTATE 55P03) is transient: sync retries the batch after a backoff.
// A variable only so that the test can shorten it.
var addColumnLockTimeout = "10s"

// SourceCatalog reads column definitions from s1. A *pgxpool.Pool of the source satisfies it.
type SourceCatalog interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// SourceColumn is the definition on s1 of a column that s3 lacks.
type SourceColumn struct {
	Name string
	// Found is false when s1 no longer has the column (dropped or renamed since the change was
	// written); Type then comes from the type of the relation message, without type modifier.
	Found bool
	// Type is format_type() on s1, e.g. "integer" or "character varying(20)". Names outside
	// pg_catalog are schema-qualified.
	Type string
	// Collation is the qualified collation when it differs from the default of the type, else "".
	Collation string
	NotNull   bool
	// Default is the current default expression on s1 (pg_get_expr), "" when there is none.
	Default string
	// HasMissing tells that the rows which existed before the column was added read a stored value
	// on s1 (attmissingval: ADD COLUMN with a non-volatile default). Missing is that value as an SQL
	// literal, "" when it could not be read.
	HasMissing bool
	Missing    string
	// Identity is attidentity ("a", "d" or ""), Generated is attgenerated ("s" or "").
	Identity  string
	Generated string
}

// columnChange is one statement that completes an added column. It runs in a savepoint: when it
// fails, OnFail (if any) runs instead and the failure is logged; the replay goes on.
type columnChange struct {
	SQL    string
	OnFail string
	What   string
}

// addColumnPlan is what s3 runs for one missing column.
type addColumnPlan struct {
	Add       string
	FollowUps []columnChange
	Warnings  []string
}

// planAddColumn builds the statements that give s3 the column that s1 has. The rows that existed
// before the column was added get the value they read on s1 (the missing value) through the DEFAULT
// of ADD COLUMN, which stores it without rewriting the table; the current default of s1 is set
// afterwards, so rows written on s3 after the cutover get it too. ADD COLUMN appends, on s1 as on
// s3, so the column order stays the same.
func planAddColumn(table string, c SourceColumn) addColumnPlan {
	col := pg.Ident(c.Name)
	var p addColumnPlan
	add := "ALTER TABLE " + table + " ADD COLUMN IF NOT EXISTS " + col + " " + c.Type
	if c.Collation != "" {
		add += " COLLATE " + c.Collation
	}
	if !c.Found {
		p.Add = add
		p.Warnings = append(p.Warnings, "s1 no longer has this column (dropped or renamed after the change was written): "+
			"it was added with the type of the change message, without type modifier, collation, default or NOT NULL")
		return p
	}
	special := c.Identity != "" || c.Generated != ""
	usedMissing := c.HasMissing && c.Missing != "" && !special
	if usedMissing {
		add += " DEFAULT " + c.Missing
	}
	p.Add = add

	if special {
		kind := "an identity column"
		if c.Generated != "" {
			kind = "a generated column"
		}
		p.Warnings = append(p.Warnings, "on s1 it is "+kind+", on s3 it was added as a plain column: the rows that existed before it was added hold NULL on s3. "+
			"Make it the same on s3 and correct those rows before the cutover (gophant verify shows them)")
		return p
	}

	alter := "ALTER TABLE " + table + " ALTER COLUMN " + col
	switch {
	case c.Default != "":
		ch := columnChange{SQL: alter + " SET DEFAULT " + c.Default, What: "the default " + c.Default}
		if usedMissing {
			// Do not leave the value of the old rows behind as the default of new rows.
			ch.OnFail = alter + " DROP DEFAULT"
		}
		p.FollowUps = append(p.FollowUps, ch)
	case usedMissing:
		p.FollowUps = append(p.FollowUps, columnChange{SQL: alter + " DROP DEFAULT", What: "removing the default used for the existing rows"})
	}
	if c.NotNull {
		p.FollowUps = append(p.FollowUps, columnChange{SQL: alter + " SET NOT NULL", What: "NOT NULL"})
	}
	switch {
	case c.HasMissing && c.Missing == "":
		p.Warnings = append(p.Warnings, "the value that the rows which existed before the column was added read on s1 could not be read "+
			"(or differs between partitions): they hold NULL on s3 (gophant verify shows them)")
	case !c.HasMissing && c.Default != "":
		p.Warnings = append(p.Warnings, "the rows that existed before the column was added hold NULL on s3; if s1 filled them when the column was added "+
			"(a volatile default such as now() or nextval()), or s1 rewrote the table before the stream reached the change, they differ (gophant verify shows them)")
	}
	return p
}

// missingColumns returns the indexes of the relation columns that the table of s3 lacks.
func missingColumns(rel *cdc.Relation, tm *TableMeta) []int {
	var out []int
	for i, c := range rel.Columns {
		if _, ok := tm.Columns[c.Name]; !ok {
			out = append(out, i)
		}
	}
	return out
}

// unpublishedColumns returns the columns of s3 that the relation does not carry, sorted. Generated
// columns are left out: s1 does not publish them.
func unpublishedColumns(rel *cdc.Relation, tm *TableMeta) []string {
	carried := make(map[string]bool, len(rel.Columns))
	for _, c := range rel.Columns {
		carried[c.Name] = true
	}
	var out []string
	for name, cm := range tm.Columns {
		if !carried[name] && !cm.Generated {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// driftError is the error for columns of s1 that s3 lacks and that are not added automatically.
func driftError(rel *cdc.Relation, missing []int, extra []string) error {
	names := make([]string, len(missing))
	for i, k := range missing {
		names[i] = rel.Columns[k].Name
	}
	if len(extra) == 0 {
		return fmt.Errorf("schema drift: column(s) %s of %s exist on s1 but not on s3", quoteList(names), rel.FullName())
	}
	return fmt.Errorf("schema drift: column(s) %s of %s exist on s1 but not on s3, and s3 has column(s) %s that s1 does not publish: "+
		"this looks like a renamed or replaced column, which is not followed automatically; "+
		"rename, add or drop the columns on s3 so that they match s1, then start sync again",
		quoteList(names), rel.FullName(), quoteList(extra))
}

func quoteList(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = fmt.Sprintf("%q", n)
	}
	return strings.Join(q, ", ")
}

const sourceColumnSQL = `
SELECT format_type(a.atttypid, a.atttypmod),
       CASE WHEN a.attcollation <> 0 AND a.attcollation <> t.typcollation
            THEN quote_ident(cn.nspname) || '.' || quote_ident(co.collname) ELSE '' END,
       a.attnotnull,
       CASE WHEN a.attgenerated = '' THEN COALESCE(pg_get_expr(d.adbin, d.adrelid), '') ELSE '' END,
       EXISTS (SELECT 1 FROM pg_attribute l
               WHERE l.attrelid IN (SELECT a.attrelid UNION ALL SELECT relid FROM pg_partition_tree(a.attrelid::regclass) WHERE isleaf)
                 AND l.attname = a.attname AND l.atthasmissing AND NOT l.attisdropped),
       a.attidentity::text,
       a.attgenerated::text
FROM pg_attribute a
JOIN pg_type t ON t.oid = a.atttypid
LEFT JOIN pg_collation co ON co.oid = a.attcollation
LEFT JOIN pg_namespace cn ON cn.oid = co.collnamespace
LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
WHERE a.attrelid = to_regclass($1) AND a.attname = $2 AND a.attnum > 0 AND NOT a.attisdropped`

// The value of the old rows is stored where the rows are: in the table itself, or in every partition
// of a partitioned root (pg_partition_tree returns nothing for an ordinary table, so the table is
// named as well). It is a one-element array of the column type; its text form is read back as a text
// array, which works for scalar and composite types. Anything else gives NULL or an error, which the
// caller reports as "could not be read".
const sourceMissingSQL = `
SELECT quote_literal((a.attmissingval::text::text[])[1])
FROM pg_attribute a
WHERE a.attrelid IN (SELECT to_regclass($1) UNION ALL SELECT relid FROM pg_partition_tree(to_regclass($1)) WHERE isleaf)
  AND a.attname = $2 AND a.atthasmissing AND NOT a.attisdropped`

// readSourceColumn reads the definition of a column on s1. It runs in a read-only transaction with
// search_path = pg_catalog, so every type, collation and default expression comes out qualified and
// means the same on s3 whatever the search_path there is.
func readSourceColumn(ctx context.Context, src SourceCatalog, rel *cdc.Relation, col cdc.RelColumn) (SourceColumn, error) {
	tx, err := src.Begin(ctx)
	if err != nil {
		return SourceColumn{}, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION READ ONLY"); err != nil {
		return SourceColumn{}, err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL search_path = pg_catalog"); err != nil {
		return SourceColumn{}, err
	}

	name := pg.Qualified(rel.Schema, rel.Name)
	c := SourceColumn{Name: col.Name, Found: true}
	err = tx.QueryRow(ctx, sourceColumnSQL, name, col.Name).Scan(&c.Type, &c.Collation, &c.NotNull, &c.Default, &c.HasMissing, &c.Identity, &c.Generated)
	if errors.Is(err, pgx.ErrNoRows) {
		c = SourceColumn{Name: col.Name}
		if err := tx.QueryRow(ctx, "SELECT format_type($1::oid, NULL)", col.TypeOID).Scan(&c.Type); err != nil {
			return SourceColumn{}, fmt.Errorf("read the type %d: %w", col.TypeOID, err)
		}
		return c, nil
	}
	if err != nil {
		return SourceColumn{}, err
	}
	if c.HasMissing {
		// A failure here is not fatal: the column is still added, with a warning. The savepoint keeps
		// the transaction usable.
		if sp, err := tx.Begin(ctx); err == nil {
			if lits, err := queryNullableStrings(ctx, sp, sourceMissingSQL, name, col.Name); err == nil {
				c.Missing = sameValue(lits)
			}
			_ = sp.Rollback(ctx)
		}
	}
	return c, nil
}

func queryNullableStrings(ctx context.Context, q pg.Querier, sql string, args ...any) ([]*string, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*string
	for rows.Next() {
		var s *string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// sameValue returns the value that every partition stores for the old rows, or "" when there is
// none, one of them could not be read, or the partitions disagree.
func sameValue(lits []*string) string {
	if len(lits) == 0 || lits[0] == nil {
		return ""
	}
	for _, l := range lits[1:] {
		if l == nil || *l != *lits[0] {
			return ""
		}
	}
	return *lits[0]
}

// tableFor returns the s3 definition of the table of a change. When the change carries columns that
// s3 lacks, they are added first.
func (a *Applier) tableFor(ctx context.Context, w *batchWriter, rel *cdc.Relation) (*TableMeta, error) {
	tm, err := a.tableMeta(ctx, w.tx, rel)
	if err != nil {
		return nil, err
	}
	if len(missingColumns(rel, tm)) == 0 {
		return tm, nil
	}
	return a.addMissingColumns(ctx, w, rel)
}

// addMissingColumns adds the columns of rel that s3 lacks, in the s3 transaction of the batch: the
// columns, the rows and applied_lsn are committed together or not at all. The cache of table
// definitions is refreshed inside this transaction; when the transaction fails the applier ends and
// the next attempt starts with an empty cache.
func (a *Applier) addMissingColumns(ctx context.Context, w *batchWriter, rel *cdc.Relation) (*TableMeta, error) {
	key := rel.FullName()
	// The cached definition may predate a column that was added on s3 by hand: read it again.
	delete(a.tables, key)
	tm, err := a.tableMeta(ctx, w.tx, rel)
	if err != nil {
		return nil, err
	}
	missing := missingColumns(rel, tm)
	if len(missing) == 0 {
		return tm, nil
	}
	if extra := unpublishedColumns(rel, tm); len(extra) > 0 || a.src == nil {
		return nil, driftError(rel, missing, extra)
	}

	// The statements queued before go first: rows written before the column was added must see the
	// value of the existing rows, not the default that is set afterwards.
	if err := w.flush(ctx); err != nil {
		return nil, err
	}
	if _, err := w.tx.Exec(ctx, "SET LOCAL lock_timeout = '"+addColumnLockTimeout+"'"); err != nil {
		return nil, fmt.Errorf("set lock_timeout on s3: %w", err)
	}
	table := pg.Qualified(rel.Schema, rel.Name)
	for _, i := range missing {
		col := rel.Columns[i]
		def, err := readSourceColumn(ctx, a.src, rel, col)
		if err != nil {
			return nil, fmt.Errorf("schema drift: column %q of %s exists on s1 but not on s3, and its definition could not be read from s1: %w", col.Name, key, err)
		}
		plan := planAddColumn(table, def)
		a.logger.Info("adding a column on s3 that was added on s1", "table", key, "column", col.Name, "statement", plan.Add)
		if _, err := w.tx.Exec(ctx, plan.Add); err != nil {
			return nil, fmt.Errorf("add column %q of %s on s3 (%s): %w", col.Name, key, plan.Add, err)
		}
		for _, ch := range plan.FollowUps {
			if err := runColumnChange(ctx, w.tx, ch); err != nil {
				a.logger.Warn("the added column differs from s1", "table", key, "column", col.Name, "not_copied", ch.What, "error", err)
			}
		}
		for _, msg := range plan.Warnings {
			a.logger.Warn("the added column differs from s1", "table", key, "column", col.Name, "reason", msg)
		}
		a.Stats.ColumnsAdded.Add(1)
	}
	if _, err := w.tx.Exec(ctx, "SET LOCAL lock_timeout = 0"); err != nil {
		return nil, fmt.Errorf("reset lock_timeout on s3: %w", err)
	}

	// Read the table again. Should a column still be missing, the statement builder reports it.
	delete(a.tables, key)
	return a.tableMeta(ctx, w.tx, rel)
}

// runColumnChange runs one completing statement in a savepoint. On failure the savepoint is rolled
// back, OnFail runs (also in a savepoint) and the first error is returned for the log.
func runColumnChange(ctx context.Context, tx pgx.Tx, ch columnChange) error {
	err := execInSavepoint(ctx, tx, ch.SQL)
	if err == nil {
		return nil
	}
	if ch.OnFail != "" {
		if err2 := execInSavepoint(ctx, tx, ch.OnFail); err2 != nil {
			return fmt.Errorf("%w; then %s failed too: %v", err, ch.OnFail, err2)
		}
	}
	return err
}

func execInSavepoint(ctx context.Context, tx pgx.Tx, sql string) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	if _, err := sp.Exec(ctx, sql); err != nil {
		if rbErr := sp.Rollback(ctx); rbErr != nil {
			return fmt.Errorf("%w (rollback to savepoint: %v)", err, rbErr)
		}
		return err
	}
	return sp.Commit(ctx)
}
