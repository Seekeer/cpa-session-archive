package archive

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const maxUsageSpoolBytes = 64 << 20

// UsageTokens keeps the counters emitted by CPA separate. Cache and reasoning
// may overlap other counters, depending on the provider.
type UsageTokens struct {
	Input         int64 `json:"input_tokens"`
	Output        int64 `json:"output_tokens"`
	Reasoning     int64 `json:"reasoning_tokens"`
	Cached        int64 `json:"cached_tokens"`
	CacheRead     int64 `json:"cache_read_tokens"`
	CacheCreation int64 `json:"cache_creation_tokens"`
	Total         int64 `json:"total_tokens"`
}

type UsageRecord struct {
	RequestID   string    `json:"request_id"`
	Provider    string    `json:"provider"`
	AuthIndex   string    `json:"auth_index"`
	Model       string    `json:"model"`
	RequestedAt time.Time `json:"requested_at"`
	Failed      bool      `json:"failed"`
	UsageTokens
}

// Fields match the CLIProxyAPI native usage.handle RPC. Only this allowlist
// leaves the plugin; API keys, auth file names, headers and error bodies stay out.
type usageRPC struct {
	RequestID, Provider, AuthIndex, Model, ResponseModel string
	RequestedAt                                          time.Time
	Failed                                               bool
	Generate                                             *bool
	Detail                                               struct {
		InputTokens, OutputTokens, ReasoningTokens, CachedTokens,
		CacheReadTokens, CacheCreationTokens, TotalTokens int64
	}
}

func (p *Plugin) captureUsage(raw []byte) error {
	var event usageRPC
	if err := json.Unmarshal(raw, &event); err != nil {
		return err
	}
	if event.Generate != nil && !*event.Generate {
		return nil
	}
	index := strings.ToLower(strings.TrimSpace(event.AuthIndex))
	if !validAuthIndex(index) {
		index = ""
	}
	record := UsageRecord{
		RequestID: event.RequestID, Provider: firstNonEmpty(event.Provider, "unknown"),
		AuthIndex: index, Model: firstNonEmpty(event.ResponseModel, event.Model),
		RequestedAt: event.RequestedAt, Failed: event.Failed,
		UsageTokens: UsageTokens{
			Input: event.Detail.InputTokens, Output: event.Detail.OutputTokens,
			Reasoning: event.Detail.ReasoningTokens, Cached: event.Detail.CachedTokens,
			CacheRead: event.Detail.CacheReadTokens, CacheCreation: event.Detail.CacheCreationTokens,
			Total: event.Detail.TotalTokens,
		},
	}
	if err := record.Validate(); err != nil {
		return err
	}
	p.mu.Lock()
	delivery := p.usageDelivery
	p.mu.Unlock()
	if delivery == nil {
		return errors.New("archive delivery has not been configured")
	}
	return delivery.enqueue(record.RequestID, record)
}

func validAuthIndex(index string) bool {
	_, err := hex.DecodeString(index)
	return len(index) == 16 && err == nil
}

func (r UsageRecord) Validate() error {
	if strings.TrimSpace(r.RequestID) == "" || len(r.RequestID) > 128 || r.RequestedAt.IsZero() ||
		strings.TrimSpace(r.Provider) == "" || len(r.Provider) > 128 || len(r.Model) > 512 ||
		(r.AuthIndex != "" && !validAuthIndex(r.AuthIndex)) {
		return errors.New("invalid usage record identity or timestamp")
	}
	for _, count := range []int64{r.Input, r.Output, r.Reasoning, r.Cached, r.CacheRead, r.CacheCreation, r.Total} {
		if count < 0 {
			return errors.New("negative token count")
		}
	}
	return nil
}

const usageSchema = `
	CREATE TABLE IF NOT EXISTS usage_events (
		request_id TEXT PRIMARY KEY,
		hour_utc INTEGER NOT NULL,
		instance TEXT NOT NULL,
		provider TEXT NOT NULL,
		auth_index TEXT NOT NULL,
		model TEXT NOT NULL,
		failed INTEGER NOT NULL,
		has_usage INTEGER NOT NULL,
		input_tokens INTEGER NOT NULL,
		output_tokens INTEGER NOT NULL,
		reasoning_tokens INTEGER NOT NULL,
		cached_tokens INTEGER NOT NULL,
		cache_read_tokens INTEGER NOT NULL,
		cache_creation_tokens INTEGER NOT NULL,
		total_tokens INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_usage_events_hour ON usage_events(hour_utc, provider, auth_index);`

type UsageStore struct {
	db       *sql.DB
	instance string
}

func OpenUsageStore(path, instance string) (*UsageStore, error) {
	db, err := sql.Open("sqlite3", path+"?_busy_timeout=5000&_journal_mode=WAL&_synchronous=FULL")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(usageSchema); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &UsageStore{db: db, instance: instance}, nil
}

func (s *UsageStore) Close() error { return s.db.Close() }

func (s *UsageStore) Put(r UsageRecord) error {
	_, err := s.db.Exec(`INSERT INTO usage_events (
		request_id,hour_utc,instance,provider,auth_index,model,failed,has_usage,input_tokens,output_tokens,
		reasoning_tokens,cached_tokens,cache_read_tokens,cache_creation_tokens,total_tokens
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(request_id) DO NOTHING`,
		r.RequestID, r.RequestedAt.UTC().Truncate(time.Hour).Unix(), s.instance, r.Provider, strings.ToLower(r.AuthIndex), r.Model, r.Failed,
		r.UsageTokens != (UsageTokens{}), r.Input, r.Output, r.Reasoning, r.Cached, r.CacheRead, r.CacheCreation, r.Total)
	return err
}

type UsageHour struct {
	Hour         time.Time `json:"hour_utc"`
	Provider     string    `json:"provider"`
	AuthIndex    string    `json:"auth_index"`
	Attempts     int64     `json:"attempts"`
	Failed       int64     `json:"failed_attempts"`
	WithoutUsage int64     `json:"attempts_without_usage"`
	UsageTokens
}

func (s *UsageStore) Hourly(ctx context.Context, since, until time.Time, account, model, instance string) ([]UsageHour, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT hour_utc, provider, auth_index,
		COUNT(*), SUM(failed), SUM(1 - has_usage), SUM(input_tokens), SUM(output_tokens),
		SUM(reasoning_tokens), SUM(cached_tokens), SUM(cache_read_tokens), SUM(cache_creation_tokens), SUM(total_tokens)
		FROM usage_events WHERE hour_utc >= ? AND hour_utc < ?
			AND (? = '' OR auth_index = ?) AND (? = '' OR model = ?) AND (? = '' OR instance = ?)
		GROUP BY hour_utc, provider, auth_index ORDER BY hour_utc, provider, auth_index`,
		since.Unix(), until.Unix(), account, account, model, model, instance, instance)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hours := []UsageHour{}
	for rows.Next() {
		var row UsageHour
		var timestamp int64
		if err := rows.Scan(&timestamp, &row.Provider, &row.AuthIndex, &row.Attempts, &row.Failed, &row.WithoutUsage,
			&row.Input, &row.Output, &row.Reasoning, &row.Cached, &row.CacheRead, &row.CacheCreation, &row.Total); err != nil {
			return nil, err
		}
		row.Hour = time.Unix(timestamp, 0).UTC()
		hours = append(hours, row)
	}
	return hours, rows.Err()
}
