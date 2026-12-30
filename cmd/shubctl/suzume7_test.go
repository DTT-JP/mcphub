package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"mcphub/internal/selfupdate"
)

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	ferr := fn()
	_ = w.Close()
	os.Stdout = old
	b, _ := io.ReadAll(r)
	_ = r.Close()
	return string(b), ferr
}

func TestParseVersionLine(t *testing.T) {
	cases := map[string]string{
		"smcphub v0.3.0-Suzume.7\n": "0.3.0-Suzume.7",
		"v0.3.0-Suzume.10":          "0.3.0-Suzume.10",
		"0.3.0-Suzume.6\n":          "0.3.0-Suzume.6",
		"":                          "",
		"no version here":           "",
		"smcphub\tv1.2.3-Suzume.0 ": "1.2.3-Suzume.0",
	}
	for in, want := range cases {
		if got := parseVersionLine(in); got != want {
			t.Errorf("parseVersionLine(%q) = %q, want %q", in, got, want)
		}
	}
}

// smcphub の実バージョンは `smcphub --version` から読み、読めなければ
// /etc/smcphub/VERSION に落ちる。
func TestSmcphubInstalledVersion(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "smcphub")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 'smcphub v0.3.0-Suzume.6'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldVF := smcphubVersionFile
	smcphubVersionFile = filepath.Join(dir, "VERSION")
	defer func() { smcphubVersionFile = oldVF }()
	if got := smcphubInstalledVersion(bin); got != "0.3.0-Suzume.6" {
		t.Fatalf("smcphubInstalledVersion(--version) = %q, want 0.3.0-Suzume.6", got)
	}
	// --version が読めない (実行できない) ときは VERSION ファイルから読む。
	if err := os.WriteFile(smcphubVersionFile, []byte("v0.3.0-Suzume.9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := smcphubInstalledVersion(filepath.Join(dir, "does-not-exist")); got != "0.3.0-Suzume.9" {
		t.Fatalf("smcphubInstalledVersion(VERSION file) = %q, want 0.3.0-Suzume.9", got)
	}
}

// releasesServer serves a GitHub Releases API array with Pre-Release
// v*-Suzume.* entries, real Ed25519 signatures over the smcphub payload and the
// asset downloads.
func releasesServer(t *testing.T, smcphubPayload []byte, pub ed25519.PrivateKey, latest string) *httptest.Server {
	t.Helper()
	smSum := sha256.Sum256(smcphubPayload)
	smSumHex := hex.EncodeToString(smSum[:])
	smSig := hex.EncodeToString(ed25519.Sign(pub, smcphubPayload))
	shPayload := []byte("shubctl-linux-binary")
	shSum := sha256.Sum256(shPayload)
	shSumHex := hex.EncodeToString(shSum[:])
	shSig := hex.EncodeToString(ed25519.Sign(pub, shPayload))

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/DTT-JP/mcphub/releases":
			assets := []map[string]any{
				{"name": "smcphub-linux-amd64", "browser_download_url": srv.URL + "/smcphub-linux-amd64", "digest": "sha256:" + smSumHex},
				{"name": "smcphub-linux-amd64.sig", "browser_download_url": srv.URL + "/smcphub-linux-amd64.sig"},
				{"name": "shubctl-linux-amd64", "browser_download_url": srv.URL + "/shubctl-linux-amd64", "digest": "sha256:" + shSumHex},
				{"name": "shubctl-linux-amd64.sig", "browser_download_url": srv.URL + "/shubctl-linux-amd64.sig"},
				{"name": "SHA256SUMS.txt", "browser_download_url": srv.URL + "/SHA256SUMS.txt"},
			}
			rel := func(tag string, draft, pre bool) map[string]any {
				return map[string]any{"tag_name": tag, "draft": draft, "prerelease": pre, "body": "notes " + tag, "assets": assets}
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				rel("v0.3.0-Suzume.12", true, true), // draft: 無視
				rel(latest, false, true),            // 最新
				rel("v0.3.0-Suzume.6", false, true), // 旧版
				rel("v0.2.2", false, false),         // 旧 mcphub 安定版: 無視
			})
		case "/smcphub-linux-amd64.sig":
			_, _ = w.Write([]byte(smSig + "\n"))
		case "/shubctl-linux-amd64.sig":
			_, _ = w.Write([]byte(shSig + "\n"))
		case "/smcphub-linux-amd64":
			_, _ = w.Write(smcphubPayload)
		case "/shubctl-linux-amd64":
			_, _ = w.Write(shPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	return srv
}

// v0.3.0-Suzume.7: shubctl が最新でも、隣の smcphub が古ければ実バージョンを
// 比較して更新する (以前は shubctl 自身の Version を渡していたため直らなかった)。
func TestShubctlUpdateUpdatesSiblingSmcphubWhenShubctlIsLatest(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("sibling smcphub update is linux-only")
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pubHex := hex.EncodeToString(pub)
	payload := []byte("new-smcphub-binary-payload")
	// 最新は shubctl の現行版と同じにして「shubctl は最新・smcphub だけ古い」状況を作る。
	latest := "v" + Version
	oldLatest := latest
	_ = oldLatest
	srv := releasesServer(t, payload, priv, latest)
	defer srv.Close()

	bin := t.TempDir()
	if err := os.MkdirAll(filepath.Join(bin, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 隣の smcphub は旧版 (--version が 0.3.0-Suzume.6 を返す)。
	smcphubPath := filepath.Join(bin, "smcphub")
	if err := os.WriteFile(smcphubPath, []byte("#!/bin/sh\necho 'smcphub v0.3.0-Suzume.6'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "shubctl"), []byte("placeholder"), 0o755); err != nil {
		t.Fatal(err)
	}

	oldExec, oldCheck, oldApply, oldApplyPath := executablePath, updateCheck, updateApply, updateApplyToPath
	oldBase, oldLB, oldVF := updateAPIBase, updateAllowLoopback, smcphubVersionFile
	oldActive, oldLegacy, oldRestart := smcphubActive, smcphubLegacyUnit, serviceRestartCmd
	restarted := false
	executablePath = func() (string, error) { return filepath.Join(bin, "shubctl"), nil }
	updateCheck = selfupdate.CheckAuto
	updateApply = func(m *selfupdate.Manifest, currentVersion, expectedPubKeyHex string, opts ...selfupdate.Options) error {
		t.Fatalf("shubctl is already latest; self apply must not run (manifest %s)", m.Version)
		return nil
	}
	updateApplyToPath = selfupdate.ApplyToPath
	updateAPIBase = srv.URL
	updateAllowLoopback = true
	smcphubVersionFile = filepath.Join(bin, "etc", "VERSION")
	smcphubActive = func() bool { restarted = true; return false }
	smcphubLegacyUnit = func() bool { return false }
	defer func() {
		executablePath, updateCheck, updateApply, updateApplyToPath = oldExec, oldCheck, oldApply, oldApplyPath
		updateAPIBase, updateAllowLoopback, smcphubVersionFile = oldBase, oldLB, oldVF
		smcphubActive, smcphubLegacyUnit, serviceRestartCmd = oldActive, oldLegacy, oldRestart
	}()

	out, err := captureStdout(t, func() error { return cliUpdate([]string{"--yes", "--pubkey", pubHex}) })
	if err != nil {
		t.Fatalf("cliUpdate: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, "shubctl はすでに最新版です。") {
		t.Errorf("expected shubctl already latest message, got: %s", out)
	}
	if !strings.Contains(out, "smcphub 現在: v0.3.0-Suzume.6 / 最新: "+latest) {
		t.Errorf("expected sibling smcphub comparison in output, got: %s", out)
	}
	got, err := os.ReadFile(smcphubPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("sibling smcphub was not replaced with the verified payload: %q", got)
	}
	ver, err := os.ReadFile(smcphubVersionFile)
	if err != nil || strings.TrimSpace(string(ver)) != latest {
		t.Fatalf("/etc/smcphub/VERSION = %q (%v), want %s", ver, err, latest)
	}
	// 非 root では「sudo systemctl restart smcphub」の案内、root では再起動試行になる。
	if os.Geteuid() == 0 {
		if !restarted {
			t.Error("restartSmcphubIfActive was not invoked after updating smcphub")
		}
	} else if !strings.Contains(out, "sudo systemctl restart smcphub") {
		t.Errorf("expected restart guidance in output: %s", out)
	}
}

// 非 TTY では --yes を要求する (空入力で黙って中止しない)。
func TestShubctlUpdateNonInteractiveRequiresYes(t *testing.T) {
	oldCheck, oldTTY, oldExec := updateCheck, stdinIsTTY, executablePath
	defer func() { updateCheck, stdinIsTTY, executablePath = oldCheck, oldTTY, oldExec }()
	bin := t.TempDir()
	executablePath = func() (string, error) { return filepath.Join(bin, "shubctl"), nil }
	if err := os.WriteFile(filepath.Join(bin, "shubctl"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	updateCheck = func(manifestURL, component, currentVersion string, opts ...selfupdate.Options) (*selfupdate.CheckResult, *selfupdate.Manifest, error) {
		return &selfupdate.CheckResult{CurrentVersion: currentVersion, LatestVersion: "v9.9.9-Suzume.9", UpdateAvailable: true, Platform: "linux/amd64", AssetURL: "https://example.invalid/x"},
			&selfupdate.Manifest{Version: "v9.9.9-Suzume.9"}, nil
	}
	stdinIsTTY = func() bool { return false }
	_, err := captureStdout(t, func() error { return cliUpdate(nil) })
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("non-interactive update error = %v, want --yes hint", err)
	}
	// --check は非対話でも成功する。
	out, err := captureStdout(t, func() error { return cliUpdate([]string{"--check"}) })
	if err != nil {
		t.Fatalf("--check: %v", err)
	}
	if !strings.Contains(out, "更新があります: shubctl v9.9.9-Suzume.9") {
		t.Fatalf("--check output = %s", out)
	}
}

// --check は shubctl と smcphub の両方を独立に報告する。
func TestShubctlUpdateCheckReportsSibling(t *testing.T) {
	oldCheck, oldExec, oldVF := updateCheck, executablePath, smcphubVersionFile
	defer func() { updateCheck, executablePath, smcphubVersionFile = oldCheck, oldExec, oldVF }()
	bin := t.TempDir()
	executablePath = func() (string, error) { return filepath.Join(bin, "shubctl"), nil }
	if err := os.WriteFile(filepath.Join(bin, "smcphub"), []byte("not executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldVF = smcphubVersionFile
	smcphubVersionFile = filepath.Join(bin, "VERSION")
	if err := os.WriteFile(smcphubVersionFile, []byte("v0.3.0-Suzume.5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var seen []string
	updateCheck = func(manifestURL, component, currentVersion string, opts ...selfupdate.Options) (*selfupdate.CheckResult, *selfupdate.Manifest, error) {
		seen = append(seen, component+"@"+currentVersion)
		latest := "v0.3.0-Suzume.9"
		if component == "shubctl" {
			return &selfupdate.CheckResult{CurrentVersion: currentVersion, LatestVersion: latest, UpdateAvailable: false, Platform: "linux/amd64", AssetURL: "https://example.invalid/shubctl"}, &selfupdate.Manifest{Version: latest}, nil
		}
		return &selfupdate.CheckResult{CurrentVersion: currentVersion, LatestVersion: latest, UpdateAvailable: true, Platform: "linux/amd64", AssetURL: "https://example.invalid/smcphub"}, &selfupdate.Manifest{Version: latest}, nil
	}
	out, err := captureStdout(t, func() error { return cliUpdate([]string{"--check"}) })
	if err != nil {
		t.Fatalf("cliUpdate --check: %v\n%s", err, out)
	}
	joined := strings.Join(seen, ",")
	if !strings.Contains(joined, "shubctl@"+Version) || !strings.Contains(joined, "smcphub@0.3.0-Suzume.5") {
		t.Fatalf("update checks = %v, want shubctl@%s and smcphub@0.3.0-Suzume.5", seen, Version)
	}
	if !strings.Contains(out, "shubctl はすでに最新版です。") || !strings.Contains(out, "更新があります: smcphub v0.3.0-Suzume.9") {
		t.Fatalf("output = %s", out)
	}
	_ = time.Now
}

// 旧 mcphub.service には触らない (smcphub だけを再起動する)。
func TestShubctlServiceOpsOnlyTouchSmcphub(t *testing.T) {
	src, err := os.ReadFile("v020.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`"restart", "mcphub"`, `"is-active", "--quiet", "mcphub"`, `"start", "mcphub"`, `"stop", "mcphub"`} {
		if strings.Contains(string(src), bad) {
			t.Errorf("v020.go must never operate on the legacy mcphub service: found %s", bad)
		}
	}
	if !strings.Contains(string(src), `"restart", "smcphub"`) {
		t.Error("v020.go should restart smcphub.service")
	}
}
