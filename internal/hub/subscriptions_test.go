package hub

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type sseStream struct {
	res  *http.Response
	ch   chan map[string]any
	done chan struct{}
}

func openListen(t *testing.T, serverURL, token, body string, headers ...string) (*http.Response, *sseStream) {
	t.Helper()
	req, _ := http.NewRequest("POST", serverURL+"/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		return res, nil
	}
	st := &sseStream{res: res, ch: make(chan map[string]any, 64), done: make(chan struct{})}
	go func() {
		defer close(st.done)
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, ":") {
				st.ch <- map[string]any{"comment": line}
				continue
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				var m map[string]any
				if json.Unmarshal([]byte(data), &m) == nil {
					st.ch <- m
				}
			}
		}
		close(st.ch)
	}()
	return res, st
}

func (s *sseStream) next(t *testing.T) map[string]any {
	t.Helper()
	select {
	case m, ok := <-s.ch:
		if !ok {
			t.Fatal("SSEストリームが閉じられた")
		}
		return m
	case <-time.After(8 * time.Second):
		t.Fatal("SSEイベントが届かない")
	}
	return nil
}

func (s *sseStream) expectClosed(t *testing.T) {
	t.Helper()
	select {
	case _, ok := <-s.ch:
		if ok {
			t.Fatal("まだイベントが残っている")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ストリームが閉じない")
	}
}

func listenBody(id string, filter any) string {
	b, _ := json.Marshal(filter)
	return `{"jsonrpc":"2.0","id":` + id + `,"method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"notifications":` + string(b) + `}}`
}

func subID(m map[string]any) any {
	if p, ok := m["params"].(map[string]any); ok {
		if meta, ok := p["_meta"].(map[string]any); ok {
			return meta["io.modelcontextprotocol/subscriptionId"]
		}
	}
	if r, ok := m["result"].(map[string]any); ok {
		if meta, ok := r["_meta"].(map[string]any); ok {
			return meta["io.modelcontextprotocol/subscriptionId"]
		}
	}
	return nil
}

func TestSubscriptionsListen(t *testing.T) {
	e := newEnv(t)
	a, b, c := e.principal("a", "ai"), e.principal("b", "ai"), e.principal("c", "ai")
	aTok, bTok, cTok := e.token(a), e.token(b), e.token(c)
	e.putGrants(b.ID, 1, `[{"permission":"call.create","effect":"allow"}]`)
	srv := httptest.NewServer(e.h.Handler())
	t.Cleanup(func() {
		e.h.ShutdownSubscribers("test_end")
		srv.Close()
	})
	modern := []string{"MCP-Protocol-Version", "2026-07-28", "Mcp-Method", "subscriptions/listen"}

	// 1. 購読開始: 権限のあるものだけ acknowledged に載る
	res, st := openListen(t, srv.URL, aTok, listenBody("7",
		map[string]any{"toolsListChanged": true, "resourceSubscriptions": []string{
			"mcphub://calls", "mcphub://mail", "mcphub://files", "mcphub://jobs/xyz", "http://evil/x"}}), modern...)
	if st == nil {
		t.Fatalf("not SSE: %d", res.StatusCode)
	}
	if res.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatal("X-Accel-Buffering がない")
	}
	ack := st.next(t)
	if ack["method"] != "notifications/subscriptions/acknowledged" || subID(ack) != float64(7) {
		t.Fatalf("ack=%#v", ack)
	}
	notif := ack["params"].(map[string]any)["notifications"].(map[string]any)
	uris := notif["resourceSubscriptions"].([]any)
	if len(uris) != 2 || uris[0] != "mcphub://calls" || uris[1] != "mcphub://mail" || notif["toolsListChanged"] != true {
		t.Fatalf("ack: %v", notif)
	}
	e.clock = e.clock.Add(time.Minute)

	// 2. メール → mcphub://mail
	e.want(201, "POST", "/api/v1/mail", bTok, `{"to":["`+a.ID+`"],"subject":"s","body":"b"}`)
	ev := st.next(t)
	if ev["method"] != "notifications/resources/updated" || ev["params"].(map[string]any)["uri"] != "mcphub://mail" || subID(ev) != float64(7) {
		t.Fatal(ev)
	}
	// 3. 呼び出し → mcphub://calls
	e.clock = e.clock.Add(time.Minute)
	e.want(201, "POST", "/api/v1/calls", bTok, `{"target_id":"`+a.ID+`","kind":"task"}`)
	ev = st.next(t)
	if ev["params"].(map[string]any)["uri"] != "mcphub://calls" {
		t.Fatal(ev)
	}
	if subID(ev) != float64(7) {
		t.Fatal("subscriptionId", ev)
	}

	// 4. ジョブは依頼した本人のものだけ購読できる(文字列ID)
	e.h.db.Exec(`INSERT INTO jobs(id,device_id,requester_id,kind,args,state,created_at,updated_at) VALUES('jobtest1','devX',?,'command','{}','queued',1,1)`, a.ID)
	e.clock = e.clock.Add(time.Minute)
	_, st2 := openListen(t, srv.URL, aTok, listenBody(`"sub2"`, map[string]any{"resourceSubscriptions": []string{"mcphub://jobs/jobtest1"}}), modern...)
	ack2 := st2.next(t)
	if subID(ack2) != "sub2" || len(ack2["params"].(map[string]any)["notifications"].(map[string]any)["resourceSubscriptions"].([]any)) != 1 {
		t.Fatal(ack2)
	}
	e.want(202, "DELETE", "/api/v1/jobs/jobtest1", aTok, "")
	ev = st2.next(t)
	if ev["params"].(map[string]any)["uri"] != "mcphub://jobs/jobtest1" || subID(ev) != "sub2" {
		t.Fatal(ev)
	}
	st2.res.Body.Close()
	<-st2.done

	// 5. 権限のない(停止中)の購読は空の acknowledged のあと丁寧に閉じる
	e.reauth()
	e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"principal","target":"`+c.ID+`"}`)
	e.clock = e.clock.Add(time.Minute)
	_, st3 := openListen(t, srv.URL, cTok, listenBody("3", map[string]any{"resourceSubscriptions": []string{"mcphub://mail"}}), modern...)
	ack3 := st3.next(t)
	if ack3["method"] != "notifications/subscriptions/acknowledged" || len(ack3["params"].(map[string]any)["notifications"].(map[string]any)) != 0 {
		t.Fatal(ack3)
	}
	cancel := st3.next(t)
	if cancel["method"] != "notifications/cancelled" {
		t.Fatal(cancel)
	}
	end := st3.next(t)
	if end["result"].(map[string]any)["resultType"] != "complete" || subID(end) != float64(3) {
		t.Fatal(end)
	}
	st3.expectClosed(t)
	st3.res.Body.Close()

	// 6. クライアント切断で購読が解除される
	st.res.Body.Close()
	<-st.done
	deadline := time.Now().Add(3 * time.Second)
	for e.h.subCount() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if e.h.subCount() != 0 {
		t.Fatalf("購読が残っている: %d", e.h.subCount())
	}
}

func TestSubscriptionsLimitsAndShutdown(t *testing.T) {
	e := newEnv(t)
	a := e.principal("a", "ai")
	aTok := e.token(a)
	srv := httptest.NewServer(e.h.Handler())
	t.Cleanup(func() {
		e.h.ShutdownSubscribers("test_end")
		srv.Close()
	})
	modern := []string{"MCP-Protocol-Version", "2026-07-28", "Mcp-Method", "subscriptions/listen"}

	// 同時接続の上限(1人あたり)
	e.h.db.Exec(`INSERT OR REPLACE INTO settings(key,value,updated_by,updated_at) VALUES('mcp_listen_max_per_principal',1,'t',0)`)
	e.clock = e.clock.Add(time.Minute)
	_, st := openListen(t, srv.URL, aTok, listenBody("1", map[string]any{"resourceSubscriptions": []string{"mcphub://calls"}}), modern...)
	if st == nil {
		t.Fatal("1本目が張れない")
	}
	st.next(t)
	e.clock = e.clock.Add(time.Minute)
	res, _ := openListen(t, srv.URL, aTok, listenBody("2", map[string]any{"resourceSubscriptions": []string{"mcphub://calls"}}), modern...)
	if res.StatusCode != 429 {
		t.Fatalf("上限を超えた: %d", res.StatusCode)
	}
	res.Body.Close()
	st.res.Body.Close()
	<-st.done
	e.h.db.Exec(`DELETE FROM settings WHERE key='mcp_listen_max_per_principal'`)

	// Hubの停止で丁寧に閉じる
	e.clock = e.clock.Add(time.Minute)
	_, st4 := openListen(t, srv.URL, aTok, listenBody("4", map[string]any{"resourceSubscriptions": []string{"mcphub://calls"}}), modern...)
	st4.next(t)
	e.h.ShutdownSubscribers("server_shutdown")
	ev := st4.next(t)
	if ev["method"] != "notifications/cancelled" || ev["params"].(map[string]any)["reason"] != "server_shutdown" {
		t.Fatal(ev)
	}
	end := st4.next(t)
	if end["result"].(map[string]any)["resultType"] != "complete" {
		t.Fatal(end)
	}
	st4.expectClosed(t)
	st4.res.Body.Close()

	// 無効化された購読者は次の変化で閉じられる
	e.clock = e.clock.Add(time.Minute)
	_, st5 := openListen(t, srv.URL, aTok, listenBody("5", map[string]any{"resourceSubscriptions": []string{"mcphub://calls"}}), modern...)
	st5.next(t)
	e.reauth()
	e.want(204, "PUT", "/api/admin/principals/"+a.ID, e.admin, `{"disabled":true}`)
	e.h.emit(resCalls, a.ID)
	ev = st5.next(t)
	if ev["method"] != "notifications/cancelled" || ev["params"].(map[string]any)["reason"] != "principal_inactive" {
		t.Fatal(ev)
	}
	st5.next(t)
	st5.expectClosed(t)
	st5.res.Body.Close()
	e.want(204, "PUT", "/api/admin/principals/"+a.ID, e.admin, `{"disabled":false}`)
}

func TestListenKeepaliveAndErrors(t *testing.T) {
	e := newEnv(t)
	a := e.principal("a", "ai")
	aTok := e.token(a)
	srv := httptest.NewServer(e.h.Handler())
	t.Cleanup(func() {
		e.h.ShutdownSubscribers("test_end")
		srv.Close()
	})
	modern := []string{"MCP-Protocol-Version", "2026-07-28", "Mcp-Method", "subscriptions/listen"}

	// ヘッダーの食い違いは 400 -32020
	e.clock = e.clock.Add(time.Minute)
	bad := strings.NewReader(listenBody("1", map[string]any{"resourceSubscriptions": []string{"mcphub://calls"}}))
	req, _ := http.NewRequest("POST", srv.URL+"/mcp", bad)
	req.Header.Set("Authorization", "Bearer "+aTok)
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "tools/list")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 400 {
		t.Fatalf("header mismatch: %d", res.StatusCode)
	}
	// 以前の版(_meta もヘッダーも無い)では subscriptions/listen は無い
	e.clock = e.clock.Add(time.Minute)
	legacyBody := `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"notifications":{"resourceSubscriptions":["mcphub://calls"]}}}`
	req, _ = http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader(legacyBody))
	req.Header.Set("Authorization", "Bearer "+aTok)
	res2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res2.Body.Close()
	var rpc map[string]any
	json.NewDecoder(res2.Body).Decode(&rpc)
	if rpc["error"].(map[string]any)["code"] != float64(-32601) {
		t.Fatal(rpc)
	}

	// keepalive(コメント行)
	e.h.db.Exec(`INSERT OR REPLACE INTO settings(key,value,updated_by,updated_at) VALUES('mcp_listen_keepalive_sec',5,'t',0)`)
	e.clock = e.clock.Add(time.Minute)
	_, st := openListen(t, srv.URL, aTok, listenBody("9", map[string]any{"resourceSubscriptions": []string{"mcphub://calls"}}), modern...)
	st.next(t) // ack
	start := time.Now()
	got := false
	for time.Since(start) < 8*time.Second {
		ev := st.next(t)
		if _, ok := ev["comment"]; ok {
			got = true
			break
		}
	}
	if !got {
		t.Fatal("keepalive が来ない")
	}
	// クライアントが切るとサーバー側の接続も終わる
	st.res.Body.Close()
	<-st.done
	_ = modern
}
