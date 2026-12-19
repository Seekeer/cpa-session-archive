package archive

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const pluginID = "cpa-session-archive"

//go:embed web/index.html
var managementHTML []byte

func managementPage(now time.Time) []byte {
	zone := strings.TrimPrefix(os.Getenv("TZ"), ":")
	if zone == "" {
		if target, err := os.Readlink("/etc/localtime"); err == nil {
			_, zone, _ = strings.Cut(target, "/zoneinfo/")
		}
	}
	_, offset := now.Zone()
	replacement := fmt.Sprintf(`<meta name="usage-time-zone" content="%s" data-offset="%d" />`, html.EscapeString(zone), offset)
	return bytes.Replace(managementHTML, []byte(`<meta name="usage-time-zone" content="" data-offset="0" />`), []byte(replacement), 1)
}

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

func (p *Plugin) managementRegistration() map[string]any {
	base := "/plugins/" + pluginID
	return map[string]any{"Routes": []map[string]string{{"Method": "GET", "Path": base + "/stats"}, {"Method": "GET", "Path": base + "/facets"}, {"Method": "GET", "Path": base + "/sessions"}, {"Method": "GET", "Path": base + "/turns"}, {"Method": "GET", "Path": base + "/turn-text"}, {"Method": "GET", "Path": base + "/requests"}, {"Method": "GET", "Path": base + "/request-context"}, {"Method": "GET", "Path": base + "/request-view"}, {"Method": "GET", "Path": base + "/export"}, {"Method": "GET", "Path": base + "/identity-mappings"}, {"Method": "PUT", "Path": base + "/identity-mappings"}, {"Method": "GET", "Path": base + "/usage/hourly"}}, "Resources": []map[string]string{{"Path": "/index.html", "Menu": "Архив сессий", "Description": "Browse archived projects, sessions and training data."}, {"Path": "/usage.html", "Menu": "Расход токенов", "Description": "Hourly token usage by API key."}}}
}
func (p *Plugin) handleManagement(raw []byte) ([]byte, error) {
	var r managementRequest
	if e := json.Unmarshal(raw, &r); e != nil {
		return nil, e
	}
	path := strings.TrimRight(r.Path, "/")
	resource := "/v0/resource/plugins/" + pluginID
	if r.Method == http.MethodGet && strings.HasPrefix(path, resource) {
		status := http.StatusNotFound
		body := []byte("not found")
		if name := strings.TrimPrefix(path, resource); name == "/index.html" || name == "/usage.html" {
			status = http.StatusOK
			body = managementPage(time.Now())
		}
		return ok(managementResponse{
			StatusCode: status,
			Headers: http.Header{
				"Content-Type":  []string{"text/html; charset=utf-8"},
				"Cache-Control": []string{"no-store, max-age=0"},
			},
			Body: body,
		})
	}
	base := "/v0/management/plugins/" + pluginID
	var target string
	drop := map[string]bool{}
	switch {
	case r.Method == http.MethodGet && path == base+"/stats":
		target = "/v1/stats"
	case r.Method == http.MethodGet && path == base+"/facets":
		target = "/v1/facets"
	case r.Method == http.MethodGet && path == base+"/usage/hourly":
		target = "/v1/usage/hourly"
	case (r.Method == http.MethodGet || r.Method == http.MethodPut) && path == base+"/identity-mappings":
		target = "/v1/identity-mappings"
	case r.Method == http.MethodGet && path == base+"/sessions":
		if id := r.Query.Get("id"); id != "" {
			target = "/v1/sessions/" + url.PathEscape(id)
			drop["id"] = true
		} else {
			target = "/v1/sessions"
		}
	case r.Method == http.MethodGet && path == base+"/requests":
		target = "/v1/requests/" + url.PathEscape(r.Query.Get("id"))
		drop["id"] = true
	case r.Method == http.MethodGet && path == base+"/request-context":
		target = "/v1/request-context"
	case r.Method == http.MethodGet && path == base+"/request-view":
		target = "/v1/request-view"
	case r.Method == http.MethodGet && path == base+"/turns":
		target = "/v1/turns"
	case r.Method == http.MethodGet && path == base+"/turn-text":
		target = "/v1/turn-text"
	case r.Method == http.MethodGet && path == base+"/export":
		target = "/v1/export-tickets"
		if id := r.Query.Get("id"); id != "" {
			r.Query.Set("session_id", id)
		}
		drop["id"] = true
	default:
		return ok(managementResponse{StatusCode: 404, Body: []byte("{\"error\":\"not found\"}")})
	}
	p.mu.Lock()
	endpoint, client := p.endpoint, p.client
	p.mu.Unlock()
	u := strings.TrimSuffix(endpoint, "/ingest") + target
	if len(r.Query) > 0 {
		q := url.Values{}
		for k, v := range r.Query {
			if !drop[k] {
				q[k] = v
			}
		}
		if len(q) > 0 {
			u += "?" + q.Encode()
		}
	}
	req, err := http.NewRequest(r.Method, u, bytes.NewReader(r.Body))
	if err != nil {
		return nil, err
	}
	if len(r.Body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, e := client.Do(req)
	if e != nil {
		body, _ := json.Marshal(map[string]string{"error": "collector unavailable", "detail": fmt.Sprintf("%s: %v", u, e)})
		return ok(managementResponse{StatusCode: 502, Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: body})
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	headers := http.Header{"Content-Type": []string{resp.Header.Get("Content-Type")}}
	if v := resp.Header.Get("Content-Disposition"); v != "" {
		headers.Set("Content-Disposition", v)
	}
	return ok(managementResponse{StatusCode: resp.StatusCode, Headers: headers, Body: body})
}
