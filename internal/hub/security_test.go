package hub

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSecurityHeadersAndCORS(t *testing.T) {
	e := newEnv(t)
	e.h.WebClientURL = "https://app.test"
	ai := e.principal("a", "ai")
	tok := e.token(ai)
	w := e.raw("GET", "/api/v1/mail", tok, nil)
	for k, want := range map[string]string{
		"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY", "Referrer-Policy": "no-referrer",
		"Cross-Origin-Resource-Policy": "same-origin",
	} {
		if w.Header().Get(k) != want {
			t.Errorf("%s = %q, want %q", k, w.Header().Get(k), want)
		}
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Error("CSP がない")
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("Cache-Control: no-store がない")
	}
	// 許可していないオリジンには CORS ヘッダーを付けない
	e.clock = e.clock.Add(time.Minute)
	w = e.raw("OPTIONS", "/api/v1/mail", "", nil, "Origin", "https://evil.test")
	if w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("CORS", w.Code, w.Header())
	}
	e.clock = e.clock.Add(time.Minute)
	w = e.raw("OPTIONS", "/api/v1/mail", "", nil, "Origin", "https://app.test")
	if w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") != "https://app.test" {
		t.Fatal("CORS 許可", w.Code, w.Header())
	}
	// 本文の上限(1MiB)を超える JSON は受け付けない
	e.clock = e.clock.Add(time.Minute)
	big := `{"to":["owner"],"subject":"s","body":"` + strings.Repeat("x", 1<<20) + `"}`
	code, _ := e.send("POST", "/api/v1/mail", tok, big)
	if code != 400 && code != 413 {
		t.Fatalf("大きすぎる本文: %d", code)
	}
}

func TestPathFoldAndWindowsNames(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("a", "ai")
	e.putGrants(ai.ID, 1, `[{"permission":"file.read","effect":"allow","path_prefix":"C:/Work"},
		{"permission":"file.read","effect":"deny","path_prefix":"C:/Work/Secret"}]`)
	for path, want := range map[string]Decision{
		`C:/work/Public/a.txt`: Allow, // Windows と同じく大文字小文字を区別しない
		`C:/WORK/SECRET/x.txt`: Deny,
		`C:/work/secret/../ok`: Deny, // .. は cleanPath で拒否
		`C:/Other/a.txt`:       Deny,
	} {
		if got := e.h.Authorize(Access{Permission: "file.read", Path: path}, ai); got != want {
			t.Errorf("%s = %v, want %v", path, got, want)
		}
	}
	for _, p := range []string{"C:/work/a.txt", "C:/work/a b.txt", "C:/work/console.txt", "C:/work/COM10.log"} {
		if _, ok := devicePath(p); !ok {
			t.Errorf("通すべき: %s", p)
		}
	}
	for _, p := range []string{"C:/work/CON", "C:/work/con.txt", "C:/work/COM1", "C:/work/LPT9.log", "C:/work/NUL",
		"C:/work/COM1 .txt", "C:/work/a\x01b", "C:/work/PRN.txt", "C:/work/a.", "C:/work/a ", "C:/work/a:ads",
		"C:/work/*.txt", "//server/share/x", "C:/" + strings.Repeat("a/", 3000)} {
		if _, ok := devicePath(p); ok {
			t.Errorf("拒否すべき: %q", p)
		}
	}
}

func TestSnoozeAndMailLimits(t *testing.T) {
	e := newEnv(t)
	a, b := e.principal("a", "ai"), e.principal("b", "ai")
	aTok, bTok := e.token(a), e.token(b)
	e.putGrants(a.ID, 1, `[{"permission":"call.create","effect":"allow"}]`)
	id := e.want(201, "POST", "/api/v1/calls", aTok, `{"target_id":"`+b.ID+`","kind":"task"}`)["id"].(string)
	claim := e.want(200, "POST", "/api/v1/calls/"+id+"/claim", bTok, `{}`)["claim_id"].(string)
	far := e.clock.Add(time.Duration(e.h.setting("call_expire_normal_sec")+60) * time.Second).UTC().Format(time.RFC3339) // 既定TTLより先
	e.want(400, "POST", "/api/v1/calls/"+id+"/snooze", bTok, `{"claim_id":"`+claim+`","not_before":"`+far+`"}`)
	soon := e.clock.Add(10 * time.Minute).UTC().Format(time.RFC3339)
	e.want(200, "POST", "/api/v1/calls/"+id+"/snooze", bTok, `{"claim_id":"`+claim+`","not_before":"`+soon+`"}`)
	// detail_ref が長すぎる
	long := strings.Repeat("d", 2000)
	e.want(400, "POST", "/api/v1/calls", aTok, `{"target_id":"`+b.ID+`","kind":"task","detail_ref":"`+long+`"}`)

	// メールの上限
	e.h.db.Exec(`INSERT OR REPLACE INTO settings(key,value,updated_by,updated_at) VALUES('mail_body_max_bytes',1024,'t',0),
		('mail_recipients_max',1,'t',0),('mail_subject_max_chars',10,'t',0)`)
	e.want(413, "POST", "/api/v1/mail", aTok, `{"to":["`+b.ID+`"],"body":"`+strings.Repeat("x", 1025)+`"}`)
	e.want(413, "POST", "/api/v1/mail", aTok, `{"to":["`+b.ID+`"],"subject":"12345678901"}`)
	e.want(413, "POST", "/api/v1/mail", aTok, `{"to":["owner","`+b.ID+`"],"subject":"s"}`)
	e.want(201, "POST", "/api/v1/mail", aTok, `{"to":["`+b.ID+`"],"subject":"s","body":"ok"}`)
}

func TestPairingPendingCap(t *testing.T) {
	e := newEnv(t)
	e.h.db.Exec(`INSERT OR REPLACE INTO settings(key,value,updated_by,updated_at) VALUES('pairing_pending_max',10,'t',0)`)
	for i := 0; i < 10; i++ {
		e.want(201, "POST", "/api/v1/pairing", "", `{"name":"dev`+itoa(i)+`","kind":"device"}`)
	}
	e.want(429, "POST", "/api/v1/pairing", "", `{"name":"over","kind":"device"}`)
	// コードの形が違う・名前が不正
	e.want(400, "POST", "/api/v1/pairing", "", `{"name":"","kind":"device"}`)
	e.want(400, "POST", "/api/v1/pairing", "", `{"name":"a\u0001b","kind":"device"}`)
}

// 許可の瞬間に依頼者が停止されていれば、承認しても実行されない。
func TestApprovalRechecksRequester(t *testing.T) {
	e := newEnv(t)
	a := e.principal("a", "ai")
	aTok := e.token(a)
	e.putGrants(a.ID, 1, `[{"permission":"file.write","effect":"allow"}]`)
	id := e.uploadSmall(aTok, "x.txt", []byte("hello"))
	ap := e.want(202, "DELETE", "/api/v1/files/"+id, aTok, "")["approval_id"].(string)
	e.reauth()
	stopID := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"principal","target":"`+a.ID+`"}`)["id"].(string)
	e.want(409, "POST", "/api/admin/approvals/"+ap, e.admin, `{"decision":"allow"}`)
	var n int
	e.h.db.QueryRow(`SELECT count(*) FROM files WHERE id=?`, id).Scan(&n)
	if n != 1 {
		t.Fatal("停止中なのにファイルが消えた")
	}
	e.want(204, "DELETE", "/api/admin/stops/"+stopID, e.admin, "")
	e.want(204, "POST", "/api/admin/approvals/"+ap, e.admin, `{"decision":"allow"}`)
	e.h.db.QueryRow(`SELECT count(*) FROM files WHERE id=?`, id).Scan(&n)
	if n != 0 {
		t.Fatal("許可後に消えていない")
	}
}

func TestIdempotencySkippedForAgent(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	e.want(200, "POST", "/agent/v1/heartbeat", d.token, `{"version":"1"}`, "Idempotency-Key", "k")
	e.want(200, "POST", "/agent/v1/heartbeat", d.token, `{"version":"2"}`, "Idempotency-Key", "k")
	var n int
	e.h.db.QueryRow(`SELECT count(*) FROM idempotency`).Scan(&n)
	if n != 0 {
		t.Fatalf("端末の要求が idempotency に保存された: %d", n)
	}
}

func TestClientIPNormalized(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.1.2.3:5555"
	r.Header.Set("CF-Connecting-IP", "not-an-ip; garbage")
	if got := clientIP(r); got != "10.1.2.3" {
		t.Fatalf("garbage: %q", got)
	}
	r.Header.Set("CF-Connecting-IP", " 203.0.113.9 ")
	if got := clientIP(r); got != "203.0.113.9" {
		t.Fatalf("ip: %q", got)
	}
	r.Header.Set("CF-Connecting-IP", "2001:DB8::1")
	if got := clientIP(r); got != "2001:db8::1" {
		t.Fatalf("ipv6: %q", got)
	}
}
