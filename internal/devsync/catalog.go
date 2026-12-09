package devsync

import (
	"context"
	"fmt"
	"slices"

	"github.com/shinession/gophant/internal/catalog"
	"github.com/shinession/gophant/internal/config"
	"github.com/shinession/gophant/internal/pg"
)

// ColumnDetail extends catalog.Column with DDL attributes and orderability metadata.
type ColumnDetail struct {
	catalog.Column
	DefaultExpr    string
	Collation      string
	BTreeOrderable bool
}

// ConstraintDef describes one table constraint from pg_constraint.
type ConstraintDef struct {
	Name string
	Type string
	Def  string
}

// TableDetail holds everything devsync needs to inspect, diff, plan and copy one table.
type TableDetail struct {
	Table       catalog.Table
	Columns     []ColumnDetail
	PKColumns   []string
	PartKey     string
	PartBound   string
	Constraints []ConstraintDef
	// Indexes maps non-constraint index name -> pg_get_indexdef().
	Indexes map[string]string
	// Triggers maps non-internal trigger name -> pg_get_triggerdef().
	Triggers map[string]string
	// LeadingBTree maps column name -> names of valid non-partial B-tree indexes whose leading key
	// is that column.
	LeadingBTree map[string][]string
	// Empty is set on a target table that holds no rows. Only the target tables without a
	// devsync_tables record are checked (markEmptyTargets); it is false for every other table.
	Empty bool
}

// ColumnByName looks up one column of the table.
func (t TableDetail) ColumnByName(name string) (ColumnDetail, bool) {
	for _, c := range t.Columns {
		if c.Name == name {
			return c, true
		}
	}
	return ColumnDetail{}, false
}

// HasLeadingBTreeIndex reports whether col has at least one valid non-partial leading B-tree index.
func (t TableDetail) HasLeadingBTreeIndex(col string) bool {
	return len(t.LeadingBTree[col]) > 0
}

// IndexedColumns returns all column names of the table that have a leading B-tree index, sorted.
func (t TableDetail) IndexedColumns() []string {
	out := make([]string, 0, len(t.LeadingBTree))
	for col := range t.LeadingBTree {
		out = append(out, col)
	}
	slices.Sort(out)
	return out
}

// HasAlwaysIdentityCopyColumn reports whether any copyable (non-generated) column is GENERATED ALWAYS AS IDENTITY.
func (t TableDetail) HasAlwaysIdentityCopyColumn() bool {
	for _, c := range t.Table.CopyColumns() {
		if c.Identity == 'a' {
			return true
		}
	}
	return false
}

// QualifiedName identifies a schema-qualified object.
type QualifiedName struct {
	Schema string
	Name   string
}

// FullName returns schema.name.
func (q QualifiedName) FullName() string { return q.Schema + "." + q.Name }

// RoutineSig describes one user function or procedure.
type RoutineSig struct {
	Schema       string
	Name         string
	IdentityArgs string
	Kind         byte // 'f' function, 'p' procedure
	Def          string
}

// Key returns "schema.name(identity_args)", matching pg_restore TOC keys.
func (r RoutineSig) Key() string {
	return fmt.Sprintf("%s.%s(%s)", r.Schema, r.Name, r.IdentityArgs)
}

// ExtensionInfo describes one installed non-plpgsql extension.
type ExtensionInfo struct {
	Name   string
	Schema string
}

// NonTableObjects holds user-defined schemas, extensions, enums, views, materialized views and
// routines in scope, used to detect and apply non-table DDL changes.
type NonTableObjects struct {
	Schemas    []string
	Extensions []ExtensionInfo
	Enums      map[string][]string   // schema.name -> ordered labels
	Views      map[string]string     // schema.name -> pg_get_viewdef
	MatViews   map[string]string     // schema.name -> pg_get_viewdef
	Routines   map[string]RoutineSig // schema.name(args) -> RoutineSig
}

// ExcludedSchemas returns the meta schemas that devsync always excludes from source discovery and
// schema dumps so that an active s1 -> s3 migration's gophant_meta is never touched or copied.
func ExcludedSchemas(cfg *config.Config) []string {
	seen := map[string]bool{"gophant_meta": true}
	out := []string{"gophant_meta"}
	if cfg.Target.MetaSchema != "" && !seen[cfg.Target.MetaSchema] {
		out = append(out, cfg.Target.MetaSchema)
	}
	slices.Sort(out)
	return out
}

// LoadDatabaseTables reads all tables in scope (excluding excludeSchemas) along with their columns,
// copy formats, PKs, constraints, indexes, triggers and B-tree orderability.
func LoadDatabaseTables(ctx context.Context, q pg.Querier, filter *config.Filter, excludeSchemas []string) ([]TableDetail, error) {
	tables, err := catalog.ListTables(ctx, q, filter)
	if err != nil {
		return nil, err
	}
	excluded := make(map[string]bool, len(excludeSchemas))
	for _, s := range excludeSchemas {
		excluded[s] = true
	}
	filtered := make([]catalog.Table, 0, len(tables))
	for _, t := range tables {
		if excluded[t.Schema] {
			continue
		}
		filtered = append(filtered, t)
	}
	if len(filtered) == 0 {
		return nil, nil
	}
	if err := catalog.LoadColumns(ctx, q, filtered); err != nil {
		return nil, err
	}
	userTypes, err := catalog.LoadUserTypes(ctx, q)
	if err != nil {
		return nil, err
	}
	catalog.AssignCopyFormats(filtered, userTypes)

	details := make([]TableDetail, len(filtered))
	byOID := make(map[uint32]int, len(filtered))
	oids := make([]uint32, len(filtered))
	for i, t := range filtered {
		details[i] = TableDetail{
			Table:        t,
			Indexes:      make(map[string]string),
			Triggers:     make(map[string]string),
			LeadingBTree: make(map[string][]string),
		}
		byOID[t.OID] = i
		oids[i] = t.OID
	}

	if err := loadColumnDetails(ctx, q, oids, byOID, details); err != nil {
		return nil, err
	}
	if err := loadPartDefs(ctx, q, oids, byOID, details); err != nil {
		return nil, err
	}
	if err := loadPrimaryKeys(ctx, q, oids, byOID, details); err != nil {
		return nil, err
	}
	if err := loadLeadingBTreeIndexes(ctx, q, oids, byOID, details); err != nil {
		return nil, err
	}
	if err := loadConstraints(ctx, q, oids, byOID, details); err != nil {
		return nil, err
	}
	if err := loadNonConstraintIndexes(ctx, q, oids, byOID, details); err != nil {
		return nil, err
	}
	if err := loadTriggers(ctx, q, oids, byOID, details); err != nil {
		return nil, err
	}
	return details, nil
}

const columnDetailsSQL = `
SELECT a.attrelid::bigint,
       a.attname,
       COALESCE(pg_get_expr(ad.adbin, ad.adrelid), ''),
       COALESCE(c_coll.collname, ''),
       EXISTS (
           SELECT 1 FROM pg_opclass opc
           JOIN pg_am am ON am.oid = opc.opcmethod
           WHERE am.amname = 'btree' AND opc.opcdefault
             AND (
                 opc.opcintype = CASE WHEN t.typtype = 'd' THEN t.typbasetype ELSE t.oid END
                 OR (t.typtype = 'e' AND opc.opcintype = 'anyenum'::regtype)
                 OR (t.typcategory = 'A' AND opc.opcintype = 'anyarray'::regtype)
             )
       ) AS btree_orderable
FROM pg_attribute a
JOIN pg_type t ON t.oid = a.atttypid
LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
LEFT JOIN pg_collation c_coll ON c_coll.oid = a.attcollation AND a.attcollation <> 0 AND a.attcollation <> t.typcollation
WHERE a.attrelid = ANY ($1::oid[])
  AND a.attnum > 0
  AND NOT a.attisdropped
ORDER BY a.attrelid, a.attnum`

func loadColumnDetails(ctx context.Context, q pg.Querier, oids []uint32, byOID map[uint32]int, details []TableDetail) error {
	// Pre-populate from Table.Columns so Column metadata is preserved even if order matches attnum.
	colIndex := make(map[uint32]map[string]int, len(details))
	for i := range details {
		cols := details[i].Table.Columns
		details[i].Columns = make([]ColumnDetail, len(cols))
		idx := make(map[string]int, len(cols))
		for j, c := range cols {
			details[i].Columns[j] = ColumnDetail{Column: c}
			idx[c.Name] = j
		}
		colIndex[details[i].Table.OID] = idx
	}

	rows, err := q.Query(ctx, columnDetailsSQL, oids)
	if err != nil {
		return fmt.Errorf("load column details: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			relOID                   int64
			attName, defExpr, collat string
			orderable                bool
		)
		if err := rows.Scan(&relOID, &attName, &defExpr, &collat, &orderable); err != nil {
			return fmt.Errorf("scan column detail: %w", err)
		}
		ti, ok := byOID[uint32(relOID)]
		if !ok {
			continue
		}
		ci, ok := colIndex[uint32(relOID)][attName]
		if !ok {
			continue
		}
		details[ti].Columns[ci].DefaultExpr = defExpr
		details[ti].Columns[ci].Collation = collat
		details[ti].Columns[ci].BTreeOrderable = orderable
	}
	return rows.Err()
}

func loadPartDefs(ctx context.Context, q pg.Querier, oids []uint32, byOID map[uint32]int, details []TableDetail) error {
	rows, err := q.Query(ctx, `
SELECT c.oid::bigint,
       COALESCE(pg_get_partkeydef(c.oid), ''),
       COALESCE(pg_get_expr(c.relpartbound, c.oid), '')
FROM pg_class c
WHERE c.oid = ANY ($1::oid[])`, oids)
	if err != nil {
		return fmt.Errorf("load partition definitions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			relOID         int64
			partKey, bound string
		)
		if err := rows.Scan(&relOID, &partKey, &bound); err != nil {
			return fmt.Errorf("scan partition definition: %w", err)
		}
		if ti, ok := byOID[uint32(relOID)]; ok {
			details[ti].PartKey = partKey
			details[ti].PartBound = bound
		}
	}
	return rows.Err()
}

func loadPrimaryKeys(ctx context.Context, q pg.Querier, oids []uint32, byOID map[uint32]int, details []TableDetail) error {
	rows, err := q.Query(ctx, `
SELECT i.indrelid::bigint, a.attname
FROM pg_index i
JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord) ON true
JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
WHERE i.indrelid = ANY ($1::oid[])
  AND i.indisprimary
ORDER BY i.indrelid, k.ord`, oids)
	if err != nil {
		return fmt.Errorf("load primary keys: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			relOID int64
			col    string
		)
		if err := rows.Scan(&relOID, &col); err != nil {
			return fmt.Errorf("scan primary key: %w", err)
		}
		if ti, ok := byOID[uint32(relOID)]; ok {
			details[ti].PKColumns = append(details[ti].PKColumns, col)
		}
	}
	return rows.Err()
}

func loadLeadingBTreeIndexes(ctx context.Context, q pg.Querier, oids []uint32, byOID map[uint32]int, details []TableDetail) error {
	rows, err := q.Query(ctx, `
SELECT i.indrelid::bigint, a.attname, c.relname
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_am am ON am.oid = c.relam
JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
WHERE i.indrelid = ANY ($1::oid[])
  AND am.amname = 'btree'
  AND i.indisvalid
  AND i.indisready
  AND i.indpred IS NULL
  AND i.indkey[0] > 0
ORDER BY i.indrelid, a.attname, c.relname`, oids)
	if err != nil {
		return fmt.Errorf("load btree indexes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			relOID       int64
			col, idxName string
		)
		if err := rows.Scan(&relOID, &col, &idxName); err != nil {
			return fmt.Errorf("scan btree index: %w", err)
		}
		if ti, ok := byOID[uint32(relOID)]; ok {
			details[ti].LeadingBTree[col] = append(details[ti].LeadingBTree[col], idxName)
		}
	}
	return rows.Err()
}

func loadConstraints(ctx context.Context, q pg.Querier, oids []uint32, byOID map[uint32]int, details []TableDetail) error {
	rows, err := q.Query(ctx, `
SELECT con.conrelid::bigint, con.conname, con.contype::text, pg_get_constraintdef(con.oid, true)
FROM pg_constraint con
WHERE con.conrelid = ANY ($1::oid[])
ORDER BY con.conrelid, con.conname`, oids)
	if err != nil {
		return fmt.Errorf("load constraints: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			relOID int64
			c      ConstraintDef
		)
		if err := rows.Scan(&relOID, &c.Name, &c.Type, &c.Def); err != nil {
			return fmt.Errorf("scan constraint: %w", err)
		}
		if ti, ok := byOID[uint32(relOID)]; ok {
			details[ti].Constraints = append(details[ti].Constraints, c)
		}
	}
	return rows.Err()
}

func loadNonConstraintIndexes(ctx context.Context, q pg.Querier, oids []uint32, byOID map[uint32]int, details []TableDetail) error {
	rows, err := q.Query(ctx, `
SELECT i.indrelid::bigint, c.relname, pg_get_indexdef(i.indexrelid)
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
WHERE i.indrelid = ANY ($1::oid[])
  AND NOT EXISTS (SELECT 1 FROM pg_constraint con WHERE con.conindid = i.indexrelid)
ORDER BY i.indrelid, c.relname`, oids)
	if err != nil {
		return fmt.Errorf("load non-constraint indexes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			relOID       int64
			idxName, def string
		)
		if err := rows.Scan(&relOID, &idxName, &def); err != nil {
			return fmt.Errorf("scan index: %w", err)
		}
		if ti, ok := byOID[uint32(relOID)]; ok {
			details[ti].Indexes[idxName] = def
		}
	}
	return rows.Err()
}

func loadTriggers(ctx context.Context, q pg.Querier, oids []uint32, byOID map[uint32]int, details []TableDetail) error {
	rows, err := q.Query(ctx, `
SELECT tg.tgrelid::bigint, tg.tgname, pg_get_triggerdef(tg.oid, true)
FROM pg_trigger tg
WHERE tg.tgrelid = ANY ($1::oid[])
  AND NOT tg.tgisinternal
ORDER BY tg.tgrelid, tg.tgname`, oids)
	if err != nil {
		return fmt.Errorf("load triggers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			relOID      int64
			tgName, def string
		)
		if err := rows.Scan(&relOID, &tgName, &def); err != nil {
			return fmt.Errorf("scan trigger: %w", err)
		}
		if ti, ok := byOID[uint32(relOID)]; ok {
			details[ti].Triggers[tgName] = def
		}
	}
	return rows.Err()
}

// LoadNonTableObjects reads user schemas, extensions, enums, views, materialized views and routines
// within filter (excluding system schemas, extension-owned objects and excludeSchemas).
func LoadNonTableObjects(ctx context.Context, q pg.Querier, filter *config.Filter, excludeSchemas []string) (*NonTableObjects, error) {
	var includeSchemas any
	if len(filter.IncludeSchemas) > 0 {
		includeSchemas = filter.IncludeSchemas
	}
	out := &NonTableObjects{
		Enums:    make(map[string][]string),
		Views:    make(map[string]string),
		MatViews: make(map[string]string),
		Routines: make(map[string]RoutineSig),
	}

	// Schemas
	schemas, err := pg.QueryStrings(ctx, q, `
SELECT nspname FROM pg_namespace
WHERE nspname NOT IN ('pg_catalog', 'information_schema')
  AND nspname NOT LIKE 'pg\_toast%'
  AND nspname NOT LIKE 'pg\_temp\_%'
  AND NOT (nspname = ANY ($2::text[]))
  AND ($1::text[] IS NULL OR nspname = ANY ($1::text[]))
ORDER BY nspname`, includeSchemas, excludeSchemas)
	if err != nil {
		return nil, fmt.Errorf("list schemas: %w", err)
	}
	out.Schemas = schemas

	// Extensions (non-plpgsql)
	extRows, err := q.Query(ctx, `
SELECT e.extname, n.nspname
FROM pg_extension e
JOIN pg_namespace n ON n.oid = e.extnamespace
WHERE e.extname <> 'plpgsql'
  AND NOT (n.nspname = ANY ($2::text[]))
  AND ($1::text[] IS NULL OR n.nspname = ANY ($1::text[]))
ORDER BY e.extname`, includeSchemas, excludeSchemas)
	if err != nil {
		return nil, fmt.Errorf("list extensions: %w", err)
	}
	defer extRows.Close()
	for extRows.Next() {
		var e ExtensionInfo
		if err := extRows.Scan(&e.Name, &e.Schema); err != nil {
			return nil, fmt.Errorf("scan extension: %w", err)
		}
		out.Extensions = append(out.Extensions, e)
	}
	if err := extRows.Err(); err != nil {
		return nil, fmt.Errorf("list extensions: %w", err)
	}

	// Enums
	enumRows, err := q.Query(ctx, `
SELECT n.nspname, t.typname, e.enumlabel
FROM pg_type t
JOIN pg_namespace n ON n.oid = t.typnamespace
JOIN pg_enum e ON e.enumtypid = t.oid
WHERE t.typtype = 'e'
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND n.nspname NOT LIKE 'pg\_toast%'
  AND n.nspname NOT LIKE 'pg\_temp\_%'
  AND NOT (n.nspname = ANY ($2::text[]))
  AND ($1::text[] IS NULL OR n.nspname = ANY ($1::text[]))
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_type'::regclass AND d.objid = t.oid AND d.deptype = 'e')
ORDER BY n.nspname, t.typname, e.enumsortorder`, includeSchemas, excludeSchemas)
	if err != nil {
		return nil, fmt.Errorf("list enums: %w", err)
	}
	defer enumRows.Close()
	for enumRows.Next() {
		var sch, typ, lbl string
		if err := enumRows.Scan(&sch, &typ, &lbl); err != nil {
			return nil, fmt.Errorf("scan enum: %w", err)
		}
		k := sch + "." + typ
		out.Enums[k] = append(out.Enums[k], lbl)
	}
	if err := enumRows.Err(); err != nil {
		return nil, fmt.Errorf("list enums: %w", err)
	}

	// Views and Materialized Views
	viewRows, err := q.Query(ctx, `
SELECT n.nspname, c.relname, c.relkind::text, pg_get_viewdef(c.oid, true)
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('v', 'm')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND n.nspname NOT LIKE 'pg\_toast%'
  AND n.nspname NOT LIKE 'pg\_temp\_%'
  AND NOT (n.nspname = ANY ($2::text[]))
  AND ($1::text[] IS NULL OR n.nspname = ANY ($1::text[]))
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
ORDER BY n.nspname, c.relname`, includeSchemas, excludeSchemas)
	if err != nil {
		return nil, fmt.Errorf("list views: %w", err)
	}
	defer viewRows.Close()
	for viewRows.Next() {
		var sch, name, kind, def string
		if err := viewRows.Scan(&sch, &name, &kind, &def); err != nil {
			return nil, fmt.Errorf("scan view: %w", err)
		}
		k := sch + "." + name
		if kind == "m" {
			out.MatViews[k] = def
		} else {
			out.Views[k] = def
		}
	}
	if err := viewRows.Err(); err != nil {
		return nil, fmt.Errorf("list views: %w", err)
	}

	// Functions and Procedures (skip aggregates and internal/C functions where pg_get_functiondef errors)
	procRows, err := q.Query(ctx, `
SELECT n.nspname, p.proname, pg_get_function_identity_arguments(p.oid), p.prokind::text, pg_get_functiondef(p.oid)
FROM pg_proc p
JOIN pg_namespace n ON n.oid = p.pronamespace
JOIN pg_language l ON l.oid = p.prolang
WHERE p.prokind IN ('f', 'p')
  AND l.lanname NOT IN ('internal', 'c')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND n.nspname NOT LIKE 'pg\_toast%'
  AND n.nspname NOT LIKE 'pg\_temp\_%'
  AND NOT (n.nspname = ANY ($2::text[]))
  AND ($1::text[] IS NULL OR n.nspname = ANY ($1::text[]))
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
ORDER BY n.nspname, p.proname`, includeSchemas, excludeSchemas)
	if err != nil {
		return nil, fmt.Errorf("list routines: %w", err)
	}
	defer procRows.Close()
	for procRows.Next() {
		var (
			r    RoutineSig
			kind string
		)
		if err := procRows.Scan(&r.Schema, &r.Name, &r.IdentityArgs, &kind, &r.Def); err != nil {
			return nil, fmt.Errorf("scan routine: %w", err)
		}
		r.Kind = kind[0]
		out.Routines[r.Key()] = r
	}
	if err := procRows.Err(); err != nil {
		return nil, fmt.Errorf("list routines: %w", err)
	}

	return out, nil
}

// SourceMigrationStage performs a best-effort read-only check for gophant_meta.sync_state on the
// source database so devsync can warn if an s1 -> s3 migration is currently mid-SNAPSHOT.
func SourceMigrationStage(ctx context.Context, q pg.Querier) string {
	var exists bool
	if err := q.QueryRow(ctx, `SELECT to_regclass('gophant_meta.sync_state') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		return ""
	}
	var stage string
	if err := q.QueryRow(ctx, `SELECT stage FROM gophant_meta.sync_state WHERE id = 1`).Scan(&stage); err != nil {
		return ""
	}
	return stage
}

// AvailableExtensions returns the set of extensions available for installation on q.
func AvailableExtensions(ctx context.Context, q pg.Querier) (map[string]bool, error) {
	names, err := pg.QueryStrings(ctx, q, `SELECT name FROM pg_available_extensions`)
	if err != nil {
		return nil, fmt.Errorf("list available extensions on target: %w", err)
	}
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out, nil
}
