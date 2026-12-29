package hub

import (
	"encoding/json"
	"testing"
	"time"
)

func TestGetMetaPublicAndMethodRestricted(t *testing.T) {
	e := newEnv(t)

	got := e.want(200, "GET", "/api/v1/meta", "", "")
	wantFields := map[string]string{
		"name":               "smcphub",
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

func TestHeartbeatVersionAndPrincipalAgentFields(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()

	var hb map[string]any
	json.Unmarshal(d.snpRequest("POST", "/node/v0/heartbeat", []byte(
		`{"stopped":false,"software":"v0.2.1","metrics":{"cpu_percent":12.5,"mem_used":100,"mem_total":200}}`), nil).Body.Bytes(), &hb)
	if hb["hub_version"] != Version {
		t.Fatalf("heartbeat hub_version = %#v, want %q", hb["hub_version"], Version)
	}
	if hb["min_agent_version"] != MinAgentVersion {
		t.Fatalf("heartbeat min_agent_version = %#v, want %q", hb["min_agent_version"], MinAgentVersion)
	}

	// /api/admin/principals と /api/admin/principals/{id} にも Agent の版・CPU・メモリを出す
	list := e.want(200, "GET", "/api/admin/principals", e.admin, "")
	found := false
	for _, it := range list["items"].([]any) {
		m := it.(map[string]any)
		if m["id"] != d.id {
			continue
		}
		found = true
		if m["agent_version"] != "v0.2.1" || m["cpu"] != 12.5 || m["mem_used"] != float64(100) || m["mem_total"] != float64(200) {
			t.Fatalf("principal item metrics = %#v", m)
		}
	}
	if !found {
		t.Fatalf("device %s not in principals list", d.id)
	}
	one := e.want(200, "GET", "/api/admin/principals/"+d.id, e.admin, "")
	if one["agent_version"] != "v0.2.1" {
		t.Fatalf("single principal agent_version = %#v", one["agent_version"])
	}

	// /api/v1/devices にも同じ値が出る
	devs := e.want(200, "GET", "/api/v1/devices", e.admin, "")
	items, _ := devs["items"].([]any)
	hit := false
	for _, it := range items {
		m := it.(map[string]any)
		if m["id"] == d.id {
			hit = true
			if m["agent_version"] != "v0.2.1" || m["cpu"] != 12.5 || m["mem_used"] != float64(100) || m["mem_total"] != float64(200) {
				t.Fatalf("device item metrics = %#v", m)
			}
		}
	}
	if !hit {
		t.Fatalf("device %s not in /api/v1/devices", d.id)
	}
}
