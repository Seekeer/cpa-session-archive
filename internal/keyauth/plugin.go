// Package keyauth is a native CLIProxyAPI scheduler plugin that limits which
// provider auth files each inbound API key may use.
//
// CPA offers every scheduler plugin the auth candidates of a request, across
// all priority tiers, before its built-in selector runs. The plugin removes
// the candidates the request's key may not use; CPA then picks among the rest
// with its usual strategy, and retries after a failed attempt run through the
// plugin again, so failover never leaves the allowlist.
package keyauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// PluginID is the plugin identifier and management route namespace.
	PluginID = "cpa-key-auth-policy"
	// Version is reported to CPA and shown on the management page.
	Version = "0.1.0"

	authRefreshInterval = 10 * time.Second
	maxSeenKeys         = 1000
	maxStatusMessage    = 300
)

// HostCaller invokes a CPA host callback and returns its result payload.
type HostCaller func(method string, payload []byte) ([]byte, error)

type compiledRule struct {
	mode    string
	allowed map[string]bool
}

// Plugin holds the policy, the latest auth file list and the keys seen in
// recent requests. All methods are safe for concurrent use.
type Plugin struct {
	mu        sync.Mutex
	statePath string
	policy    Policy
	rules     map[string]compiledRule
	host      HostCaller
	now       func() time.Time

	auths           []AuthFile
	authIndex       map[string]string
	authsFetchedAt  time.Time
	authsError      string
	refreshing      bool
	lastAuthRefresh time.Time

	seen    map[string]time.Time
	stopped bool
}

// NewPlugin returns a plugin with an empty allow-all policy.
func NewPlugin() *Plugin {
	return &Plugin{
		policy:    emptyPolicy(),
		rules:     map[string]compiledRule{},
		authIndex: map[string]string{},
		seen:      map[string]time.Time{},
		now:       time.Now,
	}
}

// SetHost installs the host callback used to list CPA auth files.
func (p *Plugin) SetHost(host HostCaller) {
	p.mu.Lock()
	p.host = host
	p.mu.Unlock()
}

// Shutdown stops background auth list refreshes.
func (p *Plugin) Shutdown() {
	p.mu.Lock()
	p.stopped = true
	p.mu.Unlock()
}

type envelope struct {
	OK     bool `json:"ok"`
	Result any  `json:"result,omitempty"`
}

func ok(v any) ([]byte, error) { return json.Marshal(envelope{OK: true, Result: v}) }

// Handle dispatches one plugin ABI call.
func (p *Plugin) Handle(method string, raw []byte) ([]byte, error) {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		return p.configure(raw)
	case "management.register":
		return ok(managementRegistration())
	case "management.handle":
		return p.handleManagement(raw)
	case "scheduler.pick":
		return p.pick(raw)
	default:
		return nil, errors.New("unknown method")
	}
}

type pluginConfig struct {
	StatePath string `yaml:"state_path"`
}

func defaultStatePath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate default state_path: %w", err)
	}
	return filepath.Join(dir, PluginID, "policy.json"), nil
}

func (p *Plugin) configure(raw []byte) ([]byte, error) {
	var lifecycle struct {
		ConfigYAML []byte `json:"config_yaml"`
	}
	if err := json.Unmarshal(raw, &lifecycle); err != nil {
		return nil, err
	}
	var cfg pluginConfig
	if err := yaml.Unmarshal(lifecycle.ConfigYAML, &cfg); err != nil {
		return nil, err
	}
	path := strings.TrimSpace(cfg.StatePath)
	if path == "" {
		var err error
		if path, err = defaultStatePath(); err != nil {
			return nil, err
		}
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve state_path: %w", err)
	}
	policy, err := loadPolicy(path)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.statePath = path
	p.policy = policy
	p.rules = compile(policy)
	p.mu.Unlock()
	return ok(registration())
}

func registration() map[string]any {
	return map[string]any{
		"schema_version": 2,
		"metadata": map[string]any{
			"Name":             PluginID,
			"Version":          Version,
			"Author":           "cpa-session-archive contributors",
			"GitHubRepository": "https://github.com/Seekeer/cpa-session-archive",
			"ConfigFields":     []any{},
		},
		"capabilities": map[string]any{
			"scheduler": true,
			// Without this CPA offers only the highest priority tier, while its
			// session-affinity selector may still pick from lower tiers.
			"scheduler_across_priorities": true,
			"management_api":              true,
		},
	}
}

func compile(policy Policy) map[string]compiledRule {
	rules := make(map[string]compiledRule, len(policy.Keys))
	for _, rule := range policy.Keys {
		allowed := make(map[string]bool, len(rule.Auths))
		for _, ref := range rule.Auths {
			allowed[ref] = true
		}
		rules[rule.ClientKeyID] = compiledRule{mode: rule.Mode, allowed: allowed}
	}
	return rules
}

// pickRequest is the part of pluginapi.SchedulerPickRequest the plugin reads.
// CPA encodes it with Go field names.
type pickRequest struct {
	Provider   string          `json:"Provider"`
	Model      string          `json:"Model"`
	Options    pickOptions     `json:"Options"`
	Candidates []pickCandidate `json:"Candidates"`
}

type pickOptions struct {
	Headers  map[string][]string `json:"Headers"`
	Metadata map[string]any      `json:"Metadata"`
}

type pickCandidate struct {
	ID string `json:"ID"`
}

type pickResponse struct {
	Handled           bool     `json:"handled"`
	Reject            bool     `json:"reject,omitempty"`
	RejectReason      string   `json:"reject_reason,omitempty"`
	ExcludeCandidates []string `json:"exclude_candidates,omitempty"`
}

func (p *Plugin) pick(raw []byte) ([]byte, error) {
	var req pickRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		// Failing the selection is safer than letting a malformed request
		// reach an auth file the key may not use.
		return nil, errors.New("invalid scheduler.pick request")
	}
	keyID := requestClientKeyID(req.Options.Headers, req.Options.Metadata)
	candidates := make([]string, 0, len(req.Candidates))
	for _, candidate := range req.Candidates {
		if id := strings.TrimSpace(candidate.ID); id != "" {
			candidates = append(candidates, id)
		}
	}

	p.mu.Lock()
	if keyID != "" {
		p.noteSeenLocked(keyID)
	}
	rule, hasRule := p.rules[keyID]
	if keyID == "" {
		hasRule = false
	}
	resp, unknownAuth := decide(keyID, rule, hasRule, p.policy.Default, candidates, p.authIndex)
	p.mu.Unlock()

	if unknownAuth {
		p.refreshAuthsAsync()
	}
	return ok(resp)
}

// decide applies one key's rule to the offered candidates. unknownAuth
// reports a candidate missing from the auth index cache, which only matters
// for rules that name auth files by auth_index.
func decide(keyID string, rule compiledRule, hasRule bool, defaultMode string, candidates []string, authIndex map[string]string) (pickResponse, bool) {
	mode := rule.mode
	if !hasRule || mode == ModeDefault {
		mode = ModeAll
		if defaultMode == DefaultDeny {
			mode = ""
		}
	}
	switch {
	case mode == ModeAll:
		return pickResponse{}, false
	case mode == "":
		return pickResponse{Handled: true, Reject: true, RejectReason: denyReason(keyID, false)}, false
	case len(rule.allowed) == 0:
		return pickResponse{Handled: true, Reject: true, RejectReason: denyReason(keyID, true)}, false
	}
	var excluded []string
	unknownAuth := false
	for _, id := range candidates {
		if rule.allowed[id] {
			continue
		}
		index, known := authIndex[id]
		if !known {
			unknownAuth = true
		}
		if index != "" && rule.allowed[index] {
			continue
		}
		excluded = append(excluded, id)
	}
	return pickResponse{ExcludeCandidates: excluded}, unknownAuth
}

func denyReason(keyID string, hasRule bool) string {
	switch {
	case keyID == "":
		return "the API key of this request could not be identified and keys without an auth file rule are denied (" + PluginID + ")"
	case hasRule:
		return "API key " + keyID[:12] + "… may not use any auth file (" + PluginID + ")"
	default:
		return "API key " + keyID[:12] + "… has no auth file rule and keys without a rule are denied (" + PluginID + ")"
	}
}

func (p *Plugin) noteSeenLocked(keyID string) {
	p.seen[keyID] = p.now()
	if len(p.seen) <= maxSeenKeys {
		return
	}
	oldestID, oldest := "", time.Time{}
	for id, at := range p.seen {
		if oldestID == "" || at.Before(oldest) {
			oldestID, oldest = id, at
		}
	}
	delete(p.seen, oldestID)
}

// AuthFile is the part of a CPA auth file the management page shows. Tokens
// and other credential fields are never copied.
type AuthFile struct {
	ID             string     `json:"id"`
	AuthIndex      string     `json:"auth_index,omitempty"`
	Name           string     `json:"name,omitempty"`
	Provider       string     `json:"provider,omitempty"`
	Label          string     `json:"label,omitempty"`
	Email          string     `json:"email,omitempty"`
	Note           string     `json:"note,omitempty"`
	Status         string     `json:"status,omitempty"`
	StatusMessage  string     `json:"status_message,omitempty"`
	Disabled       bool       `json:"disabled,omitempty"`
	Unavailable    bool       `json:"unavailable,omitempty"`
	Priority       int        `json:"priority,omitempty"`
	NextRetryAfter *time.Time `json:"next_retry_after,omitempty"`
}

type hostAuthFile struct {
	ID             string    `json:"id"`
	AuthIndex      string    `json:"auth_index"`
	Name           string    `json:"name"`
	Type           string    `json:"type"`
	Provider       string    `json:"provider"`
	Label          string    `json:"label"`
	Email          string    `json:"email"`
	Note           string    `json:"note"`
	Status         string    `json:"status"`
	StatusMessage  string    `json:"status_message"`
	Disabled       bool      `json:"disabled"`
	Unavailable    bool      `json:"unavailable"`
	Priority       int       `json:"priority"`
	NextRetryAfter time.Time `json:"next_retry_after"`
}

func parseAuthFiles(raw []byte) ([]AuthFile, error) {
	var resp struct {
		Files []hostAuthFile `json:"files"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode host.auth.list: %w", err)
	}
	out := make([]AuthFile, 0, len(resp.Files))
	for _, file := range resp.Files {
		id := strings.TrimSpace(file.ID)
		if id == "" {
			id = strings.TrimSpace(file.Name)
		}
		if id == "" {
			continue
		}
		provider := strings.ToLower(strings.TrimSpace(file.Provider))
		if provider == "" {
			provider = strings.ToLower(strings.TrimSpace(file.Type))
		}
		message := strings.TrimSpace(file.StatusMessage)
		if len([]rune(message)) > maxStatusMessage {
			message = string([]rune(message)[:maxStatusMessage]) + "…"
		}
		entry := AuthFile{
			ID:            id,
			AuthIndex:     strings.TrimSpace(file.AuthIndex),
			Name:          strings.TrimSpace(file.Name),
			Provider:      provider,
			Label:         strings.TrimSpace(file.Label),
			Email:         strings.TrimSpace(file.Email),
			Note:          strings.TrimSpace(file.Note),
			Status:        strings.TrimSpace(file.Status),
			StatusMessage: message,
			Disabled:      file.Disabled,
			Unavailable:   file.Unavailable,
			Priority:      file.Priority,
		}
		if !file.NextRetryAfter.IsZero() {
			retry := file.NextRetryAfter.UTC()
			entry.NextRetryAfter = &retry
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// refreshAuths reads the auth file list from CPA. A failure keeps the last
// good list so enforcement by auth_index keeps working.
func (p *Plugin) refreshAuths() {
	p.mu.Lock()
	host := p.host
	p.lastAuthRefresh = p.now()
	p.mu.Unlock()
	if host == nil {
		p.mu.Lock()
		p.authsError = "CPA host callbacks are unavailable"
		p.mu.Unlock()
		return
	}
	raw, err := host("host.auth.list", []byte("{}"))
	var files []AuthFile
	if err == nil {
		files, err = parseAuthFiles(raw)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil {
		p.authsError = err.Error()
		log.Printf("%s: list auth files: %v", PluginID, err)
		return
	}
	index := make(map[string]string, len(files))
	for _, file := range files {
		index[file.ID] = file.AuthIndex
	}
	p.auths, p.authIndex, p.authsError, p.authsFetchedAt = files, index, "", p.now()
}

func (p *Plugin) refreshAuthsAsync() {
	p.mu.Lock()
	if p.stopped || p.host == nil || p.refreshing || p.now().Sub(p.lastAuthRefresh) < authRefreshInterval {
		p.mu.Unlock()
		return
	}
	p.refreshing = true
	p.lastAuthRefresh = p.now()
	p.mu.Unlock()
	go func() {
		defer func() {
			p.mu.Lock()
			p.refreshing = false
			p.mu.Unlock()
		}()
		p.refreshAuths()
	}()
}
