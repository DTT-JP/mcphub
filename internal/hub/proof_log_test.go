package hub

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"
)

// proof() の失敗理由がサーバーログに1行で出ること。
// クライアントへの応答は今までどおり 401 signature_required のままで、
// ログにはチャレンジの値・署名・鍵は出さない。
func TestProofLogsRejectReason(t *testing.T) {
	e := newEnv(t)
	var buf bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(orig) })

	lastLog := func() string {
		s := strings.TrimSpace(buf.String())
		if s == "" {
			return ""
		}
		lines := strings.Split(s, "\n")
		return lines[len(lines)-1]
	}
	wantReason := func(want string, got int, out map[string]any) {
		t.Helper()
		if got != 401 || out["code"] != "signature_required" {
			t.Fatalf("応答 = %d %v, want 401 signature_required", got, out)
		}
		ln := lastLog()
		if !strings.Contains(ln, "reason="+want) {
			t.Errorf("ログ = %q, want reason=%s", ln, want)
		}
		for _, secret := range []string{"X-Client-Signature", "X-User-Signature", "mcphub-v1"} {
			if strings.Contains(ln, secret) {
				t.Errorf("ログに署名の情報が出ている: %q", ln)
			}
		}
	}

	const path = "/api/admin/clients"
	k := e.keys
	clientOnly := keys{client: k.client}

	// 1. 正しい署名で使い切ったチャレンジの再利用 → challenge_missing_or_expired
	ch := e.challenge()
	if code, out := e.send("GET", path, e.admin, "", sign(ch, "GET", path, "", clientOnly)...); code != 200 {
		t.Fatalf("正しい署名 = %d %v", code, out)
	}
	if strings.Contains(buf.String(), "signature rejected") {
		t.Errorf("成功した署名で拒否ログが出た: %q", lastLog())
	}
	code, out := e.send("GET", path, e.admin, "", sign(ch, "GET", path, "", clientOnly)...)
	wantReason("challenge_missing_or_expired", code, out)
	if strings.Contains(lastLog(), ch) {
		t.Errorf("ログにチャレンジの値が出ている: %q", lastLog())
	}

	// 2. クライアント署名が違う → client_sig_invalid
	wrong := newKeys()
	code, out = e.send("GET", path, e.admin, "", sign(e.challenge(), "GET", path, "", keys{client: wrong.client})...)
	wantReason("client_sig_invalid", code, out)

	// 3. 本人鍵の署名が違う (変更には本人鍵の署名が要る) → user_sig_invalid
	setPath, setBody := "/api/admin/settings", `{"call_lease_sec":60}`
	code, out = e.send("PUT", setPath, e.admin, setBody, sign(e.challenge(), "PUT", setPath, setBody, keys{client: k.client, user: wrong.user})...)
	wantReason("user_sig_invalid", code, out)

	// 4. 期限切れのチャレンジ → challenge_expired
	expired := e.challenge()
	e.clock.add(time.Duration(e.h.setting("challenge_sec")+5) * time.Second)
	code, out = e.send("GET", path, e.admin, "", sign(expired, "GET", path, "", clientOnly)...)
	wantReason("challenge_expired", code, out)

	// 5. 別のクライアントのチャレンジ → challenge_client_mismatch
	e.h.mu.Lock()
	e.h.challenges["other-client-challenge"] = challenge{clientID: "someone-else", expires: e.clock.now().Add(time.Minute).Unix()}
	e.h.mu.Unlock()
	code, out = e.send("GET", path, e.admin, "", sign("other-client-challenge", "GET", path, "", clientOnly)...)
	wantReason("challenge_client_mismatch", code, out)

	// 6. チャレンジを出したあとにクライアントが失効していた → client_not_found
	orphan := e.challenge()
	if _, err := e.h.db.Exec(`UPDATE clients SET revoked_at=? WHERE id=?`, e.clock.now().Unix(), e.clientID); err != nil {
		t.Fatal(err)
	}
	code, out = e.send("GET", path, e.admin, "", sign(orphan, "GET", path, "", clientOnly)...)
	wantReason("client_not_found", code, out)
	if _, err := e.h.db.Exec(`UPDATE clients SET revoked_at=NULL WHERE id=?`, e.clientID); err != nil {
		t.Fatal(err)
	}
}
