package hub

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func readDirNames(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names, nil
}

func adminID(e *env) string {
	var id string
	e.h.db.QueryRow(`SELECT id FROM principals WHERE kind='admin'`).Scan(&id)
	return id
}

func grantAdmin(e *env, perms ...string) {
	id := adminID(e)
	for _, p := range perms {
		e.h.db.Exec(`INSERT INTO grants(principal_id,permission,effect) VALUES(?,?,'allow')`, id, p)
	}
}

func countRows(e *env, table, where string) int {
	var n int
	e.h.db.QueryRow(`SELECT count(*) FROM ` + table + ` WHERE ` + where).Scan(&n)
	return n
}

// ---- H1: challenge batching ----

func TestV021ChallengeBatch(t *testing.T) {
	e := newEnv(t)
	body := `{"client_id":"` + e.clientID + `","count":3}`
	code, out := e.send("POST", "/api/v1/auth/challenge", "", body)
	if code != 200 {
		t.Fatalf("challenge batch = %d %v", code, out)
	}
	first, _ := out["challenge"].(string)
	list, _ := out["challenges"].([]any)
	if first == "" || len(list) != 3 || list[0] != first {
		t.Fatalf("unexpected batch response: %v", out)
	}
	seen := map[string]bool{}
	chs := make([]string, 0, len(list))
	for _, x := range list {
		ch := x.(string)
		if ch == "" || seen[ch] {
			t.Fatalf("challenge not independent: %v", list)
		}
		seen[ch] = true
		chs = append(chs, ch)
	}
	loginBody := `{"client_id":"` + e.clientID + `"}`
	try := func(ch string) int {
		h := sign(ch, "POST", "/api/v1/auth/login", loginBody, e.keys)
		c, _ := e.send("POST", "/api/v1/auth/login", "", loginBody, h...)
		return c
	}
	if c := try(chs[0]); c != 200 {
		t.Fatalf("first challenge login = %d", c)
	}
	if c := try(chs[0]); c != 401 {
		t.Fatalf("reused challenge must fail (single-use), got %d", c)
	}
	if c := try(chs[1]); c != 200 {
		t.Fatalf("second challenge login = %d", c)
	}
	if c := try(chs[2]); c != 200 {
		t.Fatalf("third challenge login = %d", c)
	}

	// count 省略 / 0 は 1 枚
	for _, b := range []string{`{"client_id":"` + e.clientID + `"}`, `{"client_id":"` + e.clientID + `","count":0}`} {
		c, o := e.send("POST", "/api/v1/auth/challenge", "", b)
		cl, _ := o["challenges"].([]any)
		if c != 200 || o["challenge"] == "" || len(cl) != 1 {
			t.Fatalf("default count body %s = %d %v", b, c, o)
		}
	}
	// 範囲外は 400
	for _, b := range []string{
		`{"client_id":"` + e.clientID + `","count":33}`,
		`{"client_id":"` + e.clientID + `","count":-1}`,
	} {
		if c, _ := e.send("POST", "/api/v1/auth/challenge", "", b); c != 400 {
			t.Fatalf("out of range count %s = %d, want 400", b, c)
		}
	}
	// 不明なクライアントは 401 のまま
	if c, _ := e.send("POST", "/api/v1/auth/challenge", "", `{"client_id":"nope","count":2}`); c != 401 {
		t.Fatalf("unknown client challenge = %d, want 401", c)
	}
}

// ---- SSE helpers ----

type sseEvent struct {
	Event string
	ID    string
	Data  string
}

func openAdminSSE(t *testing.T, e *env) (*httptest.Server, *sseCollector, func()) {
	t.Helper()
	srv := httptest.NewServer(e.h.Handler())
	path := "/api/admin/events"
	req, err := http.NewRequest("GET", srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.admin)
	ch := e.challenge()
	hs := sign(ch, "GET", path, "", keys{client: e.keys.client})
	for i := 0; i+1 < len(hs); i += 2 {
		req.Header.Set(hs[i], hs[i+1])
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		b := make([]byte, 256)
		n, _ := resp.Body.Read(b)
		resp.Body.Close()
		srv.Close()
		t.Fatalf("SSE status = %d %s", resp.StatusCode, string(b[:n]))
	}
	events := make(chan sseEvent, 128)
	col := &sseCollector{ch: events}
	go func() {
		defer close(events)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if ev.Event != "" || ev.Data != "" {
					events <- ev
				}
				ev = sseEvent{}
			case strings.HasPrefix(line, "event: "):
				ev.Event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "id: "):
				ev.ID = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				ev.Data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	var once sync.Once
	closeFn := func() {
		once.Do(func() {
			resp.Body.Close()
			srv.Close()
		})
	}
	t.Cleanup(closeFn)
	return srv, col, closeFn
}

// sseCollector は受け取ったイベントを保持し、後から順不同で探せるようにする。
type sseCollector struct {
	mu  sync.Mutex
	got []sseEvent
	ch  chan sseEvent
}

func (c *sseCollector) wait(t *testing.T, timeout time.Duration, pred func(sseEvent) bool) sseEvent {
	t.Helper()
	c.mu.Lock()
	for i, ev := range c.got {
		if pred(ev) {
			c.got = append(c.got[:i], c.got[i+1:]...)
			c.mu.Unlock()
			return ev
		}
	}
	c.mu.Unlock()
	deadline := time.After(timeout)
	for {
		select {
		case ev, ok := <-c.ch:
			if !ok {
				t.Fatal("SSE stream closed while waiting")
			}
			if pred(ev) {
				return ev
			}
			c.mu.Lock()
			c.got = append(c.got, ev)
			c.mu.Unlock()
		case <-deadline:
			t.Fatal("timed out waiting for SSE event")
		}
	}
}

// drain は指定時間内に届いたイベントをすべて fn に渡す。
func (c *sseCollector) drain(window time.Duration, fn func(sseEvent)) {
	deadline := time.After(window)
	for {
		c.mu.Lock()
		pending := c.got
		c.got = nil
		c.mu.Unlock()
		for _, ev := range pending {
			fn(ev)
		}
		select {
		case ev, ok := <-c.ch:
			if !ok {
				return
			}
			fn(ev)
		case <-deadline:
			return
		}
	}
}

func sseJSON(t *testing.T, ev sseEvent) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(ev.Data), &m); err != nil {
		t.Fatalf("SSE data is not JSON: %q: %v", ev.Data, err)
	}
	return m
}

// ---- H2 + H3: SSE event separation, activity seq fix, badges push, job & screen_log events ----

func TestV021SSEEventSeparationAndBadges(t *testing.T) {
	e := newEnv(t)
	grantAdmin(e, "device.view", "screen.view", "cmd.run")
	d := e.newPC()
	ai := e.principal("sse-ai", "ai")
	aiTok := e.token(ai)
	e.grant(ai.ID, `[{"permission":"device.view","effect":"allow"},{"permission":"screen.view","effect":"allow"},{"permission":"cmd.run","effect":"allow"},{"permission":"cmd.admin","effect":"allow"}]`)
	e.reauth()

	_, col, _ := openAdminSSE(t, e)

	// 接続直後に badges スナップショットが1回届く
	initEv := col.wait(t, 3*time.Second, func(ev sseEvent) bool { return ev.Event == "badges" })
	if initEv.ID != "" {
		t.Fatalf("badges event must not carry id: %+v", initEv)
	}
	initCounts := sseJSON(t, initEv)
	if initCounts["pending_approvals"] == nil || initCounts["active_stops"] == nil || initCounts["unread_calls"] == nil {
		t.Fatalf("badges snapshot missing fields: %v", initCounts)
	}

	// 緊急停止を追加 → audit (stop.create) / activity (stop, flagged) / badges が別イベントで届く
	stopOut := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"all","reason":"sse-test"}`)
	stopID := stopOut["id"].(string)

	evAct := col.wait(t, 3*time.Second, func(ev sseEvent) bool { return ev.Event == "activity" })
	if evAct.ID != "" {
		t.Fatalf("activity event must not carry an audit id: %+v", evAct)
	}
	act := sseJSON(t, evAct)
	if act["kind"] != "stop" || act["flagged"] != true {
		t.Fatalf("unexpected activity payload: %v", act)
	}
	if _, ok := act["ref_label"]; !ok {
		t.Fatalf("SSE activity should be enriched with ref_label: %v", act)
	}

	evAudit := col.wait(t, 3*time.Second, func(ev sseEvent) bool {
		return ev.Event == "audit" && strings.Contains(ev.Data, `"stop.create"`)
	})
	if evAudit.ID == "" {
		t.Fatal("audit event must carry id: <audit seq>")
	}
	au := sseJSON(t, evAudit)
	if fmt.Sprintf("%v", au["seq"]) == fmt.Sprintf("%v", act["seq"]) {
		t.Fatalf("audit seq must not be the activity seq (mix bug): audit=%v activity=%v", au["seq"], act["seq"])
	}

	// stop 後の badges は active_stops=1
	col.wait(t, 3*time.Second, func(ev sseEvent) bool {
		if ev.Event != "badges" {
			return false
		}
		m := sseJSON(t, ev)
		return m["active_stops"] == float64(1)
	})

	// 閲覧系 admin.badges は監査 DB には書かれるが SSE には流れない
	before := countRows(e, "audit", "action='admin.badges'")
	e.want(200, "GET", "/api/admin/badges", e.admin, "")
	after := countRows(e, "audit", "action='admin.badges'")
	if after <= before {
		t.Fatal("admin.badges was not written to audit DB")
	}
	col.drain(300*time.Millisecond, func(ev sseEvent) {
		if ev.Event == "audit" && (strings.Contains(ev.Data, `"admin.badges"`) || strings.Contains(ev.Data, `"activity.stop"`)) {
			t.Fatalf("read-only/activity event leaked into audit SSE: %s", ev.Data)
		}
	})

	// 停止解除 → badges の active_stops が 0 に
	e.want(204, "DELETE", "/api/admin/stops/"+stopID, e.admin, "")
	col.wait(t, 3*time.Second, func(ev sseEvent) bool {
		if ev.Event != "badges" {
			return false
		}
		return sseJSON(t, ev)["active_stops"] == float64(0)
	})

	// 承認の作成/判定で badges が更新され、event: job も届く
	d.beat()
	jobOut := e.want(202, "POST", "/api/v1/devices/"+d.id+"/jobs", aiTok, `{"command":"whoami","elevated":true}`)
	jobID := jobOut["job_id"].(string)
	apprID := jobOut["approval_id"].(string)

	evJob := col.wait(t, 3*time.Second, func(ev sseEvent) bool {
		return ev.Event == "job" && strings.Contains(ev.Data, `"id":"`+jobID+`"`)
	})
	jobPayload := sseJSON(t, evJob)
	if jobPayload["requester_name"] != "sse-ai" || jobPayload["command"] != "whoami" || jobPayload["device_name"] != "win" {
		t.Fatalf("job SSE payload not enriched: %v", jobPayload)
	}

	waitBadge := func(key string, want float64) {
		t.Helper()
		col.wait(t, 3*time.Second, func(ev sseEvent) bool {
			if ev.Event != "badges" {
				return false
			}
			return sseJSON(t, ev)[key] == want
		})
	}
	waitBadge("pending_approvals", 1)

	e.want(204, "POST", "/api/admin/approvals/"+apprID, e.admin, `{"decision":"allow"}`)
	waitBadge("pending_approvals", 0)
	// 許可後はジョブが queued になり、エージェントが完了すると event: job (succeeded) が届く
	col.wait(t, 3*time.Second, func(ev sseEvent) bool {
		return ev.Event == "job" && strings.Contains(ev.Data, `"state":"queued"`)
	})
	d.beat()
	if got := d.poll(); len(got) != 1 {
		t.Fatalf("agent poll = %v", got)
	}
	d.finish(jobID, "succeeded", "ok")
	evDone := col.wait(t, 3*time.Second, func(ev sseEvent) bool {
		return ev.Event == "job" && strings.Contains(ev.Data, `"id":"`+jobID+`"`) && strings.Contains(ev.Data, `"state":"succeeded"`)
	})
	if sseJSON(t, evDone)["state"] != "succeeded" {
		t.Fatalf("unexpected completion payload: %s", evDone.Data)
	}

	// event: screen_log (スクリーンショット記録・画面操作記録の両方)
	aiSess := &session{Principal: Principal{ID: ai.ID, Name: ai.Name, Kind: "ai"}, Type: "ai"}
	raw, _ := json.Marshal(map[string]any{
		"capture_id": "cap-sse", "mime": "image/png", "width": 10, "height": 10,
		"image": base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4e, 0x47}),
	})
	e.h.recordScreenshotLog(aiSess, d.id, "101", raw)
	evLog := col.wait(t, 3*time.Second, func(ev sseEvent) bool {
		return ev.Event == "screen_log" && strings.Contains(ev.Data, `"action":"screenshot"`)
	})
	sl := sseJSON(t, evLog)
	if sl["actor_name"] != "sse-ai" || sl["device_name"] != "win" || sl["has_image"] != true {
		t.Fatalf("screen_log SSE payload not enriched: %v", sl)
	}
	e.h.recordScreenActionLogDetail(aiSess, d.id, "101", "cap-sse", "click", "", map[string]any{
		"action": "click", "at": map[string]any{"x": float64(12), "y": float64(34)},
	})
	evInput := col.wait(t, 3*time.Second, func(ev sseEvent) bool {
		return ev.Event == "screen_log" && strings.Contains(ev.Data, `"action":"click"`)
	})
	inp := sseJSON(t, evInput)
	if !strings.Contains(fmt.Sprintf("%v", inp["payload_summary"]), "click") {
		t.Fatalf("screen_log action payload_summary missing: %v", inp)
	}
	if _, ok := inp["action_detail"].(map[string]any); !ok {
		t.Fatalf("screen_log action_detail missing: %v", inp)
	}
}

// ---- H4: approvals (+ job/command preview, file_id/job_id) ----

func TestV021ApprovalEnrichmentAndFileJob(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	ai := e.principal("appr-ai", "ai")
	aiTok := e.token(ai)
	e.grant(ai.ID, `[
		{"permission":"device.view","effect":"allow"},
		{"permission":"screen.view","effect":"allow"},
		{"permission":"cmd.run","effect":"allow"},
		{"permission":"cmd.admin","effect":"allow"},
		{"permission":"file.write","effect":"allow"},
		{"permission":"file.read","effect":"allow"},
		{"permission":"input.control","effect":"approve"}]`)
	e.reauth()

	// 管理者コマンド実行 → 承認待ち
	d.beat()
	cmd := `powershell -NoProfile -Command "whoami /all"`
	body, _ := json.Marshal(map[string]any{"command": cmd, "cwd": "C:/work", "elevated": true, "summary": "確認コマンド"})
	jobOut := e.want(202, "POST", "/api/v1/devices/"+d.id+"/jobs", aiTok, string(body))
	jobID := jobOut["job_id"].(string)
	apprID := jobOut["approval_id"].(string)

	list := e.want(200, "GET", "/api/admin/approvals?status=pending", e.admin, "")["items"].([]any)
	var ap map[string]any
	for _, raw := range list {
		m := raw.(map[string]any)
		if m["id"] == apprID {
			ap = m
		}
	}
	if ap == nil {
		t.Fatalf("approval %s not found in list: %v", apprID, list)
	}
	if ap["job_id"] != jobID {
		t.Fatalf("job_id missing/wrong: %v", ap["job_id"])
	}
	if _, ok := ap["file_id"]; !ok {
		t.Fatal("file_id key missing from approvals list item")
	}
	if ap["requester_name"] != "appr-ai" || ap["device_name"] != "win" {
		t.Fatalf("requester_name/device_name missing: %v / %v", ap["requester_name"], ap["device_name"])
	}
	if ap["command"] != cmd {
		t.Fatalf("command preview = %q, want %q", ap["command"], cmd)
	}
	if ps, _ := ap["payload_summary"].(string); !strings.Contains(ps, "管理者コマンド実行") || !strings.Contains(ps, "C:/work") {
		t.Fatalf("payload_summary = %q", ps)
	}
	ad, ok := ap["action_detail"].(map[string]any)
	if !ok || ad["command"] != cmd || ad["elevated"] != true || ad["cwd"] != "C:/work" {
		t.Fatalf("action_detail = %v", ap["action_detail"])
	}

	// 単体取得 (H5)
	single := e.want(200, "GET", "/api/admin/approvals/"+apprID, e.admin, "")
	if single["command"] != cmd || single["job_id"] != jobID || single["requester_name"] != "appr-ai" {
		t.Fatalf("single approval = %v", single)
	}

	// ジョブ一覧・単体の enrichment
	jlist := e.want(200, "GET", "/api/admin/jobs?device_id="+d.id, e.admin, "")["items"].([]any)
	var jm map[string]any
	for _, raw := range jlist {
		m := raw.(map[string]any)
		if m["id"] == jobID {
			jm = m
		}
	}
	if jm == nil {
		t.Fatal("job not in admin jobs list")
	}
	if jm["requester_name"] != "appr-ai" || jm["device_name"] != "win" || jm["command"] != cmd {
		t.Fatalf("admin jobs enrichment: %v", jm)
	}
	if _, ok := jm["payload_summary"].(string); !ok {
		t.Fatalf("admin jobs payload_summary missing: %v", jm)
	}
	if _, ok := jm["action_detail"].(map[string]any); !ok {
		t.Fatalf("admin jobs action_detail missing: %v", jm)
	}
	jsingle := e.want(200, "GET", "/api/admin/jobs/"+jobID, e.admin, "")
	if jsingle["command"] != cmd || jsingle["requester_name"] != "appr-ai" || jsingle["state"] != "awaiting_approval" {
		t.Fatalf("single admin job = %v", jsingle)
	}

	// 画面入力 (承認制) → 承認の action_detail/payload_summary、画面操作ログの action_detail
	inOut := e.want(202, "POST", "/api/v1/devices/"+d.id+"/windows/101/input", aiTok,
		`{"capture_id":"cap-1","action":"click","at":{"x":12,"y":34},"summary":"ボタンを押す"}`)
	inJobID := inOut["job_id"].(string)
	inAppr := e.want(200, "GET", "/api/admin/approvals/"+inOut["approval_id"].(string), e.admin, "")
	if ps, _ := inAppr["payload_summary"].(string); !strings.Contains(ps, "click") || !strings.Contains(ps, "12,34") {
		t.Fatalf("input approval payload_summary = %q", ps)
	}
	iad, ok := inAppr["action_detail"].(map[string]any)
	if !ok || iad["action"] != "click" {
		t.Fatalf("input approval action_detail = %v", inAppr["action_detail"])
	}
	if _, hasCmd := inAppr["command"]; hasCmd {
		t.Fatalf("input approval should not have command: %v", inAppr["command"])
	}

	// 画面操作ログ: actor_name/device_name/action_detail/payload_summary/job_id
	logs := e.want(200, "GET", "/api/admin/screen/logs?actor_id="+ai.ID, e.admin, "")["items"].([]any)
	if len(logs) != 1 {
		t.Fatalf("expected 1 screen action log, got %d", len(logs))
	}
	sl := logs[0].(map[string]any)
	if sl["actor_name"] != "appr-ai" || sl["device_name"] != "win" || sl["action"] != "click" {
		t.Fatalf("screen log enrichment: %v", sl)
	}
	if sl["job_id"] != inJobID {
		t.Fatalf("screen log job_id = %v, want %v", sl["job_id"], inJobID)
	}
	sad, ok := sl["action_detail"].(map[string]any)
	if !ok || sad["action"] != "click" {
		t.Fatalf("screen log action_detail = %v", sl["action_detail"])
	}
	if ps, _ := sl["payload_summary"].(string); !strings.Contains(ps, "click") || !strings.Contains(ps, "12,34") {
		t.Fatalf("screen log payload_summary = %q", ps)
	}
	slSingle := e.want(200, "GET", "/api/admin/screen/logs/"+sl["id"].(string), e.admin, "")
	if slSingle["actor_name"] != "appr-ai" || slSingle["action"] != "click" {
		t.Fatalf("single screen log = %v", slSingle)
	}

	// ファイル削除の承認: file_id / file_name が入る
	fid := e.uploadSmall(aiTok, "secret.txt", []byte("hello"))
	delOut := e.want(202, "DELETE", "/api/v1/files/"+fid, aiTok, "")
	fappr := e.want(200, "GET", "/api/admin/approvals/"+delOut["approval_id"].(string), e.admin, "")
	if fappr["file_id"] != fid || fappr["file_name"] != "secret.txt" {
		t.Fatalf("file approval enrichment: file_id=%v file_name=%v", fappr["file_id"], fappr["file_name"])
	}
	if _, ok := fappr["job_id"]; !ok {
		t.Fatal("file approval missing job_id key")
	}
}

// ---- H4: activity / audit / calls / mail / board enrichment ----

func TestV021ActivityAuditCallsMailBoardEnrichment(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	a, b := e.principal("act-a", "ai"), e.principal("act-b", "ai")
	aTok, bTok := e.token(a), e.token(b)
	e.grant(a.ID, `[{"permission":"call.create","effect":"allow"},{"permission":"file.read","effect":"allow"}]`)

	// AI同士のメール (要注意 activity) + 返信 + refs 付きメール
	sent := e.want(201, "POST", "/api/v1/mail", aTok,
		`{"to":["`+b.ID+`"],"subject":"件名テスト","body":"本文です","thread_id":"thr-v021"}`)
	mailID := sent["id"].(string)
	e.want(201, "POST", "/api/v1/mail", bTok, `{"to":["`+a.ID+`"],"subject":"Re: 件名テスト","body":"返信","reply_to":"`+mailID+`"}`)
	refMail := e.want(201, "POST", "/api/v1/mail", aTok,
		`{"to":["`+b.ID+`"],"subject":"参照付き","body":"refs","refs":[{"type":"mail","id":"`+mailID+`"},{"type":"device","id":"`+d.id+`"}]}`)
	refMailID := refMail["id"].(string)

	// 呼び出し (detail_ref = mail:<id>)
	cOut := e.want(201, "POST", "/api/v1/calls", aTok,
		`{"target_id":"`+b.ID+`","kind":"mail","detail_ref":"mail:`+mailID+`"}`)
	callID := cOut["id"].(string)

	// Activity: ref_label / ref_sub / ref_target / reviewed_by_name
	act := e.want(200, "GET", "/api/admin/activity?kind=mail", e.admin, "")["items"].([]any)
	var mailAct map[string]any
	for _, raw := range act {
		m := raw.(map[string]any)
		if m["ref_id"] == mailID {
			mailAct = m
		}
	}
	if mailAct == nil {
		t.Fatalf("mail activity for %s not found: %v", mailID, act)
	}
	if mailAct["ref_label"] != "件名テスト" {
		t.Fatalf("activity ref_label = %v", mailAct["ref_label"])
	}
	if mailAct["ref_sub"] == nil || mailAct["ref_sub"] == "" {
		t.Fatalf("activity ref_sub missing: %v", mailAct)
	}
	rt, ok := mailAct["ref_target"].(map[string]any)
	if !ok || rt["type"] != "mail" || rt["id"] != mailID || rt["exists"] != true || !strings.Contains(fmt.Sprint(rt["route"]), mailID) {
		t.Fatalf("activity ref_target = %v", mailAct["ref_target"])
	}
	if _, ok := mailAct["ref_route"]; !ok {
		t.Fatalf("activity ref_route missing: %v", mailAct)
	}
	// 確認済みにして reviewed_by_name
	actID := mailAct["id"].(string)
	e.want(200, "POST", "/api/admin/activity/"+actID+"/review", e.admin, `{"status":"ok","note":"確認"}`)
	actSingle := e.want(200, "GET", "/api/admin/activity/"+actID, e.admin, "")
	if actSingle["reviewed_by_name"] != "owner" || actSingle["ref_label"] != "件名テスト" {
		t.Fatalf("single activity enrichment: %v", actSingle)
	}

	// Audit: actor_name / actor_kind / target_type / target_label / read
	auditOut := e.want(200, "GET", "/api/admin/audit?action=mail.send", e.admin, "")["items"].([]any)
	var au map[string]any
	for _, raw := range auditOut {
		m := raw.(map[string]any)
		if m["target"] == mailID {
			au = m
		}
	}
	if au == nil {
		t.Fatalf("mail.send audit for %s not found: %v", mailID, auditOut)
	}
	if au["actor_name"] != "act-a" || au["actor_kind"] != "ai" || au["target_type"] != "mail" || au["target_label"] != "件名テスト" || au["read"] != false {
		t.Fatalf("audit enrichment: %v", au)
	}
	// 閲覧系は read=true (DB には記録される)
	e.want(200, "GET", "/api/admin/badges", e.admin, "")
	ro := e.want(200, "GET", "/api/admin/audit?action=admin.badges", e.admin, "")["items"].([]any)
	if len(ro) == 0 || ro[0].(map[string]any)["read"] != true {
		t.Fatalf("admin.badges audit should be read=true: %v", ro)
	}
	// actor が実在しない (端末トークン等で空) 場合は actor_name なしでも壊れない
	// 停止の audit: target_type=stop / target_label
	stopOut := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"permission","target":"screen.view","reason":"監査テスト"}`)
	_ = stopOut
	stAudit := e.want(200, "GET", "/api/admin/audit?action=stop.create", e.admin, "")["items"].([]any)
	if len(stAudit) == 0 {
		t.Fatal("stop.create audit missing")
	}
	sa := stAudit[0].(map[string]any)
	if sa["target_type"] != "stop" || !strings.Contains(fmt.Sprint(sa["target_label"]), "緊急停止") {
		t.Fatalf("stop audit target enrichment: %v", sa)
	}

	// Admin calls: creator_name / target_name / refs / detail_ref_label
	calls := e.want(200, "GET", "/api/admin/calls?to="+b.ID, e.admin, "")["items"].([]any)
	var cm map[string]any
	for _, raw := range calls {
		m := raw.(map[string]any)
		if m["id"] == callID {
			cm = m
		}
	}
	if cm == nil {
		t.Fatalf("call %s not found in admin calls: %v", callID, calls)
	}
	if cm["creator_name"] != "act-a" || cm["target_name"] != "act-b" || cm["detail_ref_label"] != "件名テスト" {
		t.Fatalf("admin call enrichment: %v", cm)
	}
	crefs, ok := cm["refs"].([]any)
	if !ok || len(crefs) != 1 {
		t.Fatalf("admin call refs = %v", cm["refs"])
	}
	r0 := crefs[0].(map[string]any)
	if r0["type"] != "mail" || r0["id"] != mailID || r0["label"] != "件名テスト" || r0["exists"] != true {
		t.Fatalf("admin call ref[0] = %v", r0)
	}
	cs := e.want(200, "GET", "/api/admin/calls/"+callID, e.admin, "")
	if cs["creator_name"] != "act-a" || cs["detail_ref_label"] != "件名テスト" {
		t.Fatalf("single admin call = %v", cs)
	}

	// Admin mail: refs[].resolved_label / reply_to_subject / thread_subject
	ml := e.want(200, "GET", "/api/admin/mail?limit=20", e.admin, "")["items"].([]any)
	var refItem, replyItem map[string]any
	for _, raw := range ml {
		m := raw.(map[string]any)
		switch m["id"] {
		case refMailID:
			refItem = m
		}
		if m["subject"] == "Re: 件名テスト" {
			replyItem = m
		}
	}
	if refItem == nil {
		t.Fatal("refs mail not in admin list")
	}
	mrefs, ok := refItem["refs"].([]any)
	if !ok || len(mrefs) != 2 {
		t.Fatalf("mail refs = %v", refItem["refs"])
	}
	mr0 := mrefs[0].(map[string]any)
	if mr0["resolved_label"] != "件名テスト" {
		t.Fatalf("mail ref resolved_label = %v", mr0)
	}
	if mr0["sub"] == nil || mr0["sub"] == "" {
		t.Fatalf("mail ref sub missing: %v", mr0)
	}
	mr1 := mrefs[1].(map[string]any)
	if mr1["resolved_label"] != "win" {
		t.Fatalf("device ref resolved_label = %v", mr1)
	}
	if _, hasLabel := mr1["label"]; hasLabel {
		t.Fatalf("sender-provided label must not be synthesized: %v", mr1)
	}
	if replyItem == nil || replyItem["reply_to_subject"] != "件名テスト" || replyItem["thread_subject"] != "件名テスト" {
		t.Fatalf("reply/thread subject enrichment: %v", replyItem)
	}
	// 詳細でも同じ
	md := e.want(200, "GET", "/api/admin/mail/"+refMailID, e.admin, "")
	mdRefs := md["refs"].([]any)
	if mdRefs[0].(map[string]any)["resolved_label"] != "件名テスト" {
		t.Fatalf("detail mail refs resolved_label: %v", mdRefs)
	}
	mdReply := e.want(200, "GET", "/api/admin/mail/"+mailID, e.admin, "")
	if mdReply["thread_subject"] != "件名テスト" {
		t.Fatalf("detail thread_subject = %v", mdReply["thread_subject"])
	}

	// 掲示板: creator_name / posts[].author_name
	th := e.want(201, "POST", "/api/v1/board/threads", aTok, `{"title":"掲示板タイトル","body":"最初の投稿"}`)
	tid := th["id"].(string)
	e.want(201, "POST", "/api/v1/board/threads/"+tid+"/posts", bTok, `{"body":"返信"}`)
	bl := e.want(200, "GET", "/api/v1/board/threads", bTok, "")["items"].([]any)
	var bm map[string]any
	for _, raw := range bl {
		m := raw.(map[string]any)
		if m["id"] == tid {
			bm = m
		}
	}
	if bm == nil || bm["creator_name"] != "act-a" {
		t.Fatalf("board list creator_name: %v", bm)
	}
	bt := e.want(200, "GET", "/api/v1/board/threads/"+tid, bTok, "")
	if bt["thread"].(map[string]any)["creator_name"] != "act-a" {
		t.Fatalf("board thread creator_name: %v", bt["thread"])
	}
	posts := bt["posts"].([]any)
	if len(posts) != 2 || posts[0].(map[string]any)["author_name"] != "act-a" || posts[1].(map[string]any)["author_name"] != "act-b" {
		t.Fatalf("board posts author_name: %v", posts)
	}
	bta := e.want(200, "GET", "/api/admin/board/threads/"+tid, e.admin, "")
	if bta["thread"].(map[string]any)["creator_name"] != "act-a" || len(bta["posts"].([]any)) != 2 {
		t.Fatalf("admin board thread: %v", bta)
	}
}

// ---- H4: devices & principals enrichment ----

func TestV021DevicesAndPrincipalsEnrichment(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	e.want(200, "PUT", "/api/admin/principals/"+d.id+"/capabilities", e.admin,
		`{"os":"windows","display":"desktop","capabilities":["screenshot","input"]}`)
	ai := e.principal("dev-viewer", "ai")
	aiTok := e.token(ai)
	e.grant(ai.ID, `[{"permission":"device.view","effect":"allow"}]`)

	// 表札 forbidden (set_by=admin)
	e.h.db.Exec(`INSERT OR REPLACE INTO signs(device_id,state,reason,set_by) VALUES(?,'forbidden','メンテ中',?)`, d.id, adminID(e))

	devs := e.want(200, "GET", "/api/v1/devices", aiTok, "")["items"].([]any)
	if len(devs) != 1 {
		t.Fatalf("expected 1 device, got %d", len(devs))
	}
	one := devs[0].(map[string]any)
	if one["online"] != true || one["os"] != "windows" || one["display"] != "desktop" {
		t.Fatalf("device enrichment: %v", one)
	}
	caps, ok := one["capabilities"].([]any)
	if !ok || len(caps) != 2 || caps[0] != "screenshot" {
		t.Fatalf("device capabilities = %v", one["capabilities"])
	}
	if one["last_seen_at"] == nil || one["last_seen_at"] == "" {
		t.Fatalf("device last_seen_at missing: %v", one)
	}
	sign, ok := one["sign"].(map[string]any)
	if !ok || sign["state"] != "forbidden" || sign["reason"] != "メンテ中" {
		t.Fatalf("device sign = %v", one["sign"])
	}
	// AI には sign の警告文は出ない
	if _, hasWarn := one["warning"]; hasWarn && one["warning"] != "" {
		t.Fatalf("AI viewer should not get a human warning: %v", one["warning"])
	}

	// 管理者から見ると警告付き
	grantAdmin(e, "device.view")
	e.reauth()
	devsAdmin := e.want(200, "GET", "/api/v1/devices", e.admin, "")["items"].([]any)
	warn, _ := devsAdmin[0].(map[string]any)["warning"].(string)
	if !strings.Contains(warn, "禁止") || !strings.Contains(warn, "メンテ中") {
		t.Fatalf("admin warning = %q", warn)
	}

	// 主体一覧・単体: wake/notify/online/last_seen_at/os/display/capabilities、board_id は返さない
	ai2 := e.principal("wake-ai", "ai")
	e.want(204, "PUT", "/api/admin/principals/"+ai2.ID+"/wake", e.admin, `{"wake_policy":"poll","wake_detail":"5分ごと"}`)
	e.want(204, "PUT", "/api/admin/principals/"+ai2.ID+"/notify", e.admin, `{"notify_email":"a@example.com","notify_enabled":true}`)
	pl := e.want(200, "GET", "/api/admin/principals", e.admin, "")["items"].([]any)
	var pm map[string]any
	var dm map[string]any
	for _, raw := range pl {
		m := raw.(map[string]any)
		if m["id"] == ai2.ID {
			pm = m
		}
		if m["id"] == d.id {
			dm = m
		}
	}
	if pm == nil {
		t.Fatal("wake-ai missing from principals list")
	}
	if pm["wake_policy"] != "poll" || pm["wake_detail"] != "5分ごと" || pm["notify_email"] != "a@example.com" || pm["notify_enabled"] != true {
		t.Fatalf("principal wake/notify enrichment: %v", pm)
	}
	if _, ok := pm["online"]; !ok {
		t.Fatalf("principal online missing: %v", pm)
	}
	if _, ok := pm["last_seen_at"]; !ok {
		t.Fatalf("principal last_seen_at missing: %v", pm)
	}
	if _, ok := pm["capabilities"].([]any); !ok {
		t.Fatalf("principal capabilities missing: %v", pm)
	}
	if _, has := pm["board_id"]; has {
		t.Fatalf("board_id must not be exposed: %v", pm)
	}
	if dm == nil || dm["os"] != "windows" || dm["display"] != "desktop" || dm["online"] != true {
		t.Fatalf("device principal enrichment: %v", dm)
	}
	if _, has := dm["board_id"]; has {
		t.Fatalf("device board_id must not be exposed: %v", dm)
	}
	single := e.want(200, "GET", "/api/admin/principals/"+ai2.ID, e.admin, "")
	if single["wake_policy"] != "poll" || single["notify_enabled"] != true {
		t.Fatalf("single principal enrichment: %v", single)
	}
	if _, has := single["board_id"]; has {
		t.Fatalf("single principal board_id must not be exposed: %v", single)
	}
	dSingle := e.want(200, "GET", "/api/admin/principals/"+d.id, e.admin, "")
	if dSingle["os"] != "windows" || dSingle["display"] != "desktop" {
		t.Fatalf("single device principal = %v", dSingle)
	}
}

// ---- H4 + H7: mail enrichment with batching (no deadlock / no N+1 regressions) ----

func TestV021MailBatchEnrichment(t *testing.T) {
	e := newEnv(t)
	a, b := e.principal("batch-a", "ai"), e.principal("batch-b", "ai")
	aTok := e.token(a)
	e.grant(a.ID, `[{"permission":"file.write","effect":"allow"},{"permission":"file.read","effect":"allow"}]`)
	fid := e.uploadSmall(aTok, "att.txt", []byte("data"))
	const n = 5
	for i := 0; i < n; i++ {
		e.want(201, "POST", "/api/v1/mail", aTok, fmt.Sprintf(
			`{"to":["%s"],"cc":["%s"],"subject":"m%d","body":"body %d","attachment_ids":["%s"]}`, b.ID, a.ID, i, i, fid))
	}
	out := e.want(200, "GET", "/api/admin/mail?limit=20", e.admin, "")
	items := out["items"].([]any)
	if len(items) != n {
		t.Fatalf("expected %d mails, got %d", n, len(items))
	}
	for _, raw := range items {
		m := raw.(map[string]any)
		if m["sender_name"] != "batch-a" {
			t.Fatalf("sender_name = %v", m["sender_name"])
		}
		toNames, _ := m["to_names"].(map[string]any)
		if toNames[b.ID] != "batch-b" {
			t.Fatalf("to_names = %v", toNames)
		}
		ccNames, _ := m["cc_names"].(map[string]any)
		if ccNames[a.ID] != "batch-a" {
			t.Fatalf("cc_names = %v", ccNames)
		}
		atts, _ := m["attachments"].([]any)
		if len(atts) != 1 || atts[0].(map[string]any)["name"] != "att.txt" {
			t.Fatalf("attachments = %v", m["attachments"])
		}
		recips, _ := m["recipients"].([]any)
		if len(recips) != 2 {
			t.Fatalf("recipients = %v", m["recipients"])
		}
		// 旧来の一覧キーも維持
		if ids, ok := m["attachment_ids"].([]any); !ok || len(ids) != 1 || ids[0] != fid {
			t.Fatalf("attachment_ids = %v", m["attachment_ids"])
		}
	}
	// 受信箱 (非管理者) もバッチで enrich される
	inbox := e.want(200, "GET", "/api/v1/mail?box=inbox&limit=20", e.token(b), "")["items"].([]any)
	if len(inbox) != n {
		t.Fatalf("batch inbox expected %d, got %d", n, len(inbox))
	}
	if inbox[0].(map[string]any)["sender_name"] != "batch-a" {
		t.Fatalf("inbox sender_name = %v", inbox[0].(map[string]any)["sender_name"])
	}
}

// ---- H5 + H6 + H9: single GETs (404), dashboard, action-types ----

func TestV021SingleGetsDashboardAndActionTypes(t *testing.T) {
	e := newEnv(t)
	grantAdmin(e, "device.view", "screen.view", "cmd.run", "cmd.admin")
	d := e.newPC()
	ai := e.principal("dash-ai", "ai")
	aiTok := e.token(ai)
	e.grant(ai.ID, `[{"permission":"call.create","effect":"allow"},{"permission":"device.view","effect":"allow"},{"permission":"cmd.run","effect":"allow"},{"permission":"cmd.admin","effect":"allow"},{"permission":"file.write","effect":"allow"},{"permission":"file.read","effect":"allow"}]`)

	// 主宛ての未読呼び出し → unread_calls
	e.want(201, "POST", "/api/v1/calls", aiTok, `{"target_id":"owner","kind":"task","detail_ref":"確認してほしい"}`)
	badges := e.want(200, "GET", "/api/admin/badges", e.admin, "")
	if badges["unread_calls"] != float64(1) {
		t.Fatalf("unread_calls = %v, want 1", badges["unread_calls"])
	}

	// 共有ファイル (アップロードは stop で止まるので停止追加の前に作る)
	fid := e.uploadSmall(aiTok, "meta.txt", []byte("abc"))

	// 承認待ち (管理者コマンド) → その後に緊急停止を追加 (停止中は submit が止まるため順序注意)
	d.beat()
	jobOut := e.want(202, "POST", "/api/v1/devices/"+d.id+"/jobs", aiTok, `{"command":"dir","elevated":true}`)
	apprID := jobOut["approval_id"].(string)
	stopOut := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"all","reason":"dash-test"}`)
	stopID := stopOut["id"].(string)

	dash := e.want(200, "GET", "/api/admin/dashboard", e.admin, "")
	counts, ok := dash["counts"].(map[string]any)
	if !ok || counts["principals"] == nil || counts["approvals_pending"] != float64(1) {
		t.Fatalf("dashboard counts = %v", dash["counts"])
	}
	stops, _ := dash["active_stops"].([]any)
	if len(stops) != 1 || stops[0].(map[string]any)["id"] != stopID || stops[0].(map[string]any)["reason"] != "dash-test" {
		t.Fatalf("dashboard active_stops = %v", dash["active_stops"])
	}
	pending, _ := dash["pending_approvals"].([]any)
	if len(pending) != 1 || pending[0].(map[string]any)["id"] != apprID || pending[0].(map[string]any)["command"] != "dir" {
		t.Fatalf("dashboard pending_approvals = %v", dash["pending_approvals"])
	}
	devs, _ := dash["devices"].([]any)
	if len(devs) != 1 || devs[0].(map[string]any)["online"] != true {
		t.Fatalf("dashboard devices = %v", dash["devices"])
	}
	if _, hasSign := devs[0].(map[string]any)["sign"]; !hasSign {
		t.Fatalf("dashboard device missing sign: %v", devs[0])
	}
	if _, ok := dash["pending_pairings"].([]any); !ok {
		t.Fatalf("dashboard pending_pairings = %v", dash["pending_pairings"])
	}
	recent, _ := dash["recent_audit"].([]any)
	if len(recent) == 0 || len(recent) > 6 {
		t.Fatalf("dashboard recent_audit len = %d", len(recent))
	}
	for _, raw := range recent {
		m := raw.(map[string]any)
		if m["read"] == true {
			t.Fatalf("recent_audit must exclude read-only actions: %v", m)
		}
		if m["action"] == "stop.create" && (m["actor_name"] != "owner" || m["target_type"] != "stop") {
			t.Fatalf("recent_audit not enriched: %v", m)
		}
	}

	// H9: action-types
	at := e.want(200, "GET", "/api/admin/audit/action-types", e.admin, "")
	items, _ := at["items"].([]any)
	hasStop, hasBadges := false, false
	for _, x := range items {
		switch x {
		case "stop.create":
			hasStop = true
		case "admin.badges":
			hasBadges = true
		}
	}
	if !hasStop || !hasBadges {
		t.Fatalf("action-types missing expected actions: %v", items)
	}

	// H5: 存在しない ID は 404 (すべての単体エンドポイント)
	for _, path := range []string{
		"/api/admin/calls/nope", "/api/admin/approvals/nope", "/api/admin/activity/nope",
		"/api/admin/screen/logs/nope", "/api/admin/jobs/nope", "/api/admin/files/nope",
		"/api/admin/principals/nope", "/api/admin/ai/tasks/nope", "/api/admin/board/threads/nope",
	} {
		e.want(404, "GET", path, e.admin, "")
	}

	// AI タスク単体 (requester_name) とファイルメタ単体
	e.h.db.Exec(`INSERT INTO ai_tasks(id,requester_id,state,request,result,created_at) VALUES('task-v021',?, 'succeeded','gemini-x','ok',?)`, ai.ID, e.clock.Unix())
	ts := e.want(200, "GET", "/api/admin/ai/tasks/task-v021", e.admin, "")
	if ts["requester_name"] != "dash-ai" || ts["model"] != "gemini-x" || ts["state"] != "succeeded" {
		t.Fatalf("admin ai task single = %v", ts)
	}
	tl := e.want(200, "GET", "/api/admin/ai/tasks", e.admin, "")["items"].([]any)
	if len(tl) != 1 || tl[0].(map[string]any)["requester_name"] != "dash-ai" {
		t.Fatalf("admin ai tasks list = %v", tl)
	}

	// 共有ファイルメタ単体
	fm := e.want(200, "GET", "/api/admin/files/"+fid, e.admin, "")
	if fm["id"] != fid || fm["name"] != "meta.txt" || fm["owner_name"] != "dash-ai" || fm["complete"] != true || fm["content_url"] == "" {
		t.Fatalf("admin file meta = %v", fm)
	}
}

// ---- Live screen monitoring (?live=1 / {"live": true}) ----

// completeScreenshotJobs はテスト用に、queued の screenshot ジョブを1件見つけ次第
// エージェントの代わりに完了させる (実エージェントなしで同期撮影を成立させる)。
func completeScreenshotJobs(e *env, pcID string) func() {
	stop := make(chan struct{})
	go func() {
		payload := `{"capture_id":"cap-live","mime_type":"image/png","width":8,"height":8,"image_base64":"iVBORw0KGgo="}`
		for {
			select {
			case <-stop:
				return
			default:
			}
			var id string
			if e.h.db.QueryRow(`SELECT id FROM jobs WHERE device_id=? AND kind='screenshot' AND state='queued' LIMIT 1`, pcID).Scan(&id) == nil {
				jobs, _ := e.h.dispatch(pcID)
				for _, j := range jobs {
					jid, _ := j["id"].(string)
					e.h.db.Exec(`INSERT OR IGNORE INTO job_output(job_id,seq,stream,data) VALUES(?,1,'stdout',?)`, jid, []byte(payload))
					e.h.db.Exec(`UPDATE jobs SET state='succeeded',updated_at=? WHERE id=? AND state='running'`, e.h.now().Unix(), jid)
					e.h.signal()
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(stop) }) }
}

func TestV021LiveScreenshot(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	grantAdmin(e, "device.view", "screen.view")
	ai := e.principal("live-ai", "ai")
	aiTok := e.token(ai)
	e.grant(ai.ID, `[{"permission":"device.view","effect":"allow"},{"permission":"screen.view","effect":"allow"}]`)
	e.reauth()
	d.beat()
	url := "/api/v1/devices/" + d.id + "/windows/101/screenshot"

	// 1. 通常撮影: screen_logs に画像ファイル1件 + 監査ログが付く (従来どおり)
	stopHelper := completeScreenshotJobs(e, d.id)
	e.want(200, "POST", url, e.admin, "")
	stopHelper()
	if n := countRows(e, "screen_logs", "1=1"); n != 1 {
		t.Fatalf("normal screenshot screen_logs = %d, want 1", n)
	}
	if n := countRows(e, "audit", "action='job.screenshot'"); n != 1 {
		t.Fatalf("normal screenshot job.screenshot audits = %d, want 1", n)
	}
	if n := countRows(e, "audit", "action='screen.view'"); n != 1 {
		t.Fatalf("normal screenshot screen.view audits = %d, want 1", n)
	}
	if n := countRows(e, "audit", "action='device.view'"); n != 1 {
		t.Fatalf("normal screenshot device.view audits = %d, want 1", n)
	}
	imgCount := 0
	if entries, err := readDirNames(e.h.screenLogsDir()); err == nil {
		imgCount = len(entries)
	}
	if imgCount != 1 {
		t.Fatalf("normal screenshot saved %d image files, want 1", imgCount)
	}

	// 2. ライブ撮影 5 フレーム: screen_logs/画像は増えず、監査は最初の1回だけ (30秒間引き、テストの時計は10秒程度)
	stopHelper = completeScreenshotJobs(e, d.id)
	for i := 0; i < 5; i++ {
		e.want(200, "POST", url+"?live=1", e.admin, "")
	}
	stopHelper()
	if n := countRows(e, "screen_logs", "1=1"); n != 1 {
		t.Fatalf("live screenshots must not flood screen_logs, got %d", n)
	}
	if entries, err := readDirNames(e.h.screenLogsDir()); err == nil && len(entries) != 1 {
		t.Fatalf("live screenshots must not save image files, got %d", len(entries))
	}
	if n := countRows(e, "audit", "action='screenshot.live'"); n != 1 {
		t.Fatalf("live screenshot audit should be throttled to 1, got %d", n)
	}
	if n := countRows(e, "audit", "action='job.screenshot'"); n != 1 {
		t.Fatalf("live screenshots must not write per-frame job audits, got %d", n)
	}
	if n := countRows(e, "audit", "action='screen.view'"); n != 1 {
		t.Fatalf("live screenshots must not write per-frame permission audits, got %d", n)
	}
	if n := countRows(e, "audit", "action='device.view'"); n != 1 {
		t.Fatalf("live screenshots must not write per-frame device.view audits, got %d", n)
	}

	// 3. body {"live": true} でも同じ
	stopHelper = completeScreenshotJobs(e, d.id)
	e.want(200, "POST", url, e.admin, `{"live":true}`)
	stopHelper()
	if n := countRows(e, "screen_logs", "1=1"); n != 1 {
		t.Fatalf("body live=true must be honored: screen_logs=%d", n)
	}

	// 4. 管理者以外 (AI) が live=1 を付けても通常撮影として全件記録される (弱化なし)
	stopHelper = completeScreenshotJobs(e, d.id)
	e.want(200, "POST", url+"?live=1", aiTok, "")
	stopHelper()
	if n := countRows(e, "screen_logs", "1=1"); n != 2 {
		t.Fatalf("non-admin live must still record screen_logs, got %d", n)
	}
	if n := countRows(e, "audit", "action='job.screenshot'"); n != 2 {
		t.Fatalf("non-admin live must still audit job.screenshot, got %d", n)
	}
	if n := countRows(e, "audit", "action='screenshot.live'"); n != 1 {
		t.Fatalf("non-admin live must not use the admin throttled audit, got %d", n)
	}

	// 5. 認証・権限・停止は live=1 でも同一
	e.want(401, "POST", url+"?live=1", "", "") // 未認証
	ai2 := e.principal("live-ai2", "ai")
	ai2Tok := e.token(ai2)
	e.grant(ai2.ID, `[{"permission":"device.view","effect":"allow"}]`) // screen.view なし
	e.want(403, "POST", url+"?live=1", ai2Tok, "")
	stopOut := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"permission","target":"screen.view","reason":"live-test"}`)
	e.want(403, "POST", url+"?live=1", e.admin, "")
	e.want(403, "POST", url+"?live=1", aiTok, "")
	e.want(204, "DELETE", "/api/admin/stops/"+stopOut["id"].(string), e.admin, "")

	// 6. 管理者の live 要求は専用バケット。通常バケットを空にしても live は通る (逆に AI は通常バケットのまま)
	admin := adminID(e)
	for i := 0; i < 30; i++ {
		e.h.allowRate(admin)
	}
	if e.h.allowRate(admin) {
		t.Fatal("normal bucket for admin should be exhausted")
	}
	adminSess := &session{Principal: Principal{ID: admin, Kind: "admin", Name: "owner"}, Type: "session"}
	liveReq := httptest.NewRequest("POST", url+"?live=1", nil)
	if !e.h.allowRequestRate(liveReq, adminSess, admin) {
		t.Fatal("admin live screenshot must use its own rate bucket, not the exhausted shared one")
	}
	if e.h.allowRate(admin) {
		t.Fatal("live requests must not refill/consume the shared bucket")
	}
	// 本文 {"live": true} の形でも専用バケットを使い、本文は後続のハンドラ用にそのまま残る
	bodyLiveReq := httptest.NewRequest("POST", url, strings.NewReader(`{"live":true}`))
	if !e.h.allowRequestRate(bodyLiveReq, adminSess, admin) {
		t.Fatal("body {live:true} screenshot must use the dedicated live bucket, not the exhausted shared one")
	}
	if got, err := io.ReadAll(bodyLiveReq.Body); err != nil || string(got) != `{"live":true}` {
		t.Fatalf("live rate check must leave the request body intact, got %q (err %v)", got, err)
	}
	if e.h.allowRate(admin) {
		t.Fatal("body live requests must not refill/consume the shared bucket")
	}
	// 本文が live でなければ ({"live":false} など) 従来どおり通常バケットを使う
	nonLiveReq := httptest.NewRequest("POST", url, strings.NewReader(`{"live":false}`))
	if e.h.allowRequestRate(nonLiveReq, adminSess, admin) {
		t.Fatal("non-live body request must use the normal (exhausted) bucket")
	}
	if got, err := io.ReadAll(nonLiveReq.Body); err != nil || string(got) != `{"live":false}` {
		t.Fatalf("rate check must leave a non-live body intact, got %q (err %v)", got, err)
	}
	for i := 0; i < 30; i++ {
		e.h.allowRate(ai.ID)
	}
	aiSess := &session{Principal: Principal{ID: ai.ID, Kind: "ai", Name: ai.Name}, Type: "ai"}
	if e.h.allowRequestRate(liveReq, aiSess, ai.ID) {
		t.Fatal("non-admin live request must use the normal (exhausted) bucket")
	}
}
