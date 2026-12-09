package devsync

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/shinession/gophant/internal/catalog"
	"github.com/shinession/gophant/internal/pg"
)

const stageTableName = "_gophant_devsync_stage"

func copyFormat(t catalog.Table) string {
	if t.CopyFormat != "" {
		return string(t.CopyFormat)
	}
	return string(catalog.FormatBinary)
}

func quotedColumnList(names []string) string {
	var b strings.Builder
	for i, n := range names {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(pg.Ident(n))
	}
	return b.String()
}

func parenColumnList(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return " (" + quotedColumnList(names) + ")"
}

// copyFullSQL builds streaming COPY statements for a full-table copy (omitting generated columns).
func copyFullSQL(t catalog.Table) (out, in string) {
	f := copyFormat(t)
	cols := parenColumnList(t.ColumnNames())
	out = fmt.Sprintf("COPY %s%s TO STDOUT (FORMAT %s)", t.Quoted(), cols, f)
	in = fmt.Sprintf("COPY %s%s FROM STDIN (FORMAT %s)", t.Quoted(), cols, f)
	return out, in
}

// copyRecentSQL builds streaming COPY statements that select only the latest tp.MaxRows rows
// ordered by tp.OrderColumn DESC. Nullable order columns include WHERE col IS NOT NULL so standard
// B-tree indexes can be scanned backwards without sorting NULLs first.
func copyRecentSQL(tp TablePlan) (out, in string) {
	t := tp.Source.Table
	f := copyFormat(t)
	names := t.ColumnNames()
	selectCols := quotedColumnList(names)
	if selectCols == "" {
		selectCols = "*"
	}
	where := ""
	if !tp.OrderNotNull {
		where = fmt.Sprintf(" WHERE %s IS NOT NULL", pg.Ident(tp.OrderColumn))
	}
	query := fmt.Sprintf("SELECT %s FROM %s%s ORDER BY %s DESC LIMIT %d",
		selectCols, t.Quoted(), where, pg.Ident(tp.OrderColumn), tp.MaxRows)
	out = fmt.Sprintf("COPY (%s) TO STDOUT (FORMAT %s)", query, f)
	in = fmt.Sprintf("COPY %s%s FROM STDIN (FORMAT %s)", t.Quoted(), parenColumnList(names), f)
	return out, in
}

// sourceBlocksSQL reads, for the table named by $1 (quoted, schema-qualified), its file node, its
// number of blocks and the block size of the server.
const sourceBlocksSQL = `SELECT COALESCE(pg_relation_filenode($1::text::regclass), 0)::bigint,
       pg_relation_size($1::text::regclass) / current_setting('block_size')::bigint,
       current_setting('block_size')::bigint`

// copyBlocksSQL builds streaming COPY statements for the rows stored in source blocks [from, to) of a
// table (to < 0: from block from to the end). A ctid range is read with a TID range scan, so every
// chunk reads only its own blocks. ONLY keeps the rows of inheritance children out, as COPY of a
// table does.
func copyBlocksSQL(t catalog.Table, from, to int64) (out, in string) {
	f := copyFormat(t)
	names := t.ColumnNames()
	where := fmt.Sprintf("ctid >= '(%d,0)'::tid", from)
	if to >= 0 {
		where += fmt.Sprintf(" AND ctid < '(%d,0)'::tid", to)
	}
	query := fmt.Sprintf("SELECT %s FROM ONLY %s WHERE %s", quotedColumnList(names), t.Quoted(), where)
	out = fmt.Sprintf("COPY (%s) TO STDOUT (FORMAT %s)", query, f)
	in = fmt.Sprintf("COPY %s%s FROM STDIN (FORMAT %s)", t.Quoted(), parenColumnList(names), f)
	return out, in
}

// pkColumnDetails returns the primary key columns of t in key order.
func pkColumnDetails(t TableDetail) []ColumnDetail {
	out := make([]ColumnDetail, 0, len(t.PKColumns))
	for _, name := range t.PKColumns {
		if c, ok := t.ColumnByName(name); ok {
			out = append(out, c)
		}
	}
	return out
}

func columnNames(cols []ColumnDetail) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = c.Name
	}
	return out
}

// duplicateKeysSQL selects, as text, every primary key value that the table holds more than once.
func duplicateKeysSQL(t catalog.Table, pk []ColumnDetail) string {
	casts := make([]string, len(pk))
	for i, c := range pk {
		casts[i] = pg.Ident(c.Name) + "::text"
	}
	return fmt.Sprintf("SELECT %s FROM ONLY %s GROUP BY %s HAVING count(*) > 1",
		strings.Join(casts, ", "), t.Quoted(), quotedColumnList(columnNames(pk)))
}

// deleteKeysSQL builds a DELETE of every row whose primary key is one of keys (text values in key
// column order). The keys are passed as one text array per key column.
func deleteKeysSQL(t catalog.Table, pk []ColumnDetail, keys [][]string) (string, []any) {
	casts := make([]string, len(pk))
	arrays := make([]string, len(pk))
	aliases := make([]string, len(pk))
	args := make([]any, len(pk))
	for i, c := range pk {
		alias := "c" + strconv.Itoa(i+1)
		aliases[i] = alias
		casts[i] = "k." + alias + "::" + c.TypeName
		arrays[i] = "$" + strconv.Itoa(i+1) + "::text[]"
		col := make([]string, len(keys))
		for j, k := range keys {
			col[j] = k[i]
		}
		args[i] = col
	}
	sql := fmt.Sprintf("DELETE FROM ONLY %s WHERE (%s) IN (SELECT %s FROM unnest(%s) AS k(%s))",
		t.Quoted(), quotedColumnList(columnNames(pk)), strings.Join(casts, ", "),
		strings.Join(arrays, ", "), strings.Join(aliases, ", "))
	return sql, args
}

// copyKeysSQL builds streaming COPY statements for the rows whose primary key is one of keys. COPY
// takes no parameters, so the keys are written as literals; the source session runs with
// standard_conforming_strings on, which quoteLiteral relies on.
func copyKeysSQL(t catalog.Table, pk []ColumnDetail, keys [][]string) (out, in string) {
	f := copyFormat(t)
	names := t.ColumnNames()
	rows := make([]string, len(keys))
	for j, k := range keys {
		vals := make([]string, len(pk))
		for i, c := range pk {
			vals[i] = quoteLiteral(k[i]) + "::" + c.TypeName
		}
		rows[j] = "(" + strings.Join(vals, ", ") + ")"
	}
	query := fmt.Sprintf("SELECT %s FROM ONLY %s WHERE (%s) IN (VALUES %s)",
		quotedColumnList(names), t.Quoted(), quotedColumnList(columnNames(pk)), strings.Join(rows, ", "))
	out = fmt.Sprintf("COPY (%s) TO STDOUT (FORMAT %s)", query, f)
	in = fmt.Sprintf("COPY %s%s FROM STDIN (FORMAT %s)", t.Quoted(), parenColumnList(names), f)
	return out, in
}

// copyDeltaSQL builds streaming COPY statements that read rows with order_column >= watermark from
// source into a temporary staging table on target. quotedWatermark must be produced by PostgreSQL's
// quote_literal() or quoteLiteral().
func copyDeltaSQL(tp TablePlan, stageTable, quotedWatermark string) (out, in string) {
	t := tp.Source.Table
	f := copyFormat(t)
	names := t.ColumnNames()
	selectCols := quotedColumnList(names)
	query := fmt.Sprintf("SELECT %s FROM %s WHERE %s >= %s::%s",
		selectCols, t.Quoted(), pg.Ident(tp.OrderColumn), quotedWatermark, tp.OrderColType)
	out = fmt.Sprintf("COPY (%s) TO STDOUT (FORMAT %s)", query, f)
	in = fmt.Sprintf("COPY %s%s FROM STDIN (FORMAT %s)", pg.Ident(stageTable), parenColumnList(names), f)
	return out, in
}

// probeWatermarkSQL returns a query that fetches the current maximum non-null order column value as
// text using a single backward index lookup.
func probeWatermarkSQL(tp TablePlan) string {
	where := ""
	if !tp.OrderNotNull {
		where = fmt.Sprintf(" WHERE %s IS NOT NULL", pg.Ident(tp.OrderColumn))
	}
	return fmt.Sprintf("SELECT %s::text FROM %s%s ORDER BY %s DESC LIMIT 1",
		pg.Ident(tp.OrderColumn), tp.Source.Table.Quoted(), where, pg.Ident(tp.OrderColumn))
}

// probeDeltaCountSQL returns a parameterized ($1 = watermark text) query counting rows at or after
// the previous watermark, capped at tp.MaxRows + 1 so large backlogs short-circuit immediately.
func probeDeltaCountSQL(tp TablePlan) string {
	return fmt.Sprintf("SELECT count(*) FROM (SELECT 1 FROM %s WHERE %s >= $1::%s LIMIT %d) _gophant_delta",
		tp.Source.Table.Quoted(), pg.Ident(tp.OrderColumn), tp.OrderColType, tp.MaxRows+1)
}

// createStageSQL creates a transaction-scoped TEMP table matching the table's copyable columns
// (no generated columns, defaults, indexes or constraints).
func createStageSQL(t catalog.Table, stageTable string) string {
	return fmt.Sprintf("CREATE TEMP TABLE %s ON COMMIT DROP AS SELECT %s FROM %s WITH NO DATA",
		pg.Ident(stageTable), quotedColumnList(t.ColumnNames()), t.Quoted())
}

// upsertSQL merges rows from stageTable into tp.Source.Table using its primary key.
func upsertSQL(tp TablePlan, stageTable string) string {
	t := tp.Source.Table
	copyNames := t.ColumnNames()
	cols := quotedColumnList(copyNames)

	pkSet := make(map[string]bool, len(tp.Source.PKColumns))
	for _, pk := range tp.Source.PKColumns {
		pkSet[pk] = true
	}
	var updates []string
	for _, col := range copyNames {
		if pkSet[col] {
			continue
		}
		q := pg.Ident(col)
		updates = append(updates, fmt.Sprintf("%s = EXCLUDED.%s", q, q))
	}

	override := ""
	if tp.Source.HasAlwaysIdentityCopyColumn() {
		override = " OVERRIDING SYSTEM VALUE"
	}
	conflictTarget := quotedColumnList(tp.Source.PKColumns)
	action := "DO NOTHING"
	if len(updates) > 0 {
		action = "DO UPDATE SET " + strings.Join(updates, ", ")
	}
	return fmt.Sprintf("INSERT INTO %s (%s)%s SELECT %s FROM %s ON CONFLICT (%s) %s",
		t.Quoted(), cols, override, cols, pg.Ident(stageTable), conflictTarget, action)
}

// tieBreakPKs returns the primary key columns of tp excluding tp.OrderColumn (preserving PK order)
// so prune cutoff queries break timestamp ties deterministically without repeating OrderColumn.
func tieBreakPKs(tp TablePlan) []ColumnDetail {
	var out []ColumnDetail
	for _, pk := range tp.Source.PKColumns {
		if pk == tp.OrderColumn {
			continue
		}
		if c, ok := tp.Source.ColumnByName(pk); ok {
			out = append(out, c)
		}
	}
	return out
}

// pruneCutoffSQL returns a parameterized ($1 = offset = max_rows - 1) query that reads the cutoff
// (order_col, tie_pk...) tuple as text columns.
func pruneCutoffSQL(tp TablePlan) string {
	ties := tieBreakPKs(tp)
	selectParts := make([]string, 0, 1+len(ties))
	orderParts := make([]string, 0, 1+len(ties))
	selectParts = append(selectParts, pg.Ident(tp.OrderColumn)+"::text")
	orderParts = append(orderParts, pg.Ident(tp.OrderColumn)+" DESC")
	for _, pk := range ties {
		selectParts = append(selectParts, pg.Ident(pk.Name)+"::text")
		orderParts = append(orderParts, pg.Ident(pk.Name)+" DESC")
	}
	where := ""
	if !tp.OrderNotNull {
		where = fmt.Sprintf(" WHERE %s IS NOT NULL", pg.Ident(tp.OrderColumn))
	}
	return fmt.Sprintf("SELECT %s FROM %s%s ORDER BY %s OFFSET $1 LIMIT 1",
		strings.Join(selectParts, ", "), tp.Source.Table.Quoted(), where, strings.Join(orderParts, ", "))
}

// pruneDeleteSQL returns a parameterized DELETE statement that removes all rows strictly older than
// the cutoff tuple ($1 = order_col, $2.. = tie-break PKs) plus NULL order_col rows if nullable.
func pruneDeleteSQL(tp TablePlan) string {
	ties := tieBreakPKs(tp)
	col := pg.Ident(tp.OrderColumn)
	ordParam := "$1::" + tp.OrderColType

	var cond string
	if len(ties) == 0 {
		cond = fmt.Sprintf("%s < %s", col, ordParam)
	} else {
		leftCols := make([]string, len(ties))
		rightParams := make([]string, len(ties))
		for i, pk := range ties {
			leftCols[i] = pg.Ident(pk.Name)
			rightParams[i] = "$" + strconv.Itoa(i+2) + "::" + pk.TypeName
		}
		if len(ties) == 1 {
			cond = fmt.Sprintf("%s < %s OR (%s = %s AND %s < %s)",
				col, ordParam, col, ordParam, leftCols[0], rightParams[0])
		} else {
			cond = fmt.Sprintf("%s < %s OR (%s = %s AND (%s) < (%s))",
				col, ordParam, col, ordParam, strings.Join(leftCols, ", "), strings.Join(rightParams, ", "))
		}
	}
	if !tp.OrderNotNull {
		cond = fmt.Sprintf("(%s) OR %s IS NULL", cond, col)
	}
	return fmt.Sprintf("DELETE FROM %s WHERE %s", tp.Source.Table.Quoted(), cond)
}

// quoteLiteral quotes a string as a PostgreSQL standard-conforming string literal.
func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// alterEnumSQL builds an idempotent ALTER TYPE ... ADD VALUE statement.
func alterEnumSQL(e EnumAddition) string {
	stmt := fmt.Sprintf("ALTER TYPE %s ADD VALUE IF NOT EXISTS %s",
		pg.Qualified(e.Schema, e.Type), quoteLiteral(e.Value))
	if e.Before != "" {
		stmt += " BEFORE " + quoteLiteral(e.Before)
	}
	return stmt
}

// dropRoutineSQL builds DROP FUNCTION/PROCEDURE IF EXISTS ... CASCADE.
func dropRoutineSQL(r RoutineSig) string {
	kind := "FUNCTION"
	if r.Kind == 'p' {
		kind = "PROCEDURE"
	}
	return fmt.Sprintf("DROP %s IF EXISTS %s(%s) CASCADE", kind, pg.Qualified(r.Schema, r.Name), r.IdentityArgs)
}
