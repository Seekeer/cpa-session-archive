package archive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUsageCaptureSendsOnlyClientKeyID(t *testing.T) {
	const secret = "sk-client-secret-value"
	bodies := make(chan []byte, 4)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/ingest/usage" {
			select {
			case bodies <- body:
			default:
			}
		}
		w.Header().Set(CommitHeader, CommitVersion)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer collector.Close()
	spoolPath := filepath.Join(t.TempDir(), "outbox.sqlite")
	config, err := json.Marshal(lifecycle{ConfigYAML: []byte("endpoint: " + collector.URL + "\nspool_path: " + spoolPath)})
	if err != nil {
		t.Fatal(err)
	}
	plugin := NewPlugin()
	if _, err := plugin.Handle("plugin.register", config); err != nil {
		t.Fatal(err)
	}
	defer plugin.Shutdown()
	event := `{"RequestID":"exec-1","Provider":"codex","AuthIndex":"AAAAAAAAAAAAAAAA","Model":"gpt-5",
		"APIKey":" ` + secret + ` ","RequestedAt":"2026-11-30T10:05:00Z",
		"Detail":{"InputTokens":10,"OutputTokens":2,"TotalTokens":12}}`
	if _, err := plugin.Handle("usage.handle", []byte(event)); err != nil {
		t.Fatal(err)
	}
	var body []byte
	select {
	case body = <-bodies:
	case <-time.After(5 * time.Second):
		t.Fatal("usage event was not delivered")
	}
	if strings.Contains(string(body), secret) {
		t.Fatalf("raw client key left the plugin: %s", body)
	}
	var record UsageRecord
	if err := json.Unmarshal(body, &record); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(secret))
	if want := hex.EncodeToString(sum[:]); record.ClientKeyID != want || record.AuthIndex != "aaaaaaaaaaaaaaaa" || record.Total != 12 {
		t.Fatalf("unexpected usage record: %+v", record)
	}
	if want := nativeKeyHash(http.Header{"Authorization": []string{"Bearer " + secret}}); record.ClientKeyID != want {
		t.Fatalf("usage key ID %s differs from archive key ID %s", record.ClientKeyID, want)
	}
	for _, path := range []string{spoolPath + ".usage", spoolPath + ".usage-wal"} {
		if raw, err := os.ReadFile(path); err == nil && strings.Contains(string(raw), secret) {
			t.Fatalf("raw client key persisted in %s", path)
		}
	}
}

func TestUsageStoreMigratesLegacyEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	legacy, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	hour := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	if _, err := legacy.Exec(`CREATE TABLE usage_events (
		request_id TEXT PRIMARY KEY, hour_utc INTEGER NOT NULL, instance TEXT NOT NULL, provider TEXT NOT NULL,
		auth_index TEXT NOT NULL, model TEXT NOT NULL, failed INTEGER NOT NULL, has_usage INTEGER NOT NULL,
		input_tokens INTEGER NOT NULL, output_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL,
		cached_tokens INTEGER NOT NULL, cache_read_tokens INTEGER NOT NULL, cache_creation_tokens INTEGER NOT NULL,
		total_tokens INTEGER NOT NULL);
		CREATE INDEX idx_usage_events_hour ON usage_events(hour_utc, provider, auth_index);
		INSERT INTO usage_events VALUES ('old', ?, 'local', 'codex', 'aaaaaaaaaaaaaaaa', 'gpt-5', 0, 1, 7, 0, 0, 0, 0, 0, 7)`,
		hour.Unix()); err != nil {
		t.Fatal(err)
	}
	_ = legacy.Close()

	var store *UsageStore
	for range 2 { // Reopening an already migrated store is a no-op.
		if store != nil {
			_ = store.Close()
		}
		if store, err = OpenUsageStore(path, "local"); err != nil {
			t.Fatal(err)
		}
	}
	defer store.Close()
	key := clientKeyID("sk-new")
	if err := store.Put(UsageRecord{RequestID: "new", Provider: "codex", AuthIndex: "aaaaaaaaaaaaaaaa", ClientKeyID: key,
		RequestedAt: hour.Add(time.Minute), UsageTokens: UsageTokens{Input: 3, Total: 3}}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	window := UsageQuery{Since: hour, Until: hour.Add(time.Hour)}
	rows, err := store.Hourly(ctx, window)
	if err != nil || len(rows) != 1 || rows[0].Input != 10 || rows[0].Attempts != 2 {
		t.Fatalf("account report lost legacy history: %+v %v", rows, err)
	}
	window.GroupBy = UsageGroupClientKey
	rows, err = store.Hourly(ctx, window)
	if err != nil || len(rows) != 2 || *rows[0].ClientKeyID != "" || rows[0].Input != 7 ||
		*rows[1].ClientKeyID != key || rows[1].Input != 3 {
		t.Fatalf("unexpected per-key rows after migration: %+v %v", rows, err)
	}
}
