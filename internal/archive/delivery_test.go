package archive

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeliveryRetainsRecordAcrossRestartUntilCommit(t *testing.T) {
	var upgraded atomic.Bool
	var failFirst atomic.Bool
	var confirmed atomic.Bool
	failFirst.Store(true)
	requests := make(chan string, 8)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var record Record
		if err := json.NewDecoder(r.Body).Decode(&record); err != nil {
			http.Error(w, "invalid test record", http.StatusBadRequest)
			return
		}
		select {
		case requests <- record.RequestID:
		default:
		}
		if !upgraded.Load() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if failFirst.Swap(false) {
			w.WriteHeader(http.StatusNoContent) // Status alone is not the protocol.
			return
		}
		confirmed.Store(true)
		w.Header().Set(CommitHeader, CommitVersion)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer collector.Close()

	path := filepath.Join(t.TempDir(), "outbox.sqlite")
	config, err := json.Marshal(lifecycle{ConfigYAML: []byte("endpoint: " + collector.URL + "\nspool_path: " + path)})
	if err != nil {
		t.Fatal(err)
	}
	start := func() *Plugin {
		t.Helper()
		plugin := NewPlugin()
		if _, err := plugin.Handle("plugin.register", config); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(plugin.Shutdown)
		return plugin
	}
	expectAttempt := func() {
		t.Helper()
		select {
		case requestID := <-requests:
			if requestID != "saved-request" {
				t.Fatalf("unexpected delivery %q", requestID)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no delivery attempt")
		}
	}
	first := start()
	if _, err := first.Handle("request.complete", []byte(`{"RequestID":"saved-request","Outcome":"succeeded"}`)); err != nil {
		t.Fatal(err)
	}
	expectAttempt()
	expectAttempt() // An old HTTP 202 did not acknowledge the record.
	first.Shutdown()

	upgraded.Store(true)
	second := start()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := second.delivery.spool.next(collector.URL + "/ingest")
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("record remains after collector commit: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !confirmed.Load() {
		t.Fatal("record was removed without the commit header")
	}
}

func TestSpoolCapacityAndEndpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox #1.sqlite")
	queue, err := openSpool(path, "collector-a", 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.append("collector-a", "first", []byte("abcde")); err != nil {
		t.Fatal(err)
	}
	if err := queue.append("collector-a", "first", []byte("abcde")); err != nil {
		t.Fatalf("duplicate enqueue failed: %v", err)
	}
	if err := queue.append("collector-a", "second", []byte("f")); err == nil {
		t.Fatal("outbox accepted a record over its capacity")
	}
	if err := queue.db.Close(); err != nil {
		t.Fatal(err)
	}
	if other, err := openSpool(path, "collector-b", 5); err == nil {
		other.db.Close()
		t.Fatal("opened pending records for a different collector")
	}
	queue, err = openSpool(path, "collector-a", 5)
	if err != nil {
		t.Fatal(err)
	}
	defer queue.db.Close()
	record, err := queue.next("collector-a")
	if err != nil || record.requestID != "first" || string(record.body) != "abcde" {
		t.Fatalf("outbox did not preserve original pending record: %v", err)
	}
	if err := queue.remove(record.id); err != nil {
		t.Fatal(err)
	}
	if err := queue.append("collector-a", "second", []byte("f")); err != nil {
		t.Fatalf("removal did not free capacity: %v", err)
	}
}
