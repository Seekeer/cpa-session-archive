package keyauth

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func manage(t *testing.T, p *Plugin, method, path string, body []byte) managementResponse {
	t.Helper()
	raw, err := json.Marshal(managementRequest{Method: method, Path: path, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	out, err := p.Handle("management.handle", raw)
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		OK     bool               `json:"ok"`
		Result managementResponse `json:"result"`
	}
	if err := json.Unmarshal(out, &env); err != nil || !env.OK {
		t.Fatalf("bad envelope %s: %v", out, err)
	}
	return env.Result
}

func TestManagementRegistrationListsRoutesAndPage(t *testing.T) {
	raw, err := json.Marshal(managementRegistration())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"/plugins/cpa-key-auth-policy/state"`, `"/plugins/cpa-key-auth-policy/policy"`, `"PUT"`, `"/index.html"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("registration misses %s: %s", want, raw)
		}
	}
}

func TestManagementStateReadsAuthFiles(t *testing.T) {
	p, path := newTestPlugin(t, Policy{})
	host := &fakeHost{reply: hostFiles}
	p.SetHost(host.call)
	resp := manage(t, p, http.MethodGet, managementBase+"/state", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, resp.Body)
	}
	var state State
	if err := json.Unmarshal(resp.Body, &state); err != nil {
		t.Fatal(err)
	}
	if state.StatePath != path || len(state.Auths) != 3 || state.AuthsError != "" || state.AuthsFetchedAt == "" {
		t.Fatalf("state: %+v", state)
	}
	if bytes.Contains(resp.Body, []byte("secret-token")) {
		t.Fatal("state leaks credential fields")
	}

	host.err = errors.New("callback refused")
	resp = manage(t, p, http.MethodGet, managementBase+"/state", nil)
	if err := json.Unmarshal(resp.Body, &state); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(state.AuthsError, "callback refused") || len(state.Auths) != 3 {
		t.Fatalf("a failed refresh must keep the last list and report the error: %+v", state)
	}
}

func TestManagementPutPolicySavesAndEnforces(t *testing.T) {
	p, path := newTestPlugin(t, Policy{})
	body, _ := json.Marshal(Policy{Revision: 0, Default: DefaultAllow, Keys: []KeyRule{
		{ClientKeyID: ClientKeyID(keyA), Label: "App A", Mode: ModeOnly, Auths: []string{"codex-1.json"}},
	}})
	resp := manage(t, p, http.MethodPut, managementBase+"/policy", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, resp.Body)
	}
	var state State
	if err := json.Unmarshal(resp.Body, &state); err != nil {
		t.Fatal(err)
	}
	if state.Policy.Revision != 1 || state.Policy.UpdatedAt == "" || len(state.Policy.Keys) != 1 {
		t.Fatalf("saved policy: %+v", state.Policy)
	}
	stored, err := loadPolicy(path)
	if err != nil || stored.Revision != 1 || stored.Keys[0].Label != "App A" {
		t.Fatalf("policy file: %+v, %v", stored, err)
	}
	if got := pick(t, p, keyA, "codex-1.json", "codex-2.json"); strings.Join(got.ExcludeCandidates, ",") != "codex-2.json" {
		t.Fatalf("new rules are not enforced: %+v", got)
	}

	// A stale editor must not overwrite the newer rules.
	resp = manage(t, p, http.MethodPut, managementBase+"/policy", body)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(resp.Body), `"revision":1`) {
		t.Fatalf("stale revision: %d %s", resp.StatusCode, resp.Body)
	}

	// A new plugin instance loads the saved rules.
	reloaded := NewPlugin()
	raw, _ := json.Marshal(map[string]any{"config_yaml": []byte("state_path: \"" + strings.ReplaceAll(path, `\`, `\\`) + "\"\n")})
	if _, err := reloaded.Handle("plugin.reconfigure", raw); err != nil {
		t.Fatal(err)
	}
	if got := pick(t, reloaded, keyA, "codex-2.json"); strings.Join(got.ExcludeCandidates, ",") != "codex-2.json" {
		t.Fatalf("reloaded rules are not enforced: %+v", got)
	}
}

func TestManagementPutPolicyRejectsBadInput(t *testing.T) {
	p, _ := newTestPlugin(t, Policy{})
	raw := "raw-client-key-pasted-by-mistake"
	for name, body := range map[string]string{
		"raw key":       `{"revision":0,"default":"allow","keys":[{"client_key_id":"` + raw + `","mode":"all"}]}`,
		"unknown field": `{"revision":0,"default":"allow","keys":[],"extra":true}`,
		"not json":      `[`,
	} {
		resp := manage(t, p, http.MethodPut, managementBase+"/policy", []byte(body))
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d: %s", name, resp.StatusCode, resp.Body)
		}
		if strings.Contains(string(resp.Body), raw) {
			t.Errorf("%s: response echoes the raw key", name)
		}
	}
	if p.state().Policy.Revision != 0 {
		t.Fatal("rejected input must not change the policy")
	}
}

func TestManagementServesThePageAndUnknownRoutes(t *testing.T) {
	p, _ := newTestPlugin(t, Policy{})
	resp := manage(t, p, http.MethodGet, resourceBase+"/index.html", nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(resp.Body, managementHTML) {
		t.Fatalf("page: %d", resp.StatusCode)
	}
	if resp := manage(t, p, http.MethodGet, managementBase+"/nope", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown route: %d", resp.StatusCode)
	}
	if resp := manage(t, p, http.MethodDelete, managementBase+"/policy", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unsupported method: %d", resp.StatusCode)
	}
}

func TestManagementPageContract(t *testing.T) {
	for _, want := range []string{
		`"/v0/management/plugins/cpa-key-auth-policy"`,
		`PLUGIN + "/state"`,
		`PLUGIN + "/policy"`,
		"function sha256Hex",
		"/v0/management/api-key-aliases",
		"/v0/management/plugins/cpa-session-archive/identity-mappings",
		"cpa-key-auth-policy:management-request:v1",
		"body.revision = server.policy.revision",
		"Доступ API-ключей к auth-файлам",
		"API key access to auth files",
	} {
		if !bytes.Contains(managementHTML, []byte(want)) {
			t.Errorf("management page misses %q", want)
		}
	}
	// The page must never persist or transmit a raw key.
	for _, forbidden := range []string{"localStorage.setItem", "sessionStorage", "window.confirm(", "alert("} {
		if bytes.Contains(managementHTML, []byte(forbidden)) {
			t.Errorf("management page contains %q", forbidden)
		}
	}
}
