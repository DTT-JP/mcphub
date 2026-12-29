package hub

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type pc struct {
	e         *env
	id, token string
}

// newPC はPCをペアリングして、接続中にする。
func (e *env) newPC() pc {
	p := e.want(201, "POST", "/api/v1/pairing", "", `{"name":"win","kind":"device"}`)
	e.reauth()
	e.want(204, "POST", "/api/admin/pairing/approve", e.admin, `{"code":"`+p["code"].(string)+`"}`)
	out := e.want(200, "GET", "/api/v1/pairing/"+p["id"].(string), "", "", "X-Poll-Secret", p["poll_secret"].(string))
	d := pc{e: e, token: out["token"].(string)}
	e.h.db.QueryRow(`SELECT id FROM principals WHERE kind='device'`).Scan(&d.id)
	d.beat()
	return d
}

func (d pc) beat() {
	d.e.want(200, "POST", "/agent/v1/heartbeat", d.token, `{"version":"1"}`)
}

func (d pc) poll() []any {
	d.beat()
	return d.e.want(200, "GET", "/agent/v1/poll", d.token, "")["jobs"].([]any)
}

func (d pc) finish(job, state, stdout string) {
	b, _ := json.Marshal(map[string]any{"seq": 1, "state": state, "stream": "stdout", "data": []byte(stdout), "exit_code": 0})
	d.e.want(204, "POST", "/agent/v1/jobs/"+job+"/events", d.token, string(b))
}

func TestJobsAndApproval(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	ai := e.principal("a", "ai")
	tok := e.token(ai)
	jobs := "/api/v1/devices/" + d.id + "/jobs"
	e.want(404, "POST", jobs, tok, `{"command":"dir"}`) // 見えないPC
	e.grant(ai.ID, `[{"permission":"device.view","effect":"allow"},{"permission":"cmd.run","effect":"allow"},
		{"permission":"cmd.admin","effect":"allow"},{"permission":"file.read","effect":"allow","path_prefix":"C:/work"}]`)
	d.beat()
	id := e.want(202, "POST", jobs, tok, `{"command":"dir"}`)["job_id"].(string)
	if got := d.poll(); len(got) != 1 || got[0].(map[string]any)["id"] != id {
		t.Fatal(got)
	}
	d.finish(id, "succeeded", "hello")
	out := e.want(200, "GET", "/api/v1/jobs/"+id, tok, "")
	if out["state"] != "succeeded" || out["output"].([]any)[0].(map[string]any)["data"] != base64.StdEncoding.EncodeToString([]byte("hello")) {
		t.Fatal(out)
	}

	// 管理者コマンドは許可があっても承認必須。承認するまで渡らない
	d.beat()
	out = e.want(202, "POST", jobs, tok, `{"command":"net user","elevated":true}`)
	if out["state"] != "awaiting_approval" {
		t.Fatal(out)
	}
	if j, _ := e.h.dispatch(d.id); len(j) != 0 {
		t.Fatal("承認前に渡した")
	}
	e.reauth()
	e.want(204, "POST", "/api/admin/approvals/"+out["approval_id"].(string), e.admin, `{"decision":"allow"}`)
	if got := d.poll(); len(got) != 1 {
		t.Fatal(got)
	}
	// 「今回だけ」なので、次はまた承認待ち
	d.beat()
	out = e.want(202, "POST", jobs, tok, `{"command":"net user","elevated":true}`)
	if out["state"] != "awaiting_approval" {
		t.Fatal(out)
	}
	// 期限付きの許可なら、次は待たない
	e.reauth()
	e.want(204, "POST", "/api/admin/approvals/"+out["approval_id"].(string), e.admin, `{"decision":"allow","valid_for_sec":600}`)
	d.beat()
	if got := e.want(202, "POST", jobs, tok, `{"command":"x","elevated":true}`); got["state"] != "queued" {
		t.Fatal(got)
	}

	// 緊急停止: 渡す前の仕事は取り消し、実行中は中止させる
	queued := e.want(202, "POST", jobs, tok, `{"command":"later"}`)["job_id"].(string)
	e.reauth()
	e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"all"}`)
	j, cancel := e.h.dispatch(d.id)
	if len(j) != 0 || len(cancel) == 0 {
		t.Fatal(j, cancel)
	}
	var state string
	e.h.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, queued).Scan(&state)
	if state != "cancelled" {
		t.Fatal(state)
	}
	e.h.db.Exec(`DELETE FROM stops`)

	// フォルダの外と、回り込みの書き方は拒否
	files := "/api/v1/devices/" + d.id + "/files?path="
	for path, want := range map[string]int{"D:/x": 403, "C:/work/../x": 400, "C:/work/a.": 400, "work/a": 400, "C:/work/a:s": 400} {
		d.beat()
		e.want(want, "GET", files+url.QueryEscape(path), tok, "")
	}
	// つながっていないPCには依頼できない
	e.clock.add(time.Minute)
	e.want(503, "POST", jobs, tok, `{"command":"dir"}`)
}

// 同期の操作は結果を待って返し、MCPからもRESTと同じ結果になる。
func TestSyncAndMCP(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	ai := e.principal("a", "ai")
	tok := e.token(ai)
	e.h.now = time.Now
	d.beat2(t)
	h := e.h.Handler()
	mcp := func(body string, headers ...string) (int, map[string]any) {
		r := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+tok)
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var out map[string]any
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	call := func(name, args string) (bool, []any) {
		code, out := mcp(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`)
		if code != 200 {
			t.Fatal(code, out)
		}
		res := out["result"].(map[string]any)
		return res["isError"].(bool), res["content"].([]any)
	}
	// RESTと同じ拒否
	failed, content := call("command_run", `{"device_id":"`+d.id+`","command":"dir"}`)
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/api/v1/devices/"+d.id+"/jobs", strings.NewReader(`{"device_id":"`+d.id+`","command":"dir"}`))
	r.Header.Set("Authorization", "Bearer "+tok)
	h.ServeHTTP(w, r)
	if !failed || w.Code < 400 || content[0].(map[string]any)["text"] != w.Body.String() {
		t.Fatal(content, w.Body, w.Code)
	}
	if failed, c := call("mail_send", `{"to":["owner"],"subject":"hi"}`); failed {
		t.Fatal(c)
	}

	// 撮影は画像として返る
	e.h.db.Exec(`INSERT INTO grants(principal_id,permission,effect) VALUES(?,'device.view','allow'),(?,'screen.view','allow')`, ai.ID, ai.ID)
	done := make(chan struct{})
	go func() {
		defer close(done)
		id := d.next(h)
		b, _ := json.Marshal(map[string]any{"seq": 1, "state": "succeeded", "stream": "stdout",
			"data": []byte(`{"capture_id":"c","image_base64":"aGk=","mime_type":"image/png"}`)})
		r := httptest.NewRequest("POST", "/agent/v1/jobs/"+id+"/events", strings.NewReader(string(b)))
		r.Header.Set("Authorization", "Bearer "+d.token)
		h.ServeHTTP(httptest.NewRecorder(), r)
	}()
	failed, content = call("screenshot", `{"device_id":"`+d.id+`","window_id":"1"}`)
	<-done
	if failed || content[0].(map[string]any)["type"] != "image" {
		t.Fatal(content)
	}

	// 新しい版(状態なし)
	meta := `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`
	code, out := mcp(`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{`+meta+`}}`,
		"MCP-Protocol-Version", "2026-07-28", "Mcp-Method", "server/discover")
	if code != 200 || out["result"].(map[string]any)["resultType"] != "complete" {
		t.Fatal(code, out)
	}
	code, out = mcp(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{`+meta+`}}`, "MCP-Protocol-Version", "2026-07-28")
	if code != 400 || out["error"].(map[string]any)["code"] != float64(-32020) {
		t.Fatal(code, out)
	}
	if code, _ := mcp(`{}`, "Origin", "https://evil.example"); code != 403 {
		t.Fatal(code)
	}
}

func (d pc) beat2(t *testing.T) {
	d.e.h.mu.Lock()
	defer d.e.h.mu.Unlock()
	d.e.h.agents[d.id] = &agentState{seen: d.e.h.now()}
}

func (d pc) next(h http.Handler) string {
	r := httptest.NewRequest("GET", "/agent/v1/poll", nil)
	r.Header.Set("Authorization", "Bearer "+d.token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out struct{ Jobs []struct{ ID string } }
	json.Unmarshal(w.Body.Bytes(), &out)
	if len(out.Jobs) == 0 {
		return ""
	}
	return out.Jobs[0].ID
}

func TestOAuthCORSAndAI(t *testing.T) {
	e := newEnv(t)
	e.h.PublicURL, e.h.WebClientURL = "https://hub.test", "https://app.test"
	h := e.h.Handler()
	serve := func(method, path, ctype, body string, headers ...string) *httptest.ResponseRecorder {
		e.clock.add(time.Second)
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", ctype)
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := serve("OPTIONS", "/api/v1/files", "", "", "Origin", "https://app.test"); w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") == "" {
		t.Fatal(w.Code)
	}
	if w := serve("GET", "/.well-known/oauth-authorization-server", "", "", "Origin", "https://evil.test"); w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("CORS")
	}
	w := serve("POST", "/register", "application/json", `{"client_name":"web","redirect_uris":["https://c.test/cb"],"x":1}`)
	var reg struct {
		ID string `json:"client_id"`
	}
	json.Unmarshal(w.Body.Bytes(), &reg)
	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"response_type": {"code"}, "client_id": {reg.ID}, "redirect_uri": {"https://c.test/cb"}, "state": {"s"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	w = serve("GET", "/authorize?"+q.Encode(), "", "")
	loc, _ := url.Parse(w.Header().Get("Location"))
	if w.Code != 302 || loc.Host != "app.test" {
		t.Fatal(w.Code, w.Body)
	}
	e.reauth()
	out := e.want(200, "POST", "/api/admin/oauth/requests/"+loc.Query().Get("request_id"), e.admin, `{"decision":"allow"}`)
	back, _ := url.Parse(out["redirect_uri"].(string))
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {reg.ID}, "code": {back.Query().Get("code")},
		"redirect_uri": {"https://c.test/cb"}, "code_verifier": {verifier}}
	post := func(f url.Values) (int, map[string]any) {
		w := serve("POST", "/token", "application/x-www-form-urlencoded", f.Encode())
		var m map[string]any
		json.Unmarshal(w.Body.Bytes(), &m)
		return w.Code, m
	}
	code, tok := post(form)
	if code != 200 {
		t.Fatal(code, tok)
	}
	if code, _ := post(form); code != 400 {
		t.Fatal("コードを再利用できた")
	}
	access := tok["access_token"].(string)
	e.want(200, "GET", "/api/v1/mail", access, "")
	e.want(403, "GET", "/api/admin/settings", access, "")
	e.want(401, "GET", "/api/v1/mail", tok["refresh_token"].(string), "")
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {reg.ID}, "refresh_token": {tok["refresh_token"].(string)}}
	code, next := post(refresh)
	if code != 200 {
		t.Fatal(code, next)
	}
	if next["refresh_token"].(string) != tok["refresh_token"].(string) {
		t.Fatal("リフレッシュトークンがローテーションされた")
	}
	if code2, next2 := post(refresh); code2 != 200 || next2["refresh_token"].(string) != tok["refresh_token"].(string) {
		t.Fatal("非ローテーションのリフレッシュに失敗", code2, next2)
	}
	e.want(200, "GET", "/api/v1/mail", next["access_token"].(string), "")

	// 外部AI
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "k" || r.URL.Path != "/m:generateContent" {
			w.WriteHeader(400)
		}
		w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"answer"}]}}]}`))
	}))
	defer fake.Close()
	ai := e.principal("b", "ai")
	aiTok := e.token(ai)
	e.want(403, "POST", "/api/v1/ai/tasks", aiTok, `{"prompt":"q"}`)
	e.h.db.Exec(`INSERT INTO grants(principal_id,permission,effect) VALUES(?,'ai.invoke','allow')`, ai.ID)
	e.want(503, "POST", "/api/v1/ai/tasks", aiTok, `{"prompt":"q"}`)
	e.h.GeminiKey, e.h.GeminiModel, e.h.geminiBase = "k", "m", fake.URL+"/"
	e.h.now = time.Now
	id := e.want(202, "POST", "/api/v1/ai/tasks", aiTok, `{"prompt":"q"}`)["task_id"].(string)
	for i := 0; ; i++ {
		var state string
		e.h.db.QueryRow(`SELECT state FROM ai_tasks WHERE id=?`, id).Scan(&state)
		if state != "running" {
			break
		}
		if i > 200 {
			t.Fatal("終わらない")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := e.want(200, "GET", "/api/v1/ai/tasks/"+id, aiTok, ""); got["result"] != "answer" {
		t.Fatal(got)
	}
}
