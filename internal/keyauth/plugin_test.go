package keyauth

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	keyA = "sk-key-a"
	keyB = "sk-key-b"
)

var hostFiles = `{"files":[
 {"id":"codex-1.json","auth_index":"1111111111111111","name":"codex-1.json","provider":"codex","email":"one@example.com","status":"active","access_token":"secret-token"},
 {"id":"codex-2.json","auth_index":"2222222222222222","name":"codex-2.json","provider":"codex","status":"active","unavailable":true,"next_retry_after":"2026-11-30T12:00:00Z"},
 {"id":"claude-1.json","auth_index":"3333333333333333","name":"claude-1.json","type":"claude","status":"disabled","disabled":true}
]}`

type fakeHost struct {
	mu    sync.Mutex
	calls []string
	reply string
	err   error
}

func (h *fakeHost) call(method string, _ []byte) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, method)
	if h.err != nil {
		return nil, h.err
	}
	return []byte(h.reply), nil
}

func (h *fakeHost) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.calls)
}

func newTestPlugin(t *testing.T, policy Policy) (*Plugin, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.json")
	if policy.Default != "" || len(policy.Keys) > 0 {
		normalized, err := policy.Normalize()
		if err != nil {
			t.Fatal(err)
		}
		if err := savePolicy(path, normalized); err != nil {
			t.Fatal(err)
		}
	}
	p := NewPlugin()
	raw, err := json.Marshal(map[string]any{"config_yaml": []byte(fmt.Sprintf("state_path: %q\n", path))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Handle("plugin.register", raw); err != nil {
		t.Fatal(err)
	}
	return p, path
}

func pickRaw(key string, candidates ...string) []byte {
	type candidate struct{ ID, Provider string }
	req := map[string]any{
		"Provider": "codex",
		"Model":    "gpt-5",
		"Options":  map[string]any{"Headers": map[string][]string{}, "Metadata": map[string]any{}},
	}
	if key != "" {
		req["Options"] = map[string]any{
			"Headers":  map[string][]string{"Authorization": {"Bearer " + key}},
			"Metadata": map[string]any{"caller_scope": callerScope(key)},
		}
	}
	list := make([]candidate, 0, len(candidates))
	for _, id := range candidates {
		list = append(list, candidate{ID: id, Provider: "codex"})
	}
	req["Candidates"] = list
	raw, _ := json.Marshal(req)
	return raw
}

func pick(t *testing.T, p *Plugin, key string, candidates ...string) pickResponse {
	t.Helper()
	raw, err := p.Handle("scheduler.pick", pickRaw(key, candidates...))
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		OK     bool         `json:"ok"`
		Result pickResponse `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || !env.OK {
		t.Fatalf("bad envelope %s: %v", raw, err)
	}
	sort.Strings(env.Result.ExcludeCandidates)
	return env.Result
}

func TestRegistrationDeclaresSchedulerAcrossPriorities(t *testing.T) {
	p := NewPlugin()
	raw, err := json.Marshal(map[string]any{"config_yaml": []byte(fmt.Sprintf("state_path: %q\n", filepath.Join(t.TempDir(), "p.json")))})
	if err != nil {
		t.Fatal(err)
	}
	out, err := p.Handle("plugin.register", raw)
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Result struct {
			Capabilities map[string]bool `json:"capabilities"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatal(err)
	}
	caps := env.Result.Capabilities
	if !caps["scheduler"] || !caps["scheduler_across_priorities"] || !caps["management_api"] {
		t.Fatalf("capabilities: %v", caps)
	}
	if _, err := p.Handle("no.such.method", nil); err == nil {
		t.Fatal("unknown methods must fail")
	}
}

func TestPickWithoutRuleFollowsTheDefault(t *testing.T) {
	p, _ := newTestPlugin(t, Policy{})
	if got := pick(t, p, keyA, "codex-1.json", "codex-2.json"); got.Handled || got.Reject || len(got.ExcludeCandidates) != 0 {
		t.Fatalf("allow default must leave selection to CPA: %+v", got)
	}

	p, _ = newTestPlugin(t, Policy{Default: DefaultDeny})
	got := pick(t, p, keyA, "codex-1.json")
	if !got.Handled || !got.Reject || !strings.Contains(got.RejectReason, "no auth file rule") {
		t.Fatalf("deny default must reject: %+v", got)
	}
	if strings.Contains(got.RejectReason, keyA) {
		t.Fatalf("reject reason contains the raw key: %q", got.RejectReason)
	}
	if got := pick(t, p, "", "codex-1.json"); !got.Reject || !strings.Contains(got.RejectReason, "could not be identified") {
		t.Fatalf("unidentified key under deny default: %+v", got)
	}
}

func TestPickLimitsAKeyToItsAuthFiles(t *testing.T) {
	p, _ := newTestPlugin(t, Policy{Keys: []KeyRule{
		{ClientKeyID: ClientKeyID(keyA), Mode: ModeOnly, Auths: []string{"codex-1.json"}},
		{ClientKeyID: ClientKeyID(keyB), Mode: ModeAll},
	}})
	got := pick(t, p, keyA, "codex-1.json", "codex-2.json", "claude-1.json")
	if got.Handled || got.Reject || strings.Join(got.ExcludeCandidates, ",") != "claude-1.json,codex-2.json" {
		t.Fatalf("key A must only keep codex-1: %+v", got)
	}
	// A retry after codex-1 failed offers only the remaining candidates; the
	// key must not fall over to them.
	got = pick(t, p, keyA, "codex-2.json", "claude-1.json")
	if strings.Join(got.ExcludeCandidates, ",") != "claude-1.json,codex-2.json" {
		t.Fatalf("failover must stay inside the allowlist: %+v", got)
	}
	if got := pick(t, p, keyB, "codex-1.json", "codex-2.json"); got.Handled || len(got.ExcludeCandidates) != 0 {
		t.Fatalf("key B is unrestricted: %+v", got)
	}
	// Keys without a rule are untouched by other keys' rules.
	if got := pick(t, p, "sk-other", "codex-2.json"); len(got.ExcludeCandidates) != 0 {
		t.Fatalf("unknown key under allow default: %+v", got)
	}
}

func TestPickModeAllOverridesDenyDefaultAndEmptyOnlyRejects(t *testing.T) {
	p, _ := newTestPlugin(t, Policy{Default: DefaultDeny, Keys: []KeyRule{
		{ClientKeyID: ClientKeyID(keyA), Mode: ModeAll},
		{ClientKeyID: ClientKeyID(keyB), Mode: ModeOnly},
		{ClientKeyID: ClientKeyID("sk-labelled"), Mode: ModeDefault, Label: "named only"},
	}})
	if got := pick(t, p, keyA, "codex-1.json"); got.Reject || len(got.ExcludeCandidates) != 0 {
		t.Fatalf("mode all must allow everything: %+v", got)
	}
	if got := pick(t, p, keyB, "codex-1.json"); !got.Handled || !got.Reject || !strings.Contains(got.RejectReason, "may not use any auth file") {
		t.Fatalf("an empty allowlist must reject: %+v", got)
	}
	if got := pick(t, p, "sk-labelled", "codex-1.json"); !got.Reject {
		t.Fatalf("a default-mode rule follows the deny default: %+v", got)
	}
}

func TestPickMatchesAuthIndexThroughTheHostList(t *testing.T) {
	p, _ := newTestPlugin(t, Policy{Keys: []KeyRule{
		{ClientKeyID: ClientKeyID(keyA), Mode: ModeOnly, Auths: []string{"2222222222222222"}},
	}})
	host := &fakeHost{reply: hostFiles}
	p.SetHost(host.call)

	// Before the list is known the index cannot match: fail closed and ask
	// for the list in the background.
	got := pick(t, p, keyA, "codex-1.json", "codex-2.json")
	if strings.Join(got.ExcludeCandidates, ",") != "codex-1.json,codex-2.json" {
		t.Fatalf("unknown index must exclude: %+v", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		ready := len(p.authIndex) == 3
		p.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background auth refresh did not run")
		}
		time.Sleep(5 * time.Millisecond)
	}
	got = pick(t, p, keyA, "codex-1.json", "codex-2.json")
	if strings.Join(got.ExcludeCandidates, ",") != "codex-1.json" {
		t.Fatalf("auth_index rule must keep codex-2: %+v", got)
	}
	// Known candidates do not trigger more host calls.
	before := host.count()
	pick(t, p, keyA, "codex-1.json")
	if host.count() != before {
		t.Fatal("known candidates must not refresh the auth list")
	}
}

func TestPickRecordsSeenKeysWithoutRawValues(t *testing.T) {
	p, _ := newTestPlugin(t, Policy{})
	pick(t, p, keyA, "codex-1.json")
	pick(t, p, "", "codex-1.json")
	state := p.state()
	if len(state.SeenKeys) != 1 || state.SeenKeys[0].ClientKeyID != ClientKeyID(keyA) {
		t.Fatalf("seen keys: %+v", state.SeenKeys)
	}
	raw, _ := json.Marshal(state)
	if strings.Contains(string(raw), keyA) {
		t.Fatal("state contains a raw key")
	}
}

func TestPickRejectsMalformedRequests(t *testing.T) {
	p, _ := newTestPlugin(t, Policy{})
	if _, err := p.Handle("scheduler.pick", []byte("{")); err == nil {
		t.Fatal("malformed pick requests must fail the selection")
	}
}

func TestParseAuthFilesKeepsOnlyDisplayFields(t *testing.T) {
	files, err := parseAuthFiles([]byte(hostFiles))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 || files[0].Provider != "claude" || files[0].ID != "claude-1.json" || !files[0].Disabled {
		t.Fatalf("files not sorted by provider or fields lost: %+v", files)
	}
	if files[2].NextRetryAfter == nil || files[2].Email != "" || files[1].Email != "one@example.com" {
		t.Fatalf("fields: %+v", files)
	}
	raw, _ := json.Marshal(files)
	if strings.Contains(string(raw), "secret-token") {
		t.Fatal("credential fields must not be copied")
	}
}
