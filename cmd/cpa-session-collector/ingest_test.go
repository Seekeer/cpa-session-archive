package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"cpa-session-archive/internal/archive"
)

func TestIngestAcknowledgesOnlyCommittedRecord(t *testing.T) {
	store, err := archive.OpenStore(filepath.Join(t.TempDir(), "archive.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB.Close()
	s := &server{s: store}
	send := func(text string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(archive.Record{RequestID: "retry-id", Response: []byte(text)})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		s.ingest(w, httptest.NewRequest(http.MethodPost, "/ingest", strings.NewReader(string(body))))
		return w
	}
	if _, err := store.DB.Exec(`CREATE TRIGGER fail_insert BEFORE INSERT ON records
		BEGIN SELECT RAISE(ABORT, 'simulated write failure'); END`); err != nil {
		t.Fatal(err)
	}
	if w := send("failed attempt"); w.Code != http.StatusServiceUnavailable || w.Header().Get(archive.CommitHeader) != "" {
		t.Fatalf("failed write incorrectly acknowledged: %d %v", w.Code, w.Header())
	}
	if _, err := store.DB.Exec("DROP TRIGGER fail_insert"); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"committed response", "changed duplicate response"} {
		w := send(text)
		if w.Code != http.StatusNoContent || w.Header().Get(archive.CommitHeader) != archive.CommitVersion {
			t.Fatalf("commit not acknowledged: %d %v", w.Code, w.Header())
		}
		get := httptest.NewRecorder()
		s.request(get, httptest.NewRequest(http.MethodGet, "/v1/requests/retry-id", nil))
		var record archive.Record
		if err := json.Unmarshal(get.Body.Bytes(), &record); err != nil || get.Code != http.StatusOK || string(record.Response) != "committed response" {
			t.Fatalf("committed response not immediately readable or was overwritten: %d, %s", get.Code, get.Body.String())
		}
	}
}
