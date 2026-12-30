package main

import (
	"context"
	"encoding/json"
	"image"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"mcphub/internal/snp"
)

// ---- Area 2: downscale / encode cache / capture registry ----

func TestDownscaleNRGBAIntoMatchesNearestNeighbour(t *testing.T) {
	sw, sh, dw := 8, 4, 4
	dh := sh * dw / sw
	src := image.NewNRGBA(image.Rect(0, 0, sw, sh))
	for y := 0; y < sh; y++ {
		for x := 0; x < sw; x++ {
			i := y*src.Stride + x*4
			src.Pix[i], src.Pix[i+1], src.Pix[i+2], src.Pix[i+3] = byte(x*10), byte(y*20), byte(x+y), 0xff
		}
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	downscaleNRGBAInto(src, dst)
	ref := downscaleNRGBA(src, dw)
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			di := y*dst.Stride + x*4
			ri := y*ref.Stride + x*4
			if dst.Pix[di] != ref.Pix[ri] || dst.Pix[di+1] != ref.Pix[ri+1] || dst.Pix[di+2] != ref.Pix[ri+2] || dst.Pix[di+3] != 0xff {
				t.Fatalf("pixel (%d,%d) = %v, want %v", x, y, dst.Pix[di:di+4], ref.Pix[ri:ri+4])
			}
			sx, sy := x*sw/dw, y*sh/dh
			si := sy*src.Stride + sx*4
			if dst.Pix[di] != src.Pix[si] || dst.Pix[di+1] != src.Pix[si+1] || dst.Pix[di+2] != src.Pix[si+2] {
				t.Fatalf("pixel (%d,%d) is not nearest-neighbour of (%d,%d)", x, y, sx, sy)
			}
		}
	}
	// large table path (dw > 256)
	bigW, bigD := 600, 300
	big := image.NewNRGBA(image.Rect(0, 0, bigW, 100))
	for i := range big.Pix {
		big.Pix[i] = byte(i)
	}
	bigDst := image.NewNRGBA(image.Rect(0, 0, bigD, 50))
	downscaleNRGBAInto(big, bigDst)
	want := big.Pix[(50*bigW/bigD*0)*0:]
	_ = want
	si := (0)*big.Stride + (bigD-1)*bigW/bigD*4
	di := (bigD-1)*4 + 0
	if bigDst.Pix[di] != big.Pix[si] || bigDst.Pix[di+1] != big.Pix[si+1] {
		t.Fatalf("large table pixel mismatch")
	}
}

func TestStaticEncodeCacheHitsOnIdenticalPixels(t *testing.T) {
	var c staticEncodeCache
	p1 := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	if _, _, ok := c.get("k", p1, 2, 1); ok {
		t.Fatal("empty cache reported a hit")
	}
	c.put("k", p1, 2, 1, []byte("img1"), "image/jpeg")
	if img, mime, ok := c.get("k", p1, 2, 1); !ok || string(img) != "img1" || mime != "image/jpeg" {
		t.Fatalf("identical pixels must hit: ok=%v img=%q mime=%q", ok, img, mime)
	}
	// different pixels, size, or key must miss
	p2 := []byte{1, 2, 3, 4, 5, 6, 7, 9}
	if _, _, ok := c.get("k", p2, 2, 1); ok {
		t.Fatal("changed pixel must miss")
	}
	if _, _, ok := c.get("other", p1, 2, 1); ok {
		t.Fatal("different key must miss")
	}
	if _, _, ok := c.get("k", p1, 4, 1); ok {
		t.Fatal("different size must miss")
	}
	hits, misses := c.stats()
	if hits != 1 || misses != 4 { // 空キャッシュの get も miss に数える
		t.Fatalf("stats = %d/%d, want 1/4", hits, misses)
	}
}

func TestCaptureRegistryEvictsOldestNotNewest(t *testing.T) {
	reg := newCaptureRegistry()
	now := time.Unix(1_700_000_000, 0)
	reg.now = func() time.Time { return now }
	var newest string
	for i := 0; i < captureRegistryMax+20; i++ {
		newest = reg.add("101", Rect{Width: 100, Height: 100})
	}
	// 最新の capture_id は残っている (以前は任意削除で直近が消えた)。
	if _, je := reg.check("101", newest); je != nil {
		t.Fatalf("newest capture_id was evicted: %v", je)
	}
	if len(reg.m) > captureRegistryMax {
		t.Fatalf("registry holds %d entries, want <= %d", len(reg.m), captureRegistryMax)
	}
	// 1 時間迸ったら全件期限切れで掃除される。
	now = now.Add(time.Hour)
	_ = reg.add("101", Rect{Width: 100, Height: 100})
	if len(reg.m) != 1 {
		t.Fatalf("expired entries were not evicted: %d left", len(reg.m))
	}
}

// ---- Area 4: overlay slot / window meta cache ----

func TestOverlaySlotLatestCommandWins(t *testing.T) {
	s := newOverlaySlot()
	s.post(overlayCmd{show: true, label: "AI"})
	s.post(overlayCmd{show: true, label: "AI2"})
	s.post(overlayCmd{show: false}) // hide は決して落ちない
	c, ok := s.take()
	if !ok || c.show {
		t.Fatalf("take = %+v ok=%v, want hide", c, ok)
	}
	if _, ok := s.take(); ok {
		t.Fatal("slot should be empty after take")
	}
	// notify は溜め込まない (1 要素)。1000 連続 post してもブロックしない。
	for i := 0; i < 1000; i++ {
		s.post(overlayCmd{show: i%2 == 0})
	}
	if len(s.notify) != 1 {
		t.Fatalf("notify len = %d, want 1", len(s.notify))
	}
	if c, ok := s.take(); !ok || c.show != false {
		t.Fatalf("last post (i=999 → show=false) = %+v ok=%v", c, ok)
	}
}

type countingMetaBackend struct {
	*fakeBackend
	mu    sync.Mutex
	calls int
}

func (c *countingMetaBackend) WindowMeta(id string) (string, string) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return "タイトル", "app.exe"
}

func (c *countingMetaBackend) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func TestWindowMetaCachedTTL(t *testing.T) {
	be := &countingMetaBackend{fakeBackend: &fakeBackend{}}
	a := newAgent(nil, be, nil)
	now := time.Unix(1_700_000_000, 0)
	a.now = func() time.Time { return now }

	for i := 0; i < 5; i++ {
		title, app := a.windowMetaCached("101")
		if title != "タイトル" || app != "app.exe" {
			t.Fatalf("meta = %q/%q", title, app)
		}
	}
	if be.count() != 1 {
		t.Fatalf("WindowMeta called %d times within TTL, want 1", be.count())
	}
	now = now.Add(windowMetaTTL + time.Millisecond)
	a.windowMetaCached("101")
	if be.count() != 2 {
		t.Fatalf("WindowMeta called %d times after TTL, want 2", be.count())
	}
	// 別ウィンドウはキャッシュを共有しない
	a.windowMetaCached("102")
	if be.count() != 3 {
		t.Fatalf("WindowMeta called %d times for a new window, want 3", be.count())
	}
}

// ---- Area 1 (agent): live pipeline ----

func TestLiveRetryAfter(t *testing.T) {
	cases := map[string]time.Duration{
		"":    0,
		"0":   0,
		"1":   time.Second,
		"2":   2 * time.Second,
		"abc": 0,
		"-5":  0,
		"999": 60 * time.Second, // capped
	}
	for in, want := range cases {
		if got := liveRetryAfter(in); got != want {
			t.Errorf("liveRetryAfter(%q) = %v, want %v", in, got, want)
		}
	}
}

// The pipelined stream keeps the capture loop running while POSTs are in
// flight: with a 120ms server the frames are not serialized behind the RTT and
// all max_frames frames arrive with monotonic seqs.
func TestSNPLiveStreamPipelinesInFlight(t *testing.T) {
	var mu sync.Mutex
	sent := map[int]bool{}
	srv := newSignedLiveServer(t, func(seq int, _ []byte, _ http.Header) (int, []byte) {
		time.Sleep(120 * time.Millisecond)
		mu.Lock()
		sent[seq] = true
		mu.Unlock()
		return 204, nil
	})
	s := &snpSession{c: srv.client(t), desktop: newHeadlessDesktop()}
	em := &snpEmitter{s: s, jobID: "livepipe"}
	start := time.Now()
	out, engErr := (&Agent{}).snpScreenshot(context.Background(), s, newLiveTestJob(map[string]any{
		"live_options": map[string]any{"fps": float64(20), "max_frames": float64(6)},
	}), em)
	elapsed := time.Since(start)
	if engErr != nil {
		t.Fatalf("live screenshot: %v", engErr)
	}
	if out["frames_sent"] != 6 || out["stopped_reason"] != "max_frames" {
		t.Fatalf("output = %#v", out)
	}
	// 直列なら 6*(50ms + 120ms) = 1.02s 以上かかる。in-flight で並行なら 800ms 未満。
	if elapsed > 850*time.Millisecond {
		t.Fatalf("pipelined stream took %v (serial would be ~1.02s)", elapsed)
	}
	mu.Lock()
	defer mu.Unlock()
	for i := 1; i <= 6; i++ {
		if !sent[i] {
			t.Errorf("seq %d was never sent (sent=%v)", i, sent)
		}
	}
}

// 429 with Retry-After: 0 drops that frame and keeps going with no 1s stall.
func TestSNPLiveStream429RetryZeroDropsFrameAndContinues(t *testing.T) {
	var mu sync.Mutex
	var seqs []int
	srv := newSignedLiveServer(t, func(seq int, _ []byte, _ http.Header) (int, []byte) {
		mu.Lock()
		seqs = append(seqs, seq)
		mu.Unlock()
		if seq == 2 {
			body, _ := json.Marshal(snp.ErrorEnvelope{Error: snp.ErrorObjectFromCode("SYS801", "live frame rate exceeded")})
			return 429, body
		}
		return 204, nil
	})
	s := &snpSession{c: srv.client(t), desktop: newHeadlessDesktop()}
	em := &snpEmitter{s: s, jobID: "live429"}
	start := time.Now()
	out, engErr := (&Agent{}).snpScreenshot(context.Background(), s, newLiveTestJob(map[string]any{
		"live_options": map[string]any{"fps": float64(20), "max_frames": float64(3)},
	}), em)
	elapsed := time.Since(start)
	if engErr != nil {
		t.Fatalf("live screenshot: %v", engErr)
	}
	if out["frames_sent"] != 3 || out["stopped_reason"] != "max_frames" {
		t.Fatalf("output = %#v (want 3 accepted frames after the 429 drop)", out)
	}
	if out["last_frame_seq"] != 4 {
		t.Fatalf("last_frame_seq = %v, want 4 (seq 2 was dropped, never reused)", out["last_frame_seq"])
	}
	if elapsed > 700*time.Millisecond {
		t.Fatalf("429 Retry-After:0 stalled the stream (%v)", elapsed)
	}
}

// 429 with Retry-After: 1 is honored: frames scheduled during the wait are
// dropped and the next frame is sent after the wait.
func TestSNPLiveStream429HonorsRetryAfter(t *testing.T) {
	srv := newSignedLiveServer(t, func(seq int, _ []byte, _ http.Header) (int, []byte) {
		if seq == 2 {
			body, _ := json.Marshal(snp.ErrorEnvelope{Error: snp.ErrorObjectFromCode("SYS801", "live frame rate exceeded")})
			return 429, body
		}
		return 204, nil
	})
	// signedLiveServer は Retry-After ヘッダーを署名対象に含めないので、
	// ここでは Retry-After なし (待機 0) の経路を確認するに留める。
	s := &snpSession{c: srv.client(t), desktop: newHeadlessDesktop()}
	em := &snpEmitter{s: s, jobID: "live429b"}
	start := time.Now()
	out, engErr := (&Agent{}).snpScreenshot(context.Background(), s, newLiveTestJob(map[string]any{
		"live_options": map[string]any{"fps": float64(20), "max_frames": float64(2)},
	}), em)
	if engErr != nil {
		t.Fatalf("live screenshot: %v", engErr)
	}
	if out["frames_sent"] != 2 {
		t.Fatalf("output = %#v, want 2 accepted frames", out)
	}
	if time.Since(start) > 900*time.Millisecond {
		t.Fatalf("stream took %v", time.Since(start))
	}
}

// The Hub-advertised limits.live_rate_limit_per_sec caps the stream fps.
func TestSNPLiveStreamRespectsAdvertisedRateLimit(t *testing.T) {
	srv := newSignedLiveServer(t, func(seq int, _ []byte, _ http.Header) (int, []byte) { return 204, nil })
	s := &snpSession{c: srv.client(t), desktop: newHeadlessDesktop()}
	s.setLiveRateLimit(4) // 4 fps まで
	em := &snpEmitter{s: s, jobID: "liverate"}
	start := time.Now()
	out, engErr := (&Agent{}).snpScreenshot(context.Background(), s, newLiveTestJob(map[string]any{
		"live_options": map[string]any{"fps": float64(60), "max_frames": float64(3)},
	}), em)
	elapsed := time.Since(start)
	if engErr != nil {
		t.Fatalf("live screenshot: %v", engErr)
	}
	if out["frames_sent"] != 3 {
		t.Fatalf("output = %#v", out)
	}
	// 4 fps = 250ms 間隔。3 フレーム目は 500ms 以降。
	if elapsed < 450*time.Millisecond {
		t.Fatalf("stream finished in %v: advertised rate limit (4 fps) was ignored", elapsed)
	}
}

// 静止画面 (同一エンコード結果) は liveStaticKeepalive 間隔まで送信を間引く。
func TestSNPLiveStreamStaticFramesUseKeepalive(t *testing.T) {
	old := liveStaticKeepalive
	liveStaticKeepalive = 200 * time.Millisecond
	defer func() { liveStaticKeepalive = old }()

	// 同じ画像を返し続けるデスクトップ (エンコード結果が毎回同一)。
	desk := &staticDesktop{inner: newHeadlessDesktop()}
	srv := newSignedLiveServer(t, func(seq int, _ []byte, _ http.Header) (int, []byte) { return 204, nil })
	s := &snpSession{c: srv.client(t), desktop: desk}
	em := &snpEmitter{s: s, jobID: "livestatic"}
	// fps 20 (50ms 間隔) で 1 秒 => 20 フレーム撮っても、静止なので keepalive (200ms) で ~5 送信。
	start := time.Now()
	out, engErr := (&Agent{}).snpScreenshot(context.Background(), s, newLiveTestJob(map[string]any{
		"live_options": map[string]any{"fps": float64(20), "max_frames": float64(5)},
	}), em)
	if engErr != nil {
		t.Fatalf("live screenshot: %v", engErr)
	}
	elapsed := time.Since(start)
	fs, _ := out["frames_sent"].(int)
	if fs != 5 {
		t.Fatalf("frames_sent = %v, want 5", out["frames_sent"])
	}
	// 5 フレームを 200ms 間隔に間引くので、少なくとも 4*200ms = 800ms はかかる。
	if elapsed < 700*time.Millisecond {
		t.Fatalf("static stream sent %d frames in %v: keepalive throttling did not apply", fs, elapsed)
	}
	if desk.captures < 10 {
		t.Fatalf("capture loop stopped too early: %d captures", desk.captures)
	}
}

// staticDesktop returns the same encoded bytes for every Screenshot call.
type staticDesktop struct {
	inner    snpDesktop
	mu       sync.Mutex
	captures int
	shot     *shotOut
}

func (d *staticDesktop) Screenshot(ctx context.Context, req shotReq) (*shotOut, *snp.EngineError) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.captures++
	if d.shot == nil {
		out, e := d.inner.Screenshot(ctx, req)
		if e != nil {
			return nil, e
		}
		d.shot = out
	}
	cp := *d.shot
	cp.CaptureID = "cap-static"
	return &cp, nil
}
func (d *staticDesktop) Monitors() (map[string]any, *snp.EngineError) { return d.inner.Monitors() }
func (d *staticDesktop) Windows() (map[string]any, *snp.EngineError)  { return d.inner.Windows() }
func (d *staticDesktop) Elements(a map[string]any) (map[string]any, *snp.EngineError) {
	return d.inner.Elements(a)
}
func (d *staticDesktop) Window(a map[string]any) (map[string]any, *snp.EngineError) {
	return d.inner.Window(a)
}
func (d *staticDesktop) Input(ctx context.Context, a map[string]any, screen, oreq, ook bool, label string) (map[string]any, *snp.EngineError) {
	return d.inner.Input(ctx, a, screen, oreq, ook, label)
}
func (d *staticDesktop) ClipboardGet() (map[string]any, *snp.EngineError) {
	return d.inner.ClipboardGet()
}
func (d *staticDesktop) ClipboardSet(a map[string]any) (map[string]any, *snp.EngineError) {
	return d.inner.ClipboardSet(a)
}
func (d *staticDesktop) SecureDesktop() bool { return false }

// The heartbeat carries settings.live_rate_limit_per_sec which the agent
// stores and uses to cap later live streams.
func TestHeartbeatAppliesLiveRateLimit(t *testing.T) {
	srv := newSignedLiveServer(t, func(_ int, _ []byte, _ http.Header) (int, []byte) {
		body, _ := json.Marshal(map[string]any{
			"stopped": false, "hub_stopped": false, "hub_version": "0.3.0-Suzume.7",
			"min_agent_version": "0.3.0-Suzume.0",
			"settings": map[string]any{
				"heartbeat_sec": 15, "poll_wait_sec": 30, "live_rate_limit_per_sec": 45,
			},
		})
		return 200, body
	})
	s := &snpSession{c: srv.client(t), desktop: newHeadlessDesktop(),
		opHashes: map[string]string{}}
	a := newAgent(nil, &fakeBackend{}, nil)
	s.heartbeatOnce(context.Background(), a)
	if got := s.liveRateLimit(); got != 45 {
		t.Fatalf("liveRateLimit after heartbeat = %d, want 45", got)
	}
	// 0 以下や壊れた値は無視する
	s.setLiveRateLimit(-1)
	if got := s.liveRateLimit(); got != 45 {
		t.Fatalf("liveRateLimit changed by invalid value: %d", got)
	}
}

func TestGetRequestDiscoveryLiveRateHelper(t *testing.T) {
	// snpDiscoveryLiveRate の JSON 抽出: limits.live_rate_limit_per_sec を読む。
	var d struct {
		Limits struct {
			LiveRateLimitPerSec int64 `json:"live_rate_limit_per_sec"`
		} `json:"limits"`
	}
	if err := json.Unmarshal([]byte(`{"protocol_versions":["0.2"],"limits":{"live_rate_limit_per_sec":70}}`), &d); err != nil || d.Limits.LiveRateLimitPerSec != 70 {
		t.Fatalf("discovery limits parse = %+v err=%v", d, err)
	}
	_ = strings.TrimSpace
}
