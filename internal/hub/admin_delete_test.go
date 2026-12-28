package hub

import (
	"strings"
	"testing"
)

// TestDeletePrincipal は DELETE /api/admin/principals/{id} (端末の抹消) を確かめる。
func TestDeletePrincipal(t *testing.T) {
	e := newEnv(t)
	pc := e.principal("pc1", "device")
	ai := e.principal("a1", "ai")
	other := e.principal("other", "ai")
	pc2 := e.principal("pc2", "device")
	pcTok, aiTok, otherTok, pc2Tok := e.token(pc), e.token(ai), e.token(other), e.token(pc2)

	// ai には device.view を、pc には権限と表札(signs)を付けておく。
	e.reauth()
	e.want(200, "PUT", "/api/admin/principals/"+ai.ID+"/grants", e.admin,
		`[{"permission":"device.view","effect":"allow"}]`, "If-Match", `"1"`)
	e.want(200, "PUT", "/api/admin/principals/"+pc.ID+"/grants", e.admin,
		`[{"permission":"file.read","effect":"allow"}]`, "If-Match", `"1"`)
	if _, err := e.h.db.Exec(`INSERT INTO signs(device_id,state,set_by) VALUES(?,'free','x')`, pc.ID); err != nil {
		t.Fatal(err)
	}
	// 削除前: ai から device.view で pc と pc2 が見える。
	if items := e.want(200, "GET", "/api/v1/devices", aiTok, "")["items"].([]any); len(items) != 2 {
		t.Fatalf("削除前の devices = %d 件, want 2", len(items))
	}
	e.want(403, "GET", "/api/v1/devices", pcTok, "")

	// pc 宛ての停止と、pc が関係する承認待ちも作っておく。
	// (停止中は device.view が拒否されるので、一覧の確認のあとに作る)
	e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"device","target":"`+pc.ID+`"}`)
	if _, err := e.h.db.Exec(`INSERT INTO approvals(id,requester_id,job_id,permission,summary,state,expires_at,device_id)
		VALUES('ap-pc',?,'','input.control','x','pending',?,?)`, ai.ID, e.clock.now().Add(3600e9).Unix(), pc.ID); err != nil {
		t.Fatal(err)
	}

	// 端末の抹消。
	e.want(204, "DELETE", "/api/admin/principals/"+pc.ID, e.admin, "")

	// 一覧から消え、トークンは 401、権限・表札・停止・承認待ちも残らない。
	for _, it := range e.want(200, "GET", "/api/admin/principals", e.admin, "")["items"].([]any) {
		if it.(map[string]any)["id"] == pc.ID {
			t.Fatal("削除した PC が principals に残っている")
		}
	}
	if items := e.want(200, "GET", "/api/v1/devices", aiTok, "")["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != pc2.ID {
		t.Fatalf("削除後の devices = %v, want pc2 だけ", items)
	}
	e.want(401, "GET", "/api/v1/devices", pcTok, "")
	for _, q := range []struct {
		sql  string
		args []any
		name string
	}{
		{`SELECT count(*) FROM tokens WHERE principal_id=?`, []any{pc.ID}, "tokens"},
		{`SELECT count(*) FROM grants WHERE principal_id=?`, []any{pc.ID}, "grants"},
		{`SELECT count(*) FROM signs WHERE device_id=?`, []any{pc.ID}, "signs"},
		{`SELECT count(*) FROM stops WHERE target=?`, []any{pc.ID}, "stops"},
		{`SELECT count(*) FROM approvals WHERE id='ap-pc' AND state='pending'`, nil, "pending approvals"},
	} {
		var n int
		if err := e.h.db.QueryRow(q.sql, q.args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%s が %d 件残っている", q.name, n)
		}
	}
	var detail string
	if err := e.h.db.QueryRow(`SELECT detail FROM audit WHERE action='principal.delete' AND target=?`, pc.ID).Scan(&detail); err != nil {
		t.Fatalf("監査ログ principal.delete がない: %v", err)
	}
	if !strings.Contains(detail, "pc1") {
		t.Errorf("監査ログの detail = %q, 名前に pc1 がない", detail)
	}

	// AI も権限・トークンごと消せる。
	e.want(204, "DELETE", "/api/admin/principals/"+ai.ID, e.admin, "")
	e.want(401, "GET", "/api/v1/devices", aiTok, "")
	var n int
	if err := e.h.db.QueryRow(`SELECT count(*) FROM grants WHERE principal_id=?`, ai.ID).Scan(&n); err != nil || n != 0 {
		t.Errorf("削除した AI の grants = %d (err %v), want 0", n, err)
	}
	for _, it := range e.want(200, "GET", "/api/admin/principals", e.admin, "")["items"].([]any) {
		if it.(map[string]any)["id"] == ai.ID {
			t.Fatal("削除した AI が principals に残っている")
		}
	}

	// 管理者は消せない。存在しない ID は 404。
	var adminID string
	if err := e.h.db.QueryRow(`SELECT id FROM principals WHERE kind='admin'`).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	out := e.want(403, "DELETE", "/api/admin/principals/"+adminID, e.admin, "")
	if !strings.Contains(out["message"].(string), "管理者") {
		t.Errorf("管理者削除のメッセージ = %v", out["message"])
	}
	e.want(404, "DELETE", "/api/admin/principals/nope-not-exist", e.admin, "")

	// 管理者以外(AI・端末)は削除 API を呼べない。
	e.want(403, "DELETE", "/api/admin/principals/"+other.ID, otherTok, "")
	e.want(403, "DELETE", "/api/admin/principals/"+other.ID, pc2Tok, "")
	// すでに抹消した PC のトークンは使えない(401)。
	e.want(401, "DELETE", "/api/admin/principals/"+other.ID, pcTok, "")
	if code, _ := e.send("DELETE", "/api/admin/principals/"+other.ID, "", ""); code != 401 {
		t.Errorf("未認証の削除 = %d, want 401", code)
	}
	// other は消えていない。
	var still int
	e.h.db.QueryRow(`SELECT count(*) FROM principals WHERE id=?`, other.ID).Scan(&still)
	if still != 1 {
		t.Error("権限のない AI の削除要求で other が消えた")
	}
}
