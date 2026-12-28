package hub

import (
	"testing"
	"time"
)

func TestGetMetaPublicAndMethodRestricted(t *testing.T) {
	e := newEnv(t)

	got := e.want(200, "GET", "/api/v1/meta", "", "")
	wantFields := map[string]string{
		"name":               "mcphub",
		"version":            Version,
		"api_version":        APIVersion,
		"min_hubctl_version": MinHubctlVersion,
		"min_webui_version":  MinWebUIVersion,
		"min_agent_version":  MinAgentVersion,
	}
	for k, want := range wantFields {
		v, ok := got[k].(string)
		if !ok || v != want {
			t.Fatalf("GET /api/v1/meta %s = %#v, want %q", k, got[k], want)
		}
	}

	ts, ok := got["time"].(string)
	if !ok || ts == "" {
		t.Fatalf("GET /api/v1/meta time missing or non-string: %#v", got["time"])
	}
	if _, err := time.Parse(time.RFC3339, ts); err != nil {
		t.Fatalf("GET /api/v1/meta time %q is not valid RFC3339: %v", ts, err)
	}

	for _, method := range []string{"POST", "PUT", "DELETE"} {
		code, _ := e.call(method, "/api/v1/meta", "", "")
		if code != 405 {
			t.Fatalf("%s /api/v1/meta = %d, want 405", method, code)
		}
	}

	ai := e.principal("meta-ai", "ai")
	aiTok := e.token(ai)
	br := e.want(200, "GET", "/api/v1/briefing", aiTok, "")
	if br["hub_version"] != Version {
		t.Fatalf("GET /api/v1/briefing hub_version = %#v, want %q", br["hub_version"], Version)
	}
}
