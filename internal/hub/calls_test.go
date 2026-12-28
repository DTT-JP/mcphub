package hub

import (
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func (e *env) grant(id, json string) {
	e.want(200, "PUT", "/api/admin/principals/"+id+"/grants", e.admin, json, "If-Match", `"1"`)
}

func TestCalls(t *testing.T) {
	e := newEnv(t)
	a, b := e.principal("a", "ai"), e.principal("b", "ai")
	aTok, bTok := e.token(a), e.token(b)
	create := `{"target_id":"` + b.ID + `","kind":"task"}`
	e.want(403, "POST", "/api/v1/calls", aTok, create)
	e.grant(a.ID, `[{"permission":"call.create","effect":"allow"}]`)
	id := e.want(201, "POST", "/api/v1/calls", aTok, create)["id"].(string)
	url := "/api/v1/calls/" + id + "/"
	e.want(403, "POST", url+"claim", aTok, `{}`) // 作成者はclaimできない

	// 同時claim
	codes := make(chan int, 15)
	var wg sync.WaitGroup
	handler := e.h.Handler()
	for range 15 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest("POST", url+"claim", strings.NewReader(`{}`))
			r.Header.Set("Authorization", "Bearer "+bTok)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			codes <- w.Code
		}()
	}
	wg.Wait()
	close(codes)
	count := map[int]int{}
	for c := range codes {
		count[c]++
	}
	if count[200] != 1 || count[409] != 14 {
		t.Fatalf("claim結果: %v", count)
	}

	e.clock = e.clock.Add(time.Duration(e.h.setting("call_lease_sec")) * time.Second) // lease切れ
	claim := e.want(200, "POST", url+"claim", bTok, `{}`)["claim_id"].(string)
	e.want(409, "POST", url+"done", bTok, `{"claim_id":"old"}`)
	e.want(200, "POST", url+"renew", bTok, `{"claim_id":"`+claim+`"}`)
	later := e.clock.Add(10 * time.Minute).UTC().Format(time.RFC3339)
	e.want(200, "POST", url+"snooze", bTok, `{"claim_id":"`+claim+`","not_before":"`+later+`"}`)
	e.want(409, "POST", url+"claim", bTok, `{}`)
	e.clock = e.clock.Add(11 * time.Minute)
	claim = e.want(200, "POST", url+"claim", bTok, `{}`)["claim_id"].(string)
	e.want(200, "POST", url+"done", bTok, `{"claim_id":"`+claim+`","result_ref":"ok"}`)
	e.want(409, "POST", url+"cancel", aTok, `{}`)

	id = e.want(201, "POST", "/api/v1/calls", aTok, create)["id"].(string)
	e.clock = e.clock.Add(time.Duration(e.h.setting("call_expire_normal_sec")+60) * time.Second) // 期限切れ
	e.want(409, "POST", "/api/v1/calls/"+id+"/claim", bTok, `{}`)

	bid := e.want(200, "GET", "/api/v1/whoami", bTok, "")["board_id"].(string)
	e.want(404, "GET", "/board/wrong", "", "")
	out := e.want(200, "GET", "/board/"+bid, "", "")
	item := out["items"].([]any)[0].(map[string]any)
	if item["creator_id"] != nil || item["kind"] == nil || item["state"] == nil {
		t.Fatalf("公開ボードの項目: %v", item)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/board/"+bid, nil))
	r := httptest.NewRequest("GET", "/board/"+bid, nil)
	r.Header.Set("If-None-Match", w.Header().Get("ETag"))
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 304 {
		t.Fatal("304にならない", w.Code)
	}
}

func TestMail(t *testing.T) {
	e := newEnv(t)
	a, b, c := e.principal("a", "ai"), e.principal("b", "ai"), e.principal("c", "ai")
	aTok, bTok, cTok := e.token(a), e.token(b), e.token(c)
	id := e.want(201, "POST", "/api/v1/mail", aTok, `{"to":["`+b.ID+`"],"subject":"s","body":"秘密の本文"}`)["id"].(string)
	if n := len(e.want(200, "GET", "/api/v1/mail", bTok, "")["items"].([]any)); n != 1 {
		t.Fatal("届いていない", n)
	}
	if n := len(e.want(200, "GET", "/api/v1/mail", cTok, "")["items"].([]any)); n != 0 {
		t.Fatal("他人のメールが見える", n)
	}
	e.want(404, "POST", "/api/v1/mail", cTok, `{"to":["`+a.ID+`"],"reply_to":"`+id+`"}`)
	var n int
	e.h.db.QueryRow(`SELECT count(*) FROM audit WHERE detail LIKE '%秘密%'`).Scan(&n)
	if n != 0 {
		t.Fatal("本文がログに残った")
	}
	e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"principal","target":"`+b.ID+`"}`)
	e.want(403, "GET", "/api/v1/mail", bTok, "")
	e.want(403, "GET", "/api/v1/calls", bTok, "")
}
