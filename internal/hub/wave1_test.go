package hub

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOwnerDefaultGrantsAndOverrides(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	owner := Principal{ID: adminID(e), Kind: "admin"}

	// 1. 手動grantAdmin無しで Owner が全権限 Allow かつ /api/v1/devices で端末が見える
	if n := countRows(e, "grants", "principal_id='"+owner.ID+"'"); n != len(permissions) {
		t.Fatalf("owner initial grants rows = %d, want %d", n, len(permissions))
	}
	for _, perm := range permissions {
		if got := e.h.Authorize(Access{Permission: perm, DeviceID: d.id}, owner); got != Allow {
			t.Fatalf("owner default %s = %v, want Allow", perm, got)
		}
	}
	items := e.want(200, "GET", "/api/v1/devices", e.admin, "")["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("GET /api/v1/devices without manual grants = %d items, want 1", len(items))
	}

	// 2. UI から全 grant を削除しても Owner はロックアウトされない
	e.reauth()
	e.want(200, "PUT", "/api/admin/principals/"+owner.ID+"/grants", e.admin, `[]`, "If-Match", `"2"`)
	if got := e.h.Authorize(Access{Permission: "device.view", DeviceID: d.id}, owner); got != Allow {
		t.Fatalf("owner after clearing grants = %v, want Allow", got)
	}
	items = e.want(200, "GET", "/api/v1/devices", e.admin, "")["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("GET /api/v1/devices after clearing grants = %d items, want 1", len(items))
	}

	// 3. 明示 deny は優先される
	e.want(200, "PUT", "/api/admin/principals/"+owner.ID+"/grants", e.admin,
		`[{"permission":"screen.view","effect":"deny"}]`, "If-Match", `"3"`)
	if got := e.h.Authorize(Access{Permission: "screen.view", DeviceID: d.id}, owner); got != Deny {
		t.Fatalf("owner explicit deny = %v, want Deny", got)
	}

	// 4. 緊急停止は優先される
	stopOut := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"permission","target":"device.view","reason":"test"}`)
	if got := e.h.Authorize(Access{Permission: "device.view", DeviceID: d.id}, owner); got != Deny {
		t.Fatalf("owner under permission stop = %v, want Deny", got)
	}
	e.want(204, "DELETE", "/api/admin/stops/"+stopOut["id"].(string), e.admin, "")

	// 5. Issue #21: forbidden ヒントに旧文言が残っていない
	if strings.Contains(errForbid.Hint, "オーナーに権限付与") {
		t.Fatalf("stale forbidden hint: %q", errForbid.Hint)
	}
}

func TestOpenBackfillsAdminGrantsIdempotently(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "existing.db")
	h, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`INSERT INTO principals(id,name,kind,created_at) VALUES('own1','owner','admin',0)`); err != nil {
		t.Fatal(err)
	}
	// 既存の明示 deny ルールを残す
	if _, err := h.db.Exec(`INSERT INTO grants(principal_id,permission,effect,device_id,path_prefix,expires_at) VALUES('own1','cmd.admin','deny','','',NULL)`); err != nil {
		t.Fatal(err)
	}
	h.Close()

	h2, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()

	var v int64
	if err := h2.db.QueryRow(`SELECT grants_version FROM principals WHERE id='own1'`).Scan(&v); err != nil || v != 2 {
		t.Fatalf("grants_version after 1st reopen = %d (err %v), want 2", v, err)
	}
	var total int
	if err := h2.db.QueryRow(`SELECT count(*) FROM grants WHERE principal_id='own1'`).Scan(&total); err != nil || total != len(permissions) {
		t.Fatalf("grants count = %d, want %d", total, len(permissions))
	}
	var eff string
	if err := h2.db.QueryRow(`SELECT effect FROM grants WHERE principal_id='own1' AND permission='cmd.admin'`).Scan(&eff); err != nil || eff != "deny" {
		t.Fatalf("existing deny rule was overwritten: %q (err %v)", eff, err)
	}

	// 2回目の ensureAdminGrants で重複挿入・grants_version 加算が起きない
	if err := h2.ensureAdminGrants(); err != nil {
		t.Fatal(err)
	}
	if err := h2.db.QueryRow(`SELECT grants_version FROM principals WHERE id='own1'`).Scan(&v); err != nil || v != 2 {
		t.Fatalf("grants_version after 2nd ensureAdminGrants = %d, want 2", v)
	}
}

func TestLoginRevokesPreviousSessions(t *testing.T) {
	e := newEnv(t)
	first := e.admin
	second := e.login()
	e.admin = second

	var active int
	if err := e.h.db.QueryRow(
		`SELECT count(*) FROM tokens WHERE client_id=? AND type='session' AND revoked_at IS NULL`,
		e.clientID,
	).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatalf("active sessions = %d, want 1", active)
	}
	if first == second {
		t.Fatal("expected a new session token on second login")
	}

	var firstRevoked *int64
	if err := e.h.db.QueryRow(
		`SELECT revoked_at FROM tokens WHERE hash=?`,
		hashToken(first),
	).Scan(&firstRevoked); err != nil {
		t.Fatal(err)
	}
	if firstRevoked == nil {
		t.Fatal("previous session was not revoked")
	}
}

func TestCleanupDeletesExpiredNonOAuthTokens(t *testing.T) {
	e := newEnv(t)
	ownerID := adminID(e)
	now := e.clock.now().Unix()
	past := now - 10
	future := now + 3600

	for _, row := range []struct {
		id, typ string
		exp     any
	}{
		{"exp-sess", "session", past},
		{"exp-ai", "ai", past},
		{"exp-dev", "device", past},
		{"act-sess", "session", future},
		{"nil-dev", "device", nil},
	} {
		if _, err := e.h.db.Exec(
			`INSERT INTO tokens(id,principal_id,hash,type,expires_at,created_at) VALUES(?,?,?,?,?,?)`,
			row.id, ownerID, hashToken("tok-"+row.id), row.typ, row.exp, now-100,
		); err != nil {
			t.Fatal(err)
		}
	}

	e.h.Cleanup()

	for id, wantCount := range map[string]int{
		"exp-sess": 0,
		"exp-ai":   0,
		"exp-dev":  0,
		"act-sess": 1,
		"nil-dev":  1,
	} {
		var n int
		if err := e.h.db.QueryRow(`SELECT count(*) FROM tokens WHERE id=?`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != wantCount {
			t.Errorf("token %s count = %d, want %d", id, n, wantCount)
		}
	}
}

func TestAdminListSessionsExcludesExpired(t *testing.T) {
	e := newEnv(t)
	ownerID := adminID(e)
	now := e.clock.now().Unix()
	if _, err := e.h.db.Exec(
		`INSERT INTO tokens(id,principal_id,hash,type,client_id,expires_at,created_at) VALUES(?,?,?,'session',?,?,?)`,
		"expired-s", ownerID, hashToken("expired-tok"), e.clientID, now-1, now-100,
	); err != nil {
		t.Fatal(err)
	}
	e.clock.add(time.Second)
	e.reauth()
	out := e.want(200, "GET", "/api/admin/sessions", e.admin, "")
	items, _ := out["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("GET /api/admin/sessions returned %d items, want 1: %v", len(items), items)
	}
	for _, it := range items {
		m, _ := it.(map[string]any)
		if m["id"] == "expired-s" {
			t.Fatal("expired session was returned by adminListSessions")
		}
	}
}

func TestJobCommandDetailPersistsAfterDispatch(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	s := &session{Principal: Principal{ID: adminID(e), Name: "owner", Kind: "admin"}, Type: "session"}
	jobID, state, _, ae := e.h.submit(s, d.id, "command", "コマンド実行",
		map[string]any{"command": "echo hello-wave1", "cwd": `C:\Temp`, "elevated": false},
		30, Access{Permission: "cmd.run", DeviceID: d.id})
	if ae != nil || state != "queued" {
		t.Fatalf("submit = (%q, %q, %v)", jobID, state, ae)
	}

	jobs, _ := e.h.dispatch(d.id)
	if len(jobs) != 1 || jobs[0]["id"] != jobID {
		t.Fatalf("expected job %s dispatched, got %v", jobID, jobs)
	}
	if _, err := e.h.db.Exec(`UPDATE jobs SET state='succeeded', exit_code=0, updated_at=? WHERE id=?`, e.h.now().Unix(), jobID); err != nil {
		t.Fatal(err)
	}

	e.reauth()
	got := e.want(200, "GET", "/api/admin/jobs/"+jobID, e.admin, "")
	if got["command"] != "echo hello-wave1" {
		t.Fatalf("command after dispatch = %v, want %q", got["command"], "echo hello-wave1")
	}
	if got["cwd"] != `C:\Temp` {
		t.Fatalf("cwd after dispatch = %v, want %q", got["cwd"], `C:\Temp`)
	}
	var argsRaw string
	if err := e.h.db.QueryRow(`SELECT args FROM jobs WHERE id=?`, jobID).Scan(&argsRaw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(argsRaw, "echo hello-wave1") {
		t.Fatalf("jobs.args still contains command after dispatch: %s", argsRaw)
	}

	// 管理ジョブ一覧・activity・audit にも同じメタが残る
	jlist := e.want(200, "GET", "/api/admin/jobs?device_id="+d.id, e.admin, "")["items"].([]any)
	found := false
	for _, raw := range jlist {
		m, _ := raw.(map[string]any)
		if m["id"] == jobID {
			found = true
			if m["command"] != "echo hello-wave1" {
				t.Fatalf("list command after dispatch = %v", m["command"])
			}
		}
	}
	if !found {
		t.Fatalf("job %s not found in admin jobs list: %v", jobID, jlist)
	}
	var actSummary string
	if err := e.h.db.QueryRow(`SELECT summary FROM activity WHERE ref_type='job' AND ref_id=?`, jobID).Scan(&actSummary); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(actSummary, "コマンド実行") {
		t.Fatalf("activity summary = %q, want command metadata", actSummary)
	}
	if strings.Contains(actSummary, "echo hello-wave1") {
		t.Fatalf("activity summary leaked raw command: %q", actSummary)
	}
	var auditDetail string
	if err := e.h.db.QueryRow(`SELECT detail FROM audit WHERE action='job.command' AND target=?`, jobID).Scan(&auditDetail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(auditDetail, "コマンド実行") {
		t.Fatalf("audit detail = %q, want command metadata", auditDetail)
	}
	if strings.Contains(auditDetail, "echo hello-wave1") {
		t.Fatalf("audit detail leaked raw command: %q", auditDetail)
	}
}

func TestJobDetailRedactsSensitiveText(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	s := &session{Principal: Principal{ID: adminID(e), Name: "owner", Kind: "admin"}, Type: "session"}
	e.reauth()

	// clipboard_set: クリップボード本文が jobs.detail に残らない
	clipSecret := "clipboard-secret-value-123"
	clipID, state, _, ae := e.h.submit(s, d.id, "clipboard_set", "クリップボード設定",
		map[string]any{"text": clipSecret}, 30, Access{Permission: "input.control", DeviceID: d.id})
	if ae != nil || state != "queued" {
		t.Fatalf("clipboard submit = (%q, %q, %v)", clipID, state, ae)
	}
	if jobs, _ := e.h.dispatch(d.id); len(jobs) != 1 {
		t.Fatalf("clipboard dispatch = %v", jobs)
	}
	got := e.want(200, "GET", "/api/admin/jobs/"+clipID, e.admin, "")
	if ad, _ := got["action_detail"].(map[string]any); ad == nil {
		t.Fatalf("clipboard action_detail missing: %v", got["action_detail"])
	} else if txt, _ := ad["text"].(string); strings.Contains(txt, clipSecret) {
		t.Fatalf("clipboard action_detail leaked text: %v", ad)
	}
	var rawDetail string
	if err := e.h.db.QueryRow(`SELECT detail FROM jobs WHERE id=?`, clipID).Scan(&rawDetail); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rawDetail, clipSecret) {
		t.Fatalf("jobs.detail leaked clipboard text: %s", rawDetail)
	}

	// input type_text: 入力文字も jobs.detail / activity に残らない
	typeSecret := "typed-secret-456"
	typeID, _, _, ae := e.h.submit(s, d.id, "input", "画面入力",
		map[string]any{"window_id": "101", "action": "type_text", "text": typeSecret}, 30, Access{Permission: "input.control", DeviceID: d.id})
	if ae != nil {
		t.Fatalf("input submit = %v", ae)
	}
	if jobs, _ := e.h.dispatch(d.id); len(jobs) != 1 {
		t.Fatalf("input dispatch = %v", jobs)
	}
	got2 := e.want(200, "GET", "/api/admin/jobs/"+typeID, e.admin, "")
	if ps, _ := got2["payload_summary"].(string); strings.Contains(ps, typeSecret) || !strings.Contains(ps, "[省略]") {
		t.Fatalf("input payload_summary = %q", ps)
	}
	if err := e.h.db.QueryRow(`SELECT detail FROM jobs WHERE id=?`, typeID).Scan(&rawDetail); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rawDetail, typeSecret) {
		t.Fatalf("jobs.detail leaked typed text: %s", rawDetail)
	}
	var actSummary string
	if err := e.h.db.QueryRow(`SELECT summary FROM activity WHERE ref_type='job' AND ref_id=?`, typeID).Scan(&actSummary); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(actSummary, typeSecret) {
		t.Fatalf("activity leaked typed text: %q", actSummary)
	}
}

func TestScreenLogWindowTitleAndBackfill(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	s := &session{Principal: Principal{ID: adminID(e), Name: "owner", Kind: "admin"}, Type: "session"}

	// 1. screenshot 応答の window_title / app が screen_logs と device_windows に保存される
	e.h.recordScreenshotLog(s, d.id, "5443546", []byte(`{"capture_id":"cap-win","mime_type":"image/png","width":10,"height":10,"window_title":"Notepad","app":"notepad.exe"}`))
	var savedTitle, savedApp string
	if err := e.h.db.QueryRow(`SELECT window_title,app FROM screen_logs WHERE capture_id='cap-win'`).Scan(&savedTitle, &savedApp); err != nil {
		t.Fatal(err)
	}
	if savedTitle != "Notepad" || savedApp != "notepad.exe" {
		t.Fatalf("screen_logs meta = (%q, %q), want (Notepad, notepad.exe)", savedTitle, savedApp)
	}

	// 2. 古い空ログにも読み出し時に device_windows から補完される
	if _, err := e.h.db.Exec(`INSERT INTO screen_logs(id,at,actor_id,actor_kind,device_id,window_id,capture_id,action) VALUES('old-log',?,?,'admin',?,'5443546','cap-old','screenshot')`,
		e.h.now().Unix(), s.ID, d.id); err != nil {
		t.Fatal(err)
	}
	e.reauth()
	out := e.want(200, "GET", "/api/admin/screen/logs?device_id="+d.id, e.admin, "")
	items, _ := out["items"].([]any)
	foundOld := false
	for _, it := range items {
		m, _ := it.(map[string]any)
		if m["id"] == "old-log" {
			foundOld = true
			if m["window_title"] != "Notepad" || m["app"] != "notepad.exe" {
				t.Fatalf("backfilled old-log = (%v, %v)", m["window_title"], m["app"])
			}
			if m["window_label"] != "Notepad（notepad.exe） #5443546" {
				t.Fatalf("window_label = %v", m["window_label"])
			}
		}
	}
	if !foundOld {
		t.Fatalf("old-log not returned in screen-logs: %v", items)
	}

	// 3. 特殊ターゲットの表記ルール
	if got := formatWindowLabel("screen", "", ""); got != "主モニタ全体" {
		t.Fatalf("screen label = %q", got)
	}
	if got := formatWindowLabel("screen:all", "", ""); got != "全モニタ" {
		t.Fatalf("screen:all label = %q", got)
	}
	if got := formatWindowLabel("monitor:2", "", ""); got != "モニタ 2" {
		t.Fatalf("monitor:2 label = %q", got)
	}
	if got := formatWindowLabel("999", "", ""); got != "ウィンドウID 999" {
		t.Fatalf("no-title label = %q", got)
	}
}

func TestApplyWindowLabelToSummary(t *testing.T) {
	for _, c := range []struct{ summary, id, title, app, want string }{
		{"ウィンドウ操作: click (ウィンドウID 101)", "101", "メモ帳", "notepad.exe", "ウィンドウ操作: click (メモ帳（notepad.exe） #101)"},
		{"ウィンドウ操作: click (ウィンドウID 101)", "101", "", "", "ウィンドウ操作: click (ウィンドウID 101)"},
		{"ウィンドウ操作: click (メモ帳（notepad.exe） #101)", "101", "メモ帳", "notepad.exe", "ウィンドウ操作: click (メモ帳（notepad.exe） #101)"},
		{"ウィンドウ操作: click", "101", "", "", "ウィンドウ操作: click (ウィンドウID 101)"},
		{"画面操作: capture", "screen", "", "", "画面操作: capture (主モニタ全体)"},
		{"操作", "monitor:2", "", "", "操作 (モニタ 2)"},
		{"操作 (モニタ 2)", "monitor:2", "", "", "操作 (モニタ 2)"},
	} {
		if got := applyWindowLabelToSummary(c.summary, c.id, c.title, c.app); got != c.want {
			t.Errorf("applyWindowLabelToSummary(%q, %q, %q, %q) = %q, want %q", c.summary, c.id, c.title, c.app, got, c.want)
		}
	}
}

func TestWindowApprovalSummaryAndAsyncMetaBackfill(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	ai := e.principal("win-ai", "ai")
	aiTok := e.token(ai)
	e.grant(ai.ID, `[{"permission":"device.view","effect":"allow"},{"permission":"screen.view","effect":"allow"},{"permission":"input.control","effect":"approve"}]`)
	d.beat()

	// ウィンドウ名をまだ知らない状態: 承認 summary は「ウィンドウID <id>」になる
	inOut := e.want(202, "POST", "/api/v1/devices/"+d.id+"/windows/101/input", aiTok,
		`{"capture_id":"cap-1","action":"click","at":{"x":12,"y":34}}`)
	apprID := inOut["approval_id"].(string)
	jobID := inOut["job_id"].(string)
	e.reauth()
	appr := e.want(200, "GET", "/api/admin/approvals/"+apprID, e.admin, "")
	if sum, _ := appr["summary"].(string); !strings.Contains(sum, "ウィンドウID 101") {
		t.Fatalf("initial approval summary = %q, want placeholder", sum)
	}

	// 承認→実行→エージェントが window_title / app を返す (非同期経路)
	e.want(204, "POST", "/api/admin/approvals/"+apprID, e.admin, `{"decision":"allow"}`)
	if got := d.poll(); len(got) != 1 {
		t.Fatalf("expected 1 dispatched job, got %v", got)
	}
	d.finish(jobID, "succeeded", `{"window_id":"101","window_title":"メモ帳","app":"notepad.exe"}`)

	// 読み出し時に承認 summary・window_title/app が補完される
	appr2 := e.want(200, "GET", "/api/admin/approvals/"+apprID, e.admin, "")
	if appr2["window_title"] != "メモ帳" || appr2["app"] != "notepad.exe" {
		t.Fatalf("approval window meta = (%v, %v)", appr2["window_title"], appr2["app"])
	}
	if sum, _ := appr2["summary"].(string); !strings.Contains(sum, "メモ帳（notepad.exe） #101") {
		t.Fatalf("updated approval summary = %q", sum)
	}

	// jobs.detail へ保存され、管理 API から見える
	jobOut := e.want(200, "GET", "/api/admin/jobs/"+jobID, e.admin, "")
	if jobOut["window_title"] != "メモ帳" || jobOut["app"] != "notepad.exe" || jobOut["window_id"] != "101" {
		t.Fatalf("job window meta = %v / %v / %v", jobOut["window_title"], jobOut["app"], jobOut["window_id"])
	}

	// device_windows と screen_logs も更新される
	var wTitle, wApp string
	if err := e.h.db.QueryRow(`SELECT title,app FROM device_windows WHERE device_id=? AND window_id='101'`, d.id).Scan(&wTitle, &wApp); err != nil {
		t.Fatal(err)
	}
	if wTitle != "メモ帳" || wApp != "notepad.exe" {
		t.Fatalf("device_windows = (%q, %q)", wTitle, wApp)
	}
	var lTitle, lApp string
	if err := e.h.db.QueryRow(`SELECT window_title,app FROM screen_logs WHERE job_id=?`, jobID).Scan(&lTitle, &lApp); err != nil {
		t.Fatal(err)
	}
	if lTitle != "メモ帳" || lApp != "notepad.exe" {
		t.Fatalf("screen_logs = (%q, %q)", lTitle, lApp)
	}

	// 学習後は新しい承認の summary に最初からタイトルが入る
	d.beat()
	inOut2 := e.want(202, "POST", "/api/v1/devices/"+d.id+"/windows/101/input", aiTok,
		`{"capture_id":"cap-2","action":"click","at":{"x":1,"y":2}}`)
	e.reauth()
	appr3 := e.want(200, "GET", "/api/admin/approvals/"+inOut2["approval_id"].(string), e.admin, "")
	if sum, _ := appr3["summary"].(string); !strings.Contains(sum, "メモ帳（notepad.exe） #101") {
		t.Fatalf("learned approval summary = %q", sum)
	}
}
