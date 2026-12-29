package hub

import (
	"testing"
)

func (e *env) grant(id, json string) {
	e.want(200, "PUT", "/api/admin/principals/"+id+"/grants", e.admin, json, "If-Match", `"1"`)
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
}
