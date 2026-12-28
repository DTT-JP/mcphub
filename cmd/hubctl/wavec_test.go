package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// ---- Issue #40: 引数の振り分け ----

func TestParseRouteWaveCCommands(t *testing.T) {
	cases := []struct {
		args []string
		cmd  string
		rest []string
	}{
		{[]string{"service", "restart"}, "service", []string{"restart"}},
		{[]string{"logs", "--kind", "command"}, "logs", []string{"--kind", "command"}},
		{[]string{"log", "audit:1"}, "log", []string{"audit:1"}},
		{[]string{"calls"}, "calls", nil},
		{[]string{"call", "create", "ai1"}, "call", []string{"create", "ai1"}},
		{[]string{"call", "c1", "claim"}, "call", []string{"c1", "claim"}},
		{[]string{"files"}, "files", nil},
		{[]string{"files", "stats"}, "files", []string{"stats"}},
		{[]string{"files", "get", "f1"}, "files", []string{"get", "f1"}},
		{[]string{"files", "rm", "f1"}, "files", []string{"rm", "f1"}},
		{[]string{"settings"}, "settings", nil},
		{[]string{"setting", "job_queue_expire_sec", "300"}, "setting", []string{"job_queue_expire_sec", "300"}},
		{[]string{"jobs"}, "jobs", nil},
		{[]string{"job", "j1"}, "job", []string{"j1"}},
		{[]string{"ai-tasks"}, "ai-tasks", nil},
		{[]string{"ai-task", "t1"}, "ai-task", []string{"t1"}},
		{[]string{"sessions"}, "sessions", nil},
		{[]string{"oauth", "requests"}, "oauth", []string{"requests"}},
		{[]string{"board", "threads"}, "board", []string{"threads"}},
		{[]string{"board", "thread", "t1"}, "board", []string{"thread", "t1"}},
		{[]string{"board", "new", "題"}, "board", []string{"new", "題"}},
		{[]string{"board", "post", "t1", "--body", "本文"}, "board", []string{"post", "t1", "--body", "本文"}},
		{[]string{"board", "pin", "t1"}, "board", []string{"pin", "t1"}},
		{[]string{"board", "lock", "t1"}, "board", []string{"lock", "t1"}},
		{[]string{"board", "delete", "t1"}, "board", []string{"delete", "t1"}},
		{[]string{"guide", "proposals"}, "guide", []string{"proposals"}},
		{[]string{"guide", "proposal", "p1"}, "guide", []string{"proposal", "p1"}},
		{[]string{"guide", "approve", "p1"}, "guide", []string{"approve", "p1"}},
		{[]string{"guide", "reject", "p1"}, "guide", []string{"reject", "p1"}},
	}
	for _, c := range cases {
		r, err := parseRoute(c.args)
		if err != nil {
			t.Fatalf("parseRoute(%v) エラー: %v", c.args, err)
		}
		if r.cmd != c.cmd || len(r.args) != len(c.rest) {
			t.Errorf("parseRoute(%v) = %q %v, want %q %v", c.args, r.cmd, r.args, c.cmd, c.rest)
			continue
		}
		for i := range c.rest {
			if r.args[i] != c.rest[i] {
				t.Errorf("parseRoute(%v).args[%d] = %q, want %q", c.args, i, r.args[i], c.rest[i])
			}
		}
	}
}

// ---- Issue #40: 新 CLI の結合テスト (本物の Hub に対して) ----

func TestCLIWaveCIntegration(t *testing.T) {
	h, srv, _ := newTestHub(t)
	s := newTestState(t, h, srv.URL)
	if err := s.login(); err != nil {
		t.Fatalf("login: %v", err)
	}

	// 設定: 一覧・詳細・変更・エラー
	if err := cliSettings(s, nil); err != nil {
		t.Fatalf("cliSettings: %v", err)
	}
	if err := cliSetting(s, []string{"job_queue_expire_sec"}); err != nil {
		t.Fatalf("cliSetting detail: %v", err)
	}
	if err := cliSetting(s, []string{"job_queue_expire_sec", "301"}); err != nil {
		t.Fatalf("cliSetting change: %v", err)
	}
	metas, _, err := s.getSettingsMap()
	if err != nil || metas["job_queue_expire_sec"].Value != 301 {
		t.Fatalf("setting が変わっていない: %v %v", metas["job_queue_expire_sec"], err)
	}
	if err := cliSetting(s, []string{"job_queue_expire_sec", "abc"}); err == nil || !strings.Contains(err.Error(), "整数") {
		t.Errorf("非整数のエラー = %v", err)
	}
	if err := cliSetting(s, []string{"job_queue_expire_sec", "999999999"}); err == nil || !strings.Contains(err.Error(), "範囲") {
		t.Errorf("範囲外のエラー = %v", err)
	}
	if err := cliSetting(s, []string{"no_such_key_xyz"}); err == nil || !strings.Contains(err.Error(), "見つかりません") {
		t.Errorf("不明キーのエラー = %v", err)
	}

	// AI を1つ作る
	aiRaw, _, err := s.api("POST", "/api/admin/principals", map[string]string{"name": "wavec-ai", "kind": "ai"})
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	var ai struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(aiRaw, &ai)

	// 共有ファイル: アップロード → files / stats / get / rm
	data := []byte("hello wavec")
	sum := sha256.Sum256(data)
	upBody, _ := json.Marshal(map[string]any{"name": "wavec.txt", "size": len(data), "sha256": hex.EncodeToString(sum[:])})
	code, ub, _, err := s.callFull("POST", "/api/v1/uploads", upBody, nil)
	if err != nil || code != 201 {
		t.Fatalf("start upload: %d %s %v", code, ub, err)
	}
	var up struct {
		UploadID string `json:"upload_id"`
	}
	_ = json.Unmarshal(ub, &up)
	if code, body, _, err := s.callFull("PUT", "/api/v1/uploads/"+up.UploadID+"/parts/1", data, nil); err != nil || code != 204 {
		t.Fatalf("put part: %d %s %v", code, body, err)
	}
	if code, body, _, err := s.callFull("POST", "/api/v1/uploads/"+up.UploadID+"/complete", []byte(`{"sha256":"`+hex.EncodeToString(sum[:])+`"}`), nil); err != nil || code != 201 {
		t.Fatalf("complete: %d %s %v", code, body, err)
	}
	if err := cliFiles(s, nil); err != nil {
		t.Fatalf("cliFiles list: %v", err)
	}
	if err := cliFiles(s, []string{"stats"}); err != nil {
		t.Fatalf("cliFiles stats: %v", err)
	}
	// 一覧からファイル ID を取る
	fl, _, err := s.api("GET", "/api/admin/files", nil)
	if err != nil {
		t.Fatal(err)
	}
	var filesOut struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	_ = json.Unmarshal(fl, &filesOut)
	if len(filesOut.Items) != 1 {
		t.Fatalf("files = %s", fl)
	}
	fid := filesOut.Items[0].ID
	outPath := t.TempDir() + "/got.txt"
	if err := cliFiles(s, []string{"get", fid, "-o", outPath}); err != nil {
		t.Fatalf("cliFiles get: %v", err)
	}
	if err := cliFiles(s, []string{"rm", fid}); err != nil {
		t.Fatalf("cliFiles rm: %v", err)
	}
	if err := cliFiles(s, []string{"get", "nope"}); err == nil || !strings.Contains(err.Error(), "見つかりません") {
		t.Errorf("files get 不在 = %v", err)
	}

	// メール: 送信 → list(sent) → get
	ps, _ := s.listPrincipals()
	ownerID := ""
	for _, p := range ps {
		if p.Kind == "admin" {
			ownerID = p.ID
		}
	}
	if err := cliMailSend(s, []string{"--to", "wavec-ai", "--subject", "wavec-subject", "--body", "hello body"}, false); err != nil {
		t.Fatalf("cliMailSend: %v", err)
	}
	if err := cliMail(s, []string{"list", "--box", "sent"}); err != nil {
		t.Fatalf("cliMail list: %v", err)
	}
	ml, _, _ := s.api("GET", "/api/admin/mail?box=sent", nil)
	var mailOut struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	_ = json.Unmarshal(ml, &mailOut)
	if len(mailOut.Items) != 1 {
		t.Fatalf("mail sent = %s", ml)
	}
	if err := cliMail(s, []string{"get", mailOut.Items[0].ID}); err != nil {
		t.Fatalf("cliMail get: %v", err)
	}

	// 呼び出し: 作成 (要 call.create) → 一覧 → 取消
	if grs, etag, err := s.listGrants(ownerID); err == nil {
		grs = append(grs, Grant{Permission: "call.create", Effect: "allow"})
		if _, _, err := s.putGrants(ownerID, etag, grs); err != nil {
			t.Fatalf("grant call.create: %v", err)
		}
	}
	if err := cliCall(s, []string{"create", "wavec-ai", "--kind", "task", "--detail-ref", "wavec"}); err != nil {
		t.Fatalf("cliCall create: %v", err)
	}
	if err := cliCalls(s, nil); err != nil {
		t.Fatalf("cliCalls: %v", err)
	}
	calls, _, _ := s.adminCalls("?limit=10")
	if len(calls) != 1 {
		t.Fatalf("calls = %v", calls)
	}
	if err := cliCall(s, []string{strField(calls[0], "id"), "cancel"}); err != nil {
		t.Fatalf("cliCall cancel: %v", err)
	}
	if err := cliCall(s, []string{"nope", "claim"}); err == nil || !strings.Contains(err.Error(), "見つかりません") {
		t.Errorf("call 不在 = %v", err)
	}

	// 掲示板: new → threads → thread → post → pin → lock → delete
	if err := cliBoard(s, []string{"new", "WaveC スレッド", "--body", "最初の投稿"}); err != nil {
		t.Fatalf("board new: %v", err)
	}
	if err := cliBoard(s, []string{"threads"}); err != nil {
		t.Fatalf("board threads: %v", err)
	}
	bt, _, _ := s.api("GET", "/api/v1/board/threads", nil)
	var thOut struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	_ = json.Unmarshal(bt, &thOut)
	if len(thOut.Items) != 1 {
		t.Fatalf("threads = %s", bt)
	}
	tid := thOut.Items[0].ID
	if err := cliBoard(s, []string{"thread", tid}); err != nil {
		t.Fatalf("board thread: %v", err)
	}
	if err := cliBoard(s, []string{"post", tid, "--body", "返信です"}); err != nil {
		t.Fatalf("board post: %v", err)
	}
	if err := cliBoard(s, []string{"pin", tid}); err != nil {
		t.Fatalf("board pin: %v", err)
	}
	if err := cliBoard(s, []string{"pin", tid, "off"}); err != nil {
		t.Fatalf("board pin off: %v", err)
	}
	if err := cliBoard(s, []string{"lock", tid, "on"}); err != nil {
		t.Fatalf("board lock: %v", err)
	}
	if err := cliBoard(s, []string{"delete", tid}); err != nil {
		t.Fatalf("board delete: %v", err)
	}

	// ガイド・提案
	if err := cliGuides(s, nil); err != nil {
		t.Fatalf("cliGuides: %v", err)
	}
	if err := cliGuide(s, []string{"call_rules"}); err != nil {
		t.Fatalf("cliGuide: %v", err)
	}
	if err := cliGuide(s, []string{"proposals"}); err != nil {
		t.Fatalf("guide proposals: %v", err)
	}
	if err := cliGuide(s, []string{"approve", "no-such-proposal"}); err == nil || !strings.Contains(err.Error(), "見つかりません") {
		t.Errorf("guide approve 不在 = %v", err)
	}

	// ログ: logs と log (audit:<seq>)
	if err := cliLogs(s, []string{"--limit", "10"}); err != nil {
		t.Fatalf("cliLogs: %v", err)
	}
	if err := cliLogs(s, []string{"--kind", "mail"}); err != nil {
		t.Fatalf("cliLogs mail: %v", err)
	}
	if err := cliLog(s, []string{"audit:1"}); err != nil {
		t.Fatalf("cliLog audit:1: %v", err)
	}
	if err := cliLog(s, []string{"missing-log-id"}); err == nil || !strings.Contains(err.Error(), "見つかりません") {
		t.Errorf("cliLog 不在 = %v", err)
	}

	// ジョブ・AI タスク
	if err := cliJobs(s, nil); err != nil {
		t.Fatalf("cliJobs: %v", err)
	}
	if err := cliJob(s, []string{"nope"}); err == nil || !strings.Contains(err.Error(), "見つかりません") {
		t.Errorf("cliJob 不在 = %v", err)
	}
	if err := cliAITasks(s, nil); err != nil {
		t.Fatalf("cliAITasks: %v", err)
	}
	if err := cliAITask(s, []string{"nope"}); err == nil || !strings.Contains(err.Error(), "見つかりません") {
		t.Errorf("cliAITask 不在 = %v", err)
	}

	// セッション・OAuth
	if err := cliSessions(s, nil); err != nil {
		t.Fatalf("cliSessions: %v", err)
	}
	if err := cliOAuth(s, []string{"requests"}); err != nil {
		t.Fatalf("oauth requests: %v", err)
	}
	if err := cliOAuth(s, []string{"approve", "nope"}); err == nil || !strings.Contains(err.Error(), "見つかりません") {
		t.Errorf("oauth approve 不在 = %v", err)
	}
	if err := cliOAuth(s, []string{"clients"}); err != nil {
		t.Fatalf("oauth clients: %v", err)
	}

	// 生ログ (logs) に recordCommandLog が出ることの CLI 側確認は hub のテストで実施済み
	_ = base64.StdEncoding
}

// ---- Issue #40: service restart ----

func TestCLIServiceRestart(t *testing.T) {
	origGOOS, origRoot, origRun, origWhich := serviceGOOS, serviceIsRoot, serviceRun, serviceWhich
	t.Cleanup(func() {
		serviceGOOS, serviceIsRoot, serviceRun, serviceWhich = origGOOS, origRoot, origRun, origWhich
	})
	serviceGOOS = func() string { return "linux" }
	serviceWhich = func(file string) (string, error) { return "/bin/" + file, nil }
	calls := []string{}
	serviceRun = func(name string, args ...string) error {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return nil
	}
	serviceIsRoot = func() bool { return false }
	if err := cliService([]string{"restart"}); err == nil || !strings.Contains(err.Error(), "sudo") {
		t.Errorf("非 root のエラー = %v", err)
	}
	serviceIsRoot = func() bool { return true }
	calls = nil
	if err := cliService([]string{"restart"}); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if len(calls) != 2 || calls[0] != "systemctl restart mcphub" || !strings.Contains(calls[1], "is-active") {
		t.Errorf("systemctl 呼び出し = %v", calls)
	}
	if err := cliService([]string{"status"}); err != nil {
		t.Errorf("status: %v", err)
	}
	// 失敗時は次の一手を出す
	serviceRun = func(name string, args ...string) error { return errors.New("failed") }
	if err := cliService([]string{"restart"}); err == nil || !strings.Contains(err.Error(), "journalctl") {
		t.Errorf("失敗時のエラー = %v", err)
	}
	serviceGOOS = func() string { return "windows" }
	if err := cliService([]string{"restart"}); err == nil || !strings.Contains(err.Error(), "Restart-Service") {
		t.Errorf("Windows のエラー = %v", err)
	}
	if err := cliService([]string{"bogus"}); err == nil {
		t.Error("不明なサブコマンドはエラーのはず")
	}
}

// ---- Issue #40: TUI 14 タブ ----

func TestTUIWaveCFourteenTabs(t *testing.T) {
	want := []string{"概要", "PC", "操作", "AI", "メール", "呼び出し", "掲示板", "共有ファイル", "権限", "承認待ち", "緊急停止", "監査ログ", "ブリーフィング・ガイド", "設定・端末・セッション"}
	if int(numScreens) != 14 || len(want) != 14 {
		t.Fatalf("numScreens = %d", numScreens)
	}
	for i, w := range want {
		if screenNames[i] != w {
			t.Errorf("screenNames[%d] = %q, want %q", i, screenNames[i], w)
		}
	}
	m := newTestModel()
	// Tab で 14 画面を一巡して戻る
	for i := 1; i <= 14; i++ {
		press(m, "tab")
		if m.scr != screenID(i%14) {
			t.Fatalf("Tab %d 回目の画面 = %v, want %v", i, m.scr, screenID(i%14))
		}
		m.loading = false
	}
	// ヘッダーに Hub vX / hubctl vY
	m.meta = &HubMeta{Version: "0.2.2", MinHubctlVersion: "0.2.0"}
	m.status = "ok"
	v := m.View()
	if !strings.Contains(v, "Hub v0.2.2 / hubctl v"+Version) {
		t.Errorf("ヘッダーに版がない: %q", strings.SplitN(v, "\n", 2)[0])
	}
	// 全画面のヘルプが空でない
	for s := screenID(0); s < numScreens; s++ {
		if screenHelp(s) == "" {
			t.Errorf("画面 %v のヘルプがない", s)
		}
		m.scr = s
		if g := m.guideText(); g == "" {
			t.Errorf("画面 %v のガイド行がない", s)
		}
		if m.View() == "" {
			t.Errorf("画面 %v の表示が空", s)
		}
	}
}

func TestTUIWaveCOpsTab(t *testing.T) {
	m := newTestModel()
	m.scr = scrOps
	m.ops = []logRow{{
		ID: "oprow1", Seq: 5, At: "2026-12-29T01:00:00Z", Source: "op", Kind: "command",
		Summary: "echo hello", ActorName: "ai-1", DeviceName: "win", WindowID: "101",
		WindowTitle: "Notepad", WindowLabel: "Notepad（notepad.exe） #101", Allowed: true,
		Detail: map[string]any{"command": "echo hello", "cwd": "C:/work", "elevated": true, "exit_code": float64(0), "job_state": "succeeded"},
		JobID:  "job-1",
	}}
	m.clampCursors()
	v := m.View()
	if !strings.Contains(v, "echo hello") || !strings.Contains(v, "Notepad") {
		t.Errorf("操作タブの表示: %s", v)
	}
	press(m, "enter")
	if m.detail == nil {
		t.Fatal("Enter で詳細が開かない")
	}
	dv := m.View()
	for _, want := range []string{"コマンド全文: echo hello", "cwd: C:/work", "管理者実行: はい", "終了コード: 0"} {
		if !strings.Contains(dv, want) {
			t.Errorf("詳細に %q がない: %s", want, dv)
		}
	}
	// 詳細オーバーレイは Esc で閉じる
	press(m, "esc")
	if m.detail != nil {
		t.Error("Esc で詳細が閉じない")
	}
}

func TestTUIWaveCNewTabKeysAndViews(t *testing.T) {
	m := newTestModel()
	m.width, m.height = 110, 30

	// メール: 表示・b でフォルダ切替・Enter で詳細コマンド
	m.scr = scrMail
	m.mails = []mailRow{{ID: "m-1", CreatedAt: "2026-12-29T01:00:00Z", FromName: "boss", Subject: "議題", ReadByOwner: false}}
	if v := m.View(); !strings.Contains(v, "議題") || !strings.Contains(v, "受信箱") {
		t.Errorf("メール画面: %s", v)
	}
	if cmd := press(m, "b"); cmd == nil || m.mailBox != "sent" || !m.loading {
		t.Errorf("b でフォルダ切替: cmd=%v box=%q loading=%v", cmd, m.mailBox, m.loading)
	}
	m.loading = false
	if cmd := press(m, "enter"); cmd == nil {
		t.Error("Enter で本文取得コマンドが返らない")
	}
	m.loading = false
	lines := mailDetailLines(map[string]any{"subject": "議題", "from_name": "boss", "body": "一行目\n二行目", "created_at": "2026-12-29T01:00:00Z"})
	if !strings.Contains(strings.Join(lines, "\n"), "二行目") {
		t.Errorf("mailDetailLines = %v", lines)
	}

	// 呼び出し: 表示・Enter・x 確認
	m.scr = scrCalls
	m.calls = []map[string]any{{"id": "call-1", "state": "pending", "urgency": "high", "kind": "task", "creator_name": "owner", "target_name": "ai", "detail_ref": "wavec"}}
	m.clampCursors()
	if v := m.View(); !strings.Contains(v, "call-1") || !strings.Contains(v, "高") && !strings.Contains(v, "high") {
		t.Errorf("呼び出し画面: %s", v)
	}
	press(m, "enter")
	if m.detail == nil || !strings.Contains(strings.Join(m.detail.lines, "\n"), "call-1") {
		t.Fatalf("呼び出し詳細: %+v", m.detail)
	}
	press(m, "esc")
	press(m, "x")
	if m.confirm == nil || m.confirm.action != "call.cancel" || m.confirm.id != "call-1" {
		t.Errorf("x で取消確認が出ない: %+v", m.confirm)
	}
	m.confirm = nil

	// 掲示板: 表示・Enter コマンド
	m.scr = scrBoard
	m.threads = []map[string]any{{"id": "th-1", "title": "スレッド題", "pinned": true, "locked": false, "post_count": float64(2), "creator_name": "owner", "updated_at": "2026-12-29T01:00:00Z"}}
	m.clampCursors()
	if v := m.View(); !strings.Contains(v, "スレッド題") || !strings.Contains(v, "固定") {
		t.Errorf("掲示板画面: %s", v)
	}
	if cmd := press(m, "enter"); cmd == nil {
		t.Error("掲示板 Enter で取得コマンドが返らない")
	}
	m.loading = false

	// 共有ファイル: 表示・s で容量詳細
	m.scr = scrFiles
	m.files = []map[string]any{{"id": "f-1", "name": "a.txt", "size": float64(2048), "version": float64(1), "is_latest": true, "owner_id": "o1", "created_at": "2026-12-29T01:00:00Z"}}
	m.fileStats = map[string]any{"used_bytes": float64(2048), "limit_bytes": float64(1024 * 1024), "free_bytes": float64(1024*1024 - 2048), "file_count": float64(1), "version_count": float64(1)}
	m.clampCursors()
	if v := m.View(); !strings.Contains(v, "a.txt") || !strings.Contains(v, "使用") {
		t.Errorf("共有ファイル画面: %s", v)
	}
	press(m, "s")
	if m.detail == nil || !strings.Contains(strings.Join(m.detail.lines, "\n"), "使用:") {
		t.Errorf("s で容量詳細が出ない: %+v", m.detail)
	}
	m.detail = nil

	// ガイド・ブリーフィング
	m.scr = scrGuides
	m.briefing = map[string]any{"unread_mail": float64(2), "unread_calls": float64(1), "unread_threads": float64(3), "active_stops": []any{}, "devices": []any{map[string]any{}}, "hub_version": "0.2.2"}
	m.guides = []map[string]any{{"id": "call_rules", "title": "呼び出しルール", "summary": "まとめ"}}
	m.pendingProposals = 1
	m.clampCursors()
	if v := m.View(); !strings.Contains(v, "ブリーフィング") || !strings.Contains(v, "呼び出しルール") || !strings.Contains(v, "変更提案 1 件") {
		t.Errorf("ガイド画面: %s", v)
	}
	if cmd := press(m, "enter"); cmd == nil {
		t.Error("ガイド Enter で取得コマンドが返らない")
	}
	m.loading = false
	if cmd := press(m, "p"); cmd == nil {
		t.Error("p で提案一覧コマンドが返らない")
	}
	m.loading = false

	// 設定・端末・セッション: v 切替・各サブ画面・x 確認
	m.scr = scrSettings
	m.settings = map[string]settingMeta{"job_queue_expire_sec": {Key: "job_queue_expire_sec", Value: 300, Default: 300, Min: 10, Max: 3600, Title: "ジョブの待ち期限", Description: "説明", Unit: "sec", Category: "jobs"}}
	m.settingKeys = []string{"job_queue_expire_sec"}
	m.sessions = []map[string]any{{"id": "sess-1", "principal_id": "id-admin", "label": "t", "client_id": "client-1", "created_at": "2026-12-29T01:00:00Z"}}
	m.clampCursors()
	if v := m.View(); !strings.Contains(v, "ジョブの待ち期限") || !strings.Contains(v, "300") {
		t.Errorf("設定画面: %s", v)
	}
	press(m, "enter")
	if m.detail == nil || !strings.Contains(strings.Join(m.detail.lines, "\n"), "説明") {
		t.Errorf("設定 Enter で説明が出ない: %+v", m.detail)
	}
	m.detail = nil
	if cmd := press(m, "v"); cmd == nil || m.settingsView != 1 {
		t.Errorf("v で端末へ切替: cmd=%v view=%d", cmd, m.settingsView)
	}
	m.loading = false
	m.clampCursors()
	if v := m.View(); !strings.Contains(v, "old-pc") {
		t.Errorf("端末画面: %s", v)
	}
	press(m, "x")
	if m.confirm == nil || m.confirm.action != "client.delete" {
		t.Errorf("端末の x 確認: %+v", m.confirm)
	}
	m.confirm = nil
	if cmd := press(m, "v"); cmd == nil || m.settingsView != 2 {
		t.Errorf("v でセッションへ切替: cmd=%v view=%d", cmd, m.settingsView)
	}
	m.loading = false
	m.clampCursors()
	if v := m.View(); !strings.Contains(v, "sess-1") {
		t.Errorf("セッション画面: %s", v)
	}
	press(m, "x")
	if m.confirm == nil || m.confirm.action != "session.delete" || m.confirm.id != "sess-1" {
		t.Errorf("セッションの x 確認: %+v", m.confirm)
	}
}

func TestTUIWaveCAutoRefreshAndScreenHelp(t *testing.T) {
	m := newTestModel()
	m.scr = scrStatus
	// tick で再読み込み (loading が立つ) と次 tick のコマンドが返る
	_, cmd := m.Update(tickMsg(time.Now()))
	if cmd == nil || !m.loading {
		t.Errorf("tick で更新されない: cmd=%v loading=%v", cmd, m.loading)
	}
	m.loading = false
	// 詳細オーバーレイ中は更新を遅らせる
	m.detail = &detailState{title: "t", lines: []string{"a", "b"}}
	_, cmd = m.Update(tickMsg(time.Now()))
	if cmd == nil || m.loading {
		t.Errorf("オーバーレイ中に reload した: cmd=%v loading=%v", cmd, m.loading)
	}
	// ? ヘルプは画面別の説明を先頭に出す
	m.detail = nil
	m.scr = scrMail
	press(m, "?")
	if !m.helpOpen {
		t.Fatal("? でヘルプが開かない")
	}
	hv := m.View()
	if !strings.Contains(hv, "いまの画面: メール") || !strings.Contains(hv, "b でフォルダ切替") {
		t.Errorf("画面別ヘルプが出ていない: %s", hv)
	}
	// helpMaxScroll が画面別ヘルプの長さに追従する (落ちなければよい)
	if m.helpMaxScroll() < 0 {
		t.Error("helpMaxScroll が負")
	}
}

// 詳細オーバーレイのスクロール
func TestTUIWaveCDetailScroll(t *testing.T) {
	m := newTestModel()
	m.detail = &detailState{title: "x", lines: []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15", "16", "17", "18", "19", "20", "21", "22", "23", "24", "25", "26", "27", "28", "29", "30"}, scroll: 0}
	m.height = 12
	press(m, "down")
	if m.detail.scroll != 1 {
		t.Errorf("scroll = %d", m.detail.scroll)
	}
	press(m, "pgdown")
	if m.detail.scroll <= 1 {
		t.Errorf("pgdown で進まない: %d", m.detail.scroll)
	}
	press(m, "up")
	press(m, "pgup")
	if m.detail.scroll != 0 {
		t.Errorf("pgup で戻らない: %d", m.detail.scroll)
	}
	_ = tea.KeyMsg{}
}
