package hub

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// ---- Issue #25: 統合監査ログ GET /api/admin/logs ----

func (e *env) logsRaw(path string) map[string]any {
	return e.want(200, "GET", "/api/admin/logs"+path, e.admin, "")
}

func logItems(out map[string]any) []map[string]any {
	raw, _ := out["items"].([]any)
	items := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		if m, ok := r.(map[string]any); ok {
			items = append(items, m)
		}
	}
	return items
}

func logIDs(out map[string]any) []string {
	var ids []string
	for _, it := range logItems(out) {
		ids = append(ids, it["id"].(string))
	}
	return ids
}

func findLog(out map[string]any, id string) map[string]any {
	for _, it := range logItems(out) {
		if it["id"] == id {
			return it
		}
	}
	return nil
}

// TestIssue25CommandLogRecordedOnSubmit は recordCommandLog が screen_logs に
// action='command' (job_id と detail: command/cwd/elevated) を残すこと、
// 統合ログの kind=command に audit と op の両方が出ることを確かめる。
func TestIssue25CommandLogRecordedOnSubmit(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	ai := e.principal("cmd-ai", "ai")
	tok := e.token(ai)
	e.grant(ai.ID, `[{"permission":"device.view","effect":"allow"},{"permission":"cmd.run","effect":"allow"},{"permission":"cmd.admin","effect":"allow"}]`)
	d.beat()

	out := e.want(202, "POST", "/api/v1/devices/"+d.id+"/jobs", tok, `{"command":"echo hi","cwd":"C:/work","elevated":false}`)
	jobID := out["job_id"].(string)

	var action, gotJob, detail string
	if err := e.h.db.QueryRow(`SELECT action,coalesce(job_id,''),coalesce(detail,'') FROM screen_logs WHERE job_id=?`, jobID).Scan(&action, &gotJob, &detail); err != nil {
		t.Fatalf("screen_logs に command 行がない: %v", err)
	}
	if action != "command" || gotJob != jobID {
		t.Fatalf("screen_logs: action=%q job_id=%q", action, gotJob)
	}
	var dm map[string]any
	if json.Unmarshal([]byte(detail), &dm) != nil {
		t.Fatalf("detail が JSON でない: %q", detail)
	}
	if dm["command"] != "echo hi" || dm["cwd"] != "C:/work" || dm["elevated"] != false {
		t.Fatalf("detail = %v", dm)
	}

	all := e.logsRaw("?kind=command&limit=20")
	var opRow, auditRow map[string]any
	for _, it := range logItems(all) {
		if it["kind"] != "command" {
			t.Fatalf("kind=command に別 kind: %v", it)
		}
		if it["source"] == "op" && it["job_id"] == jobID {
			opRow = it
		}
		if it["source"] == "audit" && it["action"] == "job.command" && it["target"] == jobID {
			auditRow = it
		}
	}
	if opRow == nil {
		t.Fatalf("kind=command に op のコマンド行がない: %v", logIDs(all))
	}
	if auditRow == nil {
		t.Fatalf("kind=command に audit の job.command が無い: %v", logIDs(all))
	}
	// source=op の共通形
	if opRow["summary"] != "echo hi" {
		t.Errorf("summary = %v", opRow["summary"])
	}
	if opRow["actor_name"] != "cmd-ai" || opRow["actor_id"] != ai.ID || opRow["actor_kind"] != "ai" {
		t.Errorf("actor enrichment = %v / %v / %v", opRow["actor_name"], opRow["actor_id"], opRow["actor_kind"])
	}
	if opRow["device_id"] != d.id || opRow["device_name"] != "win" {
		t.Errorf("device enrichment = %v / %v", opRow["device_id"], opRow["device_name"])
	}
	if opRow["allowed"] != true || opRow["read"] != false {
		t.Errorf("allowed/read = %v %v", opRow["allowed"], opRow["read"])
	}
	od, _ := opRow["detail"].(map[string]any)
	if od["command"] != "echo hi" || od["cwd"] != "C:/work" || od["elevated"] != false {
		t.Errorf("op detail = %v", od)
	}
	if opRow["ref"] == nil || opRow["ref"].(map[string]any)["id"] != jobID {
		t.Errorf("op ref = %v", opRow["ref"])
	}
	// source=audit の共通形
	if auditRow["allowed"] != true || auditRow["read"] != false || auditRow["actor_name"] != "cmd-ai" {
		t.Errorf("audit row = %v", auditRow)
	}
	if !strings.HasPrefix(auditRow["id"].(string), "audit:") {
		t.Errorf("audit id = %v", auditRow["id"])
	}
	ad, _ := auditRow["detail"].(map[string]any)
	// 未実行 (queued) でも recordCommandLog の detail から command を補う
	if ad["command"] != "echo hi" || ad["cwd"] != "C:/work" {
		t.Errorf("audit detail (queued enrichment) = %v", ad)
	}

	// 実行して終了コードが付くと exit_code / job_state が出る
	if jobs := d.poll(); len(jobs) != 1 {
		t.Fatalf("dispatch: %v", jobs)
	}
	d.finish(jobID, "succeeded", "hi")
	all2 := e.logsRaw("?kind=command&limit=20")
	for _, it := range logItems(all2) {
		if it["source"] == "op" && it["job_id"] == jobID {
			d2 := it["detail"].(map[string]any)
			if d2["exit_code"] != float64(0) || d2["job_state"] != "succeeded" {
				t.Errorf("実行後の detail = %v", d2)
			}
			if d2["command"] != "echo hi" {
				t.Errorf("実行後の command = %v", d2["command"])
			}
		}
	}

	// 管理者コマンド (承認待ち) も提出時点で記録される
	d.beat()
	out2 := e.want(202, "POST", "/api/v1/devices/"+d.id+"/jobs", tok, `{"command":"net user","elevated":true}`)
	if out2["state"] != "awaiting_approval" {
		t.Fatalf("state = %v", out2["state"])
	}
	var el bool
	var detail2 string
	if err := e.h.db.QueryRow(`SELECT detail FROM screen_logs WHERE job_id=?`, out2["job_id"]).Scan(&detail2); err != nil {
		t.Fatalf("承認待ちのコマンドログがない: %v", err)
	}
	_ = json.Unmarshal([]byte(detail2), &struct {
		Elevated *bool `json:"elevated"`
	}{Elevated: &el})
	if !strings.Contains(detail2, `"elevated":true`) || !strings.Contains(detail2, "net user") {
		t.Fatalf("承認待ちの detail = %s", detail2)
	}
}

// TestIssue25UnifiedMergeKindCursorNoise は時系列マージ・kind・result・actor・q・
// include_read (閲覧ノイズ)・複合カーソルでのページ送り・activity seq の非混入を確かめる。
func TestIssue25UnifiedMergeKindCursorNoise(t *testing.T) {
	e := newEnv(t)
	owner := e.ownerID()
	ai := e.principal("log-ai", "ai")
	d := e.newPC()
	sess := &session{Principal: Principal{ID: ai.ID, Name: "log-ai", Kind: "ai"}}
	e.clock = time.Unix(1767000000, 0)

	// 同じ時刻に audit と op を混ぜて作る (タイの並びも確認する)
	e.h.audit(ai.ID, "mail.send", "m-1", true, "to=owner subject=hello")
	tSame := e.clock
	e.h.recordScreenshotLog(sess, d.id, "101", []byte(`{"capture_id":"cap-1","mime_type":"image/png","width":64,"height":32,"window_title":"Notepad","app":"notepad.exe","image_base64":"`+base64.StdEncoding.EncodeToString([]byte("PNGDATA"))+`"}`))
	e.h.recordScreenActionLogDetail(sess, d.id, "101", "cap-2", "click", "", map[string]any{"action": "click", "x": 10, "y": 20})
	e.clock = e.clock.Add(10 * time.Second)
	e.h.audit(ai.ID, "call.create", "c-1", true, "task")
	e.h.audit(ai.ID, "board.post.create", "p-1", true, "t-1")
	e.h.audit(ai.ID, "file.upload", "f-1", true, "a.txt")
	e.clock = e.clock.Add(10 * time.Second)
	e.h.audit(ai.ID, "approval.request", "ap-1", true, "file.write")
	e.h.audit(ai.ID, "stop.create", "stop-1", true, "all stopped")
	e.h.audit(ai.ID, "auth.signature", "/api/v1/x", false, "bad signature")
	e.clock = e.clock.Add(10 * time.Second)
	e.h.audit(ai.ID, "settings.update", "", true, `{"job_queue_expire_sec":301}`)
	e.h.audit(ai.ID, "admin.audit.list", "", true, "") // 閲覧ノイズ (read=true)
	e.h.audit(ai.ID, "admin.principals.read", ai.ID, true, "")
	e.h.audit(ai.ID, "job.input", "job-in-1", true, "click")
	e.clock = e.clock.Add(10 * time.Second)
	e.h.recordCommandLog(sess, d.id, "job-cmd-1", "whoami", "C:/tmp", false)
	e.h.audit(sess.ID, "job.command", "job-cmd-1", true, "コマンド実行 (cwd: C:/tmp)")

	// activity を大量に作り、seq が audit と別採番であることを確かめる
	for i := 0; i < 25; i++ {
		e.h.recordActivity("mail", ai.ID, owner, fmt.Sprintf("act-%d", i), "mail", fmt.Sprintf("m-%d", i), false, "")
	}

	all := e.logsRaw("?limit=200")
	items := logItems(all)
	if len(items) == 0 {
		t.Fatal("統合ログが空")
	}
	// 共通形の必須キーがすべての行にある
	required := []string{"id", "at", "source", "kind", "summary", "actor_id", "actor_name", "actor_kind",
		"device_id", "device_name", "window_id", "window_title", "ref", "allowed", "read", "detail", "image"}
	for _, it := range items {
		for _, k := range required {
			if _, ok := it[k]; !ok {
				t.Errorf("行 %v に共通キー %q がない: %v", it["id"], k, it)
			}
		}
		if it["source"] != "audit" && it["source"] != "op" {
			t.Errorf("source が audit|op 以外: %v", it["source"])
		}
		if id := it["id"].(string); strings.HasPrefix(id, "act_") {
			t.Errorf("activity が統合ログに混ざった: %v", id)
		}
	}
	// 閲覧ノイズ (read=true) は既定で出ない
	for _, it := range items {
		if it["read"] == true {
			t.Errorf("既定で read=true の行が出た: %v %v", it["id"], it["action"])
		}
	}
	noise := e.logsRaw("?include_read=1&limit=200")
	if findLog(noise, "audit:"+fmt.Sprint(e.auditSeqOf("admin.audit.list"))) == nil {
		// 念のため action でも確認
		found := false
		for _, it := range logItems(noise) {
			if it["action"] == "admin.audit.list" && it["read"] == true {
				found = true
			}
		}
		if !found {
			t.Error("include_read=1 で閲覧ノイズが出ない")
		}
	}

	// 時系列 (新しい順) で、同じ時刻では audit が先、op が後
	idx := func(pred func(map[string]any) bool) int {
		for i, it := range items {
			if pred(it) {
				return i
			}
		}
		return -1
	}
	iScreen := idx(func(m map[string]any) bool { return m["action"] == "screenshot" })
	iClick := idx(func(m map[string]any) bool { return m["action"] == "click" && m["source"] == "op" })
	iMail := idx(func(m map[string]any) bool { return m["action"] == "mail.send" })
	if iMail < 0 || iScreen < 0 || iClick < 0 {
		t.Fatalf("行の見つからないものがある: mail=%d screen=%d click=%d ids=%v", iMail, iScreen, iClick, logIDs(all))
	}
	// 同じ時刻は audit が先、op の中は seq の新しい順 (click が screenshot より後に入った)
	if !(iMail < iClick && iClick < iScreen) {
		t.Errorf("同じ時刻の並びが audit→新しい op→古い op でない: mail=%d click=%d screen=%d", iMail, iClick, iScreen)
	}
	if findLog(all, "audit:"+fmt.Sprint(e.auditSeqOf("mail.send")))["at"] != rfc(tSame.Unix()) {
		t.Errorf("at が一致しない")
	}
	// スクショ行の image は URL 参照だけ (画像本体は含めない)
	shot := items[iScreen]
	img, _ := shot["image"].(map[string]any)
	if img == nil || img["url"] != "/api/admin/screen/logs/"+shot["id"].(string)+"/image" || img["mime"] != "image/png" {
		t.Errorf("image = %v", shot["image"])
	}
	if b, _ := json.Marshal(shot); strings.Contains(string(b), "PNGDATA") || strings.Contains(string(b), "image_base64") {
		t.Error("画像本体が行に含まれた")
	}
	if shot["window_title"] != "Notepad" || shot["detail"].(map[string]any)["app"] != "notepad.exe" {
		t.Errorf("window enrichment = %v / %v", shot["window_title"], shot["detail"])
	}

	// kind フィルタ
	kindWant := map[string][]string{
		"mail":     {"mail.send"},
		"call":     {"call.create"},
		"board":    {"board.post.create"},
		"file":     {"file.upload"},
		"approval": {"approval.request"},
		"stop":     {"stop.create"},
		"security": {"auth.signature"},
		"admin":    {"settings.update"},
		"command":  {"job.command"},
	}
	for kind, actions := range kindWant {
		out := e.logsRaw("?kind=" + kind + "&limit=200")
		got := logItems(out)
		if len(got) == 0 {
			t.Errorf("kind=%s が空", kind)
			continue
		}
		for _, it := range got {
			if it["kind"] != kind {
				t.Errorf("kind=%s に %v の行: %v", kind, it["kind"], it["id"])
			}
		}
		for _, act := range actions {
			if idx := idxOfAction(got, act); idx < 0 {
				t.Errorf("kind=%s に action %s がない: %v", kind, act, logIDs(out))
			}
		}
	}
	if got := logItems(e.logsRaw("?kind=op&limit=200")); len(got) == 0 {
		t.Error("kind=op が空")
	} else {
		for _, it := range got {
			if it["kind"] != "op" || it["action"] == "command" {
				t.Errorf("kind=op の行が不正: %v %v", it["kind"], it["action"])
			}
		}
	}
	// command には op のコマンド行も audit の job.command も入る
	cmdOut := logItems(e.logsRaw("?kind=command&limit=200"))
	srcs := map[string]bool{}
	for _, it := range cmdOut {
		srcs[it["source"].(string)] = true
	}
	if !srcs["audit"] || !srcs["op"] {
		t.Errorf("kind=command に両 source が無い: %v", srcs)
	}

	// result フィルタ
	denied := logItems(e.logsRaw("?result=fail&limit=200"))
	if len(denied) != 1 || denied[0]["action"] != "auth.signature" || denied[0]["allowed"] != false {
		t.Errorf("result=fail = %v", denied)
	}
	for _, it := range logItems(e.logsRaw("?result=ok&limit=200")) {
		if it["allowed"] != true {
			t.Errorf("result=ok に拒否行: %v", it["id"])
		}
	}
	if got := logItems(e.logsRaw("?result=fail&kind=op&limit=200")); len(got) != 0 {
		t.Errorf("result=fail&kind=op は空のはず: %v", got)
	}

	// actor フィルタ (ID と名前の両方)
	byName := logItems(e.logsRaw("?actor=log-ai&limit=200"))
	byID := logItems(e.logsRaw("?actor=" + ai.ID + "&limit=200"))
	if len(byName) == 0 || len(byName) != len(byID) {
		t.Errorf("actor フィルタ: name=%d id=%d", len(byName), len(byID))
	}
	if got := logItems(e.logsRaw("?actor=nobody-here&limit=200")); len(got) != 0 {
		t.Errorf("unknown actor = %v", logIDs(map[string]any{"items": toAny(got)}))
	}

	// q フィルタ (audit の detail も op の window_title も引ける)
	qOut := logItems(e.logsRaw("?q=subject%3Dhello&limit=200"))
	if len(qOut) != 1 || qOut[0]["action"] != "mail.send" {
		t.Errorf("q audit = %v", qOut)
	}
	qShot := logItems(e.logsRaw("?q=Notepad&limit=200"))
	if len(qShot) == 0 {
		t.Errorf("q op でウィンドウ名が引けない: %v", qShot)
	}
	for _, it := range qShot {
		if it["source"] != "op" {
			t.Errorf("q op に audit 行が混じった: %v", it["id"])
		}
	}

	// 複合カーソルで全件を辿る (limit=2)
	seen := map[string]bool{}
	var walked []string
	cursorParam := ""
	for page := 0; page < 100; page++ {
		path := "?limit=2"
		if cursorParam != "" {
			path += "&before=" + cursorParam
		}
		out := e.logsRaw(path)
		for _, it := range logItems(out) {
			id := it["id"].(string)
			if seen[id] {
				t.Fatalf("ページ送りで重複: %s", id)
			}
			seen[id] = true
			walked = append(walked, id)
			cur := it["cursor"].(string)
			if !strings.HasPrefix(cur, logCursorPrefix) {
				t.Fatalf("cursor が複合カーソルでない: %q", cur)
			}
			dec, ok := decodeLogCursor(cur)
			if !ok || dec.Source != it["source"].(string) || dec.Seq != int64(it["seq"].(float64)) || rfc(dec.At) != it["at"].(string) {
				t.Fatalf("cursor の復号が行と一致しない: %v vs %v", dec, it)
			}
		}
		if out["has_more"] != true {
			break
		}
		nb, _ := out["next_before"].(string)
		if nb == "" || nb == cursorParam {
			t.Fatalf("next_before がない: %v", out)
		}
		cursorParam = nb
	}
	if len(walked) != len(items) {
		t.Fatalf("ページ送り件数 %d != 一括 %d", len(walked), len(items))
	}
	for i := range items {
		if walked[i] != items[i]["id"].(string) {
			t.Fatalf("ページ送りの順序が一括と違う: %d %s vs %s", i, walked[i], items[i]["id"])
		}
	}
	// 1件目の next_before で続きを取ると2件目からになり、1件目は戻ってこない
	first := e.logsRaw("?limit=1")
	if first["has_more"] != true {
		t.Fatalf("limit=1 has_more = %v", first["has_more"])
	}
	ids1 := logIDs(first)
	next := e.logsRaw("?limit=1&before=" + first["next_before"].(string))
	ids2 := logIDs(next)
	if len(ids2) != 1 || ids2[0] == ids1[0] || ids2[0] != items[1]["id"].(string) {
		t.Errorf("before ページ: %v then %v (want %v)", ids1, ids2, items[1]["id"])
	}

	// 不正なパラメータは 400
	for _, bad := range []string{"?kind=bogus", "?result=maybe", "?before=cur_AAAAAAAAAAA", "?before=garbage", "?limit=0", "?limit=9999", "?include_read=maybe"} {
		if code, _ := e.call("GET", "/api/admin/logs"+bad, e.admin, ""); code != 400 {
			t.Errorf("GET /api/admin/logs%s = %d, want 400", bad, code)
		}
	}
	// admin セッション以外は 403 / 未認証は 401
	aiTok := e.token(ai)
	if code, _ := e.call("GET", "/api/admin/logs", aiTok, ""); code != 403 {
		t.Errorf("AI token = %d, want 403", code)
	}
	if code, _ := e.call("GET", "/api/admin/logs", "", ""); code != 401 {
		t.Errorf("no token = %d, want 401", code)
	}
}

func toAny(in []map[string]any) []any {
	out := make([]any, len(in))
	for i, m := range in {
		out[i] = m
	}
	return out
}

func idxOfAction(items []map[string]any, action string) int {
	for i, it := range items {
		if it["action"] == action {
			return i
		}
	}
	return -1
}

func (e *env) auditSeqOf(action string) int64 {
	var seq int64
	e.h.db.QueryRow(`SELECT coalesce(max(seq),0) FROM audit WHERE action=?`, action).Scan(&seq)
	return seq
}

// TestIssue25EnrichmentJobsDetailAndWindow は jobs.detail (S-8) と
// screen_logs.window_title / app (N-2) による enrichment を確かめる。
func TestIssue25EnrichmentJobsDetailAndWindow(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("enrich-ai", "ai")
	d := e.newPC()
	e.clock = time.Unix(1767100000, 0)

	// jobs.detail に command / cwd / elevated / window 情報を持つジョブを直接用意する
	detailJSON := `{"command":"dir C:/work","payload_summary":"管理者コマンド実行 (cwd: C:/work)","cwd":"C:/work","elevated":true,"window_id":"101","window_title":"Notepad","app":"notepad.exe"}`
	if _, err := e.h.db.Exec(`INSERT INTO jobs(id,device_id,requester_id,kind,args,state,created_at,updated_at,exit_code,detail) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		"job-detail-1", d.id, ai.ID, "command", `{}`, "succeeded", e.clock.Unix(), e.clock.Unix(), 3, detailJSON); err != nil {
		t.Fatal(err)
	}
	e.h.audit(ai.ID, "job.command", "job-detail-1", true, "管理者コマンド実行 (cwd: C:/work)")

	// screen_logs は window_id だけを記録し、device_windows + ジョブからタイトルを引く
	e.h.upsertDeviceWindow(d.id, "202", "Hello Window", "hello.exe")
	sess := &session{Principal: Principal{ID: ai.ID, Name: "enrich-ai", Kind: "ai"}}
	e.h.recordScreenActionLogDetailWithWindow(sess, d.id, "202", "cap", "click", "job-detail-1", map[string]any{"action": "click", "x": 1, "y": 2}, "", "")

	out := e.logsRaw("?limit=50")
	var auditRow, opRow map[string]any
	for _, it := range logItems(out) {
		if it["source"] == "audit" && it["target"] == "job-detail-1" {
			auditRow = it
		}
		if it["source"] == "op" && it["job_id"] == "job-detail-1" && it["action"] == "click" {
			opRow = it
		}
	}
	if auditRow == nil || opRow == nil {
		t.Fatalf("行が見つからない: %v", logIDs(out))
	}
	if auditRow["device_id"] != d.id || auditRow["device_name"] != "win" {
		t.Errorf("audit device = %v / %v", auditRow["device_id"], auditRow["device_name"])
	}
	if auditRow["window_id"] != "101" || auditRow["window_title"] != "Notepad" {
		t.Errorf("audit window = %v / %v", auditRow["window_id"], auditRow["window_title"])
	}
	ad := auditRow["detail"].(map[string]any)
	if ad["command"] != "dir C:/work" || ad["cwd"] != "C:/work" || ad["elevated"] != true || ad["exit_code"] != float64(3) || ad["job_state"] != "succeeded" {
		t.Errorf("audit detail enrichment = %v", ad)
	}
	if ad["app"] != "notepad.exe" || ad["payload_summary"] != "管理者コマンド実行 (cwd: C:/work)" {
		t.Errorf("audit detail enrichment 2 = %v", ad)
	}
	if opRow["window_title"] != "Hello Window" || opRow["detail"].(map[string]any)["app"] != "hello.exe" {
		t.Errorf("op window enrichment = %v / %v", opRow["window_title"], opRow["detail"])
	}
	if opRow["window_label"] == "" || !strings.Contains(opRow["window_label"].(string), "Hello Window") {
		t.Errorf("window_label = %v", opRow["window_label"])
	}
	if opRow["detail"].(map[string]any)["exit_code"] != float64(3) {
		t.Errorf("op exit_code = %v", opRow["detail"])
	}
}
