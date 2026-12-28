// v0.2.0: スクリーンショット付き画面操作ログ（ファイルは filesDir/screen_logs/ に安全に保持）。
// v0.2.1: actor_name / device_name / action_detail / payload_summary の enrichment (H4)、
// 単体取得 GET /api/admin/screen/logs/{id} (H5)、記録時の SSE event: screen_log (H3)。
package hub

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func (h *Hub) screenLogsDir() string {
	return filepath.Join(h.filesDir, "screen_logs")
}

func normalizeImageMime(mime string) string {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "image/png":
		return "image/png"
	case "image/jpeg", "image/jpg":
		return "image/jpeg"
	case "image/webp":
		return "image/webp"
	default:
		return "image/png"
	}
}

func extForImageMime(mime string) string {
	switch normalizeImageMime(mime) {
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	default:
		return ".png"
	}
}

func (h *Hub) recordScreenshotLog(s *session, deviceID, windowID string, rawJSON []byte) {
	if len(rawJSON) == 0 || !json.Valid(rawJSON) {
		return
	}
	var payload map[string]any
	if json.Unmarshal(rawJSON, &payload) != nil {
		return
	}
	captureID, _ := payload["capture_id"].(string)
	mime, _ := payload["mime_type"].(string)
	if mime == "" {
		mime, _ = payload["mime"].(string)
	}
	mime = normalizeImageMime(mime)
	var width, height int
	if w, ok := payload["width"].(float64); ok {
		width = int(w)
	}
	if ht, ok := payload["height"].(float64); ok {
		height = int(ht)
	}
	imgB64, _ := payload["image_base64"].(string)
	if imgB64 == "" {
		imgB64, _ = payload["image"].(string)
	}
	if imgB64 == "" {
		imgB64, _ = payload["data"].(string)
	}
	var imgFile string
	var imgSize int
	id := randString(14)
	if imgB64 != "" {
		if comma := strings.IndexByte(imgB64, ','); strings.HasPrefix(imgB64, "data:") && comma > 0 {
			imgB64 = imgB64[comma+1:]
		}
		if decoded, err := base64.StdEncoding.DecodeString(imgB64); err == nil && len(decoded) > 0 && int64(len(decoded)) <= h.setting("screenshot_max_bytes") {
			if os.MkdirAll(h.screenLogsDir(), 0o700) == nil {
				name := id + extForImageMime(mime)
				if os.WriteFile(filepath.Join(h.screenLogsDir(), name), decoded, 0o600) == nil {
					imgFile = name
					imgSize = len(decoded)
				}
			}
		}
	}
	winTitle, _ := payload["window_title"].(string)
	app, _ := payload["app"].(string)
	winTitle, app = strings.TrimSpace(winTitle), strings.TrimSpace(app)
	if (winTitle != "" || app != "") && windowID != "" {
		h.upsertDeviceWindow(deviceID, windowID, winTitle, app)
	}
	if (winTitle == "" || app == "") && windowID != "" {
		t, a := h.lookupDeviceWindow(deviceID, windowID)
		if winTitle == "" {
			winTitle = t
		}
		if app == "" {
			app = a
		}
	}
	if _, err := h.db.Exec(`INSERT INTO screen_logs(id,at,actor_id,actor_kind,device_id,window_id,window_title,app,capture_id,action,mime,width,height,image_file,size)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, h.now().Unix(), s.ID, s.Kind, deviceID, windowID, winTitle, app, captureID, "screenshot", mime, width, height, imgFile, imgSize); err == nil {
		h.publishScreenLog(id)
	}
}

// recordScreenActionLogDetail は window_input の操作ログを、job_id と入力引数 (detail) 付きで記録する。
func (h *Hub) recordScreenActionLogDetail(s *session, deviceID, windowID, captureID, action, jobID string, detail map[string]any) {
	h.recordScreenActionLogDetailWithWindow(s, deviceID, windowID, captureID, action, jobID, detail, "", "")
}

func (h *Hub) recordScreenActionLogDetailWithWindow(s *session, deviceID, windowID, captureID, action, jobID string, detail map[string]any, winTitle, app string) {
	id := randString(14)
	detailJSON := ""
	if len(detail) > 0 {
		if b, err := json.Marshal(sanitizeActionDetail(detail)); err == nil {
			detailJSON = string(b)
		}
	}
	winTitle, app = strings.TrimSpace(winTitle), strings.TrimSpace(app)
	if (winTitle == "" || app == "") && windowID != "" {
		t, a := h.lookupDeviceWindow(deviceID, windowID)
		if winTitle == "" {
			winTitle = t
		}
		if app == "" {
			app = a
		}
	}
	if _, err := h.db.Exec(`INSERT INTO screen_logs(id,at,actor_id,actor_kind,device_id,window_id,window_title,app,capture_id,action,job_id,detail)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, h.now().Unix(), s.ID, s.Kind, deviceID, windowID, winTitle, app, captureID, action, jobID, detailJSON); err == nil {
		h.publishScreenLog(id)
	}
}

func (h *Hub) recordScreenActionLog(s *session, deviceID, windowID, captureID, action string) {
	h.recordScreenActionLogDetail(s, deviceID, windowID, captureID, action, "", nil)
}

// recordCommandLog はコマンド実行を PC 操作ログ (screen_logs) に action='command' として記録する (#25)。
// job_id と detail (command / cwd / elevated) を残し、統合監査ログ GET /api/admin/logs の source="op" に出る。
func (h *Hub) recordCommandLog(s *session, deviceID, jobID, command, cwd string, elevated bool) {
	b, err := json.Marshal(map[string]any{"command": command, "cwd": cwd, "elevated": elevated})
	if err != nil {
		return
	}
	id := randString(14)
	if _, err := h.db.Exec(`INSERT INTO screen_logs(id,at,actor_id,actor_kind,device_id,action,job_id,detail) VALUES(?,?,?,?,?,?,?,?)`,
		id, h.now().Unix(), s.ID, s.Kind, deviceID, "command", jobID, string(b)); err == nil {
		h.publishScreenLog(id)
	}
}

func (h *Hub) publishScreenLog(id string) {
	if item := h.screenLogItemByID(id); item != nil {
		h.publishTypedEvent("screen_log", item)
	}
}

func (h *Hub) cleanupScreenLogs() {
	days := h.setting("screen_log_retention_days")
	if days <= 0 {
		days = 7
	}
	maxCount := h.setting("screen_log_max_count")
	if maxCount <= 0 {
		maxCount = 200
	}
	cutoff := h.now().Unix() - days*86400
	removeFiles := func(rowsQuery string, args ...any) {
		rows, err := h.db.Query(rowsQuery, args...)
		if err != nil {
			return
		}
		var names []string
		for rows.Next() {
			var f string
			if rows.Scan(&f) == nil && f != "" {
				names = append(names, filepath.Base(f))
			}
		}
		rows.Close()
		for _, f := range names {
			_ = os.Remove(filepath.Join(h.screenLogsDir(), f))
		}
	}
	removeFiles(`SELECT image_file FROM screen_logs WHERE at<? AND image_file<>''`, cutoff)
	_, _ = h.db.Exec(`DELETE FROM screen_logs WHERE at<?`, cutoff)
	removeFiles(`SELECT image_file FROM screen_logs WHERE seq NOT IN (SELECT seq FROM screen_logs ORDER BY seq DESC LIMIT ?) AND image_file<>''`, maxCount)
	_, _ = h.db.Exec(`DELETE FROM screen_logs WHERE seq NOT IN (SELECT seq FROM screen_logs ORDER BY seq DESC LIMIT ?)`, maxCount)
}

const screenLogSelectSQL = `SELECT seq,id,at,actor_id,actor_kind,device_id,window_id,coalesce(window_title,''),coalesce(app,''),capture_id,action,mime,width,height,image_file,size,coalesce(job_id,''),coalesce(detail,'')
	FROM screen_logs`

func screenLogRowsToItems(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]map[string]any, error) {
	items := []map[string]any{}
	for rows.Next() {
		var seq, at int64
		var width, height, size int
		var id, actorID, actorKind, devID, winID, winTitle, app, capID, action, mime, imgFile, jobID, detail string
		if err := rows.Scan(&seq, &id, &at, &actorID, &actorKind, &devID, &winID, &winTitle, &app, &capID, &action, &mime, &width, &height, &imgFile, &size, &jobID, &detail); err != nil {
			return nil, err
		}
		m := map[string]any{
			"seq": seq, "cursor": encodeCursor(seq), "id": id, "at": rfc(at),
			"actor_id": actorID, "actor_kind": actorKind, "device_id": devID,
			"window_id": winID, "capture_id": capID, "action": action,
			"has_image": imgFile != "", "size": size,
			"_job_id": jobID, "_detail": detail,
		}
		if winTitle != "" {
			m["window_title"] = winTitle
		}
		if app != "" {
			m["app"] = app
		}
		if imgFile != "" {
			m["mime"] = mime
			m["width"] = width
			m["height"] = height
			m["image_url"] = "/api/admin/screen/logs/" + id + "/image"
		}
		if jobID != "" {
			m["job_id"] = jobID
		}
		items = append(items, m)
	}
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	return items, nil
}

// enrichScreenLogItems は actor_name / device_name / action_detail / payload_summary 等を付ける (H4)。
func (h *Hub) enrichScreenLogItems(items []map[string]any) {
	if len(items) == 0 {
		return
	}
	var pids, jobIDs []string
	for _, it := range items {
		if v, _ := it["actor_id"].(string); v != "" {
			pids = append(pids, v)
		}
		if v, _ := it["device_id"].(string); v != "" {
			pids = append(pids, v)
		}
		if v, _ := it["_job_id"].(string); v != "" {
			jobIDs = append(jobIDs, v)
		}
	}
	names := batchPrincipalNames(h, pids)
	type jobInfo struct{ kind, args, detail string }
	jobs := map[string]jobInfo{}
	if ids := uniqueNonEmpty(jobIDs); len(ids) > 0 {
		if rows, err := h.db.Query(`SELECT id,kind,args,coalesce(detail,'') FROM jobs WHERE id IN(`+placeholders(len(ids))+`)`, stringArgs(ids)...); err == nil {
			for rows.Next() {
				var id, kind, args, detail string
				if rows.Scan(&id, &kind, &args, &detail) == nil {
					jobs[id] = jobInfo{kind, args, detail}
				}
			}
			rows.Close()
		}
	}
	for _, it := range items {
		if v, _ := it["actor_id"].(string); v != "" {
			if n := names[v]; n != "" {
				it["actor_name"] = n
			}
		}
		if v, _ := it["device_id"].(string); v != "" {
			if n := names[v]; n != "" {
				it["device_name"] = n
			}
		}
		detailRaw, _ := it["_detail"].(string)
		jobID, _ := it["_job_id"].(string)
		delete(it, "_detail")
		delete(it, "_job_id")
		if detailRaw != "" && json.Valid([]byte(detailRaw)) {
			var detail any
			if json.Unmarshal([]byte(detailRaw), &detail) == nil {
				it["action_detail"] = detail
				if dm, ok := detail.(map[string]any); ok {
					raw, _ := json.Marshal(map[string]any{"args": dm})
					_, ps, _ := describeJobPayload("input", string(raw))
					if ps != "" {
						it["payload_summary"] = ps
					}
				}
			}
		} else if ji, ok := jobs[jobID]; ok {
			cmd, ps, detail := describeJobPayloadDetail(ji.kind, ji.args, ji.detail)
			if cmd != "" {
				it["command"] = cmd
			}
			if ps != "" {
				it["payload_summary"] = ps
			}
			if detail != nil {
				it["action_detail"] = detail
			}
		}
		devID, _ := it["device_id"].(string)
		winID, _ := it["window_id"].(string)
		winTitle, _ := it["window_title"].(string)
		app, _ := it["app"].(string)
		if winID != "" && (winTitle == "" || app == "") && devID != "" {
			t, a := h.lookupDeviceWindow(devID, winID)
			if t != "" && winTitle == "" {
				winTitle = t
				it["window_title"] = t
			}
			if a != "" && app == "" {
				app = a
				it["app"] = a
			}
		}
		if winID != "" {
			it["window_label"] = formatWindowLabel(winID, winTitle, app)
		}
		if _, has := it["payload_summary"]; !has {
			if action, _ := it["action"].(string); action != "" {
				it["payload_summary"] = action
			}
		}
	}
}

func (h *Hub) adminListScreenLogs(r *http.Request, s *session) (int, any, *apiError) {
	p, e := h.parseListParams(r, "desc")
	if e != nil {
		return 0, nil, e
	}
	q := r.URL.Query()
	where := []string{"1=1"}
	args := []any{}
	p.applyCursorWhere("seq", "at", &where, &args)
	if v := strings.TrimSpace(q.Get("device_id")); v != "" {
		if !validateFilterText(v) {
			return 0, nil, errBad
		}
		where = append(where, "device_id=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("actor_id")); v != "" {
		if !validateFilterText(v) {
			return 0, nil, errBad
		}
		where = append(where, "actor_id=?")
		args = append(args, v)
	}
	if v, present, ok := parseOptionalBool(q.Get("has_image")); !ok {
		return 0, nil, errBad
	} else if present {
		if v {
			where = append(where, "image_file<>''")
		} else {
			where = append(where, "image_file=''")
		}
	}
	args = append(args, p.Limit+1)
	rows, err := h.db.Query(screenLogSelectSQL+` WHERE `+strings.Join(where, " AND ")+` ORDER BY `+p.orderSQL("seq")+` LIMIT ?`, args...)
	if err != nil {
		return 0, nil, errInternal
	}
	items, err := screenLogRowsToItems(rows)
	rows.Close()
	if err != nil {
		return 0, nil, errInternal
	}
	hasMore := len(items) > p.Limit
	if hasMore {
		items = items[:p.Limit]
	}
	var minSeq, maxSeq int64
	for _, it := range items {
		sq := it["seq"].(int64)
		if minSeq == 0 || sq < minSeq {
			minSeq = sq
		}
		if sq > maxSeq {
			maxSeq = sq
		}
	}
	h.enrichScreenLogItems(items)
	h.audit(s.ID, "admin.screen.logs", "", true, "")
	return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
}

// screenLogItemByID は単体取得と SSE イベントで共用する enriched アイテム。
func (h *Hub) screenLogItemByID(id string) map[string]any {
	rows, err := h.db.Query(screenLogSelectSQL+` WHERE id=?`, id)
	if err != nil {
		return nil
	}
	items, err := screenLogRowsToItems(rows)
	rows.Close()
	if err != nil || len(items) == 0 {
		return nil
	}
	h.enrichScreenLogItems(items)
	return items[0]
}

// adminGetScreenLog は単体取得 GET /api/admin/screen/logs/{id} (H5)。
func (h *Hub) adminGetScreenLog(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	item := h.screenLogItemByID(id)
	if item == nil {
		h.audit(s.ID, "admin.screen.log.read", id, false, "not_found")
		return 0, nil, errNotFound
	}
	h.audit(s.ID, "admin.screen.log.read", id, true, "")
	return 200, item, nil
}

func (h *Hub) adminGetScreenLogImage(w http.ResponseWriter, r *http.Request) {
	if h.limited(w, r) {
		return
	}
	s := h.authenticate(r)
	if s == nil {
		write(w, 401, errAuth)
		return
	}
	if s.Kind != "admin" || s.Type != "session" {
		h.audit(s.ID, "admin.screen.image", r.PathValue("id"), false, "forbidden")
		write(w, 403, errForbid)
		return
	}
	if e := h.checkOwner(r, s, "admin"); e != nil {
		write(w, e.Status, e)
		return
	}
	id := r.PathValue("id")
	var imgFile, mime string
	if err := h.db.QueryRow(`SELECT image_file,coalesce(mime,'image/png') FROM screen_logs WHERE id=?`, id).Scan(&imgFile, &mime); err != nil || imgFile == "" {
		write(w, 404, errNotFound)
		return
	}
	safeName := filepath.Base(imgFile)
	data, err := os.ReadFile(filepath.Join(h.screenLogsDir(), safeName))
	if err != nil {
		write(w, 404, errNotFound)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	h.audit(s.ID, "admin.screen.image", id, true, "")
	w.Header().Set("Content-Type", normalizeImageMime(mime))
	w.WriteHeader(200)
	_, _ = w.Write(data)
}
