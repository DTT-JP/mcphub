package hub

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type keys struct{ client, user *ecdsa.PrivateKey }

func newKeys() keys {
	a, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	b, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	return keys{a, b}
}

func pub(k *ecdsa.PrivateKey) string {
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	return base64.RawURLEncoding.EncodeToString(der)
}

// sign は署名ヘッダーを作る。nil の鍵は署名しない。
func sign(c, method, path, body string, k keys) []string {
	out := []string{"X-Challenge", c}
	for _, x := range []struct {
		role, header string
		key          *ecdsa.PrivateKey
	}{{"client", "X-Client-Signature", k.client}, {"user", "X-User-Signature", k.user}} {
		if x.key == nil {
			continue
		}
		sum := sha256.Sum256(SignedMessage(x.role, c, method, path, []byte(body)))
		sig, _ := ecdsa.SignASN1(rand.Reader, x.key, sum[:])
		out = append(out, x.header, base64.RawURLEncoding.EncodeToString(sig))
	}
	return out
}

func (e *env) challenge() string {
	_, o := e.send("POST", "/api/v1/auth/challenge", "", `{"client_id":"`+e.clientID+`"}`)
	c, _ := o["challenge"].(string)
	return c
}

// fakeClock はテスト用の偽時計。HTTP ハンドラの goroutine から h.now() 経由で
// 読まれるため、読み書きは必ず mu で保護する (#59)。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock(t time.Time) *fakeClock { return &fakeClock{t: t} }

// now は現在時刻を返す (h.now にそのまま渡せる)。
func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// add は時計を d 進め、進めた後の時刻を返す。
func (c *fakeClock) add(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	return c.t
}

// set は時計を指定した時刻にする。
func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

type env struct {
	keys     keys
	clientID string
	t        *testing.T
	h        *Hub
	admin    string
	clock    *fakeClock
}

// call は毎回時計を進めて、レート制限に当たらないようにする。
func (e *env) call(method, path, token, body string, headers ...string) (int, map[string]any) {
	if token != "" && token == e.admin {
		k := e.keys
		if method == "GET" {
			k.user = nil
		}
		headers = append(headers, sign(e.challenge(), method, path, body, k)...)
	}
	return e.send(method, path, token, body, headers...)
}

func (e *env) send(method, path, token, body string, headers ...string) (int, map[string]any) {
	e.clock.add(time.Second)
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	e.h.Handler().ServeHTTP(w, r)
	var out map[string]any
	json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (e *env) want(status int, method, path, token, body string, headers ...string) map[string]any {
	e.t.Helper()
	got, out := e.call(method, path, token, body, headers...)
	if got != status {
		e.t.Fatalf("%s %s = %d %v, want %d", method, path, got, out, status)
	}
	return out
}

func newEnv(t *testing.T) *env {
	h, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	e := &env{t: t, h: h, clock: newFakeClock(time.Now()), keys: newKeys()}
	h.now = e.clock.now
	// 1台目のクライアントはペアリングで登録する (旧 bootstrap は廃止)。
	// 承認はサーバーのローカル CLI (`mcphub pair`) と同じ共通ロジックで行う。
	body := `{"name":"pc","kind":"client","client_key":"` + pub(e.keys.client) + `","user_key":"` + pub(e.keys.user) + `"}`
	p := e.want(201, "POST", "/api/v1/pairing", "", body, sign(RegisterChallenge, "POST", "/api/v1/pairing", body, e.keys)...)
	if _, pe := h.ApprovePairingCode(p["code"].(string), ""); pe != nil {
		t.Fatalf("1台目のペアリング承認: %+v", pe)
	}
	out := e.want(200, "GET", "/api/v1/pairing/"+p["id"].(string), "", "", "X-Poll-Secret", p["poll_secret"].(string))
	e.clientID = out["client_id"].(string)
	e.admin = e.login()
	return e
}

func (e *env) login() string {
	body := `{"client_id":"` + e.clientID + `"}`
	return e.want(200, "POST", "/api/v1/auth/login", "", body, sign(e.challenge(), "POST", "/api/v1/auth/login", body, e.keys)...)["token"].(string)
}

func (e *env) reauth() { e.want(200, "POST", "/api/v1/auth/reauth", e.admin, "") }

func (e *env) principal(name, kind string) Principal {
	out := e.want(201, "POST", "/api/admin/principals", e.admin, `{"name":"`+name+`","kind":"`+kind+`"}`)
	return Principal{ID: out["id"].(string), Name: name, Kind: kind}
}

func (e *env) token(p Principal) string {
	e.reauth()
	return e.want(201, "POST", "/api/admin/principals/"+p.ID+"/tokens", e.admin, `{"label":"t"}`)["token"].(string)
}

func TestPermissionTable(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("a", "ai")
	human := Principal{ID: "h", Kind: "human"}
	e.h.db.Exec(`INSERT INTO principals(id,name,kind,created_at) VALUES('h','h','human',0)`)
	for _, perm := range permissions {
		for p, allowed := range map[Principal]string{human: "device.view call.create mail.use", ai: "mail.use"} {
			want := Deny
			if strings.Contains(" "+allowed+" ", " "+perm+" ") {
				want = Allow
			}
			if got := e.h.Authorize(Access{Permission: perm}, p); got != want {
				t.Errorf("%s %s = %v, want %v", p.Kind, perm, got, want)
			}
		}
	}
}

func TestGrants(t *testing.T) {
	e := newEnv(t)
	ai, other, pc := e.principal("a", "ai"), e.principal("b", "ai"), e.principal("pc", "device")
	url := "/api/admin/principals/" + ai.ID + "/grants"
	grants := `[{"permission":"file.read","effect":"allow","path_prefix":"C:\\work"},
		{"permission":"file.read","effect":"deny","path_prefix":"C:\\work\\secret"},
		{"permission":"file.write","effect":"allow","device_id":"` + pc.ID + `"},
		{"permission":"cmd.admin","effect":"allow"},
		{"permission":"cmd.run","effect":"allow","expires_at":"2000-01-01T00:00:00Z"}]`
	e.clock.add(time.Hour)
	e.want(403, "GET", url, e.admin, "") // ロック中は閲覧できない
	e.reauth()
	e.want(428, "PUT", url, e.admin, grants)
	e.want(200, "PUT", url, e.admin, grants, "If-Match", `"1"`)
	e.want(412, "PUT", url, e.admin, grants, "If-Match", `"1"`)

	read := func(p string) Access { return Access{Permission: "file.read", Path: p} }
	for _, c := range []struct {
		a    Access
		want Decision
	}{
		{read(`C:\work\a.txt`), Allow},
		{read(`C:\workspace\a.txt`), Deny},
		{read(`C:\work\..\x`), Deny},
		{read(`C:\work\SECRET\k`), Deny},
		{Access{Permission: "file.write", DeviceID: pc.ID}, Allow},
		{Access{Permission: "file.delete", DeviceID: pc.ID}, NeedApproval},
		{Access{Permission: "file.write", DeviceID: "x"}, Deny},
		{Access{Permission: "cmd.admin"}, NeedApproval},
		{Access{Permission: "cmd.run"}, Deny},
	} {
		if got := e.h.Authorize(c.a, ai); got != c.want {
			t.Errorf("%+v = %v, want %v", c.a, got, c.want)
		}
	}
	if e.h.Authorize(read(`C:\work\a`), ai, other) != Deny {
		t.Error("依頼元に権限がなければ拒否")
	}
	e.h.db.Exec(`INSERT INTO signs(device_id,state,set_by) VALUES(?,'forbidden','x')`, pc.ID)
	if e.h.Authorize(Access{Permission: "file.write", DeviceID: pc.ID}, ai) != Deny {
		t.Error("表札の禁止が効いていない")
	}
}

func TestAIKeyCannotUseAdmin(t *testing.T) {
	e := newEnv(t)
	ai, pc := e.principal("a", "ai"), e.principal("pc", "device")
	aiTok, pcTok := e.token(ai), e.token(pc)
	for _, route := range []string{
		"GET /api/admin/principals", "POST /api/admin/principals", "PUT /api/admin/principals/x", "DELETE /api/admin/principals/x", "POST /api/admin/principals/x/tokens",
		"DELETE /api/admin/tokens/x", "GET /api/admin/principals/x/grants", "PUT /api/admin/principals/x/grants",
		"GET /api/admin/stops", "POST /api/admin/stops", "DELETE /api/admin/stops/x",
		"POST /api/admin/pairing/approve", "GET /api/admin/settings", "PUT /api/admin/settings", "GET /api/admin/audit",
	} {
		m, p, _ := strings.Cut(route, " ")
		e.want(403, m, p, aiTok, "{}")
		e.want(403, m, p, pcTok, "{}")
		e.want(401, m, p, "", "{}")
	}
	e.want(403, "GET", "/api/v1/devices", pcTok, "")
	if n := len(e.want(200, "GET", "/api/v1/devices", aiTok, "")["items"].([]any)); n != 0 {
		t.Errorf("権限のないPCが一覧に出た: %d", n)
	}
}

func TestSettings(t *testing.T) {
	e := newEnv(t)
	e.reauth()
	for _, body := range []string{`{"call_lease_sec":29}`, `{"call_lease_sec":3601}`, `{"nope":1}`,
		`{"call_lease_sec":1.5}`, `{"call_lease_sec":null}`, `{"call_lease_sec":60,"nope":1}`} {
		e.want(400, "PUT", "/api/admin/settings", e.admin, body)
	}
	if e.h.setting("call_lease_sec") != 300 {
		t.Fatal("拒否したのに値が変わった")
	}
	e.want(200, "PUT", "/api/admin/settings", e.admin, `{"call_lease_sec":60}`)
	if e.h.setting("call_lease_sec") != 60 {
		t.Fatal("反映されていない")
	}
}

func TestStopsAndRateLimit(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("a", "ai")
	id := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"principal","target":"`+ai.ID+`"}`)["id"].(string)
	if e.h.Authorize(Access{Permission: "mail.use"}, ai) != Deny {
		t.Error("停止が効いていない")
	}
	e.reauth()
	e.want(204, "DELETE", "/api/admin/stops/"+id, e.admin, "")
	if e.h.Authorize(Access{Permission: "mail.use"}, ai) != Allow {
		t.Error("解除されていない")
	}
	limited := false
	for range 30 { // 時計を止めたまま連打
		limited = limited || !e.h.allowRate("k")
	}
	if !limited {
		t.Error("レート制限が効かない")
	}
}

func TestPathOverride(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("a", "ai")
	e.want(200, "PUT", "/api/admin/principals/"+ai.ID+"/grants", e.admin, `[
		{"permission":"file.write","effect":"deny","path_prefix":"/"},
		{"permission":"file.write","effect":"allow","path_prefix":"/temp"},
		{"permission":"file.write","effect":"deny","path_prefix":"/temp/keep"},
		{"permission":"file.write","effect":"allow","path_prefix":"/temp/keep/open"},
		{"permission":"file.delete","effect":"allow","path_prefix":"/temp"},
		{"permission":"file.write","effect":"allow","path_prefix":"/work"}]`, "If-Match", `"1"`)
	for _, c := range []struct {
		perm, path string
		want       Decision
	}{
		{"file.write", "/etc/x", Deny},
		{"file.write", "/temp/x", Allow},
		{"file.write", "/temp/keep/x", Deny},
		{"file.write", "/temp/keep/open/x", Allow},
		{"file.delete", "/temp/x", Allow},
		{"file.delete", "/temp/keep/x", Deny},
		{"file.delete", "/work/x", NeedApproval},
		{"file.delete", "/etc/x", Deny},
	} {
		if got := e.h.Authorize(Access{Permission: c.perm, Path: c.path}, ai); got != c.want {
			t.Errorf("%s %s = %v, want %v", c.perm, c.path, got, c.want)
		}
	}
	e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"permission","target":"file.write"}`)
	if e.h.Authorize(Access{Permission: "file.delete", Path: "/temp/x"}, ai) != Deny {
		t.Error("書き込み停止中に削除できた")
	}
}

func TestDisablePrincipal(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("a", "ai")
	tok := e.token(ai)
	url := "/api/admin/principals/" + ai.ID
	e.want(200, "GET", "/api/v1/devices", tok, "")
	e.want(204, "PUT", url, e.admin, `{"disabled":true}`)
	e.want(401, "GET", "/api/v1/devices", tok, "")
	e.want(204, "PUT", url, e.admin, `{"disabled":false}`)
	e.want(200, "GET", "/api/v1/devices", tok, "")
}
