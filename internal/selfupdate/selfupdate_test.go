package selfupdate

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.1.7", "0.2.0", -1},
		{"v0.2.0", "0.2.0", 0},
		{"0.2.1", "0.2.0", 1},
		{"0.2.0-rc1", "0.2.0", -1},
		{"0.2.0", "0.2.0-rc1", 1},
		{"1.0.0", "0.99.99", 1},
	}
	for _, tc := range cases {
		if got := CompareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestRejectPlainHTTPNonLoopback(t *testing.T) {
	if _, err := FetchManifest("http://example.com/manifest.json", Options{}); err == nil {
		t.Fatal("expected plain HTTP non-loopback URL to be rejected")
	}
	if _, err := FetchManifest("http://127.0.0.1/manifest.json", Options{AllowLoopback: false}); err == nil {
		t.Fatal("expected plain HTTP loopback URL to be rejected when AllowLoopback is false")
	}
}

func TestApplyToPathSuccessAndSHA256Mismatch(t *testing.T) {
	payload := []byte("new-binary-contents-v0.2.1")
	sum := sha256.Sum256(payload)
	sumHex := hex.EncodeToString(sum[:])
	plat := runtime.GOOS + "/" + runtime.GOARCH

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sigHex := hex.EncodeToString(ed25519.Sign(priv, payload))
	pubHex := hex.EncodeToString(pub)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bin":
			_, _ = w.Write(payload)
		case "/manifest.json":
			m := Manifest{
				Version: "0.2.1",
				Notes:   "test release",
				Assets: map[string]Asset{
					plat: {URL: "http://" + r.Host + "/bin", SHA256: sumHex, Sig: sigHex},
				},
			}
			_ = json.NewEncoder(w).Encode(m)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	target := filepath.Join(dir, "tool")
	if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	opts := Options{AllowLoopback: true, ExpectedPubKey: pubHex}
	res, m, err := Check(srv.URL+"/manifest.json", "0.2.0", opts)
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if !res.UpdateAvailable {
		t.Fatal("expected update to be available")
	}

	// Bad SHA-256 must fail and leave target untouched.
	badManifest := *m
	badManifest.Assets = map[string]Asset{
		plat: {URL: m.Assets[plat].URL, SHA256: "0000000000000000000000000000000000000000000000000000000000000000", Sig: sigHex},
	}
	if err := ApplyToPath(&badManifest, target, opts); err == nil {
		t.Fatal("expected sha256 mismatch error")
	}
	got, _ := os.ReadFile(target)
	if string(got) != "old-binary" {
		t.Fatalf("target modified on bad hash: %q", string(got))
	}

	// Valid hash + valid signature replaces atomically and creates .bak.
	if err := ApplyToPath(m, target, opts); err != nil {
		t.Fatalf("ApplyToPath failed: %v", err)
	}
	got, _ = os.ReadFile(target)
	if string(got) != string(payload) {
		t.Fatalf("target content = %q, want %q", string(got), string(payload))
	}
	if runtime.GOOS == "windows" {
		baks, _ := filepath.Glob(target + ".*.bak")
		if len(baks) == 0 {
			t.Fatal("expected Windows .bak backup file")
		}
		bak, err := os.ReadFile(baks[0])
		if err != nil || string(bak) != "old-binary" {
			t.Fatalf("backup mismatch: err=%v bak=%q", err, string(bak))
		}
	}
}

func TestCheckGitHubReleaseAndRedirectGuard(t *testing.T) {
	payload := []byte("agent-windows-v0.2.1-bin")
	sum := sha256.Sum256(payload)
	sumHex := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/release":
			rel := map[string]any{
				"tag_name": "v0.2.1",
				"body":     "release notes",
				"assets": []map[string]any{
					{
						"name":                 "mcphub-agent-windows-amd64.exe",
						"browser_download_url": "http://" + r.Host + "/agent.exe",
						"digest":               "sha256:" + sumHex,
					},
					{
						"name":                 "hubctl-linux-amd64",
						"browser_download_url": "http://" + r.Host + "/hubctl",
					},
					{
						"name":                 "checksums.txt",
						"browser_download_url": "http://" + r.Host + "/checksums.txt",
					},
				},
			}
			_ = json.NewEncoder(w).Encode(rel)
		case "/checksums.txt":
			_, _ = w.Write([]byte(sumHex + "  hubctl-linux-amd64\n"))
		case "/agent.exe", "/hubctl":
			_, _ = w.Write(payload)
		case "/redirect-http":
			http.Redirect(w, r, "http://example.com/evil", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. GitHub native digest field
	optsWin := Options{AllowLoopback: true, GOOS: "windows", GOARCH: "amd64"}
	res, m, err := CheckGitHubReleaseURL(srv.URL+"/release", "mcphub-agent", "v0.2.0", optsWin)
	if err != nil {
		t.Fatalf("CheckGitHubReleaseURL windows failed: %v", err)
	}
	if !res.UpdateAvailable || res.SHA256 != sumHex {
		t.Fatalf("unexpected result: %+v", res)
	}
	target := filepath.Join(t.TempDir(), "mcphub-agent.exe")
	if err := ApplyToPath(m, target, optsWin); err != nil {
		t.Fatalf("ApplyToPath windows failed: %v", err)
	}

	// 2. Fallback to checksums.txt
	optsLin := Options{AllowLoopback: true, GOOS: "linux", GOARCH: "amd64"}
	res2, _, err := CheckGitHubReleaseURL(srv.URL+"/release", "hubctl", "0.2.0", optsLin)
	if err != nil {
		t.Fatalf("CheckGitHubReleaseURL linux failed: %v", err)
	}
	if res2.SHA256 != sumHex {
		t.Fatalf("checksums fallback mismatch: got %q want %q", res2.SHA256, sumHex)
	}

	// 3. Redirect to non-loopback HTTP must be rejected
	if _, err := doGet(srv.URL+"/redirect-http", optsLin, ""); err == nil {
		t.Fatal("expected redirect to plain HTTP non-loopback host to be rejected")
	}
}

// P1-3: Suzume チャンネル (v*-Suzume.* Pre-Release) を Releases 一覧から選び、
// 下書き・Suzume 以外・低い版を無視して一番高い Suzume 版を返す。
func TestCheckGitHubReleasesPicksHighestSuzume(t *testing.T) {
	payload := []byte("sagent-windows-binary")
	sum := sha256.Sum256(payload)
	sumHex := hex.EncodeToString(sum[:])
	sigHex := strings.Repeat("ab", 64)

	var gotPerPage string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases":
			gotPerPage = r.URL.Query().Get("per_page")
			rel := func(tag string, draft, pre bool, withAgent bool) map[string]any {
				assets := []map[string]any{
					{"name": "shubctl.exe", "browser_download_url": "http://" + r.Host + "/shubctl.exe"},
					{"name": "SHA256SUMS.txt", "browser_download_url": "http://" + r.Host + "/SHA256SUMS.txt"},
				}
				if withAgent {
					assets = append(assets,
						map[string]any{"name": "sagent.exe", "browser_download_url": "http://" + r.Host + "/sagent.exe", "digest": "sha256:" + sumHex},
						map[string]any{"name": "sagent.exe.sig", "browser_download_url": "http://" + r.Host + "/sagent.exe.sig"},
						map[string]any{"name": "sagent-setup.exe", "browser_download_url": "http://" + r.Host + "/sagent-setup.exe"},
					)
				}
				return map[string]any{"tag_name": tag, "draft": draft, "prerelease": pre, "body": "notes " + tag, "assets": assets}
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				rel("v0.3.0-Suzume.5", true, true, true),  // draft: ignore
				rel("v0.3.0-Suzume.2", false, true, true), // older Suzume
				rel("v0.3.0-Suzume.3", false, true, true), // expected pick (prerelease allowed)
				rel("v0.3.0-Suzume.10", false, true, true),
				rel("v0.2.9", false, false, true), // stable non-Suzume: ignore
				rel("v0.3.1", false, true, true),  // no -Suzume. marker: ignore
			})
		case "/sagent.exe.sig":
			_, _ = w.Write([]byte(sigHex + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	opts := Options{AllowLoopback: true, GOOS: "windows", GOARCH: "amd64"}
	res, m, err := checkGitHubReleasesURL(srv.URL+"/releases?per_page=30", "sagent", "0.3.0-Suzume.2", opts)
	if err != nil {
		t.Fatalf("checkGitHubReleasesURL: %v", err)
	}
	if gotPerPage != "30" {
		t.Errorf("per_page = %q, want 30", gotPerPage)
	}
	if res.LatestVersion != "v0.3.0-Suzume.10" {
		t.Fatalf("LatestVersion = %q, want v0.3.0-Suzume.10 (numeric pre-release order, draft ignored)", res.LatestVersion)
	}
	if !res.UpdateAvailable {
		t.Error("UpdateAvailable = false, want true")
	}
	if res.AssetName != "sagent.exe" || res.SHA256 != sumHex || !res.HasSignature {
		t.Errorf("asset = %q sha=%q sig=%v", res.AssetName, res.SHA256, res.HasSignature)
	}
	if m == nil || m.Version != "v0.3.0-Suzume.10" || m.Assets["windows/amd64"].SHA256 != sumHex {
		t.Fatalf("manifest = %+v", m)
	}
	if m.Assets["windows/amd64"].Sig != sigHex {
		t.Errorf("sig = %q", m.Assets["windows/amd64"].Sig)
	}

	// 0.3.0-Suzume.10 が最新なら更新なし。
	res2, _, err := checkGitHubReleasesURL(srv.URL+"/releases?per_page=30", "sagent", "0.3.0-Suzume.10", opts)
	if err != nil {
		t.Fatal(err)
	}
	if res2.UpdateAvailable {
		t.Error("same version reported UpdateAvailable")
	}
}

func TestCheckAutoSuzumeChannelRouting(t *testing.T) {
	for _, c := range []string{"sagent", "shubctl", "smcphub", "SAgent"} {
		if !isSuzumeChannelComponent(c) {
			t.Errorf("isSuzumeChannelComponent(%q) = false, want true", c)
		}
	}
	for _, c := range []string{"mcphub", "hubctl", "mcphub-agent", ""} {
		if isSuzumeChannelComponent(c) {
			t.Errorf("isSuzumeChannelComponent(%q) = true, want false (stable channel must stay unchanged)", c)
		}
	}
	if _, _, err := CheckGitHubReleases("bad repo name", "sagent", "0.3.0-Suzume.2"); err == nil {
		t.Error("invalid repo name accepted")
	}
}
