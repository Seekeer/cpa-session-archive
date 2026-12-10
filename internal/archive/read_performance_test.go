package archive

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTurnPageCacheTracksProjectionAndAliasChanges(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "archive.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB.Close()
	exec := func(statement string) {
		t.Helper()
		if _, err := store.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	page := func(session, order string) TurnPage {
		t.Helper()
		out, err := store.SessionTurnPage(ctx, session, 1, 0, order)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first := Record{RequestID: "first", SessionID: "session", StartedAt: at, CompletedAt: at,
		Summary: "First request", PrincipalID: "principal",
		Facets: map[string][]string{"turn.id": {"one"}, "tool.name": {"read_file"}}}
	second := first
	second.RequestID, second.Summary, second.Facets = "second", "Second request", map[string][]string{"turn.id": {"two"}}
	second.StartedAt, second.CompletedAt = at.Add(time.Second), at.Add(time.Second)
	if err := store.PutBatch([]Record{first, second}); err != nil {
		t.Fatal(err)
	}
	initial := page("session", "asc")
	if initial.Total != 2 || initial.Turns[0].TurnID != "one" || page("session", "desc").Turns[0].TurnID != "two" {
		t.Fatalf("unexpected page: %+v", initial)
	}
	initial.Turns[0].ToolNames[0] = "changed by a caller"
	if got := page("session", "asc").Turns[0].ToolNames[0]; got != "read_file" {
		t.Fatalf("cached tool name was mutated: %s", got)
	}
	exec(`INSERT INTO credential_principals VALUES ('hash','principal','New alias','active','2026-01-01')`)
	if got := page("session", "asc").Turns[0].PrincipalAlias; got != "New alias" {
		t.Fatalf("stale alias: %q", got)
	}
	exec(`UPDATE turn_records SET response_preview='Updated preview' WHERE request_id='first'`)
	if got := page("session", "asc").Turns[0].FinalText; got != "Updated preview" {
		t.Fatalf("stale projection: %q", got)
	}
	exec(`UPDATE turn_records SET session_id='other' WHERE request_id='first'`)
	if page("session", "asc").Total != 1 || page("other", "asc").Total != 1 {
		t.Fatal("moving a projected request did not invalidate both sessions")
	}
	exec(`DELETE FROM turn_records WHERE session_id='session'`)
	if page("session", "asc").Total != 2 {
		t.Fatal("removing the projection did not restore the fallback")
	}
	exec(`UPDATE records SET response_preview='Legacy preview' WHERE request_id='first'`)
	if got := page("session", "asc").Turns[0].FinalText; got != "Legacy preview" {
		t.Fatalf("stale legacy preview: %q", got)
	}
}

func TestStableExportBatchesMatchOriginalWireBytes(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "archive.sqlite"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB.Close()
	store.DB.SetMaxOpenConns(1)
	items := make([]string, 32)
	for i := range items {
		items[i] = fmt.Sprintf("message %d", i)
	}
	small, _ := json.Marshal(map[string]any{"messages": items})
	large, _ := json.Marshal(map[string]any{"messages": items, "extra": strings.Repeat("x", archiveExportCacheEntryBytes+1)})
	at := time.Date(2026, 2, 1, 0, 0, 0, 0, time.FixedZone("test", 7200))
	size := archiveExportBatchSize + 2
	batch := make([]Record, size)
	for i := range batch {
		batch[i] = Record{RequestID: fmt.Sprintf("request-%03d", size-i-1), SessionID: "session",
			StartedAt: at.Add(time.Duration(i) * time.Second), CompletedAt: at,
			OriginalRequest: small, Response: []byte(`{"result":"<ok>"}`),
			Facets: map[string][]string{"thread.source": {"terminal"}}, Metadata: map[string]any{"label": "<test>"}}
	}
	batch[0].OriginalRequest, batch[0].UpstreamRequest = large, small
	if err := store.PutBatch(batch); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.Exec(`UPDATE records SET original_ref=NULL,response_ref=NULL,original_request_gz=?,response_gz=? WHERE request_id='request-000'`,
		gzipBytes([]byte(`{"messages":["legacy"]}`)), gzipBytes([]byte("event: raw\n"))); err != nil {
		t.Fatal(err)
	}
	tx, err := store.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var want, got bytes.Buffer
	encoder := json.NewEncoder(&want)
	encoder.SetEscapeHTML(false)
	for i := len(batch) - 1; i >= 0; i-- {
		record, err := (&Store{}).requestWithQuery(ctx, tx, batch[i].RequestID)
		if err != nil {
			t.Fatal(err)
		}
		if err := encoder.Encode(stableTrainingRecord(record)); err != nil {
			t.Fatal(err)
		}
	}
	if err := exportStableSessionJSONL(ctx, tx, "session", &got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want.Bytes()) {
		t.Fatalf("stable export bytes changed: got %d bytes, want %d", got.Len(), want.Len())
	}
}
