package archive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

// UsageRecord is one provider execution attempt. ClientKeyID is the SHA-256
// hex digest of the inbound CLIProxyAPI API key; it is empty for events
// captured before client key attribution existed and for requests that CPA
// did not authenticate with a key.
type UsageRecord struct {
	RequestID   string    `json:"request_id"`
	Provider    string    `json:"provider"`
	AuthIndex   string    `json:"auth_index"`
	Model       string    `json:"model"`
	ClientKeyID string    `json:"client_key_id,omitempty"`
	RequestedAt time.Time `json:"requested_at"`
	Failed      bool      `json:"failed"`
	UsageTokens
}

// Fields match the CLIProxyAPI native usage.handle RPC. Only this allowlist
// leaves the plugin; the inbound API key is reduced to its SHA-256 ID here, and
// auth file names, headers and error bodies stay out.
type usageRPC struct {
	RequestID, Provider, AuthIndex, Model, ResponseModel, APIKey string
	RequestedAt                                                  time.Time
	Failed                                                       bool
	Generate                                                     *bool
	Detail                                                       struct {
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
		ClientKeyID: clientKeyID(event.APIKey),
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

// clientKeyID returns the SHA-256 hex digest that identifies an inbound API
// key. It matches the key_id the session archive derives from the same bearer
// token, so usage rows and archived sessions can be correlated.
func clientKeyID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ValidClientKeyID reports whether id is a lowercase SHA-256 hex digest.
func ValidClientKeyID(id string) bool {
	if len(id) != sha256.Size*2 || strings.ToLower(id) != id {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func (r UsageRecord) Validate() error {
	if strings.TrimSpace(r.RequestID) == "" || len(r.RequestID) > 128 || r.RequestedAt.IsZero() ||
		strings.TrimSpace(r.Provider) == "" || len(r.Provider) > 128 || len(r.Model) > 512 ||
		(r.AuthIndex != "" && !validAuthIndex(r.AuthIndex)) ||
		(r.ClientKeyID != "" && !ValidClientKeyID(r.ClientKeyID)) {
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
		client_key_id TEXT NOT NULL DEFAULT '',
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
	if err := migrateUsageStore(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate usage store: %w", err)
	}
	return &UsageStore{db: db, instance: instance}, nil
}

// migrateUsageStore adds client key attribution to stores created before it
// existed. Earlier events keep an empty client_key_id. Collectors that share
// the file may race on the ALTER, so a duplicate column is not an error.
func migrateUsageStore(db *sql.DB) error {
	var present int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('usage_events') WHERE name = 'client_key_id'`).Scan(&present); err != nil {
		return err
	}
	if present == 0 {
		if _, err := db.Exec(`ALTER TABLE usage_events ADD COLUMN client_key_id TEXT NOT NULL DEFAULT ''`); err != nil &&
			!strings.Contains(err.Error(), "duplicate column name") {
			return err
		}
	}
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_usage_events_client ON usage_events(hour_utc, client_key_id)`)
	return err
}

func (s *UsageStore) Close() error { return s.db.Close() }

func (s *UsageStore) Put(r UsageRecord) error {
	_, err := s.db.Exec(`INSERT INTO usage_events (
		request_id,hour_utc,instance,provider,auth_index,client_key_id,model,failed,has_usage,input_tokens,output_tokens,
		reasoning_tokens,cached_tokens,cache_read_tokens,cache_creation_tokens,total_tokens
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(request_id) DO NOTHING`,
		r.RequestID, r.RequestedAt.UTC().Truncate(time.Hour).Unix(), s.instance, r.Provider, strings.ToLower(r.AuthIndex),
		strings.ToLower(r.ClientKeyID), r.Model, r.Failed,
		r.UsageTokens != (UsageTokens{}), r.Input, r.Output, r.Reasoning, r.Cached, r.CacheRead, r.CacheCreation, r.Total)
	return err
}

// UsageGroupBy selects the dimensions of an hourly usage report.
type UsageGroupBy string

const (
	// UsageGroupAccount groups by provider account (provider and auth index).
	UsageGroupAccount UsageGroupBy = "account"
	// UsageGroupClientKey groups by inbound CLIProxyAPI API key.
	UsageGroupClientKey UsageGroupBy = "client_key"
	// UsageGroupAccountClient groups by inbound key and provider account.
	UsageGroupAccountClient UsageGroupBy = "account_client"
)

// ParseUsageGroupBy accepts an empty value as the account grouping.
func ParseUsageGroupBy(raw string) (UsageGroupBy, error) {
	switch g := UsageGroupBy(strings.TrimSpace(raw)); g {
	case "":
		return UsageGroupAccount, nil
	case UsageGroupAccount, UsageGroupClientKey, UsageGroupAccountClient:
		return g, nil
	}
	return "", errors.New("group_by must be account, client_key or account_client")
}

// Columns lists the report dimensions after hour_utc, in output order. The
// names are fixed SQL column names, never user input.
func (g UsageGroupBy) Columns() []string {
	switch g {
	case UsageGroupClientKey:
		return []string{"client_key_id"}
	case UsageGroupAccountClient:
		return []string{"provider", "auth_index", "client_key_id"}
	}
	return []string{"provider", "auth_index"}
}

// HasClientKey reports whether the grouping includes the inbound API key.
func (g UsageGroupBy) HasClientKey() bool {
	return g == UsageGroupClientKey || g == UsageGroupAccountClient
}

// ReportColumns lists the output columns after hour_utc. Groupings with the
// client key add its alias and principal, which LabelUsageClientKeys resolves
// from the archive's credential mappings after the usage query.
func (g UsageGroupBy) ReportColumns() []string {
	columns := g.Columns()
	if g.HasClientKey() {
		columns = append(columns, "client_key_alias", "principal_id")
	}
	return columns
}

// UsageHour is one report row. Dimensions outside the requested grouping are
// nil and omitted from JSON; an empty string is a real value (for example an
// event recorded before client key attribution). ClientKeyAlias and
// PrincipalID accompany ClientKeyID and are empty for unmapped keys.
type UsageHour struct {
	Hour           time.Time `json:"hour_utc"`
	Provider       *string   `json:"provider,omitempty"`
	AuthIndex      *string   `json:"auth_index,omitempty"`
	ClientKeyID    *string   `json:"client_key_id,omitempty"`
	ClientKeyAlias *string   `json:"client_key_alias,omitempty"`
	PrincipalID    *string   `json:"principal_id,omitempty"`
	Attempts       int64     `json:"attempts"`
	Failed         int64     `json:"failed_attempts"`
	WithoutUsage   int64     `json:"attempts_without_usage"`
	UsageTokens
}

// Dimension returns the value of a grouping column, or "" outside the grouping.
func (h UsageHour) Dimension(column string) string {
	var value *string
	switch column {
	case "provider":
		value = h.Provider
	case "auth_index":
		value = h.AuthIndex
	case "client_key_id":
		value = h.ClientKeyID
	case "client_key_alias":
		value = h.ClientKeyAlias
	case "principal_id":
		value = h.PrincipalID
	}
	if value == nil {
		return ""
	}
	return *value
}

// UsageQuery selects the half-open UTC window [Since, Until). Empty filters
// match every value; an empty GroupBy means UsageGroupAccount.
type UsageQuery struct {
	Since, Until                            time.Time
	AuthIndex, Model, Instance, ClientKeyID string
	GroupBy                                 UsageGroupBy
}

func (s *UsageStore) Hourly(ctx context.Context, q UsageQuery) ([]UsageHour, error) {
	columns := q.GroupBy.Columns()
	dimensions := strings.Join(columns, ", ")
	rows, err := s.db.QueryContext(ctx, `SELECT hour_utc, `+dimensions+`,
		COUNT(*), SUM(failed), SUM(1 - has_usage), SUM(input_tokens), SUM(output_tokens),
		SUM(reasoning_tokens), SUM(cached_tokens), SUM(cache_read_tokens), SUM(cache_creation_tokens), SUM(total_tokens)
		FROM usage_events WHERE hour_utc >= ? AND hour_utc < ?
			AND (? = '' OR auth_index = ?) AND (? = '' OR model = ?) AND (? = '' OR instance = ?)
			AND (? = '' OR client_key_id = ?)
		GROUP BY hour_utc, `+dimensions+` ORDER BY hour_utc, `+dimensions,
		q.Since.Unix(), q.Until.Unix(), q.AuthIndex, q.AuthIndex, q.Model, q.Model, q.Instance, q.Instance,
		q.ClientKeyID, q.ClientKeyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hours := []UsageHour{}
	for rows.Next() {
		var row UsageHour
		var timestamp int64
		values := make([]string, len(columns))
		dest := []any{&timestamp}
		for i := range values {
			dest = append(dest, &values[i])
		}
		dest = append(dest, &row.Attempts, &row.Failed, &row.WithoutUsage, &row.Input, &row.Output,
			&row.Reasoning, &row.Cached, &row.CacheRead, &row.CacheCreation, &row.Total)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		for i, column := range columns {
			switch value := &values[i]; column {
			case "provider":
				row.Provider = value
			case "auth_index":
				row.AuthIndex = value
			case "client_key_id":
				row.ClientKeyID = value
			}
		}
		row.Hour = time.Unix(timestamp, 0).UTC()
		hours = append(hours, row)
	}
	return hours, rows.Err()
}

// LabelUsageClientKeys sets the alias and principal of every row that has the
// client key dimension, from credential mappings such as those returned by
// Store.CredentialPrincipals. A mapping may name a key by its plain SHA-256 hex
// digest or as "sha256:<hex>". A mapping without an alias takes the alias of
// the most recently updated mapping of the same principal that has one, so a
// rotated key keeps its name. Unmapped keys get empty values. Mappings are
// expected in CredentialPrincipals order (principal, then update time).
func LabelUsageClientKeys(rows []UsageHour, mappings []CredentialPrincipal) {
	byKey := map[string]CredentialPrincipal{}
	principalAlias := map[string]string{}
	for _, mapping := range mappings {
		mapping.Alias = strings.TrimSpace(mapping.Alias)
		key := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(mapping.CredentialHash)), "sha256:")
		if ValidClientKeyID(key) {
			byKey[key] = mapping
		}
		if mapping.Alias != "" && mapping.PrincipalID != "" {
			principalAlias[mapping.PrincipalID] = mapping.Alias
		}
	}
	for i := range rows {
		if rows[i].ClientKeyID == nil {
			continue
		}
		mapping := byKey[*rows[i].ClientKeyID]
		alias, principal := mapping.Alias, mapping.PrincipalID
		if alias == "" && principal != "" {
			alias = principalAlias[principal]
		}
		rows[i].ClientKeyAlias, rows[i].PrincipalID = &alias, &principal
	}
}
