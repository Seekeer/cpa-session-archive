package keyauth

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestClientKeyIDMatchesTheUsageReport(t *testing.T) {
	sum := sha256.Sum256([]byte("sk-example"))
	if got := ClientKeyID("  sk-example \n"); got != hex.EncodeToString(sum[:]) {
		t.Fatalf("ClientKeyID = %s", got)
	}
	if ClientKeyID("  ") != "" {
		t.Fatal("blank keys have no ID")
	}
}

func TestRequestClientKeyIDFollowsCPAAuthentication(t *testing.T) {
	cases := []struct {
		name     string
		headers  map[string][]string
		metadata map[string]any
		want     string
	}{
		{"bearer", map[string][]string{"Authorization": {"Bearer sk-a"}}, nil, ClientKeyID("sk-a")},
		{"lowercase header and scheme", map[string][]string{"authorization": {"bearer   sk-a "}}, nil, ClientKeyID("sk-a")},
		{"raw authorization", map[string][]string{"Authorization": {"sk-a"}}, nil, ClientKeyID("sk-a")},
		{"anthropic", map[string][]string{"X-Api-Key": {"sk-b"}}, nil, ClientKeyID("sk-b")},
		{"google", map[string][]string{"X-Goog-Api-Key": {"sk-c"}}, nil, ClientKeyID("sk-c")},
		{"authorization wins without scope", map[string][]string{"Authorization": {"Bearer sk-a"}, "X-Api-Key": {"sk-b"}}, nil, ClientKeyID("sk-a")},
		{
			"caller scope picks the accepted key",
			map[string][]string{"Authorization": {"Bearer upstream-token"}, "X-Api-Key": {"sk-b"}},
			map[string]any{"caller_scope": callerScope("sk-b")},
			ClientKeyID("sk-b"),
		},
		{
			"query keys are not visible",
			map[string][]string{"Authorization": {"Bearer other"}},
			map[string]any{"caller_scope": callerScope("query-key")},
			"",
		},
		{"no credentials", map[string][]string{"Content-Type": {"application/json"}}, nil, ""},
	}
	for _, tc := range cases {
		if got := requestClientKeyID(tc.headers, tc.metadata); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestCallerScopeMatchesCPA(t *testing.T) {
	// sdk/cliproxy/session.CallerScope("sk-test") in CLIProxyAPI v8.
	sum := sha256.Sum256([]byte("cli-proxy-api:caller-scope:v1\x00sk-test"))
	if callerScope(" sk-test ") != hex.EncodeToString(sum[:]) {
		t.Fatal("caller scope derivation differs from CPA")
	}
}
