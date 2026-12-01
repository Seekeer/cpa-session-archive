package archive

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"gopkg.in/yaml.v3"
)

type pluginConfig struct {
	Enabled              bool   `yaml:"enabled"`
	Endpoint             string `yaml:"endpoint"`
	SpoolPath            string `yaml:"spool_path"`
	SpoolMaxBytes        int64  `yaml:"spool_max_bytes"`
	MaxBodyBytes         int    `yaml:"max_body_bytes"`
	Timeout              string `yaml:"timeout"`
	StoreUpstreamRequest bool   `yaml:"store_upstream_request"`
}
type lifecycle struct {
	ConfigYAML []byte `json:"config_yaml"`
}
type state struct {
	Record
	chunks bytes.Buffer
}
type Plugin struct {
	mu            sync.Mutex
	active        map[string]*state
	delivery      *delivery
	usageDelivery *delivery
	stopped       bool
	client        *http.Client
	endpoint      string
	max           int
	storeUpstream bool
}
type envelope struct {
	OK     bool `json:"ok"`
	Result any  `json:"result,omitempty"`
	Error  any  `json:"error,omitempty"`
}
type intercept struct {
	RequestID, TraceID, SourceFormat, Model, RequestedModel string
	Stream                                                  bool
	Headers                                                 http.Header
	RequestHeaders                                          http.Header
	OriginalRequest, RequestBody, Body                      []byte
	StatusCode                                              int
	Metadata                                                map[string]any
	ChunkIndex                                              int
}
type completion struct {
	RequestID, TraceID, SourceFormat, Model, RequestedModel, Outcome, Error string
	Stream                                                                  bool
	StatusCode                                                              int
	StartedAt, CompletedAt                                                  time.Time
	Metadata                                                                map[string]any
}

func NewPlugin() *Plugin {
	transport := &http.Transport{
		Proxy:       nil,
		DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	}
	return &Plugin{active: map[string]*state{}, client: &http.Client{Timeout: 5 * time.Second, Transport: transport}, max: 64 << 20}
}
func ok(v any) ([]byte, error) { return json.Marshal(envelope{OK: true, Result: v}) }
func (p *Plugin) Handle(method string, raw []byte) ([]byte, error) {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		return p.configure(raw)
	case "management.register":
		return ok(p.managementRegistration())
	case "management.handle":
		return p.handleManagement(raw)
	case "request.intercept_before":
		var r intercept
		if json.Unmarshal(raw, &r) != nil {
			return nil, errors.New("invalid request")
		}
		p.captureRequest(r, false)
		return ok(map[string]any{})
	case "request.intercept_after":
		var r intercept
		if json.Unmarshal(raw, &r) != nil {
			return nil, errors.New("invalid request")
		}
		p.captureRequest(r, true)
		return ok(map[string]any{})
	case "response.intercept_after":
		var r intercept
		if json.Unmarshal(raw, &r) != nil {
			return nil, errors.New("invalid response")
		}
		p.captureResponse(r)
		return ok(map[string]any{})
	case "response.intercept_stream_chunk":
		var r intercept
		if json.Unmarshal(raw, &r) != nil {
			return nil, errors.New("invalid chunk")
		}
		p.captureChunk(r)
		return ok(map[string]any{})
	case "usage.handle":
		if err := p.captureUsage(raw); err != nil {
			log.Printf("archive usage capture failed: %v", err)
			return nil, err
		}
		return ok(map[string]any{})
	case "request.complete":
		var r completion
		if json.Unmarshal(raw, &r) != nil {
			return nil, errors.New("invalid completion")
		}
		if err := p.complete(r); err != nil {
			log.Printf("archive completion failed: %v", err)
			return nil, err
		}
		return ok(map[string]any{})
	default:
		return nil, errors.New("unknown method")
	}
}
func (p *Plugin) configure(raw []byte) ([]byte, error) {
	var l lifecycle
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, err
	}
	c := pluginConfig{Enabled: true, SpoolMaxBytes: defaultSpoolBytes, MaxBodyBytes: 64 << 20, Timeout: "5s"}
	if err := yaml.Unmarshal(l.ConfigYAML, &c); err != nil {
		return nil, err
	}
	if c.MaxBodyBytes <= 0 || c.MaxBodyBytes > 64<<20 || c.SpoolMaxBytes <= 0 {
		return nil, errors.New("max_body_bytes must be between 1 and 67108864; spool_max_bytes must be positive")
	}
	timeout, err := time.ParseDuration(c.Timeout)
	if err != nil || timeout <= 0 {
		return nil, errors.New("timeout must be a positive duration")
	}
	endpoint := strings.TrimRight(strings.TrimSpace(c.Endpoint), "/")
	if endpoint == "" {
		endpoint = "http://127.0.0.1:8080"
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("endpoint must be an HTTP(S) base URL without credentials, query or fragment")
	}
	endpoint += "/ingest"
	if c.SpoolPath == "" {
		configDir, err := os.UserConfigDir()
		if err != nil {
			return nil, fmt.Errorf("locate default spool: %w", err)
		}
		c.SpoolPath = filepath.Join(configDir, pluginID, "spool.sqlite")
	}
	path, err := filepath.Abs(c.SpoolPath)
	if err != nil {
		return nil, fmt.Errorf("resolve spool path: %w", err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return nil, errors.New("archive plugin is shut down")
	}
	if p.delivery == nil {
		spool, err := openSpool(path, endpoint, c.SpoolMaxBytes)
		if err != nil {
			return nil, fmt.Errorf("open archive spool: %w", err)
		}
		usageEndpoint := endpoint + "/usage"
		usagePath := path + ".usage"
		usageSpool, err := openSpool(usagePath, usageEndpoint, min(c.SpoolMaxBytes, maxUsageSpoolBytes))
		if err != nil {
			_ = spool.db.Close()
			return nil, fmt.Errorf("open usage spool: %w", err)
		}
		p.delivery = startDelivery(spool, path, endpoint, p.client.Transport, timeout)
		p.usageDelivery = startDelivery(usageSpool, usagePath, usageEndpoint, p.client.Transport, timeout)
	} else if p.delivery.path != path || p.endpoint != endpoint || p.delivery.spool.maxBytes != c.SpoolMaxBytes {
		return nil, errors.New("changing endpoint or spool settings requires restarting the archive plugin")
	} else {
		p.delivery.timeout.Store(int64(timeout))
		p.usageDelivery.timeout.Store(int64(timeout))
	}
	p.endpoint = endpoint
	p.client = &http.Client{Timeout: timeout, Transport: p.client.Transport}
	p.max = c.MaxBodyBytes
	p.storeUpstream = c.StoreUpstreamRequest
	// Request hooks capture the prompt once. Schema 5 keeps full request bodies
	// and chunk history out of each subsequent streaming callback.
	reg := map[string]any{"schema_version": 5, "metadata": map[string]any{"Name": "cpa-session-archive", "Version": Version, "Author": "OneTwo", "GitHubRepository": "https://github.com/linonetwo/cpa-session-archive", "ConfigFields": []any{}}, "capabilities": map[string]any{"request_interceptor": true, "request_lifecycle_plugin": true, "response_interceptor": true, "response_stream_interceptor": true, "usage_plugin": true, "management_api": true}}
	return ok(reg)
}
func (p *Plugin) captureRequest(r intercept, afterAuth bool) {
	if r.RequestID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.active[r.RequestID]
	if s == nil {
		s = &state{}
		s.RequestID = r.RequestID
		p.active[r.RequestID] = s
	}
	s.TraceID = r.TraceID
	s.SourceFormat = r.SourceFormat
	s.Model = r.Model
	s.RequestedModel = r.RequestedModel
	s.Stream = r.Stream
	s.Metadata = sanitizeMeta(r.Metadata)
	if !afterAuth {
		enrichDesktopMetadata(&s.Record, r.Headers)
	}
	if afterAuth {
		if p.storeUpstream && len(r.Body) > 0 {
			s.UpstreamRequest = limit(r.Body, p.max, &s.Truncated)
		}
	} else {
		if len(r.Body) > 0 {
			s.OriginalRequest = limit(r.Body, p.max, &s.Truncated)
		}
		enrichGenericFacets(&s.Record, r.Headers, r.Body)
		if s.Summary == "" {
			s.Summary = extractConversationSummary(r.Body)
		}
	}
	s.SessionID = sessionID(&s.Record, r.Metadata, s.OriginalRequest, s.UpstreamRequest)
	s.ParentResponseID = firstJSON(s.OriginalRequest, s.UpstreamRequest, "previous_response_id")
	keyID := archiveKeyID(r.Metadata)
	principalID := findString(r.Metadata, "principal_id")
	credentialHash := firstNonEmpty(
		findString(r.Metadata, "credential_hash"),
		findString(r.Metadata, "key_hash"),
		findString(r.Metadata, "api_key_hash"),
	)
	if headerKeyID := nativeKeyHash(r.Headers); headerKeyID != "" {
		keyID = headerKeyID
		if credentialHash == "" {
			credentialHash = headerKeyID
		}
	}
	// The post-auth hook may no longer carry the Authorization header and its
	// metadata can contain only the host-salted caller_scope. Never downgrade a
	// native identity captured by the initial request hook.
	if s.KeyID == "" || keyID != findString(r.Metadata, "caller_scope") {
		s.KeyID = keyID
	}
	if principalID != "" {
		s.PrincipalID = principalID
	}
	if credentialHash != "" {
		s.CredentialHash = credentialHash
	}
}
func (p *Plugin) captureResponse(r intercept) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.active[r.RequestID]; s != nil {
		s.StatusCode = r.StatusCode
		s.Response = limit(r.Body, p.max, &s.Truncated)
		s.ResponseID = firstJSON(r.Body, "id")
	}
}
func (p *Plugin) captureChunk(r intercept) {
	if r.ChunkIndex < 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.active[r.RequestID]; s != nil {
		remaining := p.max - s.chunks.Len()
		if remaining <= 0 {
			s.Truncated = true
			return
		}
		b := r.Body
		if len(b) > remaining {
			b = b[:remaining]
			s.Truncated = true
		}
		s.chunks.Write(b)
	}
}
func (p *Plugin) complete(r completion) error {
	if r.RequestID == "" {
		return errors.New("archive completion has no request ID")
	}
	p.mu.Lock()
	s := p.active[r.RequestID]
	delete(p.active, r.RequestID)
	delivery := p.delivery
	p.mu.Unlock()
	if s == nil {
		s = &state{Record: Record{RequestID: r.RequestID}}
	}
	s.TraceID = r.TraceID
	s.SourceFormat = r.SourceFormat
	s.Model = r.Model
	s.RequestedModel = r.RequestedModel
	s.Stream = r.Stream
	s.Outcome = r.Outcome
	s.StatusCode = r.StatusCode
	s.Error = r.Error
	s.StartedAt = r.StartedAt
	s.CompletedAt = r.CompletedAt
	if s.SessionID == "" || s.SessionID == "request:" {
		s.SessionID = sessionID(&s.Record, r.Metadata, s.OriginalRequest, s.UpstreamRequest)
	}
	if s.SessionID == "" || s.SessionID == "request:" {
		s.SessionID = "request:" + r.RequestID
	}
	if len(s.Response) == 0 && s.chunks.Len() > 0 {
		s.Response = append([]byte(nil), s.chunks.Bytes()...)
	}
	if s.ResponseID == "" {
		s.ResponseID = responseID(s.Response)
	}
	if s.ResponsePreview == "" {
		s.ResponsePreview = extractResponsePreview(s.Response)
	}
	addCompletionFacets(&s.Record)
	if delivery == nil {
		return errors.New("archive delivery has not been configured")
	}
	return delivery.enqueue(s.RequestID, s.Record)
}

func extractResponsePreview(body []byte) string {
	if terminal, ok := terminalSSEPayload(body); ok {
		body = terminal
	}
	var root any
	if json.Unmarshal(body, &root) != nil {
		return ""
	}
	var candidates []string
	var walk func(any)
	walk = func(value any) {
		switch item := value.(type) {
		case []any:
			for _, child := range item {
				walk(child)
			}
		case map[string]any:
			typeName := strings.ToLower(fmt.Sprint(item["type"]))
			if typeName == "function_call" || typeName == "custom_tool_call" {
				if name := strings.TrimSpace(fmt.Sprint(item["name"])); name != "" && name != "<nil>" {
					candidates = append(candidates, "工具调用："+name)
				}
			}
			if role := strings.ToLower(fmt.Sprint(item["role"])); role == "assistant" || strings.Contains(typeName, "output_text") {
				for _, key := range []string{"text", "output_text", "content"} {
					walkPreviewText(item[key], &candidates)
				}
			}
			for _, key := range []string{"response", "output", "content"} {
				walk(item[key])
			}
		}
	}
	walk(root)
	if len(candidates) == 0 {
		return ""
	}
	return compactPreview(candidates[len(candidates)-1], 240)
}

func walkPreviewText(value any, out *[]string) {
	switch item := value.(type) {
	case string:
		if text := strings.TrimSpace(item); text != "" {
			*out = append(*out, text)
		}
	case []any:
		for _, child := range item {
			walkPreviewText(child, out)
		}
	case map[string]any:
		for _, key := range []string{"text", "output_text", "content"} {
			walkPreviewText(item[key], out)
		}
	}
}

func compactPreview(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return value
}
func addCompletionFacets(rec *Record) {
	if rec.Facets == nil {
		rec.Facets = map[string][]string{}
	}
	add := func(k, v string) {
		if strings.TrimSpace(v) != "" {
			rec.Facets[k] = []string{v}
		}
	}
	add("session.id", rec.SessionID)
	add("model.requested", rec.RequestedModel)
	add("model.resolved", rec.Model)
	add("source.format", rec.SourceFormat)
	add("outcome", rec.Outcome)
	add("key.id", rec.KeyID)
	add("principal.id", rec.PrincipalID)
	add("credential.hash", rec.CredentialHash)
	if rec.Metadata != nil {
		add("provider.target", findString(rec.Metadata, "target_provider"))
		add("model.target", findString(rec.Metadata, "target_model"))
		add("auth.group", findString(rec.Metadata, "group"))
		add("auth.id", findString(rec.Metadata, "selected_auth_id"))
		// caller_scope is a host-salted compatibility identity. Once CPA has
		// supplied a native Key identity, indexing both would make one caller
		// appear twice and the salted value cannot be resolved to a CPAMP alias.
		callerScope := findString(rec.Metadata, "caller_scope")
		if callerScope == rec.KeyID {
			add("caller.scope", callerScope)
		}
		add("request.path", findString(rec.Metadata, "request_path"))
	}
	rec.Facets["stream"] = []string{fmt.Sprint(rec.Stream)}
	if rec.StatusCode > 0 {
		rec.Facets["status.code"] = []string{fmt.Sprint(rec.StatusCode)}
	}
}
func (p *Plugin) Shutdown() {
	p.mu.Lock()
	p.stopped = true
	delivery := p.delivery
	usageDelivery := p.usageDelivery
	p.mu.Unlock()
	if delivery != nil {
		delivery.close()
	}
	if usageDelivery != nil {
		usageDelivery.close()
	}
}
func limit(b []byte, n int, t *bool) []byte {
	if len(b) > n {
		*t = true
		b = b[:n]
	}
	return append([]byte(nil), b...)
}
func firstJSON(bs ...any) string {
	var key string
	var arr [][]byte
	for _, x := range bs {
		switch v := x.(type) {
		case []byte:
			arr = append(arr, v)
		case string:
			key = v
		}
	}
	for _, b := range arr {
		if v := gjson.GetBytes(b, key).String(); v != "" {
			return v
		}
	}
	return ""
}
func responseID(b []byte) string {
	for _, line := range bytes.Split(b, []byte("\n")) {
		line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if v := gjson.GetBytes(line, "response.id").String(); v != "" {
			return v
		}
		if v := gjson.GetBytes(line, "id").String(); strings.HasPrefix(v, "resp_") {
			return v
		}
	}
	return ""
}
func sessionID(rec *Record, m map[string]any, bs ...[]byte) string {
	// Codex Desktop creates a new execution_session_id for retries and remote
	// executions inside one visible task.  The thread identity carried by the
	// client is the durable archive boundary; execution IDs remain metadata.
	if rec != nil {
		if v := firstNonEmpty(rec.ThreadID, stableWindowID(rec.WindowID)); v != "" {
			return v
		}
	}
	for _, b := range bs {
		for _, k := range []string{"thread_id", "session_id", "client_metadata.thread_id", "client_metadata.session_id", "prompt_cache_key", "client_metadata.x-codex-window-id"} {
			if v := gjson.GetBytes(b, k).String(); v != "" {
				return firstNonEmpty(stableWindowID(v), v)
			}
		}
		u := gjson.GetBytes(b, "metadata.user_id").String()
		if strings.HasPrefix(u, "{") {
			if v := gjson.Get(u, "session_id").String(); v != "" {
				return v
			}
		}
	}
	if v := findString(m, "thread_id", "session_id"); v != "" {
		return v
	}
	if v := findString(m, "execution_session_id", "derived_session_id"); v != "" {
		return v
	}
	return "request:" + findString(m, "request_id")
}

func stableWindowID(v string) string {
	v = strings.TrimSpace(v)
	if i := strings.IndexByte(v, ':'); i > 0 {
		return v[:i]
	}
	return v
}
func findString(v any, keys ...string) string {
	wanted := map[string]bool{}
	for _, k := range keys {
		wanted[k] = true
	}
	var walk func(any) string
	walk = func(x any) string {
		if m, ok := x.(map[string]any); ok {
			for k, v := range m {
				if wanted[strings.ToLower(k)] {
					if s, ok := v.(string); ok && s != "" {
						return s
					}
				}
			}
			for _, v := range m {
				if s := walk(v); s != "" {
					return s
				}
			}
		}
		return ""
	}
	return walk(v)
}
func enrichDesktopMetadata(rec *Record, h http.Header) {
	rec.Client = firstNonEmpty(h.Get("Originator"), h.Get("User-Agent"))
	rec.ThreadID = firstNonEmpty(h.Get("Thread-Id"), h.Get("X-Thread-Id"))
	rec.WindowID = h.Get("X-Codex-Window-Id")
	raw := h.Get("X-Codex-Turn-Metadata")
	if raw == "" {
		return
	}
	var meta struct {
		SessionID    string `json:"session_id"`
		ThreadID     string `json:"thread_id"`
		TurnID       string `json:"turn_id"`
		WindowID     string `json:"window_id"`
		RequestKind  string `json:"request_kind"`
		ThreadSource string `json:"thread_source"`
		Workspaces   map[string]struct {
			AssociatedRemoteURLs map[string]string `json:"associated_remote_urls"`
		} `json:"workspaces"`
	}
	if json.Unmarshal([]byte(raw), &meta) != nil {
		return
	}
	rec.ThreadID = firstNonEmpty(meta.ThreadID, meta.SessionID, rec.ThreadID)
	rec.TurnID = meta.TurnID
	rec.WindowID = firstNonEmpty(meta.WindowID, rec.WindowID)
	rec.RequestKind = meta.RequestKind
	rec.ThreadSource = strings.ToLower(strings.TrimSpace(meta.ThreadSource))
	paths := make([]string, 0, len(meta.Workspaces))
	for p := range meta.Workspaces {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	if len(paths) > 0 {
		rec.ProjectPath = paths[0]
		rec.ProjectName = filepath.Base(strings.ReplaceAll(paths[0], "\\", "/"))
		rem := meta.Workspaces[paths[0]].AssociatedRemoteURLs
		for _, k := range []string{"origin", "forgejo", "github", "llm"} {
			if rem[k] != "" {
				rec.GitRemote = rem[k]
				break
			}
		}
	}
}
func extractConversationSummary(body []byte) string {
	candidates := extractConversationSummaries(body)
	if len(candidates) == 0 {
		return ""
	}
	return candidates[len(candidates)-1]
}

func extractConversationSummaryFirst(body []byte) string {
	candidates := extractConversationSummaries(body)
	if len(candidates) == 0 {
		return ""
	}
	return candidates[0]
}

func extractConversationSummaries(body []byte) []string {
	for _, path := range []string{"title", "conversation.title", "metadata.title", "client_metadata.title"} {
		if value := compactSummary(gjson.GetBytes(body, path).String()); value != "" {
			return []string{value}
		}
	}
	var root any
	if json.Unmarshal(body, &root) != nil {
		return nil
	}
	var candidates []string
	var walk func(any)
	walk = func(value any) {
		switch item := value.(type) {
		case map[string]any:
			role, _ := item["role"].(string)
			if strings.EqualFold(role, "user") {
				for _, key := range []string{"text", "prompt", "content", "input"} {
					collectSummaryStrings(item[key], &candidates)
				}
			}
			for _, key := range []string{"input", "messages"} {
				walk(item[key])
			}
		case []any:
			for _, child := range item {
				walk(child)
			}
		}
	}
	walk(root)
	// Some OpenAI-compatible clients send a plain string instead of structured
	// role-tagged messages.
	if len(candidates) == 0 {
		if object, ok := root.(map[string]any); ok {
			collectSummaryStrings(object["input"], &candidates)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	return candidates
}

func collectSummaryStrings(value any, candidates *[]string) {
	switch item := value.(type) {
	case string:
		if summary := meaningfulSummary(item); summary != "" {
			*candidates = append(*candidates, summary)
		}
	case []any:
		for _, child := range item {
			collectSummaryStrings(child, candidates)
		}
	case map[string]any:
		for _, key := range []string{"text", "input_text", "content"} {
			if child, ok := item[key]; ok {
				collectSummaryStrings(child, candidates)
			}
		}
	}
}

// extractConversationUserText returns the complete latest user-authored text
// from an original client request. Unlike extractConversationSummary, this is
// intentionally not length-limited. Callers should use it only on a detail
// route where the user explicitly asked to materialize one turn.
func extractConversationUserText(body []byte) string {
	var root any
	if json.Unmarshal(body, &root) != nil {
		return ""
	}
	var candidates []string
	var walk func(any)
	walk = func(value any) {
		switch item := value.(type) {
		case map[string]any:
			role, _ := item["role"].(string)
			if strings.EqualFold(role, "user") {
				for _, key := range []string{"text", "prompt", "content", "input"} {
					collectUserTextStrings(item[key], &candidates)
				}
			}
			for _, key := range []string{"input", "messages"} {
				walk(item[key])
			}
		case []any:
			for _, child := range item {
				walk(child)
			}
		}
	}
	walk(root)
	if len(candidates) == 0 {
		if object, ok := root.(map[string]any); ok {
			collectUserTextStrings(object["input"], &candidates)
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	return candidates[len(candidates)-1]
}

func collectUserTextStrings(value any, candidates *[]string) {
	switch item := value.(type) {
	case string:
		if text := meaningfulUserText(item); text != "" {
			*candidates = append(*candidates, text)
		}
	case []any:
		for _, child := range item {
			collectUserTextStrings(child, candidates)
		}
	case map[string]any:
		for _, key := range []string{"text", "input_text", "content"} {
			if child, ok := item[key]; ok {
				collectUserTextStrings(child, candidates)
			}
		}
	}
}

func meaningfulSummary(value string) string {
	return compactSummary(meaningfulUserText(value))
}

func meaningfulUserText(value string) string {
	value = strings.TrimSpace(html.UnescapeString(value))
	lower := strings.ToLower(value)
	for _, marker := range []string{"\nuser prompt:\n", "\r\nuser prompt:\r\n"} {
		if pos := strings.LastIndex(lower, marker); pos >= 0 {
			value = strings.TrimSpace(value[pos+len(marker):])
			lower = strings.ToLower(value)
			break
		}
	}
	for {
		lower = strings.ToLower(value)
		matched := false
		for _, tag := range []string{"environment_context", "environment_info", "workspace_info", "in-app-browser-context", "app-context", "context", "editorcontext", "reminderinstructions", "codex_internal_context"} {
			open := "<" + tag
			if !strings.HasPrefix(lower, open) {
				continue
			}
			close := "</" + tag + ">"
			end := strings.Index(lower, close)
			if end < 0 {
				return ""
			}
			value = strings.TrimSpace(value[end+len(close):])
			matched = true
			break
		}
		if !matched {
			break
		}
	}
	value = unwrapSummaryTag(value, "userrequest")
	lower = strings.ToLower(value)
	if strings.HasPrefix(lower, "# files mentioned by the user:") {
		marker := "## my request for codex:"
		if pos := strings.Index(lower, marker); pos >= 0 {
			value = strings.TrimSpace(value[pos+len(marker):])
		} else {
			return ""
		}
	}
	return cleanTurnText(value)
}

func unwrapSummaryTag(value, tag string) string {
	trimmed := strings.TrimSpace(value)
	lower := strings.ToLower(trimmed)
	open := "<" + tag + ">"
	close := "</" + tag + ">"
	if strings.HasPrefix(lower, open) && strings.HasSuffix(lower, close) {
		return strings.TrimSpace(trimmed[len(open) : len(trimmed)-len(close)])
	}
	return trimmed
}
func compactSummary(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	if value == "" {
		return ""
	}
	runes := []rune(value)
	if len(runes) > 160 {
		return string(runes[:160]) + "…"
	}
	return value
}
func enrichGenericFacets(rec *Record, h http.Header, body []byte) {
	if rec.Facets == nil {
		rec.Facets = map[string][]string{}
	}
	if rec.ThreadSource == "" {
		rec.ThreadSource = extractThreadSource(body)
	}
	addFacet := func(k, v string) {
		v = strings.TrimSpace(v)
		if v == "" || len(v) > 2048 {
			return
		}
		for _, old := range rec.Facets[k] {
			if old == v {
				return
			}
		}
		rec.Facets[k] = append(rec.Facets[k], v)
	}
	var addResult func(string, gjson.Result)
	addResult = func(name string, result gjson.Result) {
		if result.IsArray() {
			for _, item := range result.Array() {
				addResult(name, item)
			}
			return
		}
		addFacet(name, result.String())
	}
	addPathValues := func(name, query string) {
		addResult(name, gjson.GetBytes(body, query))
	}
	for _, pair := range [][2]string{
		{"client", rec.Client}, {"client.user_agent", h.Get("User-Agent")},
		{"project.name", rec.ProjectName}, {"project.path", rec.ProjectPath}, {"git.remote", rec.GitRemote},
		{"session.id", rec.SessionID}, {"thread.id", rec.ThreadID}, {"turn.id", rec.TurnID}, {"window.id", rec.WindowID},
		{"request.kind", rec.RequestKind}, {"thread.source", rec.ThreadSource}, {"client.request_id", h.Get("X-Client-Request-Id")},
		{"request.id", h.Get("X-Request-Id")}, {"originator", h.Get("Originator")},
		{"sdk.language", h.Get("X-Stainless-Lang")}, {"sdk.package_version", h.Get("X-Stainless-Package-Version")},
		{"client.os", h.Get("X-Stainless-OS")}, {"client.arch", h.Get("X-Stainless-Arch")},
		{"runtime.name", h.Get("X-Stainless-Runtime")}, {"runtime.version", h.Get("X-Stainless-Runtime-Version")},
		{"anthropic.version", h.Get("Anthropic-Version")}, {"openai.organization", h.Get("OpenAI-Organization")},
		{"openai.project", h.Get("OpenAI-Project")},
	} {
		addFacet(pair[0], pair[1])
	}
	for _, name := range []string{"X-Claude-Code-Session-Id", "X-Session-Id", "Session-Id", "Thread-Id", "X-Thread-Id", "X-Conversation-Id", "X-Project-Id", "X-Workspace-Id"} {
		addFacet("header."+strings.ToLower(name), h.Get(name))
	}
	for _, spec := range [][2]string{
		{"session.id", "session_id"}, {"conversation.id", "conversation_id"}, {"thread.id", "thread_id"},
		{"project.name", "project.name"}, {"project.name", "project"}, {"project.id", "project_id"},
		{"workspace.name", "workspace.name"}, {"workspace.id", "workspace_id"},
		{"project.path", "project.path"}, {"project.path", "workspace.path"}, {"project.path", "cwd"},
		{"git.remote", "repository"}, {"git.remote", "repo"}, {"git.branch", "branch"},
		{"client.name", "metadata.client"}, {"client.name", "metadata.client_name"},
		{"client.version", "metadata.client_version"}, {"client.ide", "metadata.ide"},
		{"client.ide_version", "metadata.ide_version"}, {"client.os", "metadata.os"}, {"client.arch", "metadata.arch"},
		{"project.name", "metadata.project"}, {"workspace.name", "metadata.workspace"}, {"project.path", "metadata.cwd"},
		{"project.name", "client_metadata.project"}, {"workspace.name", "client_metadata.workspace"},
		{"reasoning.effort", "reasoning.effort"}, {"service.tier", "service_tier"}, {"tool.choice", "tool_choice"},
	} {
		addPathValues(spec[0], spec[1])
	}
	for _, spec := range [][2]string{
		{"tool.type", "tools.#.type"}, {"tool.name", "tools.#.name"}, {"tool.name", "tools.#.function.name"},
		{"input.type", "input.#.type"}, {"content.type", "input.#.content.#.type"},
		{"message.role", "messages.#.role"}, {"content.type", "messages.#.content.#.type"},
	} {
		addPathValues(spec[0], spec[1])
	}
	if rec.ProjectName == "" {
		rec.ProjectName = firstNonEmpty(firstFacet(rec.Facets, "project.name"), firstFacet(rec.Facets, "workspace.name"))
	}
	if rec.ProjectPath == "" {
		rec.ProjectPath = firstFacet(rec.Facets, "project.path")
	}
	if rec.GitRemote == "" {
		rec.GitRemote = firstFacet(rec.Facets, "git.remote")
	}
}

func extractThreadSource(body []byte) string {
	if direct := strings.TrimSpace(gjson.GetBytes(body, "client_metadata.thread_source").String()); direct != "" {
		return strings.ToLower(direct)
	}
	raw := gjson.GetBytes(body, "client_metadata.x-codex-turn-metadata").String()
	if raw == "" {
		return ""
	}
	var meta struct {
		ThreadSource string `json:"thread_source"`
	}
	if json.Unmarshal([]byte(raw), &meta) != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(meta.ThreadSource))
}
func firstFacet(facets map[string][]string, name string) string {
	if values := facets[name]; len(values) > 0 {
		return values[0]
	}
	return ""
}
func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// archiveKeyID keeps attribution on the same identity used by CPA Manager Plus
// and the native access-policy plugin. Host caller_scope is intentionally a
// different salted fingerprint and remains only a compatibility fallback.
func archiveKeyID(metadata map[string]any) string {
	return firstNonEmpty(
		findString(metadata, "key_name", "key_alias", "principal_name", "key_id"),
		findString(metadata, "key_hash"),
		findString(metadata, "principal"),
		findString(metadata, "caller_scope"),
	)
}

func nativeKeyHash(headers http.Header) string {
	raw := strings.TrimSpace(headers.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(raw), "bearer ") {
		raw = strings.TrimSpace(raw[len("bearer "):])
	}
	if raw == "" {
		raw = strings.TrimSpace(headers.Get("X-API-Key"))
	}
	return clientKeyID(raw)
}

func sanitizeMeta(m map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"key_id", "key_hash", "requested_model", "target_provider", "target_model", "group", "execution_session_id", "derived_session_id", "caller_scope", "request_path", "selected_auth_id"} {
		if v := findString(m, k); v != "" {
			out[k] = v
		}
	}
	return out
}
