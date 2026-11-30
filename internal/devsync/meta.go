// Package devsync synchronizes databases, schemas and size-capped data from a source server (such
// as s3) to a developer database without replication slots or publications.
package devsync

import (
	"context"
	"fmt"
	"time"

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

// Ensure creates the meta schema and devsync_tables table if they do not exist yet.
func (m *MetaStore) Ensure(ctx context.Context, q pg.Querier) error {
	stmts := []string{
		fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS %s`, pg.Ident(m.schema)),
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
