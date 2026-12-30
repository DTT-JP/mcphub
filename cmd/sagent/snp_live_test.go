package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"mcphub/internal/snp"
)

func TestParseLiveOptionsClamps(t *testing.T) {
	cases := []struct {
		name      string
		args      map[string]any
		wantFPS   int
		wantMaxFr int
	}{
		{"no options", map[string]any{}, 5, 0},
		{"empty map", map[string]any{"live_options": map[string]any{}}, 5, 0},
		{"requested fps 8", map[string]any{"live_options": map[string]any{"fps": float64(8), "max_frames": float64(300)}}, 8, 300},
		{"requested fps 60 (ceiling)", map[string]any{"live_options": map[string]any{"fps": float64(60)}}, 60, 0},
		{"fps above cap clamps to 60", map[string]any{"live_options": map[string]any{"fps": float64(99)}}, 60, 0},
		{"fps below 1 clamps to 1", map[string]any{"live_options": map[string]any{"fps": float64(-4)}}, 1, 0},
		{"max_frames below 1 clamps to 1", map[string]any{"live_options": map[string]any{"max_frames": float64(0)}}, 5, 1},
		{"int values (in-memory Go ints)", map[string]any{"live_options": map[string]any{"fps": 5, "max_frames": 60}}, 5, 60},
	}
	for _, c := range cases {
		fps, maxFrames := parseLiveOptions(c.args)
		if fps != c.wantFPS || maxFrames != c.wantMaxFr {
			t.Errorf("%s: parseLiveOptions = (%d, %d), want (%d, %d)", c.name, fps, maxFrames, c.wantFPS, c.wantMaxFr)
		}
	}
}

// signedLiveServer plays the Hub side of POST /node/v0/jobs/{id}/live with
// signed responses so the real snpClient verification path is exercised.
type signedLiveServer struct {
	srv  *httptest.Server
	key  *snp.Key
	mu   sync.Mutex
	seqs []int
	// reply returns the HTTP status and body for a given frame seq (1-based).
	reply func(seq int, body []byte, hdr http.Header) (int, []byte)
}

func newSignedLiveServer(t *testing.T, reply func(seq int, body []byte, hdr http.Header) (int, []byte)) *signedLiveServer {
	t.Helper()
	key, err := snp.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	s := &signedLiveServer{key: key, reply: reply}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		seq, _ := strconv.Atoi(r.Header.Get("Node-Frame-Seq"))
		status, out := s.reply(seq, raw, r.Header.Clone())
		s.mu.Lock()
		s.seqs = append(s.seqs, seq)
		s.mu.Unlock()

		hd := w.Header()
		respHeaders := map[string]string{}
		if status != 204 {
			hd.Set("Content-Type", "application/json")
			hd.Set("Content-Digest", snp.ContentDigest(out))
			respHeaders["content-type"] = "application/json"
			respHeaders["content-digest"] = snp.ContentDigest(out)
		}
		var reqSig []byte
		if parsed, perr := snp.ParseSignatureHeaders(r.Header.Values("Signature-Input"), r.Header.Values("Signature")); perr == nil && len(parsed) > 0 {
			reqSig = parsed[0].Raw
		}
		comps := snp.ResponseComponents(status, respHeaders, reqSig, "sig1")
		in, sg, _, err := snp.SignComponents(s.key, "sig1", comps, time.Now().Unix(), "")
		if err == nil {
			hd.Set("Signature-Input", in)
			hd.Set("Signature", sg)
		}
		w.WriteHeader(status)
		if status != 204 && len(out) > 0 {
			_, _ = w.Write(out)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *signedLiveServer) client(t *testing.T) *snpClient {
	t.Helper()
	nodeKey, err := snp.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	c := newSNPClient(s.srv.URL, nodeKey)
	if err := c.pinServer(s.key.JWK); err != nil {
		t.Fatal(err)
	}
	c.mode = "plaintext"
	return c
}

func newLiveTestJob(extra map[string]any) snp.Job {
	args := map[string]any{
		"window_id": "101", "live": true, "format": "jpeg", "quality": 50, "max_width": 320,
	}
	for k, v := range extra {
		args[k] = v
	}
	return snp.Job{ID: "livejob1", Operation: "std.desktop.screenshot", Args: args, TimeoutSec: 30}
}

// TestSNPLiveStreamSendsRequestedRateAndStopsAtMaxFrames drives snpScreenshot
// with live_options {fps:5, max_frames:3}: one job streams 3 frames, paced at
// the requested rate (not back-to-back), and reports frames_sent=3.
func TestSNPLiveStreamSendsRequestedRateAndStopsAtMaxFrames(t *testing.T) {
	srv := newSignedLiveServer(t, func(seq int, body []byte, hdr http.Header) (int, []byte) {
		if ct := hdr.Get("Content-Type"); ct != "image/jpeg" {
			t.Errorf("frame content-type = %q, want image/jpeg", ct)
		}
		if hdr.Get("Node-Frame-Meta") == "" {
			t.Errorf("Node-Frame-Meta missing on seq %d", seq)
		}
		return 204, nil
	})
	s := &snpSession{c: srv.client(t), desktop: newHeadlessDesktop()}
	em := &snpEmitter{s: s, jobID: "livejob1"}
	out, engErr := (&Agent{}).snpScreenshot(context.Background(), s, newLiveTestJob(map[string]any{
		"live_options": map[string]any{"fps": float64(5), "max_frames": float64(3)},
	}), em)
	if engErr != nil {
		t.Fatalf("live screenshot error: %v", engErr)
	}
	if out["live"] != true || out["frames_sent"] != 3 || out["last_frame_seq"] != 3 || out["stopped_reason"] != "max_frames" {
		t.Fatalf("live output = %#v", out)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.seqs) != 3 || srv.seqs[0] != 1 || srv.seqs[1] != 2 || srv.seqs[2] != 3 {
		t.Fatalf("frame seqs = %v, want [1 2 3]", srv.seqs)
	}
}

// TestSNPLiveStreamPacing: fps=10 でも撮影・送信が間に合わないときに
// 過去分を取り戻そうと連射しないこと (10 フレームに下限の時間がかかる)。
func TestSNPLiveStreamPacing(t *testing.T) {
	srv := newSignedLiveServer(t, func(seq int, _ []byte, _ http.Header) (int, []byte) { return 204, nil })
	s := &snpSession{c: srv.client(t), desktop: newHeadlessDesktop()}
	em := &snpEmitter{s: s, jobID: "livejob1"}
	start := time.Now()
	out, engErr := (&Agent{}).snpScreenshot(context.Background(), s, newLiveTestJob(map[string]any{
		"live_options": map[string]any{"fps": float64(10), "max_frames": float64(5)},
	}), em)
	elapsed := time.Since(start)
	if engErr != nil {
		t.Fatalf("live screenshot error: %v", engErr)
	}
	if out["frames_sent"] != 5 {
		t.Fatalf("frames_sent = %v, want 5", out["frames_sent"])
	}
	// 10 fps = 100ms 間隔。5 フレームなら 4 間隔ぶん (400ms) は下回らない。
	if elapsed < 380*time.Millisecond {
		t.Fatalf("5 frames at fps=10 returned in %v: pacing lost", elapsed)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("pacing stalled: %v", elapsed)
	}
}

// TestSNPLiveStreamStopsOnGone closes the live job from the Hub side (410) and
// expects the agent to stop immediately with stopped_reason=live_gone.
func TestSNPLiveStreamStopsOnGone(t *testing.T) {
	srv := newSignedLiveServer(t, func(seq int, _ []byte, _ http.Header) (int, []byte) {
		if seq >= 2 {
			body, _ := json.Marshal(snp.ErrorEnvelope{Error: snp.ErrorObjectFromCode("DAT604", "live job cancelled")})
			return 410, body
		}
		return 204, nil
	})
	s := &snpSession{c: srv.client(t), desktop: newHeadlessDesktop()}
	em := &snpEmitter{s: s, jobID: "livejob2"}
	out, engErr := (&Agent{}).snpScreenshot(context.Background(), s, newLiveTestJob(map[string]any{
		"live_options": map[string]any{"fps": 10, "max_frames": 50},
	}), em)
	if engErr != nil {
		t.Fatalf("live_gone should be a normal stop, got error %v", engErr)
	}
	if out["stopped_reason"] != "live_gone" || out["frames_sent"] != 1 {
		t.Fatalf("live output = %#v", out)
	}
}

// TestSNPLiveStreamCancelledByContext: Hub がポーリングの cancel で渡す jctx
// 終了で止まると cancelled (JOB505) で抜ける。
func TestSNPLiveStreamCancelledByContext(t *testing.T) {
	srv := newSignedLiveServer(t, func(seq int, _ []byte, _ http.Header) (int, []byte) { return 204, nil })
	s := &snpSession{c: srv.client(t), desktop: newHeadlessDesktop()}
	ctx, cancel := context.WithCancel(context.Background())
	em := &snpEmitter{s: s, jobID: "livejob3"}
	go func() {
		time.Sleep(120 * time.Millisecond)
		cancel()
	}()
	out, engErr := (&Agent{}).snpScreenshot(ctx, s, newLiveTestJob(map[string]any{
		"live_options": map[string]any{"fps": 10, "max_frames": 50},
	}), em)
	if engErr == nil || engErr.Object().Code != "JOB505" {
		t.Fatalf("cancelled live error = %v, want JOB505", engErr)
	}
	if out["stopped_reason"] != "cancelled" {
		t.Fatalf("live output = %#v", out)
	}
	if fs, _ := out["frames_sent"].(int); fs < 1 {
		t.Fatalf("expected at least one frame before cancel, got %#v", out)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.seqs) > 10 {
		t.Fatalf("cancelled stream kept sending frames: %d", len(srv.seqs))
	}
}

// TestSingleScreenshotIgnoresLiveOptions: live でない撮影は live_options が
// 付いていても live 配信経路に入らない (ソース上の入口確認)。
func TestSingleScreenshotIgnoresLiveOptions(t *testing.T) {
	src := readRepoFile(t, "cmd/sagent/snp_engine.go")
	mustContain(t, "snp_engine.go", src,
		"if live {",
		"parseLiveOptions(args)",
		"return a.snpLiveStream(ctx, s, job, req, fps, maxFrames, em)",
		"shot, serr := s.desktop.Screenshot(ctx, req)",
	)
}
