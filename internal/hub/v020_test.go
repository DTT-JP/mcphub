package hub

import (
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestV020GuidesAndBriefingCapabilities(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("coder-ai", "ai")
	dev := e.principal("linux-cli", "device")
	aiTok := e.token(ai)
	e.grant(ai.ID, `[{"permission":"device.view","effect":"allow","device_id":"`+dev.ID+`"}]`)

	// Set OS, display, capabilities on device
	e.want(200, "PUT", "/api/admin/principals/"+dev.ID+"/capabilities", e.admin,
		`{"os":"linux","display":"headless","capabilities":["command","files","clipboard"]}`)

	// Guides list is lightweight (no body), guide_get returns body
	gl := e.want(200, "GET", "/api/v1/guides", aiTok, "")["items"].([]any)
	if len(gl) < 5 {
		t.Fatalf("expected guides list, got %d", len(gl))
	}
	first := gl[0].(map[string]any)
	if first["body"] != nil {
		t.Fatalf("guides_list should not include body: %v", first)
	}
	gg := e.want(200, "GET", "/api/v1/guides/window_control", aiTok, "")
	if gg["body"] == "" || gg["body"] == nil {
		t.Fatalf("expected body from guide_get, got %v", gg)
	}

	// Briefing includes me and device os/display/capabilities (board_id was removed with calls)
	br := e.want(200, "GET", "/api/v1/briefing", aiTok, "")
	me := br["me"].(map[string]any)
	if me["id"] == "" || me["kind"] != "ai" {
		t.Fatalf("expected me id/kind in briefing, got %v", me)
	}
	if _, has := me["board_id"]; has {
		t.Fatalf("me.board_id must not be present anymore: %v", me)
	}
	devs := br["devices"].([]any)
	if len(devs) != 1 {
		t.Fatalf("expected 1 device, got %d", len(devs))
	}
	d0 := devs[0].(map[string]any)
	if d0["os"] != "linux" || d0["display"] != "headless" {
		t.Fatalf("expected linux/headless device info, got %v", d0)
	}
}

func TestV020InputValidationAndActorOverlay(t *testing.T) {
	// coord_mode normalized + batch actions accepted
	req := map[string]any{
		"coord_mode": "normalized",
		"actions": []any{
			map[string]any{"action": "mouse_move_rel", "dx": float64(15), "dy": float64(-10)},
			map[string]any{"action": "key_down", "key": "w"},
			map[string]any{"action": "wait", "ms": float64(250)},
			map[string]any{"action": "key_up", "key": "w"},
			map[string]any{"action": "system_action", "name": "home"},
		},
	}
	act, reqCap, err := validateInputActions(req, []string{"click"})
	if err != nil || act != "batch" || reqCap {
		t.Fatalf("unexpected validation result: act=%s reqCap=%v err=%v", act, reqCap, err)
	}

	// Invalid coord_mode rejected
	if _, _, e := validateInputActions(map[string]any{"coord_mode": "invalid", "action": "click"}, []string{"click"}); e == nil {
		t.Fatal("expected error for invalid coord_mode")
	}

	// Absolute click requires capture_id
	_, reqCapAbs, e := validateInputActions(map[string]any{"actions": []any{map[string]any{"action": "tap", "at": map[string]any{"x": 500, "y": 500}}}}, []string{"click"})
	if e != nil || !reqCapAbs {
		t.Fatalf("expected tap to require capture_id, got reqCap=%v err=%v", reqCapAbs, e)
	}
}

func TestV020ScreenLogsAndSecurity(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("viewer-ai", "ai")
	dev := e.principal("win-pc", "device")
	aiTok := e.token(ai)
	s := &session{Principal: Principal{ID: ai.ID, Name: ai.Name, Kind: "ai"}}

	// Record screenshot log with tiny PNG bytes
	pngB64 := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	raw, _ := json.Marshal(map[string]any{
		"capture_id": "cap-1",
		"mime":       "image/png",
		"width":      1920,
		"height":     1080,
		"image":      pngB64,
	})
	e.h.recordScreenshotLog(s, dev.ID, "screen:all", raw)

	// Admin can list and fetch image
	list := e.want(200, "GET", "/api/admin/screen/logs?has_image=true", e.admin, "")["items"].([]any)
	if len(list) != 1 {
		t.Fatalf("expected 1 screen log, got %d", len(list))
	}
	id := list[0].(map[string]any)["id"].(string)
	w := e.raw("GET", "/api/admin/screen/logs/"+id+"/image", e.admin, nil)
	if w.Code != 200 || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected image response: code=%d headers=%v", w.Code, w.Header())
	}

	// Non-admin AI cannot fetch admin screen log image
	w2 := httptest.NewRecorder()
	r2 := httptest.NewRequest("GET", "/api/admin/screen/logs/"+id+"/image", nil)
	r2.Header.Set("Authorization", "Bearer "+aiTok)
	e.h.Handler().ServeHTTP(w2, r2)
	if w2.Code != 403 {
		t.Fatalf("expected 403 for AI fetching screen log image, got %d", w2.Code)
	}
}

func TestV020MailSendNoCalls(t *testing.T) {
	e := newEnv(t)
	a := e.principal("a-v2", "ai")
	b := e.principal("b-v2", "ai")
	aTok := e.token(a)

	res := e.want(201, "POST", "/api/v1/mail", aTok,
		`{"to":["`+b.ID+`"],"subject":"hello","body":"world","urgency":"high","notify_to":true}`)
	if _, has := res["calls"]; has {
		t.Fatalf("mail response must not contain calls: %v", res)
	}
	if notif := res["notification"].(map[string]any); notif["call_ids"] != nil {
		t.Fatalf("notification must not contain call_ids: %v", notif)
	}
	// #67: create_call は削除済みなので未知の引数として 400 になる
	e.want(400, "POST", "/api/v1/mail", aTok,
		`{"to":["`+b.ID+`"],"subject":"hello","body":"world","create_call":true}`)
}
