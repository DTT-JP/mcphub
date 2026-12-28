package hub

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const maxBody = 1 << 20

type session struct {
	Principal
	TokenID, Type string
	ClientID      string
	ReauthUntil   int64
}

type apiError struct {
	Status             int    `json:"-"`
	Code               string `json:"code"`
	Error              string `json:"error,omitempty"`
	Message            string `json:"message"`
	NeedsApproval      bool   `json:"needs_approval"`
	Retryable          bool   `json:"retryable"`
	Hint               string `json:"hint,omitempty"`
	RequiredPermission string `json:"required_permission,omitempty"`
}

func fail(status int, code, msg string) *apiError {
	hint := ""
	switch {
	case status == 429:
		hint = "少し待ってから再試行してください"
	case code == "forbidden":
		hint = "権限がありません。権限設定・明示的な拒否・緊急停止の状態を確認してください"
	case code == "approval_required":
		hint = "オーナーの承認完了後に再試行してください"
	}
	return &apiError{
		Status:        status,
		Code:          code,
		Error:         code,
		Message:       msg,
		NeedsApproval: code == "approval_required",
		Retryable:     status == 429 || status >= 500,
		Hint:          hint,
	}
}

func failEx(status int, code, msg string, needsApproval, retryable bool, hint string) *apiError {
	return &apiError{
		Status:        status,
		Code:          code,
		Error:         code,
		Message:       msg,
		NeedsApproval: needsApproval,
		Retryable:     retryable,
		Hint:          hint,
	}
}

func permissionStoppedError(perm string) *apiError {
	msg := "現在この操作は緊急停止中です"
	if perm != "" {
		msg = "現在 " + perm + " は緊急停止中です"
	}
	return failEx(403, "permission_stopped", msg, false, false, "別の手段を使うか、オーナーへ呼び出し付きメールで相談してください")
}

var (
	errBad      = fail(400, "bad_request", "リクエストが不正です")
	errAuth     = fail(401, "unauthorized", "認証が必要です")
	errForbid   = fail(403, "forbidden", "権限がありません")
	errNotFound = fail(404, "not_found", "見つかりません")
	errInternal = fail(500, "internal", "内部エラー")
)

type handler func(r *http.Request, s *session) (int, any, *apiError)

func write(w http.ResponseWriter, status int, v any) {
	if status == 204 {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func decode(r *http.Request, v any) *apiError {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		return errBad
	}
	return nil
}

func (h *Hub) authenticate(r *http.Request) *session {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		return nil
	}
	s := &session{}
	err := h.db.QueryRow(`SELECT p.id,p.name,p.kind,p.disabled,t.id,t.type,coalesce(t.reauth_until,0),coalesce(t.client_id,'')
		FROM tokens t JOIN principals p ON p.id=t.principal_id
		WHERE t.hash=? AND t.type IN('session','ai','device','oauth_access') AND t.revoked_at IS NULL
		AND (t.expires_at IS NULL OR t.expires_at>?)`, hashToken(tok), h.now().Unix()).
		Scan(&s.ID, &s.Name, &s.Kind, &s.Disabled, &s.TokenID, &s.Type, &s.ReauthUntil, &s.ClientID)
	if err != nil || s.Disabled {
		return nil
	}
	now := h.now().Unix()
	_, _ = h.db.Exec(`UPDATE principals SET last_seen_at=? WHERE id=? AND (last_seen_at IS NULL OR last_seen_at<?)`, now, s.ID, now-60)
	return s
}

// level: public=認証なし / api=AI・持ち主 / admin=持ち主のみ
// logout と unlock は持ち主の署名の扱いが特別なルート。
func (h *Hub) wrap(level string, fn handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var s *session
		key := clientIP(r)
		if level != "public" {
			if s = h.authenticate(r); s != nil {
				key = s.ID
			}
		}
		// 大きい本文は、認証できた相手の分割アップロードなどだけ受け付ける
		limit := int64(maxBody)
		if s != nil {
			var large int64
			var readTimeout time.Duration
			switch {
			case r.Pattern == partPattern && s.Kind != "device":
				large = h.defs["upload_part_bytes"].Max
				readTimeout = h.seconds("upload_part_timeout_sec")
			case r.Pattern == putPattern && s.Kind != "device":
				large = h.defs["device_file_max_bytes"].Max
				readTimeout = h.seconds("upload_part_timeout_sec")
			case r.Pattern == eventPattern && s.Kind == "device":
				large = h.defs["screenshot_max_bytes"].Max * 2
				readTimeout = h.seconds("upload_part_timeout_sec")
			case r.Pattern == "POST "+agentLivePattern && s.Kind == "device":
				large = h.defs["screenshot_max_bytes"].Max
				readTimeout = h.seconds("upload_part_timeout_sec")
			case r.Pattern == "PUT "+agentContentPattern && s.Kind == "device":
				large = h.defs["transfer_max_bytes"].Max
				readTimeout = h.seconds("transfer_timeout_sec")
			case (r.Pattern == "POST /api/v1/files/text" || r.Pattern == "PUT /api/v1/files/{id}/text") && s.Kind != "device":
				large = h.defs["shared_text_max_bytes"].Max
				readTimeout = time.Minute
			}
			if large > 0 {
				limit = large
				http.NewResponseController(w).SetReadDeadline(time.Now().Add(readTimeout))
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		var e *apiError
		switch {
		case !h.allowRequestRate(r, s, key):
			e = fail(429, "rate_limited", "回数の上限を超えました")
		case level == "public":
		case s == nil:
			e = errAuth
		case level == "agent" && s.Kind == "device" && s.Type == "device":
		case level == "agent":
			e = errForbid
		case s.Kind == "device":
			e = errForbid
		case level == "admin" && (s.Kind != "admin" || s.Type != "session"):
			e = errForbid
			h.audit(s.ID, "admin.access", r.Method+" "+r.URL.Path, false, "")
		case s.Kind == "admin":
			e = h.checkOwner(r, s, level)
		}
		if e == nil {
			status, v, ae := h.idempotent(r, s, fn)
			if ae == nil {
				if tag, ok := v.(versioned); ok {
					w.Header().Set("ETag", etag(tag.version))
					v = tag.body
				}
				if d, ok := v.(download); ok {
					serveFile(w, r, d)
					return
				}
				if f, ok := v.(*liveFrame); ok {
					serveLiveFrame(w, f)
					return
				}
				write(w, status, v)
				return
			}
			e = ae
		}
		write(w, e.Status, e)
	}
}

// 待受は127.0.0.1のみなので、Cloudflareが付けるIPを信用する。
// ただし値はIPとして検証してから使う(任意の文字列をキーにしない)。
func clientIP(r *http.Request) string {
	if ip := r.Header.Get("CF-Connecting-IP"); ip != "" {
		if p := net.ParseIP(strings.TrimSpace(ip)); p != nil {
			return p.String()
		}
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

// inputActions は window_input  (/windows/{window_id}/input) で受け付ける action。
// エージェント側の cmd/mcphub-agent/screen.go の検証と同じ一覧。
var inputActions = []string{"move", "click", "double_click", "drag", "scroll", "keys", "text", "paste", "type_keys"}

func (h *Hub) Handler() http.Handler {
	m := http.NewServeMux()
	for pattern, rt := range map[string]struct {
		level string
		fn    handler
	}{
		"GET /api/v1/meta":                                         {"public", h.meta},
		"POST /api/v1/auth/bootstrap":                              {"public", h.bootstrapRemoved},
		"POST /api/v1/auth/challenge":                              {"public", h.newChallenge},
		"POST /api/v1/auth/login":                                  {"public", h.login},
		"POST /api/v1/auth/logout":                                 {"logout", h.logout},
		"POST /api/v1/auth/reauth":                                 {"unlock", h.reauth},
		"GET /api/admin/clients":                                   {"admin", h.listClients},
		"DELETE /api/admin/clients/{id}":                           {"admin", h.revokeClient},
		"GET /api/v1/calls":                                        {"api", h.listCalls},
		"POST /api/v1/calls":                                       {"api", h.createCall},
		"POST /api/v1/calls/{id}/{action}":                         {"api", h.actCall},
		"GET /api/v1/mail":                                         {"api", h.listMail},
		"POST /api/v1/mail":                                        {"api", h.sendMail},
		"GET /api/v1/mail/{id}":                                    {"api", h.getMail},
		"GET /api/admin/approvals":                                 {"admin", h.listApprovals},
		"GET /api/admin/approvals/{id}":                            {"admin", h.adminGetApproval},
		"POST /api/admin/approvals/{id}":                           {"admin", h.decideApproval},
		"GET /api/admin/oauth/requests/{id}":                       {"admin", h.getOAuthRequest},
		"POST /api/admin/oauth/requests/{id}":                      {"admin", h.decideOAuth},
		"GET /api/v1/devices/{id}/windows":                         {"api", h.listWindows},
		"POST /api/v1/devices/{id}/windows/{window_id}/screenshot": {"api", h.screenshot},
		"POST /api/v1/devices/{id}/windows/{window_id}/input":      {"api", h.windowOp("input", inputActions)},
		"POST /api/v1/devices/{id}/windows/{window_id}/state": {"api", h.windowOp("window_state",
			[]string{"focus", "minimize", "maximize", "restore", "move", "resize", "close"})},
		"POST /api/v1/devices/{id}/jobs":                        {"api", h.createJob},
		"POST /api/v1/devices/{id}/file-push":                   {"api", h.filePush},
		"POST /api/v1/devices/{id}/file-pull":                   {"api", h.filePull},
		"PUT " + agentContentPattern:                            {"agent", h.agentPushContent},
		"GET " + agentContentPattern:                            {"agent", h.agentPullContent},
		"POST " + agentLivePattern:                              {"agent", h.agentPushLiveFrame},
		"GET /api/v1/jobs/{id}":                                 {"api", h.getJob},
		"DELETE /api/v1/jobs/{id}":                              {"api", h.cancelJob},
		"GET /api/v1/devices/{id}/files":                        {"api", h.deviceFile("file.read", "file_read")},
		putPattern:                                              {"api", h.deviceFile("file.write", "file_write")},
		"DELETE /api/v1/devices/{id}/files":                     {"api", h.deviceFile("file.delete", "file_delete")},
		"POST /api/v1/ai/tasks":                                 {"api", h.createAITask},
		"GET /api/v1/ai/tasks/{id}":                             {"api", h.getAITask},
		"GET /agent/v1/poll":                                    {"agent", h.poll},
		"POST /agent/v1/heartbeat":                              {"agent", h.heartbeat},
		eventPattern:                                            {"agent", h.jobEvent},
		"GET /api/v1/files":                                     {"api", h.listFiles},
		"GET /api/v1/files/stats":                               {"api", h.fileStats},
		"GET /api/v1/files/{id}":                                {"api", h.getFile},
		"DELETE /api/v1/files/{id}":                             {"api", h.deleteFile},
		"POST /api/v1/uploads":                                  {"api", h.startUpload},
		"GET /api/v1/uploads/{id}":                              {"api", h.getUploadStatus},
		partPattern:                                             {"api", h.putPart},
		"POST /api/v1/uploads/{id}/complete":                    {"api", h.completeUpload},
		"GET /api/v1/devices":                                   {"api", h.devices},
		"GET /api/v1/devices/{id}/sign":                         {"api", h.getSign},
		"PUT /api/v1/devices/{id}/sign":                         {"api", h.putSign},
		"POST /api/v1/pairing":                                  {"public", h.startPairing},
		"GET /api/v1/pairing/{id}":                              {"public", h.pollPairing},
		"POST /api/admin/pairing/approve":                       {"admin", h.approvePairing},
		"PUT /api/admin/principals/{id}":                        {"admin", h.setDisabled},
		"PUT /api/admin/principals/{id}/notify":                 {"admin", h.setPrincipalNotify},
		"PUT /api/admin/principals/{id}/wake":                   {"admin", h.setPrincipalWake},
		"DELETE /api/admin/principals/{id}":                     {"admin", h.deletePrincipal},
		"GET /api/admin/principals":                             {"admin", h.listPrincipals},
		"GET /api/admin/principals/{id}":                        {"admin", h.adminGetPrincipal},
		"POST /api/admin/principals":                            {"admin", h.addPrincipal},
		"POST /api/admin/principals/{id}/tokens":                {"admin", h.issueToken},
		"DELETE /api/admin/tokens/{id}":                         {"admin", h.revokeToken},
		"GET /api/admin/principals/{id}/grants":                 {"admin", h.getGrants},
		"PUT /api/admin/principals/{id}/grants":                 {"admin", h.putGrants},
		"GET /api/admin/stops":                                  {"admin", h.listStops},
		"POST /api/admin/stops":                                 {"admin", h.addStop},
		"DELETE /api/admin/stops/{id}":                          {"admin", h.deleteStop},
		"GET /api/admin/settings":                               {"admin", h.getSettings},
		"PUT /api/admin/settings":                               {"admin", h.putSettings},
		"GET /api/admin/audit":                                  {"admin", h.listAudit},
		"GET /api/admin/audit/action-types":                     {"admin", h.auditActionTypes},
		"GET /api/admin/logs":                                   {"admin", h.adminListLogs},
		"GET /api/admin/overview":                               {"admin", h.adminOverview},
		"GET /api/admin/dashboard":                              {"admin", h.adminDashboard},
		"GET /api/admin/mail":                                   {"admin", h.adminListMail},
		"GET /api/admin/mail/{id}":                              {"admin", h.adminGetMail},
		"DELETE /api/admin/mail/{id}":                           {"admin", h.adminDeleteMail},
		"GET /api/admin/calls":                                  {"admin", h.adminListCalls},
		"GET /api/admin/calls/{id}":                             {"admin", h.adminGetCall},
		"POST /api/admin/calls/{id}/cancel":                     {"admin", h.adminCancelCall},
		"GET /api/admin/files":                                  {"admin", h.adminListFiles},
		"GET /api/admin/files/stats":                            {"admin", h.adminFileStats},
		"GET /api/admin/files/{id}":                             {"admin", h.adminGetFile},
		"GET /api/admin/files/{id}/content":                     {"admin", h.adminDownloadFile},
		"DELETE /api/admin/files/{id}":                          {"admin", h.adminDeleteFile},
		"GET /api/admin/uploads":                                {"admin", h.adminListUploads},
		"DELETE /api/admin/uploads/{id}":                        {"admin", h.adminDeleteUpload},
		"GET /api/admin/jobs":                                   {"admin", h.adminListJobs},
		"GET /api/admin/jobs/{id}":                              {"admin", h.adminGetJob},
		"POST /api/admin/jobs/{id}/cancel":                      {"admin", h.adminCancelJob},
		"GET /api/admin/signs":                                  {"admin", h.adminListSigns},
		"DELETE /api/admin/signs/{device_id}":                   {"admin", h.adminDeleteSign},
		"GET /api/admin/ai/tasks":                               {"admin", h.adminListAITasks},
		"GET /api/admin/ai/tasks/{id}":                          {"admin", h.adminGetAITask},
		"POST /api/admin/ai/tasks/{id}/cancel":                  {"admin", h.adminCancelAITask},
		"GET /api/admin/devices/{id}/transfers":                 {"admin", h.adminDeviceTransfers},
		"GET /api/admin/tokens":                                 {"admin", h.adminListTokens},
		"GET /api/admin/principals/{id}/tokens":                 {"admin", h.adminListPrincipalTokens},
		"POST /api/admin/principals/{id}/board/rotate":          {"admin", h.adminRotateBoardID},
		"GET /api/admin/oauth/requests":                         {"admin", h.adminListOAuthRequests},
		"GET /api/admin/oauth/clients":                          {"admin", h.adminListOAuthClients},
		"DELETE /api/admin/oauth/clients/{id}":                  {"admin", h.adminDeleteOAuthClient},
		"GET /api/admin/sessions":                               {"admin", h.adminListSessions},
		"DELETE /api/admin/sessions/{id}":                       {"admin", h.adminDeleteSession},
		"GET /api/admin/pairing/pending":                        {"admin", h.adminListPendingPairing},
		"GET /api/admin/board/threads/{id}":                     {"admin", h.adminGetBoardThread},
		"PUT /api/admin/board/threads/{id}":                     {"admin", h.adminUpdateBoardThread},
		"DELETE /api/admin/board/threads/{id}":                  {"admin", h.adminDeleteBoardThread},
		"DELETE /api/admin/board/posts/{id}":                    {"admin", h.adminDeleteBoardPost},
		"GET /api/v1/whoami":                                    {"api", h.whoami},
		"GET /api/v1/directory":                                 {"api", h.directory},
		"POST /api/v1/mail-and-call":                            {"api", h.sendMailAndCall},
		"GET /api/v1/board/threads":                             {"api", h.listBoardThreads},
		"POST /api/v1/board/threads":                            {"api", h.createBoardThread},
		"GET /api/v1/board/threads/{id}":                        {"api", h.getBoardThread},
		"POST /api/v1/board/threads/{id}/read":                  {"api", h.markBoardThreadReadAPI},
		"POST /api/v1/board/threads/{id}/posts":                 {"api", h.createBoardPost},
		"GET /api/v1/files/{id}/versions":                       {"api", h.listFileVersions},
		"POST /api/v1/files/text":                               {"api", h.writeTextFile},
		"PUT /api/v1/files/{id}/text":                           {"api", h.updateTextFile},
		"GET /api/v1/ai/models":                                 {"api", h.listAIModels},
		"GET /api/v1/ai/tasks":                                  {"api", h.listAITasks},
		"GET /api/v1/briefing":                                  {"api", h.briefing},
		"GET /api/v1/guides":                                    {"api", h.listGuides},
		"GET /api/v1/guides/{id}":                               {"api", h.getGuide},
		"POST /api/v1/guides/{id}/proposals":                    {"api", h.createGuideUpdateProposal},
		"POST /api/v1/guides/proposals":                         {"api", h.createGuideProposal},
		"GET /api/v1/guides/proposals":                          {"api", h.listGuideProposals},
		"GET /api/v1/guides/proposals/{id}":                     {"api", h.getGuideProposal},
		"POST /api/v1/guides/proposals/{id}/withdraw":           {"api", h.withdrawGuideProposal},
		"POST /api/admin/guides/proposals/{id}/decision":        {"admin", h.decideGuideProposal},
		"GET /api/v1/devices/{id}/clipboard":                    {"api", h.clipboardGet},
		"PUT /api/v1/devices/{id}/clipboard":                    {"api", h.clipboardSet},
		"GET /api/v1/devices/{id}/windows/{window_id}/elements": {"api", h.windowElements},
		"POST /api/v1/devices/{id}/to-hub":                      {"api", h.filePush},
		"POST /api/v1/devices/{id}/from-hub":                    {"api", h.filePull},
		"PUT /api/admin/principals/{id}/capabilities":           {"admin", h.adminSetDeviceCapabilities},
		"POST /api/v1/access/check":                             {"api", h.checkAccess},
		"GET /api/admin/activity":                               {"admin", h.adminListActivity},
		"GET /api/admin/activity/{id}":                          {"admin", h.adminGetActivity},
		"POST /api/admin/activity/{id}/review":                  {"admin", h.adminReviewActivity},
		"GET /api/admin/badges":                                 {"admin", h.adminBadges},
		"GET /api/admin/screen/logs":                            {"admin", h.adminListScreenLogs},
		"GET /api/admin/screen/logs/{id}":                       {"admin", h.adminGetScreenLog},
	} {
		m.HandleFunc(pattern, h.wrap(rt.level, rt.fn))
	}
	m.HandleFunc("GET /board/{board_id}", h.board)
	m.HandleFunc("GET /.well-known/oauth-protected-resource", h.resourceMetadata)
	m.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", h.resourceMetadata)
	m.HandleFunc("GET /.well-known/oauth-authorization-server", h.serverMetadata)
	m.HandleFunc("POST /register", h.register)
	m.HandleFunc("GET /api/admin/events", h.adminEvents)
	m.HandleFunc("GET /api/admin/screen/logs/{id}/image", h.adminGetScreenLogImage)
	m.HandleFunc("GET /authorize", h.authorizeRequest)
	m.HandleFunc("GET /oauth/approve", h.oauthApprovePage)
	m.HandleFunc("POST /token", h.token)
	m.HandleFunc("POST /mcp", h.mcp(m))
	return securityHeaders(h.cors(m))
}

// securityHeaders は API の応答にブラウザ側の余計な解釈をさせないヘッダーを付ける。
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		hd.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		hd.Set("Cross-Origin-Resource-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// serveFile は Range と If-Range に対応して返す。内容はブラウザに解釈させない。
func serveFile(w http.ResponseWriter, r *http.Request, d download) {
	f, err := os.Open(d.path)
	if err != nil {
		write(w, 500, errInternal)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": d.name}))
	w.Header().Set("ETag", `"`+d.sha+`"`)
	http.ServeContent(w, r, "", d.at, f)
}

func rfc(unix int64) string { return time.Unix(unix, 0).UTC().Format(time.RFC3339) }

func after(r *http.Request) (int64, *apiError) {
	q := strings.TrimSpace(r.URL.Query().Get("after"))
	if q == "" {
		return 0, nil
	}
	if strings.HasPrefix(q, "cur_") {
		n, ok := decodeCursor(q)
		if !ok || n < 0 {
			return 0, errBad
		}
		return n, nil
	}
	n, err := strconv.ParseInt(q, 10, 64)
	if err != nil || n < 0 {
		return 0, errBad
	}
	return n, nil
}

func (h *Hub) devices(_ *http.Request, s *session) (int, any, *apiError) {
	all, err := h.loadDeviceRecords()
	if err != nil {
		return 0, nil, errInternal
	}
	visible := make([]deviceRecord, 0, len(all))
	for _, d := range all {
		if h.Authorize(Access{Permission: "device.view", DeviceID: d.ID}, s.Principal) != Allow {
			continue
		}
		visible = append(visible, d)
	}
	items := h.deviceItems(visible, s.Principal)
	return 200, map[string]any{"items": items}, nil
}

// isLiveScreenshotRequest はライブ画面監視のスクリーンショット要求
// (POST .../screenshot?live=1|true、または本文 {"live":true}) か。
// 本文形式も見分けるため、対象ルートでは本文を先読みして元に戻す。
func isLiveScreenshotRequest(r *http.Request) bool {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/screenshot") || !strings.Contains(r.URL.Path, "/api/v1/devices/") {
		return false
	}
	if v, present, ok := parseOptionalBool(r.URL.Query().Get("live")); ok && present && v {
		return true
	}
	return screenshotBodyLive(r)
}

// screenshotBodyLive は screenshot の本文が live 指定かを判定する。
// 後続のハンドラ (idempotent / screenshot) が同じ本文を読めるよう、読んだ本文はそのまま戻す。
// 判定できない本文は false を返すだけで、本来の検証は screenshot() に任せる。
// フィールドは parseScreenshotReqOpts と同じものを受ける (#26 の format/quality/max_width/binary)。
func screenshotBodyLive(r *http.Request) bool {
	if r.Body == nil || r.Body == http.NoBody {
		return false
	}
	const peekMax = 4096
	orig := r.Body
	b, err := io.ReadAll(io.LimitReader(orig, peekMax+1))
	if err != nil || len(b) > peekMax {
		// 読めなかった・大きすぎる本文は通常バケット扱い。読めた分は戻して後続に任せる。
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(b), orig), orig}
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	if len(bytes.TrimSpace(b)) == 0 {
		return false
	}
	var in struct {
		Live     bool   `json:"live"`
		Binary   bool   `json:"binary"`
		Format   string `json:"format"`
		Quality  int    `json:"quality"`
		MaxWidth int    `json:"max_width"`
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF {
		return false
	}
	return in.Live
}

// allowRequestRate は、管理者セッションのライブ画面監視 (screenshot?live=1 または本文 {"live":true}) だけに
// 専用のバケットを割り当て、UI操作の通常バケットを食い潰さないようにする。
// 非管理者 (AIなど) や匿名の要求は従来どおりのキー・制限のまま。
func (h *Hub) allowRequestRate(r *http.Request, s *session, key string) bool {
	if s != nil && s.Kind == "admin" && s.Type == "session" && isLiveScreenshotRequest(r) {
		return h.allowRateWith("live:"+s.ID, h.setting("live_screenshot_rate_per_sec"), h.setting("live_screenshot_burst"))
	}
	return h.allowRate(key)
}
