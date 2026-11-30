package keyauth

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeCanonicalizesRules(t *testing.T) {
	idA := ClientKeyID("key-a")
	idB := ClientKeyID("key-b")
	policy, err := Policy{
		Default: " DENY ",
		Keys: []KeyRule{
			{ClientKeyID: "sha256:" + strings.ToUpper(idB), Label: "  App B ", Mode: "ONLY", Auths: []string{" b.json", "a.json", "b.json", ""}},
			{ClientKeyID: idA},
		},
	}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if policy.Default != DefaultDeny || policy.Version != policyVersion {
		t.Fatalf("default/version not normalized: %+v", policy)
	}
	if len(policy.Keys) != 2 {
		t.Fatalf("keys: %+v", policy.Keys)
	}
	first, second := policy.Keys[0], policy.Keys[1]
	if first.ClientKeyID > second.ClientKeyID {
		t.Fatalf("keys are not sorted: %+v", policy.Keys)
	}
	byID := map[string]KeyRule{first.ClientKeyID: first, second.ClientKeyID: second}
	b := byID[idB]
	if b.Label != "App B" || b.Mode != ModeOnly || strings.Join(b.Auths, ",") != "a.json,b.json" {
		t.Fatalf("rule B not canonical: %+v", b)
	}
	if a := byID[idA]; a.Mode != ModeDefault || len(a.Auths) != 0 {
		t.Fatalf("rule A should default its mode: %+v", a)
	}
}

func TestNormalizeRejectsRawKeysWithoutEchoingThem(t *testing.T) {
	raw := "raw-client-key-never-echoed"
	_, err := Policy{Keys: []KeyRule{{ClientKeyID: raw, Mode: ModeAll}}}.Normalize()
	var invalidPolicy *ValidationError
	if !errors.As(err, &invalidPolicy) {
		t.Fatalf("expected a validation error, got %v", err)
	}
	if strings.Contains(err.Error(), raw) {
		t.Fatalf("validation error repeats the submitted key: %v", err)
	}
}

func TestNormalizeRejectsInvalidFields(t *testing.T) {
	id := ClientKeyID("key")
	for name, policy := range map[string]Policy{
		"default":   {Default: "maybe"},
		"mode":      {Keys: []KeyRule{{ClientKeyID: id, Mode: "some"}}},
		"duplicate": {Keys: []KeyRule{{ClientKeyID: id}, {ClientKeyID: "SHA256:" + id}}},
		"label":     {Keys: []KeyRule{{ClientKeyID: id, Label: "line\nbreak"}}},
		"auth":      {Keys: []KeyRule{{ClientKeyID: id, Auths: []string{"bad\x00ref"}}}},
	} {
		if _, err := policy.Normalize(); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestPolicyFileRoundTripAndErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "policy.json")
	policy, err := loadPolicy(path)
	if err != nil {
		t.Fatal(err)
	}
	if policy.Default != DefaultAllow || len(policy.Keys) != 0 || policy.Revision != 0 {
		t.Fatalf("missing file must be an empty allow-all policy: %+v", policy)
	}
	want, err := Policy{Revision: 7, Default: DefaultDeny, Keys: []KeyRule{{ClientKeyID: ClientKeyID("k"), Mode: ModeOnly, Auths: []string{"x.json"}}}}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if err := savePolicy(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := loadPolicy(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != 7 || got.Default != DefaultDeny || len(got.Keys) != 1 || got.Keys[0].Auths[0] != "x.json" {
		t.Fatalf("round trip lost data: %+v", got)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPolicy(path); err == nil {
		t.Fatal("a damaged policy file must be reported")
	}
}
