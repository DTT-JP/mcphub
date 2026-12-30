// PCの操作。すべて「仕事」にしてエージェントへ渡す。取り決めは docs/AGENT.md。
package hub

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	eventPattern = "POST /agent/v1/jobs/{id}/events"
	putPattern   = "PUT /api/v1/devices/{id}/files"
)

type agentState struct {
	seen    time.Time
	stopped bool
	info    map[string]any
}

type jobArgs struct {
	Access  []Access       `json:"access"`
	Args    map[string]any `json:"args"`
	Timeout int64          `json:"timeout_sec"`
}

// signal は仕事が変わったことを、待っている要求に知らせる。
func (h *Hub) signal() {
	h.mu.Lock()
	defer h.mu.Unlock()
	close(h.changed)
	h.changed = make(chan struct{})
}

func (h *Hub) wait() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.changed
}

func (h *Hub) agent(device string) (online, stopped bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.agents[device]
	return a != nil && h.now().Sub(a.seen) <= h.seconds("agent_offline_stop_sec"), a != nil && a.stopped
}

// sweepJobs は届かなかった仕事と、結果が分からなくなった仕事を閉じる。unknownは再実行しない。
func (h *Hub) sweepJobs() {
	h.sweepApprovals()
	h.liveSweepIdle()
	now := h.now().Unix()
	type pair struct{ id, requester string }
	collect := func(q string, args ...any) []pair {
		rows, err := h.db.Query(q, args...)
		if err != nil {
			return nil
		}
		defer rows.Close()
		var out []pair
		for rows.Next() {
			var p pair
			if rows.Scan(&p.id, &p.requester) == nil {
				out = append(out, p)
			}
		}
		return out
	}
	for _, p := range collect(`SELECT id,requester_id FROM jobs WHERE state='queued' AND updated_at<=?`, now-h.setting("job_queue_expire_sec")) {
		h.db.Exec(`UPDATE jobs SET state='cancelled',args='{}',updated_at=? WHERE id=? AND state='queued'`, now, p.id)
		h.onTerminalTransfer(p.id)
		h.emit(resJobsPfx+p.id, p.requester)
		h.publishJobEvent(p.id)
	}
	for _, p := range collect(`SELECT id,requester_id FROM jobs WHERE state='running' AND deadline<=?`, now) {
		h.db.Exec(`UPDATE jobs SET state='unknown',updated_at=? WHERE id=? AND state='running'`, now, p.id)
		h.onTerminalTransfer(p.id)
		h.emit(resJobsPfx+p.id, p.requester)
		h.publishJobEvent(p.id)
	}
	h.db.Exec(`UPDATE jobs SET args='{}' WHERE state='cancelled' AND args<>'{}'`)
}

// submit は権限とPCの状態を確認して仕事を作る。state は queued か awaiting_approval。
func (h *Hub) submit(s *session, device, kind, summary string, args map[string]any, timeout int64, access ...Access) (id, state, approval string, e *apiError) {
	return h.submitWithReason(s, device, kind, summary, "", args, timeout, access...)
}

func (h *Hub) submitWithReason(s *session, device, kind, summary, reason string, args map[string]any, timeout int64, access ...Access) (id, state, approval string, e *apiError) {
	return h.submitOpts(s, device, kind, summary, reason, args, timeout, false, nil, access...)
}

// evaluateQuiet は記録なしで権限を判定する (ライブ画面監視用)。判定内容は evaluate と同じ。
func (h *Hub) evaluateQuiet(p Principal, list ...Access) (ok bool, needApproval bool) {
	for _, a := range list {
		switch h.decide(p, a) {
		case Deny:
			return false, false
		case NeedApproval:
			needApproval = true
		}
	}
	return true, needApproval
}

// submitOpts は quiet=true のとき、権限判定・停止・オンライン確認は同じまま、
// 監査ログ・アクティビティ記録を省き、承認待ちは作らず承認必須エラーにする (ライブ画面監視用)。
// liveSess は quiet (ライブ撮影) のとき、ディスパッチ前にセッション登録する
// 対象 (nil なら通常ジョブ)。登録を済ませてから signal するので、最初の
// フレームが届く前に待機者が消えていることはない。
func (h *Hub) submitOpts(s *session, device, kind, summary, reason string, args map[string]any, timeout int64, quiet bool, liveSess *liveSession, access ...Access) (id, state, approval string, e *apiError) {
	h.sweepJobs()
	var ok bool
	var need []string
	if quiet {
		var needApproval bool
		ok, needApproval = h.evaluateQuiet(s.Principal, access...)
		if ok && needApproval {
			return "", "", "", fail(403, "approval_required", "ライブ表示には承認なしで許可された権限が必要です")
		}
	} else {
		ok, need = h.evaluate(s.Principal, "", true, access...)
	}
	if !ok {
		for _, a := range access {
			if h.isStopped(s.Principal, a) {
				return "", "", "", permissionStoppedError(a.Permission)
			}
		}
		return "", "", "", errForbid
	}
	online, stopped := h.agent(device)
	switch {
	case stopped:
		return "", "", "", fail(423, "device_stopped", "PC側で停止されています")
	case !online:
		return "", "", "", fail(503, "device_offline", "PCが接続されていません")
	}
	id, state = randString(16), "queued"
	if len(need) > 0 {
		state = "awaiting_approval"
	}
	body, err := json.Marshal(jobArgs{access, args, timeout})
	now := h.now().Unix()
	if err == nil {
		_, err = h.db.Exec(`INSERT INTO jobs(id,device_id,requester_id,kind,args,state,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
			id, device, s.ID, kind, string(body), state, now, now)
	}
	if err == nil && len(need) > 0 {
		path, _ := cleanPath(access[0].Path)
		approval, err = h.requestApproval(s.ID, pending{Permission: strings.Join(need, ","), Device: device, Path: path, Job: id, Summary: summary, Reason: reason})
	}
	if err != nil {
		return "", "", "", errInternal
	}
	if !quiet {
		cmd, ps, _ := describeJobPayload(kind, string(body))
		metaSummary := redactPayloadSummary(ps)
		if cmd != "" && metaSummary == "" {
			metaSummary = jobKindLabel(kind)
		}
		// 監査・activity には秘密を含みうる生のコマンド文字列や入力文字を残さない (SECURITY_AUDIT.md)。
		h.audit(s.ID, "job."+kind, id, true, excerptText(oneLine(metaSummary), 200))
		switch kind {
		case "command":
			isAdmin := false
			for _, a := range access {
				if a.Permission == "cmd.admin" {
					isAdmin = true
				}
			}
			actSummary := summary
			if metaSummary != "" {
				actSummary = metaSummary
			}
			h.recordActivity("cmd", s.ID, device, excerptText(actSummary, 100), "job", id, isAdmin, map[bool]string{true: "admin_command", false: ""}[isAdmin])
			cmdStr, _ := args["command"].(string)
			cwdStr, _ := args["cwd"].(string)
			elevated, _ := args["elevated"].(bool)
			h.recordCommandLog(s, device, id, cmdStr, cwdStr, elevated)
		case "input", "window_state":
			actSummary := summary
			if metaSummary != "" {
				actSummary = summary + " — " + oneLine(metaSummary)
			}
			h.recordActivity("input", s.ID, device, excerptText(actSummary, 100), "job", id, false, "")
		}
	}
	if quiet {
		// quiet はライブ画面用。エージェントがディスパッチ後にフレームを push できるよう、
		// signal の前にジョブ ID とセッションを紐付けておく。
		if liveSess != nil {
			h.registerLiveSession(id, liveSess)
		}
		h.signal()
		return id, state, approval, nil
	}
	h.publishJobEvent(id)
	h.signal()
	return id, state, approval, nil
}

// run はすぐ終わる操作を待って、エージェントの結果(JSON)をそのまま返す。
func (h *Hub) run(r *http.Request, s *session, device, kind, summary string, args map[string]any, access Access) (int, any, *apiError) {
	wait := h.setting("agent_request_timeout_sec")
	id, state, approval, e := h.submitOpts(s, device, kind, summary, "", args, wait, false, nil, access)
	if e != nil {
		return 0, nil, e
	}
	if state == "awaiting_approval" {
		return 202, map[string]any{"job_id": id, "approval_id": approval, "state": state}, nil
	}
	timer := time.NewTimer(time.Duration(wait) * time.Second)
	defer timer.Stop()
	for {
		changed := h.wait()
		var st string
		if h.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, id).Scan(&st) != nil {
			return 0, nil, errInternal
		}
		switch st {
		case "succeeded":
			out := h.output(id, "stdout")
			if !json.Valid(out) {
				return 0, nil, fail(502, "agent_error", "PCの応答が不正です")
			}
			h.applyWindowMetaFromOutput(id, device, "", out)
			h.db.Exec(`DELETE FROM job_output WHERE job_id=?`, id) // ファイル内容や画面は残さない
			return 200, json.RawMessage(out), nil
		case "failed", "cancelled", "unknown":
			return 0, nil, agentError(h.output(id, "stderr"), st)
		}
		select {
		case <-changed:
		case <-timer.C:
			out := map[string]any{"job_id": id, "state": st}
			if st == "queued" {
				if hint := h.snpQueuedHint(device, id); hint != "" {
					out["hint"] = hint
				}
			}
			return 202, out, nil
		case <-r.Context().Done():
			out := map[string]any{"job_id": id, "state": st}
			if st == "queued" {
				if hint := h.snpQueuedHint(device, id); hint != "" {
					out["hint"] = hint
				}
			}
			return 202, out, nil
		}
	}
}

func agentError(raw []byte, state string) *apiError {
	var in struct{ Code, Message string }
	json.Unmarshal(raw, &in)
	status := map[string]int{"stale_capture": 409, "obscured": 409, "conflict": 409, "path_mismatch": 409,
		"not_found": 404, "too_large": 413, "secure_desktop": 423, "bad_args": 400, "stopped": 423,
		"offline": 503, "permission_denied": 403, "elevation_failed": 502, "command_failed": 502,
		"timeout": 504, "cancelled": 409, "io_error": 502, "unsupported": 501}[in.Code]
	if status == 0 {
		return fail(502, "agent_error", "PCの操作が完了しませんでした("+state+") "+in.Message)
	}
	return fail(status, in.Code, in.Message)
}

func (h *Hub) output(job, stream string) []byte {
	rows, err := h.db.Query(`SELECT data FROM job_output WHERE job_id=? AND stream=? ORDER BY seq`, job, stream)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []byte
	for rows.Next() {
		var b []byte
		if rows.Scan(&b) != nil {
			return nil
		}
		out = append(out, b...)
	}
	return out
}

// ---- 利用者側 ----

func (h *Hub) upsertDeviceWindow(deviceID, windowID, title, app string) {
	if deviceID == "" || windowID == "" || (title == "" && app == "") {
		return
	}
	_, _ = h.db.Exec(`INSERT INTO device_windows(device_id,window_id,title,app,updated_at) VALUES(?,?,?,?,?)
		ON CONFLICT(device_id,window_id) DO UPDATE SET
			title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE device_windows.title END,
			app=CASE WHEN excluded.app<>'' THEN excluded.app ELSE device_windows.app END,
			updated_at=excluded.updated_at`,
		deviceID, windowID, strings.TrimSpace(title), strings.TrimSpace(app), h.now().Unix())
}

func (h *Hub) lookupDeviceWindow(deviceID, windowID string) (title, app string) {
	if deviceID == "" || windowID == "" {
		return "", ""
	}
	_ = h.db.QueryRow(`SELECT title,app FROM device_windows WHERE device_id=? AND window_id=?`, deviceID, windowID).Scan(&title, &app)
	return title, app
}

func (h *Hub) mergeJobDetailWindow(jobID, windowID, title, app string) {
	if jobID == "" || (windowID == "" && title == "" && app == "") {
		return
	}
	var kind, rawArgs, rawDetail string
	if h.db.QueryRow(`SELECT kind,args,coalesce(detail,'') FROM jobs WHERE id=?`, jobID).Scan(&kind, &rawArgs, &rawDetail) != nil {
		return
	}
	d, ok := parseJobDetail(rawDetail)
	if !ok {
		rawDetail = buildJobDetailJSON(kind, rawArgs, title, app)
		d, _ = parseJobDetail(rawDetail)
	}
	if windowID != "" {
		d.WindowID = windowID
	}
	if title = strings.TrimSpace(title); title != "" {
		d.WindowTitle = title
	}
	if app = strings.TrimSpace(app); app != "" {
		d.App = app
	}
	if b, err := json.Marshal(d); err == nil {
		_, _ = h.db.Exec(`UPDATE jobs SET detail=? WHERE id=?`, string(b), jobID)
	}
}

// applyWindowMetaFromOutput はエージェントのジョブ結果に含まれる window_title / app を
// device_windows・jobs.detail・screen_logs へ反映する (#33)。
// 同期的な待ち受け（windowOp / runOpts）と、承認後に非同期実行されたジョブの完了通知
// （jobEvent）の両方から呼ばれる。
func (h *Hub) applyWindowMetaFromOutput(jobID, deviceID, fallbackWinID string, out []byte) {
	if len(out) == 0 {
		return
	}
	var meta struct {
		WindowID    string `json:"window_id"`
		WindowTitle string `json:"window_title"`
		App         string `json:"app"`
	}
	if json.Unmarshal(out, &meta) != nil {
		return
	}
	title, app := strings.TrimSpace(meta.WindowTitle), strings.TrimSpace(meta.App)
	if title == "" && app == "" {
		return
	}
	winID := strings.TrimSpace(meta.WindowID)
	if winID == "" {
		winID = fallbackWinID
	}
	if winID == "" {
		var rawDetail string
		if h.db.QueryRow(`SELECT coalesce(detail,'') FROM jobs WHERE id=?`, jobID).Scan(&rawDetail) == nil {
			if d, ok := parseJobDetail(rawDetail); ok {
				winID = d.WindowID
			}
		}
	}
	if winID == "" {
		return
	}
	h.upsertDeviceWindow(deviceID, winID, title, app)
	h.mergeJobDetailWindow(jobID, winID, title, app)
	_, _ = h.db.Exec(`UPDATE screen_logs SET window_title=CASE WHEN window_title='' THEN ? ELSE window_title END,
		app=CASE WHEN app='' THEN ? ELSE app END WHERE job_id=?`, title, app, jobID)
}

func (h *Hub) listWindows(r *http.Request, s *session) (int, any, *apiError) {
	dev, e := h.visibleDevice(r, s)
	if e != nil {
		return 0, nil, e
	}
	code, out, ae := h.run(r, s, dev, "windows", "ウィンドウ一覧", nil, Access{Permission: "screen.view", DeviceID: dev})
	if code == 200 {
		if raw, ok := out.(json.RawMessage); ok {
			var ws []struct {
				WindowID string `json:"window_id"`
				Title    string `json:"title"`
				Process  string `json:"process"`
			}
			if json.Unmarshal(raw, &ws) == nil {
				for _, w := range ws {
					h.upsertDeviceWindow(dev, w.WindowID, w.Title, w.Process)
				}
			}
		}
	}
	return code, out, ae
}

func (h *Hub) screenshot(r *http.Request, s *session) (int, any, *apiError) {
	// v0.2.1: ライブ画面監視 (query ?live=1 / body {"live":true})。
	// v0.2.2: format / quality / max_width / binary を追加 (#26, #27)。
	// ライブは管理者セッションのときだけ有効で、per-frame の screen_logs 画像保存と監査ログを省き、
	// 監査は live_screenshot_audit_sec 秒ごとに1回だけ記録する。権限・停止・署名確認は通常と同一。
	body, e := readBody(r)
	if e != nil {
		return 0, nil, e
	}
	opts, e := parseScreenshotReqOpts(r, body)
	if e != nil {
		return 0, nil, e
	}
	honorLive := opts.Live && s.Kind == "admin" && s.Type == "session"
	var dev string
	if honorLive {
		dev, e = h.visibleDeviceQuiet(r, s)
	} else {
		dev, e = h.visibleDevice(r, s)
	}
	if e != nil {
		return 0, nil, e
	}
	winID := r.PathValue("window_id")
	if honorLive {
		h.applyScreenshotDefaults(&opts, true)
		code, res, ae := h.runLiveScreenshot(r, s, dev, winID, opts)
		if code == 200 {
			h.auditLiveScreenshot(s, dev, winID)
		}
		return code, res, ae
	}
	// 通常撮影で quality 未指定なら、設定の既定画質を渡す（PNG が上限超過で JPEG へ自動フォールバックする時にも使う）
	if opts.Quality == 0 {
		opts.Quality = int(h.setting("screenshot_jpeg_quality"))
	}
	args := screenshotJobArgs(winID, opts, false)
	code, bodyOut, ae := h.run(r, s, dev, "screenshot", "ウィンドウの撮影", args,
		Access{Permission: "screen.view", DeviceID: dev})
	if code == 200 {
		if raw, ok := bodyOut.(json.RawMessage); ok {
			h.recordScreenshotLog(s, dev, winID, raw)
		}
	}
	return code, bodyOut, ae
}

// visibleDeviceQuiet は visibleDevice と同じ可視性判定を、監査ログを書かずに行う (ライブ用)。
func (h *Hub) visibleDeviceQuiet(r *http.Request, s *session) (string, *apiError) {
	id := r.PathValue("id")
	var kind string
	if h.db.QueryRow(`SELECT kind FROM principals WHERE id=?`, id).Scan(&kind) != nil || kind != "device" ||
		h.decide(s.Principal, Access{Permission: "device.view", DeviceID: id}) != Allow {
		return "", errNotFound
	}
	return id, nil
}

// auditLiveScreenshot はライブ監視の監査記録を live_screenshot_audit_sec 秒 (既定30秒) ごとに間引く。
// 最初の1回は必ず記録し、毎フレームの監査ログ肥大を防ぐ。
func (h *Hub) auditLiveScreenshot(s *session, dev, winID string) {
	sec := h.setting("live_screenshot_audit_sec")
	if sec <= 0 {
		sec = 30
	}
	now := h.now().Unix()
	key := s.ID + "|" + dev + "|" + winID
	h.liveAuditMu.Lock()
	if last, ok := h.liveAuditAt[key]; ok && now-last < sec {
		h.liveAuditMu.Unlock()
		return
	}
	if len(h.liveAuditAt) > 4096 {
		for k, v := range h.liveAuditAt {
			if now-v >= sec {
				delete(h.liveAuditAt, k)
			}
		}
	}
	h.liveAuditAt[key] = now
	h.liveAuditMu.Unlock()
	h.audit(s.ID, "screenshot.live", dev, true, "window="+winID)
}

func (h *Hub) windowOp(kind string, actions []string) handler {
	return func(r *http.Request, s *session) (int, any, *apiError) {
		dev, e := h.visibleDevice(r, s)
		if e != nil {
			return 0, nil, e
		}
		var in map[string]any
		if e := decode(r, &in); e != nil {
			return 0, nil, e
		}
		var action string
		if kind == "input" {
			var reqCap bool
			var ve *apiError
			action, reqCap, ve = validateInputActions(in, actions)
			if ve != nil {
				return 0, nil, ve
			}
			c, _ := in["capture_id"].(string)
			if (reqCap && (c == "" || len(c) > 128)) || len(c) > 128 {
				return 0, nil, fail(400, "bad_request", "絶対座標の操作には capture_id が必要です")
			}
		} else {
			action, _ = in["action"].(string)
			if !slices.Contains(actions, action) {
				return 0, nil, errBad
			}
		}
		winID := r.PathValue("window_id")
		if !validWindowID(winID) {
			return 0, nil, errBad
		}
		winTitle, winApp := h.lookupDeviceWindow(dev, winID)
		summary := "ウィンドウ操作: " + action + " (" + formatWindowLabel(winID, winTitle, winApp) + ")"
		var notes []string
		if sm, ok := in["summary"].(string); ok && strings.TrimSpace(sm) != "" {
			notes = append(notes, strings.TrimSpace(sm))
		}
		if rs, ok := in["reason"].(string); ok && strings.TrimSpace(rs) != "" {
			notes = append(notes, strings.TrimSpace(rs))
		}
		reason := strings.Join(notes, " / ")
		delete(in, "summary")
		delete(in, "reason")
		in["window_id"] = r.PathValue("window_id")
		// サーバー側で操作主体を確定付与（なりすまし不可）。AI操作時のみ overlay=true でカーソルにロゴ重畳。
		label := s.Name
		if s.Kind == "ai" {
			label = "AI: " + s.Name
		}
		in["actor"] = map[string]any{
			"id":      s.ID,
			"name":    s.Name,
			"kind":    s.Kind,
			"overlay": s.Kind == "ai",
			"label":   label,
		}
		wait := h.setting("agent_request_timeout_sec")
		id, state, approval, e := h.submitWithReason(s, dev, kind, summary, reason, in, wait, Access{Permission: "input.control", DeviceID: dev})
		if e != nil {
			return 0, nil, e
		}
		if kind == "input" {
			capID, _ := in["capture_id"].(string)
			h.recordScreenActionLogDetailWithWindow(s, dev, winID, capID, action, id, in, winTitle, winApp)
		}
		if state == "awaiting_approval" {
			return 202, map[string]any{"job_id": id, "approval_id": approval, "state": state}, nil
		}
		timer := time.NewTimer(time.Duration(wait) * time.Second)
		defer timer.Stop()
		for {
			changed := h.wait()
			var st string
			if h.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, id).Scan(&st) != nil {
				return 0, nil, errInternal
			}
			switch st {
			case "succeeded":
				out := h.output(id, "stdout")
				if !json.Valid(out) {
					return 0, nil, fail(502, "agent_error", "PCの応答が不正です")
				}
				h.applyWindowMetaFromOutput(id, dev, winID, out)
				if winTitle != "" || winApp != "" {
					h.mergeJobDetailWindow(id, winID, winTitle, winApp)
				}
				h.db.Exec(`DELETE FROM job_output WHERE job_id=?`, id)
				return 200, json.RawMessage(out), nil
			case "failed", "cancelled", "unknown":
				return 0, nil, agentError(h.output(id, "stderr"), st)
			}
			select {
			case <-changed:
			case <-timer.C:
				return 202, map[string]any{"job_id": id, "state": st}, nil
			case <-r.Context().Done():
				return 202, map[string]any{"job_id": id, "state": st}, nil
			}
		}
	}
}

func (h *Hub) createJob(r *http.Request, s *session) (int, any, *apiError) {
	dev, e := h.visibleDevice(r, s)
	if e != nil {
		return 0, nil, e
	}
	var in struct {
		Command, Cwd string
		Elevated     bool
		Timeout      int64  `json:"timeout_sec"`
		WaitSec      int64  `json:"wait_sec"`
		Summary      string `json:"summary"`
		Reason       string `json:"reason"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if in.Timeout == 0 {
		in.Timeout = min(h.setting("job_timeout_default_sec"), h.setting("job_timeout_max_sec"))
	}
	if in.Command == "" || len(in.Command) > 32768 || len(in.Cwd) > 4096 ||
		in.Timeout < 0 || in.Timeout > h.setting("job_timeout_max_sec") {
		return 0, nil, errBad
	}
	access := []Access{{Permission: "cmd.run", DeviceID: dev}}
	summary := "コマンド実行"
	if in.Elevated {
		access = append(access, Access{Permission: "cmd.admin", DeviceID: dev})
		summary = "管理者コマンド実行"
	}
	if cwd := strings.TrimSpace(in.Cwd); cwd != "" {
		summary += " (cwd: " + excerptText(cwd, 60) + ")"
	}
	var notes []string
	if sm := strings.TrimSpace(in.Summary); sm != "" {
		notes = append(notes, sm)
	}
	if rs := strings.TrimSpace(in.Reason); rs != "" {
		notes = append(notes, rs)
	}
	id, state, approval, e := h.submitWithReason(s, dev, "command", summary, strings.Join(notes, " / "),
		map[string]any{"command": in.Command, "cwd": in.Cwd, "elevated": in.Elevated}, in.Timeout, access...)
	if e != nil {
		return 0, nil, e
	}
	return 202, map[string]any{"job_id": id, "state": state, "approval_id": approval}, nil
}

var windowsPath = regexp.MustCompile(`^[A-Za-z]:/`)

// reservedWindowsName は CON/PRN/AUX/NUL/COM1..9/LPT1..9 と、その拡張子付きを見つける。
func reservedWindowsName(seg string) bool {
	base := seg
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	return len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '1' && base[3] <= '9'
}

// devicePath は別の書き方で権限を回り込めないパスだけを通す。
// リンクと短い名前はHubでは分からないので、エージェントが実パスと照合する。
func devicePath(p string) (string, bool) {
	p, ok := cleanPath(p)
	if !ok || len(p) > 4096 || !windowsPath.MatchString(p+"/") || strings.Contains(p[2:], ":") {
		return "", false
	}
	for _, seg := range strings.Split(p, "/") {
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") || strings.ContainsAny(seg, "*?\"<>|\x00") ||
			reservedWindowsName(seg) || strings.IndexFunc(seg, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return "", false
		}
	}
	return p, true
}

func (h *Hub) deviceFile(permission, kind string) handler {
	return func(r *http.Request, s *session) (int, any, *apiError) {
		dev, e := h.visibleDevice(r, s)
		if e != nil {
			return 0, nil, e
		}
		path, ok := devicePath(r.URL.Query().Get("path"))
		if !ok {
			return 0, nil, errBad
		}
		args := map[string]any{"path": path}
		if kind == "file_read" {
			args["max_bytes"] = h.setting("device_file_max_bytes")
		}
		if kind == "file_write" {
			body, e := readBody(r)
			if e != nil || int64(len(body)) > h.setting("device_file_max_bytes") {
				return 0, nil, fail(413, "too_large", "大きすぎます")
			}
			ifMatch := strings.ToLower(strings.Trim(strings.TrimSpace(r.Header.Get("If-Match")), `"`))
			if ifMatch != "" && !validSHA(ifMatch) {
				return 0, nil, errBad // 空(新規のみ)か64桁のSHA-256だけ
			}
			args["data"] = base64.StdEncoding.EncodeToString(body)
			args["if_match"] = ifMatch
		}
		return h.run(r, s, dev, kind, kind+": "+path, args, Access{Permission: permission, DeviceID: dev, Path: path})
	}
}

// ownJob は依頼した本人と持ち主にだけ見せる。
func (h *Hub) ownJob(id string, s *session) (device, state string, e *apiError) {
	var requester string
	err := h.db.QueryRow(`SELECT requester_id,device_id,state FROM jobs WHERE id=?`, id).Scan(&requester, &device, &state)
	if err != nil || (requester != s.ID && s.Kind != "admin") {
		return "", "", errNotFound
	}
	if !h.Active(s.Principal) {
		return "", "", errForbid
	}
	return device, state, nil
}

func (h *Hub) getJob(r *http.Request, s *session) (int, any, *apiError) {
	from, e := after(r)
	if e != nil {
		return 0, nil, e
	}
	h.sweepJobs()
	id := r.PathValue("id")
	device, state, e := h.ownJob(id, s)
	if e != nil {
		return 0, nil, e
	}
	var exit sql.NullInt64
	var truncated bool
	if h.db.QueryRow(`SELECT exit_code,truncated FROM jobs WHERE id=?`, id).Scan(&exit, &truncated) != nil {
		return 0, nil, errInternal
	}
	rows, err := h.db.Query(`SELECT seq,stream,data FROM job_output WHERE job_id=? AND seq>? ORDER BY seq LIMIT 200`, id, from)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	output := []map[string]any{}
	for rows.Next() {
		var seq int64
		var stream string
		var data []byte
		if rows.Scan(&seq, &stream, &data) != nil {
			return 0, nil, errInternal
		}
		from = seq
		output = append(output, map[string]any{"seq": seq, "stream": stream, "data": data}) // base64になる
	}
	out := map[string]any{"job_id": id, "state": state, "truncated": truncated, "output": output, "next_after": from}
	if state == "queued" {
		if hint := h.snpQueuedHint(device, id); hint != "" {
			out["hint"] = hint
		}
	}
	if exit.Valid {
		out["exit_code"] = exit.Int64
	}
	return 200, out, nil
}

func (h *Hub) cancelJob(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	if _, _, e := h.ownJob(id, s); e != nil {
		return 0, nil, e
	}
	now := h.now().Unix()
	h.db.Exec(`UPDATE jobs SET state='cancelled',updated_at=? WHERE id=? AND state IN('queued','awaiting_approval')`, now, id)
	h.db.Exec(`UPDATE jobs SET cancel=1 WHERE id=? AND state='running' AND cancel=0`, id)
	var expiredApprovals []string
	if rows, err := h.db.Query(`SELECT id FROM approvals WHERE job_id=? AND state='pending'`, id); err == nil {
		for rows.Next() {
			var aid string
			if rows.Scan(&aid) == nil {
				expiredApprovals = append(expiredApprovals, aid)
			}
		}
		rows.Close()
	}
	h.db.Exec(`UPDATE approvals SET state='expired' WHERE job_id=? AND state='pending'`, id)
	for _, aid := range expiredApprovals {
		h.publishDomainEvent("approval", aid, "expired")
	}
	h.onTerminalTransfer(id)
	var requester string
	h.db.QueryRow(`SELECT requester_id FROM jobs WHERE id=?`, id).Scan(&requester)
	h.emit(resJobsPfx+id, requester)
	h.signal()
	h.audit(s.ID, "job.cancel", id, true, "")
	h.publishJobEvent(id)
	h.publishBadges()
	return 202, map[string]any{"job_id": id}, nil
}

// ---- エージェント側 ----

func (h *Hub) stopped(device string) bool {
	var n int
	err := h.db.QueryRow(`SELECT count(*) FROM stops WHERE scope='all' OR (scope='device' AND target=?)`, device).Scan(&n)
	return err != nil || n > 0
}

func (h *Hub) heartbeat(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		Version string
		Stopped bool
		CPU     float64
		Used    int64 `json:"mem_used"`
		Total   int64 `json:"mem_total"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	h.mu.Lock()
	h.agents[s.ID] = &agentState{h.now(), in.Stopped, map[string]any{"version": in.Version, "cpu": in.CPU, "mem_used": in.Used, "mem_total": in.Total}}
	h.mu.Unlock()
	h.sweepJobs()
	return 200, map[string]any{"stopped": h.stopped(s.ID), "hub_version": Version, "min_agent_version": MinAgentVersion, "settings": map[string]int64{
		"agent_offline_stop_sec": h.setting("agent_offline_stop_sec"), "agent_poll_sec": h.setting("agent_poll_sec"),
		"job_output_max_bytes": h.setting("job_output_max_bytes"), "screenshot_max_bytes": h.setting("screenshot_max_bytes"),
		"device_file_max_bytes": h.setting("device_file_max_bytes"), "transfer_max_bytes": h.setting("transfer_max_bytes"),
		"transfer_timeout_sec": h.setting("transfer_timeout_sec"),
	}}, nil
}

type queued struct {
	id, requester, kind, args, state string
	cancel                           int
}

// dispatch は渡す直前に権限を確認し直す。停止された実行中の仕事は中止させる。
func (h *Hub) dispatch(device string) (jobs []map[string]any, cancel []string) {
	h.sweepJobs()
	rows, err := h.db.Query(`SELECT id,requester_id,kind,args,state,cancel FROM jobs
		WHERE device_id=? AND state IN('queued','running') ORDER BY rowid`, device)
	if err != nil {
		return nil, nil
	}
	var list []queued
	for rows.Next() {
		var q queued
		if rows.Scan(&q.id, &q.requester, &q.kind, &q.args, &q.state, &q.cancel) == nil {
			list = append(list, q)
		}
	}
	rows.Close()
	now := h.now().Unix()
	_, local := h.agent(device)
	for _, q := range list {
		var a jobArgs
		var p Principal
		ok := json.Unmarshal([]byte(q.args), &a) == nil &&
			h.db.QueryRow(`SELECT id,name,kind,disabled FROM principals WHERE id=?`, q.requester).Scan(&p.ID, &p.Name, &p.Kind, &p.Disabled) == nil
		if ok {
			var need []string
			ok, need = h.evaluate(p, q.id, false, a.Access...)
			// 実行中の仕事は、承認の期限が切れても続ける。拒否と停止だけ効かせる
			ok = ok && (q.state == "running" || len(need) == 0)
		}
		ok = ok && !local && !h.stopped(device)
		switch {
		case q.state == "queued" && !ok:
			h.db.Exec(`UPDATE jobs SET state='cancelled',updated_at=? WHERE id=?`, now, q.id)
			h.onTerminalTransfer(q.id)
			h.emit(resJobsPfx+q.id, q.requester)
			h.publishJobEvent(q.id)
		case q.state == "queued":
			var winTitle, app string
			if wid := jsonStr(a.Args, "window_id"); wid != "" {
				winTitle, app = h.lookupDeviceWindow(device, wid)
			}
			detailJSON := buildJobDetailJSON(q.kind, q.args, winTitle, app)
			// 本文(書き込むファイルや入力文字)は渡したら消す。
			// ライブ画面のジョブだけは、job_output 保存・SSE 省略の判定用に live フラグだけ残す (#27)。
			var keptArgs map[string]any
			if q.kind == "screenshot" {
				if live, _ := a.Args["live"].(bool); live {
					keptArgs = map[string]any{"live": true}
				}
			}
			kept, _ := json.Marshal(jobArgs{Access: a.Access, Args: keptArgs, Timeout: a.Timeout})
			res, err := h.db.Exec(`UPDATE jobs SET state='running',args=?,detail=CASE WHEN detail='' THEN ? ELSE detail END,deadline=?,updated_at=? WHERE id=? AND state='queued'`,
				string(kept), detailJSON, now+a.Timeout+h.setting("agent_offline_stop_sec"), now, q.id)
			if err != nil {
				continue
			}
			if n, _ := res.RowsAffected(); n == 1 {
				jobs = append(jobs, map[string]any{"id": q.id, "kind": q.kind, "args": a.Args, "timeout_sec": a.Timeout})
			}
		case q.cancel == 1 || (q.cancel == 0 && !ok):
			h.db.Exec(`UPDATE jobs SET cancel=2 WHERE id=?`, q.id)
			cancel = append(cancel, q.id)
		}
	}
	return jobs, cancel
}

func (h *Hub) poll(r *http.Request, s *session) (int, any, *apiError) {
	timer := time.NewTimer(h.seconds("agent_poll_sec"))
	defer timer.Stop()
	for {
		changed := h.wait()
		jobs, cancel := h.dispatch(s.ID)
		if len(jobs)+len(cancel) > 0 {
			return 200, map[string]any{"jobs": append([]map[string]any{}, jobs...), "cancel": append([]string{}, cancel...)}, nil
		}
		select {
		case <-changed:
		case <-timer.C:
			return 204, nil, nil
		case <-r.Context().Done():
			return 204, nil, nil
		}
	}
}

func (h *Hub) jobEvent(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		Seq    int64
		State  string
		Stream string
		Data   []byte // base64
		Exit   *int64 `json:"exit_code"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if in.Seq < 1 || !slices.Contains([]string{"", "running", "succeeded", "failed", "cancelled", "unknown"}, in.State) ||
		(len(in.Data) > 0 && in.Stream != "stdout" && in.Stream != "stderr") {
		return 0, nil, errBad
	}
	id := r.PathValue("id")
	var kind, state, requester, argsRaw string
	if h.db.QueryRow(`SELECT kind,state,requester_id,coalesce(args,'') FROM jobs WHERE id=? AND device_id=?`, id, s.ID).Scan(&kind, &state, &requester, &argsRaw) != nil {
		return 0, nil, errNotFound
	}
	if state != "running" {
		return 0, nil, fail(409, "conflict", "実行中ではありません")
	}
	// ライブ撮影は stdout の画像 (base64 JSON) を job_output に保存せず、待機中の要求へ直接渡す (#27)
	live := kind == "screenshot" && jobArgsLive(argsRaw)
	// コマンドの出力は古い方から捨てる。結果を返す操作は、上限を超えたら失敗にする
	limit := h.setting("job_output_max_bytes")
	if kind != "command" {
		limit = max(h.setting("screenshot_max_bytes"), h.setting("device_file_max_bytes"))*4/3 + 4096
	}
	if len(in.Data) > 0 && !(live && in.Stream == "stdout") {
		if _, err := h.db.Exec(`INSERT OR IGNORE INTO job_output(job_id,seq,stream,data) VALUES(?,?,?,?)`, id, in.Seq, in.Stream, in.Data); err != nil {
			return 0, nil, errInternal
		}
		for {
			var total, first int64
			if h.db.QueryRow(`SELECT coalesce(sum(length(data)),0),coalesce(min(seq),0) FROM job_output WHERE job_id=?`, id).Scan(&total, &first) != nil {
				return 0, nil, errInternal
			}
			if total <= limit {
				break
			}
			if kind != "command" {
				in.State = "failed"
				h.db.Exec(`DELETE FROM job_output WHERE job_id=?`, id)
				break
			}
			h.db.Exec(`DELETE FROM job_output WHERE job_id=? AND seq=?`, id, first)
			h.db.Exec(`UPDATE jobs SET truncated=1 WHERE id=?`, id)
		}
	}
	if in.State != "" || in.Exit != nil {
		if in.State == "" {
			in.State = "running"
		}
		if in.State == "succeeded" && (kind == "file_push" || kind == "file_pull") {
			rep := in.Data
			if len(rep) == 0 {
				rep = h.output(id, "stdout")
			}
			st, msg := h.finishTransfer(id, kind, requester, rep)
			if st != "succeeded" {
				in.State = st
				b, _ := json.Marshal(map[string]string{"code": "transfer_failed", "message": msg})
				h.db.Exec(`INSERT OR IGNORE INTO job_output(job_id,seq,stream,data) VALUES(?,?,'stderr',?)`, id, in.Seq+1000000, b)
			}
		}
		res, err := h.db.Exec(`UPDATE jobs SET state=?,exit_code=coalesce(?,exit_code),updated_at=? WHERE id=? AND state='running'`,
			in.State, in.Exit, h.now().Unix(), id)
		if err != nil {
			return 0, nil, errInternal
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return 0, nil, fail(409, "conflict", "ジョブは既に終了しています")
		}
		if live {
			switch {
			case in.State == "succeeded" && len(in.Data) > 0:
				// 旧エージェント (push しない) は JSON で返してくるので、ライブフレームとして直接渡す
				if f, ok := liveFrameFromJSON(in.Data); ok {
					h.deliverLiveFrame(id, f)
				}
				h.liveJobDone(id)
			case in.State == "succeeded":
				h.liveJobDone(id)
			case in.State == "failed" || in.State == "cancelled" || in.State == "unknown":
				h.deliverLiveError(id, agentError(in.Data, in.State))
			}
		}
		if in.State == "succeeded" && (kind == "input" || kind == "window_state") {
			h.applyWindowMetaFromOutput(id, s.ID, "", h.output(id, "stdout"))
		}
		if in.State == "failed" || in.State == "cancelled" || in.State == "unknown" {
			h.onTerminalTransfer(id)
		}
		h.emit(resJobsPfx+id, requester)
		h.publishJobEvent(id)
	}
	h.signal()
	return 204, nil, nil
}

// v0.2.0: 端末クリップボード取得・設定、UI要素ツリー取得、拡張入力アクション検証。
var v020InputActions = []string{
	// 絶対マウス
	"mouse_move", "click", "double_click", "right_click", "scroll",
	// 相対マウス（ゲーム・3D視点操作向け）
	"mouse_move_rel",
	// 押下・解放分離
	"mouse_down", "mouse_up", "key_down", "key_up",
	// キーボード・貼り付け
	"key_press", "type_text", "paste",
	// タッチ（モバイル・タッチ画面向け）
	"tap", "double_tap", "long_press", "swipe", "pinch",
	// OSシステムアクション
	"system_action",
	// 待機
	"wait",
	// v0.1.x 互換エイリアス
	"move", "drag", "keys", "text", "type_keys",
}

var v020SystemActions = []string{
	"home", "back", "recents", "overview", "volume_up", "volume_down", "power",
}

var v020CaptureOptionalActions = []string{
	"mouse_move_rel", "key_down", "key_up", "key_press", "type_text", "paste", "system_action", "wait", "keys", "text", "type_keys",
}

func validWindowID(w string) bool {
	if w == "" || len(w) > 128 {
		return false
	}
	return true
}

func validateInputActions(in map[string]any, actions []string) (summaryAction string, requireCapture bool, e *apiError) {
	if cm, ok := in["coord_mode"]; ok && cm != nil {
		mode, ok := cm.(string)
		if !ok || (mode != "pixel" && mode != "normalized") {
			return "", false, fail(400, "bad_request", "coord_mode は pixel または normalized を指定してください")
		}
	}
	if rawList, hasList := in["actions"]; hasList && rawList != nil {
		arr, ok := rawList.([]any)
		if !ok || len(arr) == 0 || len(arr) > 100 {
			return "", false, fail(400, "bad_request", "actions は1〜100件の配列で指定してください")
		}
		var totalWaitMs float64
		for _, elem := range arr {
			item, ok := elem.(map[string]any)
			if !ok {
				return "", false, errBad
			}
			act, _ := item["action"].(string)
			if act == "" {
				act, _ = item["type"].(string)
			}
			if !slices.Contains(v020InputActions, act) {
				return "", false, fail(400, "bad_request", "未対応のアクションです: "+act)
			}
			if !slices.Contains(v020CaptureOptionalActions, act) {
				requireCapture = true
			}
			if act == "system_action" {
				sa, _ := item["name"].(string)
				if sa == "" {
					sa, _ = item["key"].(string)
				}
				if !slices.Contains(v020SystemActions, sa) {
					return "", false, fail(400, "bad_request", "未対応の system_action です: "+sa)
				}
			}
			if act == "wait" {
				ms, ok := item["ms"].(float64)
				if !ok || ms < 0 || ms > 10000 {
					return "", false, fail(400, "bad_request", "wait.ms は 0〜10000 の数値で指定してください")
				}
				totalWaitMs += ms
			}
			if d, ok := item["duration_ms"].(float64); ok {
				if d < 0 || d > 30000 {
					return "", false, fail(400, "bad_request", "duration_ms は 0〜30000 で指定してください")
				}
				totalWaitMs += d
			}
			if totalWaitMs > 60000 {
				return "", false, fail(400, "bad_request", "actions の合計待機・押下時間は 60000ms 以下にしてください")
			}
		}
		return "batch", requireCapture, nil
	}
	action, _ := in["action"].(string)
	if !slices.Contains(actions, action) && !slices.Contains(v020InputActions, action) {
		return "", false, errBad
	}
	if action == "system_action" {
		sa, _ := in["name"].(string)
		if sa == "" {
			sa, _ = in["key"].(string)
		}
		if !slices.Contains(v020SystemActions, sa) {
			return "", false, fail(400, "bad_request", "未対応の system_action です: "+sa)
		}
	}
	requireCapture = !slices.Contains(v020CaptureOptionalActions, action)
	return action, requireCapture, nil
}

func (h *Hub) clipboardGet(r *http.Request, s *session) (int, any, *apiError) {
	dev, e := h.visibleDevice(r, s)
	if e != nil {
		return 0, nil, e
	}
	return h.run(r, s, dev, "clipboard_get", "クリップボード取得", map[string]any{},
		Access{Permission: "screen.view", DeviceID: dev})
}

func (h *Hub) clipboardSet(r *http.Request, s *session) (int, any, *apiError) {
	dev, e := h.visibleDevice(r, s)
	if e != nil {
		return 0, nil, e
	}
	var in struct {
		Text string `json:"text"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if len(in.Text) > 256*1024 {
		return 0, nil, fail(413, "too_large", "クリップボードテキストが大きすぎます（最大256KB）")
	}
	return h.run(r, s, dev, "clipboard_set", "クリップボード設定", map[string]any{"text": in.Text},
		Access{Permission: "input.control", DeviceID: dev})
}

func (h *Hub) windowElements(r *http.Request, s *session) (int, any, *apiError) {
	dev, e := h.visibleDevice(r, s)
	if e != nil {
		return 0, nil, e
	}
	w := r.PathValue("window_id")
	if !validWindowID(w) {
		return 0, nil, errBad
	}
	return h.run(r, s, dev, "window_elements", "UI要素ツリー取得", map[string]any{"window_id": w},
		Access{Permission: "screen.view", DeviceID: dev})
}
