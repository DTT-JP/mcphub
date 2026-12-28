package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (e *env) ownerID() string {
	var id string
	e.h.db.QueryRow(`SELECT id FROM principals WHERE kind='admin' LIMIT 1`).Scan(&id)
	return id
}

// waitDomain は指定の型付き SSE イベントを待ち、最小ペイロード {id,state,at} であることを確かめる。
func waitDomain(t *testing.T, col *sseCollector, kind, id, state string) map[string]any {
	t.Helper()
	ev := col.wait(t, 5*time.Second, func(ev sseEvent) bool {
		if ev.Event != kind {
			return false
		}
		var m map[string]any
		if json.Unmarshal([]byte(ev.Data), &m) != nil {
			return false
		}
		if id != "" && m["id"] != id {
			return false
		}
		if state != "" && m["state"] != state {
			return false
		}
		return true
	})
	m := sseJSON(t, ev)
	if len(m) != 3 {
		t.Fatalf("SSE %s payload must be minimal {id,state,at}: %v", kind, m)
	}
	for _, k := range []string{"id", "state", "at"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("SSE %s payload missing %s: %v", kind, k, m)
		}
	}
	if _, ok := m["id"].(string); !ok {
		t.Fatalf("SSE %s payload id is not string: %v", kind, m)
	}
	if _, ok := m["state"].(string); !ok {
		t.Fatalf("SSE %s payload state is not string: %v", kind, m)
	}
	return m
}

// ---- Issue #41: メール box 絞込・read_by_owner / thread_count / has_attachments ----

func TestIssue41AdminMailBoxAndFields(t *testing.T) {
	e := newEnv(t)
	owner := e.ownerID()
	var ownerName string
	e.h.db.QueryRow(`SELECT name FROM principals WHERE id=?`, owner).Scan(&ownerName)

	a := e.principal("box-a", "ai")
	b := e.principal("box-b", "ai")
	aTok := e.token(a)
	bTok := e.token(b)
	e.grant(a.ID, `[{"permission":"mail.use","effect":"allow"},{"permission":"file.write","effect":"allow"},{"permission":"file.read","effect":"allow"}]`)
	e.grant(b.ID, `[{"permission":"mail.use","effect":"allow"}]`)
	fid := e.uploadSmall(aTok, "box-att.txt", []byte("att"))

	// M1: a -> owner (cc a, bcc b), 添付あり
	m1 := e.want(201, "POST", "/api/v1/mail", aTok,
		`{"to":["`+owner+`"],"cc":["`+a.ID+`"],"bcc":["`+b.ID+`"],"subject":"to-owner-1","body":"hello owner","attachment_ids":["`+fid+`"]}`)["id"].(string)
	// M2: b -> a (Owner はどちらでもない)
	m2 := e.want(201, "POST", "/api/v1/mail", bTok, `{"to":["`+a.ID+`"],"subject":"others-mail","body":"b to a"}`)["id"].(string)
	// M3: owner -> a (返信で M1 と同じスレッド)
	m3 := e.want(201, "POST", "/api/v1/mail", e.admin,
		`{"to":["`+a.ID+`"],"subject":"Re: to-owner-1","body":"owner reply","reply_to":"`+m1+`"}`)["id"].(string)
	// M4: a -> owner 未読
	m4 := e.want(201, "POST", "/api/v1/mail", aTok, `{"to":["`+owner+`"],"subject":"to-owner-2","body":"second"}`)["id"].(string)

	// Owner が M1 を開くと既読になる
	e.reauth()
	e.want(200, "GET", "/api/v1/mail/"+m1, e.admin, "")

	list := func(q string) map[string]map[string]any {
		t.Helper()
		out := e.want(200, "GET", "/api/admin/mail?"+q, e.admin, "")
		res := map[string]map[string]any{}
		for _, raw := range out["items"].([]any) {
			m := raw.(map[string]any)
			res[m["id"].(string)] = m
		}
		return res
	}
	has := func(items map[string]map[string]any, ids ...string) {
		t.Helper()
		for _, id := range ids {
			if _, ok := items[id]; !ok {
				t.Fatalf("mail %s missing from list: %v", id, mailKeys(items))
			}
		}
	}
	only := func(name string, items map[string]map[string]any, ids ...string) {
		t.Helper()
		if len(items) != len(ids) {
			t.Fatalf("%s: got %d items (%v), want %d (%v)", name, len(items), mailKeys(items), len(ids), ids)
		}
		has(items, ids...)
	}

	inbox := list("box=inbox")
	only("inbox", inbox, m1, m4)
	has(inbox, m1, m4)
	sent := list("box=sent")
	only("sent", sent, m3)
	others := list("box=others")
	only("others", others, m2)
	all := list("box=all")
	only("all", all, m1, m2, m3, m4)
	unread := list("box=unread")
	only("unread", unread, m4)
	// 既存フィルタは維持
	byFrom := list("box=inbox&from=" + a.ID)
	only("inbox&from", byFrom, m1, m4)
	byThread := list("box=inbox&thread_id=" + m1)
	only("inbox&thread_id", byThread, m1)
	byQ := list("box=others&q=" + "others-mail")
	only("others&q", byQ, m2)
	// 不正な box は 400
	e.want(400, "GET", "/api/admin/mail?box=bogus", e.admin, "")

	// 一覧の追加フィールド
	all = list("box=all")
	m1m := all[m1]
	if m1m["read_by_owner"] != true || m1m["thread_count"] != float64(2) || m1m["has_attachments"] != true {
		t.Fatalf("m1 extras: %v", m1m)
	}
	if tn := m1m["to_names"].(map[string]any); tn[owner] != ownerName {
		t.Fatalf("m1 to_names = %v", tn)
	}
	if cn := m1m["cc_names"].(map[string]any); cn[a.ID] != "box-a" {
		t.Fatalf("m1 cc_names = %v", cn)
	}
	if bn := m1m["bcc_names"].(map[string]any); bn[b.ID] != "box-b" {
		t.Fatalf("m1 bcc_names = %v", bn)
	}
	if m2m := all[m2]; m2m["read_by_owner"] != false || m2m["thread_count"] != float64(1) || m2m["has_attachments"] != false {
		t.Fatalf("m2 extras: %v", m2m)
	}
	if m3m := all[m3]; m3m["read_by_owner"] != false || m3m["thread_count"] != float64(2) {
		t.Fatalf("m3 extras: %v", m3m)
	}
	if m4m := all[m4]; m4m["read_by_owner"] != false || m4m["has_attachments"] != false {
		t.Fatalf("m4 extras: %v", m4m)
	}

	// 管理者が開いても既読状態は変えない
	e.want(200, "GET", "/api/admin/mail/"+m4, e.admin, "")
	var readAt *int64
	e.h.db.QueryRow(`SELECT read_at FROM mail_recipients WHERE mail_id=? AND principal_id=?`, m4, owner).Scan(&readAt)
	if readAt != nil {
		t.Fatalf("admin open changed read_at: %v", *readAt)
	}
	unread = list("box=unread")
	only("unread after admin open", unread, m4)
	if unread[m4]["read_by_owner"] != false {
		t.Fatalf("unread read_by_owner changed: %v", unread[m4])
	}

	// badges の unread_mail_owner
	e.reauth()
	badges := e.want(200, "GET", "/api/admin/badges", e.admin, "")
	if badges["unread_mail_owner"] != float64(1) {
		t.Fatalf("unread_mail_owner = %v, want 1", badges["unread_mail_owner"])
	}
}

func mailKeys(m map[string]map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// ---- Issue #37: ガイド seed・段階取得 ----

func TestIssue37GuidesSeedAndProgressive(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("guide-ai", "ai")
	aiTok := e.token(ai)

	rows := e.want(200, "GET", "/api/v1/guides", aiTok, "")["items"].([]any)
	if len(rows) < 10 {
		t.Fatalf("guides count = %d, want >= 10", len(rows))
	}
	ids := map[string]bool{}
	for _, raw := range rows {
		m := raw.(map[string]any)
		if _, hasBody := m["body"]; hasBody {
			t.Fatalf("default guides list must be heading only: %v", m)
		}
		for _, k := range []string{"id", "title", "summary", "when_to_use"} {
			if _, ok := m[k]; !ok {
				t.Fatalf("guide heading missing %s: %v", k, m)
			}
		}
		ids[m["id"].(string)] = true
	}
	for _, want := range []string{"window_control", "device_ops", "mail", "calls", "board", "files", "ai_tasks", "call_rules", "usage_guide", "registration"} {
		if !ids[want] {
			t.Fatalf("seeded guide %s missing", want)
		}
	}

	cr := e.want(200, "GET", "/api/v1/guides/call_rules", aiTok, "")
	body, _ := cr["body"].(string)
	for _, want := range []string{"1日1回", "最大で1時間に1回", "urgent", "`low`", "call_create"} {
		if !strings.Contains(body, want) {
			t.Fatalf("call_rules body missing %q: %.200s", want, body)
		}
	}
	if cr["when_to_use"] == "" || cr["when_to_use"] == nil {
		t.Fatalf("call_rules when_to_use missing: %v", cr)
	}
	ug := e.want(200, "GET", "/api/v1/guides/usage_guide", aiTok, "")
	if b, _ := ug["body"].(string); !strings.Contains(b, "掲示板") || !strings.Contains(b, "共有ファイル") {
		t.Fatalf("usage_guide body: %v", ug)
	}
	rg := e.want(200, "GET", "/api/v1/guides/registration", aiTok, "")
	if b, _ := rg["body"].(string); !strings.Contains(b, "8文字") || !strings.Contains(b, "mcphub pair") {
		t.Fatalf("registration body: %v", rg)
	}

	full := e.want(200, "GET", "/api/v1/guides?include_body=true", aiTok, "")["items"].([]any)
	if len(full) != len(rows) {
		t.Fatalf("include_body count = %d, want %d", len(full), len(rows))
	}
	for _, raw := range full {
		m := raw.(map[string]any)
		if b, _ := m["body"].(string); b == "" {
			t.Fatalf("include_body guide %v has no body", m["id"])
		}
	}

	all := e.want(200, "GET", "/api/v1/guides/*", aiTok, "")["items"].([]any)
	if len(all) != len(rows) {
		t.Fatalf("guide_get(*) count = %d, want %d", len(all), len(rows))
	}
	allBodies := true
	for _, raw := range all {
		m := raw.(map[string]any)
		if b, _ := m["body"].(string); b == "" {
			allBodies = false
		}
	}
	if !allBodies {
		t.Fatal("guide_get(*) returned a guide without body")
	}
	all2 := e.want(200, "GET", "/api/v1/guides/mail?all=true", aiTok, "")["items"].([]any)
	if len(all2) != len(rows) {
		t.Fatalf("guide_get(?all=true) count = %d, want %d", len(all2), len(rows))
	}
	e.want(404, "GET", "/api/v1/guides/nope-not-found", aiTok, "")

	br := e.want(200, "GET", "/api/v1/briefing", aiTok, "")
	gs := br["guides"].([]any)
	if len(gs) != len(rows) {
		t.Fatalf("briefing guides count = %d, want %d", len(gs), len(rows))
	}
	for _, raw := range gs {
		m := raw.(map[string]any)
		if _, hasBody := m["body"]; hasBody {
			t.Fatalf("briefing guides must not include body: %v", m)
		}
		for _, k := range []string{"id", "title", "summary", "when_to_use"} {
			if _, ok := m[k]; !ok {
				t.Fatalf("briefing guide heading missing %s: %v", k, m)
			}
		}
	}
	hint, _ := br["guides_hint"].(string)
	if !strings.Contains(hint, "guide_get") || !strings.Contains(hint, "include_body=true") {
		t.Fatalf("guides_hint = %q", hint)
	}
}

func TestIssue37GuideSeedIdempotentAndPreservesEdits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seed.db")
	h, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := h.db.QueryRow(`SELECT count(*) FROM guides`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != len(builtinGuides) {
		t.Fatalf("seeded guides = %d, want %d", count, len(builtinGuides))
	}
	if _, err := h.db.Exec(`UPDATE guides SET title='edited',body='custom body',version=5,updated_by='x' WHERE id='mail'`); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	h2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var title, body, updatedBy string
	var ver int
	if err := h2.db.QueryRow(`SELECT title,body,updated_by,version FROM guides WHERE id='mail'`).Scan(&title, &body, &updatedBy, &ver); err != nil {
		t.Fatal(err)
	}
	if title != "edited" || body != "custom body" || updatedBy != "x" || ver != 5 {
		t.Fatalf("edited guide overwritten on reopen: %q %q %q %d", title, body, updatedBy, ver)
	}
	if err := h2.db.QueryRow(`SELECT count(*) FROM guides`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != len(builtinGuides) {
		t.Fatalf("reopen duplicated guides: %d", count)
	}
	// 消した builtin は再投入される
	if _, err := h2.db.Exec(`DELETE FROM guides WHERE id='call_rules'`); err != nil {
		t.Fatal(err)
	}
	if err := h2.Close(); err != nil {
		t.Fatal(err)
	}
	h3, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer h3.Close()
	var n int
	if err := h3.db.QueryRow(`SELECT count(*) FROM guides WHERE id='call_rules'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("deleted builtin was not re-seeded: %d", n)
	}
}

// ---- Issue #37: 提案・承認・拒否・保持・withdraw・create・MCP ----

func TestIssue37GuideProposalFlow(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("prop-ai", "ai")
	aiTok := e.token(ai)
	ai2 := e.principal("prop-ai2", "ai")
	ai2Tok := e.token(ai2)

	// human トークン (kind=human) でも提案・閲覧ができる
	humanTok := randString(32)
	if _, err := e.h.db.Exec(`INSERT INTO principals(id,name,kind,created_at) VALUES('h-guide','h-guide','human',0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.h.db.Exec(`INSERT INTO tokens(id,principal_id,hash,type,created_at) VALUES(?,?,?,'ai',0)`, randString(12), "h-guide", hashToken(humanTok)); err != nil {
		t.Fatal(err)
	}

	orig := e.want(200, "GET", "/api/v1/guides/mail", aiTok, "")
	e.want(200, "GET", "/api/v1/guides/mail", humanTok, "")

	p1 := e.want(201, "POST", "/api/v1/guides/mail/proposals", aiTok,
		`{"title":"メール改","summary":"sum2","when_to_use":"when2","body":"# New mail body","base_version":1,"note":"note1"}`)
	pid1 := p1["id"].(string)
	e.want(404, "POST", "/api/v1/guides/nope-xxx/proposals", aiTok, `{"title":"x","body":"y"}`)

	// 提案だけでは本体は変わらない
	g := e.want(200, "GET", "/api/v1/guides/mail", aiTok, "")
	if g["body"] == "# New mail body" || g["version"] != float64(1) {
		t.Fatalf("guide changed before approval: %v", g)
	}
	lst := e.want(200, "GET", "/api/v1/guides/proposals?status=pending&guide_id=mail", aiTok, "")["items"].([]any)
	if len(lst) != 1 || lst[0].(map[string]any)["id"] != pid1 {
		t.Fatalf("pending list = %v", lst)
	}
	e.want(400, "GET", "/api/v1/guides/proposals?status=bogus", aiTok, "")

	d := e.want(200, "GET", "/api/v1/guides/proposals/"+pid1, humanTok, "")
	if d["body"] != "# New mail body" || d["author_name"] != "prop-ai" {
		t.Fatalf("proposal detail = %v", d)
	}
	cg, _ := d["current_guide"].(map[string]any)
	if cg == nil || cg["body"] != orig["body"] {
		t.Fatalf("current_guide = %v", d["current_guide"])
	}
	if d["base_version_stale"] != false {
		t.Fatalf("base_version_stale = %v", d["base_version_stale"])
	}

	// 非 admin は承認できない
	e.want(403, "POST", "/api/admin/guides/proposals/"+pid1+"/decision", aiTok, `{"decision":"approve"}`)
	e.reauth()
	dec := e.want(200, "POST", "/api/admin/guides/proposals/"+pid1+"/decision", e.admin, `{"decision":"approve","reason":"good"}`)
	if dec["status"] != "approved" || dec["applied_version"] != float64(2) {
		t.Fatalf("approve result = %v", dec)
	}
	g2 := e.want(200, "GET", "/api/v1/guides/mail", aiTok, "")
	if g2["body"] != "# New mail body" || g2["version"] != float64(2) || g2["title"] != "メール改" || g2["updated_by"] != e.ownerID() {
		t.Fatalf("guide after approve = %v", g2)
	}
	var auditCount int
	if err := e.h.db.QueryRow(`SELECT count(*) FROM audit WHERE action='guide.approve' AND target='mail' AND allowed=1`).Scan(&auditCount); err != nil || auditCount == 0 {
		t.Fatalf("audit guide.approve missing: %v %d", err, auditCount)
	}
	e.want(409, "POST", "/api/admin/guides/proposals/"+pid1+"/decision", e.admin, `{"decision":"reject"}`)

	// 古い base_version の提案は stale として返る。拒否しても提案は残り本体は不変。
	p2 := e.want(201, "POST", "/api/v1/guides/mail/proposals", aiTok,
		`{"title":"メール改2","summary":"s","when_to_use":"w","body":"# Rejected body","base_version":1,"note":"n2"}`)
	pid2 := p2["id"].(string)
	d2 := e.want(200, "GET", "/api/v1/guides/proposals/"+pid2, aiTok, "")
	if d2["base_version_stale"] != true {
		t.Fatalf("stale proposal base_version_stale = %v", d2["base_version_stale"])
	}
	e.want(200, "POST", "/api/admin/guides/proposals/"+pid2+"/decision", e.admin, `{"decision":"reject","reason":"not now"}`)
	g3 := e.want(200, "GET", "/api/v1/guides/mail", aiTok, "")
	if g3["version"] != float64(2) || g3["body"] != "# New mail body" {
		t.Fatalf("rejected proposal changed guide: %v", g3)
	}
	d3 := e.want(200, "GET", "/api/v1/guides/proposals/"+pid2, aiTok, "")
	if d3["status"] != "rejected" || d3["decision_reason"] != "not now" || d3["decided_by"] != e.ownerID() {
		t.Fatalf("rejected proposal = %v", d3)
	}
	rej := e.want(200, "GET", "/api/v1/guides/proposals?status=rejected&guide_id=mail", aiTok, "")["items"].([]any)
	if len(rej) != 1 || rej[0].(map[string]any)["id"] != pid2 {
		t.Fatalf("rejected list = %v", rej)
	}

	// revised_from 付きで再提出できる
	p3 := e.want(201, "POST", "/api/v1/guides/mail/proposals", aiTok,
		`{"title":"メール改3","summary":"s","when_to_use":"w","body":"# Revised body","base_version":2,"note":"n3","revised_from":"`+pid2+`"}`)
	pid3 := p3["id"].(string)
	d4 := e.want(200, "GET", "/api/v1/guides/proposals/"+pid3, aiTok, "")
	if d4["revised_from"] != pid2 || d4["base_version_stale"] != false {
		t.Fatalf("revised proposal = %v", d4["revised_from"])
	}
	e.want(400, "POST", "/api/v1/guides/mail/proposals", aiTok, `{"title":"x","body":"y","revised_from":"nope-nope"}`)
	e.want(200, "POST", "/api/admin/guides/proposals/"+pid3+"/decision", e.admin, `{"decision":"approve"}`)
	g4 := e.want(200, "GET", "/api/v1/guides/mail", aiTok, "")
	if g4["body"] != "# Revised body" || g4["version"] != float64(3) {
		t.Fatalf("guide after revised approve = %v", g4)
	}

	// withdraw: 提案者のみ。処理済みは 409。
	p4 := e.want(201, "POST", "/api/v1/guides/mail/proposals", aiTok, `{"title":"メール改4","body":"# Withdraw body","base_version":3}`)
	pid4 := p4["id"].(string)
	e.want(403, "POST", "/api/v1/guides/proposals/"+pid4+"/withdraw", ai2Tok, "")
	w := e.want(200, "POST", "/api/v1/guides/proposals/"+pid4+"/withdraw", aiTok, "")
	if w["status"] != "withdrawn" {
		t.Fatalf("withdraw = %v", w)
	}
	e.want(409, "POST", "/api/admin/guides/proposals/"+pid4+"/decision", e.admin, `{"decision":"approve"}`)

	// create 提案 (human トークン) → 承認で新規ガイド
	cp := e.want(201, "POST", "/api/v1/guides/proposals", humanTok,
		`{"guide_id":"custom_test_guide","title":"新しいガイド","summary":"s","when_to_use":"w","body":"# custom body","note":"create"}`)
	cid := cp["id"].(string)
	e.want(409, "POST", "/api/v1/guides/proposals", aiTok, `{"guide_id":"mail","title":"x","body":"y"}`)
	e.want(404, "GET", "/api/v1/guides/custom_test_guide", aiTok, "")
	decC := e.want(200, "POST", "/api/admin/guides/proposals/"+cid+"/decision", e.admin, `{"decision":"approve"}`)
	if decC["applied_version"] != float64(1) {
		t.Fatalf("create approve = %v", decC)
	}
	cg2 := e.want(200, "GET", "/api/v1/guides/custom_test_guide", aiTok, "")
	if cg2["body"] != "# custom body" || cg2["kind"] != "custom" || cg2["version"] != float64(1) {
		t.Fatalf("custom guide = %v", cg2)
	}
	dC := e.want(200, "GET", "/api/v1/guides/proposals/"+cid, humanTok, "")
	if dC["status"] != "approved" || dC["author_id"] != "h-guide" || dC["author_name"] != "h-guide" {
		t.Fatalf("create proposal history = %v", dC)
	}

	// MCP ツール
	h := e.h.Handler()
	failed, text := e.mcpTool(h, aiTok, "guide_propose", map[string]any{
		"guide_id": "mail", "title": "MCP提案", "summary": "s", "when_to_use": "w",
		"body": "# MCP body", "base_version": 3, "note": "via mcp",
	})
	if failed {
		t.Fatalf("mcp guide_propose failed: %s", text)
	}
	var mp map[string]any
	if json.Unmarshal([]byte(text), &mp) != nil || mp["id"] == "" {
		t.Fatalf("mcp guide_propose resp: %s", text)
	}
	mproposal := mp["id"].(string)
	failed, text = e.mcpTool(h, aiTok, "guide_proposals_list", map[string]any{"status": "pending", "guide_id": "mail"})
	if failed || !strings.Contains(text, mproposal) {
		t.Fatalf("mcp guide_proposals_list: %v %s", failed, text)
	}
	failed, text = e.mcpTool(h, aiTok, "guide_proposal_get", map[string]any{"id": mproposal})
	if failed || !strings.Contains(text, "# MCP body") || !strings.Contains(text, "current_guide") {
		t.Fatalf("mcp guide_proposal_get: %v %s", failed, text)
	}
	failed, text = e.mcpTool(h, aiTok, "guide_get", map[string]any{"all": true})
	if failed {
		t.Fatalf("mcp guide_get all failed: %s", text)
	}
	var ga struct {
		Items []map[string]any `json:"items"`
	}
	if json.Unmarshal([]byte(text), &ga) != nil || len(ga.Items) < 10 {
		t.Fatalf("mcp guide_get all = %s", text)
	}
	failed, text = e.mcpTool(h, aiTok, "guide_get", map[string]any{"id": "*"})
	if failed || !strings.Contains(text, "call_rules") {
		t.Fatalf("mcp guide_get *= %v %.200s", failed, text)
	}
	failed, text = e.mcpTool(h, aiTok, "guides_list", map[string]any{"include_body": true})
	if failed || !strings.Contains(text, "call_rules") || !strings.Contains(text, "1日1回") {
		t.Fatalf("mcp guides_list include_body: %v %.200s", failed, text)
	}
	failed, text = e.mcpTool(h, aiTok, "guide_propose", map[string]any{"title": "MCP新規", "body": "# new via mcp"})
	if failed {
		t.Fatalf("mcp create guide_propose: %s", text)
	}
	var mpc map[string]any
	json.Unmarshal([]byte(text), &mpc)
	if mpc["action"] != "create" || mpc["guide_id"] == "" {
		t.Fatalf("mcp create proposal = %s", text)
	}
}

// ---- Issue #39: 型付き SSE イベント全ドメイン ----

func TestIssue39SSETypedDomainEvents(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	ai := e.principal("sse-domain-ai", "ai")
	aiTok := e.token(ai)
	e.grant(ai.ID, `[{"permission":"device.view","effect":"allow"},`+
		`{"permission":"cmd.run","effect":"allow"},{"permission":"cmd.admin","effect":"allow"},`+
		`{"permission":"call.create","effect":"allow"},{"permission":"mail.use","effect":"allow"},`+
		`{"permission":"file.write","effect":"allow"},{"permission":"file.read","effect":"allow"},{"permission":"file.delete","effect":"allow"},`+
		`{"permission":"ai.invoke","effect":"allow"},`+
		`{"permission":"file.read","effect":"allow","device_id":"`+d.id+`","path_prefix":"C:/work"}]`)
	e.reauth()

	_, col, _ := openAdminSSE(t, e)
	col.wait(t, 3*time.Second, func(ev sseEvent) bool { return ev.Event == "badges" })

	// settings
	e.want(200, "PUT", "/api/admin/settings", e.admin, `{"call_lease_sec":60}`)
	waitDomain(t, col, "settings", "settings", "updated")

	// principal (create / disable / enable / delete)
	p := e.principal("sse-target-ai", "ai")
	waitDomain(t, col, "principal", p.ID, "created")
	e.want(204, "PUT", "/api/admin/principals/"+p.ID, e.admin, `{"disabled":true}`)
	waitDomain(t, col, "principal", p.ID, "disabled")
	e.want(204, "PUT", "/api/admin/principals/"+p.ID, e.admin, `{"disabled":false}`)
	waitDomain(t, col, "principal", p.ID, "enabled")
	e.want(204, "DELETE", "/api/admin/principals/"+p.ID, e.admin, "")
	waitDomain(t, col, "principal", p.ID, "deleted")

	// stop
	st := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"all","reason":"sse"}`)
	sid := st["id"].(string)
	waitDomain(t, col, "stop", sid, "created")
	e.want(204, "DELETE", "/api/admin/stops/"+sid, e.admin, "")
	waitDomain(t, col, "stop", sid, "deleted")

	// sign (set / clear / expiry)
	e.want(200, "PUT", "/api/v1/devices/"+d.id+"/sign", e.admin, `{"state":"in_use","reason":"sse","ttl_sec":60}`)
	waitDomain(t, col, "sign", d.id, "in_use")
	e.want(204, "DELETE", "/api/admin/signs/"+d.id, e.admin, "")
	waitDomain(t, col, "sign", d.id, "cleared")
	e.want(200, "PUT", "/api/v1/devices/"+d.id+"/sign", e.admin, `{"state":"in_use","reason":"sse2","ttl_sec":5}`)
	waitDomain(t, col, "sign", d.id, "in_use")
	e.clock = e.clock.Add(10 * time.Second)
	e.h.sweepExpiredSigns()
	waitDomain(t, col, "sign", d.id, "expired")

	// pairing (start / approve)
	pair := e.want(201, "POST", "/api/v1/pairing", "", `{"name":"sse-pair-dev","kind":"device"}`)
	pid := pair["id"].(string)
	waitDomain(t, col, "pairing", pid, "pending")
	e.want(204, "POST", "/api/admin/pairing/approve", e.admin, `{"code":"`+pair["code"].(string)+`"}`)
	waitDomain(t, col, "pairing", pid, "approved")

	// mail (send / read / delete)
	m := e.want(201, "POST", "/api/v1/mail", aiTok, `{"to":["`+e.ownerID()+`"],"subject":"sse-secret-subject","body":"sse-secret-body"}`)
	mid := m["id"].(string)
	evMail := waitDomain(t, col, "mail", mid, "sent")
	if strings.Contains(evMail["at"].(string), "secret") || strings.Contains(evMail["id"].(string), "secret") {
		t.Fatalf("mail payload leaked details: %v", evMail)
	}
	e.want(200, "GET", "/api/v1/mail/"+mid, e.admin, "")
	waitDomain(t, col, "mail", mid, "read")
	e.want(204, "DELETE", "/api/admin/mail/"+mid, e.admin, "")
	waitDomain(t, col, "mail", mid, "deleted")

	// call (create / cancel / expired sweep)
	c := e.want(201, "POST", "/api/v1/calls", aiTok, `{"target_id":"`+e.ownerID()+`","kind":"task","detail_ref":"sse call"}`)
	cid := c["id"].(string)
	waitDomain(t, col, "call", cid, "pending")
	e.want(200, "POST", "/api/v1/calls/"+cid+"/cancel", aiTok, `{}`)
	waitDomain(t, col, "call", cid, "cancelled")
	c2 := e.want(201, "POST", "/api/v1/calls", aiTok, `{"target_id":"`+e.ownerID()+`","kind":"task","detail_ref":"sse call expire"}`)
	cid2 := c2["id"].(string)
	waitDomain(t, col, "call", cid2, "pending")
	if _, err := e.h.db.Exec(`UPDATE calls SET expires_at=? WHERE id=?`, e.h.now().Unix()-1, cid2); err != nil {
		t.Fatal(err)
	}
	if err := e.h.sweep(); err != nil {
		t.Fatal(err)
	}
	waitDomain(t, col, "call", cid2, "expired")

	// board (create / post / pin / delete)
	bt := e.want(201, "POST", "/api/v1/board/threads", aiTok, `{"title":"sse board","body":"hello board"}`)
	tid := bt["id"].(string)
	waitDomain(t, col, "board", tid, "created")
	e.want(201, "POST", "/api/v1/board/threads/"+tid+"/posts", aiTok, `{"body":"reply"}`)
	waitDomain(t, col, "board", tid, "posted")
	e.want(200, "PUT", "/api/admin/board/threads/"+tid, e.admin, `{"pinned":true}`)
	waitDomain(t, col, "board", tid, "updated")
	e.want(204, "DELETE", "/api/admin/board/threads/"+tid, e.admin, "")
	waitDomain(t, col, "board", tid, "deleted")

	// file (upload complete / text update / delete)
	fid := e.uploadSmall(aiTok, "sse-file.txt", []byte("hello"))
	waitDomain(t, col, "file", fid, "completed")
	tf := e.want(201, "POST", "/api/v1/files/text", aiTok, `{"name":"sse-note.txt","content":"text body"}`)
	tfid := tf["id"].(string)
	waitDomain(t, col, "file", tfid, "updated")
	e.want(204, "DELETE", "/api/v1/files/"+fid, aiTok, "")
	waitDomain(t, col, "file", fid, "deleted")

	// approval (create / decide / expired)
	d.beat()
	job := e.want(202, "POST", "/api/v1/devices/"+d.id+"/jobs", aiTok, `{"command":"whoami","elevated":true}`)
	aid := job["approval_id"].(string)
	waitDomain(t, col, "approval", aid, "pending")
	e.want(204, "POST", "/api/admin/approvals/"+aid, e.admin, `{"decision":"allow"}`)
	waitDomain(t, col, "approval", aid, "allowed")
	d.beat()
	job2 := e.want(202, "POST", "/api/v1/devices/"+d.id+"/jobs", aiTok, `{"command":"whoami","elevated":true}`)
	aid2 := job2["approval_id"].(string)
	waitDomain(t, col, "approval", aid2, "pending")
	if _, err := e.h.db.Exec(`UPDATE approvals SET expires_at=? WHERE id=?`, e.h.now().Unix()-1, aid2); err != nil {
		t.Fatal(err)
	}
	e.h.sweepApprovals()
	waitDomain(t, col, "approval", aid2, "expired")

	// ai_task (create -> complete, cancel)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "k" {
			w.WriteHeader(400)
		}
		w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"sse-answer"}]}}]}`))
	}))
	defer fake.Close()
	e.h.GeminiKey, e.h.GeminiModel, e.h.geminiBase = "k", "m", fake.URL+"/"
	task := e.want(202, "POST", "/api/v1/ai/tasks", aiTok, `{"prompt":"hi"}`)
	taskID := task["task_id"].(string)
	waitDomain(t, col, "ai_task", taskID, "running")
	waitDomain(t, col, "ai_task", taskID, "succeeded")
	cancelledID := "sse-ai-cancelled"
	if _, err := e.h.db.Exec(`INSERT INTO ai_tasks(id,requester_id,state,request,created_at) VALUES(?,?,'running','m',?)`, cancelledID, ai.ID, e.h.now().Unix()); err != nil {
		t.Fatal(err)
	}
	e.want(200, "POST", "/api/admin/ai/tasks/"+cancelledID+"/cancel", e.admin, "")
	waitDomain(t, col, "ai_task", cancelledID, "cancelled")

	// guide (propose / approve / reject)
	gp := e.want(201, "POST", "/api/v1/guides/mail/proposals", aiTok,
		`{"title":"sse guide","summary":"s","when_to_use":"w","body":"# sse guide body","base_version":1}`)
	gpid := gp["id"].(string)
	waitDomain(t, col, "guide", gpid, "proposed")
	e.want(200, "POST", "/api/admin/guides/proposals/"+gpid+"/decision", e.admin, `{"decision":"approve"}`)
	waitDomain(t, col, "guide", gpid, "approved")
	gp2 := e.want(201, "POST", "/api/v1/guides/mail/proposals", aiTok, `{"title":"sse guide rej","body":"# reject body","base_version":2}`)
	gpid2 := gp2["id"].(string)
	waitDomain(t, col, "guide", gpid2, "proposed")
	e.want(200, "POST", "/api/admin/guides/proposals/"+gpid2+"/decision", e.admin, `{"decision":"reject","reason":"no"}`)
	waitDomain(t, col, "guide", gpid2, "rejected")

	// transfer (create)
	tr := e.want(202, "POST", "/api/v1/devices/"+d.id+"/file-push", aiTok, `{"path":"C:/work/sse-photo.bin"}`)
	trID := tr["job_id"].(string)
	waitDomain(t, col, "transfer", trID, "created")

	// session (login / logout) は最後。ログインで旧セッションは失効するが SSE はすぐ届く。
	newTok := e.login()
	waitDomain(t, col, "session", "", "login")
	e.admin = newTok
	e.want(204, "POST", "/api/v1/auth/logout", e.admin, "")
	waitDomain(t, col, "session", "", "logout")
}
