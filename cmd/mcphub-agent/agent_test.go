package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- 偽の Hub ----

type fakeHub struct {
	srv *httptest.Server

	mu          sync.Mutex
	heartbeats  []heartbeatBody
	hbResp      heartbeatResp
	events      chan map[string]any
	jobs        chan *pollResp
	uploads     map[string][]byte
	liveUploads map[string]liveUploadRec
	downloads   map[string][]byte
	downloadsN  int
	token       string

	pairID, pairCode, pairSecret string
	pairPolls                    int
	pairApproveAfter             int
}

type eventRec struct {
	job string
	ev  map[string]any
}

type liveUploadRec struct {
	body        []byte
	contentType string
	captureID   string
	width       string
	height      string
	rectX       string
	rectY       string
	rectW       string
	rectH       string
	title       string
	app         string
}

func newFakeHub(t *testing.T) *fakeHub {
	h := &fakeHub{events: make(chan map[string]any, 128), jobs: make(chan *pollResp, 16),
		uploads: map[string][]byte{}, liveUploads: map[string]liveUploadRec{},
		downloads: map[string][]byte{}, token: "tok-secret-123",
		pairID: "pair1", pairCode: "ABCD2345", pairSecret: "poll-secret"}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/v1/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		var hb heartbeatBody
		json.NewDecoder(r.Body).Decode(&hb)
		h.mu.Lock()
		h.heartbeats = append(h.heartbeats, hb)
		resp := h.hbResp
		h.mu.Unlock()
		if resp.Settings == nil {
			resp.Settings = map[string]int64{}
		}
		json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("GET /agent/v1/poll", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+h.token && r.Header.Get("Authorization") != "" {
			// pairing の client は token 空なので Authorization なし
		}
		select {
		case p := <-h.jobs:
			json.NewEncoder(w).Encode(p)
		case <-time.After(30 * time.Millisecond):
			w.WriteHeader(204)
		}
	})
	mux.HandleFunc("POST /agent/v1/jobs/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		var ev map[string]any
		json.NewDecoder(r.Body).Decode(&ev)
		ev["_job"] = r.PathValue("id")
		h.events <- ev
		w.WriteHeader(204)
	})
	mux.HandleFunc("PUT /agent/v1/jobs/{id}/content", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.uploads[r.PathValue("id")] = b
		h.mu.Unlock()
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST /agent/v1/jobs/{id}/live", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.liveUploads[r.PathValue("id")] = liveUploadRec{
			body: b, contentType: r.Header.Get("Content-Type"), captureID: r.Header.Get("X-Mcphub-Capture-Id"),
			width: r.Header.Get("X-Mcphub-Width"), height: r.Header.Get("X-Mcphub-Height"),
			rectX: r.Header.Get("X-Mcphub-Rect-X"), rectY: r.Header.Get("X-Mcphub-Rect-Y"),
			rectW: r.Header.Get("X-Mcphub-Rect-Width"), rectH: r.Header.Get("X-Mcphub-Rect-Height"),
			title: r.Header.Get("X-Mcphub-Window-Title"), app: r.Header.Get("X-Mcphub-App"),
		}
		h.mu.Unlock()
		w.WriteHeader(204)
	})
	mux.HandleFunc("GET /agent/v1/jobs/{id}/content", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.downloadsN++
		b, ok := h.downloads[r.PathValue("id")]
		h.mu.Unlock()
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Write(b)
	})
	mux.HandleFunc("POST /api/v1/pairing", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Name, Kind string }
		json.NewDecoder(r.Body).Decode(&in)
		if in.Kind != "device" || in.Name == "" {
			w.WriteHeader(400)
			return
		}
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]string{"id": h.pairID, "code": h.pairCode, "poll_secret": h.pairSecret})
	})
	mux.HandleFunc("GET /api/v1/pairing/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Poll-Secret") != h.pairSecret || r.PathValue("id") != h.pairID {
			w.WriteHeader(404)
			return
		}
		h.mu.Lock()
		h.pairPolls++
		n := h.pairPolls
		h.mu.Unlock()
		if n <= h.pairApproveAfter {
			json.NewEncoder(w).Encode(map[string]string{"status": "pending"})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"status": "approved", "token": h.token})
	})
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h
}

func (h *fakeHub) push(jobs ...job) {
	h.jobs <- &pollResp{Jobs: jobs}
}

func (h *fakeHub) cancel(ids ...string) {
	h.jobs <- &pollResp{Cancel: ids}
}

func (h *fakeHub) waitEvent(t *testing.T, jobID string, timeout time.Duration, pred func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-h.events:
			if ev["_job"] == jobID && pred(ev) {
				return ev
			}
		case <-deadline:
			t.Fatalf("イベントが届かない: job=%s", jobID)
		}
	}
}

func evData(ev map[string]any) []byte {
	s, _ := ev["data"].(string)
	b, _ := base64.StdEncoding.DecodeString(s)
	return b
}

// ---- 偽のバックエンド ----

type fakeBackend struct {
	mu              sync.Mutex
	wins            []Window
	rects           map[string]Rect
	captureImg      []byte
	captureErr      error
	captureMode     string
	captureFallback string
	captureLog      []string
	captureOpts     []CaptureOpts
	obscured        bool
	secure          bool
	inputs          []InputOp
	states          []WindowStateOp
	cmd             func(ctx context.Context, req CommandReq, emit func(string, []byte)) (int, error)
}

func (f *fakeBackend) Windows() ([]Window, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wins, nil
}

func (f *fakeBackend) WindowRect(id string) (Rect, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rects[id]
	return r, ok
}

func (f *fakeBackend) WindowMeta(id string) (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.wins {
		if w.WindowID == id {
			return w.Title, w.Process
		}
	}
	return "", ""
}

func (f *fakeBackend) Capture(id string, maxBytes int64, opts CaptureOpts) (CaptureFrame, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.captureLog = append(f.captureLog, id)
	f.captureOpts = append(f.captureOpts, opts)
	if f.captureErr != nil {
		return CaptureFrame{}, f.captureErr
	}
	r, ok := f.rects[id]
	if !ok {
		return CaptureFrame{}, jobErr("not_found", "ウィンドウがありません")
	}
	return CaptureFrame{Image: f.captureImg, MimeType: "image/png", Rect: r, Mode: f.captureMode, FallbackReason: f.captureFallback}, nil
}

func (f *fakeBackend) Input(op InputOp, rect Rect) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inputs = append(f.inputs, op)
	return nil
}

func (f *fakeBackend) WindowState(op WindowStateOp) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states = append(f.states, op)
	return nil
}

func (f *fakeBackend) Obscured(string, Point) bool { return f.obscured }
func (f *fakeBackend) SecureDesktop() bool         { return f.secure }
func (f *fakeBackend) Command(ctx context.Context, req CommandReq, emit func(string, []byte)) (int, error) {
	if f.cmd == nil {
		return 0, nil
	}
	return f.cmd(ctx, req, emit)
}

func newTestAgent(t *testing.T, h *fakeHub, be Backend) *Agent {
	t.Helper()
	c := newClient(h.srv.URL, h.token)
	a := newAgent(c, be, nil)
	return a
}

// ---- テスト ----

func TestAgentRunJobsAndCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux のテスト用ルートを使うため")
	}
	clearTestRoots()
	root := t.TempDir()
	setTestRoot('C', root)
	t.Cleanup(clearTestRoots)
	os.MkdirAll(filepath.Join(root, "work"), 0o755)
	os.WriteFile(filepath.Join(root, "work", "hello.txt"), []byte("hello agent"), 0o644)

	h := newFakeHub(t)
	be := &fakeBackend{cmd: func(ctx context.Context, req CommandReq, emit func(string, []byte)) (int, error) {
		if strings.Contains(req.Command, "block") {
			<-ctx.Done()
			return -1, ctx.Err()
		}
		if strings.Contains(req.Command, "fail") {
			emit("stdout", []byte("partial out\n"))
			emit("stderr", []byte("bad thing\n"))
			return 3, nil
		}
		emit("stdout", []byte("ok\n"))
		return 0, nil
	}}
	a := newTestAgent(t, h, be)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Run が止まらない")
		}
	}()

	// file_read
	h.push(job{ID: "j1", Kind: "file_read", Args: map[string]any{"path": "C:/work/hello.txt", "max_bytes": 1024.0}})
	ev := h.waitEvent(t, "j1", 3*time.Second, func(ev map[string]any) bool { return ev["state"] == "succeeded" })
	if ev["seq"].(float64) != 1 {
		t.Fatalf("seq は1から: %v", ev["seq"])
	}
	var rd readResult
	json.Unmarshal(evData(ev), &rd)
	if rd.Type != "file" || rd.Size != 11 || rd.SHA256 != hexSum([]byte("hello agent")) {
		t.Fatal(rd)
	}
	if d, _ := base64.StdEncoding.DecodeString(rd.DataBase64); string(d) != "hello agent" {
		t.Fatal(rd.DataBase64)
	}

	// file_write と file_delete
	h.push(job{ID: "j2", Kind: "file_write", Args: map[string]any{"path": "C:/work/new.txt", "data": b64([]byte("written")), "if_match": ""}})
	ev = h.waitEvent(t, "j2", 3*time.Second, func(ev map[string]any) bool { return ev["state"] == "succeeded" })
	var wr struct {
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	}
	json.Unmarshal(evData(ev), &wr)
	if wr.Size != 7 || wr.SHA256 != hexSum([]byte("written")) {
		t.Fatal(wr)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "work", "new.txt")); string(b) != "written" {
		t.Fatal("書けていない")
	}

	// 失敗するコマンド: stdout/stderr を流してから exit_code 3 で failed
	h.push(job{ID: "j3", Kind: "command", Args: map[string]any{"command": "fail", "elevated": false}})
	sawOut, sawErr := false, false
	final := h.waitEvent(t, "j3", 3*time.Second, func(ev map[string]any) bool {
		if ev["stream"] == "stdout" && string(evData(ev)) == "partial out\n" {
			sawOut = true
		}
		if ev["stream"] == "stderr" && string(evData(ev)) == "bad thing\n" {
			sawErr = true
		}
		return ev["state"] == "failed"
	})
	if !sawOut || !sawErr || final["exit_code"].(float64) != 3 {
		t.Fatalf("出力が届いていない out=%v err=%v final=%v", sawOut, sawErr, final)
	}

	// 実行中にキャンセル → cancelled
	h.push(job{ID: "j4", Kind: "command", Args: map[string]any{"command": "block"}})
	time.Sleep(150 * time.Millisecond)
	h.cancel("j4")
	ev = h.waitEvent(t, "j4", 3*time.Second, func(ev map[string]any) bool { return ev["state"] == "cancelled" })
	if ev["state"] != "cancelled" {
		t.Fatal(ev)
	}

	// 届く前にキャンセルされていた仕事
	h.cancel("j5")
	h.push(job{ID: "j5", Kind: "file_read", Args: map[string]any{"path": "C:/work/hello.txt"}})
	h.waitEvent(t, "j5", 3*time.Second, func(ev map[string]any) bool { return ev["state"] == "cancelled" })

	// 知らない kind と変なパスは stderr に {code,message}
	h.push(job{ID: "j6", Kind: "nope"})
	ev = h.waitEvent(t, "j6", 3*time.Second, func(ev map[string]any) bool { return ev["state"] == "failed" })
	var je jobError
	json.Unmarshal(evData(ev), &je)
	if je.Code != "bad_args" {
		t.Fatal(je)
	}
	h.push(job{ID: "j7", Kind: "file_read", Args: map[string]any{"path": "C:/work/../secret"}})
	ev = h.waitEvent(t, "j7", 3*time.Second, func(ev map[string]any) bool { return ev["state"] == "failed" })
	json.Unmarshal(evData(ev), &je)
	if je.Code != "path_mismatch" {
		t.Fatal(je)
	}
}

func TestAgentScreenshotAndInputRules(t *testing.T) {
	h := newFakeHub(t)
	screen := Rect{X: 10, Y: 20, Width: 100, Height: 50}
	be := &fakeBackend{rects: map[string]Rect{"101": screen}, captureImg: []byte("PNGDATA"),
		wins: []Window{{WindowID: "101", Title: "t", Rect: screen}}}
	a := newTestAgent(t, h, be)

	ws, err := a.windowsList()
	if err != nil || len(ws) != 1 {
		t.Fatal(ws, err)
	}

	cap1, err := a.screenshot("101")
	if err != nil || cap1.CaptureID == "" || cap1.Rect != screen || cap1.MimeType != "image/png" || cap1.ImageBase64 != base64.StdEncoding.EncodeToString([]byte("PNGDATA")) {
		t.Fatal(cap1, err)
	}
	// capture_id が違う → stale_capture
	err = a.inputOp(InputOp{WindowID: "101", CaptureID: "wrong", Action: "move", At: &Point{X: 1, Y: 1}})
	wantCode(t, err, "stale_capture")
	// 範囲外 → bad_args
	err = a.inputOp(InputOp{WindowID: "101", CaptureID: cap1.CaptureID, Action: "click", At: &Point{X: 100, Y: 1}})
	wantCode(t, err, "bad_args")
	err = a.inputOp(InputOp{WindowID: "101", CaptureID: cap1.CaptureID, Action: "click", At: &Point{X: -1, Y: 1}})
	wantCode(t, err, "bad_args")
	// 普通のクリックは通る
	if err := a.inputOp(InputOp{WindowID: "101", CaptureID: cap1.CaptureID, Action: "click", At: &Point{X: 5, Y: 5}}); err != nil {
		t.Fatal(err)
	}
	// 重なり → obscured
	be.obscured = true
	err = a.inputOp(InputOp{WindowID: "101", CaptureID: cap1.CaptureID, Action: "click", At: &Point{X: 5, Y: 5}})
	wantCode(t, err, "obscured")
	be.obscured = false
	// ウィンドウが動いた → stale_capture
	be.rects["101"] = Rect{X: 30, Y: 20, Width: 100, Height: 50}
	err = a.inputOp(InputOp{WindowID: "101", CaptureID: cap1.CaptureID, Action: "click", At: &Point{X: 5, Y: 5}})
	wantCode(t, err, "stale_capture")
	// 撮り直せば新しい矩形で通る
	be.rects["101"] = screen
	cap2, err := a.screenshot("101")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.inputOp(InputOp{WindowID: "101", CaptureID: cap2.CaptureID, Action: "drag", At: &Point{X: 1, Y: 1}, To: &Point{X: 90, Y: 40}}); err != nil {
		t.Fatal(err)
	}
	if err := a.inputOp(InputOp{WindowID: "101", CaptureID: cap2.CaptureID, Action: "scroll", DeltaY: 3, At: &Point{X: 1, Y: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := a.inputOp(InputOp{WindowID: "101", CaptureID: cap2.CaptureID, Action: "keys", Keys: []string{"ctrl+c"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.inputOp(InputOp{WindowID: "101", CaptureID: cap2.CaptureID, Action: "keys", Keys: []string{"bogus"}}); err == nil {
		t.Fatal("知らないキー")
	} else {
		wantCode(t, err, "bad_args")
	}
	if err := a.inputOp(InputOp{WindowID: "101", CaptureID: cap2.CaptureID, Action: "text", Text: "こんにちは"}); err != nil {
		t.Fatal(err)
	}
	if err := a.inputOp(InputOp{WindowID: "101", CaptureID: cap2.CaptureID, Action: "text", Text: ""}); err == nil {
		t.Fatal("空の text")
	}

	// セキュリティデスクトップ(UAC/ロック画面)では撮影も入力も拒否
	be.secure = true
	if _, err := a.screenshot("101"); err == nil {
		t.Fatal("secure desktop で撮影できた")
	} else {
		wantCode(t, err, "secure_desktop")
	}
	if err := a.inputOp(InputOp{WindowID: "101", CaptureID: cap2.CaptureID, Action: "move", At: &Point{X: 1, Y: 1}}); err == nil {
		wantCode(t, err, "secure_desktop")
	}
	if err := a.windowStateOp(WindowStateOp{WindowID: "101", Action: "focus"}); err == nil {
		wantCode(t, err, "secure_desktop")
	}
	be.secure = false

	// ウィンドウ操作
	if err := a.windowStateOp(WindowStateOp{WindowID: "101", Action: "focus"}); err != nil {
		t.Fatal(err)
	}
	x, y := 5, 6
	if err := a.windowStateOp(WindowStateOp{WindowID: "101", Action: "move", X: &x, Y: &y}); err != nil {
		t.Fatal(err)
	}
	if err := a.windowStateOp(WindowStateOp{WindowID: "101", Action: "move", X: &x}); err == nil {
		t.Fatal("move なのに y がない")
	}
	w, hh := 0, 10
	if err := a.windowStateOp(WindowStateOp{WindowID: "101", Action: "resize", Width: &w, Height: &hh}); err == nil {
		t.Fatal("resize 0")
	}
	if err := a.windowStateOp(WindowStateOp{WindowID: "101", Action: "explode"}); err == nil {
		t.Fatal("知らない action")
	}

	// 手元の停止・Hubからの停止・オフラインで画面操作が止まる
	a.SetLocalStop(true)
	if _, err := a.screenshot("101"); err == nil {
		t.Fatal("停止中に撮影できた")
	} else {
		wantCode(t, err, "stopped")
	}
	a.SetLocalStop(false)
	a.setHubStopOnly(true)
	if err := a.windowStateOp(WindowStateOp{WindowID: "101", Action: "focus"}); err == nil {
		wantCode(t, err, "stopped")
	}
	a.setHubStopOnly(false)

	fake := time.Now()
	a.now = func() time.Time { return fake }
	a.Touch()
	fake = fake.Add(31 * time.Second)
	if _, err := a.screenshot("101"); err == nil {
		t.Fatal("オフラインなのに撮影できた")
	} else {
		wantCode(t, err, "offline")
	}
	a.Touch()
	if _, err := a.screenshot("101"); err != nil {
		t.Fatal("復帰できない", err)
	}
	// SetHubStop(true) は実行中の仕事も止める
	a.SetHubStop(true)
	if !a.isStopped() {
		t.Fatal("SetHubStop が効かない")
	}
	a.SetHubStop(false)
}

func TestAgentWindowMetaInResults(t *testing.T) {
	h := newFakeHub(t)
	screen := Rect{X: 10, Y: 20, Width: 100, Height: 50}
	be := &fakeBackend{
		rects:      map[string]Rect{"101": screen, "screen": screen},
		captureImg: []byte("PNGDATA"),
		wins:       []Window{{WindowID: "101", Title: "メモ帳", Process: "notepad.exe", Rect: screen}},
	}
	a := newTestAgent(t, h, be)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Run が止まらない")
		}
	}()

	// 直接の screenshot 応答メタ（ウィンドウ指定／画面全体）
	cap, err := a.screenshot("101")
	if err != nil || cap.WindowTitle != "メモ帳" || cap.App != "notepad.exe" {
		t.Fatalf("screenshot meta = (%q, %q, %v)", cap.WindowTitle, cap.App, err)
	}
	capScreen, err := a.screenshot("screen")
	if err != nil || capScreen.WindowTitle != "" || capScreen.App != "" {
		t.Fatalf("special screenshot meta = (%q, %q, %v)", capScreen.WindowTitle, capScreen.App, err)
	}

	// screenshot ジョブ結果
	h.push(job{ID: "ss", Kind: "screenshot", Args: map[string]any{"window_id": "101"}})
	ev := h.waitEvent(t, "ss", 3*time.Second, func(ev map[string]any) bool { return ev["state"] == "succeeded" })
	var sc Capture
	json.Unmarshal(evData(ev), &sc)
	if sc.WindowTitle != "メモ帳" || sc.App != "notepad.exe" {
		t.Fatalf("screenshot job meta = (%q, %q)", sc.WindowTitle, sc.App)
	}

	// window_state ジョブ結果
	h.push(job{ID: "ws", Kind: "window_state", Args: map[string]any{"window_id": "101", "action": "focus"}})
	ev = h.waitEvent(t, "ws", 3*time.Second, func(ev map[string]any) bool { return ev["state"] == "succeeded" })
	var meta map[string]any
	json.Unmarshal(evData(ev), &meta)
	if meta["window_id"] != "101" || meta["window_title"] != "メモ帳" || meta["app"] != "notepad.exe" {
		t.Fatalf("window_state meta = %v", meta)
	}

	// input ジョブ結果
	h.push(job{ID: "in", Kind: "input", Args: map[string]any{
		"window_id": "101", "capture_id": cap.CaptureID, "action": "click", "at": map[string]any{"x": 5, "y": 5},
	}})
	ev = h.waitEvent(t, "in", 3*time.Second, func(ev map[string]any) bool { return ev["state"] == "succeeded" })
	meta = nil
	json.Unmarshal(evData(ev), &meta)
	if meta["window_id"] != "101" || meta["window_title"] != "メモ帳" || meta["app"] != "notepad.exe" {
		t.Fatalf("input meta = %v", meta)
	}
}

func TestParseScreenTarget(t *testing.T) {
	cases := []struct {
		id      string
		kind    string
		index   int
		special bool
		badArgs bool
	}{
		{"screen", "screen", 0, true, false},
		{"screen:all", "all", 0, true, false},
		{"monitor:0", "monitor", 0, true, false},
		{"monitor:12", "monitor", 12, true, false},
		{"monitor:", "", 0, true, true},
		{"monitor:-1", "", 0, true, true},
		{"monitor:abc", "", 0, true, true},
		{"monitor:1x", "", 0, true, true},
		{"monitor:1000", "", 0, true, true},
		{"12345", "", 0, false, false},
		{"screen:0", "", 0, false, false},
	}
	for _, c := range cases {
		kind, index, special, je := parseScreenTarget(c.id)
		if special != c.special || kind != c.kind || index != c.index || (je != nil) != c.badArgs {
			t.Fatalf("parseScreenTarget(%q) = (%q, %d, %v, %v)", c.id, kind, index, special, je)
		}
		if je != nil {
			wantCode(t, je, "bad_args")
		}
	}
}

// 重なり判定の共通ルール: 点を含む一番上の「見える」トップレベルウィンドウが対象と同じなら覆われていない。
func TestHitMeansObscured(t *testing.T) {
	if !hitMeansObscured(100, 0, false) {
		t.Fatal("何も見えていないのに覆われていない扱いになった")
	}
	if hitMeansObscured(100, 100, true) {
		t.Fatal("対象と同じトップレベルウィンドウなのに obscured になった")
	}
	if !hitMeansObscured(100, 200, true) {
		t.Fatal("別のウィンドウが上にあるのに obscured にならなかった")
	}
	if !hitMeansObscured(100, 0, true) {
		t.Fatal("hitRoot が 0 なのに obscured にならなかった")
	}
}

// 画面全体の撮影 (screen / screen:all / monitor:n) の共通ルール。
func TestAgentScreenCaptureTargets(t *testing.T) {
	h := newFakeHub(t)
	primary := Rect{X: 0, Y: 0, Width: 1920, Height: 1080}
	all := Rect{X: -1920, Y: 0, Width: 3840, Height: 1080}
	mon1 := Rect{X: 1920, Y: 0, Width: 1920, Height: 1080}
	be := &fakeBackend{
		rects: map[string]Rect{
			"screen": primary, "screen:all": all, "monitor:0": primary, "monitor:1": mon1,
		},
		captureImg: []byte("PNGDATA"),
	}
	a := newTestAgent(t, h, be)

	for _, tc := range []struct {
		id   string
		want Rect
	}{
		{"screen", primary},
		{"screen:all", all},
		{"monitor:0", primary},
		{"monitor:1", mon1},
	} {
		cap, err := a.screenshot(tc.id)
		if err != nil {
			t.Fatalf("%s: %v", tc.id, err)
		}
		if cap.CaptureID == "" || cap.Rect != tc.want || cap.MimeType != "image/png" ||
			cap.ImageBase64 != base64.StdEncoding.EncodeToString([]byte("PNGDATA")) {
			t.Fatalf("%s: %+v", tc.id, cap)
		}
		if got := be.captureLog[len(be.captureLog)-1]; got != tc.id {
			t.Fatalf("backend に渡った window_id = %q, want %q", got, tc.id)
		}
	}

	// 範囲外のモニタ番号 → not_found (バックエンドが確かめる)
	_, err := a.screenshot("monitor:5")
	wantCode(t, err, "not_found")
	// 番号でないもの → bad_args (バックエンドに行く前に断る)
	for _, id := range []string{"monitor:", "monitor:-1", "monitor:abc", "monitor:9999"} {
		_, err = a.screenshot(id)
		wantCode(t, err, "bad_args")
	}

	// capture_id は window_id ごとに紐づく。画面全体の撮影と capture_id はウィンドウ入力に使えない
	screenCap, err := a.screenshot("screen")
	if err != nil {
		t.Fatal(err)
	}
	err = a.inputOp(InputOp{WindowID: "screen", CaptureID: screenCap.CaptureID, Action: "click", At: &Point{X: 1, Y: 1}})
	wantCode(t, err, "bad_args")
	err = a.inputOp(InputOp{WindowID: "screen:all", CaptureID: screenCap.CaptureID, Action: "click", At: &Point{X: 1, Y: 1}})
	wantCode(t, err, "bad_args")
	err = a.inputOp(InputOp{WindowID: "101", CaptureID: screenCap.CaptureID, Action: "click", At: &Point{X: 1, Y: 1}})
	wantCode(t, err, "stale_capture")

	// セキュリティデスクトップ (UAC / ロック画面) では画面全体の撮影も絶対に拒否する
	be.secure = true
	for _, id := range []string{"screen", "screen:all", "monitor:0"} {
		_, err = a.screenshot(id)
		wantCode(t, err, "secure_desktop")
	}
	be.secure = false

	// 停止中・オフラインでも画面全体の撮影は止まる
	a.SetLocalStop(true)
	_, err = a.screenshot("screen")
	wantCode(t, err, "stopped")
	a.SetLocalStop(false)
}

func TestAgentPushPullJobs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux のテスト用ルートを使うため")
	}
	clearTestRoots()
	root := t.TempDir()
	setTestRoot('C', root)
	t.Cleanup(clearTestRoots)
	os.MkdirAll(filepath.Join(root, "work"), 0o755)
	data := bytes.Repeat([]byte("0123456789"), 100)
	os.WriteFile(filepath.Join(root, "work", "src.bin"), data, 0o644)

	h := newFakeHub(t)
	a := newTestAgent(t, h, &fakeBackend{})
	ctx := context.Background()

	// push
	res, err := a.pushJob(ctx, job{ID: "p1", Kind: "file_push", Args: map[string]any{"path": "C:/work/src.bin", "max_bytes": 1e6}})
	if err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	up := h.uploads["p1"]
	h.mu.Unlock()
	if !bytes.Equal(up, data) {
		t.Fatalf("アップロード内容が違う: %d bytes", len(up))
	}
	var out struct {
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	}
	json.Unmarshal(res.stdout, &out)
	if out.Size != int64(len(data)) || out.SHA256 != hexSum(data) {
		t.Fatal(out)
	}

	// pull
	h.downloads["p2"] = data
	res, err = a.pullJob(ctx, job{ID: "p2", Kind: "file_pull", Args: map[string]any{
		"path": "C:/work/out.bin", "if_match": "", "size": float64(len(data)), "sha256": hexSum(data)}})
	if err != nil {
		t.Fatal(err)
	}
	json.Unmarshal(res.stdout, &out)
	if out.Size != int64(len(data)) || out.SHA256 != hexSum(data) {
		t.Fatal(out)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "work", "out.bin")); !bytes.Equal(b, data) {
		t.Fatal("保存内容が違う")
	}
	// 既存ファイルに if_match なしは、ダウンロードすらせずに conflict
	h.mu.Lock()
	before := h.downloadsN
	h.mu.Unlock()
	_, err = a.pullJob(ctx, job{ID: "p3", Kind: "file_pull", Args: map[string]any{
		"path": "C:/work/out.bin", "if_match": "", "size": float64(len(data)), "sha256": hexSum(data)}})
	wantCode(t, err, "conflict")
	h.mu.Lock()
	after := h.downloadsN
	h.mu.Unlock()
	if after != before {
		t.Fatal("conflict なのにダウンロードした")
	}
	// if_match が今の SHA-256 と一致すれば置き換え
	newData := []byte("new content")
	h.downloads["p4"] = newData
	_, err = a.pullJob(ctx, job{ID: "p4", Kind: "file_pull", Args: map[string]any{
		"path": "C:/work/out.bin", "if_match": hexSum(data), "size": float64(len(newData)), "sha256": hexSum(newData)}})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "work", "out.bin")); string(b) != "new content" {
		t.Fatal("置き換わっていない")
	}
	// リンク経由の push は path_mismatch
	os.Symlink(filepath.Join(root, "work", "src.bin"), filepath.Join(root, "work", "lnk.bin"))
	_, err = a.pushJob(ctx, job{ID: "p5", Kind: "file_push", Args: map[string]any{"path": "C:/work/lnk.bin"}})
	wantCode(t, err, "path_mismatch")
}

func TestHeartbeatSettingsAndStop(t *testing.T) {
	h := newFakeHub(t)
	be := &fakeBackend{}
	a := newTestAgent(t, h, be)
	h.mu.Lock()
	h.hbResp = heartbeatResp{Stopped: true, Settings: map[string]int64{
		"agent_offline_stop_sec": 60, "screenshot_max_bytes": 2097152, "device_file_max_bytes": 1048576,
		"transfer_max_bytes": 1073741824, "job_output_max_bytes": 1048576, "agent_poll_sec": 25, "transfer_timeout_sec": 600}}
	h.mu.Unlock()
	a.heartbeatOnce(context.Background())
	if !a.isStopped() {
		t.Fatal("Hub の停止指示が効いていない")
	}
	if a.offlineStopSec() != 60 || a.maxScreenshotBytes() != 2097152 || a.heartbeatInterval() != 20*time.Second {
		t.Fatalf("設定が反映されていない: %d %d %v", a.offlineStopSec(), a.maxScreenshotBytes(), a.heartbeatInterval())
	}
	// 手元の停止は heartbeat の stopped で Hub に伝わる
	a.SetLocalStop(true)
	a.heartbeatOnce(context.Background())
	h.mu.Lock()
	last := h.heartbeats[len(h.heartbeats)-1]
	h.mu.Unlock()
	if !last.Stopped || last.Version != agentVersion {
		t.Fatal(last)
	}
	// Hub 側の停止が解除されても、手元の停止は残る
	h.mu.Lock()
	h.hbResp.Stopped = false
	h.mu.Unlock()
	a.heartbeatOnce(context.Background())
	if !a.isStopped() {
		t.Fatal("手元の停止が消えた")
	}
	a.SetLocalStop(false)
	a.heartbeatOnce(context.Background())
	if a.isStopped() {
		t.Fatal("停止が解除されない")
	}
	// 範囲外の設定は無視される
	a.applySettings(map[string]int64{"agent_offline_stop_sec": 1, "screenshot_max_bytes": 1 << 40})
	if a.offlineStopSec() != 60 || a.maxScreenshotBytes() != 2097152 {
		t.Fatal("範囲外の設定を受け付けた")
	}
}

func TestPairDeviceAndTokenStore(t *testing.T) {
	h := newFakeHub(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	store := tokenStore{path: filepath.Join(dir, "token.dat"),
		seal: func(b []byte) ([]byte, error) {
			out := []byte("sealed:")
			for _, c := range b {
				out = append(out, c^0x5a)
			}
			return out, nil
		},
		open: func(b []byte) ([]byte, error) {
			if !bytes.HasPrefix(b, []byte("sealed:")) {
				return nil, errors.New("形式が違う")
			}
			out := make([]byte, 0, len(b)-7)
			for _, c := range b[7:] {
				out = append(out, c^0x5a)
			}
			return out, nil
		}}
	h.pairApproveAfter = 1 // 1回 pending のあと approved
	done := make(chan struct{})
	go func() {
		pairDevice(context.Background(), h.srv.URL, "test-pc", cfgPath, store)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ペアリングが終わらない")
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil || cfg.URL != h.srv.URL {
		t.Fatal(cfg, err)
	}
	if tok, err := store.load(); err != nil || tok != h.token {
		t.Fatal("トークンを読み戻せない", err)
	}
	raw, _ := os.ReadFile(store.path)
	if strings.Contains(string(raw), h.token) {
		t.Fatal("トークンが平文で保存された")
	}
	if st, _ := os.Stat(store.path); st.Mode().Perm() != 0o600 {
		t.Fatalf("権限が 0600 でない: %v", st.Mode().Perm())
	}
	// 別の鍵では復号できない
	bad := tokenStore{path: store.path, seal: store.seal, open: func(b []byte) ([]byte, error) { return nil, errors.New("ng") }}
	if _, err := bad.load(); err == nil {
		t.Fatal("復号できないのに通った")
	}
	if err := store.remove(); err != nil {
		t.Fatal(err)
	}
	if err := store.remove(); err != nil { // 二度目も失敗にしない
		t.Fatal(err)
	}
	if _, err := store.load(); err == nil {
		t.Fatal("消したのに読めた")
	}
	// 空のトークンは保存しない
	if err := store.save(""); err == nil {
		t.Fatal("空のトークンを保存した")
	}

	// Hub の URL は https(テスト用は 127.0.0.1 の http)だけ
	if _, err := validHubURL("http://example.com"); err == nil {
		t.Fatal("http を許した")
	}
	if u, err := validHubURL("https://hub.example.com/"); err != nil || u != "https://hub.example.com" {
		t.Fatal(u, err)
	}
	if u, err := validHubURL("http://127.0.0.1:8080"); err != nil || u != "http://127.0.0.1:8080" {
		t.Fatal(u, err)
	}
}

func TestNormalizeCaptureOptsAndLiveUpload(t *testing.T) {
	if _, err := normalizeCaptureOpts("gif", 0, 0); err == nil {
		t.Fatal("未知の format はエラー")
	} else {
		wantCode(t, err, "bad_args")
	}
	if _, err := normalizeCaptureOpts("jpeg", 101, 0); err == nil {
		t.Fatal("quality 101 はエラー")
	} else {
		wantCode(t, err, "bad_args")
	}
	if _, err := normalizeCaptureOpts("png", 0, 100); err == nil {
		t.Fatal("max_width 100 はエラー")
	} else {
		wantCode(t, err, "bad_args")
	}
	opts, err := normalizeCaptureOpts("JPG", 0, 1280)
	if err != nil || opts.Format != "jpeg" || opts.Quality != 0 || opts.MaxWidth != 1280 {
		t.Fatalf("normalize = %+v, %v", opts, err)
	}
	// 品質は Hub が settings の既定 (screenshot_jpeg_quality) を渡す
	if opts, err := normalizeCaptureOpts("jpeg", 80, 0); err != nil || opts.Quality != 80 {
		t.Fatalf("normalize quality = %+v, %v", opts, err)
	}

	h := newFakeHub(t)
	screen := Rect{X: 10, Y: 20, Width: 100, Height: 50}
	// 縮小後の実画像 (40x20) と元のウィンドウ矩形 (100x50) を区別して報告することを確かめる
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewNRGBA(image.Rect(0, 0, 40, 20))); err != nil {
		t.Fatal(err)
	}
	imgBytes := pngBuf.Bytes()
	be := &fakeBackend{rects: map[string]Rect{"101": screen}, captureImg: imgBytes,
		wins: []Window{{WindowID: "101", Title: "タイトル", Process: "app.exe"}}}
	a := newTestAgent(t, h, be)

	a.runJob(context.Background(), job{ID: "live1", Kind: "screenshot", Args: map[string]any{
		"window_id": "101", "live": true, "format": "jpeg", "quality": float64(70), "max_width": float64(1280),
	}})
	ev := h.waitEvent(t, "live1", 3*time.Second, func(ev map[string]any) bool { return ev["state"] == "succeeded" })
	if string(evData(ev)) != "{}" {
		t.Fatalf("live finish stdout = %q, want {}", evData(ev))
	}
	up, ok := h.liveUploads["live1"]
	if !ok {
		t.Fatal("live upload が来ていない")
	}
	if !bytes.Equal(up.body, imgBytes) || up.contentType != "image/png" || up.captureID == "" ||
		up.width != "40" || up.height != "20" || up.rectX != "10" || up.rectY != "20" ||
		up.rectW != "100" || up.rectH != "50" ||
		up.title != "タイトル" || up.app != "app.exe" {
		t.Fatalf("live upload = %+v", up)
	}
	if len(be.captureOpts) != 1 || be.captureOpts[0] != (CaptureOpts{Format: "jpeg", Quality: 70, MaxWidth: 1280}) {
		t.Fatalf("capture opts = %+v", be.captureOpts)
	}

	// 非 live は従来どおり stdout に JSON で返し、live upload はしない
	a.runJob(context.Background(), job{ID: "shot1", Kind: "screenshot", Args: map[string]any{"window_id": "101"}})
	ev = h.waitEvent(t, "shot1", 3*time.Second, func(ev map[string]any) bool { return ev["state"] == "succeeded" })
	var c Capture
	if err := json.Unmarshal(evData(ev), &c); err != nil || c.MimeType != "image/png" || c.ImageBase64 != base64.StdEncoding.EncodeToString(imgBytes) {
		t.Fatalf("non-live screenshot stdout = %s (%v)", evData(ev), err)
	}
	if c.Width != 40 || c.Height != 20 || c.Rect != screen {
		t.Fatalf("capture dims = %dx%d rect=%+v, want 40x20 rect=%+v", c.Width, c.Height, c.Rect, screen)
	}
	if _, ok := h.liveUploads["shot1"]; ok {
		t.Fatal("非 live で live upload が送られた")
	}
}
