package hub

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestV018ListEnvelopeAndValidation(t *testing.T) {
	e := newEnv(t)
	a, b := e.principal("alpha", "ai"), e.principal("beta", "ai")
	aTok, bTok := e.token(a), e.token(b)

	// Send 3 mails with metadata
	for _, subj := range []string{"first", "second", "third"} {
		e.want(201, "POST", "/api/v1/mail", aTok, `{"to":["`+b.ID+`"],"subject":"`+subj+`","body":"body","priority":"urgent","status_tag":"started"}`)
	}

	// Default order for v1/mail is asc, limit=2 should paginate with has_more=true
	out := e.want(200, "GET", "/api/v1/mail?limit=2", bTok, "")
	if out["order"] != "asc" {
		t.Fatalf("expected asc order, got %v", out["order"])
	}
	if out["has_more"] != true {
		t.Fatalf("expected has_more=true, got %v", out["has_more"])
	}
	items := out["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	nextAfter, _ := out["next_after"].(string)
	if nextAfter == "" {
		t.Fatal("expected next_after cursor")
	}

	// Page 2 using after cursor
	out2 := e.want(200, "GET", "/api/v1/mail?limit=2&after="+nextAfter, bTok, "")
	if len(out2["items"].([]any)) != 1 {
		t.Fatalf("expected 1 item on page 2, got %d", len(out2["items"].([]any)))
	}
	if out2["has_more"] != false {
		t.Fatalf("expected has_more=false on page 2, got %v", out2["has_more"])
	}

	// Admin mail defaults to desc
	adminOut := e.want(200, "GET", "/api/admin/mail?limit=2", e.admin, "")
	if adminOut["order"] != "desc" {
		t.Fatalf("expected desc order for admin/mail, got %v", adminOut["order"])
	}

	// Invalid order / limit / enum rejected
	e.want(400, "GET", "/api/v1/mail?order=sideways", bTok, "")
	e.want(400, "GET", "/api/v1/mail?limit=999", bTok, "")
	e.want(400, "GET", "/api/admin/audit?allowed=maybe", e.admin, "")
	e.want(400, "GET", "/api/admin/calls?status=bogus", e.admin, "")
}

func TestV018ActivityBadgesAndReview(t *testing.T) {
	e := newEnv(t)
	a, b := e.principal("ai1", "ai"), e.principal("ai2", "ai")
	aTok, bTok := e.token(a), e.token(b)
	e.grant(a.ID, `[{"permission":"call.create","effect":"allow"}]`)

	// Mail-and-call records both mail and call activity atomically
	res := e.want(201, "POST", "/api/v1/mail-and-call", aTok, `{"to":["`+b.ID+`"],"subject":"handoff","body":"secret body","priority":"urgent","status_tag":"blocked"}`)
	if res["mail_id"] == "" || res["calls"] == nil {
		t.Fatalf("expected mail_id and calls, got %v", res)
	}

	// Verify activity timeline has both kinds and does not leak mail body
	act := e.want(200, "GET", "/api/admin/activity", e.admin, "")
	items := act["items"].([]any)
	if len(items) < 2 {
		t.Fatalf("expected at least 2 activity entries, got %d", len(items))
	}
	kinds := map[string]bool{}
	var firstID string
	for _, raw := range items {
		m := raw.(map[string]any)
		kinds[m["kind"].(string)] = true
		if firstID == "" {
			firstID = m["id"].(string)
		}
	}
	if !kinds["mail"] || !kinds["call"] {
		t.Fatalf("expected both mail and call activity kinds, got %v", kinds)
	}
	var leaked int
	e.h.db.QueryRow(`SELECT count(*) FROM activity WHERE summary LIKE '%secret body%'`).Scan(&leaked)
	if leaked != 0 {
		t.Fatal("mail body leaked into activity summary")
	}

	// Review an activity entry
	e.want(200, "POST", "/api/admin/activity/"+firstID+"/review", e.admin, `{"status":"ok","note":"checked"}`)

	// Badges endpoint responds with expected counters
	badges := e.want(200, "GET", "/api/admin/badges", e.admin, "")
	if badges["pending_approvals"] == nil || badges["pending_pairings"] == nil {
		t.Fatalf("missing badge fields: %v", badges)
	}

	// Briefing endpoint works for AI principal
	br := e.want(200, "GET", "/api/v1/briefing", bTok, "")
	if br["unread_mail"] == nil || br["unread_calls"] == nil || br["me"] == nil {
		t.Fatalf("unexpected briefing payload: %v", br)
	}
}

func TestV018MailThreadIsolation(t *testing.T) {
	e := newEnv(t)
	a, b, c := e.principal("a", "ai"), e.principal("b", "ai"), e.principal("c", "ai")
	aTok, cTok := e.token(a), e.token(c)

	res := e.want(201, "POST", "/api/v1/mail", aTok, `{"to":["`+b.ID+`"],"subject":"private","body":"hi","thread_id":"thr-1"}`)
	if res["thread_id"] != "thr-1" {
		t.Fatalf("expected thread_id thr-1, got %v", res["thread_id"])
	}
	// Non-participant c cannot hijack existing thread_id
	e.want(404, "POST", "/api/v1/mail", cTok, `{"to":["`+a.ID+`"],"subject":"hijack","body":"nope","thread_id":"thr-1"}`)
}

func TestV018AccessCheckAndPermissionStopped(t *testing.T) {
	e := newEnv(t)
	a := e.principal("agent", "ai")
	aTok := e.token(a)

	// Access check for unauthorized device must not leak device stop reason
	dev := e.principal("dev-secret", "device")
	e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"device","target":"`+dev.ID+`","reason":"maintenance"}`)
	chk := e.want(200, "POST", "/api/v1/access/check", aTok, `{"permission":"device.view","device_id":"`+dev.ID+`"}`)
	if chk["allowed_now"] != false {
		t.Fatalf("expected allowed_now=false, got %v", chk)
	}
	if chk["reason"] == "maintenance" {
		t.Fatal("device stop reason leaked to unauthorized principal")
	}

	// Permission stop returns structured 403 permission_stopped
	e.grant(a.ID, `[{"permission":"call.create","effect":"allow"}]`)
	e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"permission","target":"call.create","reason":"paused"}`)
	errOut := e.want(403, "POST", "/api/v1/calls", aTok, `{"target_id":"`+a.ID+`","kind":"task"}`)
	if errOut["error"] != "permission_stopped" {
		t.Fatalf("expected permission_stopped, got %v", errOut["error"])
	}
}

func TestV018PairingNormalizeAndErrorCodes(t *testing.T) {
	e := newEnv(t)
	// Invalid code format
	res := e.want(400, "POST", "/api/admin/pairing/approve", e.admin, `{"code":"bad"}`)
	if res["error"] != "PAIRING_INVALID_CODE" {
		t.Fatalf("expected PAIRING_INVALID_CODE, got %v", res)
	}

	// Seed an expired 8-char pairing code using the real codes schema
	exp := e.clock.now().Add(-1 * time.Minute).Unix()
	if _, err := e.h.db.Exec(`INSERT INTO codes(id,type,hash,data,expires_at) VALUES(?,?,?,?,?)`, "c-exp-1", "pairing", hashToken("ABCD1234"), `{"name":"test"}`, exp); err != nil {
		t.Fatal(err)
	}
	resExp := e.want(410, "POST", "/api/admin/pairing/approve", e.admin, `{"code":"abcd-1234"}`)
	if resExp["error"] != "PAIRING_EXPIRED" {
		t.Fatalf("expected PAIRING_EXPIRED, got %v", resExp)
	}
}

func TestV018OAuthLongStateAllowedAndBounded(t *testing.T) {
	e := newEnv(t)
	e.h.PublicURL = "https://mcp.dttjp.com"
	e.h.WebClientURL = "https://client.example.com"
	redir := "https://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-f76a0e4db7e94dc18e3cf7a1"
	reg := e.want(201, "POST", "/register", "", `{"client_name":"Gemini","redirect_uris":["`+redir+`"]}`)
	clientID := reg["client_id"].(string)

	handler := e.h.Handler()
	buildURL := func(stateLen int) string {
		v := url.Values{}
		v.Set("response_type", "code")
		v.Set("client_id", clientID)
		v.Set("redirect_uri", redir)
		v.Set("resource", "https://mcp.dttjp.com/mcp")
		v.Set("code_challenge", "RHwHqqBgits-vDbMYSB6uX_Ec9zWk_tkPsPzJneWtKc")
		v.Set("code_challenge_method", "S256")
		v.Set("state", strings.Repeat("A", stateLen))
		return "/authorize?" + v.Encode()
	}

	// 1052-char state (as sent by Gemini MCP OAuth) must redirect (302)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", buildURL(1052), nil))
	if w.Code != 302 {
		t.Fatalf("expected 302 for 1052-char state, got %d: %s", w.Code, w.Body.String())
	}

	// Over 4096 bytes must still be rejected (400) for DoS protection
	w2 := httptest.NewRecorder()
	handler.ServeHTTP(w2, httptest.NewRequest("GET", buildURL(4097), nil))
	if w2.Code != 400 {
		t.Fatalf("expected 400 for 4097-char state, got %d", w2.Code)
	}
}

func TestV018BoardRotateAndMailEnrichment(t *testing.T) {
	e := newEnv(t)
	a := e.principal("worker-ai", "ai")
	aTok := e.token(a)

	// Get initial board_id via whoami
	me1 := e.want(200, "GET", "/api/v1/whoami", aTok, "")
	oldBID, _ := me1["board_id"].(string)
	if oldBID == "" {
		t.Fatal("expected initial board_id")
	}

	// Blind rotate with both mail and call notifications + free-form message
	rot := e.want(200, "POST", "/api/admin/principals/"+a.ID+"/board/rotate", e.admin,
		`{"notify_mail":true,"notify_call":true,"message":"運用変更のため更新をお願いします"}`)
	newBID, _ := rot["board_id"].(string)
	if newBID == "" || newBID == oldBID {
		t.Fatalf("expected new distinct board_id, old=%q new=%q", oldBID, newBID)
	}
	if rot["mail_id"] == "" || rot["call_id"] == "" {
		t.Fatalf("expected mail_id and call_id, got %v", rot)
	}

	// Old board URL is now 404, new board URL is 200
	e.want(404, "GET", "/board/"+oldBID, "", "")
	e.want(200, "GET", "/board/"+newBID, "", "")

	// New board_id must NEVER leak into audit or activity summary
	var leakedAudit, leakedAct int
	e.h.db.QueryRow(`SELECT count(*) FROM audit WHERE detail LIKE ?`, "%"+newBID+"%").Scan(&leakedAudit)
	e.h.db.QueryRow(`SELECT count(*) FROM activity WHERE summary LIKE ?`, "%"+newBID+"%").Scan(&leakedAct)
	if leakedAudit != 0 || leakedAct != 0 {
		t.Fatalf("board_id leaked: audit=%d activity=%d", leakedAudit, leakedAct)
	}

	// Mail list includes human-readable sender_name
	mails := e.want(200, "GET", "/api/v1/mail", aTok, "")["items"].([]any)
	if len(mails) == 0 {
		t.Fatal("expected rotation notification mail")
	}
	firstMail := mails[0].(map[string]any)
	if firstMail["sender_name"] == "" || firstMail["sender_name"] == nil {
		t.Fatalf("expected sender_name in mail list, got %v", firstMail)
	}

	// Calls list includes human-readable creator_name and target_name
	calls := e.want(200, "GET", "/api/v1/calls", aTok, "")["items"].([]any)
	if len(calls) == 0 {
		t.Fatal("expected rotation notification call")
	}
	firstCall := calls[0].(map[string]any)
	if firstCall["creator_name"] == "" || firstCall["target_name"] != "worker-ai" {
		t.Fatalf("expected creator_name/target_name in calls list, got %v", firstCall)
	}

	// Public board must NOT leak creator_name or target_name
	pub := e.want(200, "GET", "/board/"+newBID, "", "")["items"].([]any)
	if len(pub) > 0 {
		p0 := pub[0].(map[string]any)
		if p0["creator_name"] != nil || p0["target_name"] != nil {
			t.Fatalf("public board leaked names: %v", p0)
		}
	}

	// Device principal cannot rotate board_id
	dev := e.principal("my-pc", "device")
	e.want(400, "POST", "/api/admin/principals/"+dev.ID+"/board/rotate", e.admin, `{}`)
}

func TestV018MailCCBCCAndNotifyControl(t *testing.T) {
	e := newEnv(t)
	sender := e.principal("sender", "ai")
	muse := e.principal("Muse", "ai")
	claude := e.principal("Claude", "ai")
	otherBcc := e.principal("OtherBCC", "ai")
	sTok, mTok, cTok := e.token(sender), e.token(muse), e.token(claude)
	e.grant(sender.ID, `[{"permission":"call.create","effect":"allow"}]`)

	// Send mail-and-call with To=owner, CC=Muse (no notify), BCC=Claude & OtherBCC (no notify)
	res := e.want(201, "POST", "/api/v1/mail-and-call", sTok,
		`{"to":["owner"],"cc":["`+muse.ID+`"],"bcc":["`+claude.ID+`","`+otherBcc.ID+`"],"subject":"こんにちは","body":"こんにちは！","notify_to":true,"notify_cc":false,"notify_bcc":false}`)
	calls := res["calls"].([]any)
	if len(calls) != 1 {
		t.Fatalf("expected call only for owner (to), got %d calls: %v", len(calls), calls)
	}

	// CC recipient (Muse) sees to & cc, does NOT see bcc
	museItems := e.want(200, "GET", "/api/v1/mail", mTok, "")["items"].([]any)
	if len(museItems) != 1 {
		t.Fatalf("expected 1 mail in Muse inbox, got %d", len(museItems))
	}
	mm := museItems[0].(map[string]any)
	if mm["bcc"] != nil {
		t.Fatalf("BCC leaked to CC recipient: %v", mm["bcc"])
	}
	if len(mm["cc"].([]any)) != 1 {
		t.Fatalf("expected cc list with Muse, got %v", mm["cc"])
	}

	// BCC recipient (Claude) sees is_bcc=true and does NOT see OtherBCC
	claudeItems := e.want(200, "GET", "/api/v1/mail", cTok, "")["items"].([]any)
	if len(claudeItems) != 1 {
		t.Fatalf("expected 1 mail in Claude inbox, got %d", len(claudeItems))
	}
	cm := claudeItems[0].(map[string]any)
	if cm["is_bcc"] != true {
		t.Fatalf("expected is_bcc=true for Claude, got %v", cm["is_bcc"])
	}
	if cm["bcc"] != nil {
		t.Fatalf("other BCC recipients leaked to Claude: %v", cm["bcc"])
	}

	// Admin sees full to, cc, and both bcc recipients
	adminItems := e.want(200, "GET", "/api/admin/mail", e.admin, "")["items"].([]any)
	if len(adminItems) == 0 {
		t.Fatal("expected mail in admin list")
	}
	am := adminItems[0].(map[string]any)
	if len(am["bcc"].([]any)) != 2 {
		t.Fatalf("expected 2 bcc entries for admin, got %v", am["bcc"])
	}

	// Enabling notify_cc creates call for CC too (while notify_bcc=false skips BCC)
	res2 := e.want(201, "POST", "/api/v1/mail-and-call", sTok,
		`{"to":["owner"],"cc":["`+muse.ID+`"],"bcc":["`+claude.ID+`"],"subject":"CCにも通知","body":"test","notify_to":true,"notify_cc":true,"notify_bcc":false}`)
	if len(res2["calls"].([]any)) != 2 {
		t.Fatalf("expected 2 calls (to+cc), got %v", res2["calls"])
	}
}

func TestV018MailGetAutoReadAndReceipts(t *testing.T) {
	e := newEnv(t)
	sender := e.principal("sender-m", "ai")
	muse := e.principal("Muse-m", "ai")
	claude := e.principal("Claude-m", "ai")
	stranger := e.principal("stranger-m", "ai")
	sTok, mTok, cTok, xTok := e.token(sender), e.token(muse), e.token(claude), e.token(stranger)

	sent := e.want(201, "POST", "/api/v1/mail", sTok,
		`{"to":["`+muse.ID+`"],"bcc":["`+claude.ID+`"],"subject":"こんにちは","body":"今の様子はどうかな？","refs":[{"type":"device","id":"pc-1","label":"メインPC"}]}`)
	mailID := sent["id"].(string)
	if sent["from_id"] != sender.ID || sent["sent_at"] == "" {
		t.Fatalf("missing send receipt fields: %v", sent)
	}
	if sent["notification"] == nil {
		t.Fatalf("missing notification summary: %v", sent)
	}

	// Stranger cannot read mail (404)
	e.want(404, "GET", "/api/v1/mail/"+mailID, xTok, "")

	// Muse reads mail -> auto-marked read, and cannot see Claude's BCC or read receipt
	mDetail := e.want(200, "GET", "/api/v1/mail/"+mailID, mTok, "")
	if mDetail["my_read_at"] == "" || mDetail["my_read_at"] == nil {
		t.Fatalf("expected my_read_at after GET, got %v", mDetail)
	}
	if mDetail["bcc"] != nil {
		t.Fatalf("BCC leaked on getMail to TO recipient: %v", mDetail["bcc"])
	}
	for _, raw := range mDetail["read_status"].([]any) {
		rs := raw.(map[string]any)
		if rs["principal_id"] == claude.ID {
			t.Fatalf("BCC read status leaked to TO recipient: %v", rs)
		}
	}

	// Sender sees read receipt for Muse (read=true) and Claude (read=false)
	sDetail := e.want(200, "GET", "/api/v1/mail/"+mailID, sTok, "")
	seenMuse, seenClaude := false, false
	for _, raw := range sDetail["read_status"].([]any) {
		rs := raw.(map[string]any)
		if rs["principal_id"] == muse.ID && rs["read"] == true {
			seenMuse = true
		}
		if rs["principal_id"] == claude.ID && rs["read"] == false {
			seenClaude = true
		}
	}
	if !seenMuse || !seenClaude {
		t.Fatalf("unexpected sender read_status: %v", sDetail["read_status"])
	}

	// Admin detail matches unified format and includes full bcc & refs
	aDetail := e.want(200, "GET", "/api/admin/mail/"+mailID, e.admin, "")
	if aDetail["from_id"] != sender.ID || len(aDetail["bcc"].([]any)) != 1 || len(aDetail["refs"].([]any)) != 1 {
		t.Fatalf("unexpected adminGetMail shape: %v", aDetail)
	}
	// Claude reads mail -> becomes read
	e.want(200, "GET", "/api/v1/mail/"+mailID, cTok, "")
}
