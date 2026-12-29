package hub

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func tasksCaps() map[string]any {
	return map[string]any{"extensions": map[string]any{mcpTasksExtension: map[string]any{}}}
}

// mcpReq は 2026-07-28 の MCP リクエストを送る。caps は _meta.io.modelcontextprotocol/clientCapabilities。
// name は tools/call のツール名、tasks/get|update|cancel の taskId を Mcp-Name に載せる。
func (e *env) mcpReq(tok, method string, params map[string]any, caps map[string]any, name string) map[string]any {
	e.t.Helper()
	e.clock.add(time.Second)
	p := map[string]any{}
	for k, v := range params {
		p[k] = v
	}
	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": mcpModern}
	if caps != nil {
		meta["io.modelcontextprotocol/clientCapabilities"] = caps
	}
	p["_meta"] = meta
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": p})
	r := httptest.NewRequest("POST", "/mcp", bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+tok)
	r.Header.Set("MCP-Protocol-Version", mcpModern)
	r.Header.Set("Mcp-Method", method)
	if name != "" {
		r.Header.Set("Mcp-Name", name)
	}
	w := httptest.NewRecorder()
	e.h.Handler().ServeHTTP(w, r)
	var out map[string]any
	if json.Unmarshal(w.Body.Bytes(), &out) != nil {
		e.t.Fatalf("mcp %s: %d %s", method, w.Code, w.Body)
	}
	return out
}

func mcpErrorOf(t *testing.T, out map[string]any) (float64, string) {
	t.Helper()
	e, ok := out["error"].(map[string]any)
	if !ok {
		t.Fatalf("expected JSON-RPC error, got %v", out)
	}
	code, _ := e["code"].(float64)
	msg, _ := e["message"].(string)
	return code, msg
}

func toolResultText(t *testing.T, res map[string]any) string {
	t.Helper()
	content, ok := res["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("missing content: %v", res)
	}
	txt, _ := content[0].(map[string]any)["text"].(string)
	return txt
}

func taskIDOf(t *testing.T, res map[string]any) string {
	t.Helper()
	if res["resultType"] != "task" {
		t.Fatalf("expected CreateTaskResult, got %v", res)
	}
	id, _ := res["taskId"].(string)
	if !strings.HasPrefix(id, "task_") {
		t.Fatalf("taskId = %q", id)
	}
	return id
}

func taskRefID(t *testing.T, e *env, taskID string) string {
	t.Helper()
	var ref string
	if err := e.h.db.QueryRow(`SELECT ref_id FROM mcp_tasks WHERE id=?`, taskID).Scan(&ref); err != nil {
		t.Fatalf("mcp_tasks %s: %v", taskID, err)
	}
	return ref
}

func TestMCPTasksCapabilityDiscovery(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("caps-ai", "ai")
	tok := e.token(ai)

	disc := e.mcpReq(tok, "server/discover", map[string]any{}, nil, "")
	caps := mcpResultMap(t, disc)["capabilities"].(map[string]any)
	tasks, ok := caps["tasks"].(map[string]any)
	if !ok {
		t.Fatalf("server/discover capabilities.tasks missing: %v", caps)
	}
	for _, k := range []string{"list", "cancel", "requests"} {
		if tasks[k] == nil {
			t.Errorf("capabilities.tasks.%s missing", k)
		}
	}
	if reqs, _ := tasks["requests"].(map[string]any); reqs == nil {
		t.Errorf("capabilities.tasks.requests missing")
	} else if toolsC, _ := reqs["tools"].(map[string]any); toolsC == nil || toolsC["call"] == nil {
		t.Errorf("capabilities.tasks.requests.tools.call missing: %v", reqs)
	}
	ext, _ := caps["extensions"].(map[string]any)
	if ext == nil || ext[mcpTasksExtension] == nil {
		t.Errorf("capabilities.extensions[%s] missing: %v", mcpTasksExtension, caps)
	}

	// レガシー initialize でも tasks ケイパビリティを返す
	init := mcpResultMap(t, e.mcpRPC(tok, false, "initialize", map[string]any{"protocolVersion": "2025-11-25"}))
	icaps, _ := init["capabilities"].(map[string]any)
	if icaps == nil || icaps["tasks"] == nil {
		t.Errorf("initialize capabilities.tasks missing: %v", init)
	}
}

func TestMCPTasksLifecycleLegacyAndOwnership(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	a, b := e.principal("task-a", "ai"), e.principal("task-b", "ai")
	aTok, bTok := e.token(a), e.token(b)
	e.grant(a.ID, `[{"permission":"device.view","effect":"allow"},{"permission":"cmd.run","effect":"allow"},{"permission":"cmd.admin","effect":"allow"}]`)

	// --- 1. Tasks 拡張を宣言しないクライアントは従来どおり CallToolResult ---
	d.beat()
	legacy := e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "echo legacy"}}, nil, "command_run")
	legacyRes := mcpResultMap(t, legacy)
	if legacyRes["resultType"] != "complete" || legacyRes["isError"] == true {
		t.Fatalf("legacy tools/call = %v", legacyRes)
	}
	var handle struct {
		JobID string `json:"job_id"`
		State string `json:"state"`
	}
	if json.Unmarshal([]byte(toolResultText(t, legacyRes)), &handle) != nil || handle.JobID == "" || handle.State != "queued" {
		t.Fatalf("legacy command_run result = %v", legacyRes)
	}
	// 既存ツール job_get / job_cancel がそのまま動く
	got := d.poll()
	if len(got) != 1 || got[0].(map[string]any)["id"] != handle.JobID {
		t.Fatalf("legacy job not dispatched: %v", got)
	}
	d.finish(handle.JobID, "succeeded", "legacy-out")
	jg := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "job_get",
		"arguments": map[string]any{"id": handle.JobID}}, nil, "job_get"))
	if jg["isError"] == true || !strings.Contains(toolResultText(t, jg), `"state":"succeeded"`) {
		t.Fatalf("legacy job_get = %v", jg)
	}
	// もう1件を job_cancel で止める
	d.beat()
	legacy2 := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "echo cancel"}}, nil, "command_run"))
	var h2 struct {
		JobID string `json:"job_id"`
	}
	json.Unmarshal([]byte(toolResultText(t, legacy2)), &h2)
	jc := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "job_cancel",
		"arguments": map[string]any{"id": h2.JobID}}, nil, "job_cancel"))
	if jc["isError"] == true {
		t.Fatalf("legacy job_cancel = %v", jc)
	}
	var st string
	e.h.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, h2.JobID).Scan(&st)
	if st != "cancelled" {
		t.Fatalf("legacy job_cancel state = %q", st)
	}

	// --- 2. Tasks 拡張を宣言すると CreateTaskResult → tasks/get → completed → tasks/result ---
	d.beat()
	created := e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "echo task"}}, tasksCaps(), "command_run")
	createRes := mcpResultMap(t, created)
	taskID := taskIDOf(t, createRes)
	if createRes["status"] != "working" || createRes["createdAt"] == "" || createRes["lastUpdatedAt"] == "" {
		t.Fatalf("CreateTaskResult = %v", createRes)
	}
	if createRes["ttlMs"].(float64) != 86400*1000 || createRes["pollIntervalMs"].(float64) != 1000 {
		t.Fatalf("ttl/poll = %v / %v", createRes["ttlMs"], createRes["pollIntervalMs"])
	}
	jobID := taskRefID(t, e, taskID)

	get := mcpResultMap(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": taskID}, tasksCaps(), taskID))
	if get["resultType"] != "complete" || get["status"] != "working" || get["taskId"] != taskID {
		t.Fatalf("tasks/get working = %v", get)
	}
	if _, has := get["result"]; has {
		t.Fatalf("working task must not carry result: %v", get)
	}
	// 未完了の tasks/result はエラー
	if code, _ := mcpErrorOf(t, e.mcpReq(aTok, "tasks/result", map[string]any{"taskId": taskID}, tasksCaps(), taskID)); code != -32000 {
		t.Fatalf("tasks/result while working code = %v", code)
	}
	// 実行中に進めると working + statusMessage が変わる
	if got := d.poll(); len(got) != 1 {
		t.Fatalf("task job not dispatched: %v", got)
	}
	get = mcpResultMap(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": taskID}, tasksCaps(), taskID))
	if get["status"] != "working" || get["statusMessage"] != "実行中" {
		t.Fatalf("tasks/get running = %v", get)
	}
	d.finish(jobID, "succeeded", "task-output-xyz")

	done := mcpResultMap(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": taskID}, tasksCaps(), taskID))
	if done["status"] != "completed" {
		t.Fatalf("tasks/get completed = %v", done)
	}
	res, _ := done["result"].(map[string]any)
	if res == nil || res["isError"] == true || !strings.Contains(toolResultText(t, res), "task-output-xyz") {
		t.Fatalf("completed result = %v", res)
	}
	sc, _ := res["structuredContent"].(map[string]any)
	if sc == nil || sc["state"] != "succeeded" || sc["job_id"] != jobID || sc["output"] != "task-output-xyz" {
		t.Fatalf("structuredContent = %v", sc)
	}
	// tasks/result も同じ結果を返す
	tr := mcpResultMap(t, e.mcpReq(aTok, "tasks/result", map[string]any{"taskId": taskID}, tasksCaps(), taskID))
	if tr["resultType"] != "complete" || !strings.Contains(toolResultText(t, tr), "task-output-xyz") {
		t.Fatalf("tasks/result = %v", tr)
	}
	// 完了後も従来の job_get で同じジョブを見られる（後方互換）
	jg = mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "job_get",
		"arguments": map[string]any{"id": jobID}}, nil, "job_get"))
	if jg["isError"] == true || !strings.Contains(toolResultText(t, jg), base64.StdEncoding.EncodeToString([]byte("task-output-xyz"))) {
		t.Fatalf("job_get after task completed = %v", jg)
	}

	// --- 3. 他人のタスクは見えない・取り消せない・一覧に出ない ---
	for _, method := range []string{"tasks/get", "tasks/result", "tasks/cancel"} {
		out := e.mcpReq(bTok, method, map[string]any{"taskId": taskID}, tasksCaps(), taskID)
		if code, _ := mcpErrorOf(t, out); code != -32602 {
			t.Fatalf("other caller %s code = %v out=%v", method, code, out)
		}
	}
	blist := mcpResultMap(t, e.mcpReq(bTok, "tasks/list", map[string]any{}, tasksCaps(), ""))
	if items, _ := blist["tasks"].([]any); len(items) != 0 {
		t.Fatalf("other caller tasks/list leaked: %v", blist)
	}
	var cnt int
	e.h.db.QueryRow(`SELECT count(*) FROM mcp_tasks WHERE owner_id=?`, b.ID).Scan(&cnt)
	if cnt != 0 {
		t.Fatalf("unexpected tasks for B: %d", cnt)
	}

	// --- 4. tasks/cancel（queued と running） ---
	d.beat()
	qTask := taskIDOf(t, mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "echo cancel-task"}}, tasksCaps(), "command_run")))
	qJob := taskRefID(t, e, qTask)
	// 他人の cancel は拒否され、ジョブは動かない
	if code, _ := mcpErrorOf(t, e.mcpReq(bTok, "tasks/cancel", map[string]any{"taskId": qTask}, tasksCaps(), qTask)); code != -32602 {
		t.Fatalf("other caller cancel code = %v", code)
	}
	e.h.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, qJob).Scan(&st)
	if st != "queued" {
		t.Fatalf("other caller cancel changed job state: %q", st)
	}
	// 所有者が取り消すとタスク・ジョブとも cancelled
	cancelOut := mcpResultMap(t, e.mcpReq(aTok, "tasks/cancel", map[string]any{"taskId": qTask}, tasksCaps(), qTask))
	if cancelOut["resultType"] != "complete" || cancelOut["status"] != "cancelled" {
		t.Fatalf("tasks/cancel = %v", cancelOut)
	}
	e.h.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, qJob).Scan(&st)
	if st != "cancelled" {
		t.Fatalf("job after task cancel = %q", st)
	}
	qGet := mcpResultMap(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": qTask}, tasksCaps(), qTask))
	if qGet["status"] != "cancelled" {
		t.Fatalf("tasks/get after cancel = %v", qGet)
	}

	// 実行中のタスクを中止すると jobs.cancel=1 が立つ
	d.beat()
	rTask := taskIDOf(t, mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "echo running-cancel"}}, tasksCaps(), "command_run")))
	rJob := taskRefID(t, e, rTask)
	if got := d.poll(); len(got) != 1 {
		t.Fatalf("running task job not dispatched: %v", got)
	}
	mcpResultMap(t, e.mcpReq(aTok, "tasks/cancel", map[string]any{"taskId": rTask}, tasksCaps(), rTask))
	var jcancel int
	e.h.db.QueryRow(`SELECT cancel FROM jobs WHERE id=?`, rJob).Scan(&jcancel)
	if jcancel != 1 {
		t.Fatalf("running job cancel flag = %d, want 1", jcancel)
	}
	rGet := mcpResultMap(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": rTask}, tasksCaps(), rTask))
	if rGet["status"] != "cancelled" {
		t.Fatalf("running task after cancel = %v", rGet)
	}

	// --- 5. 結果不明（unknown）は failed 状態 ---
	d.beat()
	fTask := taskIDOf(t, mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "echo unknown"}}, tasksCaps(), "command_run")))
	fJob := taskRefID(t, e, fTask)
	if got := d.poll(); len(got) != 1 {
		t.Fatalf("unknown-state job not dispatched: %v", got)
	}
	if w := e.jobEvents(d.token, fJob, map[string]any{"seq": 1, "state": "unknown", "stream": "stderr", "data": []byte("lost")}); w.Code != 204 {
		t.Fatalf("unknown event = %d %s", w.Code, w.Body)
	}
	fGet := mcpResultMap(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": fTask}, tasksCaps(), fTask))
	if fGet["status"] != "failed" {
		t.Fatalf("unknown job task status = %v", fGet)
	}
	ferr, _ := fGet["error"].(map[string]any)
	if ferr == nil || ferr["code"].(float64) != -32603 {
		t.Fatalf("failed task error = %v", fGet["error"])
	}
	if code, _ := mcpErrorOf(t, e.mcpReq(aTok, "tasks/result", map[string]any{"taskId": fTask}, tasksCaps(), fTask)); code != -32603 {
		t.Fatalf("tasks/result failed code = %v", code)
	}

	// ジョブが failed で終わったときは completed + isError:true（2026-07-28 の分類）
	d.beat()
	eTask := taskIDOf(t, mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "echo fail"}}, tasksCaps(), "command_run")))
	eJob := taskRefID(t, e, eTask)
	if got := d.poll(); len(got) != 1 {
		t.Fatalf("failed-state job not dispatched: %v", got)
	}
	if w := e.jobEvents(d.token, eJob, map[string]any{"seq": 1, "state": "failed", "stream": "stderr", "data": []byte(`{"code":"command_failed","message":"boom"}`)}); w.Code != 204 {
		t.Fatalf("failed event = %d %s", w.Code, w.Body)
	}
	eGet := mcpResultMap(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": eTask}, tasksCaps(), eTask))
	if eGet["status"] != "completed" {
		t.Fatalf("failed job task status = %v", eGet)
	}
	eres, _ := eGet["result"].(map[string]any)
	if eres == nil || eres["isError"] != true || !strings.Contains(toolResultText(t, eres), "boom") {
		t.Fatalf("failed job result = %v", eres)
	}

	// --- 6. tasks/list は自分のタスクだけを新しい順に返す ---
	list1 := mcpResultMap(t, e.mcpReq(aTok, "tasks/list", map[string]any{"limit": 2}, tasksCaps(), ""))
	tasks1, _ := list1["tasks"].([]any)
	if len(tasks1) != 2 {
		t.Fatalf("tasks/list limit 2 len = %d: %v", len(tasks1), list1)
	}
	next, _ := list1["nextCursor"].(string)
	if next == "" {
		t.Fatalf("tasks/list missing nextCursor: %v", list1)
	}
	seen := map[string]bool{}
	for _, raw := range tasks1 {
		id := raw.(map[string]any)["taskId"].(string)
		if id == taskID || id == qTask || id == rTask || id == fTask || id == eTask {
			seen[id] = true
		}
	}
	list2 := mcpResultMap(t, e.mcpReq(aTok, "tasks/list", map[string]any{"limit": 2, "cursor": next}, tasksCaps(), ""))
	tasks2, _ := list2["tasks"].([]any)
	if len(tasks2) == 0 {
		t.Fatalf("tasks/list page 2 empty")
	}
	for _, raw := range tasks1 {
		if raw.(map[string]any)["taskId"] == tasks2[0].(map[string]any)["taskId"] {
			t.Fatalf("tasks/list duplicated item across pages")
		}
	}
	// 別の主体のタスクは混ざらない
	all1 := mcpResultMap(t, e.mcpReq(aTok, "tasks/list", map[string]any{"limit": 200}, tasksCaps(), ""))["tasks"].([]any)
	if len(all1) < 5 {
		t.Fatalf("tasks/list all = %d, want >=5", len(all1))
	}
	// --- 7. TTL 切れの終了タスクは expired、Cleanup は期限切れを消す ---
	if _, err := e.h.db.Exec(`UPDATE mcp_tasks SET created_at=? WHERE id=?`, e.h.now().Unix()-86400-10, taskID); err != nil {
		t.Fatal(err)
	}
	if code, msg := mcpErrorOf(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": taskID}, tasksCaps(), taskID)); code != -32602 || !strings.Contains(msg, "expired") {
		t.Fatalf("expired task get = %v %q", code, msg)
	}
	// 期限切れの行は消えている
	var n int
	e.h.db.QueryRow(`SELECT count(*) FROM mcp_tasks WHERE id=?`, taskID).Scan(&n)
	if n != 0 {
		t.Fatalf("expired task row still exists: %d", n)
	}
	// 終了済みのタスクを古くして Cleanup で消える
	if _, err := e.h.db.Exec(`UPDATE mcp_tasks SET created_at=? WHERE id=?`, e.h.now().Unix()-86400-10, qTask); err != nil {
		t.Fatal(err)
	}
	e.h.Cleanup()
	e.h.db.QueryRow(`SELECT count(*) FROM mcp_tasks WHERE id=?`, qTask).Scan(&n)
	if n != 0 {
		t.Fatalf("Cleanup left expired task row: %d", n)
	}
}

func TestMCPTasksAITaskAndTransfers(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	ai := e.principal("task-async", "ai")
	tok := e.token(ai)
	e.grant(ai.ID, `[{"permission":"device.view","effect":"allow"},{"permission":"cmd.run","effect":"allow"},
		{"permission":"file.write","effect":"allow"},{"permission":"file.read","effect":"allow"},{"permission":"ai.invoke","effect":"allow"}]`)

	// --- ai_task ---
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "k" {
			w.WriteHeader(400)
			return
		}
		w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ai-task-answer"}]}}]}`))
	}))
	defer fake.Close()
	e.h.GeminiKey, e.h.GeminiModel, e.h.geminiBase = "k", "m", fake.URL+"/"

	created := mcpResultMap(t, e.mcpReq(tok, "tools/call", map[string]any{"name": "ai_task",
		"arguments": map[string]any{"prompt": "hi"}}, tasksCaps(), "ai_task"))
	aiTaskID := taskIDOf(t, created)
	aiRef := taskRefID(t, e, aiTaskID)
	for i := 0; ; i++ {
		var state string
		e.h.db.QueryRow(`SELECT state FROM ai_tasks WHERE id=?`, aiRef).Scan(&state)
		if state != "running" {
			break
		}
		if i > 300 {
			t.Fatal("ai_task did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	get := mcpResultMap(t, e.mcpReq(tok, "tasks/get", map[string]any{"taskId": aiTaskID}, tasksCaps(), aiTaskID))
	if get["status"] != "completed" {
		t.Fatalf("ai_task task status = %v", get)
	}
	res := get["result"].(map[string]any)
	if !strings.Contains(toolResultText(t, res), "ai-task-answer") {
		t.Fatalf("ai_task result = %v", res)
	}
	// 従来の ai_result ツールでも同じ依頼を読める
	air := mcpResultMap(t, e.mcpReq(tok, "tools/call", map[string]any{"name": "ai_result",
		"arguments": map[string]any{"id": aiRef}}, nil, "ai_result"))
	if air["isError"] == true || !strings.Contains(toolResultText(t, air), "ai-task-answer") {
		t.Fatalf("legacy ai_result = %v", air)
	}

	// --- ai_task のキャンセル ---
	block := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(block)
	e.h.geminiBase = slow.URL + "/"
	cTask := taskIDOf(t, mcpResultMap(t, e.mcpReq(tok, "tools/call", map[string]any{"name": "ai_task",
		"arguments": map[string]any{"prompt": "slow"}}, tasksCaps(), "ai_task")))
	cRef := taskRefID(t, e, cTask)
	for i := 0; ; i++ {
		var state string
		e.h.db.QueryRow(`SELECT state FROM ai_tasks WHERE id=?`, cRef).Scan(&state)
		if state == "running" {
			break
		}
		if i > 300 {
			t.Fatal("slow ai_task never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cc := mcpResultMap(t, e.mcpReq(tok, "tasks/cancel", map[string]any{"taskId": cTask}, tasksCaps(), cTask))
	if cc["status"] != "cancelled" {
		t.Fatalf("ai_task cancel = %v", cc)
	}
	var aiState string
	e.h.db.QueryRow(`SELECT state FROM ai_tasks WHERE id=?`, cRef).Scan(&aiState)
	if aiState != "cancelled" {
		t.Fatalf("ai_tasks state after cancel = %q", aiState)
	}

	// --- device_file_to_hub（file_push） ---
	e.h.GeminiKey, e.h.GeminiModel, e.h.geminiBase = "", "", geminiURL
	data := []byte("hello-transfer-data")
	sum := sha256.Sum256(data)
	hexSum := hex.EncodeToString(sum[:])
	rep, _ := json.Marshal(map[string]any{"sha256": hexSum, "size": len(data)})

	d.beat()
	pushRes := mcpResultMap(t, e.mcpReq(tok, "tools/call", map[string]any{"name": "device_file_to_hub",
		"arguments": map[string]any{"device_id": d.id, "path": "C:/work/push.txt", "name": "pushed.txt"}}, tasksCaps(), "device_file_to_hub"))
	pTask := taskIDOf(t, pushRes)
	pJob := taskRefID(t, e, pTask)
	got := d.poll()
	if len(got) != 1 || got[0].(map[string]any)["kind"] != "file_push" {
		t.Fatalf("push job not dispatched: %v", got)
	}
	if w := e.raw("PUT", "/agent/v1/jobs/"+pJob+"/content", d.token, data); w.Code != 204 {
		t.Fatalf("push content: %d %s", w.Code, w.Body)
	}
	if w := e.jobEvents(d.token, pJob, map[string]any{"seq": 1, "state": "succeeded", "stream": "stdout", "data": []byte(rep)}); w.Code != 204 {
		t.Fatalf("push finish: %d %s", w.Code, w.Body)
	}
	pGet := mcpResultMap(t, e.mcpReq(tok, "tasks/get", map[string]any{"taskId": pTask}, tasksCaps(), pTask))
	if pGet["status"] != "completed" {
		t.Fatalf("push task = %v", pGet)
	}
	psc := pGet["result"].(map[string]any)["structuredContent"].(map[string]any)
	if psc["state"] != "succeeded" || psc["output"] == "" || !strings.Contains(psc["output"].(string), hexSum) {
		t.Fatalf("push result structured = %v", psc)
	}

	// --- device_file_from_hub（file_pull） ---
	fid := e.uploadSmall(tok, "pull.txt", data)
	d.beat()
	pullRes := mcpResultMap(t, e.mcpReq(tok, "tools/call", map[string]any{"name": "device_file_from_hub",
		"arguments": map[string]any{"device_id": d.id, "file_id": fid, "path": "C:/out/pull.txt"}}, tasksCaps(), "device_file_from_hub"))
	pullTask := taskIDOf(t, pullRes)
	pullJob := taskRefID(t, e, pullTask)
	got = d.poll()
	if len(got) != 1 || got[0].(map[string]any)["kind"] != "file_pull" {
		t.Fatalf("pull job not dispatched: %v", got)
	}
	if w := e.raw("GET", "/agent/v1/jobs/"+pullJob+"/content", d.token, nil); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatalf("pull content: %d %d", w.Code, len(w.Body.Bytes()))
	}
	if w := e.jobEvents(d.token, pullJob, map[string]any{"seq": 1, "state": "succeeded", "stream": "stdout", "data": []byte(rep)}); w.Code != 204 {
		t.Fatalf("pull finish: %d %s", w.Code, w.Body)
	}
	pullGet := mcpResultMap(t, e.mcpReq(tok, "tasks/get", map[string]any{"taskId": pullTask}, tasksCaps(), pullTask))
	if pullGet["status"] != "completed" {
		t.Fatalf("pull task = %v", pullGet)
	}
	// 従来の device_file_to_hub（宣言なし）は job_id を返すだけ
	d.beat()
	legacyPush := mcpResultMap(t, e.mcpReq(tok, "tools/call", map[string]any{"name": "device_file_to_hub",
		"arguments": map[string]any{"device_id": d.id, "path": "C:/work/push.txt", "name": "legacy.txt"}}, nil, "device_file_to_hub"))
	if legacyPush["resultType"] != "complete" || !strings.Contains(toolResultText(t, legacyPush), "job_id") {
		t.Fatalf("legacy device_file_to_hub = %v", legacyPush)
	}
}
