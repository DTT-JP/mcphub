package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"mcphub/internal/hub"
)

// #34: hubctl approve は小文字・ハイフン・空白・全角英数字を正規化して承認する。
func TestHubctlApproveNormalizesCode(t *testing.T) {
	h, srv, _ := newTestHub(t)
	s := newTestState(t, h, srv.URL)
	if err := s.login(); err != nil {
		t.Fatalf("login: %v", err)
	}

	// 端末側の登録 (POST /api/v1/pairing, kind=device)
	resp, err := http.Post(srv.URL+"/api/v1/pairing", "application/json", strings.NewReader(`{"name":"norm-pc","kind":"device"}`))
	if err != nil {
		t.Fatal(err)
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
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil || p.Code == "" {
		t.Fatalf("pairing response: %v %+v", err, p)
	}
	if !strings.Contains(p.Code, "-") {
		t.Errorf("表示用コードは XXXX-XXXX のはず: %q", p.Code)
	}

	// 小文字・全角・空白・全角ハイフンまじりで承認する。
	normalized, ok := hub.NormalizePairingCode(p.Code)
	if !ok {
		t.Fatalf("NormalizePairingCode(%q) failed", p.Code)
	}
	fw := ""
	for _, r := range normalized {
		switch {
		case r >= 'A' && r <= 'Z':
			fw += string(rune('ａ' + r - 'A'))
		case r >= '0' && r <= '9':
			fw += string(rune('０' + r - '0'))
		}
	}
	fr := []rune(fw)
	messy := " " + string(fr[:4]) + "　－ " + string(fr[4:]) + " "
	if err := cliApprove(s, []string{messy}); err != nil {
		t.Fatalf("cliApprove(%q): %v", messy, err)
	}

	req, _ := http.NewRequest("GET", srv.URL+"/api/v1/pairing/"+p.ID, nil)
	req.Header.Set("X-Poll-Secret", p.Secret)
	pr, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Body.Close()
	var st struct {
		Status string `json:"status"`
		Token  string `json:"token"`
	}
	_ = json.NewDecoder(pr.Body).Decode(&st)
	if st.Status != "approved" || st.Token == "" {
		t.Fatalf("poll = %+v", st)
	}

	// 不正なコードは日本語エラーで、API を呼ばずに拒否する。
	if err := cliApprove(s, []string{"bad-code"}); err == nil || !strings.Contains(err.Error(), "英数字8文字") {
		t.Errorf("不正コードのエラー = %v", err)
	}
	// 存在しないが形式は正しいコードは 404 の日本語エラー。
	if err := cliApprove(s, []string{"ABCD-2345"}); err == nil || !strings.Contains(err.Error(), "見つかりません") {
		t.Errorf("未登録コードのエラー = %v", err)
	}
}

// #34: hubctl pair <URL> <名前> の往復テスト。
// 鍵生成 → POST /api/v1/pairing → XXXX-XXXX の表示 → 承認待ち → 承認後にログイン、まで確認する。
func TestHubctlPairRoundTrip(t *testing.T) {
	h, srv, _ := newTestHub(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	origCached, origStdin, origStdout := cached, os.Stdin, os.Stdout
	origInterval := pairPollInterval
	pairPollInterval = 20 * time.Millisecond
	cached = nil
	t.Cleanup(func() {
		cached, os.Stdin, os.Stdout, pairPollInterval = origCached, origStdin, origStdout, origInterval
	})

	// PIN 入力 (2回) をパイプから読む。
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inW.WriteString("123456\n123456\n"); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()
	os.Stdin = inR
	stdin = bufio.NewReader(os.Stdin)
	defer inR.Close()

	// 表示されたコードを標準出力のパイプから読む。
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = outW
	defer outR.Close()

	done := make(chan error, 1)
	go func() {
		err := runPair(srv.URL, "pair-test", false)
		_ = outW.Close()
		done <- err
	}()

	codeRe := regexp.MustCompile(`[A-Z0-9]{4}-[A-Z0-9]{4}`)
	var code string
	var captured strings.Builder
	scan := bufio.NewScanner(outR)
	for scan.Scan() {
		line := scan.Text()
		captured.WriteString(line + "\n")
		if m := codeRe.FindString(line); m != "" && code == "" {
			code = m
			// 端末に表示されたコードを、1台目なのでサーバー側 (mcphub pair 相当) で承認する。
			res, pe := h.ApprovePairingCode(code, "")
			if pe != nil {
				t.Errorf("ApprovePairingCode(%s): %+v", code, pe)
			}
			if !res.OwnerCreated {
				t.Errorf("1台目の承認で Owner が作られていない: %+v", res)
			}
		}
		if strings.Contains(line, "ログインしました") {
			break
		}
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runPair: %v\n表示:\n%s", err, captured.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("runPair が終わらない。表示:\n%s", captured.String())
	}
	if code == "" {
		t.Fatalf("XXXX-XXXX のコードが表示されていない:\n%s", captured.String())
	}
	if !strings.Contains(captured.String(), "登録しました: pair-test") {
		t.Errorf("登録成功の表示がない:\n%s", captured.String())
	}

	// client.json が保存され、承認後のログインでトークンが取れている。
	b, err := os.ReadFile(file())
	if err != nil {
		t.Fatalf("client.json が保存されていない: %v", err)
	}
	st := &state{}
	if err := json.Unmarshal(b, st); err != nil {
		t.Fatal(err)
	}
	if st.ClientID == "" || st.Token == "" {
		t.Fatalf("client_id / token が空: %+v", st)
	}
	// 取得したトークンで実際に管理 API を読める (Owner に紐づいていることの確認)。
	st.pinFunc = func() (string, error) { return "123456", nil }
	if code, body, _, err := st.callFull("GET", "/api/admin/clients", nil, nil); err != nil || code != 200 {
		t.Fatalf("承認後ログインのトークンで GET /api/admin/clients = %d %s %v", code, body, err)
	}
}

// #34: help の登録手順が新フロー (英数字 8 文字コード / 1台目はサーバーで mcphub pair) になっている。
func TestHelpTextPairingFlow(t *testing.T) {
	h := helpText()
	for _, want := range []string{
		"shubctl pair <URL> <名前>",
		"XXXX-XXXX",
		"smcphub pair XXXX-XXXX",
		"shubctl approve",
		"非推奨",
		"owner",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("ヘルプに %q がない", want)
		}
	}
	if strings.Contains(h, "shubctl register <URL> <コード> <名前>") {
		t.Error("ヘルプに旧 bootstrap 方式の register <URL> <コード> <名前> が残っている")
	}
}
