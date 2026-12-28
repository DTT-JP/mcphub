package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const (
	defaultLiveFormat   = "jpeg"
	defaultLiveQuality  = 70
	defaultLiveMaxWidth = 1280
)

type screenshotReqOpts struct {
	Live     bool
	Binary   bool
	Format   string
	Quality  int
	MaxWidth int
}

type liveFrame struct {
	data        []byte
	mimeType    string
	captureID   string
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
	if v, present, ok := parseOptionalBool(q.Get("live")); ok && present && v {
		opts.Live = true
	}
	if v, present, ok := parseOptionalBool(q.Get("binary")); ok && present && v {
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

func applyScreenshotDefaults(opts *screenshotReqOpts, honorLive bool) {
	if !honorLive {
		return
	}
	if opts.Format == "" {
		opts.Format = defaultLiveFormat
	}
	if opts.Format == "jpeg" && opts.Quality == 0 {
		opts.Quality = defaultLiveQuality
	}
	if opts.MaxWidth == 0 {
		opts.MaxWidth = defaultLiveMaxWidth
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
	return &liveFrame{
		data:        img,
		mimeType:    normalizeImageMime(c.MimeType),
		captureID:   c.CaptureID,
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
	if f.windowTitle != "" {
		hd.Set("X-Mcphub-Window-Title", sanitizeHeaderValue(f.windowTitle))
	}
	if f.app != "" {
		hd.Set("X-Mcphub-App", sanitizeHeaderValue(f.app))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(f.data)
}

func (h *Hub) agentPushLiveFrame(r *http.Request, id string) (int, any, *apiError) {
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
	w, _ := strconv.Atoi(r.Header.Get("X-Mcphub-Width"))
	ht, _ := strconv.Atoi(r.Header.Get("X-Mcphub-Height"))
	f := &liveFrame{
		data:        data,
		mimeType:    normalizeImageMime(r.Header.Get("Content-Type")),
		captureID:   r.Header.Get("X-Mcphub-Capture-Id"),
		width:       w,
		height:      ht,
		windowTitle: r.Header.Get("X-Mcphub-Window-Title"),
		app:         r.Header.Get("X-Mcphub-App"),
	}
	h.deliverLiveFrame(id, f)
	return 204, nil, nil
}
