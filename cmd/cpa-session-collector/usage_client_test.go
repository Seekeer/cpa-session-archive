package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cpa-session-archive/internal/archive"
)

func testClientKeyID(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func TestHourlyUsageSeparatesClientKeysOnOneAccount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	stores := map[string]*server{}
	for _, instance := range []string{"8317", "8318"} {
		store, err := archive.OpenUsageStore(path, instance)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		stores[instance] = &server{usage: store}
	}
	hour := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	keyA, keyB := testClientKeyID("sk-app-a"), testClientKeyID("sk-app-b")
	account := "aaaaaaaaaaaaaaaa"
	record := func(id, key string, input, total int64) archive.UsageRecord {
		return archive.UsageRecord{
			RequestID: id, Provider: "codex", AuthIndex: account, ClientKeyID: key,
			RequestedAt: hour.Add(10 * time.Minute), UsageTokens: archive.UsageTokens{Input: input, Total: total},
		}
	}
	a1 := record("a-on-8317", keyA, 10, 15)
	b1 := record("b-on-8317", keyB, 20, 30)
	a2 := record("a-on-8318", keyA, 5, 7)
	legacy := record("before-upgrade", "", 1, 1)
	retry := b1
	retry.Input, retry.Total = 999, 999
	deliveries := []struct {
		instance string
		record   archive.UsageRecord
	}{{"8317", a1}, {"8317", b1}, {"8318", a2}, {"8317", legacy}, {"8318", retry}}
	for _, d := range deliveries {
		raw, err := json.Marshal(d.record)
		if err != nil {
			t.Fatal(err)
		}
		recorder := httptest.NewRecorder()
		stores[d.instance].ingestUsage(recorder, httptest.NewRequest(http.MethodPost, "/ingest/usage", bytes.NewReader(raw)))
		if recorder.Code != http.StatusNoContent || recorder.Header().Get(archive.CommitHeader) != archive.CommitVersion {
			t.Fatalf("usage event %s not acknowledged: %d %s", d.record.RequestID, recorder.Code, recorder.Body)
		}
	}
	s := stores["8317"]
	end := "&end=" + hour.Add(time.Hour).Format(time.RFC3339)
	report := func(query string) []archive.UsageHour {
		t.Helper()
		recorder := httptest.NewRecorder()
		s.hourlyUsage(recorder, httptest.NewRequest(http.MethodGet, "/v1/usage/hourly?hours=1"+end+query, nil))
		var rows []archive.UsageHour
		if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &rows) != nil {
			t.Fatalf("report %q failed: %d %s", query, recorder.Code, recorder.Body)
		}
		return rows
	}
	byKey := func(rows []archive.UsageHour) map[string]archive.UsageHour {
		t.Helper()
		out := map[string]archive.UsageHour{}
		for _, row := range rows {
			if row.ClientKeyID == nil {
				t.Fatalf("row has no client key dimension: %+v", row)
			}
			out[*row.ClientKeyID] = row
		}
		return out
	}

	// Both instances' events for one key add up; a redelivered event does not.
	rows := byKey(report("&group_by=client_key"))
	if len(rows) != 3 || rows[keyA].Attempts != 2 || rows[keyA].Input != 15 || rows[keyA].Total != 22 ||
		rows[keyB].Attempts != 1 || rows[keyB].Input != 20 || rows[keyB].Total != 30 || rows[""].Input != 1 {
		t.Fatalf("wrong per-key totals: %+v", rows)
	}
	if row := rows[keyA]; row.Provider != nil || row.AuthIndex != nil {
		t.Fatalf("client_key grouping leaked account dimensions: %+v", row)
	}

	rows = byKey(report("&group_by=account_client"))
	if len(rows) != 3 || *rows[keyA].AuthIndex != account || *rows[keyB].AuthIndex != account ||
		rows[keyA].Input != 15 || rows[keyB].Input != 20 {
		t.Fatalf("wrong per-key account rows: %+v", rows)
	}

	rows = byKey(report("&group_by=account_client&instance=8318"))
	if len(rows) != 1 || rows[keyA].Input != 5 || rows[keyA].Attempts != 1 {
		t.Fatalf("instance filter did not isolate 8318: %+v", rows)
	}

	accountRows := report("")
	if len(accountRows) != 1 || accountRows[0].ClientKeyID != nil || accountRows[0].Input != 36 || accountRows[0].Attempts != 4 {
		t.Fatalf("default account report changed: %+v", accountRows)
	}
	accountRows = report("&client_key_id=" + strings.ToUpper(keyB))
	if len(accountRows) != 1 || accountRows[0].Input != 20 || *accountRows[0].AuthIndex != account {
		t.Fatalf("client_key_id filter failed: %+v", accountRows)
	}

	recorder := httptest.NewRecorder()
	s.hourlyUsage(recorder, httptest.NewRequest(http.MethodGet, "/v1/usage/hourly?hours=1"+end, nil))
	if strings.Contains(recorder.Body.String(), "client_key_id") {
		t.Fatalf("default JSON report gained a client key field: %s", recorder.Body)
	}

	recorder = httptest.NewRecorder()
	s.hourlyUsage(recorder, httptest.NewRequest(http.MethodGet, "/v1/usage/hourly?hours=1&format=csv&group_by=account_client"+end, nil))
	csvRows, err := csv.NewReader(recorder.Body).ReadAll()
	if err != nil || recorder.Code != http.StatusOK || len(csvRows) != 4 || len(csvRows[0]) != 14 ||
		strings.Join(csvRows[0][:4], ",") != "hour_utc,provider,auth_index,client_key_id" {
		t.Fatalf("unexpected account_client CSV: %d %+v %v", recorder.Code, csvRows, err)
	}
	recorder = httptest.NewRecorder()
	s.hourlyUsage(recorder, httptest.NewRequest(http.MethodGet, "/v1/usage/hourly?hours=1&format=csv&group_by=client_key&client_key_id="+keyA+end, nil))
	csvRows, err = csv.NewReader(recorder.Body).ReadAll()
	if err != nil || len(csvRows) != 2 || len(csvRows[0]) != 12 || csvRows[0][1] != "client_key_id" ||
		csvRows[1][1] != keyA || csvRows[1][2] != "2" || csvRows[1][11] != "22" {
		t.Fatalf("unexpected client_key CSV: %+v %v", csvRows, err)
	}

	for _, query := range []string{"&group_by=instance", "&client_key_id=sk-app-a", "&client_key_id=" + keyA[:16]} {
		recorder = httptest.NewRecorder()
		s.hourlyUsage(recorder, httptest.NewRequest(http.MethodGet, "/v1/usage/hourly?hours=1"+query, nil))
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%q accepted: %d %s", query, recorder.Code, recorder.Body)
		}
	}
}

func TestUsageIngestRejectsMalformedClientKeyID(t *testing.T) {
	store, err := archive.OpenUsageStore(filepath.Join(t.TempDir(), "usage.sqlite"), "local")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &server{usage: store}
	for _, key := range []string{"sk-raw-secret", strings.ToUpper(testClientKeyID("x"))} {
		raw, _ := json.Marshal(archive.UsageRecord{RequestID: "r", Provider: "codex", ClientKeyID: key, RequestedAt: time.Now()})
		recorder := httptest.NewRecorder()
		s.ingestUsage(recorder, httptest.NewRequest(http.MethodPost, "/ingest/usage", bytes.NewReader(raw)))
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("client key %q accepted: %d", key, recorder.Code)
		}
	}
}
