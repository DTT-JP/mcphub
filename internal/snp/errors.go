package snp

import (
	"embed"
	"encoding/json"
	"fmt"
	"sync"
)

//go:embed bundle/protocol.json bundle/operations.json bundle/errors.json bundle/SPEC.md bundle/protocol.json.sig bundle/keys/Suzume-Node-Protocol.pub.pem
var bundleFS embed.FS

// CodeInfo is one entry of the machine-readable error catalog (errors.json).
// The catalog deliberately carries no `message` / `message_ja`: localized
// display strings live in client dictionaries keyed by code.
type CodeInfo struct {
	Code          string `json:"code"`
	Name          string `json:"name"`
	HTTPStatus    int    `json:"http_status"`
	Scope         string `json:"scope"`
	Retryable     bool   `json:"retryable"`
	Deprecated    bool   `json:"deprecated"`
	DescriptionEN string `json:"description_en"`
	DescriptionJA string `json:"description_ja"`
}

type errorCatalog struct {
	Errors []CodeInfo `json:"errors"`
}

var (
	catalogOnce sync.Once
	catalog     map[string]CodeInfo
	catalogList []CodeInfo
)

func loadCatalog() {
	catalogOnce.Do(func() {
		raw, err := bundleFS.ReadFile("bundle/errors.json")
		if err != nil {
			panic("snp: embedded errors.json missing: " + err.Error())
		}
		var cat errorCatalog
		if err := json.Unmarshal(raw, &cat); err != nil {
			panic("snp: embedded errors.json invalid: " + err.Error())
		}
		catalog = make(map[string]CodeInfo, len(cat.Errors))
		for _, e := range cat.Errors {
			catalog[e.Code] = e
			catalogList = append(catalogList, e)
		}
	})
}

// Code returns the catalog entry for a code (ok=false if unknown).
func Code(code string) (CodeInfo, bool) {
	loadCatalog()
	c, ok := catalog[code]
	return c, ok
}

// AllCodes lists the catalog entries in file order.
func AllCodes() []CodeInfo {
	loadCatalog()
	return append([]CodeInfo(nil), catalogList...)
}

// ErrorObject is the wire error object. It never carries message/message_ja.
type ErrorObject struct {
	Code              string         `json:"code"`
	Name              string         `json:"name"`
	Retryable         bool           `json:"retryable"`
	Detail            string         `json:"detail,omitempty"`
	ServerTime        string         `json:"server_time,omitempty"`
	LastSeq           *int64         `json:"last_seq,omitempty"`
	SupportedVersions []string       `json:"supported_versions,omitempty"`
	StorageMaxBytes   *int64         `json:"storage_max_bytes,omitempty"`
	Location          map[string]any `json:"location,omitempty"`
}

// ErrorEnvelope is the SNP error response body: {"error": {...}}.
type ErrorEnvelope struct {
	Error ErrorObject `json:"error"`
}

// EngineError is an error carrying an SNP code, usable as a Go error inside the
// Hub, the agent and the operation engine.
type EngineError struct {
	Code   string
	Detail string
}

func (e *EngineError) Error() string {
	if e.Detail != "" {
		return e.Code + ": " + e.Detail
	}
	return e.Code
}

// NewError builds an EngineError for a catalog code.
func NewError(code, detail string) *EngineError {
	return &EngineError{Code: code, Detail: detail}
}

// Object converts the EngineError into a wire ErrorObject via the catalog.
func (e *EngineError) Object() ErrorObject {
	return ErrorObjectFromCode(e.Code, e.Detail)
}

// ErrorObjectFromCode fills name/retryable from the catalog. Unknown codes fall
// back to SYS803 so an envelope is always well-formed.
func ErrorObjectFromCode(code, detail string) ErrorObject {
	info, ok := Code(code)
	if !ok {
		info, _ = Code("SYS803")
	}
	return ErrorObject{Code: info.Code, Name: info.Name, Retryable: info.Retryable, Detail: detail}
}

// Envelope wraps an EngineError into the wire envelope.
func Envelope(e *EngineError) ErrorEnvelope {
	return ErrorEnvelope{Error: e.Object()}
}

// HTTPStatus returns the catalog HTTP status for a code (500 if unknown).
func HTTPStatus(code string) int {
	if info, ok := Code(code); ok {
		return info.HTTPStatus
	}
	return 500
}

// ErrorCodeOf extracts the SNP code from an error value.
func ErrorCodeOf(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	if ee, ok := err.(*EngineError); ok {
		return ee.Code, true
	}
	return "", false
}

// ParseErrorEnvelope decodes {"error":{...}} from a response body.
func ParseErrorEnvelope(body []byte) (*ErrorObject, error) {
	var env ErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, err
	}
	if env.Error.Code == "" {
		return nil, fmt.Errorf("snp: response has no error code")
	}
	return &env.Error, nil
}
