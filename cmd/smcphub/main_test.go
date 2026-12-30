package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"net/http"
	"net/http/httptest"

	_ "modernc.org/sqlite"

	"mcphub/internal/hub"
)

// SMCPHUB_* を先に見て、空のときだけ旧 MCPHUB_* に落ちる (v0.3.0-Suzume.2)。
func TestFirstEnvPrefersSmcpHub(t *testing.T) {
	t.Setenv("SMCPHUB_UPDATE_MANIFEST", "https://smcp.dttjp.com/update.json")
	t.Setenv("MCPHUB_UPDATE_MANIFEST", "https://old.example/update.json")
	if got := firstEnv("SMCPHUB_UPDATE_MANIFEST", "MCPHUB_UPDATE_MANIFEST"); got != "https://smcp.dttjp.com/update.json" {
		t.Errorf("firstEnv = %q, want SMCPHUB_UPDATE_MANIFEST", got)
	}
	t.Setenv("SMCPHUB_UPDATE_MANIFEST", "")
	if got := firstEnv("SMCPHUB_UPDATE_MANIFEST", "MCPHUB_UPDATE_MANIFEST"); got != "https://old.example/update.json" {
		t.Errorf("firstEnv (fallback) = %q, want MCPHUB_UPDATE_MANIFEST", got)
	}
	if got := firstEnv("SMCPHUB_UPDATE_PUBKEY", "MCPHUB_UPDATE_PUBKEY"); got != "" {
		t.Errorf("firstEnv (none) = %q, want empty", got)
	}
}

// v0.3.0-Suzume.6: `smcphub --version` は「smcphub v<版>」と自己名称を出す。
// 旧表記の「mcphub v...」は shubctl 等と揃っていなかった。
func TestVersionLineUsesSmcphubName(t *testing.T) {
	if got, want := versionLine(), "smcphub v"+hub.Version; got != want {
		t.Fatalf("versionLine() = %q, want %q", got, want)
	}
	if strings.HasPrefix(versionLine(), "mcphub") {
		t.Fatalf("versionLine() must not call itself mcphub: %q", versionLine())
	}
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), `"mcphub v"`) || strings.Contains(string(src), `"mcphub v%s`) {
		t.Fatalf("main.go still prints the old mcphub v self name")
	}
}

func TestCheckDataDirWritableExistingDir(t *testing.T) {
	dir := t.TempDir()
	if err := checkDataDirWritable(dir); err != nil {
		t.Fatalf("expected writable dir to pass, got %v", err)
	}
}

// 起動時は os.MkdirAll(c.DataDir, 0o700) で作られるので、まだ無い data_dir でも
// 既存の親に書ければ doctor は通す (Codex P2: PR #45)。
func TestCheckDataDirWritableMissingDirWithWritableParent(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "nested", "data_dir")
	if err := checkDataDirWritable(dir); err != nil {
		t.Fatalf("expected missing data_dir with writable parent to pass, got %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("checkDataDirWritable must not create %s", dir)
	}
}

func TestCheckDataDirWritableAncestorIsFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "notdir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkDataDirWritable(filepath.Join(file, "sub")); err == nil {
		t.Fatal("expected an error when an ancestor is a regular file")
	}
}

// #35/#43: mcphub pair <8文字> の往復テスト。
// 端末の POST /api/v1/pairing (device) → ローカル CLI で承認 → 1台目の Owner 自動作成 +
// Owner 権限の強制付与 → ポーリングで端末トークン取得、までを一通り確認する。
func TestMcphubPairRoundTrip(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "smcphub.db")
	h, err := hub.Open(dbPath)
	if err != nil {
		t.Fatalf("hub.Open: %v", err)
	}
	defer h.Close()
	srv := httptest.NewServer(h.Handler())
	defer srv.Close()

	cfg := filepath.Join(dir, "hub.toml")
	if err := os.WriteFile(cfg, []byte("listen = \"127.0.0.1:0\"\ndata_dir = \""+dir+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	startPairing := func(name string) (id, code, secret string) {
		resp, err := http.Post(srv.URL+"/api/v1/pairing", "application/json", strings.NewReader(`{"name":"`+name+`","kind":"device"}`))
		if err != nil {
			t.Fatalf("POST /api/v1/pairing: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 201 {
			t.Fatalf("POST /api/v1/pairing = %d", resp.StatusCode)
		}
		var p struct {
			ID     string `json:"id"`
			Code   string `json:"code"`
			Secret string `json:"poll_secret"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&p); err != nil || p.ID == "" || p.Code == "" || p.Secret == "" {
			t.Fatalf("pairing 応答が読めない: %v %+v", err, p)
		}
		return p.ID, p.Code, p.Secret
	}
	poll := func(id, secret string) map[string]any {
		req, _ := http.NewRequest("GET", srv.URL+"/api/v1/pairing/"+id, nil)
		req.Header.Set("X-Poll-Secret", secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}

	// 1) 引数でコードを渡す (小文字・ハイフン付きでも正規化)。
	id, code, secret := startPairing("win-pc")
	var out bytes.Buffer
	if err := runPair(cfg, []string{strings.ToLower(code)}, strings.NewReader(""), false, &out); err != nil {
		t.Fatalf("runPair: %v", err)
	}
	if !strings.Contains(out.String(), "登録しました: win-pc（device）") {
		t.Errorf("成功表示 = %q", out.String())
	}
	st := poll(id, secret)
	if st["status"] != "approved" || st["token"] == nil {
		t.Fatalf("poll = %v", st)
	}

	// Owner (kind='admin', name=owner) が自動作成され、Owner 権限 (全10) が強制付与されている。
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var owners, grants, devices int
	if err := db.QueryRow(`SELECT count(*) FROM principals WHERE kind='admin' AND name='owner'`).Scan(&owners); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM grants g JOIN principals p ON p.id=g.principal_id WHERE p.kind='admin' AND g.effect='allow'`).Scan(&grants); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM principals WHERE kind='device' AND name='win-pc'`).Scan(&devices); err != nil {
		t.Fatal(err)
	}
	if owners != 1 || grants != 10 || devices != 1 {
		t.Errorf("owners=%d grants=%d devices=%d, want 1/10/1", owners, grants, devices)
	}

	// 2) 引数省略 + TTY は対話入力できる。
	id2, code2, secret2 := startPairing("tty-pc")
	out.Reset()
	if err := runPair(cfg, nil, strings.NewReader(code2+"\n"), true, &out); err != nil {
		t.Fatalf("runPair (TTY 入力): %v", err)
	}
	if !strings.Contains(out.String(), "登録しました: tty-pc（device）") {
		t.Errorf("TTY 入力の成功表示 = %q", out.String())
	}
	if st := poll(id2, secret2); st["status"] != "approved" {
		t.Errorf("poll (TTY) = %v", st)
	}

	// 3) 引数省略 + 非 TTY は使い方を出してエラー。
	if err := runPair(cfg, nil, strings.NewReader(code+"\n"), false, &out); err == nil || !strings.Contains(err.Error(), "使い方") {
		t.Errorf("非 TTY の引数なし = %v, want usage error", err)
	}
	// 4) 不正なコードは日本語エラー。
	if err := runPair(cfg, []string{"bad"}, strings.NewReader(""), false, &out); err == nil || !strings.Contains(err.Error(), "英数字") {
		t.Errorf("不正コードのエラー = %v", err)
	}
	// 5) 同じコードの2回目は使用済みエラー。
	if err := runPair(cfg, []string{code}, strings.NewReader(""), false, &out); err == nil || !strings.Contains(err.Error(), "使用") {
		t.Errorf("使用済みコードのエラー = %v", err)
	}
}

func TestCheckDataDirWritableReadOnlyParent(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("read-only directory permission check requires non-root POSIX")
	}
	parent := t.TempDir()
	ro := filepath.Join(parent, "readonly")
	if err := os.Mkdir(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
	if err := checkDataDirWritable(filepath.Join(ro, "data_dir")); err == nil {
		t.Fatal("expected an error when the nearest existing parent is read-only")
	}
}
