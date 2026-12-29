package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// snpFrameMeta builds the Node-Frame-Meta header value for the test live frame.
func snpFrameMeta(captureID string) string {
	meta := map[string]any{
		"capture_id": captureID, "width": 1280, "height": 720, "actual_capture_mode": "wgc",
		"rect":         map[string]any{"x": 10, "y": 20, "width": 1920, "height": 1080},
		"window_title": "テスト", "app": "app.exe",
		"coord_space": "physical_virtual_desktop",
	}
	b, _ := json.Marshal(meta)
	return base64.RawURLEncoding.EncodeToString(b)
}

// fakeLiveAgent plays the SNP Node for a live screenshot job: it polls, acks,
// pushes one /live frame and reports the live result.
func fakeLiveAgent(e *env, d pc, img []byte, extraHeaders []string, onJob func(args map[string]any, jobID string)) (stop func(), gotJob chan string) {
	stopCh := make(chan struct{})
	gotJob = make(chan string, 1)
	done := make(chan struct{}, 1)
	go func() {
		defer close(done)
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			capID := "cap-bin"
			ctype := "image/jpeg"
			for i := 0; i+1 < len(extraHeaders); i += 2 {
				switch strings.ToLower(extraHeaders[i]) {
				case "x-mcphub-capture-id":
					capID = extraHeaders[i+1]
				case "content-type":
					ctype = extraHeaders[i+1]
				}
			}
			jobs := d.poll()
			for _, ji := range jobs {
				j := ji.(map[string]any)
				if j["kind"] != "screenshot" {
					continue
				}
				id := j["id"].(string)
				args, _ := j["args"].(map[string]any)
				if onJob != nil {
					onJob(args, id)
				}
				hdr := map[string]string{
					"Content-Type": ctype, "Node-Frame-Seq": "1", "Node-Frame-Meta": snpFrameMeta(capID),
				}
				w := d.snpRequest("POST", "/node/v0/jobs/"+id+"/live", img, hdr)
				if w.Code != 204 {
					e.t.Errorf("live push = %d %s", w.Code, w.Body.String())
				}
				res := map[string]any{"state": "succeeded", "last_seq": 0, "output": map[string]any{
					"live": true, "frames_sent": 1, "last_frame_seq": 1, "stopped_reason": "max_frames",
				}}
				w = d.snpRequest("POST", "/node/v0/jobs/"+id+"/result", mustMarshal(res), nil)
				if w.Code != 204 {
					e.t.Errorf("live result = %d %s", w.Code, w.Body.String())
				}
				gotJob <- id
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	var closed bool
	return func() {
		if !closed {
			closed = true
			close(stopCh)
			<-done
		}
	}, gotJob
}

func TestLiveScreenshotBinaryHandoff(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	url := "/api/v1/devices/" + d.id + "/windows/101/screenshot"
	img := []byte("\xff\xd8\xff\xe0frame-bytes")

	var gotArgs map[string]any
	stop, gotJob := fakeLiveAgent(e, d, img, nil, func(args map[string]any, _ string) { gotArgs = args })
	defer stop()

	w := e.raw("POST", url+"?live=1&binary=1", e.admin, nil)
	if w.Code != 200 {
		t.Fatalf("live binary = %d %s", w.Code, w.Body.String())
	}
	if !bytes.Equal(w.Body.Bytes(), img) {
		t.Fatalf("body = %x, want %x", w.Body.Bytes(), img)
	}
	for k, want := range map[string]string{
		"Content-Type":           "image/jpeg",
		"X-Mcphub-Capture-Id":    "cap-bin",
		"X-Mcphub-Width":         "1280",
		"X-Mcphub-Height":        "720",
		"X-Mcphub-Rect-X":        "10",
		"X-Mcphub-Rect-Y":        "20",
		"X-Mcphub-Rect-Width":    "1920",
		"X-Mcphub-Rect-Height":   "1080",
		"X-Mcphub-Window-Title":  "テスト",
		"X-Mcphub-App":           "app.exe",
		"X-Content-Type-Options": "nosniff",
	} {
		if got := w.Header().Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
	select {
	case <-gotJob:
	case <-time.After(2 * time.Second):
		t.Fatal("agent did not finish")
	}
	// live 既定: JPEG q70 / max_width=1280 がジョブ引数でエージェントに渡る
	if gotArgs["window_id"] != "101" || gotArgs["live"] != true || gotArgs["format"] != "jpeg" ||
		gotArgs["quality"] != float64(70) || gotArgs["max_width"] != float64(1280) {
		t.Fatalf("live job args = %#v", gotArgs)
	}
	// job_output に画像を残さない (#27)
	if n := countRows(e, "job_output", "1=1"); n != 0 {
		t.Fatalf("live frame must not be stored in job_output, got %d", n)
	}
	if n := countRows(e, "screen_logs", "1=1"); n != 0 {
		t.Fatalf("live must not write screen_logs, got %d", n)
	}
	if n := countRows(e, "audit", "action='screenshot.live'"); n != 1 {
		t.Fatalf("live screenshot audit = %d, want 1", n)
	}
	if n := countRows(e, "audit", "action='job.screenshot'"); n != 0 {
		t.Fatalf("live must not audit job.screenshot, got %d", n)
	}
}

func TestLiveScreenshotJSONAndAcceptBinary(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	url := "/api/v1/devices/" + d.id + "/windows/101/screenshot"
	img := []byte("\x89PNG\r\nimage")

	// bar: JSON 互換応答 (Accept なし)
	stop, gotJob := fakeLiveAgent(e, d, img, []string{"X-Mcphub-Capture-Id", "cap-json"}, nil)
	w := e.raw("POST", url+"?live=1", e.admin, nil)
	if w.Code != 200 {
		t.Fatalf("live json = %d %s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("json: %v %s", err, w.Body.String())
	}
	if out["capture_id"] != "cap-json" || out["mime_type"] != "image/jpeg" ||
		out["image_base64"] != base64.StdEncoding.EncodeToString(img) ||
		out["width"] != float64(1280) || out["height"] != float64(720) ||
		out["window_title"] != "テスト" || out["app"] != "app.exe" {
		t.Fatalf("live json body = %#v", out)
	}
	rect, _ := out["rect"].(map[string]any)
	// width/height はエンコード後の実画像 (1280x720)、rect は元のウィンドウ矩形 (1920x1080)
	if rect == nil || rect["x"] != float64(10) || rect["y"] != float64(20) || rect["width"] != float64(1920) || rect["height"] != float64(1080) {
		t.Fatalf("rect = %#v", out["rect"])
	}
	if out["width"] != float64(1280) || out["height"] != float64(720) {
		t.Fatalf("frame size = %v x %v, want 1280x720", out["width"], out["height"])
	}
	<-gotJob
	stop()

	// Accept: image/* だけでも生バイナリ応答になる
	stop2, gotJob2 := fakeLiveAgent(e, d, img, nil, nil)
	w = e.raw("POST", url+"?live=1", e.admin, nil, "Accept", "image/png,image/*;q=0.8")
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), img) || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("live accept binary = %d ct=%q body=%x", w.Code, w.Header().Get("Content-Type"), w.Body.Bytes())
	}
	<-gotJob2
	stop2()
}

func TestLiveScreenshotOptionsValidation(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	url := "/api/v1/devices/" + d.id + "/windows/101/screenshot"

	for _, tc := range []struct {
		query string
		want  int
	}{
		{"?live=1&format=gif", 400},
		{"?live=1&quality=101", 400},
		{"?live=1&max_width=100", 400},
		{"?live=1&quality=abc", 400},
		{"?live=1&max_width=4000", 400},
		{"?live=abc", 400},
		{"?live=1&binary=maybe", 400},
		{"?live=maybe&format=jpeg", 400},
	} {
		if code, _ := e.call("POST", url+tc.query, e.admin, ""); code != tc.want {
			t.Errorf("POST %s = %d, want %d", tc.query, code, tc.want)
		}
	}

	// 通常撮影でも format/quality/max_width がジョブ引数に載る (live は付かない)
	gotArgs := make(chan map[string]any, 1)
	stopHelper := finishPlainScreenshotJobs(e, d, gotArgs)
	e.want(200, "POST", url+"?format=jpeg&quality=85&max_width=800", e.admin, "")
	stopHelper()
	select {
	case args := <-gotArgs:
		if args["format"] != "jpeg" || args["quality"] != float64(85) || args["max_width"] != float64(800) {
			t.Fatalf("normal screenshot args = %#v", args)
		}
		if _, hasLive := args["live"]; hasLive {
			t.Fatalf("normal screenshot must not send live arg: %#v", args)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("screenshot job was not dispatched")
	}

	// format=jpeg で quality 未指定なら settings の screenshot_jpeg_quality (既定 80) を渡す
	gotArgs2 := make(chan map[string]any, 1)
	stopHelper2 := finishPlainScreenshotJobs(e, d, gotArgs2)
	e.want(200, "POST", url+"?format=jpeg", e.admin, "")
	stopHelper2()
	select {
	case args := <-gotArgs2:
		if args["format"] != "jpeg" || args["quality"] != float64(80) {
			t.Fatalf("default jpeg quality args = %#v, want quality=80", args)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("default-jpeg screenshot job was not dispatched")
	}
}

// finishPlainScreenshotJobs は通常撮影ジョブを SNP Node として完了させ、引数を記録する。
func finishPlainScreenshotJobs(e *env, d pc, gotArgs chan<- map[string]any) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		png := []byte("\x89PNG\r\n\x1a\nplain-frame")
		for {
			select {
			case <-stop:
				return
			default:
			}
			jobs := d.poll()
			for _, ji := range jobs {
				j := ji.(map[string]any)
				if j["kind"] != "screenshot" {
					continue
				}
				args, _ := j["args"].(map[string]any)
				if args != nil && gotArgs != nil {
					select {
					case gotArgs <- args:
					default:
					}
				}
				id := j["id"].(string)
				w := d.snpRequest("PUT", "/node/v0/jobs/"+id+"/content", png, map[string]string{
					"Content-Type": "image/png", "Node-Range": "bytes 0-" + snpItoa(len(png)-1) + "/" + snpItoa(len(png)),
				})
				if w.Code != 204 {
					e.t.Errorf("screenshot content = %d %s", w.Code, w.Body.String())
				}
				out := map[string]any{
					"capture_id": "cap-plain", "mime_type": "image/png", "width": 8, "height": 8,
					"actual_capture_mode": "gdi", "coord_space": "physical_virtual_desktop",
					"rect": map[string]any{"x": 0, "y": 0, "width": 8, "height": 8},
					"size": len(png), "sha256": "sha256:" + sha(png),
				}
				res := map[string]any{"state": "succeeded", "last_seq": 0, "output": out}
				w = d.snpRequest("POST", "/node/v0/jobs/"+id+"/result", mustMarshal(res), nil)
				if w.Code != 204 {
					e.t.Errorf("screenshot result = %d %s", w.Code, w.Body.String())
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	var once bool
	return func() {
		if !once {
			once = true
			close(stop)
			<-done
		}
	}
}

func TestAgentPushLiveFrameChecks(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	other := e.addPC("win2")
	admin := adminID(e)

	insert := func(id, nodeID, op, args, state string) {
		e.h.db.Exec(`INSERT INTO jobs(id,device_id,requester_id,kind,args,state,created_at,updated_at) VALUES(?,?,?,?,?,?,0,0)`,
			id, nodeID, admin, "screenshot", `{"access":[],"args":{},"timeout_sec":30}`, state)
		e.h.db.Exec(`INSERT INTO snp_jobs(id,node_id,operation,operation_hash,args,state,timeout_sec,created_at,updated_at) VALUES(?,?,?,?,?,?,30,0,0)`,
			id, nodeID, op, "sha256:x", args, state)
	}
	push := func(d pc, id string, hdr map[string]string) int {
		e.clock.add(time.Second)
		return d.snpRequest("POST", "/node/v0/jobs/"+id+"/live", []byte("x"), hdr).Code
	}
	meta := map[string]string{"Content-Type": "image/png", "Node-Frame-Seq": "1", "Node-Frame-Meta": snpFrameMeta("cap-1")}

	// ジョブが無い → 404 TRN106
	if code := push(d, "nope", meta); code != 404 {
		t.Errorf("unknown job = %d, want 404", code)
	}
	// 別の端末のジョブ → 404
	insert("live-other", other.id, "std.desktop.screenshot", `{"live":true}`, "running")
	if code := push(d, "live-other", meta); code != 404 {
		t.Errorf("other device = %d, want 404", code)
	}
	// live でない撮影ジョブ → 409 TRN107
	insert("shot-plain", d.id, "std.desktop.screenshot", `{"window_id":"101"}`, "running")
	if code := push(d, "shot-plain", meta); code != 409 {
		t.Errorf("non-live job = %d, want 409", code)
	}
	// 実行中でない live ジョブ → 410 DAT604
	insert("live-done", d.id, "std.desktop.screenshot", `{"live":true}`, "succeeded")
	if code := push(d, "live-done", meta); code != 410 {
		t.Errorf("not running = %d, want 410", code)
	}
	// 認証なし → 401 AUT201
	{
		e.clock.add(time.Second)
		r := httptest.NewRequest("POST", "/node/v0/jobs/live-other/live", strings.NewReader("x"))
		r.Header.Set("Node-Protocol", "0.2")
		w := httptest.NewRecorder()
		e.h.Handler().ServeHTTP(w, r)
		if w.Code != 401 {
			t.Errorf("no auth = %d, want 401", w.Code)
		}
	}
	// 待機者が居なくても送信は受理される (204) — フレームは待機者のみに届く
	insert("live-ok", d.id, "std.desktop.screenshot", `{"live":true}`, "running")
	if code := push(d, "live-ok", meta); code != 204 {
		t.Errorf("valid live push = %d, want 204", code)
	}
	// Node-Frame-Meta 欠落 → 400
	if code := push(d, "live-ok", map[string]string{"Content-Type": "image/png", "Node-Frame-Seq": "2"}); code != 400 {
		t.Errorf("missing meta = %d, want 400", code)
	}
	// 古い seq は黙って 204 (重複は破棄)
	if code := push(d, "live-ok", meta); code != 204 {
		t.Errorf("duplicate seq = %d, want 204", code)
	}
}

func TestScreenshotBodyLivePreflight(t *testing.T) {
	body := `{"live":true,"format":"jpeg","quality":70,"max_width":1280}`
	req := httptest.NewRequest("POST", "/x", strings.NewReader(body))
	if !screenshotBodyLive(req) {
		t.Fatal("body-form live with format/quality/max_width must be recognized by the live rate limiter")
	}
	b, _ := io.ReadAll(req.Body)
	if string(b) != body {
		t.Fatalf("body not restored: %s", b)
	}
	if screenshotBodyLive(httptest.NewRequest("POST", "/x", strings.NewReader(`{"live":true,"bogus":1}`))) {
		t.Fatal("unknown field must fall back to the shared bucket")
	}
}

func TestLiveFrameCORSExposeHeaders(t *testing.T) {
	e := newEnv(t)
	e.h.WebClientURL = "https://app.test"
	w := e.raw("OPTIONS", "/api/v1/devices/x/windows/y/screenshot?live=1", "", nil, "Origin", "https://app.test")
	if w.Code != 204 {
		t.Fatalf("OPTIONS = %d, want 204", w.Code)
	}
	expose := w.Header().Get("Access-Control-Expose-Headers")
	for _, h := range []string{"X-Mcphub-Capture-Id", "X-Mcphub-Width", "X-Mcphub-Height", "X-Mcphub-Window-Title"} {
		if !strings.Contains(expose, h) {
			t.Errorf("Access-Control-Expose-Headers missing %s: %q", h, expose)
		}
	}
}

func TestIdempotencyFingerprintIncludesQuery(t *testing.T) {
	e := newEnv(t)
	a := e.principal("idem-ai", "ai")
	tok := e.token(a)
	body := `{"title":"k","body":"b"}`
	first := e.want(201, "POST", "/api/v1/board/threads?tag=a", tok, body, "Idempotency-Key", "qk1")
	if first["id"] == nil {
		t.Fatal("first create missing id")
	}
	if code, out := e.call("POST", "/api/v1/board/threads?tag=b", tok, body, "Idempotency-Key", "qk1"); code != 422 {
		t.Fatalf("same key with changed query = %d %v, want 422", code, out)
	}
	again := e.want(201, "POST", "/api/v1/board/threads?tag=a", tok, body, "Idempotency-Key", "qk1")
	if again["id"] != first["id"] {
		t.Fatalf("replay id = %v, want %v", again["id"], first["id"])
	}
}

func TestLiveScreenshotTimeoutCancelsJob(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	// 待ち時間を最小の 5 秒にして、エージェントが応答しないままタイムアウトさせる
	e.want(200, "PUT", "/api/admin/settings", e.admin, `{"agent_request_timeout_sec":5}`)
	url := "/api/v1/devices/" + d.id + "/windows/101/screenshot"
	w := e.raw("POST", url+"?live=1", e.admin, nil)
	if w.Code != 202 {
		t.Fatalf("timeout response = %d %s, want 202", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out["state"] != "cancelled" || out["job_id"] == nil {
		t.Fatalf("timeout body = %s", w.Body.String())
	}
	jobID := out["job_id"].(string)
	var state string
	if err := e.h.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, jobID).Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("job state = %q (%v), want cancelled", state, err)
	}
	// 遅れてきた /live push は 409 になるだけで、実行中のまま放置されない
	if code := d.snpRequest("POST", "/node/v0/jobs/"+jobID+"/live", []byte("late"),
		map[string]string{"Content-Type": "image/png", "Node-Frame-Seq": "1", "Node-Frame-Meta": snpFrameMeta("cap-late")}).Code; code != 410 && code != 404 {
		t.Fatalf("late live push = %d, want 410 or 404", code)
	}
	// 監査: タイムアウト応答では screenshot.live を記録しない
	if n := countRows(e, "audit", "action='screenshot.live'"); n != 0 {
		t.Fatalf("timeout must not write screenshot.live audit, got %d", n)
	}
}

func TestLiveScreenshotBypassesIdempotencyForAcceptMode(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	url := "/api/v1/devices/" + d.id + "/windows/101/screenshot"

	img1 := []byte("\x89PNGone")
	stop1, got1 := fakeLiveAgent(e, d, img1, nil, nil)
	w := e.raw("POST", url+"?live=1", e.admin, nil, "Idempotency-Key", "livekey")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "image_base64") {
		t.Fatalf("first live json = %d %s", w.Code, w.Body.String())
	}
	<-got1
	stop1()

	// 同じ Idempotency-Key でも Accept: image/* なら JSON を再生せず、新しいフレームを生バイナリで返す
	img2 := []byte("\x89PNGtwo")
	stop2, got2 := fakeLiveAgent(e, d, img2, nil, nil)
	w = e.raw("POST", url+"?live=1", e.admin, nil, "Idempotency-Key", "livekey", "Accept", "image/*")
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), img2) {
		t.Fatalf("same key with Accept image/* = %d %s", w.Code, w.Body.String())
	}
	<-got2
	stop2()
}
