package archive

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

type HistoryRepackResult struct {
	RepackedRecords int64 `json:"repacked_records"`
	RemovedBlobs    int64 `json:"removed_blobs"`
}

// RepackHistoryCopy rewrites request manifests in a private SQLite backup. The
// caller owns the backup and publishes it only after this function succeeds.
func RepackHistoryCopy(ctx context.Context, db *sql.DB) (HistoryRepackResult, error) {
	var mode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode=DELETE`).Scan(&mode); err != nil {
		return HistoryRepackResult{}, err
	}
	if mode != "delete" {
		return HistoryRepackResult{}, fmt.Errorf("could not select rollback journal for backup")
	}
	result, err := rewriteHistory(ctx, db)
	if err != nil {
		return HistoryRepackResult{}, err
	}
	if _, err = db.ExecContext(ctx, `VACUUM`); err != nil {
		return HistoryRepackResult{}, err
	}
	return result, nil
}

type historyRecord struct {
	id       int64
	original sql.NullString
	upstream sql.NullString
}

func rewriteHistory(ctx context.Context, db *sql.DB) (HistoryRepackResult, error) {
	var result HistoryRepackResult
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	// Physical changes must not invalidate stable export checkpoints or digests.
	// Restore the exact trigger in the same transaction before publishing.
	var updateTrigger string
	if err = tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='trigger' AND name='archive_records_update'`).Scan(&updateTrigger); err != nil {
		return result, err
	}
	if _, err = tx.ExecContext(ctx, `DROP TRIGGER archive_records_update`); err != nil {
		return result, err
	}

	var lastID any
	for {
		batch, err := readHistoryBatch(ctx, tx, lastID)
		if err != nil {
			return result, err
		}
		if len(batch) == 0 {
			break
		}
		for _, record := range batch {
			original, err := rewriteHistoryPayload(ctx, tx, record.original.String)
			if err != nil {
				return result, err
			}
			upstream, err := rewriteHistoryPayload(ctx, tx, record.upstream.String)
			if err != nil {
				return result, err
			}
			if original == record.original.String && upstream == record.upstream.String {
				continue
			}
			record.original.String, record.upstream.String = original, upstream
			if _, err = tx.ExecContext(ctx, `UPDATE records SET original_ref=?,upstream_ref=? WHERE id=?`, record.original, record.upstream, record.id); err != nil {
				return result, err
			}
			result.RepackedRecords++
		}
		lastID = batch[len(batch)-1].id
	}

	if _, err = tx.ExecContext(ctx, updateTrigger); err != nil {
		return result, err
	}
	result.RemovedBlobs, err = collectUnusedBlobs(ctx, tx)
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func readHistoryBatch(ctx context.Context, tx *sql.Tx, lastID any) ([]historyRecord, error) {
	query := `SELECT id,original_ref,upstream_ref FROM records`
	var args []any
	if lastID != nil {
		query += ` WHERE id>?`
		args = append(args, lastID)
	}
	rows, err := tx.QueryContext(ctx, query+` ORDER BY id LIMIT 256`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []historyRecord
	for rows.Next() {
		var record historyRecord
		if err = rows.Scan(&record.id, &record.original, &record.upstream); err != nil {
			return nil, err
		}
		batch = append(batch, record)
	}
	return batch, rows.Err()
}

func rewriteHistoryPayload(ctx context.Context, tx *sql.Tx, hash string) (string, error) {
	if hash == "" {
		return hash, nil
	}
	read := func(ref string) ([]byte, error) { return loadBlobWithQuery(ctx, tx, ref) }
	manifest, err := read(hash)
	if err != nil {
		return "", err
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(manifest))
	decoder.UseNumber()
	if err = decoder.Decode(&value); err != nil {
		return "", err
	}
	object, ok := value.(map[string]any)
	if !ok {
		return hash, nil
	}
	if _, isRef := object["$cpa_blob"].(string); isRef {
		return hash, nil
	}
	blobs := map[string]Blob{}
	for _, field := range []string{"messages", "input"} {
		value := object[field]
		if ref, ok := value.(map[string]any); ok && ref["encoding"] == "json" {
			if child, ok := ref["$cpa_blob"].(string); ok {
				data, err := read(child)
				if err != nil {
					return "", err
				}
				decoder := json.NewDecoder(bytes.NewReader(data))
				decoder.UseNumber()
				if err := decoder.Decode(&value); err != nil {
					return "", err
				}
			}
		}
		if history, ok := value.([]any); ok && len(history) >= historyBlockSize {
			object[field] = storeHistoryBlocks(history, blobs)
		}
	}
	if len(blobs) == 0 {
		return hash, nil
	}
	repacked, err := json.Marshal(object)
	if err != nil {
		return "", err
	}
	newHash, err := putManifest(ctx, tx, repacked, blobSlice(blobs))
	if err != nil {
		return "", err
	}
	before, err := ExpandPayload(manifest, read)
	if err != nil {
		return "", err
	}
	after, err := ExpandPayload(repacked, read)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(before, after) {
		return "", fmt.Errorf("repacked history did not restore the original payload")
	}
	return newHash, nil
}
