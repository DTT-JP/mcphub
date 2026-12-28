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

// postAsDevice は端末トークンでエージェント用エンドポイントを直接叩く (e.clock を触らない)。
func postAsDevice(e *env, method, path, token string, body []byte, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	e.h.Handler().ServeHTTP(w, r)
	return w
}

// fakeLiveAgent は新しいエージェントの代わりに、ライブ撮影ジョブへ生バイナリを push して終える。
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
			var id, argsRaw string
			if e.h.db.QueryRow(`SELECT id,args FROM jobs WHERE device_id=? AND kind='screenshot' AND state='queued' LIMIT 1`, d.id).Scan(&id, &argsRaw) == nil {
				e.h.dispatch(d.id)
				var ja jobArgs
				_ = json.Unmarshal([]byte(argsRaw), &ja)
				if onJob != nil {
					onJob(ja.Args, id)
				}
				headers := append([]string{
					"Content-Type", "image/jpeg",
					"X-Mcphub-Capture-Id", "cap-bin",
					"X-Mcphub-Width", "1280",
					"X-Mcphub-Height", "720",
					"X-Mcphub-Rect-X", "10",
					"X-Mcphub-Rect-Y", "20",
					"X-Mcphub-Rect-Width", "1920",
					"X-Mcphub-Rect-Height", "1080",
					"X-Mcphub-Window-Title", "テスト",
					"X-Mcphub-App", "app.exe",
				}, extraHeaders...)
				w := postAsDevice(e, "POST", "/agent/v1/jobs/"+id+"/live", d.token, img, headers...)
				if w.Code != 204 {
					e.t.Errorf("live push = %d %s", w.Code, w.Body.String())
				}
				ev := `{"seq":1,"state":"succeeded","stream":"stdout","data":"e30="}`
				w = postAsDevice(e, "POST", "/agent/v1/jobs/"+id+"/events", d.token, []byte(ev))
				if w.Code != 204 {
					e.t.Errorf("finish event = %d %s", w.Code, w.Body.String())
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
	stopHelper := finishPlainScreenshotJobs(e, d.id, gotArgs)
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
	stopHelper2 := finishPlainScreenshotJobs(e, d.id, gotArgs2)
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

// finishPlainScreenshotJobs は通常撮影ジョブを旧エージェント同様に JSON で完了させ、dispatch 時の引数を記録する。
func finishPlainScreenshotJobs(e *env, pcID string, gotArgs chan<- map[string]any) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		payload := `{"capture_id":"cap-plain","mime_type":"image/png","width":8,"height":8,"image_base64":"iVBORw0KGgo="}`
		for {
			select {
			case <-stop:
				return
			default:
			}
			if countQueuedScreenshots(e, pcID) > 0 {
				jobs, _ := e.h.dispatch(pcID)
				for _, j := range jobs {
					jid, _ := j["id"].(string)
					if args, ok := j["args"].(map[string]any); ok && gotArgs != nil {
						select {
						case gotArgs <- args:
						default:
						}
					}
					e.h.db.Exec(`INSERT OR IGNORE INTO job_output(job_id,seq,stream,data) VALUES(?,1,'stdout',?)`, jid, []byte(payload))
					e.h.db.Exec(`UPDATE jobs SET state='succeeded',updated_at=? WHERE id=? AND state='running'`, e.h.now().Unix(), jid)
					e.h.signal()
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

func countQueuedScreenshots(e *env, pcID string) int {
	var n int
	e.h.db.QueryRow(`SELECT count(*) FROM jobs WHERE device_id=? AND kind='screenshot' AND state='queued'`, pcID).Scan(&n)
	return n
}

func TestAgentPushLiveFrameChecks(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	other := e.principal("otherdev", "device")
	otherTok := e.token(other)
	admin := adminID(e)

	insert := func(id, kind, args, state string) {
		e.h.db.Exec(`INSERT INTO jobs(id,device_id,requester_id,kind,args,state,created_at,updated_at) VALUES(?,?,?,?,?,?,0,0)`,
			id, d.id, admin, kind, args, state)
	}
	push := func(id, token string) int {
		return postAsDevice(e, "POST", "/agent/v1/jobs/"+id+"/live", token, []byte("x"),
			"Content-Type", "image/png").Code
	}

	// ジョブが無い → 404
	if code := push("nope", d.token); code != 404 {
		t.Errorf("unknown job = %d, want 404", code)
	}
	// 別の端末のジョブ → 404
	insert("live-other", "screenshot", `{"access":[],"args":{"window_id":"101","live":true},"timeout_sec":30}`, "running")
	if code := push("live-other", otherTok); code != 404 {
		t.Errorf("other device = %d, want 404", code)
	}
	// 待機者がいない (タイムアウト後など) → 409
	if code := push("live-other", d.token); code != 409 {
		t.Errorf("no waiter = %d, want 409", code)
	}
	// live でない撮影ジョブ → 409
	insert("shot-plain", "screenshot", `{"access":[],"args":{"window_id":"101"},"timeout_sec":30}`, "running")
	if code := push("shot-plain", d.token); code != 409 {
		t.Errorf("non-live job = %d, want 409", code)
	}
	// 実行中でない live ジョブ → 409
	insert("live-done", "screenshot", `{"access":[],"args":{"window_id":"101","live":true},"timeout_sec":30}`, "succeeded")
	if code := push("live-done", d.token); code != 409 {
		t.Errorf("not running = %d, want 409", code)
	}
	// 認証なし → 401
	if code := postAsDevice(e, "POST", "/agent/v1/jobs/live-other/live", "", []byte("x")).Code; code != 401 {
		t.Errorf("no auth = %d, want 401", code)
	}
	// live 引数の判定
	if !jobArgsLive(`{"access":[],"args":{"window_id":"101","live":true},"timeout_sec":30}`) {
		t.Errorf("jobArgsLive true")
	}
	if jobArgsLive(`{"access":[],"args":{"window_id":"101"},"timeout_sec":30}`) {
		t.Errorf("jobArgsLive false")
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
	if code := postAsDevice(e, "POST", "/agent/v1/jobs/"+jobID+"/live", d.token, []byte("late"),
		"Content-Type", "image/png").Code; code != 409 {
		t.Fatalf("late live push = %d, want 409", code)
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
