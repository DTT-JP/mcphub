package hub

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestOpenAPISpecParses は api/openapi.yaml が YAML として読めることを確認する。
// v0.2.1 で summary の未引用 `:` や `[]` が原因で仕様書が壊れた回帰を防ぐ。
func TestOpenAPISpecParses(t *testing.T) {
	raw, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatalf("read openapi.yaml: %v", err)
	}
	text := string(raw)
	for _, artifact := range []string{"new_string", "old_string"} {
		if strings.Contains(text, artifact) {
			t.Fatalf("openapi.yaml contains a stray edit artifact (%s)", artifact)
		}
	}
	var doc struct {
		OpenAPI string `yaml:"openapi"`
		Info    struct {
			Version string `yaml:"version"`
		} `yaml:"info"`
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("openapi.yaml must parse as YAML: %v", err)
	}
	if doc.OpenAPI == "" || len(doc.Paths) == 0 {
		t.Fatalf("openapi.yaml parsed but looks empty (openapi=%q paths=%d)", doc.OpenAPI, len(doc.Paths))
	}
	wantPaths := []string{
		"/api/v1/auth/challenge",
		"/api/v1/meta",
		"/api/admin/dashboard",
		"/api/admin/board/threads/{id}",
		"/api/admin/events",
		"/api/v1/devices/{id}/windows/{window_id}/screenshot",
	}
	for _, p := range wantPaths {
		if _, ok := doc.Paths[p]; !ok {
			t.Errorf("openapi.yaml missing path %s", p)
		}
	}
	// summary は文字列として読めること (未引用の `:` 等で別の型に化けていない)
	for _, p := range []string{"/api/v1/auth/challenge", "/api/admin/dashboard", "/api/admin/events", "/api/admin/board/threads/{id}"} {
		item := doc.Paths[p]
		for _, method := range []string{"get", "post"} {
			n, ok := item[method]
			if !ok {
				continue
			}
			var op struct {
				Summary string `yaml:"summary"`
			}
			if err := n.Decode(&op); err != nil {
				t.Errorf("%s %s: decode operation: %v", method, p, err)
			}
			if op.Summary == "" {
				t.Errorf("%s %s: summary must be a non-empty string", method, p)
			}
		}
	}
}
