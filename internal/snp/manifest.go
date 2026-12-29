package snp

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
)

// Operation is the manifest operation object as declared by a Node (§7).
// Unknown fields are preserved in Raw for hashing.
type Operation struct {
	Name         string         `json:"name"`
	Title        string         `json:"title,omitempty"`
	Description  string         `json:"description,omitempty"`
	InputSchema  map[string]any `json:"input_schema"`
	OutputSchema map[string]any `json:"output_schema"`
	Risk         string         `json:"risk,omitempty"`
	Resources    []Resource     `json:"resources,omitempty"`
	Exclusive    *string        `json:"exclusive"`
	Idempotent   bool           `json:"idempotent"`
	Cancellable  bool           `json:"cancellable"`
}

// Resource is an operation resource descriptor.
type Resource struct {
	Arg  string `json:"arg"`
	Type string `json:"type"`
}

// Mount is a manifest mount entry (§7).
type Mount struct {
	Mount            string   `json:"mount"`
	PathStyle        string   `json:"path_style"`
	CaseSensitive    bool     `json:"case_sensitive"`
	Access           string   `json:"access"`
	AllowedMIME      []string `json:"allowed_mime,omitempty"`
	Backend          string   `json:"backend,omitempty"`
	MaxFileBytes     int64    `json:"max_file_bytes,omitempty"`
	SupportsIfMatch  bool     `json:"supports_if_match,omitempty"`
	SupportsSymlinks bool     `json:"supports_symlinks,omitempty"`
}

// ManifestTarget declares a bridged sub-device.
type ManifestTarget struct {
	ID         string   `json:"id"`
	Title      string   `json:"title,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	Operations []string `json:"operations,omitempty"`
	Mounts     []string `json:"mounts,omitempty"`
}

// ManifestDoc is a Node-supplied document (quarantined until approved).
type ManifestDoc struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Format  string `json:"format"`
	Content string `json:"content"`
	Hash    string `json:"hash"`
}

// Manifest is the full PUT /node/v0/manifest request body (as received).
type Manifest struct {
	Targets    []ManifestTarget `json:"targets,omitempty"`
	Mounts     []Mount          `json:"mounts,omitempty"`
	Features   map[string]bool  `json:"features,omitempty"`
	Limits     *NodeLimits      `json:"limits,omitempty"`
	Operations []Operation      `json:"operations"`
	Docs       []ManifestDoc    `json:"docs,omitempty"`
}

// NodeLimits is the Node-side limits object (manifest.limits / heartbeat.limits).
type NodeLimits struct {
	ContentMaxBytes    int64 `json:"content_max_bytes,omitempty"`
	ChunkMaxBytes      int64 `json:"chunk_max_bytes,omitempty"`
	FrameMaxBytes      int64 `json:"frame_max_bytes,omitempty"`
	ScreenshotMaxBytes int64 `json:"screenshot_max_bytes,omitempty"`
}

// LiveFrameMeta is the per-frame metadata carried in Node-Frame-Meta (plaintext)
// or inside the E2EE live frame envelope.
type LiveFrameMeta struct {
	CaptureID             string `json:"capture_id"`
	Width                 int    `json:"width"`
	Height                int    `json:"height"`
	Rect                  Rect   `json:"rect"`
	WindowTitle           string `json:"window_title,omitempty"`
	App                   string `json:"app,omitempty"`
	MimeType              string `json:"mime_type,omitempty"`
	ActualCaptureMode     string `json:"actual_capture_mode"`
	CaptureFallbackReason string `json:"capture_fallback_reason,omitempty"`
	CoordSpace            string `json:"coord_space,omitempty"`
}

// Rect is the protocol rectangle in the capture's coord_space.
type Rect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Actor identifies who caused a job (human / ai / automation / system).
type Actor struct {
	Label   string `json:"label"`
	Kind    string `json:"kind"`
	Overlay bool   `json:"overlay,omitempty"`
}

// Job is one job delivered by GET /node/v0/jobs.
type Job struct {
	ID            string         `json:"id"`
	TargetID      *string        `json:"target_id"`
	Operation     string         `json:"operation"`
	OperationHash string         `json:"operation_hash"`
	Args          map[string]any `json:"args"`
	TimeoutSec    int64          `json:"timeout_sec"`
	AckWithinSec  int64          `json:"ack_within_sec"`
	Actor         *Actor         `json:"actor,omitempty"`
}

// JobsPollResponse is the GET /node/v0/jobs 200 body.
type JobsPollResponse struct {
	Jobs   []Job    `json:"jobs"`
	Cancel []string `json:"cancel"`
}

// JobEvent is one streaming event (§8).
type JobEvent struct {
	Seq           int64    `json:"seq"`
	Type          string   `json:"type"`
	Stream        string   `json:"stream,omitempty"`
	Encoding      string   `json:"encoding,omitempty"`
	Charset       string   `json:"charset,omitempty"`
	CharsetSource string   `json:"charset_source,omitempty"`
	Data          string   `json:"data,omitempty"`
	Delta         string   `json:"delta,omitempty"`
	FinishReason  string   `json:"finish_reason,omitempty"`
	Current       *float64 `json:"current,omitempty"`
	Total         *float64 `json:"total,omitempty"`
	Message       string   `json:"message,omitempty"`
}

// JobResult is the POST /node/v0/jobs/{id}/result body.
type JobResult struct {
	State     string         `json:"state"`
	LastSeq   *int64         `json:"last_seq,omitempty"`
	Output    map[string]any `json:"output,omitempty"`
	Error     *ErrorObject   `json:"error,omitempty"`
	Usage     map[string]any `json:"usage,omitempty"`
	Truncated *bool          `json:"truncated,omitempty"`
}

// NodeInfo is the std.node.info output.
type NodeInfo struct {
	OS                string          `json:"os"`
	Arch              string          `json:"arch"`
	Hostname          string          `json:"hostname,omitempty"`
	Timezone          string          `json:"timezone,omitempty"`
	DefaultCharset    string          `json:"default_charset,omitempty"`
	SupportedCharsets []string        `json:"supported_charsets,omitempty"`
	Software          string          `json:"software,omitempty"`
	Elevated          *bool           `json:"elevated,omitempty"`
	SessionID         string          `json:"session_id,omitempty"`
	DPIAwareness      string          `json:"dpi_awareness,omitempty"`
	CaptureBackends   []string        `json:"capture_backends,omitempty"`
	Features          map[string]bool `json:"features,omitempty"`
	Limits            *NodeLimits     `json:"limits,omitempty"`
}

type operationsFile struct {
	Operations []Operation `json:"operations"`
}

var (
	opsOnce sync.Once
	opsList []Operation
	opsBy   map[string]Operation
	opsRaw  map[string]json.RawMessage
)

func loadOps() {
	opsOnce.Do(func() {
		var f operationsFile
		if err := json.Unmarshal(EmbeddedOperationsJSON(), &f); err != nil {
			panic("snp: embedded operations.json invalid: " + err.Error())
		}
		opsBy = map[string]Operation{}
		opsRaw = map[string]json.RawMessage{}
		var generic struct {
			Operations []json.RawMessage `json:"operations"`
		}
		_ = json.Unmarshal(EmbeddedOperationsJSON(), &generic)
		for _, raw := range generic.Operations {
			var nm struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(raw, &nm)
			opsRaw[nm.Name] = raw
		}
		for _, op := range f.Operations {
			opsList = append(opsList, op)
			opsBy[op.Name] = op
		}
	})
}

// StdOperations returns the 22 standard operations from operations.json.
func StdOperations() []Operation {
	loadOps()
	return append([]Operation(nil), opsList...)
}

// StdOperation looks up one standard operation definition.
func StdOperation(name string) (Operation, bool) {
	loadOps()
	op, ok := opsBy[name]
	return op, ok
}

// StdOperationRaw returns the exact JSON object of a standard operation entry
// as published in operations.json.
func StdOperationRaw(name string) (json.RawMessage, bool) {
	loadOps()
	raw, ok := opsRaw[name]
	return raw, ok
}

// ManifestOperationFor builds the manifest operation object for a std.* op:
// only the manifest-relevant fields (§7: name, title, description, input_schema,
// output_schema, risk, resources, exclusive, idempotent, cancellable).
func ManifestOperationFor(name string) (map[string]any, bool) {
	raw, ok := StdOperationRaw(name)
	if !ok {
		return nil, false
	}
	var full map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&full); err != nil {
		return nil, false
	}
	out := map[string]any{"name": name}
	for _, k := range []string{"title", "description", "risk", "exclusive", "idempotent", "cancellable", "resources"} {
		if v, ok := full[k]; ok {
			out[k] = v
		}
	}
	if v, ok := full["input_schema"]; ok {
		out["input_schema"] = v
	} else {
		out["input_schema"] = map[string]any{"type": "object"}
	}
	if v, ok := full["output_schema"]; ok {
		out["output_schema"] = v
	} else {
		out["output_schema"] = map[string]any{"type": "object"}
	}
	return out, true
}

// ManifestHash computes "sha256:"+hex(SHA-256(JCS(raw manifest JSON))).
func ManifestHash(rawManifest []byte) (string, error) {
	v, err := DecodeJSON(rawManifest)
	if err != nil {
		return "", err
	}
	b, err := JCS(v)
	if err != nil {
		return "", err
	}
	return SHA256Ref(b), nil
}

// OperationHash computes "sha256:"+hex(SHA-256(JCS(operation object))).
func OperationHash(op any) string {
	b, err := JCS(op)
	if err != nil {
		return ""
	}
	return SHA256Ref(b)
}

// DecodeJSON decodes JSON with json.Number preserved (needed for JCS).
func DecodeJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// IsValidPrefixedName checks the 3-prefix naming rule (§1.5).
func IsValidPrefixedName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	parts := strings.Split(name, ".")
	for _, p := range parts {
		if p == "" {
			return false
		}
		for _, r := range p {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
				return false
			}
		}
	}
	switch parts[0] {
	case "std", "dev":
		return len(parts) >= 3
	case "x":
		return len(parts) >= 4
	}
	return false
}
