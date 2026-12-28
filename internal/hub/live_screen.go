package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// ライブ撮影の既定形式。品質と最大幅は config/settings.json の
	// live_screenshot_quality / live_screenshot_max_width から読む (AGENTS.md)。
	defaultLiveFormat = "jpeg"

	// agentLivePattern はエージェントがライブ撮影の生バイナリを push する先。
	agentLivePattern = "/agent/v1/jobs/{id}/live"
)

type screenshotReqOpts struct {
	Live     bool
	Binary   bool
	Format   string
	Quality  int
	MaxWidth int
}

type liveFrame struct {
	data      []byte
	mimeType  string
	captureID string
	// rectX/rectY/rectWidth/rectHeight は元のウィンドウ矩形。width/height はエンコード後の実画像寸法。
	rectX       int
	rectY       int
	rectWidth   int
	rectHeight  int
	width       int
	height      int
	windowTitle string
	app         string
}

type liveResult struct {
	frame *liveFrame
	err   *apiError
}

type liveWaiter struct {
	ch chan liveResult
}

func (h *Hub) registerLiveWaiter(jobID string) <-chan liveResult {
	ch := make(chan liveResult, 1)
	h.liveMu.Lock()
	h.liveWaiters[jobID] = &liveWaiter{ch: ch}
	h.liveMu.Unlock()
	return ch
}

func (h *Hub) unregisterLiveWaiter(jobID string) {
	h.liveMu.Lock()
	delete(h.liveWaiters, jobID)
	h.liveMu.Unlock()
}

// liveWaiterChan は登録済みの待機チャネルを返す (無ければ nil)。
func (h *Hub) liveWaiterChan(jobID string) <-chan liveResult {
	h.liveMu.Lock()
	defer h.liveMu.Unlock()
	if w, ok := h.liveWaiters[jobID]; ok {
		return w.ch
	}
	return nil
}

// jobArgsLive はジョブ引数 JSON の Args["live"] が true かどうかを返す。
func jobArgsLive(raw string) bool {
	var a jobArgs
	if json.Unmarshal([]byte(raw), &a) != nil {
		return false
	}
	v, _ := a.Args["live"].(bool)
	return v
}

func (h *Hub) isLiveJob(jobID string) bool {
	h.liveMu.Lock()
	_, ok := h.liveWaiters[jobID]
	h.liveMu.Unlock()
	return ok
}

func (h *Hub) deliverLiveFrame(jobID string, f *liveFrame) bool {
	h.liveMu.Lock()
	w, ok := h.liveWaiters[jobID]
	if ok {
		delete(h.liveWaiters, jobID)
	}
	h.liveMu.Unlock()
	if !ok {
		return false
	}
	select {
	case w.ch <- liveResult{frame: f}:
	default:
	}
	return true
}

func (h *Hub) deliverLiveError(jobID string, ae *apiError) bool {
	h.liveMu.Lock()
	w, ok := h.liveWaiters[jobID]
	if ok {
		delete(h.liveWaiters, jobID)
	}
	h.liveMu.Unlock()
	if !ok {
		return false
	}
	select {
	case w.ch <- liveResult{err: ae}:
	default:
	}
	return true
}

func acceptsImage(accept string) bool {
	for _, part := range strings.Split(accept, ",") {
		mt := strings.TrimSpace(strings.SplitN(part, ";", 2)[0])
		if strings.HasPrefix(strings.ToLower(mt), "image/") {
			return true
		}
	}
	return false
}

func sanitizeHeaderValue(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func parseScreenshotReqOpts(r *http.Request, body []byte) (screenshotReqOpts, *apiError) {
	var opts screenshotReqOpts
	q := r.URL.Query()
	if v, present, ok := parseOptionalBool(q.Get("live")); !ok {
		return opts, fail(400, "bad_request", "live は true/false/1/0 にしてください")
	} else if present && v {
		opts.Live = true
	}
	if v, present, ok := parseOptionalBool(q.Get("binary")); !ok {
		return opts, fail(400, "bad_request", "binary は true/false/1/0 にしてください")
	} else if present && v {
		opts.Binary = true
	}
	if f := strings.TrimSpace(q.Get("format")); f != "" {
		opts.Format = f
	}
	if raw := strings.TrimSpace(q.Get("quality")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return opts, errBad
		}
		opts.Quality = n
	}
	if raw := strings.TrimSpace(q.Get("max_width")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return opts, errBad
		}
		opts.MaxWidth = n
	}
	if len(bytes.TrimSpace(body)) > 0 {
		var in struct {
			Live     bool   `json:"live"`
			Binary   bool   `json:"binary"`
			Format   string `json:"format"`
			Quality  int    `json:"quality"`
			MaxWidth int    `json:"max_width"`
		}
		d := json.NewDecoder(bytes.NewReader(body))
		d.DisallowUnknownFields()
		if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF {
			return opts, errBad
		}
		if in.Live {
			opts.Live = true
		}
		if in.Binary {
			opts.Binary = true
		}
		if in.Format != "" {
			opts.Format = in.Format
		}
		if in.Quality != 0 {
			opts.Quality = in.Quality
		}
		if in.MaxWidth != 0 {
			opts.MaxWidth = in.MaxWidth
		}
	}
	f := strings.ToLower(strings.TrimSpace(opts.Format))
	if f == "jpg" {
		f = "jpeg"
	}
	if f != "" && f != "png" && f != "jpeg" {
		return opts, fail(400, "bad_request", "format は png または jpeg にしてください")
	}
	if opts.Quality < 0 || opts.Quality > 100 {
		return opts, fail(400, "bad_request", "quality は 1..100 にしてください")
	}
	if opts.MaxWidth != 0 && (opts.MaxWidth < 320 || opts.MaxWidth > 3840) {
		return opts, fail(400, "bad_request", "max_width は 320..3840 にしてください")
	}
	opts.Format = f
	return opts, nil
}

func (h *Hub) applyScreenshotDefaults(opts *screenshotReqOpts, honorLive bool) {
	if !honorLive {
		return
	}
	if opts.Format == "" {
		opts.Format = defaultLiveFormat
	}
	if opts.Format == "jpeg" && opts.Quality == 0 {
		opts.Quality = int(h.setting("live_screenshot_quality"))
	}
	if opts.MaxWidth == 0 {
		opts.MaxWidth = int(h.setting("live_screenshot_max_width"))
	}
}

func screenshotJobArgs(winID string, opts screenshotReqOpts, honorLive bool) map[string]any {
	args := map[string]any{"window_id": winID}
	if honorLive {
		args["live"] = true
	}
	if opts.Format != "" {
		args["format"] = opts.Format
	}
	if opts.Quality > 0 {
		args["quality"] = opts.Quality
	}
	if opts.MaxWidth > 0 {
		args["max_width"] = opts.MaxWidth
	}
	return args
}

func liveFrameFromJSON(raw []byte) (*liveFrame, bool) {
	var c struct {
		CaptureID   string `json:"capture_id"`
		MimeType    string `json:"mime_type"`
		ImageBase64 string `json:"image_base64"`
		Width       int    `json:"width"`
		Height      int    `json:"height"`
		Rect        struct {
			X      int `json:"x"`
			Y      int `json:"y"`
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"rect"`
		WindowTitle string `json:"window_title"`
		App         string `json:"app"`
	}
	if json.Unmarshal(raw, &c) != nil || c.ImageBase64 == "" {
		return nil, false
	}
	img, err := base64.StdEncoding.DecodeString(c.ImageBase64)
	if err != nil {
		return nil, false
	}
	w, ht := c.Width, c.Height
	if w == 0 {
		w = c.Rect.Width
	}
	if ht == 0 {
		ht = c.Rect.Height
	}
	rw, rh := c.Rect.Width, c.Rect.Height
	if rw == 0 {
		rw = w
	}
	if rh == 0 {
		rh = ht
	}
	return &liveFrame{
		data:        img,
		mimeType:    normalizeImageMime(c.MimeType),
		captureID:   c.CaptureID,
		rectX:       c.Rect.X,
		rectY:       c.Rect.Y,
		rectWidth:   rw,
		rectHeight:  rh,
		width:       w,
		height:      ht,
		windowTitle: c.WindowTitle,
		app:         c.App,
	}, true
}

func serveLiveFrame(w http.ResponseWriter, f *liveFrame) {
	mime := normalizeImageMime(f.mimeType)
	hd := w.Header()
	hd.Set("Content-Type", mime)
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("Content-Length", strconv.Itoa(len(f.data)))
	if f.captureID != "" {
		hd.Set("X-Mcphub-Capture-Id", sanitizeHeaderValue(f.captureID))
	}
	if f.width > 0 {
		hd.Set("X-Mcphub-Width", strconv.Itoa(f.width))
	}
	if f.height > 0 {
		hd.Set("X-Mcphub-Height", strconv.Itoa(f.height))
	}
	// 元のウィンドウ矩形 (画像の縮小率とは別。座標復元に使う)
	hd.Set("X-Mcphub-Rect-X", strconv.Itoa(f.rectX))
	hd.Set("X-Mcphub-Rect-Y", strconv.Itoa(f.rectY))
	if f.rectWidth > 0 {
		hd.Set("X-Mcphub-Rect-Width", strconv.Itoa(f.rectWidth))
	}
	if f.rectHeight > 0 {
		hd.Set("X-Mcphub-Rect-Height", strconv.Itoa(f.rectHeight))
	}
	if f.windowTitle != "" {
		hd.Set("X-Mcphub-Window-Title", sanitizeHeaderValue(f.windowTitle))
	}
	if f.app != "" {
		hd.Set("X-Mcphub-App", sanitizeHeaderValue(f.app))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(f.data)
}

// agentPushLiveFrame はエージェントが撮ったライブフレーム (生バイナリ) を受け取り、
// 待機中の runLiveScreenshot に渡す。job_output には一切保存しない。
func (h *Hub) agentPushLiveFrame(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var kind, state, argsRaw string
	if h.db.QueryRow(`SELECT kind,state,coalesce(args,'') FROM jobs WHERE id=? AND device_id=?`, id, s.ID).
		Scan(&kind, &state, &argsRaw) != nil {
		return 0, nil, errNotFound
	}
	if kind != "screenshot" || !jobArgsLive(argsRaw) {
		return 0, nil, fail(409, "conflict", "ライブ撮影のジョブではありません")
	}
	if state != "running" {
		return 0, nil, fail(409, "conflict", "実行中ではありません")
	}
	limit := h.setting("screenshot_max_bytes")
	if limit <= 0 {
		limit = 20 << 20
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return 0, nil, errBad
	}
	if int64(len(data)) > limit {
		return 0, nil, fail(413, "too_large", "撮影画像が大きすぎます")
	}
	if len(data) == 0 {
		return 0, nil, errBad
	}
	w, _ := strconv.Atoi(r.Header.Get("X-Mcphub-Width"))
	ht, _ := strconv.Atoi(r.Header.Get("X-Mcphub-Height"))
	x, _ := strconv.Atoi(r.Header.Get("X-Mcphub-Rect-X"))
	y, _ := strconv.Atoi(r.Header.Get("X-Mcphub-Rect-Y"))
	rw, _ := strconv.Atoi(r.Header.Get("X-Mcphub-Rect-Width"))
	rh, _ := strconv.Atoi(r.Header.Get("X-Mcphub-Rect-Height"))
	if rw <= 0 {
		rw = w
	}
	if rh <= 0 {
		rh = ht
	}
	f := &liveFrame{
		data:        data,
		mimeType:    normalizeImageMime(r.Header.Get("Content-Type")),
		captureID:   r.Header.Get("X-Mcphub-Capture-Id"),
		rectX:       x,
		rectY:       y,
		rectWidth:   rw,
		rectHeight:  rh,
		width:       w,
		height:      ht,
		windowTitle: r.Header.Get("X-Mcphub-Window-Title"),
		app:         r.Header.Get("X-Mcphub-App"),
	}
	if !h.deliverLiveFrame(id, f) {
		return 0, nil, fail(409, "conflict", "待機中のライブ撮影がありません")
	}
	return 204, nil, nil
}

// liveFrameResponse はライブ撮影の応答を返す。binary:true または Accept: image/* なら
// 生バイナリ (*liveFrame は wrap が serveLiveFrame で書く)、そうでなければ従来互換の JSON。
func liveFrameResponse(r *http.Request, f *liveFrame, opts screenshotReqOpts) (int, any, *apiError) {
	if opts.Binary || acceptsImage(r.Header.Get("Accept")) {
		return 200, f, nil
	}
	return 200, map[string]any{
		"capture_id":   f.captureID,
		"mime_type":    f.mimeType,
		"image_base64": base64.StdEncoding.EncodeToString(f.data),
		"rect": map[string]any{
			"x": f.rectX, "y": f.rectY, "width": f.rectWidth, "height": f.rectHeight,
		},
		"width":        f.width,
		"height":       f.height,
		"window_title": f.windowTitle,
		"app":          f.app,
	}, nil
}

// runLiveScreenshot はライブ撮影 (管理者セッションのみ) を実行する。
// quiet ジョブを投入し、エージェントが生バイナリを /agent/v1/jobs/{id}/live へ push するのを待つ。
// 旧エージェント (push せず JSON を返す) の場合は、ジョブ出力の JSON をライブフレームとして扱う。
// job_output への保存と publishJobEvent は行わない。
func (h *Hub) runLiveScreenshot(r *http.Request, s *session, device, winID string, opts screenshotReqOpts) (int, any, *apiError) {
	wait := h.setting("agent_request_timeout_sec")
	args := screenshotJobArgs(winID, opts, true)
	id, _, _, e := h.submitOpts(s, device, "screenshot", "ウィンドウの撮影 (ライブ)", "", args, wait, true,
		Access{Permission: "screen.view", DeviceID: device})
	if e != nil {
		return 0, nil, e
	}
	ch := h.liveWaiterChan(id)
	if ch == nil {
		h.registerLiveWaiter(id)
		ch = h.liveWaiterChan(id)
	}
	defer h.unregisterLiveWaiter(id)
	timer := time.NewTimer(time.Duration(wait) * time.Second)
	defer timer.Stop()
	for {
		changed := h.wait()
		select {
		case res := <-ch:
			if res.err != nil {
				return 0, nil, res.err
			}
			if res.frame == nil {
				return 0, nil, fail(502, "agent_error", "PCの応答が不正です")
			}
			return liveFrameResponse(r, res.frame, opts)
		case <-changed:
			var st string
			if h.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, id).Scan(&st) != nil {
				return 0, nil, errInternal
			}
			switch st {
			case "succeeded":
				// 旧エージェント: push の代わりに job_output の JSON を返す
				out := h.output(id, "stdout")
				h.db.Exec(`DELETE FROM job_output WHERE job_id=?`, id)
				if f, ok := liveFrameFromJSON(out); ok {
					return liveFrameResponse(r, f, opts)
				}
				// 新エージェントはフレームを push 済みで "{}" だけ返す。取りこぼしは次の要求で再取得する
				return 0, nil, fail(502, "agent_error", "PCの応答が不正です")
			case "failed", "cancelled", "unknown":
				return 0, nil, agentError(h.output(id, "stderr"), st)
			}
		case <-timer.C:
			// 待ち時間切れで待機を降ろすので、ジョブを中止して宙ぶらりんにしない (Codex P2)
			h.cancelLiveJob(id, s.ID)
			return 202, map[string]any{"job_id": id, "state": "cancelled"}, nil
		case <-r.Context().Done():
			h.cancelLiveJob(id, s.ID)
			return 202, map[string]any{"job_id": id, "state": "cancelled"}, nil
		}
	}
}

// cancelLiveJob は応答待ちが切れたライブ撮影ジョブを中止する。
func (h *Hub) cancelLiveJob(id, requester string) {
	res, err := h.db.Exec(`UPDATE jobs SET state='cancelled',updated_at=? WHERE id=? AND state IN('queued','running')`, h.now().Unix(), id)
	if err == nil {
		if n, _ := res.RowsAffected(); n == 1 {
			h.emit(resJobsPfx+id, requester)
		}
	}
	h.signal()
}
