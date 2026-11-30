package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"cpa-session-archive/internal/archive"
)

func TestHourlyUsageSeparatesAccountsHoursAndRetries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	store, err := archive.OpenUsageStore(path, "8317")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	secondStore, err := archive.OpenUsageStore(path, "8318")
	if err != nil {
		t.Fatal(err)
	}
	defer secondStore.Close()
	s := &server{usage: store}
	second := &server{usage: secondStore}
	utcHour := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	msk := time.FixedZone("MSK", 3*3600)
	first := archive.UsageRecord{
		RequestID: "first", Provider: "codex", AuthIndex: "aaaaaaaaaaaaaaaa",
		RequestedAt: utcHour.Add(5 * time.Minute).In(msk),
		UsageTokens: archive.UsageTokens{Input: 25, Output: 7, Cached: 8, Reasoning: 3, Total: 32},
	}
	failed := archive.UsageRecord{RequestID: "failed", Provider: "codex", AuthIndex: first.AuthIndex, RequestedAt: utcHour, Failed: true}
	other := first
	other.RequestID, other.AuthIndex = "other-account", "bbbbbbbbbbbbbbbb"
	nextHour := first
	nextHour.RequestID, nextHour.RequestedAt = "next-hour", utcHour.Add(time.Hour)
	mutatedRetry := first
	mutatedRetry.Input, mutatedRetry.Total = 999, 999
	for _, record := range []archive.UsageRecord{first, failed, other, nextHour, mutatedRetry} {
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		recorder := httptest.NewRecorder()
		collector := s
		if record.RequestID == failed.RequestID || record.RequestID == other.RequestID {
			collector = second
		}
		collector.ingestUsage(recorder, httptest.NewRequest(http.MethodPost, "/ingest/usage", bytes.NewReader(raw)))
		if recorder.Code != http.StatusNoContent || recorder.Header().Get(archive.CommitHeader) != archive.CommitVersion {
			t.Fatalf("usage event not acknowledged: %d %s", recorder.Code, recorder.Body)
		}
	}
	recorder := httptest.NewRecorder()
	s.hourlyUsage(recorder, httptest.NewRequest(http.MethodGet, "/v1/usage/hourly?hours=2&end="+utcHour.Add(2*time.Hour).Format(time.RFC3339), nil))
	var rows []archive.UsageHour
	if err := json.Unmarshal(recorder.Body.Bytes(), &rows); err != nil || recorder.Code != 200 || len(rows) != 3 {
		t.Fatalf("unexpected report: %d %s", recorder.Code, recorder.Body)
	}
	if row := rows[0]; !row.Hour.Equal(utcHour) || *row.AuthIndex != first.AuthIndex || row.ClientKeyID != nil ||
		row.Attempts != 2 || row.Failed != 1 || row.WithoutUsage != 1 || row.UsageTokens != first.UsageTokens {
		t.Fatalf("wrong totals: %+v", row)
	}
	if *rows[1].AuthIndex != other.AuthIndex || !rows[2].Hour.Equal(utcHour.Add(time.Hour)) {
		t.Fatalf("missing account or hour separation: %+v", rows)
	}
	recorder = httptest.NewRecorder()
	s.hourlyUsage(recorder, httptest.NewRequest(http.MethodGet, "/v1/usage/hourly?hours=3&instance=8318&auth_index="+first.AuthIndex+"&format=csv", nil))
	csvRows, err := csv.NewReader(recorder.Body).ReadAll()
	if err != nil || recorder.Code != 200 || len(csvRows) != 2 || len(csvRows[1]) != 13 ||
		csvRows[1][2] != first.AuthIndex || csvRows[1][4] != "1" || csvRows[1][12] != "0" {
		t.Fatalf("unexpected filtered CSV: %d %+v %v", recorder.Code, csvRows, err)
	}
}
