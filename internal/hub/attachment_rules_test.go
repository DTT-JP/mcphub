package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// mcpTool は MCP の tools/call を直接呼ぶ。
func (e *env) mcpTool(handler http.Handler, token, name string, args any) (bool, string) {
	e.t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	r := httptest.NewRequest("POST", "/mcp", bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	var out map[string]any
	if json.Unmarshal(w.Body.Bytes(), &out) != nil || out["result"] == nil {
		e.t.Fatalf("mcp: %d %s", w.Code, w.Body)
	}
	res := out["result"].(map[string]any)
	text := ""
	if c, ok := res["content"].([]any); ok && len(c) > 0 {
		text, _ = c[0].(map[string]any)["text"].(string)
	}
	return res["isError"].(bool), text
}

// メールの添付を受け取った相手は file.read 権限がなくても、
// REST でも MCP でも、その添付ファイルを一覧・ダウンロード・Range閲覧できる。
// ただし明示の拒否・緊急停止・無効化は効き、再添付と外部AI送信は file.read が必要。
func TestAttachmentReadRules(t *testing.T) {
	e := newEnv(t)
	a, b, c := e.principal("a", "ai"), e.principal("b", "ai"), e.principal("c", "ai")
	aTok, bTok, cTok := e.token(a), e.token(b), e.token(c)
	h := e.h.Handler()
	// a だけが共有ファイルを扱える
	e.putGrants(a.ID, 1, `[{"permission":"file.read","effect":"allow"},{"permission":"file.write","effect":"allow"}]`)

	data := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	id := e.uploadSmall(aTok, "secret.txt", data)
	fileURL := "/api/v1/files/" + id

	// 受け取る前: 添付なしのAIには見えない(IDを推測しても読めない)
	e.want(403, "GET", "/api/v1/files", bTok, "")
	e.want(404, "GET", fileURL, bTok, "")
	if failed, _ := e.mcpTool(h, bTok, "file_read", map[string]any{"id": id, "offset": 0, "length": 10}); !failed {
		t.Fatal("MCP: 受け取る前のAIが読めた")
	}
	if failed, _ := e.mcpTool(h, bTok, "files_list", map[string]any{}); !failed {
		t.Fatal("MCP: 受け取る前のAIが一覧を見られた")
	}

	// a が b だけに添付つきメールを送る
	e.want(201, "POST", "/api/v1/mail", aTok,
		`{"to":["`+b.ID+`"],"subject":"添付","body":"どうぞ","attachment_ids":["`+id+`"]}`)

	// b は file.read なしで一覧・全体・Range を読める
	list := e.want(200, "GET", "/api/v1/files", bTok, "")
	if len(list["items"].([]any)) != 1 || list["items"].([]any)[0].(map[string]any)["id"] != id {
		t.Fatal(list)
	}
	if w := e.raw("GET", fileURL, bTok, nil); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatalf("全体: %d %d", w.Code, len(w.Body.Bytes()))
	}
	if w := e.raw("GET", fileURL, bTok, nil, "Range", "bytes=10-19"); w.Code != 206 || string(w.Body.Bytes()) != "abcdefghij" {
		t.Fatalf("Range: %d %s", w.Code, w.Body)
	}
	// MCP からも読める(file_read は offset/length を Range に変える)
	if failed, text := e.mcpTool(h, bTok, "file_read", map[string]any{"id": id, "offset": 20, "length": 6}); failed || text != "klmnop" {
		t.Fatalf("MCP file_read: %v %q", failed, text)
	}
	if failed, text := e.mcpTool(h, bTok, "files_list", map[string]any{}); failed || !strings.Contains(text, id) {
		t.Fatalf("MCP files_list: %v %q", failed, text)
	}

	// 受け取っていない c には見えない(ID推測でも不可)
	e.want(404, "GET", fileURL, cTok, "")
	e.want(403, "GET", "/api/v1/files", cTok, "")
	if failed, _ := e.mcpTool(h, cTok, "file_read", map[string]any{"id": id, "offset": 0, "length": 5}); !failed {
		t.Fatal("MCP: 受け取っていないAIが読めた")
	}
	if failed, _ := e.mcpTool(h, cTok, "files_list", map[string]any{}); !failed {
		t.Fatal("MCP: 受け取っていないAIが一覧を見られた")
	}

	// 受け取っただけでは、別の相手へ添付し直せない(転送には file.read が必要)
	e.want(404, "POST", "/api/v1/mail", bTok,
		`{"to":["`+c.ID+`"],"subject":"転送","attachment_ids":["`+id+`"]}`)
	if failed, _ := e.mcpTool(h, bTok, "mail_send", map[string]any{"to": []string{c.ID}, "attachment_ids": []string{id}}); !failed {
		t.Fatal("MCP mail_send: 再添付できてしまった")
	}
	// 外部AIへの送信にも file.read が必要
	e.h.GeminiKey, e.h.GeminiModel = "k", "m"
	e.putGrants(b.ID, 1, `[{"permission":"ai.invoke","effect":"allow"}]`)
	e.want(404, "POST", "/api/v1/ai/tasks", bTok, `{"prompt":"q","file_ids":["`+id+`"]}`)
	if failed, _ := e.mcpTool(h, bTok, "ai_task", map[string]any{"prompt": "q", "file_ids": []string{id}}); !failed {
		t.Fatal("MCP ai_task: file.read なしで外部AIへ送れた")
	}

	// 明示の拒否(deny)があれば、受け取っていても読めない
	e.putGrants(b.ID, 2, `[{"permission":"ai.invoke","effect":"allow"},{"permission":"file.read","effect":"deny"}]`)
	e.want(404, "GET", fileURL, bTok, "")
	e.want(403, "GET", "/api/v1/files", bTok, "")
	if failed, _ := e.mcpTool(h, bTok, "file_read", map[string]any{"id": id}); !failed {
		t.Fatal("MCP: deny があっても読めた")
	}
	e.putGrants(b.ID, 3, `[{"permission":"ai.invoke","effect":"allow"}]`)

	// 緊急停止中は読めない(権限単位の停止・全体停止・主体停止)
	e.reauth()
	stop1 := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"permission","target":"file.read"}`)["id"].(string)
	e.want(404, "GET", fileURL, bTok, "")
	if failed, _ := e.mcpTool(h, bTok, "file_read", map[string]any{"id": id}); !failed {
		t.Fatal("MCP: 緊急停止中に読めた")
	}
	e.want(204, "DELETE", "/api/admin/stops/"+stop1, e.admin, "")
	stop2 := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"all"}`)["id"].(string)
	e.want(404, "GET", fileURL, bTok, "")
	e.want(204, "DELETE", "/api/admin/stops/"+stop2, e.admin, "")

	// 無効化中は認証が通らない。戻せばまた読める
	e.want(204, "PUT", "/api/admin/principals/"+b.ID, e.admin, `{"disabled":true}`)
	e.want(401, "GET", fileURL, bTok, "")
	e.want(204, "PUT", "/api/admin/principals/"+b.ID, e.admin, `{"disabled":false}`)
	if w := e.raw("GET", fileURL, bTok, nil, "Range", "bytes=0-3"); w.Code != 206 || string(w.Body.Bytes()) != "0123" {
		t.Fatalf("復帰後: %d", w.Code)
	}
	// 受け取った側に file.read を付けて拒否を解除した後も読める
	e.putGrants(b.ID, 4, `[{"permission":"ai.invoke","effect":"allow"},{"permission":"file.read","effect":"allow"}]`)
	e.want(200, "GET", "/api/v1/files", bTok, "")
}

// 添付を受け取った相手は file.read がなくても Hub→PC の直接転送(file_pull)で PC へ保存できる。
func TestAttachmentPullAndMCPTransferTools(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	a, b := e.principal("a", "ai"), e.principal("b", "ai")
	aTok, bTok := e.token(a), e.token(b)
	e.putGrants(a.ID, 1, `[{"permission":"file.read","effect":"allow"},{"permission":"file.write","effect":"allow"}]`)
	data := []byte("pull-me")
	id := e.uploadSmall(aTok, "doc.bin", data)
	e.want(201, "POST", "/api/v1/mail", aTok, `{"to":["`+b.ID+`"],"attachment_ids":["`+id+`"]}`)
	// b は file.read なし。PCへの書き込みと device.view だけ許可する
	e.putGrants(b.ID, 1, `[{"permission":"device.view","effect":"allow"},
		{"permission":"file.write","effect":"allow","device_id":"`+d.id+`","path_prefix":"C:/drop"}]`)
	d.beat()
	// 共有ファイルへ push するには file.write(共有) が要るので拒否
	e.want(403, "POST", "/api/v1/devices/"+d.id+"/file-push", bTok, `{"path":"C:/drop/a.bin"}`)
	// pull は添付の例外で許可される
	out := e.want(202, "POST", "/api/v1/devices/"+d.id+"/file-pull", bTok, `{"file_id":"`+id+`","path":"C:/drop/doc.bin"}`)
	job := out["job_id"].(string)
	got := d.poll()
	j := got[0].(map[string]any)
	if j["kind"] != "file_pull" || j["args"].(map[string]any)["sha256"] != sha(data) {
		t.Fatal(j)
	}
	if w := e.raw("GET", "/agent/v1/jobs/"+job+"/content", d.token, nil); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatalf("content: %d", w.Code)
	}
	rep := []byte(`{"sha256":"` + sha(data) + `","size":` + itoa(len(data)) + `}`)
	w := e.raw("POST", "/agent/v1/jobs/"+job+"/events", d.token, []byte(`{"seq":1,"state":"succeeded","stream":"stdout","data":"`+b64(rep)+`"}`))
	if w.Code != 204 {
		t.Fatal(w.Code)
	}

	// MCP から直接転送の道具を呼べる(権限のない相手には同じ拒否)
	h := e.h.Handler()
	e.putGrants(a.ID, 2, `[{"permission":"device.view","effect":"allow"},
		{"permission":"file.read","effect":"allow"},{"permission":"file.write","effect":"allow"}]`)
	d.beat()
	failed, text := e.mcpTool(h, aTok, "device_file_to_hub", map[string]any{"device_id": d.id, "path": "C:/drop/up.bin"})
	if failed || !strings.Contains(text, "job_id") {
		t.Fatalf("MCP push: %v %s", failed, text)
	}
	if failed, _ := e.mcpTool(h, bTok, "device_file_to_hub", map[string]any{"device_id": d.id, "path": "C:/drop/up.bin"}); !failed {
		t.Fatal("MCP push: 権限なしで通った")
	}
	failed, text = e.mcpTool(h, bTok, "device_file_from_hub", map[string]any{"device_id": d.id, "file_id": id, "path": "C:/drop/doc2.bin"})
	if failed || !strings.Contains(text, "job_id") {
		t.Fatalf("MCP pull(受け取った添付): %v %s", failed, text)
	}
}

func b64(b []byte) string {
	out, _ := json.Marshal(b)
	var s string
	json.Unmarshal(out, &s)
	return s
}
