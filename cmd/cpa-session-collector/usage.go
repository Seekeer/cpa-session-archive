package main

import (
	"encoding/csv"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cpa-session-archive/internal/archive"
)

func (s *server) ingestUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	var record archive.UsageRecord
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	if err := decoder.Decode(&record); err != nil || decoder.Decode(&struct{}{}) != io.EOF || record.Validate() != nil {
		http.Error(w, "invalid usage record", http.StatusBadRequest)
		return
	}
	if err := s.usage.Put(record); err != nil {
		log.Printf("archive usage commit failed: %v", err)
		http.Error(w, "usage commit failed", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set(archive.CommitHeader, archive.CommitVersion)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) hourlyUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	hours := 24
	if raw := q.Get("hours"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 24*31 {
			http.Error(w, "hours must be between 1 and 744", http.StatusBadRequest)
			return
		}
		hours = n
	}
	format := q.Get("format")
	if format != "" && format != "json" && format != "csv" {
		http.Error(w, "format must be json or csv", http.StatusBadRequest)
		return
	}
	until := time.Now().UTC().Truncate(time.Hour).Add(time.Hour)
	if raw := q.Get("end"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil || !t.Equal(t.Truncate(time.Hour)) {
			http.Error(w, "end must be an RFC3339 hour boundary", http.StatusBadRequest)
			return
		}
		until = t.UTC()
	}
	groupBy, err := archive.ParseUsageGroupBy(q.Get("group_by"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	clientKey := strings.ToLower(strings.TrimSpace(q.Get("client_key_id")))
	if clientKey != "" && !archive.ValidClientKeyID(clientKey) {
		http.Error(w, "client_key_id must be a SHA-256 hex digest", http.StatusBadRequest)
		return
	}
	report, err := s.usage.Hourly(r.Context(), archive.UsageQuery{
		Since: until.Add(-time.Duration(hours) * time.Hour), Until: until,
		AuthIndex: strings.ToLower(strings.TrimSpace(q.Get("auth_index"))), Model: q.Get("model"),
		Instance: q.Get("instance"), ClientKeyID: clientKey, GroupBy: groupBy,
	})
	if err != nil {
		log.Printf("archive hourly usage report failed: %v", err)
		http.Error(w, "usage report unavailable", http.StatusInternalServerError)
		return
	}
	if groupBy.HasClientKey() {
		// Aliases live in the archive database, usage in its own file; join
		// here. Without them the report is still correct, so only log.
		var mappings []archive.CredentialPrincipal
		if s.s != nil {
			if mappings, err = s.s.CredentialPrincipals(r.Context()); err != nil {
				log.Printf("archive hourly usage: client key aliases unavailable: %v", err)
			}
		}
		archive.LabelUsageClientKeys(report, mappings)
	}
	if format == "csv" {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="usage-hourly.csv"`)
		writer := csv.NewWriter(w)
		columns := groupBy.ReportColumns()
		header := append([]string{"hour_utc"}, columns...)
		_ = writer.Write(append(header, "attempts", "failed_attempts",
			"attempts_without_usage", "input_tokens", "output_tokens", "reasoning_tokens", "cached_tokens",
			"cache_read_tokens", "cache_creation_tokens", "total_tokens"))
		for _, row := range report {
			values := []string{row.Hour.Format(time.RFC3339)}
			for _, column := range columns {
				values = append(values, spreadsheetText(row.Dimension(column)))
			}
			for _, count := range []int64{row.Attempts, row.Failed, row.WithoutUsage, row.Input, row.Output,
				row.Reasoning, row.Cached, row.CacheRead, row.CacheCreation, row.Total} {
				values = append(values, strconv.FormatInt(count, 10))
			}
			_ = writer.Write(values)
		}
		writer.Flush()
		return
	}
	writeJSON(w, report)
}

func spreadsheetText(s string) string {
	if trimmed := strings.TrimSpace(s); trimmed != "" && strings.ContainsRune("=+-@", rune(trimmed[0])) {
		return "'" + s
	}
	return s
}
