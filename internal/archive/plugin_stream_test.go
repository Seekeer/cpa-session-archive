package archive

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func registerStreamTestPlugin(t *testing.T, endpoint string, storeUpstream bool) (*Plugin, int) {
	t.Helper()
	plugin := NewPlugin()
	t.Cleanup(plugin.Shutdown)
	config, err := json.Marshal(lifecycle{ConfigYAML: []byte(fmt.Sprintf(
		"endpoint: %s\nspool_path: %s\nstore_upstream_request: %t\n",
		endpoint, filepath.Join(t.TempDir(), "outbox.sqlite"), storeUpstream))})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := plugin.Handle("plugin.register", config)
	if err != nil {
		t.Fatal(err)
	}
	var registration struct {
		OK     bool `json:"ok"`
		Result struct {
			SchemaVersion int `json:"schema_version"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &registration); err != nil || !registration.OK {
		t.Fatalf("invalid registration: %s, %v", raw, err)
	}
	return plugin, registration.Result.SchemaVersion
}

func TestPluginAdvertisesStreamPayloadOmissions(t *testing.T) {
	// CPA only omits OriginalRequest/RequestBody from payload chunks at schema
	// 3+, and HistoryChunks at schema 5+. Sending them again for every token
	// copies and decodes the complete prompt even though captureChunk needs none.
	_, schema := registerStreamTestPlugin(t, "http://127.0.0.1:1", false)
	if schema < 5 {
		t.Fatalf("schema %d repeats request bodies or history on every stream chunk; want >= 5", schema)
	}
}

func TestStreamingCaptureWithoutRepeatedRequestPayloads(t *testing.T) {
	const delta = "event: response.output_text.delta\ndata: {\"delta\":\"hello\"}\n\n"
	const terminal = `{"type":"response.completed","response":{"id":"resp-test","output_text":"hello"}}`
	for _, storeUpstream := range []bool{false, true} {
		for _, tc := range []struct {
			name     string
			last     string
			outcome  string
			err      string
			response string
		}{
			{"completed", "event: response.completed\ndata: " + terminal + "\n\n", "succeeded", "", `{"response":{"id":"resp-test","output_text":"hello"},"type":"response.completed"}`},
			{"interrupted", "", "canceled", "client disconnected", delta},
			{"failed", "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-test\"}}\n\n", "failed", "upstream failed", delta + "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-test\"}}\n\n"},
		} {
			t.Run(fmt.Sprintf("%s/upstream=%t", tc.name, storeUpstream), func(t *testing.T) {
				store, err := OpenStore(filepath.Join(t.TempDir(), "archive.sqlite"), storeUpstream)
				if err != nil {
					t.Fatal(err)
				}
				defer store.DB.Close()
				delivered := make(chan Record, 1)
				collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var record Record
					if err := json.NewDecoder(r.Body).Decode(&record); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					if err := store.PutBatch([]Record{record}); err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					w.Header().Set(CommitHeader, CommitVersion)
					w.WriteHeader(http.StatusNoContent)
					select {
					case delivered <- record:
					default:
					}
				}))
				defer collector.Close()
				plugin, _ := registerStreamTestPlugin(t, collector.URL, storeUpstream)
				// Close delivery before its HTTP server and archive database.
				defer plugin.Shutdown()
				call := func(method string, value any) {
					t.Helper()
					raw, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := plugin.Handle(method, raw); err != nil {
						t.Fatalf("%s: %v", method, err)
					}
				}
				original := []byte(`{"input":"` + strings.Repeat("original prompt ", 4096) + `"}`)
				upstream := []byte(`{"input":"provider prompt"}`)
				const requestID = "stream-request"
				call("request.intercept_before", intercept{RequestID: requestID, Body: original, Stream: true})
				call("request.intercept_after", intercept{RequestID: requestID, Body: upstream, Stream: true})
				call("response.intercept_stream_chunk", intercept{RequestID: requestID, ChunkIndex: -1,
					OriginalRequest: original, RequestBody: upstream, Body: []byte("header init is not a response chunk")})
				// Schema 5 payloads carry neither complete request bodies nor history.
				for index, body := range []string{delta, tc.last} {
					if body != "" {
						call("response.intercept_stream_chunk", intercept{RequestID: requestID, ChunkIndex: index, Body: []byte(body)})
					}
				}
				now := time.Now().UTC()
				call("request.complete", completion{RequestID: requestID, Stream: true, Outcome: tc.outcome,
					Error: tc.err, StatusCode: http.StatusOK, StartedAt: now, CompletedAt: now.Add(time.Second)})
				select {
				case record := <-delivered:
					if !bytes.Equal(record.OriginalRequest, original) || string(record.Response) != delta+tc.last {
						t.Fatal("request hooks and body-only chunks did not preserve the delivered request/response")
					}
				case <-time.After(5 * time.Second):
					t.Fatal("stream archive was not committed to the collector")
				}
				got, err := store.Request(context.Background(), requestID)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got.OriginalRequest, original) || string(got.Response) != tc.response {
					t.Fatal("persisted archive lost the original request or complete/partial response")
				}
				if storeUpstream && !bytes.Equal(got.UpstreamRequest, upstream) || !storeUpstream && len(got.UpstreamRequest) != 0 {
					t.Fatalf("unexpected upstream capture for store_upstream_request=%t", storeUpstream)
				}
				if !got.Stream || got.Outcome != tc.outcome || got.Error != tc.err || got.StatusCode != http.StatusOK {
					t.Fatalf("completion state was not preserved: %+v", got)
				}
			})
		}
	}
}
