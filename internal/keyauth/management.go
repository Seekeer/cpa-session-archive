package keyauth

import (
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

//go:embed web/index.html
var managementHTML []byte

const (
	managementBase = "/v0/management/plugins/" + PluginID
	resourceBase   = "/v0/resource/plugins/" + PluginID
)

type managementRequest struct {
	Method  string
	Path    string
	Headers http.Header
	Query   url.Values
	Body    []byte
}

type managementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

func managementRegistration() map[string]any {
	base := "/plugins/" + PluginID
	return map[string]any{
		"Routes": []map[string]string{
			{"Method": http.MethodGet, "Path": base + "/state"},
			{"Method": http.MethodPut, "Path": base + "/policy"},
		},
		"Resources": []map[string]string{{
			"Path":        "/index.html",
			"Menu":        "Доступ ключей",
			"Description": "Choose which auth files each inbound API key may use.",
		}},
	}
}

// SeenKey is an inbound key the plugin saw in a request since it started.
type SeenKey struct {
	ClientKeyID string `json:"client_key_id"`
	LastSeen    string `json:"last_seen"`
}

// State is the management view of the plugin.
type State struct {
	Plugin         string     `json:"plugin"`
	Version        string     `json:"version"`
	StatePath      string     `json:"state_path"`
	Policy         Policy     `json:"policy"`
	Auths          []AuthFile `json:"auths"`
	AuthsError     string     `json:"auths_error,omitempty"`
	AuthsFetchedAt string     `json:"auths_fetched_at,omitempty"`
	SeenKeys       []SeenKey  `json:"seen_keys"`
}

func (p *Plugin) state() State {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := State{
		Plugin:     PluginID,
		Version:    Version,
		StatePath:  p.statePath,
		Policy:     p.policy,
		Auths:      append([]AuthFile{}, p.auths...),
		AuthsError: p.authsError,
		SeenKeys:   make([]SeenKey, 0, len(p.seen)),
	}
	if !p.authsFetchedAt.IsZero() {
		out.AuthsFetchedAt = timestamp(p.authsFetchedAt)
	}
	for id, at := range p.seen {
		out.SeenKeys = append(out.SeenKeys, SeenKey{ClientKeyID: id, LastSeen: timestamp(at)})
	}
	sort.Slice(out.SeenKeys, func(i, j int) bool { return out.SeenKeys[i].ClientKeyID < out.SeenKeys[j].ClientKeyID })
	return out
}

func jsonResponse(status int, v any) ([]byte, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return ok(managementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Content-Type":  []string{"application/json"},
			"Cache-Control": []string{"no-store"},
		},
		Body: body,
	})
}

func errorResponse(status int, message string, extra map[string]any) ([]byte, error) {
	body := map[string]any{"error": message}
	for k, v := range extra {
		body[k] = v
	}
	return jsonResponse(status, body)
}

func (p *Plugin) handleManagement(raw []byte) ([]byte, error) {
	var r managementRequest
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	path := strings.TrimRight(r.Path, "/")
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(path, resourceBase):
		status, body := http.StatusNotFound, []byte("not found")
		if strings.TrimPrefix(path, resourceBase) == "/index.html" {
			status, body = http.StatusOK, managementHTML
		}
		return ok(managementResponse{
			StatusCode: status,
			Headers: http.Header{
				"Content-Type":  []string{"text/html; charset=utf-8"},
				"Cache-Control": []string{"no-store, max-age=0"},
			},
			Body: body,
		})
	case r.Method == http.MethodGet && path == managementBase+"/state":
		// The page needs current statuses, so the list is read on every load.
		p.refreshAuths()
		return jsonResponse(http.StatusOK, p.state())
	case r.Method == http.MethodPut && path == managementBase+"/policy":
		return p.putPolicy(r.Body)
	default:
		return errorResponse(http.StatusNotFound, "not found", nil)
	}
}

func (p *Plugin) putPolicy(body []byte) ([]byte, error) {
	var submitted Policy
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&submitted); err != nil {
		return errorResponse(http.StatusBadRequest, "request body must be a policy JSON object", nil)
	}
	policy, err := submitted.Normalize()
	if err != nil {
		var invalidPolicy *ValidationError
		if errors.As(err, &invalidPolicy) {
			return errorResponse(http.StatusBadRequest, invalidPolicy.Message, nil)
		}
		return nil, err
	}

	p.mu.Lock()
	if p.statePath == "" {
		p.mu.Unlock()
		return errorResponse(http.StatusServiceUnavailable, "the plugin is not configured yet", nil)
	}
	if submitted.Revision != p.policy.Revision {
		current := p.policy.Revision
		p.mu.Unlock()
		return errorResponse(http.StatusConflict, "the policy was changed by someone else; reload it before saving", map[string]any{"revision": current})
	}
	policy.Revision = p.policy.Revision + 1
	policy.UpdatedAt = timestamp(p.now())
	if err := savePolicy(p.statePath, policy); err != nil {
		p.mu.Unlock()
		return errorResponse(http.StatusInternalServerError, err.Error(), nil)
	}
	p.policy = policy
	p.rules = compile(policy)
	p.mu.Unlock()
	return jsonResponse(http.StatusOK, p.state())
}
