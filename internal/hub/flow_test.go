package hub

import (
	"strings"
	"testing"
)

func TestPairing(t *testing.T) {
	e := newEnv(t)
	start := func(name string) (string, string, string) {
		o := e.want(201, "POST", "/api/v1/pairing", "", `{"name":"`+name+`","kind":"device"}`)
		return o["id"].(string), o["code"].(string), o["poll_secret"].(string)
	}
	id, code, secret := start("pc")
	url := "/api/v1/pairing/" + id
	if e.want(200, "GET", url, "", "", "X-Poll-Secret", secret)["status"] != "pending" {
		t.Fatal("承認前")
	}
	e.want(404, "GET", url, "", "", "X-Poll-Secret", "wrong")
	e.reauth()
	e.want(204, "POST", "/api/admin/pairing/approve", e.admin, `{"code":"`+code+`"}`)
	if e.want(200, "GET", url, "", "", "X-Poll-Secret", secret)["token"] == nil {
		t.Fatal("トークンがない")
	}
	if e.want(200, "GET", url, "", "", "X-Poll-Secret", secret)["token"] != nil {
		t.Fatal("2回返した")
	}
	_, code, _ = start("pc")
	e.want(409, "POST", "/api/admin/pairing/approve", e.admin, `{"code":"`+code+`"}`)
}

func TestIdempotency(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("a", "ai")
	e.reauth()
	url := "/api/admin/principals/" + ai.ID + "/tokens"
	first := e.want(201, "POST", url, e.admin, `{"label":"t"}`, "Idempotency-Key", "k1")
	again := e.want(201, "POST", url, e.admin, `{"label":"t"}`, "Idempotency-Key", "k1")
	if first["token"] != again["token"] {
		t.Fatal("再送で別のトークンになった")
	}
	e.want(422, "POST", url, e.admin, `{"label":"x"}`, "Idempotency-Key", "k1")
	var stored string
	e.h.db.QueryRow(`SELECT response FROM idempotency`).Scan(&stored)
	if stored == "" || strings.Contains(stored, first["token"].(string)) {
		t.Fatal("暗号化して保存されていない")
	}
}

func TestSign(t *testing.T) {
	e := newEnv(t)
	ai, other, pc := e.principal("a", "ai"), e.principal("b", "ai"), e.principal("pc", "device")
	human := Principal{Kind: "admin"}
	e.h.db.QueryRow(`SELECT id FROM principals WHERE kind='admin'`).Scan(&human.ID)
	for _, p := range []Principal{ai, other} {
		e.reauth()
		e.want(200, "PUT", "/api/admin/principals/"+p.ID+"/grants", e.admin,
			`[{"permission":"device.view","effect":"allow"},{"permission":"screen.view","effect":"allow"}]`, "If-Match", `"1"`)
	}
	e.h.db.Exec(`INSERT INTO grants(principal_id,permission,effect) VALUES(?,'device.view','allow')`, human.ID)
	e.h.db.Exec(`INSERT INTO grants(principal_id,permission,effect) VALUES(?,'screen.view','allow')`, human.ID)
	humanTok := e.admin
	url := "/api/v1/devices/" + pc.ID + "/sign"
	aiTok, otherTok := e.token(ai), e.token(other)
	e.want(400, "PUT", url, aiTok, `{"state":"forbidden"}`) // AIはTTL必須
	e.want(200, "PUT", url, aiTok, `{"state":"forbidden","ttl_sec":600}`)
	view := Access{Permission: "screen.view", DeviceID: pc.ID}
	if e.h.Authorize(view, human) != Allow || e.h.Authorize(view, other) != Deny {
		t.Fatal("人間は可、他のAIは不可のはず")
	}
	if e.h.Authorize(view, ai) != Allow {
		t.Fatal("禁止を出したAI自身は可のはず")
	}
	if w, _ := e.want(200, "GET", url, humanTok, "")["warning"].(string); !strings.Contains(w, "AI(a)") {
		t.Fatal("警告がない: " + w)
	}
	e.want(403, "PUT", url, otherTok, `{"state":"free"}`)
	e.want(200, "PUT", url, humanTok, `{"state":"free"}`)
}

func TestOwnerNeedsBothKeys(t *testing.T) {
	e := newEnv(t)
	body := `{"client_id":"` + e.clientID + `"}`
	other := newKeys()
	for name, k := range map[string]keys{
		"クライアント鍵だけ": {client: e.keys.client},
		"本人鍵だけ":     {user: e.keys.user},
		"別の本人鍵":     {e.keys.client, other.user},
		"別のクライアント鍵": {other.client, e.keys.user},
		"入れ替え":      {e.keys.user, e.keys.client},
	} {
		h := sign(e.challenge(), "POST", "/api/v1/auth/login", body, k)
		if code, _ := e.send("POST", "/api/v1/auth/login", "", body, h...); code != 401 {
			t.Errorf("%s: login = %d", name, code)
		}
	}
	// トークンが漏れても署名なしでは使えない
	e.want(401, "GET", "/api/admin/clients", "x", "")
	if code, _ := e.send("GET", "/api/admin/clients", e.admin, ""); code != 401 {
		t.Fatal("署名なしで通った")
	}
	// 変更は本人鍵が必要。署名の使い回しと内容の差し替えは不可
	add := `{"name":"x","kind":"ai"}`
	url := "/api/admin/principals"
	h := sign(e.challenge(), "POST", url, add, keys{client: e.keys.client})
	if code, _ := e.send("POST", url, e.admin, add, h...); code != 401 {
		t.Fatal("本人鍵なしで変更できた")
	}
	h = sign(e.challenge(), "POST", url, add, e.keys)
	if code, _ := e.send("POST", url, e.admin, `{"name":"y","kind":"ai"}`, h...); code != 401 {
		t.Fatal("内容を差し替えられた")
	}
	h = sign(e.challenge(), "POST", url, add, e.keys)
	if code, _ := e.send("POST", url, e.admin, add, h...); code != 201 {
		t.Fatal("正しい署名が通らない")
	}
	if code, _ := e.send("POST", url, e.admin, add, h...); code != 401 {
		t.Fatal("署名を使い回せた")
	}
}

func TestAddAndRevokeClient(t *testing.T) {
	e := newEnv(t)
	k := newKeys()
	body := `{"name":"phone","kind":"client","client_key":"` + pub(k.client) + `","user_key":"` + pub(k.user) + `"}`
	p := e.want(201, "POST", "/api/v1/pairing", "", body, sign(RegisterChallenge, "POST", "/api/v1/pairing", body, k)...)
	e.want(204, "POST", "/api/admin/pairing/approve", e.admin, `{"code":"`+p["code"].(string)+`"}`)
	o := e.want(200, "GET", "/api/v1/pairing/"+p["id"].(string), "", "", "X-Poll-Secret", p["poll_secret"].(string))
	first, firstID := e.admin, e.clientID
	e.keys, e.clientID = k, o["client_id"].(string)
	e.admin = e.login()
	e.want(204, "DELETE", "/api/admin/clients/"+firstID, e.admin, "")
	e.want(401, "GET", "/api/admin/clients", first, "")
	e.want(409, "DELETE", "/api/admin/clients/"+e.clientID, e.admin, "")
	code, err := e.h.Recover()
	if err != nil || code == "" {
		t.Fatal(err)
	}
	e.want(401, "GET", "/api/admin/clients", e.admin, "")
}
