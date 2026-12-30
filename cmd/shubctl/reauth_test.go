package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"mcphub/internal/hub"
)

// ---- テスト用の本物の Hub と hubctl の状態 ----

// newTestHub は本物の Hub (httptest) と DB のパスを返す。
func newTestHub(t *testing.T) (*hub.Hub, *httptest.Server, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "mcphub.db")
	h, err := hub.Open(dbPath)
	if err != nil {
		t.Fatalf("hub.Open: %v", err)
	}
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		srv.Close()
		h.Close()
	})
	return h, srv, dbPath
}

// newTestState はテスト用の hubctl の状態を作り、Hub に最初のクライアントとして登録する。
// client.json は一時ディレクトリに書く (本物の設定を汚さない)。
func newTestState(t *testing.T, h *hub.Hub, baseURL string) *state {
	t.Helper()
	const pin = "123456"
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	orig := cached
	cached = nil
	t.Cleanup(func() { cached = orig })

	s := newState(baseURL, pin)
	s.pinFunc = func() (string, error) { return pin, nil }
	user, err := s.unlock(pin)
	if err != nil {
		t.Fatalf("unlock: %v", err)
	}
	// 1台目はペアリングで登録し、サーバーのローカル CLI (`mcphub pair`) と同じ共通ロジックで承認する。
	fields := map[string]string{
		"name": "test-client", "kind": "client",
		"client_key": public(s.clientKey()), "user_key": public(user),
	}
	body, _ := json.Marshal(fields)
	got, b := s.send("POST", "/api/v1/pairing", body, hub.RegisterChallenge, s.clientKey(), user)
	if got != 201 {
		t.Fatalf("pairing: %d %s", got, b)
	}
	var p struct {
		ID     string `json:"id"`
		Code   string `json:"code"`
		Secret string `json:"poll_secret"`
	}
	if err := json.Unmarshal(b, &p); err != nil || p.ID == "" || p.Code == "" || p.Secret == "" {
		t.Fatalf("pairing の応答を読めません: %s", b)
	}
	if _, pe := h.ApprovePairingCode(p.Code, ""); pe != nil {
		t.Fatalf("ApprovePairingCode: %+v", pe)
	}
	var out struct {
		Status   string `json:"status"`
		ClientID string `json:"client_id"`
	}
	pc, pb := s.send("GET", "/api/v1/pairing/"+p.ID, nil, "", nil, nil, "X-Poll-Secret", p.Secret)
	if pc != 200 || json.Unmarshal(pb, &out) != nil || out.Status != "approved" || out.ClientID == "" {
		t.Fatalf("pairing poll: %d %s", pc, pb)
	}
	s.ClientID = out.ClientID
	return s
}

// ---- 回帰テスト: 403 reauth_required のあとの本人確認は新しいチャレンジで行う ----

// 以前は 403 reauth_required を返したリクエストで使い切ったチャレンジを
// POST /api/v1/auth/reauth にそのまま使い回していて、必ず 401 signature_required になっていた。
// v0.1.7 で新しいチャレンジを取り直して本人確認し、元のリクエストを再試行して成功する。
func TestCallFullReauthUsesFreshChallenge(t *testing.T) {
	h, srv, dbPath := newTestHub(t)
	s := newTestState(t, h, srv.URL)

	if err := s.login(); err != nil {
		t.Fatalf("login: %v", err)
	}
	if s.Token == "" {
		t.Fatal("login でトークンが取れていない")
	}

	// セッションの本人確認を期限切れにする (通常は reauth_valid_sec 秒で切れる)。
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE tokens SET reauth_until=1 WHERE type='session'`); err != nil {
		t.Fatalf("reauth_until を期限切れにできない: %v", err)
	}
	before := time.Now().Unix()

	// 閲覧 (GET) はロック解除中でないと 403 reauth_required → 自動で本人確認 → 再試行で 200。
	code, b, _, err := s.callFull("GET", "/api/admin/clients", nil, nil)
	if err != nil {
		t.Fatalf("callFull: %v", err)
	}
	if code != 200 {
		t.Fatalf("callFull = %d %s, want 200", code, b)
	}
	if !strings.Contains(string(b), `"items"`) {
		t.Errorf("応答に items がない: %s", b)
	}

	var until int64
	if err := db.QueryRow(`SELECT max(reauth_until) FROM tokens WHERE type='session'`).Scan(&until); err != nil {
		t.Fatalf("reauth_until を読めない: %v", err)
	}
	if until <= before {
		t.Errorf("reauth_until = %d: 本人確認で更新されていない", until)
	}
}

// 本人確認 (reauth) のあとは、変更 (PUT: 本人鍵の署名も要る) も新しいチャレンジで通ること。
func TestCallFullReauthThenWriteWithFreshChallenge(t *testing.T) {
	h, srv, dbPath := newTestHub(t)
	s := newTestState(t, h, srv.URL)

	if err := s.login(); err != nil {
		t.Fatalf("login: %v", err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE tokens SET reauth_until=1 WHERE type='session'`); err != nil {
		t.Fatalf("reauth_until: %v", err)
	}
	// まず GET で 403 → 自動 reauth → 200。
	if code, b, _, err := s.callFull("GET", "/api/admin/clients", nil, nil); err != nil || code != 200 {
		t.Fatalf("GET callFull = %d %s %v", code, b, err)
	}
	// 続けて PUT (本人鍵署名あり) も通る。
	code, b, _, err := s.callFull("PUT", "/api/admin/settings", []byte(`{"challenge_sec":70}`), nil)
	if err != nil {
		t.Fatalf("PUT callFull: %v", err)
	}
	if code != 200 {
		t.Fatalf("PUT callFull = %d %s, want 200", code, b)
	}
}

// ---- 回帰テスト: 429 の再送は新しいチャレンジで ----

// 以前は sendE が 429 のあと同じチャレンジで送り直していた。チャレンジは1回で使い切るので
// (429 が署名確認のあとに返ることもある)、401 signature_required になり、その 401 で
// ログインし直す遠回りをしていた。v0.1.7 からは callFull が新しいチャレンジで送り直す。
func TestCallFullRetries429WithFreshChallenge(t *testing.T) {
	var mu sync.Mutex
	issued := 0
	valid := map[string]bool{}
	loginCount := 0
	apiCalls := 0
	apiChallenges := []string{}
	rejected := 0

	fail := func(w http.ResponseWriter, status int, code, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"code": code, "message": msg})
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/auth/challenge":
			issued++
			ch := fmt.Sprintf("ch-%d", issued)
			valid[ch] = true
			json.NewEncoder(w).Encode(map[string]string{"challenge": ch})
		case "/api/v1/auth/login":
			ch := r.Header.Get("X-Challenge")
			if !valid[ch] {
				rejected++
				fail(w, 401, "signature_required", "署名を確認できません")
				return
			}
			delete(valid, ch)
			loginCount++
			json.NewEncoder(w).Encode(map[string]string{"token": "session-token"})
		case "/api/admin/clients":
			if r.Header.Get("Authorization") != "Bearer session-token" {
				fail(w, 401, "unauthorized", "ログインが必要です")
				return
			}
			ch := r.Header.Get("X-Challenge")
			if !valid[ch] {
				rejected++
				fail(w, 401, "signature_required", "署名を確認できません")
				return
			}
			delete(valid, ch) // チャレンジは1回で使い切る
			apiCalls++
			apiChallenges = append(apiChallenges, ch)
			if apiCalls == 1 {
				// 署名を確かめたあと (チャレンジを使い切ったあと) に 429 を返す。
				fail(w, 429, "rate_limited", "回数の上限を超えました")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"items":[]}`))
		default:
			fail(w, 404, "not_found", "見つかりません")
		}
	}))
	defer srv.Close()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := &state{URL: srv.URL, ClientID: "cid", Token: "session-token", ClientKey: must(x509.MarshalECPrivateKey(key))}
	orig := cached
	cached = nil
	t.Cleanup(func() { cached = orig })

	code, b, _, err := s.callFull("GET", "/api/admin/clients", nil, nil)
	if err != nil {
		t.Fatalf("callFull: %v", err)
	}
	if code != 200 {
		t.Fatalf("callFull = %d %s, want 200", code, b)
	}
	if rejected != 0 {
		t.Errorf("使い切ったチャレンジの再利用で 401 が %d 回返った", rejected)
	}
	if loginCount != 0 {
		t.Errorf("429 の再送のためだけにログインし直した (login %d 回)", loginCount)
	}
	if apiCalls != 2 {
		t.Errorf("API 呼び出し = %d 回, want 2 (429 のあと 1 回再送)", apiCalls)
	}
	if len(apiChallenges) != 2 || apiChallenges[0] == apiChallenges[1] {
		t.Errorf("429 の再送で新しいチャレンジを使っていない: %v", apiChallenges)
	}
}

// ---- 設定ファイルの場所 (旧 hubctl と共存する) ----

// shubctl の client.json は <UserConfigDir>/smcphub/client.json。
// 旧 hubctl の mcphub/client.json を読むと、古い Hub (v0.2.2) の URL がそのまま使われてしまう。
func TestClientConfigPathIsSmcpHub(t *testing.T) {
	p := file()
	if filepath.Base(p) != "client.json" {
		t.Fatalf("file() = %q, want .../client.json", p)
	}
	if got := filepath.Base(filepath.Dir(p)); got != "smcphub" {
		t.Fatalf("file() のディレクトリ = %q, want smcphub (旧 hubctl の mcphub と共有しない): %q", got, p)
	}
	if !strings.HasSuffix(filepath.ToSlash(p), "/smcphub/client.json") {
		t.Fatalf("file() = %q, want .../smcphub/client.json", p)
	}
}

// ---- URL の末尾スラッシュ ----

// Cloudflare の Bot Fight Mode は Go 既定の User-Agent (Go-http-client/1.1) を 403 で止めるため、
// shubctl はすべてのリクエストで自分を名乗る。
func TestSendOnceSetsUserAgent(t *testing.T) {
	var gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.UserAgent()
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	s := &state{URL: srv.URL}
	if _, _, _, err := s.sendE("GET", "/api/v1/meta", nil, "", nil, nil); err != nil {
		t.Fatalf("sendE: %v", err)
	}
	want := "shubctl/" + Version + " (suzume-node-protocol/0.2)"
	if gotUA != want {
		t.Fatalf("User-Agent = %q, want %q", gotUA, want)
	}
}

// 古い client.json に残っていた末尾 / 付きの URL でも //api/... にならないこと。
func TestSendOnceTrimsTrailingSlash(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	s := &state{URL: srv.URL + "/"}
	code, _, _, err := s.sendE("POST", "/api/v1/auth/challenge", []byte(`{}`), "", nil, nil)
	if err != nil {
		t.Fatalf("sendE: %v", err)
	}
	if code != 200 || gotPath != "/api/v1/auth/challenge" {
		t.Fatalf("code=%d path=%q, want 200 /api/v1/auth/challenge", code, gotPath)
	}
}
