package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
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
	// FPS は連続ライブ配信で要求するフレームレート (0 = 未指定 → 設定の既定)。
	FPS int
}

// 連続ライブ配信 (v0.3.0-Suzume.6) の定数。
const (
	// liveDefaultFPS は fps 未指定時の既定値。上限は 60 fps (v0.3.0-Suzume.7)。
	liveDefaultFPS = 5
	liveMinFPS     = 1
	liveMaxFPS     = 60
	// liveJobStreamSec は 1 つの連続ライブジョブが配信する秒数 (フレーム上限は fps×これ)。
	// 上限で正常終了したら、視聴中のリクエストが次の連続ジョブを自動で張り直す。
	// 300 秒にして張り直しのヒッチを減らす (v0.3.0-Suzume.7)。
	liveJobStreamSec = 300
	// liveJobTimeoutSlackSec はジョブのタイムアウト = 配信秒数 + 余裕。
	liveJobTimeoutSlackSec = 20
	// liveSessionIdleTimeout は視聴リクエストが来なくなったセッションを畳むまで。
	liveSessionIdleTimeout = 5 * time.Second
	// liveNextFrameWait は既存セッションで次のフレームを待つ上限。
	liveNextFrameWait = 3 * time.Second
	// liveHighFPSThreshold 以上の fps では、品質未指定のときの既定 JPEG 品質を
	// liveHighFPSDefaultQuality まで下げて 1 フレームのエンコード時間を抑える。
	liveHighFPSThreshold      = 30
	liveHighFPSDefaultQuality = 55
)

// clampLiveFPS は fps を liveMinFPS..liveMaxFPS (1..60) に収める。
func clampLiveFPS(fps int) int {
	if fps < liveMinFPS {
		return liveMinFPS
	}
	if fps > liveMaxFPS {
		return liveMaxFPS
	}
	return fps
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

// liveSession is one continuous live-viewing session: a single SNP job that
// streams frames at the requested fps while the viewer keeps polling.
//
// 視聴者は従来どおり「1 リクエスト = 1 フレーム (最新)」を POST .../screenshot
// (live:true) で取得する。Hub はセッションの最新フレームだけを 1 スロットで持ち
// (古いフレームは溜めずに上書き = 最新フレーム優先のバックプレッシャ)、次の
// リクエストには未配信の最新フレームをすぐ返す。ジョブがフレーム上限や
// タイムアウトで終わっても、待っているリクエストが同じセッションのまま次の
// 連続ジョブを投入し直すので、視聴は途中で切れない。
type liveSession struct {
	key      string
	device   string
	windowID string
	opts     screenshotReqOpts
	jobID    string

	latest       *liveFrame // 最新フレーム (1 スロットのみ)
	seq          uint64     // 受信フレーム数 (セッション内で単調増加)
	deliveredSeq uint64     // 最後に視聴者へ返した seq
	jobStartSeq  uint64     // 現在のジョブを投入した時点の seq
	lastFrameAt  time.Time
	lastReqAt    time.Time
	waiters      map[chan struct{}]struct{}
	jobDone      bool // 現在のジョブが終端に達した (張り直し待ち)
	reissuing    bool // 別リクエストが張り直しを実行中
	err          *apiError
	closed       bool
}

// liveSessionKey builds the reuse key for one (device, window, options) combo.
func liveSessionKey(device, winID string, opts screenshotReqOpts) string {
	return fmt.Sprintf("%s|%s|%s|%d|%d|%d", device, winID, opts.Format, opts.Quality, opts.MaxWidth, opts.FPS)
}

// registerLiveSession binds a freshly submitted live job to its session before
// the dispatch signal is raised (so the first frame cannot be lost).
func (h *Hub) registerLiveSession(jobID string, sess *liveSession) {
	h.liveMu.Lock()
	if sess.waiters == nil {
		sess.waiters = map[chan struct{}]struct{}{}
	}
	sess.jobID = jobID
	h.liveWaiters[jobID] = sess
	if sess.key != "" {
		h.liveByKey[sess.key] = sess
	}
	h.liveMu.Unlock()
}

// liveNotifyLocked wakes every waiting request. Caller holds h.liveMu.
func (h *Hub) liveNotifyLocked(sess *liveSession) {
	for ch := range sess.waiters {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// liveRemoveLocked unlinks sess from both session maps and wakes its waiters.
// Returns the job ID to cancel ("" when the session was already closed).
// Caller holds h.liveMu.
func (h *Hub) liveRemoveLocked(sess *liveSession) string {
	if sess == nil || sess.closed {
		return ""
	}
	sess.closed = true
	if h.liveWaiters[sess.jobID] == sess {
		delete(h.liveWaiters, sess.jobID)
	}
	if h.liveByKey[sess.key] == sess {
		delete(h.liveByKey, sess.key)
	}
	h.liveNotifyLocked(sess)
	return sess.jobID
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

// deliverLiveFrame stores f as the session's latest frame (old frames are
// overwritten, never queued) and wakes any waiting request. Returns false when
// no live session is bound to jobID.
func (h *Hub) deliverLiveFrame(jobID string, f *liveFrame) bool {
	h.liveMu.Lock()
	sess, ok := h.liveWaiters[jobID]
	if !ok || sess.closed {
		h.liveMu.Unlock()
		return false
	}
	sess.latest = f
	sess.seq++
	sess.lastFrameAt = h.now()
	h.liveNotifyLocked(sess)
	h.liveMu.Unlock()
	return true
}

// deliverLiveError marks the job as finished with an error. timeout/cancelled
// are re-issued transparently (the viewer should not die when a continuous job
// hits its time limit); real failures (permission denied, capture failed, ...)
// are surfaced to the viewer.
func (h *Hub) deliverLiveError(jobID string, ae *apiError) bool {
	h.liveMu.Lock()
	sess, ok := h.liveWaiters[jobID]
	if !ok || sess.closed {
		h.liveMu.Unlock()
		return false
	}
	sess.jobDone = true
	if ae != nil && ae.Code != "timeout" && ae.Code != "cancelled" {
		sess.err = ae
	}
	h.liveNotifyLocked(sess)
	h.liveMu.Unlock()
	return true
}

// liveJobDone marks the job bound to jobID as cleanly finished (max_frames /
// succeeded). A waiting request will transparently start the next job.
func (h *Hub) liveJobDone(jobID string) {
	h.liveMu.Lock()
	if sess, ok := h.liveWaiters[jobID]; ok && !sess.closed {
		sess.jobDone = true
		h.liveNotifyLocked(sess)
	}
	h.liveMu.Unlock()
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
	if raw := strings.TrimSpace(q.Get("fps")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return opts, errBad
		}
		opts.FPS = n
	}
	if len(bytes.TrimSpace(body)) > 0 {
		var in struct {
			Live     bool   `json:"live"`
			Binary   bool   `json:"binary"`
			Format   string `json:"format"`
			Quality  int    `json:"quality"`
			MaxWidth int    `json:"max_width"`
			FPS      int    `json:"fps"`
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
		if in.FPS != 0 {
			opts.FPS = in.FPS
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
	if opts.FPS != 0 && (opts.FPS < liveMinFPS || opts.FPS > liveMaxFPS) {
		return opts, fail(400, "bad_request", "fps は 1..60 にしてください")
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
	// 要求された fps が無ければ設定の既定 (live_screenshot_fps, 既定 5) を使い、
	// どちらでも上限 60 fps にクランプする。
	if opts.FPS <= 0 {
		opts.FPS = int(h.setting("live_screenshot_fps"))
	}
	opts.FPS = clampLiveFPS(opts.FPS)
	if opts.Format == "jpeg" && opts.Quality == 0 {
		q := int(h.setting("live_screenshot_quality"))
		// 高 fps (30 以上) で品質未指定なら、1 フレームのエンコード時間を抑えるため
		// 既定品質を下げる。視聴者が品質を明示した場合は尊重する。
		if opts.FPS >= liveHighFPSThreshold && q > liveHighFPSDefaultQuality {
			q = liveHighFPSDefaultQuality
		}
		opts.Quality = q
	}
	if opts.MaxWidth == 0 {
		opts.MaxWidth = int(h.setting("live_screenshot_max_width"))
	}
}

func screenshotJobArgs(winID string, opts screenshotReqOpts, honorLive bool) map[string]any {
	args := map[string]any{"window_id": winID}
	if honorLive {
		args["live"] = true
		if opts.FPS > 0 {
			args["fps"] = opts.FPS
		}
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
//
// 視聴セッション中は 1 つの SNP ジョブが要求 fps で連続フレームを push し、
// Hub はその最新フレームを 1 スロットだけ持つ (古いフレームは溜めずに上書き)。
// 各 HTTP リクエストは「まだ視聴者に返していない最新フレーム」があればすぐ
// 返し、無ければ次のフレームが届くまで待つ。ジョブが max_frames やタイムアウトで
// 終わったら、待っているリクエストが同じセッションのまま次の連続ジョブを
// 自動で投入する (視聴は途中で切れない)。
// 視聴が止まったセッションは liveSweepIdle (5 秒) がジョブごと畳む。
// 旧エージェント (push せず JSON を返す) は従来どおり job_output の JSON を
// 1 フレームとして扱う。job_output への保存と publishJobEvent は行わない。
func (h *Hub) runLiveScreenshot(r *http.Request, s *session, device, winID string, opts screenshotReqOpts) (int, any, *apiError) {
	wait := h.setting("agent_request_timeout_sec")
	key := liveSessionKey(device, winID, opts)

	sess, fresh, e := h.liveAcquireSession(s, device, winID, opts, key)
	if e != nil {
		return 0, nil, e
	}

	ch := make(chan struct{}, 1)
	defer func() {
		h.liveMu.Lock()
		delete(sess.waiters, ch)
		if !sess.closed {
			sess.lastReqAt = h.now()
		}
		h.liveMu.Unlock()
	}()

	deadline := time.Now().Add(time.Duration(wait) * time.Second)
	if !fresh {
		deadline = time.Now().Add(liveNextFrameWait)
	}

	for {
		h.liveMu.Lock()
		if sess.closed {
			h.liveMu.Unlock()
			// 別リクエストのターゲット切替などで畳まれた: 取り直して続ける。
			sess2, fresh2, e2 := h.liveAcquireSession(s, device, winID, opts, key)
			if e2 != nil {
				return 0, nil, e2
			}
			sess = sess2
			fresh = fresh2
			h.liveMu.Lock()
			if sess.closed {
				h.liveMu.Unlock()
				continue
			}
			if sess.waiters == nil {
				sess.waiters = map[chan struct{}]struct{}{}
			}
			sess.waiters[ch] = struct{}{}
			h.liveMu.Unlock()
			deadline = time.Now().Add(time.Duration(wait) * time.Second)
			if !fresh {
				deadline = time.Now().Add(liveNextFrameWait)
			}
			continue
		}
		if sess.waiters == nil {
			sess.waiters = map[chan struct{}]struct{}{}
		}
		sess.waiters[ch] = struct{}{}
		sess.lastReqAt = h.now()

		// 未配信の最新フレームがあれば即座に返す (最新フレーム優先)。
		if sess.seq > sess.deliveredSeq && sess.latest != nil {
			f := sess.latest
			sess.deliveredSeq = sess.seq
			h.liveMu.Unlock()
			return liveFrameResponse(r, f, opts)
		}
		if sess.err != nil {
			err := sess.err
			h.liveMu.Unlock()
			return 0, nil, err
		}
		reissue := false
		if sess.jobDone && !sess.reissuing {
			sess.reissuing = true
			reissue = true
		}
		jobID := sess.jobID
		h.liveMu.Unlock()

		if reissue {
			rerr := h.liveResubmit(s, sess, device, winID, opts)
			h.liveMu.Lock()
			sess.reissuing = false
			if rerr != nil {
				sess.err = rerr
			}
			h.liveNotifyLocked(sess)
			h.liveMu.Unlock()
			if rerr != nil {
				return 0, nil, rerr
			}
			// 次の連続ジョブが始まったので、次のフレームを待つ猶予を確保する。
			if nd := time.Now().Add(liveNextFrameWait); nd.After(deadline) {
				deadline = nd
			}
			continue
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return h.liveExpire(sess, fresh, jobID, s)
		}
		timer := time.NewTimer(remaining)
		changed := h.wait()
		select {
		case <-ch:
			timer.Stop()
		case <-changed:
			timer.Stop()
			// 旧エージェント (JSON 出力) が jobs.state を直接終端にした場合を拾う。
			h.liveSyncLegacyJob(sess)
		case <-timer.C:
			return h.liveExpire(sess, fresh, jobID, s)
		case <-r.Context().Done():
			timer.Stop()
			// 接続が切れた: セッションは役目を終える。視聴者が他にいなければ
			// liveSweepIdle が数秒でジョブごと畳む。
			return 202, map[string]any{"job_id": jobID, "state": "cancelled"}, nil
		}
	}
}

// liveAcquireSession returns the live session that should serve this request:
// the active session for the same target/options (fresh=false), or a new
// continuous live job (fresh=true). 同じ端末の別キー (ウィンドウ切替・設定変更) や
// 終了済み・エラー済みのセッションは畳んでジョブを止めてから作り直す。
func (h *Hub) liveAcquireSession(s *session, device, winID string, opts screenshotReqOpts, key string) (*liveSession, bool, *apiError) {
	now := h.now()
	var cancelIDs []string
	h.liveMu.Lock()
	if cur := h.liveByKey[key]; cur != nil && !cur.closed && !cur.jobDone && cur.err == nil {
		cur.lastReqAt = now
		h.liveMu.Unlock()
		return cur, false, nil
	}
	for k, sess := range h.liveByKey {
		if sess == nil || sess.closed {
			delete(h.liveByKey, k)
			continue
		}
		if k == key || sess.device == device {
			if id := h.liveRemoveLocked(sess); id != "" {
				cancelIDs = append(cancelIDs, id)
			}
		}
	}
	h.liveMu.Unlock()
	for _, id := range cancelIDs {
		h.cancelLiveJob(id, s.ID)
	}
	sess := &liveSession{key: key, device: device, windowID: winID, opts: opts, lastReqAt: now,
		waiters: map[chan struct{}]struct{}{}}
	args := screenshotJobArgs(winID, opts, true)
	timeout := int64(liveJobStreamSec + liveJobTimeoutSlackSec)
	if _, _, _, e := h.submitOpts(s, device, "screenshot", "ウィンドウの撮影 (ライブ)", "", args, timeout, true, sess,
		Access{Permission: "screen.view", DeviceID: device}); e != nil {
		return nil, false, e
	}
	return sess, true, nil
}

// liveResubmit transparently starts the next continuous live job for an
// existing session (the previous job ended by max_frames / job timeout).
func (h *Hub) liveResubmit(s *session, sess *liveSession, device, winID string, opts screenshotReqOpts) *apiError {
	args := screenshotJobArgs(winID, opts, true)
	timeout := int64(liveJobStreamSec + liveJobTimeoutSlackSec)
	id, _, _, e := h.submitOpts(s, device, "screenshot", "ウィンドウの撮影 (ライブ)", "", args, timeout, true, sess,
		Access{Permission: "screen.view", DeviceID: device})
	if e != nil {
		return e
	}
	h.liveMu.Lock()
	// registerLiveSession が新しい jobID に紐付けたので、古い jobID の紐付けを外す。
	for k, v := range h.liveWaiters {
		if v == sess && k != id {
			delete(h.liveWaiters, k)
		}
	}
	sess.jobDone = false
	sess.err = nil
	sess.jobStartSeq = sess.seq
	h.liveMu.Unlock()
	return nil
}

// liveSyncLegacyJob picks up a terminal state written directly by the legacy
// (non-SNP, output-JSON) agent path: jobs.state=succeeded with the frame JSON
// in job_output. (The SNP path notifies via deliverLiveFrame / deliverLiveError
// / liveJobDone instead.)
func (h *Hub) liveSyncLegacyJob(sess *liveSession) {
	h.liveMu.Lock()
	if sess.closed {
		h.liveMu.Unlock()
		return
	}
	jobID := sess.jobID
	startSeq := sess.jobStartSeq
	h.liveMu.Unlock()
	if jobID == "" {
		return
	}
	var st string
	if h.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, jobID).Scan(&st) != nil {
		return
	}
	if st == "running" || st == "queued" {
		return
	}
	var out, stderr []byte
	if st == "succeeded" {
		out = h.output(jobID, "stdout")
		h.db.Exec(`DELETE FROM job_output WHERE job_id=?`, jobID)
	} else {
		stderr = h.output(jobID, "stderr")
	}
	h.liveMu.Lock()
	if sess.closed || sess.jobID != jobID {
		h.liveMu.Unlock()
		return
	}
	switch st {
	case "succeeded":
		if f, ok := liveFrameFromJSON(out); ok && sess.seq == startSeq {
			sess.latest = f
			sess.seq++
			sess.lastFrameAt = h.now()
		}
		sess.jobDone = true
	default:
		sess.jobDone = true
		ae := agentError(stderr, st)
		if st == "failed" && ae != nil && ae.Code != "timeout" && ae.Code != "cancelled" {
			sess.err = ae
		}
	}
	h.liveNotifyLocked(sess)
	h.liveMu.Unlock()
}

// liveExpire handles a request that ran out of time: the session and its job
// are torn down. 新規セッションで最初のフレームが一度も届いていなければ従来
// どおり 202 {job_id, state:"cancelled"} を返し、視聴中のセッションで次の
// フレームが届かないときは 504 timeout を返す。
func (h *Hub) liveExpire(sess *liveSession, fresh bool, jobID string, s *session) (int, any, *apiError) {
	h.liveMu.Lock()
	delivered := sess.deliveredSeq
	if id := h.liveRemoveLocked(sess); id != "" {
		jobID = id
	}
	h.liveMu.Unlock()
	if jobID != "" {
		h.cancelLiveJob(jobID, s.ID)
	}
	if fresh && delivered == 0 {
		return 202, map[string]any{"job_id": jobID, "state": "cancelled"}, nil
	}
	return 0, nil, fail(504, "timeout", "ライブ画面の次のフレームが届きませんでした")
}

// liveSweepIdle tears down live sessions whose viewer stopped polling
// (disconnect, closed tab, ...). A session with a request currently waiting
// (waiters non-empty) is never idle. Called from sweepJobs on every Node poll
// and job submit.
func (h *Hub) liveSweepIdle() {
	now := h.now()
	h.liveMu.Lock()
	var cancel []string
	for _, sess := range h.liveByKey {
		if sess == nil || sess.closed || len(sess.waiters) > 0 {
			continue
		}
		if now.Sub(sess.lastReqAt) > liveSessionIdleTimeout {
			if id := h.liveRemoveLocked(sess); id != "" {
				cancel = append(cancel, id)
			}
		}
	}
	h.liveMu.Unlock()
	for _, id := range cancel {
		h.cancelLiveJob(id, "")
	}
}

// cancelLiveJob はライブ撮影ジョブを中止する。旧 jobs 行を cancelled にし、
// SNP ジョブ (leased/running) には cancel=1 を立てる。Node は次のポーリングの
// cancel リストで受け取り、連続配信を止めて 410 で抜ける。
func (h *Hub) cancelLiveJob(id, requester string) {
	if id == "" {
		return
	}
	now := h.now().Unix()
	res, err := h.db.Exec(`UPDATE jobs SET cancel=1,state='cancelled',updated_at=? WHERE id=? AND state IN('queued','running')`, now, id)
	if err == nil {
		if n, _ := res.RowsAffected(); n == 1 {
			if requester == "" {
				_ = h.db.QueryRow(`SELECT requester_id FROM jobs WHERE id=?`, id).Scan(&requester)
			}
			h.emit(resJobsPfx+id, requester)
		}
	}
	_, _ = h.db.Exec(`UPDATE snp_jobs SET cancel=1,updated_at=? WHERE id=? AND state IN('leased','running') AND cancel<>2`, now, id)
	h.signal()
}
