package archive

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

const inlineThreshold = 1024
const subtreeThreshold = 16 << 10
const historyBlockSize = 16
const historyEncoding = "json-array-blocks"

type Blob struct {
	Hash      string
	RawSize   int64
	MediaType string
	Data      []byte
}
type blobRef struct {
	Blob      string `json:"$cpa_blob"`
	Encoding  string `json:"encoding"`
	Size      int    `json:"size"`
	MediaType string `json:"media_type,omitempty"`
}

var noiseKeys = map[string]bool{"encrypted_content": true, "internal_chat_message_metadata_passthrough": true}

func CompactPayload(raw []byte) ([]byte, []Blob, error) {
	return compactPayload(raw, false)
}

func compactPayload(raw []byte, request bool) ([]byte, []Blob, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	// Successful Responses API streams repeat state across created, delta and
	// completed events. Archive the authoritative terminal event; unsuccessful
	// or incomplete streams remain byte-for-byte intact for diagnostics.
	if terminal, ok := terminalSSEPayload(raw); ok {
		raw = terminal
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	// Chat Completions stream hooks can concatenate JSON documents without
	// SSE framing. A successful first Decode does not make that one payload.
	if err := dec.Decode(&v); err == nil && len(bytes.TrimSpace(raw[dec.InputOffset():])) == 0 {
		blobs := map[string]Blob{}
		if object, ok := v.(map[string]any); request && ok {
			compactRequest(object, blobs)
		} else {
			v = compactValue(v, 0, blobs)
		}
		m, err := json.Marshal(v)
		return m, blobSlice(blobs), err
	}
	b := newBlob(raw, "")
	ref := blobRef{Blob: b.Hash, Encoding: "raw", Size: len(raw)}
	m, _ := json.Marshal(ref)
	return m, []Blob{b}, nil
}

func terminalSSEPayload(raw []byte) ([]byte, bool) {
	marker := []byte("event: response.completed")
	pos := bytes.LastIndex(raw, marker)
	if pos < 0 {
		return nil, false
	}
	tail := raw[pos+len(marker):]
	dataPos := bytes.Index(tail, []byte("data:"))
	if dataPos < 0 || dataPos > 128 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(tail[dataPos+len("data:"):]))
	dec.UseNumber()
	var event map[string]any
	if err := dec.Decode(&event); err != nil || event["type"] != "response.completed" {
		return nil, false
	}
	terminal, err := json.Marshal(event)
	return terminal, err == nil
}
func ExpandPayload(manifest []byte, load func(string) ([]byte, error)) ([]byte, error) {
	if len(manifest) == 0 {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal(manifest, &v); err != nil {
		return nil, err
	}
	x, err := expandValue(v, load)
	if err != nil {
		return nil, err
	}
	if s, ok := x.(rawPayload); ok {
		return []byte(s), nil
	}
	return json.Marshal(x)
}

type rawPayload string

func isHistoryField(key string) bool {
	return key == "messages" || key == "input"
}

func compactRequest(object map[string]any, blobs map[string]Blob) {
	for key, value := range object {
		if noiseKeys[strings.ToLower(key)] {
			delete(object, key)
			continue
		}
		if history, ok := value.([]any); isHistoryField(key) && ok && len(history) >= historyBlockSize {
			for i, item := range history {
				history[i] = compactValue(item, 2, blobs)
			}
			object[key] = storeHistoryBlocks(history, blobs)
			continue
		}
		object[key] = compactValue(value, 1, blobs)
	}
}

func storeHistoryBlocks(history []any, blobs map[string]Blob) blobRef {
	blocks := make([]blobRef, 0, (len(history)+historyBlockSize-1)/historyBlockSize)
	for start := 0; start < len(history); start += historyBlockSize {
		raw, _ := json.Marshal(history[start:min(start+historyBlockSize, len(history))])
		blocks = append(blocks, storeJSONBlob(raw, "json", blobs))
	}
	raw, _ := json.Marshal(blocks)
	return storeJSONBlob(raw, historyEncoding, blobs)
}

func storeJSONBlob(raw []byte, encoding string, blobs map[string]Blob) blobRef {
	blob := newBlob(raw, "application/json")
	blobs[blob.Hash] = blob
	return blobRef{Blob: blob.Hash, Encoding: encoding, Size: len(raw), MediaType: blob.MediaType}
}

func compactValue(v any, depth int, blobs map[string]Blob) any {
	switch x := v.(type) {
	case string:
		return compactString(x, blobs)
	case []any:
		for i := range x {
			x[i] = compactValue(x[i], depth+1, blobs)
		}
		return maybeExternalize(x, depth, blobs)
	case map[string]any:
		for k := range x {
			if noiseKeys[strings.ToLower(k)] {
				delete(x, k)
				continue
			}
			x[k] = compactValue(x[k], depth+1, blobs)
		}
		return maybeExternalize(x, depth, blobs)
	default:
		return v
	}
}
func compactString(s string, blobs map[string]Blob) any {
	if strings.HasPrefix(s, "data:") {
		if comma := strings.IndexByte(s, ','); comma > 5 && strings.Contains(s[:comma], ";base64") {
			if raw, err := base64.StdEncoding.DecodeString(s[comma+1:]); err == nil {
				media := strings.TrimPrefix(strings.Split(s[:comma], ";")[0], "data:")
				b := newBlob(raw, media)
				blobs[b.Hash] = b
				return blobRef{Blob: b.Hash, Encoding: "data-url", Size: len(raw), MediaType: media}
			}
		}
	}
	if len(s) < inlineThreshold {
		return s
	}
	b := newBlob([]byte(s), "text/plain; charset=utf-8")
	blobs[b.Hash] = b
	return blobRef{Blob: b.Hash, Encoding: "utf8", Size: len(s), MediaType: b.MediaType}
}
func maybeExternalize(v any, depth int, blobs map[string]Blob) any {
	if depth == 0 {
		return v
	}
	raw, _ := json.Marshal(v)
	if len(raw) < subtreeThreshold {
		return v
	}
	return storeJSONBlob(raw, "json", blobs)
}
func expandValue(v any, load func(string) ([]byte, error)) (any, error) {
	switch x := v.(type) {
	case []any:
		for i := range x {
			y, e := expandValue(x[i], load)
			if e != nil {
				return nil, e
			}
			x[i] = y
		}
		return x, nil
	case map[string]any:
		if h, ok := x["$cpa_blob"].(string); ok {
			raw, e := load(h)
			if e != nil {
				return nil, e
			}
			enc, _ := x["encoding"].(string)
			switch enc {
			case "raw":
				return rawPayload(raw), nil
			case "utf8":
				return string(raw), nil
			case "data-url":
				media, _ := x["media_type"].(string)
				return "data:" + media + ";base64," + base64.StdEncoding.EncodeToString(raw), nil
			case historyEncoding:
				return expandHistoryBlocks(raw, load)
			case "json":
				var nested any
				if e = json.Unmarshal(raw, &nested); e != nil {
					return nil, e
				}
				return expandValue(nested, load)
			default:
				return nil, fmt.Errorf("unknown blob encoding %q", enc)
			}
		}
		for k := range x {
			y, e := expandValue(x[k], load)
			if e != nil {
				return nil, e
			}
			x[k] = y
		}
		return x, nil
	default:
		return v, nil
	}
}

func expandHistoryBlocks(raw []byte, load func(string) ([]byte, error)) ([]any, error) {
	var blocks []blobRef
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, err
	}
	if len(blocks) == 0 {
		return nil, fmt.Errorf("empty history block manifest")
	}
	var history []any
	for i, block := range blocks {
		if block.Encoding != "json" || block.Blob == "" {
			return nil, fmt.Errorf("invalid history block reference")
		}
		data, err := load(block.Blob)
		if err != nil {
			return nil, err
		}
		var items []any
		if err = json.Unmarshal(data, &items); err != nil {
			return nil, err
		}
		if len(items) == 0 || len(items) > historyBlockSize || (i < len(blocks)-1 && len(items) != historyBlockSize) {
			return nil, fmt.Errorf("invalid history block length")
		}
		for _, item := range items {
			expanded, err := expandValue(item, load)
			if err != nil {
				return nil, err
			}
			history = append(history, expanded)
		}
	}
	return history, nil
}
func newBlob(raw []byte, media string) Blob {
	sum := sha256.Sum256(raw)
	return Blob{Hash: "sha256:" + hex.EncodeToString(sum[:]), RawSize: int64(len(raw)), MediaType: media, Data: append([]byte(nil), raw...)}
}
func blobSlice(m map[string]Blob) []Blob {
	out := make([]Blob, 0, len(m))
	for _, b := range m {
		out = append(out, b)
	}
	return out
}
