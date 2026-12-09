package devsync

import (
	"context"
	"fmt"

	"github.com/shinession/gophant/internal/format"
)

// duplicateKeyBatch is how many duplicated primary keys are replaced per statement pair.
const duplicateKeyBatch = 500

// copyChunked copies every row of tp's source table into its new, empty target table in chunks of
// source blocks (ctid ranges, read with a TID range scan).
//
// All chunks of one run are read in one REPEATABLE READ READ ONLY source transaction, so one run
// copies one consistent snapshot, as the single-transaction copy does. On target every chunk commits
// together with the progress row of the table in devsync_progress. An interrupted run therefore loses
// at most the chunk in flight, and the next run (or the next retry of this run) continues at the
// first source block that is not copied yet.
//
// Rows copied by different runs come from different snapshots. A row updated on source in between
// can be on target twice: the old version copied by the first run, the new version, written to a
// later block, copied by a later run. Before the copy is marked as complete, the rows of every
// duplicated primary key are therefore replaced by the current source rows, so that the primary key
// can be created afterwards.
func (w *copyWorker) copyChunked(ctx context.Context, tp TablePlan, kind string) (tableResult, error) {
	t := tp.Source.Table
	pr, ok, err := w.store.GetProgress(ctx, w.dst, t.Schema, t.Name)
	if err != nil {
		return tableResult{}, err
	}
	if !ok {
		hash := StructureHash(tp.Source)
		if err := w.store.StartProgress(ctx, w.dst, t.Schema, t.Name, hash); err != nil {
			return tableResult{}, err
		}
		pr = ProgressRecord{Schema: t.Schema, Name: t.Name, SchemaHash: hash}
	}
	if pr.DataDone {
		// An earlier attempt of this run committed the last chunk already.
		return tableResult{kind: kind, rowsCopied: w.rowsCommitted, bytes: w.bytesCommitted}, nil
	}

	if _, err := w.src.Exec(ctx, "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
		return tableResult{}, fmt.Errorf("begin read on source: %w", err)
	}
	defer func() { _, _ = w.src.Exec(context.WithoutCancel(ctx), "ROLLBACK") }()

	var filenode, nblocks, blockSize int64
	if err := w.src.QueryRow(ctx, sourceBlocksSQL, t.Quoted()).Scan(&filenode, &nblocks, &blockSize); err != nil {
		return tableResult{}, fmt.Errorf("read the size of the source table: %w", err)
	}

	restart := ""
	switch {
	case pr.NextBlock > 0 && pr.SourceFilenode != 0 && pr.SourceFilenode != filenode:
		restart = "the source table was rewritten (VACUUM FULL, CLUSTER or TRUNCATE) since the interrupted run"
	case pr.RowsCopied > 0:
		var empty bool
		if err := w.dst.QueryRow(ctx, "SELECT NOT EXISTS (SELECT 1 FROM ONLY "+t.Quoted()+")").Scan(&empty); err != nil {
			return tableResult{}, fmt.Errorf("check the rows of the target table: %w", err)
		}
		if empty {
			restart = "the target table no longer holds the rows of the interrupted run"
		}
	}
	if restart != "" {
		w.logger.Warn("copying the table again from the start", "table", tp.FullName(), "reason", restart)
		from := pr.NextBlock
		pr.NextBlock, pr.RowsCopied, pr.Resumed, pr.SourceFilenode = 0, 0, false, 0
		if err := w.store.AdvanceProgress(ctx, w.dst, from, pr); err != nil {
			return tableResult{}, err
		}
	}

	if pr.NextBlock > 0 {
		w.logger.Info("resuming the interrupted copy",
			"table", tp.FullName(),
			"from_block", pr.NextBlock,
			"source_blocks", nblocks,
			"rows_copied_before", pr.RowsCopied)
		pr.Resumed = true
	}
	pr.SourceFilenode = filenode

	var chunkBlocks int64
	if w.chunkBytes > 0 {
		chunkBlocks = max(1, w.chunkBytes/blockSize)
	}
	logChunks := chunkBlocks > 0 && nblocks-pr.NextBlock > chunkBlocks

	for !pr.DataDone {
		from, to := pr.NextBlock, int64(-1)
		if chunkBlocks > 0 && from+chunkBlocks < nblocks {
			to = from + chunkBlocks
		}
		rows, err := w.copyChunk(ctx, tp, &pr, from, to)
		if err != nil {
			return tableResult{}, err
		}
		if logChunks {
			end := to
			if end < 0 {
				end = nblocks
			}
			w.logger.Info("chunk copied",
				"table", tp.FullName(),
				"blocks", fmt.Sprintf("%d-%d of %d", from, end, nblocks),
				"rows", rows,
				"rows_total", pr.RowsCopied,
				"progress", fmt.Sprintf("%.1f%%", 100*float64(end)/float64(max(nblocks, 1))))
		}
	}

	if _, err := w.src.Exec(ctx, "COMMIT"); err != nil {
		return tableResult{}, fmt.Errorf("end read transaction on source: %w", err)
	}
	return tableResult{kind: kind, rowsCopied: w.rowsCommitted, bytes: w.bytesCommitted}, nil
}

// copyChunk copies the source blocks [from, to) (to < 0: from block from to the end of the table)
// in one target transaction that also moves the progress row from from to the new position. The
// chunk at block 0 first empties the target table if it has rows. The last chunk also replaces the duplicated
// primary keys of a resumed copy, records the table in devsync_tables and marks the progress row as
// complete. On success *pr holds the committed progress, the worker's commit counters include the
// chunk, and rows is the number of rows the chunk added.
func (w *copyWorker) copyChunk(ctx context.Context, tp TablePlan, pr *ProgressRecord, from, to int64) (rows int64, err error) {
	t := tp.Source.Table
	if _, err := w.dst.Exec(ctx, "BEGIN"); err != nil {
		return 0, fmt.Errorf("begin write on target: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = w.dst.Exec(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	if from == 0 {
		// The table is normally empty here (just created). TRUNCATE only when it is not: TRUNCATE
		// takes an exclusive lock and fails on a table that a foreign key refers to.
		var hasRows bool
		if err := w.dst.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM ONLY "+t.Quoted()+")").Scan(&hasRows); err != nil {
			return 0, fmt.Errorf("check the rows of the target table: %w", err)
		}
		if hasRows {
			if _, err := w.dst.Exec(ctx, "TRUNCATE ONLY "+t.Quoted()); err != nil {
				return 0, fmt.Errorf("truncate target table: %w", err)
			}
		}
	}
	outSQL, inSQL := copyBlocksSQL(t, from, to)
	rows, nbytes, err := streamCopy(ctx, w.src, w.dst, outSQL, inSQL)
	if err != nil {
		return 0, err
	}

	next := *pr
	next.RowsCopied += rows
	if to >= 0 {
		next.NextBlock = to
	} else {
		if next.Resumed && len(tp.Source.PKColumns) > 0 {
			removed, recopied, err := w.replaceDuplicateKeys(ctx, tp)
			if err != nil {
				return 0, err
			}
			next.RowsCopied += recopied - removed
			rows += recopied
		}
		next.DataDone = true
		rec := TableRecord{
			Schema:       t.Schema,
			Name:         t.Name,
			SyncMode:     tp.Mode,
			OrderColumn:  tp.OrderColumn,
			OrderColType: tp.OrderColType,
			SchemaHash:   StructureHash(tp.Source),
			RowsSynced:   next.RowsCopied,
		}
		if err := w.store.Upsert(ctx, w.dst, rec); err != nil {
			return 0, err
		}
	}
	if err := w.store.AdvanceProgress(ctx, w.dst, from, next); err != nil {
		return 0, err
	}
	if _, err := w.dst.Exec(ctx, "COMMIT"); err != nil {
		return 0, fmt.Errorf("commit chunk on target: %w", err)
	}
	committed = true
	*pr = next
	w.chunksCommitted++
	w.rowsCommitted += rows
	w.bytesCommitted += nbytes
	return rows, nil
}

// replaceDuplicateKeys runs inside the target transaction of the last chunk of a resumed copy. It
// finds every primary key value that the target table holds more than once, deletes those rows and
// copies the rows of those keys again from the source snapshot of this run (a key deleted on source
// in the meantime is simply gone). It returns how many rows it deleted and copied.
func (w *copyWorker) replaceDuplicateKeys(ctx context.Context, tp TablePlan) (removed, recopied int64, err error) {
	t := tp.Source.Table
	pk := pkColumnDetails(tp.Source)
	if len(pk) != len(tp.Source.PKColumns) {
		return 0, 0, fmt.Errorf("primary key columns %v of %s not found among its columns", tp.Source.PKColumns, tp.FullName())
	}
	// The aggregate reads the whole table once; more memory keeps it from spilling to disk.
	if _, err := w.dst.Exec(ctx, "SET LOCAL work_mem = '256MB'"); err != nil {
		return 0, 0, fmt.Errorf("set work_mem on target: %w", err)
	}
	w.logger.Info("looking for primary keys copied twice by the resumed copy", "table", tp.FullName())

	rowsQ, err := w.dst.Query(ctx, duplicateKeysSQL(t, pk))
	if err != nil {
		return 0, 0, fmt.Errorf("find duplicated primary keys on target: %w", err)
	}
	var keys [][]string
	for rowsQ.Next() {
		vals := make([]string, len(pk))
		ptrs := make([]any, len(pk))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rowsQ.Scan(ptrs...); err != nil {
			rowsQ.Close()
			return 0, 0, fmt.Errorf("scan duplicated primary key: %w", err)
		}
		keys = append(keys, vals)
	}
	rowsQ.Close()
	if err := rowsQ.Err(); err != nil {
		return 0, 0, fmt.Errorf("find duplicated primary keys on target: %w", err)
	}
	if len(keys) == 0 {
		return 0, 0, nil
	}

	for start := 0; start < len(keys); start += duplicateKeyBatch {
		batch := keys[start:min(start+duplicateKeyBatch, len(keys))]
		del, args := deleteKeysSQL(t, pk, batch)
		tag, err := w.dst.Exec(ctx, del, args...)
		if err != nil {
			return 0, 0, fmt.Errorf("delete duplicated primary keys on target: %w", err)
		}
		removed += tag.RowsAffected()
		outSQL, inSQL := copyKeysSQL(t, pk, batch)
		n, _, err := streamCopy(ctx, w.src, w.dst, outSQL, inSQL)
		if err != nil {
			return 0, 0, fmt.Errorf("copy the current rows of duplicated primary keys: %w", err)
		}
		recopied += n
	}
	w.logger.Warn("rows changed on source while the copy was interrupted were copied twice: replaced them with the current source rows",
		"table", tp.FullName(),
		"keys", len(keys),
		"rows_deleted", format.Int(removed),
		"rows_copied", format.Int(recopied))
	return removed, recopied, nil
}
