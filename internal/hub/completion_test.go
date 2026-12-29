package hub

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func completionParams(refType, name, uri, arg, val string) map[string]any {
	ref := map[string]any{"type": refType}
	if name != "" {
		ref["name"] = name
	}
	if uri != "" {
		ref["uri"] = uri
	}
	return map[string]any{
		"ref":      ref,
		"argument": map[string]any{"name": arg, "value": val},
	}
}

func completionValues(t *testing.T, out map[string]any) (vals []string, total int, hasMore bool) {
	t.Helper()
	res := mcpResultMap(t, out)
	comp, ok := res["completion"].(map[string]any)
	if !ok {
		t.Fatalf("missing completion: %v", res)
	}
	raw, _ := comp["values"].([]any)
	vals = make([]string, 0, len(raw))
	for _, v := range raw {
		s, _ := v.(string)
		vals = append(vals, s)
	}
	if n, ok := comp["total"].(float64); ok {
		total = int(n)
	}
	hasMore, _ = comp["hasMore"].(bool)
	return vals, total, hasMore
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestMCPCompletionComplete(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	a, b := e.principal("comp-a", "ai"), e.principal("comp-b", "ai")
	aTok, bTok := e.token(a), e.token(b)
	e.clock.add(time.Minute)

	// guides/{guide_id}: 前方一致（大文字小文字を無視）
	out := e.mcpRPC(aTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://guides/{guide_id}", "guide_id", "us"))
	vals, total, hasMore := completionValues(t, out)
	if len(vals) != 1 || vals[0] != "usage_guide" || total != 1 || hasMore {
		t.Fatalf("guide_id completion = %v total=%d hasMore=%v", vals, total, hasMore)
	}
	if _, hasTTL := mcpResultMap(t, out)["ttlMs"]; hasTTL {
		t.Error("completion result must not carry ttlMs")
	}
	vals, _, _ = completionValues(t, e.mcpRPC(aTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://guides/{guide_id}", "guide_id", "US")))
	if len(vals) != 1 || vals[0] != "usage_guide" {
		t.Fatalf("case-insensitive completion = %v", vals)
	}

	// ref/prompt: goal は自由文なので空、未定義の引数や未知の prompt は -32602
	vals, total, hasMore = completionValues(t, e.mcpRPC(aTok, true, "completion/complete", completionParams("ref/prompt", "mail", "", "goal", "何か")))
	if len(vals) != 0 || total != 0 || hasMore {
		t.Fatalf("goal completion = %v total=%d hasMore=%v", vals, total, hasMore)
	}
	for name, params := range map[string]map[string]any{
		"prompt unknown arg":  completionParams("ref/prompt", "mail", "", "device_id", ""),
		"prompt unknown name": completionParams("ref/prompt", "no_such_prompt", "", "goal", ""),
		"invalid ref type":    completionParams("ref/tool", "mail", "", "goal", ""),
		"unknown template":    completionParams("ref/resource", "", "mcphub://evil/{x}", "x", ""),
		"wrong template arg":  completionParams("ref/resource", "", "mcphub://jobs/{id}", "file_id", ""),
	} {
		if code := mcpErrCode(e.mcpRPC(aTok, true, "completion/complete", params)); code != -32602 {
			t.Errorf("%s: error code = %v, want -32602", name, code)
		}
	}

	// jobs/{id}: 自分のジョブだけ・他人のジョブは返さない
	now := e.clock.now().Unix()
	for _, j := range []struct{ id, req string }{
		{"job-a-1", a.ID}, {"job-a-2", a.ID}, {"job-b-1", b.ID},
	} {
		if _, err := e.h.db.Exec(`INSERT INTO jobs(id,device_id,requester_id,kind,args,state,created_at,updated_at) VALUES(?,?,?,'command','{}','succeeded',?,?)`, j.id, d.id, j.req, now, now); err != nil {
			t.Fatal(err)
		}
	}
	vals, total, _ = completionValues(t, e.mcpRPC(aTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://jobs/{id}", "id", "job-")))
	if !containsStr(vals, "job-a-1") || !containsStr(vals, "job-a-2") || containsStr(vals, "job-b-1") || total != 2 {
		t.Fatalf("job completion leaked or missing: %v total=%d", vals, total)
	}
	vals, _, _ = completionValues(t, e.mcpRPC(aTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://jobs/{id}", "id", "JOB-A-1")))
	if len(vals) != 1 || vals[0] != "job-a-1" {
		t.Fatalf("job prefix completion = %v", vals)
	}

	// 100件上限と hasMore/total
	for i := 0; i < 120; i++ {
		id := fmt.Sprintf("comp-%03d", i)
		if _, err := e.h.db.Exec(`INSERT INTO jobs(id,device_id,requester_id,kind,args,state,created_at,updated_at) VALUES(?,?,?,'command','{}','succeeded',?,?)`, id, d.id, a.ID, now, now); err != nil {
			t.Fatal(err)
		}
	}
	vals, total, hasMore = completionValues(t, e.mcpRPC(aTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://jobs/{id}", "id", "comp-")))
	if len(vals) != maxCompletionValues || total != 120 || !hasMore {
		t.Fatalf("completion limit = len %d total %d hasMore %v", len(vals), total, hasMore)
	}

	// files/{file_id}: 権限のない相手には受け取った添付だけ、file.read があれば全ファイル
	e.putGrants(a.ID, 1, `[{"permission":"file.write","effect":"allow"}]`)
	f1 := e.uploadSmall(aTok, "comp1.txt", []byte("one"))
	f2 := e.uploadSmall(aTok, "comp2.txt", []byte("two"))
	vals, _, _ = completionValues(t, e.mcpRPC(bTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://files/{file_id}", "file_id", "")))
	if len(vals) != 0 {
		t.Fatalf("b must not see files before attachment: %v", vals)
	}
	e.putGrants(a.ID, 2, `[{"permission":"file.write","effect":"allow"},{"permission":"file.read","effect":"allow"}]`)
	e.want(201, "POST", "/api/v1/mail", aTok, `{"to":["`+b.ID+`"],"subject":"添付","body":"どうぞ","attachment_ids":["`+f1+`"]}`)
	vals, _, _ = completionValues(t, e.mcpRPC(bTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://files/{file_id}", "file_id", "")))
	if len(vals) != 1 || vals[0] != f1 {
		t.Fatalf("b attachment completion = %v", vals)
	}
	e.putGrants(b.ID, 1, `[{"permission":"file.read","effect":"allow"}]`)
	vals, _, _ = completionValues(t, e.mcpRPC(bTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://files/{file_id}", "file_id", "")))
	if !containsStr(vals, f1) || !containsStr(vals, f2) {
		t.Fatalf("b file.read completion = %v", vals)
	}

	// devices/{device_id}: device.view がなければ空、あれば見える端末だけ。端末停止中は隠れる
	vals, _, _ = completionValues(t, e.mcpRPC(aTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://devices/{device_id}", "device_id", "")))
	if len(vals) != 0 {
		t.Fatalf("a must not see devices without device.view: %v", vals)
	}
	e.putGrants(a.ID, 3, `[{"permission":"file.write","effect":"allow"},{"permission":"file.read","effect":"allow"},{"permission":"device.view","effect":"allow"}]`)
	vals, _, _ = completionValues(t, e.mcpRPC(aTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://devices/{device_id}", "device_id", "")))
	if len(vals) != 1 || vals[0] != d.id {
		t.Fatalf("device completion = %v", vals)
	}
	stop := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"device","target":"`+d.id+`","reason":"maint"}`)
	vals, _, _ = completionValues(t, e.mcpRPC(aTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://devices/{device_id}", "device_id", "")))
	if len(vals) != 0 {
		t.Fatalf("stopped device must not be suggested: %v", vals)
	}
	e.want(204, "DELETE", "/api/admin/stops/"+stop["id"].(string), e.admin, "")

	// ai/models/{model}: ai.invoke がなければ空、あれば設定済みモデルの候補
	e.h.GeminiModel, e.h.GeminiFallbackModels = "gemini-x", []string{"gemini-fallback"}
	vals, _, _ = completionValues(t, e.mcpRPC(aTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://ai/models/{model}", "model", "gemini")))
	if len(vals) != 0 {
		t.Fatalf("a must not see models without ai.invoke: %v", vals)
	}
	e.putGrants(a.ID, 4, `[{"permission":"file.write","effect":"allow"},{"permission":"file.read","effect":"allow"},{"permission":"device.view","effect":"allow"},{"permission":"ai.invoke","effect":"allow"}]`)
	vals, _, _ = completionValues(t, e.mcpRPC(aTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://ai/models/{model}", "model", "gemini")))
	if len(vals) != 2 || vals[0] != "gemini-x" || vals[1] != "gemini-fallback" {
		t.Fatalf("model completion = %v", vals)
	}
	// 別のモデル名で絞ると0件
	vals, total, _ = completionValues(t, e.mcpRPC(aTok, true, "completion/complete", completionParams("ref/resource", "", "mcphub://ai/models/{model}", "model", "gemini-x")))
	if len(vals) != 1 || vals[0] != "gemini-x" || total != 1 || !strings.HasPrefix(vals[0], "gemini-x") {
		t.Fatalf("model prefix completion = %v total=%d", vals, total)
	}

	// レガシー initialize クライアントでも completion/complete が使える
	legacy := e.mcpRPC(aTok, false, "completion/complete", completionParams("ref/resource", "", "mcphub://guides/{guide_id}", "guide_id", "mail"))
	lvals, _, _ := completionValues(t, legacy)
	if len(lvals) != 1 || lvals[0] != "mail" {
		t.Fatalf("legacy completion = %v", lvals)
	}
}
