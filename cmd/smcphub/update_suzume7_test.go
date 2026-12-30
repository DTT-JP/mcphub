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
	"regexp"
	"strings"
	"testing"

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

// v0.3.0-Suzume.7: `smcphub update` はコンポーネント名 "smcphub" で Suzume チャンネル
// (/releases 一覧の Pre-Release v*-Suzume.*) を見る ("mcphub" だと安定版の旧
// mcphub を見て永久に更新できなかった)。
func TestSelfUpdateUsesSmcphubComponent(t *testing.T) {
	if selfUpdateComponent != "smcphub" {
		t.Fatalf("selfUpdateComponent = %q, want smcphub", selfUpdateComponent)
	}
	oldCheck := updateCheck
	defer func() { updateCheck = oldCheck }()
	var gotComp, gotCur string
	updateCheck = func(manifestURL, component, currentVersion string, opts ...selfupdate.Options) (*selfupdate.CheckResult, *selfupdate.Manifest, error) {
		gotComp, gotCur = component, currentVersion
		return &selfupdate.CheckResult{CurrentVersion: currentVersion, LatestVersion: "v" + currentVersion, Platform: "linux/amd64", UpdateAvailable: false}, nil, nil
	}
	out, err := captureStdout(t, func() error { return runSelfUpdate([]string{"--check"}) })
	if err != nil {
		t.Fatalf("runSelfUpdate --check: %v", err)
	}
	if gotComp != "smcphub" {
		t.Fatalf("CheckAuto component = %q, want \"smcphub\" (Suzume channel)", gotComp)
	}
	if gotCur != hubVersion {
		t.Fatalf("current version = %q, want %q", gotCur, hubVersion)
	}
	if !strings.Contains(out, "すでに最新版") {
		t.Fatalf("output = %q", out)
	}
}

// httptest で /releases 配列 (Pre-Release -Suzume. + .sig 添付) を模擬し、
// smcphub の資産 (smcphub-linux-amd64 と .sig) が選ばれることを確かめる。
func TestSelfUpdatePicksSuzumePrereleaseFromReleasesArray(t *testing.T) {
	payload := []byte("smcphub-linux-binary-suzume-8")
	sum := sha256.Sum256(payload)
	sumHex := hex.EncodeToString(sum[:])
	sigHex := strings.Repeat("ab", ed25519.SignatureSize)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/DTT-JP/mcphub/releases":
			if got := r.URL.Query().Get("per_page"); got != "30" {
				t.Errorf("per_page = %q, want 30", got)
			}
			assets := []map[string]any{
				{"name": "smcphub-linux-amd64", "browser_download_url": "http://" + r.Host + "/smcphub", "digest": "sha256:" + sumHex},
				{"name": "smcphub-linux-amd64.sig", "browser_download_url": "http://" + r.Host + "/smcphub.sig"},
				{"name": "shubctl-linux-amd64", "browser_download_url": "http://" + r.Host + "/shubctl", "digest": "sha256:" + sumHex},
				{"name": "shubctl-linux-amd64.sig", "browser_download_url": "http://" + r.Host + "/shubctl.sig"},
				{"name": "SHA256SUMS.txt", "browser_download_url": "http://" + r.Host + "/SHA256SUMS.txt"},
			}
			rel := func(tag string, draft bool) map[string]any {
				return map[string]any{"tag_name": tag, "draft": draft, "prerelease": true, "body": "notes " + tag, "assets": assets}
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				rel("v0.3.0-Suzume.10", true), // draft: 無視
				rel("v0.3.0-Suzume.8", false), // これが最新 (Pre-Release)
				rel("v0.3.0-Suzume.7", false), // 旧い Suzume
				{"tag_name": "v0.2.2", "draft": false, "prerelease": false, "assets": assets}, // 旧 mcphub 安定版: 無視
			})
		case "/smcphub.sig", "/shubctl.sig":
			_, _ = w.Write([]byte(sigHex + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	res, m, err := selfupdate.CheckGitHubReleasesURL(srv.URL+"/repos/DTT-JP/mcphub/releases?per_page=30", "smcphub", "0.3.0-Suzume.7",
		selfupdate.Options{AllowLoopback: true, GOOS: "linux", GOARCH: "amd64"})
	if err != nil {
		t.Fatalf("CheckGitHubReleasesURL: %v", err)
	}
	if res.LatestVersion != "v0.3.0-Suzume.8" || !res.UpdateAvailable {
		t.Fatalf("res = %+v, want latest v0.3.0-Suzume.8 with UpdateAvailable", res)
	}
	if res.AssetName != "smcphub-linux-amd64" || res.SHA256 != sumHex || !res.HasSignature {
		t.Fatalf("asset = %q sha=%q sig=%v", res.AssetName, res.SHA256, res.HasSignature)
	}
	if m == nil || m.Assets["linux/amd64"].Sig != sigHex {
		t.Fatalf("manifest = %+v", m)
	}

	// 同じサーバーを runSelfUpdate --check にも使う (更新ありと表示され、適用はしない)。
	oldBase, oldLB := updateAPIBase, updateAllowLoopback
	updateAPIBase, updateAllowLoopback = srv.URL, true
	defer func() { updateAPIBase, updateAllowLoopback = oldBase, oldLB }()
	out, err := captureStdout(t, func() error { return runSelfUpdate([]string{"--check"}) })
	if err != nil {
		t.Fatalf("runSelfUpdate --check: %v", err)
	}
	if !strings.Contains(out, "v0.3.0-Suzume.8") || !strings.Contains(out, "現在: v"+hubVersion) {
		t.Fatalf("output = %q", out)
	}
}

// 非 TTY での適用は --yes を要求し、空入力で黙って中止しない。
func TestSelfUpdateNonInteractiveRequiresYes(t *testing.T) {
	oldCheck, oldApply, oldTTY := updateCheck, updateApply, stdinIsTTY
	defer func() { updateCheck, updateApply, stdinIsTTY = oldCheck, oldApply, oldTTY }()
	applied := false
	updateCheck = func(manifestURL, component, currentVersion string, opts ...selfupdate.Options) (*selfupdate.CheckResult, *selfupdate.Manifest, error) {
		return &selfupdate.CheckResult{CurrentVersion: currentVersion, LatestVersion: "v9.9.9-Suzume.9", UpdateAvailable: true, Platform: "linux/amd64", AssetURL: "https://example.invalid/x"},
			&selfupdate.Manifest{Version: "v9.9.9-Suzume.9"}, nil
	}
	updateApply = func(m *selfupdate.Manifest, currentVersion, expectedPubKeyHex string, opts ...selfupdate.Options) error {
		applied = true
		return nil
	}
	stdinIsTTY = func() bool { return false }
	_, err := captureStdout(t, func() error { return runSelfUpdate(nil) })
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("non-interactive update error = %v, want --yes hint", err)
	}
	if applied {
		t.Fatal("update was applied without --yes in non-interactive mode")
	}
}

// 旧 mcphub.service には絶対に触らない (存在確認と警告だけ)。
func TestLegacyMcphubServiceIsWarnedNotTouched(t *testing.T) {
	if serviceName != "smcphub" || legacyServiceName != "mcphub" {
		t.Fatalf("service names = %q / %q", serviceName, legacyServiceName)
	}
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`"restart", "mcphub"`, `"start", "mcphub"`, `"stop", "mcphub"`,
		`"is-active", "--quiet", "mcphub"`, `"restart", legacyServiceName`,
	} {
		if strings.Contains(string(src), bad) {
			t.Errorf("main.go must never operate on the legacy mcphub service: found %s", bad)
		}
	}
	dir := t.TempDir()
	old := serviceUnitDirs
	serviceUnitDirs = []string{dir}
	defer func() { serviceUnitDirs = old }()
	if serviceUnitExists("mcphub") || serviceUnitExists("smcphub") {
		t.Fatal("empty unit dir reported a unit")
	}
	if err := os.WriteFile(filepath.Join(dir, "mcphub.service"), []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !serviceUnitExists("mcphub") || serviceUnitExists("smcphub") {
		t.Fatal("legacy mcphub.service detection failed")
	}
	if err := os.WriteFile(filepath.Join(dir, "smcphub.service"), []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !serviceUnitExists("smcphub") {
		t.Fatal("smcphub.service detection failed")
	}
}

func TestUsageAndErrorsNameSmcphub(t *testing.T) {
	legacy := regexp.MustCompile(`(^|[^s])mcphub`)
	if u := usageText(); legacy.MatchString(u) || !strings.Contains(u, "使い方: smcphub") {
		t.Errorf("usageText still names mcphub: %q", u)
	}
	e := formatDBOpenError("/etc/smcphub/hub.toml", "/var/lib/smcphub", os.ErrPermission)
	if legacy.MatchString(e) || !strings.Contains(e, "systemctl status smcphub") || !strings.Contains(e, "sudo -u smcphub smcphub") {
		t.Errorf("formatDBOpenError still names mcphub: %q", e)
	}
}
