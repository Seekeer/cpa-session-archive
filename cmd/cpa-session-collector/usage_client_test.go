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
	"strconv"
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
	if body := recorder.Body.String(); strings.Contains(body, "client_key") || strings.Contains(body, "principal_id") {
		t.Fatalf("default JSON report gained a client key field: %s", recorder.Body)
	}

	recorder = httptest.NewRecorder()
	s.hourlyUsage(recorder, httptest.NewRequest(http.MethodGet, "/v1/usage/hourly?hours=1&format=csv&group_by=account_client"+end, nil))
	csvRows, err := csv.NewReader(recorder.Body).ReadAll()
	if err != nil || recorder.Code != http.StatusOK || len(csvRows) != 4 || len(csvRows[0]) != 16 ||
		strings.Join(csvRows[0][:6], ",") != "hour_utc,provider,auth_index,client_key_id,client_key_alias,principal_id" {
		t.Fatalf("unexpected account_client CSV: %d %+v %v", recorder.Code, csvRows, err)
	}
	recorder = httptest.NewRecorder()
	s.hourlyUsage(recorder, httptest.NewRequest(http.MethodGet, "/v1/usage/hourly?hours=1&format=csv&group_by=client_key&client_key_id="+keyA+end, nil))
	csvRows, err = csv.NewReader(recorder.Body).ReadAll()
	if err != nil || len(csvRows) != 2 || len(csvRows[0]) != 14 || csvRows[0][1] != "client_key_id" ||
		csvRows[1][1] != keyA || csvRows[1][2] != "" || csvRows[1][4] != "2" || csvRows[1][13] != "22" {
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

func TestHourlyUsageNamesClientKeysFromIdentityMappings(t *testing.T) {
	dir := t.TempDir()
	archiveStore, err := archive.OpenStore(filepath.Join(dir, "archive.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer archiveStore.DB.Close()
	usageStore, err := archive.OpenUsageStore(filepath.Join(dir, "usage.sqlite"), "local")
	if err != nil {
		t.Fatal(err)
	}
	defer usageStore.Close()
	s := &server{s: archiveStore, usage: usageStore}

	keyA, keyB, keyOldB := testClientKeyID("sk-app-a"), testClientKeyID("sk-app-b"), testClientKeyID("sk-app-b-old")
	keyFormula, keyUnknown := testClientKeyID("sk-formula"), testClientKeyID("sk-unknown")
	// A plain hex mapping, a "sha256:" mapping without its own alias whose
	// principal is named by a rotated key, and an alias a spreadsheet would run.
	mappings := `{"mappings":[
		{"credential_hash":"` + keyA + `","principal_id":"app-a","alias":"App A"},
		{"credential_hash":"SHA256:` + strings.ToUpper(keyB) + `","principal_id":"app-b"},
		{"credential_hash":"sha256:` + keyOldB + `","principal_id":"app-b","alias":"App B"},
		{"credential_hash":"` + keyFormula + `","principal_id":"formula","alias":"=HYPERLINK(1)"}]}`
	recorder := httptest.NewRecorder()
	s.identityMappings(recorder, httptest.NewRequest(http.MethodPut, "/v1/identity-mappings", strings.NewReader(mappings)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("identity mappings rejected: %d %s", recorder.Code, recorder.Body)
	}

	hour := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	for i, key := range []string{keyA, keyA, keyB, keyFormula, keyUnknown, ""} {
		err := usageStore.Put(archive.UsageRecord{
			RequestID: "r" + strconv.Itoa(i), Provider: "codex", AuthIndex: "aaaaaaaaaaaaaaaa", ClientKeyID: key,
			RequestedAt: hour.Add(time.Minute), UsageTokens: archive.UsageTokens{Input: 10, Total: 10},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	end := "&end=" + hour.Add(time.Hour).Format(time.RFC3339)
	get := func(query string) string {
		t.Helper()
		recorder := httptest.NewRecorder()
		s.hourlyUsage(recorder, httptest.NewRequest(http.MethodGet, "/v1/usage/hourly?hours=1"+end+query, nil))
		body := recorder.Body.String()
		if recorder.Code != http.StatusOK {
			t.Fatalf("report %q failed: %d %s", query, recorder.Code, body)
		}
		if strings.Contains(body, "sk-") {
			t.Fatalf("report %q contains a raw key: %s", query, body)
		}
		return body
	}

	want := map[string][2]string{
		keyA: {"App A", "app-a"}, keyB: {"App B", "app-b"}, keyFormula: {"=HYPERLINK(1)", "formula"},
		keyUnknown: {"", ""}, "": {"", ""},
	}
	for _, grouping := range []string{"client_key", "account_client"} {
		body := get("&group_by=" + grouping)
		var rows []archive.UsageHour
		if err := json.Unmarshal([]byte(body), &rows); err != nil || len(rows) != len(want) {
			t.Fatalf("%s: unexpected report %v: %s", grouping, err, body)
		}
		for _, row := range rows {
			if row.ClientKeyID == nil || row.ClientKeyAlias == nil || row.PrincipalID == nil {
				t.Fatalf("%s: row lacks key identity fields: %s", grouping, body)
			}
			expected, known := want[*row.ClientKeyID]
			if !known || *row.ClientKeyAlias != expected[0] || *row.PrincipalID != expected[1] {
				t.Fatalf("%s: key %q named %q/%q, want %q", grouping, *row.ClientKeyID,
					*row.ClientKeyAlias, *row.PrincipalID, expected)
			}
			if *row.ClientKeyID == keyA && row.Attempts != 2 {
				t.Fatalf("%s: aliasing changed the totals: %+v", grouping, row)
			}
		}
		if !strings.Contains(body, `"client_key_alias":"","principal_id":""`) {
			t.Fatalf("%s: unmapped keys must keep empty alias fields: %s", grouping, body)
		}
	}

	if body := get(""); strings.Contains(body, "client_key") || strings.Contains(body, "principal_id") || strings.Contains(body, "App A") {
		t.Fatalf("default account report changed: %s", body)
	}

	csvRows, err := csv.NewReader(strings.NewReader(get("&format=csv&group_by=account_client"))).ReadAll()
	if err != nil || len(csvRows) != len(want)+1 ||
		strings.Join(csvRows[0][3:6], ",") != "client_key_id,client_key_alias,principal_id" {
		t.Fatalf("unexpected account_client CSV: %+v %v", csvRows, err)
	}
	byKey := map[string][]string{}
	for _, row := range csvRows[1:] {
		byKey[row[3]] = row
	}
	if row := byKey[keyB]; row[4] != "App B" || row[5] != "app-b" {
		t.Fatalf("CSV alias for rotated principal: %+v", row)
	}
	if row := byKey[keyFormula]; row[4] != "'=HYPERLINK(1)" {
		t.Fatalf("CSV alias is not spreadsheet-safe: %+v", row)
	}
	if row := byKey[keyUnknown]; row[4] != "" || row[5] != "" {
		t.Fatalf("CSV invented an alias for an unknown key: %+v", row)
	}
	csvRows, err = csv.NewReader(strings.NewReader(get("&format=csv"))).ReadAll()
	if err != nil || strings.Join(csvRows[0][:3], ",") != "hour_utc,provider,auth_index" || len(csvRows[0]) != 13 {
		t.Fatalf("default CSV columns changed: %+v %v", csvRows, err)
	}
}
