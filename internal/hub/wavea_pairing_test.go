package hub

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// テスト用に Owner がまだ居ない空の Hub を作る (1台目の挙動を確認するため newEnv は使わない)。
func freshHub(t *testing.T) (*env, *Hub) {
	t.Helper()
	h, err := Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	e := &env{t: t, h: h, clock: time.Now(), keys: newKeys()}
	h.now = func() time.Time { return e.clock }
	return e, h
}

// #43: 英数字8文字コードの正規化 (ハイフン・空白・全角英数字・小文字)。
func TestNormalizePairingCode(t *testing.T) {
	good := map[string]string{
		"ABCD2345":        "ABCD2345",
		"abcd-2345":       "ABCD2345",
		"  abcd 2345  ":   "ABCD2345",
		"ＡＢＣＤ－２３４５":       "ABCD2345",
		"ａｂｃｄ　２３４５":       "ABCD2345",
		"a-b-c-d-2-3-4-5": "ABCD2345",
		"abcd‐2345":       "ABCD2345", // U+2010
		"ａｂｃｄ−２３４５":       "ABCD2345", // U+2212
	}
	for raw, want := range good {
		got, ok := normalizePairingCode(raw)
		if !ok || got != want {
			t.Errorf("normalizePairingCode(%q) = %q,%v want %q,true", raw, got, ok, want)
		}
	}
	for _, bad := range []string{"", "ABCD234", "ABCD23456", "ABCD-234", "ABCD_2345", "ABCD234!", "あいうえおかきく", "ABCD2345x"} {
		if got, ok := normalizePairingCode(bad); ok {
			t.Errorf("normalizePairingCode(%q) = %q, want invalid", bad, got)
		}
	}
	if got := FormatPairingCode("abcd2345"); got != "ABCD-2345" {
		t.Errorf("FormatPairingCode(abcd2345) = %q", got)
	}
	if got := FormatPairingCode("ABCD-2345"); got != "ABCD-2345" {
		t.Errorf("FormatPairingCode(ABCD-2345) = %q", got)
	}
}

// #43: POST /api/v1/auth/bootstrap は 410 Gone (code: bootstrap_removed)。
func TestBootstrapEndpointGone(t *testing.T) {
	e, _ := freshHub(t)
	for _, body := range []string{`{}`, `{"code":"x","name":"pc","client_key":"a","user_key":"b"}`, ``} {
		out := e.want(410, "POST", "/api/v1/auth/bootstrap", "", body)
		if out["code"] != "bootstrap_removed" || out["error"] != "bootstrap_removed" {
			t.Fatalf("bootstrap 410 body = %v", out)
		}
		msg, _ := out["message"].(string)
		for _, want := range []string{"mcphub pair", "hubctl approve", "英数字 8 文字"} {
			if !strings.Contains(msg, want) {
				t.Errorf("bootstrap 410 message missing %q: %s", want, msg)
			}
		}
	}
	// ルート自体は残っていて他のメソッドは 405 になることも確認 (POST のみ登録)。
	out := e.want(405, "GET", "/api/v1/auth/bootstrap", "", "")
	_ = out
}

// #43: ペアリングコードは英数字8文字、応答は表示用 XXXX-XXXX。
func TestPairingCodeIsAlphanumeric8WithHyphenDisplay(t *testing.T) {
	e, _ := freshHub(t)
	re := regexp.MustCompile(`^[A-Z0-9]{4}-[A-Z0-9]{4}$`)
	for i := 0; i < 20; i++ {
		out := e.want(201, "POST", "/api/v1/pairing", "", `{"name":"dev`+string(rune('a'+i))+`","kind":"device"}`)
		code, _ := out["code"].(string)
		if !re.MatchString(code) {
			t.Fatalf("pairing code = %q, want XXXX-XXXX (英数字)", code)
		}
		if normalized, ok := normalizePairingCode(code); !ok || len(normalized) != 8 {
			t.Fatalf("pairing code %q を正規化できない", code)
		}
	}
	// ハイフンなし8文字コードも発行できる (shortCode が8文字であること)。
	if c := shortCode(); len(c) != 8 {
		t.Fatalf("shortCode() = %q len=%d", c, len(c))
	}
	// 全角・小文字・空白まじりの入力で承認できる。
	out := e.want(201, "POST", "/api/v1/pairing", "", `{"name":"zenkaku","kind":"device"}`)
	code := out["code"].(string)
	normalized, _ := normalizePairingCode(code)
	fw := ""
	for _, r := range normalized {
		switch {
		case r >= 'A' && r <= 'Z':
			fw += string(rune('Ａ' + r - 'A'))
		case r >= '0' && r <= '9':
			fw += string(rune('０' + r - '0'))
		}
	}
	fr := []rune(strings.ToLower(fw))
	spaced := " " + string(fr[:4]) + "　－ " + string(fr[4:]) + " "
	res, pe := e.h.ApprovePairingCode(spaced, "")
	if pe != nil {
		t.Fatalf("全角・小文字・空白のコードを承認できない: %+v", pe)
	}
	if res.Name != "zenkaku" || res.Kind != "device" {
		t.Fatalf("approval = %+v", res)
	}
}

// #43/#35: 1台目 (kind='admin' 不在) の承認では name="owner" の admin 主体を自動作成し、
// Owner 権限を強制付与してから紐づける。audit と publishBadges も動く。
func TestFirstPairingAutoCreatesOwnerWithAllGrants(t *testing.T) {
	e, h := freshHub(t)
	p := e.want(201, "POST", "/api/v1/pairing", "", `{"name":"first-pc","kind":"device"}`)
	code := p["code"].(string)

	res, pe := h.ApprovePairingCode(code, "")
	if pe != nil {
		t.Fatalf("ApprovePairingCode: %+v", pe)
	}
	if !res.OwnerCreated || res.Kind != "device" || res.Name != "first-pc" {
		t.Fatalf("approval result = %+v", res)
	}
	// Owner (kind='admin', name="owner") が作られている。
	var ownerID, ownerName, ownerKind string
	var grantsVersion int
	if err := h.db.QueryRow(`SELECT id,name,kind,grants_version FROM principals WHERE kind='admin'`).Scan(&ownerID, &ownerName, &ownerKind, &grantsVersion); err != nil {
		t.Fatalf("owner が作られていない: %v", err)
	}
	if ownerName != "owner" || ownerKind != "admin" || ownerID != res.OwnerID {
		t.Fatalf("owner = %q %q %q, res.OwnerID=%q", ownerName, ownerKind, ownerID, res.OwnerID)
	}
	// Owner 権限 (全権限の allow) が強制付与されている。
	var allowCount int
	if err := h.db.QueryRow(`SELECT count(*) FROM grants WHERE principal_id=? AND effect='allow' AND device_id='' AND path_prefix='' AND expires_at IS NULL`, ownerID).Scan(&allowCount); err != nil {
		t.Fatal(err)
	}
	if allowCount != len(permissions) {
		t.Fatalf("owner の allow グラント = %d, want %d", allowCount, len(permissions))
	}
	if grantsVersion < 2 {
		t.Fatalf("owner grants_version = %d, want >= 2", grantsVersion)
	}
	// 端末の主体が作られ、コードの持ち主 (PrincipalID) と一致する。
	var devKind string
	if err := h.db.QueryRow(`SELECT kind FROM principals WHERE id=?`, res.PrincipalID).Scan(&devKind); err != nil || devKind != "device" {
		t.Fatalf("device principal: %v kind=%q", err, devKind)
	}
	// audit に pairing.approve が残る (承認者は owner)。
	var actor, action, target, detail string
	if err := h.db.QueryRow(`SELECT actor_id,action,target,detail FROM audit WHERE action='pairing.approve' ORDER BY seq DESC LIMIT 1`).
		Scan(&actor, &action, &target, &detail); err != nil {
		t.Fatalf("audit が無い: %v", err)
	}
	if actor != ownerID || target != res.PrincipalID || detail != "device" {
		t.Fatalf("audit = %s %s %s %s", actor, action, target, detail)
	}
	// 2回目の承認は 409 PAIRING_ALREADY_USED。
	if _, pe := h.ApprovePairingCode(code, ""); pe == nil || pe.Status != 409 || pe.Code != "PAIRING_ALREADY_USED" {
		t.Fatalf("2回目の承認 = %+v", pe)
	}
	// ポーリングで端末トークンが1度だけもらえる (往復)。
	out := e.want(200, "GET", "/api/v1/pairing/"+p["id"].(string), "", "", "X-Poll-Secret", p["poll_secret"].(string))
	if out["status"] != "approved" || out["token"] == nil {
		t.Fatalf("poll = %v", out)
	}
}

// #43/#35: 1台目がクライアント (hubctl) のときも Owner を作り、その Owner にクライアントを紐づける。
func TestFirstPairingClientLinksAutoCreatedOwner(t *testing.T) {
	e, h := freshHub(t)
	k := newKeys()
	body := `{"name":"first-hubctl","kind":"client","client_key":"` + pub(k.client) + `","user_key":"` + pub(k.user) + `"}`
	p := e.want(201, "POST", "/api/v1/pairing", "", body, sign(RegisterChallenge, "POST", "/api/v1/pairing", body, k)...)
	if _, ok := normalizePairingCode(p["code"].(string)); !ok {
		t.Fatalf("code = %v", p["code"])
	}
	res, pe := h.ApprovePairingCode(p["code"].(string), "")
	if pe != nil {
		t.Fatalf("ApprovePairingCode: %+v", pe)
	}
	if !res.OwnerCreated || res.Kind != "client" || res.Name != "first-hubctl" {
		t.Fatalf("approval = %+v", res)
	}
	var principalID, name string
	if err := h.db.QueryRow(`SELECT principal_id,name FROM clients WHERE id=?`, res.PrincipalID).Scan(&principalID, &name); err != nil {
		t.Fatalf("client が作られていない: %v", err)
	}
	if principalID != res.OwnerID || name != "first-hubctl" {
		t.Fatalf("client principal=%q name=%q, owner=%q", principalID, name, res.OwnerID)
	}
	out := e.want(200, "GET", "/api/v1/pairing/"+p["id"].(string), "", "", "X-Poll-Secret", p["poll_secret"].(string))
	if out["status"] != "approved" || out["client_id"] != res.PrincipalID {
		t.Fatalf("poll = %v", out)
	}
}

// #43/#35: 不正・期限切れ・未登録のコードは日本語エラーの PairingError になる。
func TestApprovePairingCodeErrors(t *testing.T) {
	e, h := freshHub(t)
	cases := []struct {
		name       string
		code       string
		wantStatus int
		wantCode   string
	}{
		{"format", "bad", 400, "PAIRING_INVALID_CODE"},
		{"not found", "ABCD2345", 404, "PAIRING_INVALID_CODE"},
	}
	for _, c := range cases {
		_, pe := h.ApprovePairingCode(c.code, "")
		if pe == nil || pe.Status != c.wantStatus || pe.Code != c.wantCode {
			t.Errorf("%s: %+v, want %d %s", c.name, pe, c.wantStatus, c.wantCode)
		}
		if pe != nil && !strings.Contains(pe.Message, "ペアリング") {
			t.Errorf("%s: 日本語メッセージでない: %q", c.name, pe.Message)
		}
	}
	// 期限切れ
	exp := e.clock.Add(-time.Minute).Unix()
	if _, err := h.db.Exec(`INSERT INTO codes(id,type,hash,data,expires_at) VALUES(?,?,?,?,?)`,
		"exp-1", "pairing", hashToken("ABCD1234"), `{"Name":"x","Kind":"device"}`, exp); err != nil {
		t.Fatal(err)
	}
	if _, pe := h.ApprovePairingCode("abcd-1234", ""); pe == nil || pe.Status != 410 || pe.Code != "PAIRING_EXPIRED" {
		t.Fatalf("expired = %+v", pe)
	}
}

// #43: mysql ではなく sqlite の CHECK 制約 (codes.type IN('bootstrap',...)) はスキーマ互換のため変更しない。
// 新規のDBでも pairing が保存でき、bootstrap 型も制約上は受け付けることを確認する。
func TestCodesSchemaConstraintUnchanged(t *testing.T) {
	_, h := freshHub(t)
	if _, err := h.db.Exec(`INSERT INTO codes(id,type,hash,data,expires_at) VALUES('chk-1','bootstrap',NULL,'{}',0)`); err != nil {
		t.Fatalf("codes スキーマの CHECK 制約が変わっている: %v", err)
	}
	if _, err := h.db.Exec(`INSERT INTO codes(id,type,hash,data,expires_at) VALUES('chk-2','unknown',NULL,'{}',0)`); err == nil {
		t.Fatal("不明な type が通った")
	}
}

// #43: 未認証の POST /api/admin/pairing/approve は 401 のまま (admin セッション必須)。
func TestPairingApproveRequiresAdminSession(t *testing.T) {
	e, _ := freshHub(t)
	p := e.want(201, "POST", "/api/v1/pairing", "", `{"name":"need-admin","kind":"device"}`)
	e.want(401, "POST", "/api/admin/pairing/approve", "bogus-token", `{"code":"`+p["code"].(string)+`"}`)
}
