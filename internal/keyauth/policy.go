package keyauth

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Default decides what a key without its own rule may use.
const (
	DefaultAllow = "allow"
	DefaultDeny  = "deny"
)

// Mode decides which auth files one key may use.
const (
	// ModeDefault keeps the key on the policy default; the rule only names it.
	ModeDefault = "default"
	// ModeAll lets the key use every auth file, whatever the default is.
	ModeAll = "all"
	// ModeOnly limits the key to the auth files listed in Auths.
	ModeOnly = "only"
)

const (
	policyVersion = 1
	maxKeys       = 5000
	maxAuths      = 1000
	maxAuthRef    = 512
	maxLabelRunes = 120
)

// KeyRule is the access rule of one inbound CPA API key. The key is known
// only by its client_key_id, the lowercase SHA-256 hex digest of the key.
type KeyRule struct {
	ClientKeyID string   `json:"client_key_id"`
	Label       string   `json:"label,omitempty"`
	Mode        string   `json:"mode"`
	Auths       []string `json:"auths"`
}

// Policy is the persisted allowlist. Revision increases with every save so
// two editors cannot silently overwrite each other.
type Policy struct {
	Version   int       `json:"version"`
	Revision  int64     `json:"revision"`
	UpdatedAt string    `json:"updated_at,omitempty"`
	Default   string    `json:"default"`
	Keys      []KeyRule `json:"keys"`
}

func emptyPolicy() Policy {
	return Policy{Version: policyVersion, Default: DefaultAllow, Keys: []KeyRule{}}
}

// ValidationError explains why a policy was rejected. Messages never repeat
// a submitted key value, because an operator may paste a raw key by mistake.
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

func invalid(format string, args ...any) error {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}

// NormalizeClientKeyID accepts a digest with an optional "sha256:" prefix in
// any case and returns the lowercase hex form, or "" when it is not a digest.
func NormalizeClientKeyID(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.TrimPrefix(value, "sha256:")
	if len(value) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(value); err != nil {
		return ""
	}
	return value
}

// Normalize validates the editable part of a policy and returns a canonical
// copy: keys sorted by ID, auth references trimmed, deduplicated and sorted.
func (p Policy) Normalize() (Policy, error) {
	out := Policy{Version: policyVersion, Revision: p.Revision, UpdatedAt: p.UpdatedAt}
	switch strings.ToLower(strings.TrimSpace(p.Default)) {
	case "", DefaultAllow:
		out.Default = DefaultAllow
	case DefaultDeny:
		out.Default = DefaultDeny
	default:
		return Policy{}, invalid("default must be %q or %q", DefaultAllow, DefaultDeny)
	}
	if len(p.Keys) > maxKeys {
		return Policy{}, invalid("at most %d keys are allowed", maxKeys)
	}
	seen := make(map[string]bool, len(p.Keys))
	out.Keys = make([]KeyRule, 0, len(p.Keys))
	for i, rule := range p.Keys {
		id := NormalizeClientKeyID(rule.ClientKeyID)
		if id == "" {
			return Policy{}, invalid("keys[%d].client_key_id must be the SHA-256 hex digest of the key, not the key itself", i)
		}
		if seen[id] {
			return Policy{}, invalid("keys[%d] repeats an earlier client_key_id", i)
		}
		seen[id] = true
		label := strings.TrimSpace(rule.Label)
		if utf8.RuneCountInString(label) > maxLabelRunes || !utf8.ValidString(label) {
			return Policy{}, invalid("keys[%d].label must be valid text of at most %d characters", i, maxLabelRunes)
		}
		for _, r := range label {
			if unicode.IsControl(r) {
				return Policy{}, invalid("keys[%d].label must not contain control characters", i)
			}
		}
		mode := strings.ToLower(strings.TrimSpace(rule.Mode))
		switch mode {
		case "":
			mode = ModeDefault
		case ModeDefault, ModeAll, ModeOnly:
		default:
			return Policy{}, invalid("keys[%d].mode must be %q, %q or %q", i, ModeDefault, ModeAll, ModeOnly)
		}
		if len(rule.Auths) > maxAuths {
			return Policy{}, invalid("keys[%d] lists more than %d auth files", i, maxAuths)
		}
		auths := make([]string, 0, len(rule.Auths))
		known := make(map[string]bool, len(rule.Auths))
		for _, ref := range rule.Auths {
			ref = strings.TrimSpace(ref)
			if ref == "" || known[ref] {
				continue
			}
			if len(ref) > maxAuthRef || !utf8.ValidString(ref) || strings.ContainsFunc(ref, unicode.IsControl) {
				return Policy{}, invalid("keys[%d].auths contains an invalid auth file reference", i)
			}
			known[ref] = true
			auths = append(auths, ref)
		}
		sort.Strings(auths)
		out.Keys = append(out.Keys, KeyRule{ClientKeyID: id, Label: label, Mode: mode, Auths: auths})
	}
	sort.Slice(out.Keys, func(i, j int) bool { return out.Keys[i].ClientKeyID < out.Keys[j].ClientKeyID })
	return out, nil
}

// loadPolicy reads the state file. A missing file is an empty allow-all
// policy; a damaged one is an error so the operator notices it.
func loadPolicy(path string) (Policy, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return emptyPolicy(), nil
	}
	if err != nil {
		return Policy{}, fmt.Errorf("read key auth policy: %w", err)
	}
	var stored Policy
	if err := json.Unmarshal(raw, &stored); err != nil {
		return Policy{}, fmt.Errorf("parse key auth policy %s: %w", path, err)
	}
	if stored.Version > policyVersion {
		return Policy{}, fmt.Errorf("key auth policy %s has unsupported version %d", path, stored.Version)
	}
	policy, err := stored.Normalize()
	if err != nil {
		return Policy{}, fmt.Errorf("key auth policy %s: %w", path, err)
	}
	return policy, nil
}

// savePolicy writes the policy atomically: a temporary file in the same
// directory is synced and renamed over the previous state.
func savePolicy(path string, policy Policy) error {
	raw, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create key auth policy directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".key-auth-policy-*.json")
	if err != nil {
		return fmt.Errorf("create temporary key auth policy: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err = tmp.Write(raw); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write key auth policy: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("protect key auth policy: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace key auth policy: %w", err)
	}
	return nil
}

func timestamp(now time.Time) string { return now.UTC().Format(time.RFC3339) }
