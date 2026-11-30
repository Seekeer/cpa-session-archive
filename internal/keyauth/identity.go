package keyauth

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// callerScopePrefix is the namespace CPA uses for the caller_scope request
// metadata: sha256(prefix + key), see sdk/cliproxy/session.CallerScope.
const callerScopePrefix = "cli-proxy-api:caller-scope:v1\x00"

// ClientKeyID returns the lowercase SHA-256 hex digest of a raw key, the same
// client_key_id the session archive and the hourly usage report use.
func ClientKeyID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func callerScope(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(callerScopePrefix + raw))
	return hex.EncodeToString(sum[:])
}

func headerValue(headers map[string][]string, name string) string {
	for key, values := range headers {
		if strings.EqualFold(key, name) {
			for _, value := range values {
				if value = strings.TrimSpace(value); value != "" {
					return value
				}
			}
		}
	}
	return ""
}

// bearerToken mirrors CPA's config access provider: "Bearer <key>" yields the
// key, any other Authorization value is used as it is.
func bearerToken(header string) string {
	parts := strings.SplitN(header, " ", 2)
	if len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
		return strings.TrimSpace(parts[1])
	}
	return header
}

// requestClientKeyID finds the client_key_id of the key CPA authenticated.
// CPA checks Authorization, X-Goog-Api-Key and X-Api-Key in that order. When
// the host passes caller_scope, the candidate whose scope matches wins, so a
// request carrying several credentials is attributed to the key CPA accepted.
// It returns "" when the key cannot be identified (for example a key sent in
// the query string). Raw keys never leave this function.
func requestClientKeyID(headers map[string][]string, metadata map[string]any) string {
	candidates := []string{
		bearerToken(headerValue(headers, "Authorization")),
		headerValue(headers, "X-Goog-Api-Key"),
		headerValue(headers, "X-Api-Key"),
	}
	scope := ""
	if value, ok := metadata["caller_scope"]; ok && value != nil {
		scope = strings.ToLower(strings.TrimSpace(fmt.Sprint(value)))
	}
	for _, raw := range candidates {
		if raw == "" {
			continue
		}
		if scope == "" || callerScope(raw) == scope {
			return ClientKeyID(raw)
		}
	}
	return ""
}
