// Package devsync synchronizes databases, schemas and size-capped data from a source server (such
// as s3) to a developer database without replication slots or publications.
package devsync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shinession/gophant/internal/pg"
)

// Sync modes persisted in devsync_tables.sync_mode.
const (
	ModeFull   = "full"
	ModeRecent = "recent"
)

// TableRecord is one row of <meta_schema>.devsync_tables on the target database.
type TableRecord struct {
	Schema        string
	Name          string
	SyncMode      string
	OrderColumn   string
	OrderColType  string
	WatermarkText string
	HasWatermark  bool
	SchemaHash    string
	RowsSynced    int64
	RowsPruned    int64
	LastSyncedAt  time.Time
}

// FullName returns schema.name.
func (r TableRecord) FullName() string { return r.Schema + "." + r.Name }

// MetaStore persists devsync table state on the target database. Source databases are never written.
type MetaStore struct {
	schema string
}

// NewMetaStore creates a MetaStore targeting the given meta schema name.
func NewMetaStore(schema string) *MetaStore {
	return &MetaStore{schema: schema}
}

func (m *MetaStore) table() string {
	return pg.Qualified(m.schema, "devsync_tables")
}

func (m *MetaStore) progressTable() string {
	return pg.Qualified(m.schema, "devsync_progress")
}

// Ensure creates the meta schema and the devsync_tables and devsync_progress tables if they do not
// exist yet.
func (m *MetaStore) Ensure(ctx context.Context, q pg.Querier) error {
	stmts := []string{
		fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS %s`, pg.Ident(m.schema)),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
    schema_name     TEXT NOT NULL,
    table_name      TEXT NOT NULL,
    schema_hash     TEXT NOT NULL,
    target_relid    BIGINT,
    source_filenode BIGINT,
    next_block      BIGINT NOT NULL DEFAULT 0,
    rows_copied     BIGINT NOT NULL DEFAULT 0,
    resumed         BOOLEAN NOT NULL DEFAULT false,
    data_done       BOOLEAN NOT NULL DEFAULT false,
    started_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (schema_name, table_name)
)`, m.progressTable()),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
    schema_name    TEXT NOT NULL,
    table_name     TEXT NOT NULL,
    sync_mode      TEXT NOT NULL,
    order_column   TEXT,
    order_col_type TEXT,
    watermark_text TEXT,
    schema_hash    TEXT NOT NULL,
    rows_synced    BIGINT NOT NULL DEFAULT 0,
    rows_pruned    BIGINT NOT NULL DEFAULT 0,
    last_synced_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (schema_name, table_name)
)`, m.table()),
	}
	for _, stmt := range stmts {
		if _, err := q.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("initialize devsync metadata in %s: %w", m.schema, err)
		}
	}
	return nil
}

// List reads all recorded tables from devsync_tables. If the metadata table does not exist yet on
// target (for example during --dry-run against an empty or pre-existing database), it returns an
// empty map without creating anything.
func (m *MetaStore) List(ctx context.Context, q pg.Querier) (map[string]TableRecord, error) {
	var exists bool
	if err := q.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, m.table()).Scan(&exists); err != nil {
		return nil, fmt.Errorf("check devsync metadata table: %w", err)
	}
	out := make(map[string]TableRecord)
	if !exists {
		return out, nil
	}
	rows, err := q.Query(ctx, fmt.Sprintf(`
SELECT schema_name, table_name, sync_mode,
       COALESCE(order_column, ''), COALESCE(order_col_type, ''),
       watermark_text, schema_hash, rows_synced, rows_pruned, last_synced_at
FROM %s`, m.table()))
	if err != nil {
		return nil, fmt.Errorf("read devsync_tables: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r  TableRecord
			wm *string
		)
		if err := rows.Scan(&r.Schema, &r.Name, &r.SyncMode, &r.OrderColumn, &r.OrderColType,
			&wm, &r.SchemaHash, &r.RowsSynced, &r.RowsPruned, &r.LastSyncedAt); err != nil {
			return nil, fmt.Errorf("scan devsync_tables: %w", err)
		}
		if wm != nil {
			r.WatermarkText = *wm
			r.HasWatermark = true
		}
		out[r.FullName()] = r
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read devsync_tables: %w", err)
	}
	return out, nil
}

// Upsert inserts or updates the state row for one table.
func (m *MetaStore) Upsert(ctx context.Context, q pg.Querier, r TableRecord) error {
	var orderCol, orderType, watermark *string
	if r.OrderColumn != "" {
		orderCol = &r.OrderColumn
	}
	if r.OrderColType != "" {
		orderType = &r.OrderColType
	}
	if r.HasWatermark {
		watermark = &r.WatermarkText
	}
	_, err := q.Exec(ctx, fmt.Sprintf(`
INSERT INTO %s (schema_name, table_name, sync_mode, order_column, order_col_type, watermark_text, schema_hash, rows_synced, rows_pruned, last_synced_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now())
ON CONFLICT (schema_name, table_name) DO UPDATE SET
    sync_mode      = EXCLUDED.sync_mode,
    order_column   = EXCLUDED.order_column,
    order_col_type = EXCLUDED.order_col_type,
    watermark_text = EXCLUDED.watermark_text,
    schema_hash    = EXCLUDED.schema_hash,
    rows_synced    = EXCLUDED.rows_synced,
    rows_pruned    = EXCLUDED.rows_pruned,
    last_synced_at = now()`, m.table()),
		r.Schema, r.Name, r.SyncMode, orderCol, orderType, watermark, r.SchemaHash, r.RowsSynced, r.RowsPruned)
	if err != nil {
		return fmt.Errorf("update devsync_tables for %s: %w", r.FullName(), err)
	}
	return nil
}

// Delete removes one table's metadata row (after dropping a table removed from source).
func (m *MetaStore) Delete(ctx context.Context, q pg.Querier, schema, name string) error {
	if _, err := q.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE schema_name = $1 AND table_name = $2`, m.table()), schema, name); err != nil {
		return fmt.Errorf("delete devsync_tables row for %s.%s: %w", schema, name, err)
	}
	return nil
}

// ProgressRecord is one row of <meta_schema>.devsync_progress: the state of a chunked full copy
// into a target table that was created or rebuilt by devsync. Every chunk of rows commits together
// with its progress row, so the row always describes exactly what the target table holds.
type ProgressRecord struct {
	Schema     string
	Name       string
	SchemaHash string
	// TargetOID is the OID of the target table the rows are copied into. A table that was dropped
	// and created again has another OID, so its progress no longer applies.
	TargetOID uint32
	// SourceFilenode is pg_relation_filenode() of the source table when copying began (0 before the
	// first chunk). VACUUM FULL, CLUSTER and TRUNCATE give the table a new file and new row
	// positions, so the copy has to start again.
	SourceFilenode int64
	// NextBlock is the first source block that has not been copied yet.
	NextBlock  int64
	RowsCopied int64
	// Resumed is set when the rows come from more than one run (more than one source snapshot).
	Resumed bool
	// DataDone is set when every row is copied; indexes and constraints may still be missing.
	DataDone  bool
	StartedAt time.Time
	UpdatedAt time.Time
}

// FullName returns schema.name.
func (r ProgressRecord) FullName() string { return r.Schema + "." + r.Name }

const progressColumns = `schema_name, table_name, schema_hash, COALESCE(target_relid, 0), COALESCE(source_filenode, 0),
       next_block, rows_copied, resumed, data_done, started_at, updated_at`

func scanProgress(row pgx.Row) (ProgressRecord, error) {
	var (
		r   ProgressRecord
		oid int64
	)
	err := row.Scan(&r.Schema, &r.Name, &r.SchemaHash, &oid, &r.SourceFilenode,
		&r.NextBlock, &r.RowsCopied, &r.Resumed, &r.DataDone, &r.StartedAt, &r.UpdatedAt)
	r.TargetOID = uint32(oid)
	return r, err
}

// ListProgress reads every row of devsync_progress. Like List it returns an empty map without
// creating anything when the table does not exist yet.
func (m *MetaStore) ListProgress(ctx context.Context, q pg.Querier) (map[string]ProgressRecord, error) {
	var exists bool
	if err := q.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, m.progressTable()).Scan(&exists); err != nil {
		return nil, fmt.Errorf("check devsync progress table: %w", err)
	}
	out := make(map[string]ProgressRecord)
	if !exists {
		return out, nil
	}
	rows, err := q.Query(ctx, fmt.Sprintf(`SELECT %s FROM %s`, progressColumns, m.progressTable()))
	if err != nil {
		return nil, fmt.Errorf("read devsync_progress: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanProgress(rows)
		if err != nil {
			return nil, fmt.Errorf("scan devsync_progress: %w", err)
		}
		out[r.FullName()] = r
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read devsync_progress: %w", err)
	}
	return out, nil
}

// GetProgress reads the progress row of one table.
func (m *MetaStore) GetProgress(ctx context.Context, q pg.Querier, schema, name string) (ProgressRecord, bool, error) {
	r, err := scanProgress(q.QueryRow(ctx, fmt.Sprintf(`SELECT %s FROM %s WHERE schema_name = $1 AND table_name = $2`,
		progressColumns, m.progressTable()), schema, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return ProgressRecord{}, false, nil
	}
	if err != nil {
		return ProgressRecord{}, false, fmt.Errorf("read devsync_progress for %s.%s: %w", schema, name, err)
	}
	return r, true, nil
}

// StartProgress records that the rows of schema.name are about to be copied from the beginning into
// the (empty) target table of that name, replacing any earlier progress row of the table.
func (m *MetaStore) StartProgress(ctx context.Context, q pg.Querier, schema, name, schemaHash string) error {
	_, err := q.Exec(ctx, fmt.Sprintf(`
INSERT INTO %s (schema_name, table_name, schema_hash, target_relid)
VALUES ($1, $2, $3, to_regclass(format('%%I.%%I', $1::text, $2::text))::oid::bigint)
ON CONFLICT (schema_name, table_name) DO UPDATE SET
    schema_hash     = EXCLUDED.schema_hash,
    target_relid    = EXCLUDED.target_relid,
    source_filenode = NULL,
    next_block      = 0,
    rows_copied     = 0,
    resumed         = false,
    data_done       = false,
    started_at      = now(),
    updated_at      = now()`, m.progressTable()), schema, name, schemaHash)
	if err != nil {
		return fmt.Errorf("record the start of the copy of %s.%s in devsync_progress: %w", schema, name, err)
	}
	return nil
}

// errProgressMoved reports that the progress row is not where this run expects it: another devsync
// run copies the same table.
var errProgressMoved = errors.New("the copy progress was changed by another devsync run: stop the other run and start this one again")

// AdvanceProgress moves the progress of one table from block from to the state in r (NextBlock,
// RowsCopied, Resumed, DataDone, SourceFilenode). It changes nothing and returns errProgressMoved
// when the stored position is not from, so two runs can never both commit the same chunk.
func (m *MetaStore) AdvanceProgress(ctx context.Context, q pg.Querier, from int64, r ProgressRecord) error {
	tag, err := q.Exec(ctx, fmt.Sprintf(`
UPDATE %s SET next_block = $4, rows_copied = $5, resumed = $6, data_done = $7, source_filenode = $8, updated_at = now()
WHERE schema_name = $1 AND table_name = $2 AND next_block = $3 AND NOT data_done`, m.progressTable()),
		r.Schema, r.Name, from, r.NextBlock, r.RowsCopied, r.Resumed, r.DataDone, r.SourceFilenode)
	if err != nil {
		return fmt.Errorf("update devsync_progress for %s: %w", r.FullName(), err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("%s: %w", r.FullName(), errProgressMoved)
	}
	return nil
}

// DeleteProgress removes the progress rows of the given schema.table names. With onlyFinished it
// removes only rows whose data copy is complete: called once the indexes and constraints of those
// tables exist.
func (m *MetaStore) DeleteProgress(ctx context.Context, q pg.Querier, names []QualifiedName, onlyFinished bool) error {
	if len(names) == 0 {
		return nil
	}
	schemas := make([]string, len(names))
	tables := make([]string, len(names))
	for i, n := range names {
		schemas[i], tables[i] = n.Schema, n.Name
	}
	_, err := q.Exec(ctx, fmt.Sprintf(`
DELETE FROM %s p USING unnest($1::text[], $2::text[]) AS d(schema_name, table_name)
WHERE p.schema_name = d.schema_name AND p.table_name = d.table_name AND (p.data_done OR NOT $3)`, m.progressTable()),
		schemas, tables, onlyFinished)
	if err != nil {
		return fmt.Errorf("delete devsync_progress rows: %w", err)
	}
	return nil
}
