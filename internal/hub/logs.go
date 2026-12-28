// v0.2.2 #25: 統合監査ログ GET /api/admin/logs。
// audit (監査) と screen_logs (PC 操作・コマンド実行ログ) を時系列マージし、
// 行の共通形 (id / at / source / kind / summary / ... / detail / image) で返す。
// 既存の /api/admin/audit と /api/admin/screen/logs は互換のため残す。
package hub

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const logCursorPrefix = "lcur_"

// logKinds は kind= に指定できる値。all 以外は行の kind と一致するものだけ返す。
var logKinds = []string{"all", "op", "command", "mail", "call", "board", "file", "approval", "stop", "security", "admin"}

// logCursor は複合カーソル (時刻 + source + seq)。
// 同じ時刻に audit と op が並んでも、source と seq の組で一意に位置を指せる。
type logCursor struct {
	At     int64
	Source string
	Seq    int64
}

func encodeLogCursor(at int64, source string, seq int64) string {
	raw := fmt.Sprintf("%d:%s:%d", at, source, seq)
	return logCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeLogCursor(raw string) (logCursor, bool) {
	raw = strings.TrimSpace(raw)
	enc, ok := strings.CutPrefix(raw, logCursorPrefix)
	if !ok {
		return logCursor{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return logCursor{}, false
	}
	parts := strings.Split(string(b), ":")
	if len(parts) != 3 || (parts[1] != "audit" && parts[1] != "op") {
		return logCursor{}, false
	}
	at, err1 := strconv.ParseInt(parts[0], 10, 64)
	seq, err2 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil || at < 0 || seq < 0 {
		return logCursor{}, false
	}
	return logCursor{At: at, Source: parts[1], Seq: seq}, true
}

// auditKindSQL は監査 action を kind の語彙へ分類する SQL 式。Go 側の auditLogKind と同じ規則。
const auditKindSQL = `CASE
 WHEN action='job.command' THEN 'command'
 WHEN action LIKE 'mail.%' THEN 'mail'
 WHEN action LIKE 'call.%' THEN 'call'
 WHEN action LIKE 'board.%' THEN 'board'
 WHEN action LIKE 'file.%' THEN 'file'
 WHEN action LIKE 'approval.%' THEN 'approval'
 WHEN action LIKE 'stop.%' THEN 'stop'
 WHEN action LIKE 'auth.%' OR action LIKE 'oauth.%' OR action LIKE 'pairing.%' OR action LIKE 'token.%' OR action LIKE 'client.%' OR action LIKE 'grants.%' OR action LIKE 'principal.%' OR action LIKE 'sign.%' OR action LIKE 'mcp.%' THEN 'security'
 WHEN action LIKE 'job.%' OR action LIKE 'screenshot.%' THEN 'op'
 ELSE 'admin'
END`

// auditLogKind は監査 action を kind の語彙 (op/command/mail/call/board/file/approval/stop/security/admin) に写す。
func auditLogKind(action string) string {
	switch {
	case action == "job.command":
		return "command"
	case strings.HasPrefix(action, "mail."):
		return "mail"
	case strings.HasPrefix(action, "call."):
		return "call"
	case strings.HasPrefix(action, "board."):
		return "board"
	case strings.HasPrefix(action, "file."):
		return "file"
	case strings.HasPrefix(action, "approval."):
		return "approval"
	case strings.HasPrefix(action, "stop."):
		return "stop"
	case strings.HasPrefix(action, "auth."), strings.HasPrefix(action, "oauth."), strings.HasPrefix(action, "pairing."),
		strings.HasPrefix(action, "token."), strings.HasPrefix(action, "client."), strings.HasPrefix(action, "grants."),
		strings.HasPrefix(action, "principal."), strings.HasPrefix(action, "sign."), strings.HasPrefix(action, "mcp."):
		return "security"
	case strings.HasPrefix(action, "job."), strings.HasPrefix(action, "screenshot."):
		return "op"
	}
	return "admin"
}

// auditReadOnlySQL は閲覧系 (読み取り専用) 監査 action を判定する SQL 式。
// isReadOnlyAuditAction と同じ規則で、既定 (include_read なし) はこの行を除く。
const auditReadOnlySQL = `(action IN ('admin.badges','admin.overview','admin.dashboard','admin.settings.read','admin.events.open','admin.audit.action-types','admin.pairing.pending','admin.screen.logs','admin.screen.image','admin.files.download')
 OR (action LIKE 'admin.%' AND (action LIKE '%.list' OR action LIKE '%.read')))`

var auditSummaryJP = map[string]string{
	"auth.login":            "ログイン",
	"auth.reauth":           "本人確認",
	"auth.signature":        "署名NG",
	"auth.recover":          "緊急復旧",
	"principal.create":      "主体作成",
	"principal.delete":      "主体抹消",
	"principal.disable":     "有効/無効切替",
	"principal.rename":      "主体名変更",
	"token.create":          "トークン発行",
	"token.revoke":          "トークン失効",
	"grants.replace":        "権限更新",
	"stop.create":           "緊急停止",
	"stop.delete":           "停止解除",
	"approval.request":      "承認依頼",
	"approval.allow":        "承認許可",
	"approval.deny":         "承認拒否",
	"pairing.approve":       "端末承認",
	"client.revoke":         "クライアント削除",
	"settings.update":       "設定変更",
	"admin.access":          "管理API拒否",
	"ai.invoke":             "AI呼び出し",
	"ai.complete":           "AI完了",
	"idempotency.save":      "冪等記録",
	"mail.send":             "メール送信",
	"call.create":           "呼び出し作成",
	"call.remind":           "呼び出し再通知",
	"board.thread.create":   "掲示板スレッド作成",
	"board.post.create":     "掲示板投稿",
	"file.upload":           "ファイルアップロード",
	"file.upload.start":     "アップロード開始",
	"file.download":         "ファイルダウンロード",
	"file.delete":           "ファイル削除",
	"file.transfer.pull":    "ファイル転送",
	"screenshot.live":       "ライブ画面撮影",
	"job.cancel":            "ジョブ中止",
	"guide.approve":         "ガイド承認",
	"guide.reject":          "ガイド拒否",
	"sign.set":              "状態設定",
	"notify.email":          "メール通知",
	"mcp.listen":            "MCP待ち受け",
	"admin.principals.read": "管理: 主体閲覧",
}

func auditLogLabel(action string) string {
	if l, ok := auditSummaryJP[action]; ok {
		return l
	}
	switch {
	case strings.HasPrefix(action, "job."):
		return jobKindLabel(strings.TrimPrefix(action, "job."))
	case strings.HasPrefix(action, "call."):
		return "呼び出し: " + strings.TrimPrefix(action, "call.")
	case strings.HasPrefix(action, "admin."):
		return "管理: " + action
	}
	return action
}

func auditLogSummary(action string, allowed bool, detail string) string {
	label := auditLogLabel(action)
	if d := strings.TrimSpace(detail); d != "" && !strings.HasPrefix(d, "{") && !strings.HasPrefix(d, "[") {
		if one := oneLine(d); one != "" {
			label += " — " + excerptText(one, 100)
		}
	}
	if !allowed {
		label += "（拒否）"
	}
	return label
}

type logAuditHit struct {
	seq, at                         int64
	actorID, action, target, detail string
	allowed                         bool
}

type logOpHit struct {
	seq, at                                                      int64
	id, actorID, actorKind, deviceID, windowID, windowTitle, app string
	captureID, action, mime, imageFile, jobID, detail            string
	width, height, size                                          int
}

type logJobRow struct {
	ID, DeviceID, RequesterID, Kind, State, Detail, Args string
	Exit                                                 sql.NullInt64
}

func (h *Hub) batchLogJobs(ids []string) map[string]logJobRow {
	out := map[string]logJobRow{}
	ids = uniqueNonEmpty(ids)
	if len(ids) == 0 {
		return out
	}
	rows, err := h.db.Query(`SELECT id,device_id,requester_id,kind,state,exit_code,coalesce(args,''),coalesce(detail,'')
		FROM jobs WHERE id IN(`+placeholders(len(ids))+`)`, stringArgs(ids)...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var j logJobRow
		if rows.Scan(&j.ID, &j.DeviceID, &j.RequesterID, &j.Kind, &j.State, &j.Exit, &j.Args, &j.Detail) == nil {
			out[j.ID] = j
		}
	}
	return out
}

// batchCommandLogs は jobs.detail がまだ無い (未実行の) コマンドジョブを、
// screen_logs の action='command' 行 (recordCommandLog) から補うための情報。
func (h *Hub) batchCommandLogs(jobIDs []string) map[string]map[string]any {
	out := map[string]map[string]any{}
	jobIDs = uniqueNonEmpty(jobIDs)
	if len(jobIDs) == 0 {
		return out
	}
	rows, err := h.db.Query(`SELECT job_id,coalesce(detail,'') FROM screen_logs WHERE action='command' AND job_id IN(`+placeholders(len(jobIDs))+`)`, stringArgs(jobIDs)...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var jid, detail string
		if rows.Scan(&jid, &detail) != nil || out[jid] != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(detail), &m) == nil {
			out[jid] = m
		}
	}
	return out
}

func logRefMap(r resolvedRef) map[string]any {
	m := map[string]any{"type": r.Type, "id": r.ID, "exists": r.Exists}
	if r.Label != "" {
		m["label"] = r.Label
	}
	if r.Sub != "" {
		m["sub"] = r.Sub
	}
	if r.Route != "" {
		m["route"] = r.Route
	}
	return m
}

func logSourceRank(source string) int {
	if source == "audit" {
		return 1
	}
	return 0
}

type unifiedLogHit struct {
	seq    int64
	at     int64
	source string
	row    map[string]any
}

// adminListLogs は GET /api/admin/logs (#25)。
func (h *Hub) adminListLogs(r *http.Request, s *session) (int, any, *apiError) {
	q := r.URL.Query()
	kind := strings.ToLower(strings.TrimSpace(q.Get("kind")))
	if kind == "" {
		kind = "all"
	}
	if !slices.Contains(logKinds, kind) {
		return 0, nil, failEx(400, "bad_request", "kind は all|op|command|mail|call|board|file|approval|stop|security|admin のいずれかを指定してください", false, false, "")
	}
	resFilter := strings.ToLower(strings.TrimSpace(q.Get("result")))
	allowedFilter := -1 // -1: 絞らない, 1: 許可/成功, 0: 拒否/失敗
	switch resFilter {
	case "":
	case "true", "1", "allow", "allowed", "ok", "success", "許可":
		allowedFilter = 1
	case "false", "0", "deny", "denied", "fail", "failed", "error", "拒否":
		allowedFilter = 0
	default:
		return 0, nil, failEx(400, "bad_request", "result は ok / fail (または allow / deny) を指定してください", false, false, "")
	}
	actor := strings.TrimSpace(q.Get("actor"))
	if !validateFilterText(actor) {
		return 0, nil, errBad
	}
	qText := strings.TrimSpace(q.Get("q"))
	if qText != "" && (!utf8.ValidString(qText) || utf8.RuneCountInString(qText) > maxQueryRune) {
		return 0, nil, failEx(400, "bad_request", "検索文字列 q が長すぎるか不正です", false, false, "")
	}
	includeRead, _, ok := parseOptionalBool(q.Get("include_read"))
	if !ok {
		return 0, nil, failEx(400, "bad_request", "include_read は true/false (1/0) で指定してください", false, false, "")
	}
	maxLimit := int(h.setting("list_limit_max"))
	if maxLimit <= 0 {
		maxLimit = 200
	}
	limit := 50 // 既定 50 件
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxLimit {
			return 0, nil, failEx(400, "bad_request", "limit は 1 以上 "+strconv.Itoa(maxLimit)+" 以下で指定してください", false, false, "")
		}
		limit = n
	}
	var cur *logCursor
	if raw := strings.TrimSpace(q.Get("before")); raw != "" {
		c, ok := decodeLogCursor(raw)
		if !ok {
			return 0, nil, failEx(400, "bad_request", "before は複合カーソル (時刻 + source + seq) で指定してください", false, false, "")
		}
		cur = &c
	}

	hits, e := h.fetchUnifiedLogs(kind, allowedFilter, actor, qText, includeRead, limit, cur)
	if e != nil {
		return 0, nil, e
	}
	hasMore := len(hits) > limit
	if hasMore {
		hits = hits[:limit]
	}
	items := make([]map[string]any, 0, len(hits))
	nextBefore := ""
	for i, hit := range hits {
		items = append(items, hit.row)
		if i == len(hits)-1 {
			nextBefore = encodeLogCursor(hit.at, hit.source, hit.seq)
		}
	}
	h.audit(s.ID, "admin.logs.list", "", true, "")
	out := map[string]any{
		"items":        items,
		"order":        "desc",
		"has_more":     hasMore,
		"limit":        limit,
		"kind":         kind,
		"include_read": includeRead,
	}
	if nextBefore != "" {
		out["next_before"] = nextBefore
	}
	return 200, out, nil
}

func (h *Hub) fetchUnifiedLogs(kind string, allowedFilter int, actor, qText string, includeRead bool, limit int, cur *logCursor) ([]unifiedLogHit, *apiError) {
	// ---- audit 側 ----
	where := []string{"1=1"}
	args := []any{}
	if kind != "all" {
		where = append(where, auditKindSQL+"=?")
		args = append(args, kind)
	}
	if allowedFilter == 1 {
		where = append(where, "allowed=1")
	} else if allowedFilter == 0 {
		where = append(where, "allowed=0")
	}
	if !includeRead {
		where = append(where, "NOT "+auditReadOnlySQL)
	}
	if actor != "" {
		where = append(where, `(actor_id=? OR actor_id IN (SELECT id FROM principals WHERE lower(name)=lower(?)))`)
		args = append(args, actor, actor)
	}
	if qText != "" {
		like := likeContains(qText)
		where = append(where, `(action LIKE ? ESCAPE '\' OR coalesce(target,'') LIKE ? ESCAPE '\' OR coalesce(detail,'') LIKE ? ESCAPE '\' OR coalesce(actor_id,'') LIKE ? ESCAPE '\' OR coalesce(actor_id,'') IN (SELECT id FROM principals WHERE name LIKE ? ESCAPE '\'))`)
		args = append(args, like, like, like, like, like)
	}
	if cur != nil {
		if cur.Source == "audit" {
			where = append(where, "(at<? OR (at=? AND seq<?))")
			args = append(args, cur.At, cur.At, cur.Seq)
		} else {
			where = append(where, "at<?")
			args = append(args, cur.At)
		}
	}
	auditArgs := append(append([]any{}, args...), limit+1)
	auditHits := []logAuditHit{}
	rows, err := h.db.Query(`SELECT seq,at,coalesce(actor_id,''),action,coalesce(target,''),allowed,coalesce(detail,'')
		FROM audit WHERE `+strings.Join(where, " AND ")+` ORDER BY at DESC, seq DESC LIMIT ?`, auditArgs...)
	if err != nil {
		return nil, errInternal
	}
	for rows.Next() {
		var a logAuditHit
		if rows.Scan(&a.seq, &a.at, &a.actorID, &a.action, &a.target, &a.allowed, &a.detail) != nil {
			rows.Close()
			return nil, errInternal
		}
		auditHits = append(auditHits, a)
	}
	if rows.Err() != nil {
		rows.Close()
		return nil, errInternal
	}
	rows.Close()

	// ---- op 側 (screen_logs: スクショ・画面入力・コマンド実行) ----
	opHits := []logOpHit{}
	wantOp := kind == "all" || kind == "op" || kind == "command"
	if wantOp && allowedFilter != 0 {
		ow := []string{"1=1"}
		oargs := []any{}
		if kind == "command" {
			ow = append(ow, "action='command'")
		} else if kind == "op" {
			ow = append(ow, "action<>'command'")
		}
		if actor != "" {
			ow = append(ow, `(actor_id=? OR actor_id IN (SELECT id FROM principals WHERE lower(name)=lower(?)))`)
			oargs = append(oargs, actor, actor)
		}
		if qText != "" {
			like := likeContains(qText)
			ow = append(ow, `(coalesce(action,'') LIKE ? ESCAPE '\' OR coalesce(window_title,'') LIKE ? ESCAPE '\' OR coalesce(app,'') LIKE ? ESCAPE '\' OR coalesce(detail,'') LIKE ? ESCAPE '\' OR coalesce(actor_id,'') LIKE ? ESCAPE '\' OR coalesce(device_id,'') LIKE ? ESCAPE '\' OR coalesce(actor_id,'') IN (SELECT id FROM principals WHERE name LIKE ? ESCAPE '\') OR coalesce(device_id,'') IN (SELECT id FROM principals WHERE name LIKE ? ESCAPE '\'))`)
			oargs = append(oargs, like, like, like, like, like, like, like, like)
		}
		if cur != nil {
			if cur.Source == "op" {
				ow = append(ow, "(at<? OR (at=? AND seq<?))")
				oargs = append(oargs, cur.At, cur.At, cur.Seq)
			} else {
				// audit のカーソルより後 (古い) の op 行: 同じ時刻の op は audit の後ろに並ぶので含める
				ow = append(ow, "at<=?")
				oargs = append(oargs, cur.At)
			}
		}
		opArgs := append(append([]any{}, oargs...), limit+1)
		orows, err := h.db.Query(`SELECT seq,id,at,coalesce(actor_id,''),coalesce(actor_kind,''),coalesce(device_id,''),coalesce(window_id,''),
			coalesce(window_title,''),coalesce(app,''),coalesce(capture_id,''),action,coalesce(mime,''),width,height,coalesce(image_file,''),size,
			coalesce(job_id,''),coalesce(detail,'')
			FROM screen_logs WHERE `+strings.Join(ow, " AND ")+` ORDER BY at DESC, seq DESC LIMIT ?`, opArgs...)
		if err != nil {
			return nil, errInternal
		}
		for orows.Next() {
			var o logOpHit
			if orows.Scan(&o.seq, &o.id, &o.at, &o.actorID, &o.actorKind, &o.deviceID, &o.windowID,
				&o.windowTitle, &o.app, &o.captureID, &o.action, &o.mime, &o.width, &o.height, &o.imageFile, &o.size,
				&o.jobID, &o.detail) != nil {
				orows.Close()
				return nil, errInternal
			}
			opHits = append(opHits, o)
		}
		if orows.Err() != nil {
			orows.Close()
			return nil, errInternal
		}
		orows.Close()
	}

	return h.buildUnifiedLogHits(auditHits, opHits), nil
}

// buildUnifiedLogHits は audit / op の生行を共通形へ整え、enrichment して時系列 (新しい順) にマージする。
func (h *Hub) buildUnifiedLogHits(auditHits []logAuditHit, opHits []logOpHit) []unifiedLogHit {
	if len(auditHits) == 0 && len(opHits) == 0 {
		return nil
	}
	var pids, targets, jobIDs []string
	for _, a := range auditHits {
		if a.actorID != "" {
			pids = append(pids, a.actorID)
		}
		if a.target != "" {
			targets = append(targets, a.target)
			jobIDs = append(jobIDs, a.target)
		}
	}
	for _, o := range opHits {
		if o.actorID != "" {
			pids = append(pids, o.actorID)
		}
		if o.deviceID != "" {
			pids = append(pids, o.deviceID)
		}
		if o.jobID != "" {
			jobIDs = append(jobIDs, o.jobID)
		}
	}
	pinfo := batchPrincipalKinds(h, pids) // id -> [name, kind]
	refs := h.resolveAutoRefs(append(append([]string{}, targets...), func() []string {
		var ids []string
		for _, o := range opHits {
			if o.jobID != "" {
				ids = append(ids, o.jobID)
			}
		}
		return ids
	}()...))
	jobs := h.batchLogJobs(jobIDs)
	cmdLogs := h.batchCommandLogs(jobIDs)

	windowCache := map[string][2]string{}
	lookupWin := func(dev, win string) (string, string) {
		if dev == "" || win == "" {
			return "", ""
		}
		key := dev + "\x00" + win
		if v, ok := windowCache[key]; ok {
			return v[0], v[1]
		}
		t, a := h.lookupDeviceWindow(dev, win)
		windowCache[key] = [2]string{t, a}
		return t, a
	}
	refFor := func(id string) any {
		if id == "" {
			return nil
		}
		if r, ok := refs[id]; ok {
			return logRefMap(r)
		}
		return map[string]any{"type": "", "id": id, "exists": false}
	}

	out := make([]unifiedLogHit, 0, len(auditHits)+len(opHits))
	for _, a := range auditHits {
		kind := auditLogKind(a.action)
		actorName, actorKind := "", ""
		if p, ok := pinfo[a.actorID]; ok {
			actorName, actorKind = p[0], p[1]
		}
		deviceID, deviceName := "", ""
		windowID, windowTitle := "", ""
		detail := map[string]any{"text": a.detail, "action": a.action}
		if a.target != "" {
			detail["target"] = a.target
		}
		if r, ok := refs[a.target]; ok && r.Type == "device" {
			deviceID = a.target
		}
		if ji, ok := jobs[a.target]; ok {
			if strings.HasPrefix(a.action, "job.") && ji.Kind == "command" {
				kind = "command"
			}
			deviceID = ji.DeviceID
			detail["job_id"] = a.target
			detail["job_state"] = ji.State
			if ji.Exit.Valid {
				detail["exit_code"] = ji.Exit.Int64
			}
			d, hasDetail := parseJobDetail(ji.Detail)
			cmd, ps, ad := describeJobPayloadDetail(ji.Kind, ji.Args, ji.Detail)
			if hasDetail {
				cmd, ps, ad = d.Command, d.PayloadSummary, d.ActionDetail
				if d.Cwd != "" {
					detail["cwd"] = d.Cwd
				}
				if d.Elevated || ji.Kind == "command" {
					detail["elevated"] = d.Elevated
				}
			} else if cl, ok := cmdLogs[a.target]; ok {
				// 未実行 (queued / awaiting_approval) のコマンドジョブは recordCommandLog の detail から補う
				if c, _ := cl["command"].(string); c != "" {
					cmd = c
				}
				if cwd, _ := cl["cwd"].(string); cwd != "" {
					detail["cwd"] = cwd
				}
				if el, _ := cl["elevated"].(bool); el {
					detail["elevated"] = true
				} else if ji.Kind == "command" {
					detail["elevated"] = false
				}
			}
			if cmd != "" {
				detail["command"] = cmd
			}
			if ps != "" {
				detail["payload_summary"] = ps
			}
			if ad != nil {
				detail["action_detail"] = ad
			}
			if d.WindowID != "" {
				windowID = d.WindowID
			}
			if d.WindowTitle != "" {
				windowTitle = d.WindowTitle
			}
			if d.App != "" {
				detail["app"] = d.App
			}
		}
		if deviceID != "" {
			if p, ok := pinfo[deviceID]; ok {
				deviceName = p[0]
			}
		}
		if windowID != "" && windowTitle == "" && deviceID != "" {
			if t, _ := lookupWin(deviceID, windowID); t != "" {
				windowTitle = t
			}
		}
		row := map[string]any{
			"id":           "audit:" + strconv.FormatInt(a.seq, 10),
			"seq":          a.seq,
			"at":           rfc(a.at),
			"source":       "audit",
			"kind":         kind,
			"summary":      auditLogSummary(a.action, a.allowed, a.detail),
			"actor_id":     a.actorID,
			"actor_name":   actorName,
			"actor_kind":   actorKind,
			"device_id":    deviceID,
			"device_name":  deviceName,
			"window_id":    windowID,
			"window_title": windowTitle,
			"ref":          refFor(a.target),
			"allowed":      a.allowed,
			"read":         isReadOnlyAuditAction(a.action),
			"detail":       detail,
			"image":        nil,
			"action":       a.action,
			"target":       a.target,
			"cursor":       encodeLogCursor(a.at, "audit", a.seq),
		}
		out = append(out, unifiedLogHit{seq: a.seq, at: a.at, source: "audit", row: row})
	}

	for _, o := range opHits {
		kind := "op"
		if o.action == "command" {
			kind = "command"
		}
		actorName, actorKind := "", o.actorKind
		if p, ok := pinfo[o.actorID]; ok {
			actorName, actorKind = p[0], p[1]
		}
		deviceName := ""
		if p, ok := pinfo[o.deviceID]; ok {
			deviceName = p[0]
		}
		windowTitle := o.windowTitle
		app := o.app
		if (windowTitle == "" || app == "") && o.windowID != "" && o.deviceID != "" {
			t, a := lookupWin(o.deviceID, o.windowID)
			if windowTitle == "" {
				windowTitle = t
			}
			if app == "" {
				app = a
			}
		}
		detail := map[string]any{}
		if o.detail != "" {
			detail["text"] = o.detail
		}
		if o.action == "command" {
			if o.detail != "" && json.Valid([]byte(o.detail)) {
				var dm map[string]any
				if json.Unmarshal([]byte(o.detail), &dm) == nil {
					if c, _ := dm["command"].(string); c != "" {
						detail["command"] = c
					}
					if cwd, _ := dm["cwd"].(string); cwd != "" {
						detail["cwd"] = cwd
					}
					if el, ok := dm["elevated"].(bool); ok {
						detail["elevated"] = el
					}
				}
			}
			detail["job_id"] = o.jobID
			if o.jobID != "" {
				if ji, ok := jobs[o.jobID]; ok {
					detail["job_state"] = ji.State
					if ji.Exit.Valid {
						detail["exit_code"] = ji.Exit.Int64
					}
					if d, has := parseJobDetail(ji.Detail); has {
						if _, exists := detail["command"]; !exists && d.Command != "" {
							detail["command"] = d.Command
						}
						if _, exists := detail["cwd"]; !exists && d.Cwd != "" {
							detail["cwd"] = d.Cwd
						}
						if _, exists := detail["elevated"]; !exists && ji.Kind == "command" {
							detail["elevated"] = d.Elevated
						}
						if _, exists := detail["payload_summary"]; !exists && d.PayloadSummary != "" {
							detail["payload_summary"] = d.PayloadSummary
						}
						if _, exists := detail["action_detail"]; !exists && d.ActionDetail != nil {
							detail["action_detail"] = d.ActionDetail
						}
						if windowTitle == "" && d.WindowTitle != "" {
							windowTitle = d.WindowTitle
						}
						if d.App != "" && app == "" {
							app = d.App
						}
					}
				}
			}
		} else {
			if o.detail != "" && json.Valid([]byte(o.detail)) {
				var v any
				if json.Unmarshal([]byte(o.detail), &v) == nil {
					if dm, ok := v.(map[string]any); ok {
						detail["action_detail"] = dm
						raw, _ := json.Marshal(map[string]any{"args": dm})
						_, ps, _ := describeJobPayload("input", string(raw))
						if ps != "" {
							detail["payload_summary"] = ps
						}
					}
				}
			}
			if o.jobID != "" {
				if ji, ok := jobs[o.jobID]; ok {
					detail["job_id"] = o.jobID
					detail["job_state"] = ji.State
					if ji.Exit.Valid {
						detail["exit_code"] = ji.Exit.Int64
					}
					if _, exists := detail["payload_summary"]; !exists {
						if _, ps, _ := describeJobPayloadDetail(ji.Kind, ji.Args, ji.Detail); ps != "" {
							detail["payload_summary"] = ps
						}
					}
				}
			}
		}
		if app != "" {
			detail["app"] = app
		}
		if o.captureID != "" {
			detail["capture_id"] = o.captureID
		}

		summary := ""
		switch o.action {
		case "command":
			if c, _ := detail["command"].(string); c != "" {
				summary = excerptText(oneLine(c), 200)
			} else {
				summary = "コマンド実行"
			}
		case "screenshot":
			summary = "画面撮影"
			if o.windowID != "" {
				summary += " (" + formatWindowLabel(o.windowID, windowTitle, app) + ")"
			}
		default:
			if ps, _ := detail["payload_summary"].(string); ps != "" {
				summary = ps
			} else {
				summary = o.action
			}
		}
		var image any
		if o.imageFile != "" {
			image = map[string]any{
				"url":    "/api/admin/screen/logs/" + o.id + "/image",
				"mime":   normalizeImageMime(o.mime),
				"width":  o.width,
				"height": o.height,
			}
		}
		var refVal any
		if o.jobID != "" {
			refVal = refFor(o.jobID)
		}
		row := map[string]any{
			"id":           o.id,
			"seq":          o.seq,
			"at":           rfc(o.at),
			"source":       "op",
			"kind":         kind,
			"summary":      summary,
			"actor_id":     o.actorID,
			"actor_name":   actorName,
			"actor_kind":   actorKind,
			"device_id":    o.deviceID,
			"device_name":  deviceName,
			"window_id":    o.windowID,
			"window_title": windowTitle,
			"ref":          refVal,
			"allowed":      true,
			"read":         false,
			"detail":       detail,
			"image":        image,
			"action":       o.action,
			"has_image":    o.imageFile != "",
			"cursor":       encodeLogCursor(o.at, "op", o.seq),
		}
		if o.jobID != "" {
			row["job_id"] = o.jobID
		}
		if o.windowID != "" {
			row["window_label"] = formatWindowLabel(o.windowID, windowTitle, app)
		}
		if app != "" {
			row["app"] = app
		}
		out = append(out, unifiedLogHit{seq: o.seq, at: o.at, source: "op", row: row})
	}

	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.at != b.at {
			return a.at > b.at
		}
		if ra, rb := logSourceRank(a.source), logSourceRank(b.source); ra != rb {
			return ra > rb
		}
		return a.seq > b.seq
	})
	return out
}
