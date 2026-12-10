package archive

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHistoryBlocksReusePrefixAndRestoreBranches(t *testing.T) {
	history := make([]any, 35)
	for i := range history {
		history[i] = map[string]any{"role": "user", "content": fmt.Sprintf("message %d", i)}
	}
	history[0] = map[string]any{
		"role": "user",
		"content": "data:image/png;base64," +
			base64.StdEncoding.EncodeToString([]byte(strings.Repeat("image", 1500))),
	}
	history[1] = strings.Repeat("tool output ", 4000)
	history[2] = json.Number("9007199254740993")
	branched := append([]any(nil), history...)
	branched[21] = "edited message"

	blobs := map[string][]byte{}
	load := func(hash string) ([]byte, error) {
		if data, ok := blobs[hash]; ok {
			return data, nil
		}
		return nil, fmt.Errorf("missing test blob %s", hash)
	}
	var layouts [][]blobRef
	for _, entry := range []struct {
		field   string
		history []any
	}{{"messages", history[:32]}, {"messages", history}, {"input", branched}} {
		payload, err := json.Marshal(map[string]any{entry.field: entry.history, "instructions": "keep"})
		if err != nil {
			t.Fatal(err)
		}
		legacy, oldBlobs, err := CompactPayload(payload)
		if err != nil {
			t.Fatal(err)
		}
		manifest, newBlobs, err := compactPayload(payload, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, blob := range append(oldBlobs, newBlobs...) {
			blobs[blob.Hash] = blob.Data
		}
		want, err := ExpandPayload(legacy, load)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ExpandPayload(manifest, load)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("expanded request differs from the original format: %v", err)
		}

		var root map[string]json.RawMessage
		if err = json.Unmarshal(manifest, &root); err != nil {
			t.Fatal(err)
		}
		var ref blobRef
		if err = json.Unmarshal(root[entry.field], &ref); err != nil {
			t.Fatal(err)
		}
		if ref.Encoding != historyEncoding {
			t.Fatalf("unexpected history encoding: %q", ref.Encoding)
		}
		var blocks []blobRef
		if err = json.Unmarshal(blobs[ref.Blob], &blocks); err != nil {
			t.Fatal(err)
		}
		layouts = append(layouts, blocks)
	}
	first, next, branch := layouts[0], layouts[1], layouts[2]
	if len(first) != 2 || len(next) != 3 || len(branch) != 3 ||
		first[0].Blob != next[0].Blob || first[1].Blob != next[1].Blob ||
		branch[0].Blob != next[0].Blob || branch[1].Blob == next[1].Blob || branch[2].Blob != next[2].Blob {
		t.Fatal("expected appended and edited histories to reuse unaffected blocks")
	}
}

func TestRepackHistoryCopyPreservesStableAndCachedExports(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "archive.sqlite"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB.Close()
	store.DB.SetMaxOpenConns(1)

	items := make([]any, 48)
	for i := range items {
		items[i] = map[string]any{"role": "user", "content": strings.Repeat(fmt.Sprintf("message %02d ", i), 45)}
	}
	raw, err := json.Marshal(map[string]any{"input": items})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	legacy := Record{RequestID: "legacy", SessionID: "session", StartedAt: now, CompletedAt: now, Response: []byte(`{"output":"done"}`)}
	live := legacy
	live.RequestID, live.OriginalRequest = "live", raw
	if err = store.PutBatch([]Record{legacy, live}); err != nil {
		t.Fatal(err)
	}
	tx, err := store.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	oldHash, err := putPayload(tx, raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`UPDATE records SET original_ref=?,upstream_ref=? WHERE request_id='legacy'`, oldHash, oldHash); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}

	readExports := func() (stable, cached string, fence int64) {
		t.Helper()
		var sb, cb bytes.Buffer
		tx, err := store.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := exportStableSessionJSONL(ctx, tx, "session", &sb); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := store.ExportArchiveJSONL(ctx, "session", &cb); err != nil {
			t.Fatal(err)
		}
		if err := store.DB.QueryRow(`SELECT sequence FROM archive_ingest_clock WHERE id=1`).Scan(&fence); err != nil {
			t.Fatal(err)
		}
		return sb.String(), cb.String(), fence
	}
	before, beforeCached, beforeFence := readExports()
	result, err := RepackHistoryCopy(ctx, store.DB)
	if err != nil || result.RepackedRecords != 1 || result.RemovedBlobs < 2 {
		t.Fatalf("repack: %+v, %v", result, err)
	}
	after, afterCached, afterFence := readExports()
	if after != before || afterCached != beforeCached || afterFence != beforeFence {
		t.Fatal("repacking changed an export or the ingest fence")
	}
	record, err := store.Request(ctx, "legacy")
	if err != nil || !bytes.Equal(record.UpstreamRequest, record.OriginalRequest) {
		t.Fatalf("upstream request changed: %v", err)
	}
	if result, err = RepackHistoryCopy(ctx, store.DB); err != nil || result != (HistoryRepackResult{}) {
		t.Fatalf("second repack: %+v, %v", result, err)
	}
	legacy.Outcome = "success"
	if err = store.PutBatch([]Record{legacy}); err != nil {
		t.Fatal(err)
	}
	if _, _, fence := readExports(); fence != beforeFence+1 {
		t.Fatal("the ingest trigger was not restored")
	}
}
