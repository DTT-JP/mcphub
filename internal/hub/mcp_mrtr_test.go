package hub

import (
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func elicitCaps() map[string]any {
	return map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}
}

func tasksAndElicitCaps() map[string]any {
	return map[string]any{
		"extensions":  map[string]any{mcpTasksExtension: map[string]any{}},
		"elicitation": map[string]any{"form": map[string]any{}},
	}
}

func countRowsOf(e *env, table, where string) int {
	e.t.Helper()
	var n int
	q := `SELECT count(*) FROM ` + table
	if where != "" {
		q += ` WHERE ` + where
	}
	if err := e.h.db.QueryRow(q).Scan(&n); err != nil {
		e.t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func mrtrPayload(t *testing.T, state string) map[string]any {
	t.Helper()
	parts := strings.Split(state, ".")
	if len(parts) != 2 {
		t.Fatalf("requestState is not payload.sig: %q", state)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("requestState payload: %v", err)
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		t.Fatalf("requestState payload JSON: %s", raw)
	}
	return m
}

func TestMCPMRTRMissingArgsElicitation(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	a, b := e.principal("mrtr-a", "ai"), e.principal("mrtr-b", "ai")
	aTok, bTok := e.token(a), e.token(b)
	e.grant(a.ID, `[{"permission":"device.view","effect":"allow"},{"permission":"cmd.run","effect":"allow"}]`)

	// Elicitation 非対応のクライアントは従来どおりエラー（入力は尋ねない）
	d.beat()
	noCap := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id}}, nil, "command_run"))
	if noCap["resultType"] != "complete" || noCap["isError"] != true {
		t.Fatalf("without elicitation cap = %v", noCap)
	}
	if n := countRowsOf(e, "jobs", ""); n != 0 {
		t.Fatalf("jobs created without command: %d", n)
	}

	// 必須引数 command が無い → input_required（elicitation/create の form）
	first := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id}}, elicitCaps(), "command_run"))
	if first["resultType"] != "input_required" {
		t.Fatalf("missing arg result = %v", first)
	}
	if _, has := first["taskId"]; has {
		t.Fatalf("MRTR sync input_required must not be a task: %v", first)
	}
	state, _ := first["requestState"].(string)
	if state == "" {
		t.Fatalf("missing requestState: %v", first)
	}
	ir := first["inputRequests"].(map[string]any)["input"].(map[string]any)
	if ir["method"] != "elicitation/create" {
		t.Fatalf("inputRequest method = %v", ir["method"])
	}
	params := ir["params"].(map[string]any)
	schema := params["requestedSchema"].(map[string]any)
	props := schema["properties"].(map[string]any)
	if params["mode"] != "form" || props["command"] == nil || props["command"].(map[string]any)["type"] != "string" {
		t.Fatalf("elicitation params = %v", params)
	}
	// requestState には引数の値そのもの（端末ID）を入れない
	payload := mrtrPayload(t, state)
	if _, has := payload["command"]; has {
		t.Fatalf("requestState carried command value: %v", payload)
	}
	if dg, _ := payload["d"].(string); len(dg) != 64 {
		t.Fatalf("requestState digest = %v", payload["d"])
	}
	if n := countRowsOf(e, "jobs", ""); n != 0 {
		t.Fatalf("job created before elicitation was answered: %d", n)
	}

	// 空の content で再試行すると、同じ不足を新しい requestState で尋ね直す
	again := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{
		"name": "command_run", "arguments": map[string]any{"device_id": d.id},
		"requestState": state, "inputResponses": map[string]any{"input": map[string]any{"action": "accept", "content": map[string]any{}}},
	}, elicitCaps(), "command_run"))
	if again["resultType"] != "input_required" {
		t.Fatalf("partial response result = %v", again)
	}
	if again["requestState"] == state {
		t.Fatalf("requestState was reused")
	}

	// 正しく答えると従来のツール結果（202 の job ハンドル）へ進む
	resp := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{
		"name": "command_run", "arguments": map[string]any{"device_id": d.id},
		"requestState": state,
		"inputResponses": map[string]any{"input": map[string]any{
			"action": "accept", "content": map[string]any{"command": "echo via-mrtr"},
		}},
	}, elicitCaps(), "command_run"))
	if resp["resultType"] != "complete" || resp["isError"] == true {
		t.Fatalf("accepted retry result = %v", resp)
	}
	var handle struct {
		JobID   string `json:"job_id"`
		State   string `json:"state"`
		Approve string `json:"approval_id"`
	}
	if json.Unmarshal([]byte(toolResultText(t, resp)), &handle) != nil || handle.JobID == "" || handle.State != "queued" || handle.Approve != "" {
		t.Fatalf("retry handle = %v / %s", handle, toolResultText(t, resp))
	}
	var argsRaw string
	if err := e.h.db.QueryRow(`SELECT args FROM jobs WHERE id=?`, handle.JobID).Scan(&argsRaw); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(argsRaw, "echo via-mrtr") {
		t.Fatalf("elicited command not applied: %s", argsRaw)
	}

	// 拒否（decline）なら実行しない
	d.beat()
	first2 := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id}}, elicitCaps(), "command_run"))
	declined := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{
		"name": "command_run", "arguments": map[string]any{"device_id": d.id},
		"requestState": first2["requestState"],
		"inputResponses": map[string]any{"input": map[string]any{
			"action": "decline",
		}},
	}, elicitCaps(), "command_run"))
	if declined["resultType"] != "complete" || declined["isError"] != true {
		t.Fatalf("declined result = %v", declined)
	}
	if n := countRowsOf(e, "jobs", ""); n != 1 {
		t.Fatalf("declined elicitation created a job: %d", n)
	}

	// requestState の改ざん・別主体・別ツール・期限切れは -32602
	tampered := state[:len(state)-2] + "AA"
	if code, _ := mcpErrorOf(t, e.mcpReq(aTok, "tools/call", map[string]any{
		"name": "command_run", "arguments": map[string]any{"device_id": d.id},
		"requestState":   tampered,
		"inputResponses": map[string]any{"input": map[string]any{"action": "accept", "content": map[string]any{"command": "x"}}},
	}, elicitCaps(), "command_run")); code != -32602 {
		t.Fatalf("tampered requestState code = %v", code)
	}
	if code, _ := mcpErrorOf(t, e.mcpReq(bTok, "tools/call", map[string]any{
		"name": "command_run", "arguments": map[string]any{"device_id": d.id},
		"requestState":   state,
		"inputResponses": map[string]any{"input": map[string]any{"action": "accept", "content": map[string]any{"command": "x"}}},
	}, elicitCaps(), "command_run")); code != -32602 {
		t.Fatalf("other principal requestState code = %v", code)
	}
	if code, _ := mcpErrorOf(t, e.mcpReq(aTok, "tools/call", map[string]any{
		"name": "ai_task", "arguments": map[string]any{"prompt": "hi"},
		"requestState":   state,
		"inputResponses": map[string]any{"input": map[string]any{"action": "accept", "content": map[string]any{"prompt": "hi"}}},
	}, elicitCaps(), "ai_task")); code != -32602 {
		t.Fatalf("other tool requestState code = %v", code)
	}
	// 期限切れ
	d.beat()
	expFirst := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id}}, elicitCaps(), "command_run"))
	e.clock.add(time.Duration(e.h.setting("mcp_mrtr_state_sec")+5) * time.Second)
	if code, msg := mcpErrorOf(t, e.mcpReq(aTok, "tools/call", map[string]any{
		"name": "command_run", "arguments": map[string]any{"device_id": d.id},
		"requestState":   expFirst["requestState"],
		"inputResponses": map[string]any{"input": map[string]any{"action": "accept", "content": map[string]any{"command": "x"}}},
	}, elicitCaps(), "command_run")); code != -32602 || !strings.Contains(msg, "expired") {
		t.Fatalf("expired requestState = %v %q", code, msg)
	}
}

func TestMCPMRTRConfirmAndOwnerApprovalBoundary(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	ai := e.principal("mrtr-confirm", "ai")
	tok := e.token(ai)
	e.grant(ai.ID, `[{"permission":"device.view","effect":"allow"},{"permission":"cmd.run","effect":"allow"},{"permission":"cmd.admin","effect":"allow"}]`)

	// 昇格コマンドは cmd.admin が allow でもオーナー承認が必要（既存の権限境界）
	d.beat()
	first := mcpResultMap(t, e.mcpReq(tok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "net user", "elevated": true}}, elicitCaps(), "command_run"))
	if first["resultType"] != "input_required" {
		t.Fatalf("elevated command result = %v", first)
	}
	ir := first["inputRequests"].(map[string]any)["confirm"].(map[string]any)
	params := ir["params"].(map[string]any)
	schema := params["requestedSchema"].(map[string]any)
	if params["mode"] != "form" || schema["properties"].(map[string]any)["confirm"].(map[string]any)["type"] != "boolean" {
		t.Fatalf("confirm schema = %v", params)
	}
	state, _ := first["requestState"].(string)
	// requestState にコマンド本文が入らない
	raw, _ := base64.RawURLEncoding.DecodeString(strings.Split(state, ".")[0])
	if strings.Contains(string(raw), "net user") {
		t.Fatalf("requestState leaked command: %s", raw)
	}
	// 同意するまでジョブも承認依頼も作らない
	if n := countRowsOf(e, "jobs", ""); n != 0 {
		t.Fatalf("job created before requester confirmation: %d", n)
	}
	if n := countRowsOf(e, "approvals", ""); n != 0 {
		t.Fatalf("approval requested before requester confirmation: %d", n)
	}

	// confirm=false なら実行しない
	deny := mcpResultMap(t, e.mcpReq(tok, "tools/call", map[string]any{
		"name": "command_run", "arguments": map[string]any{"device_id": d.id, "command": "net user", "elevated": true},
		"requestState": state,
		"inputResponses": map[string]any{"confirm": map[string]any{
			"action": "accept", "content": map[string]any{"confirm": false},
		}},
	}, elicitCaps(), "command_run"))
	if deny["resultType"] != "complete" || deny["isError"] != true {
		t.Fatalf("confirm=false result = %v", deny)
	}
	if countRowsOf(e, "jobs", "") != 0 || countRowsOf(e, "approvals", "") != 0 {
		t.Fatalf("confirm=false created job/approval")
	}

	// confirm=true で初めてジョブとオーナー承認依頼が作られる（承認は省略されない）
	okRes := mcpResultMap(t, e.mcpReq(tok, "tools/call", map[string]any{
		"name": "command_run", "arguments": map[string]any{"device_id": d.id, "command": "net user", "elevated": true},
		"requestState": state,
		"inputResponses": map[string]any{"confirm": map[string]any{
			"action": "accept", "content": map[string]any{"confirm": true},
		}},
	}, elicitCaps(), "command_run"))
	if okRes["resultType"] != "complete" || okRes["isError"] == true {
		t.Fatalf("confirm=true result = %v", okRes)
	}
	var handle struct {
		JobID      string `json:"job_id"`
		State      string `json:"state"`
		ApprovalID string `json:"approval_id"`
	}
	if json.Unmarshal([]byte(toolResultText(t, okRes)), &handle) != nil || handle.JobID == "" || handle.State != "awaiting_approval" || handle.ApprovalID == "" {
		t.Fatalf("confirm=true handle = %+v / %s", handle, toolResultText(t, okRes))
	}
	if countRowsOf(e, "jobs", "state='awaiting_approval'") != 1 || countRowsOf(e, "approvals", "state='pending'") != 1 {
		t.Fatalf("expected awaiting_approval job and pending owner approval")
	}
	// オーナーが許可するまで実行されない
	d.beat()
	if jobs, _ := e.h.dispatch(d.id); len(jobs) != 0 {
		t.Fatalf("job dispatched before owner approval: %v", jobs)
	}
	e.reauth()
	e.want(204, "POST", "/api/admin/approvals/"+handle.ApprovalID, e.admin, `{"decision":"allow"}`)
	if jobs, _ := e.h.dispatch(d.id); len(jobs) != 1 {
		t.Fatalf("job not dispatched after owner approval: %v", jobs)
	}

	// Elicitation 非対応なら従来どおり即座に承認待ちのジョブになる（確認は尋ねない）
	d.beat()
	legacy := mcpResultMap(t, e.mcpReq(tok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "whoami", "elevated": true}}, nil, "command_run"))
	if legacy["resultType"] != "complete" || legacy["isError"] == true {
		t.Fatalf("legacy elevated result = %v", legacy)
	}
	if !strings.Contains(toolResultText(t, legacy), "awaiting_approval") {
		t.Fatalf("legacy elevated handle = %s", toolResultText(t, legacy))
	}

	// 権限がない（cmd.admin が拒否）なら確認を出さず拒否のまま
	noPerm := e.principal("mrtr-noperm", "ai")
	noTok := e.token(noPerm)
	e.grant(noPerm.ID, `[{"permission":"device.view","effect":"allow"},{"permission":"cmd.run","effect":"allow"},{"permission":"cmd.admin","effect":"deny"}]`)
	d.beat()
	denied := mcpResultMap(t, e.mcpReq(noTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "net user", "elevated": true}}, elicitCaps(), "command_run"))
	if denied["resultType"] != "complete" || denied["isError"] != true {
		t.Fatalf("denied elevated result = %v", denied)
	}
}

func TestMCPMRTRTaskInputRequired(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	a, b := e.principal("mrtr-task-a", "ai"), e.principal("mrtr-task-b", "ai")
	aTok, bTok := e.token(a), e.token(b)
	e.grant(a.ID, `[{"permission":"device.view","effect":"allow"},{"permission":"cmd.run","effect":"allow"},{"permission":"cmd.admin","effect":"allow"}]`)

	jobsBefore := countRowsOf(e, "jobs", "")
	apprBefore := countRowsOf(e, "approvals", "")

	// Tasks + Elicitation 対応: 昇格コマンドは input_required のタスクになる（まだ下地を作らない）
	d.beat()
	created := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "net user", "elevated": true}}, tasksAndElicitCaps(), "command_run"))
	taskID := taskIDOf(t, created)
	if created["status"] != "input_required" {
		t.Fatalf("CreateTaskResult status = %v", created)
	}
	if created["inputRequests"].(map[string]any)["confirm"] == nil {
		t.Fatalf("CreateTaskResult missing confirm inputRequests: %v", created)
	}
	if countRowsOf(e, "jobs", "") != jobsBefore || countRowsOf(e, "approvals", "") != apprBefore {
		t.Fatalf("input_required task created underlying job/approval too early")
	}
	get := mcpResultMap(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": taskID}, tasksAndElicitCaps(), taskID))
	if get["status"] != "input_required" || get["inputRequests"].(map[string]any)["confirm"] == nil {
		t.Fatalf("tasks/get input_required = %v", get)
	}
	// 他人は tasks/update できない
	if code, _ := mcpErrorOf(t, e.mcpReq(bTok, "tasks/update", map[string]any{
		"taskId": taskID,
		"inputResponses": map[string]any{"confirm": map[string]any{
			"action": "accept", "content": map[string]any{"confirm": true},
		}},
	}, tasksAndElicitCaps(), taskID)); code != -32602 {
		t.Fatalf("other caller tasks/update code = %v", code)
	}
	if countRowsOf(e, "jobs", "") != jobsBefore {
		t.Fatalf("other caller update created a job")
	}

	// 同意すると下地のジョブとオーナー承認依頼ができる
	upd := mcpResultMap(t, e.mcpReq(aTok, "tasks/update", map[string]any{
		"taskId": taskID,
		"inputResponses": map[string]any{"confirm": map[string]any{
			"action": "accept", "content": map[string]any{"confirm": true},
		}},
	}, tasksAndElicitCaps(), taskID))
	if upd["resultType"] != "complete" {
		t.Fatalf("tasks/update ack = %v", upd)
	}
	if countRowsOf(e, "jobs", "state='awaiting_approval'") != 1 || countRowsOf(e, "approvals", "state='pending'") != 1 {
		t.Fatalf("owner approval flow not preserved after tasks/update accept")
	}
	after := mcpResultMap(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": taskID}, tasksAndElicitCaps(), taskID))
	if after["status"] != "working" || after["statusMessage"] != "オーナーの承認待ち" {
		t.Fatalf("tasks/get after accept = %v", after)
	}
	if _, has := after["inputRequests"]; has {
		t.Fatalf("inputRequests not cleared after accept: %v", after)
	}
	jobID := taskRefID(t, e, taskID)
	if countRowsOf(e, "jobs", "id='"+jobID+"' AND state='awaiting_approval'") != 1 {
		t.Fatalf("task job not linked: ref_id=%s", jobID)
	}

	// 拒否（decline）ならタスクは cancelled になり、下地は作られない
	d.beat()
	declTask := taskIDOf(t, mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "net user", "elevated": true}}, tasksAndElicitCaps(), "command_run")))
	jobsNow := countRowsOf(e, "jobs", "")
	apprNow := countRowsOf(e, "approvals", "")
	mcpResultMap(t, e.mcpReq(aTok, "tasks/update", map[string]any{
		"taskId": declTask,
		"inputResponses": map[string]any{"confirm": map[string]any{
			"action": "decline",
		}},
	}, tasksAndElicitCaps(), declTask))
	declGet := mcpResultMap(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": declTask}, tasksAndElicitCaps(), declTask))
	if declGet["status"] != "cancelled" {
		t.Fatalf("declined task = %v", declGet)
	}
	if countRowsOf(e, "jobs", "") != jobsNow || countRowsOf(e, "approvals", "") != apprNow {
		t.Fatalf("declined task created job/approval")
	}

	// tasks/cancel で input_required のタスクを取り消せる（下地は作られない）
	d.beat()
	cancelTask := taskIDOf(t, mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "net user", "elevated": true}}, tasksAndElicitCaps(), "command_run")))
	mcpResultMap(t, e.mcpReq(aTok, "tasks/cancel", map[string]any{"taskId": cancelTask}, tasksAndElicitCaps(), cancelTask))
	cancelGet := mcpResultMap(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": cancelTask}, tasksAndElicitCaps(), cancelTask))
	if cancelGet["status"] != "cancelled" {
		t.Fatalf("input_required cancel = %v", cancelGet)
	}
	if countRowsOf(e, "jobs", "") != jobsNow || countRowsOf(e, "approvals", "") != apprNow {
		t.Fatalf("cancelled input_required task created job/approval")
	}

	// 確認の期限切れ（mcp_task_confirm_sec）は下地を作らずに cancelled
	d.beat()
	expTask := taskIDOf(t, mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "net user", "elevated": true}}, tasksAndElicitCaps(), "command_run")))
	e.clock.add(time.Duration(e.h.setting("mcp_task_confirm_sec")+5) * time.Second)
	expGet := mcpResultMap(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": expTask}, tasksAndElicitCaps(), expTask))
	if expGet["status"] != "cancelled" || !strings.Contains(expGet["statusMessage"].(string), "期限") {
		t.Fatalf("expired input_required task = %v", expGet)
	}
	if countRowsOf(e, "jobs", "") != jobsNow || countRowsOf(e, "approvals", "") != apprNow {
		t.Fatalf("expired input_required task created job/approval")
	}

	// Elicitation 非対応（Tasks だけ対応）のクライアントには inputRequests を送らない
	d.beat()
	noElicit := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "whoami", "elevated": true}}, tasksCaps(), "command_run"))
	if noElicit["resultType"] != "task" || noElicit["status"] != "working" {
		t.Fatalf("tasks-only elevated result = %v", noElicit)
	}
	if _, has := noElicit["inputRequests"]; has {
		t.Fatalf("inputRequests sent without elicitation capability: %v", noElicit)
	}

	// 必須引数不足はタスクを作る前に同期的に尋ねる（Tasks + Elicitation）
	d.beat()
	miss := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id}}, tasksAndElicitCaps(), "command_run"))
	if miss["resultType"] != "input_required" || miss["taskId"] != nil {
		t.Fatalf("task client missing args = %v", miss)
	}
	filled := mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{
		"name": "command_run", "arguments": map[string]any{"device_id": d.id},
		"requestState": miss["requestState"],
		"inputResponses": map[string]any{"input": map[string]any{
			"action": "accept", "content": map[string]any{"command": "echo filled"},
		}},
	}, tasksAndElicitCaps(), "command_run"))
	if filled["resultType"] != "task" || filled["status"] != "working" {
		t.Fatalf("after missing args filled = %v", filled)
	}

	// 同意しても緊急停止は破れない（tasks/update 時に権限を判定し直す）
	d.beat()
	stopTask := taskIDOf(t, mcpResultMap(t, e.mcpReq(aTok, "tools/call", map[string]any{"name": "command_run",
		"arguments": map[string]any{"device_id": d.id, "command": "net user", "elevated": true}}, tasksAndElicitCaps(), "command_run")))
	e.reauth()
	stopID := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"permission","target":"cmd.run"}`)["id"].(string)
	jobsBeforeStop := countRowsOf(e, "jobs", "")
	mcpResultMap(t, e.mcpReq(aTok, "tasks/update", map[string]any{
		"taskId": stopTask,
		"inputResponses": map[string]any{"confirm": map[string]any{
			"action": "accept", "content": map[string]any{"confirm": true},
		}},
	}, tasksAndElicitCaps(), stopTask))
	stopGet := mcpResultMap(t, e.mcpReq(aTok, "tasks/get", map[string]any{"taskId": stopTask}, tasksAndElicitCaps(), stopTask))
	if stopGet["status"] != "completed" || stopGet["result"].(map[string]any)["isError"] != true {
		t.Fatalf("stopped task update = %v", stopGet)
	}
	if countRowsOf(e, "jobs", "") != jobsBeforeStop {
		t.Fatalf("stop was bypassed by tasks/update consent")
	}
	e.want(204, "DELETE", "/api/admin/stops/"+stopID, e.admin, "")
}

// 既存 DB（mcp_tasks が無い・列が少ない）を開いても移行できる。
func TestOpenMigratesOldDBForMCPTasks(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "old.db")
	h, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`DROP TABLE mcp_tasks; DROP TABLE hub_meta;`); err != nil {
		t.Fatal(err)
	}
	h.Close()

	h2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen old db: %v", err)
	}
	defer h2.Close()
	var n int
	if err := h2.db.QueryRow(`SELECT count(*) FROM pragma_table_info('mcp_tasks') WHERE name IN('input_requests','pending_tool','pending_args','input_expires_at')`).Scan(&n); err != nil || n != 4 {
		t.Fatalf("mcp_tasks columns after migration = %d (err %v)", n, err)
	}
	var key string
	if err := h2.db.QueryRow(`SELECT value FROM hub_meta WHERE key='mrtr_state_key'`).Scan(&key); err != nil || key == "" {
		t.Fatalf("mrtr_state_key missing: %q (err %v)", key, err)
	}
	// ref_id='' の input_required タスクは複数作れる（部分ユニークインデックス）
	for _, id := range []string{"task_a", "task_b"} {
		if _, err := h2.db.Exec(`INSERT INTO mcp_tasks(id,owner_id,tool,ref_kind,ref_id,state,created_at,updated_at) VALUES(?,?,?,'job','','input_required',0,0)`,
			id, "owner", "command_run"); err != nil {
			t.Fatalf("insert pending task %s: %v", id, err)
		}
	}
}
