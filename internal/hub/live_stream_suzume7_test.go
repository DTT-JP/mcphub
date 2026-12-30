package hub

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

// pushAt sends one live frame after advancing the fake clock by dt (same shape
// as liveNode.push but with an explicit arrival spacing).
func (n *liveNode) pushAt(t *testing.T, jobID string, seq int, dt time.Duration, img []byte, capID string) *sliceRecorder {
	t.Helper()
	n.e.clock.add(dt)
	w := n.d.snpRequest("POST", "/node/v0/jobs/"+jobID+"/live", img, map[string]string{
		"Content-Type": "image/jpeg", "Node-Frame-Seq": strconv.Itoa(seq), "Node-Frame-Meta": snpFrameMeta(capID),
	})
	return &sliceRecorder{Code: w.Code, Header: w.Header().Clone(), Body: w.Body.Bytes()}
}

type sliceRecorder struct {
	Code   int
	Header map[string][]string
	Body   []byte
}

// startLiveJob opens a live session at fps and returns its first job ID.
func startLiveJob(t *testing.T, e *env, d pc, n *liveNode, fps int) (string, string) {
	t.Helper()
	url := "/api/v1/devices/" + d.id + "/windows/101/screenshot?live=1&binary=1&fps=" + strconv.Itoa(fps)
	liveFetch(e, url, nil)
	jobs := n.waitJobs(t, 1)
	return url, jobs[len(jobs)-1]
}

// v0.3.0-Suzume.7: ゼロジッター判定 (now-last < 1s/limit) をトークンバケットに
// 置き換えたので、10 fps 相当の到着揺らぎ (90ms/110ms 交互) では 429 が出ない。
func TestLivePushTokenBucketToleratesArrivalJitter(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	n := startLiveNode(e, d)
	defer n.stop()
	_, job := startLiveJob(t, e, d, n, 10)

	for seq := 1; seq <= 30; seq++ {
		dt := 90 * time.Millisecond
		if seq%2 == 0 {
			dt = 110 * time.Millisecond // 1 秒あたり 10 フレーム相当の揺らぎ
		}
		w := n.pushAt(t, job, seq, dt, []byte("\xff\xd8jitter"), "cap-jit")
		if w.Code != 204 {
			t.Fatalf("frame %d (dt=%v) = %d %s, want 204 (token bucket must absorb jitter)", seq, dt, w.Code, string(w.Body))
		}
	}
}

// v0.3.0-Suzume.7: 60 fps (16ms 間隔) を 1 秒間連続で受け付け、上限を超える
// バーストでは 429 SYS801 + Retry-After: 0 (1 秒ペナルティなし) を返す。
func TestLivePushSustains60FPSAnd429HasMinimalRetryAfter(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	n := startLiveNode(e, d)
	defer n.stop()
	_, job := startLiveJob(t, e, d, n, 60)

	// 16.6ms 間隔 (60 fps) で 60 フレーム = 約 1 秒。既定の rate 70/burst 120 で通る。
	for seq := 1; seq <= 60; seq++ {
		w := n.pushAt(t, job, seq, 16667*time.Microsecond, []byte("\xff\xd8sixty"), "cap-60")
		if w.Code != 204 {
			t.Fatalf("60fps frame %d = %d %s, want 204", seq, w.Code, string(w.Body))
		}
	}

	// バースト枠を小さくして枯渇させる (clock を進めない連打)。
	e.h.db.Exec(`INSERT OR REPLACE INTO settings(key,value,updated_by,updated_at) VALUES('live_screenshot_burst',5,'t',0),('live_screenshot_rate_per_sec',60,'t',0)`)
	e.h.invalidateSettings()
	var got429 *sliceRecorder
	seq := 61
	for i := 0; i < 12 && got429 == nil; i++ {
		w := n.pushAt(t, job, seq, 0, []byte("\xff\xd8burst"), "cap-burst")
		seq++
		if w.Code == 429 {
			got429 = w
			break
		}
		if w.Code != 204 {
			t.Fatalf("burst push = %d %s", w.Code, string(w.Body))
		}
	}
	if got429 == nil {
		t.Fatal("burst beyond the bucket never returned 429")
	}
	ra := ""
	if v := got429.Header["Retry-After"]; len(v) > 0 {
		ra = v[0]
	}
	if ra != "0" {
		t.Fatalf("Retry-After = %q, want \"0\" (minimal; no 1s stall)", ra)
	}
	if !strings.Contains(string(got429.Body), "SYS801") {
		t.Fatalf("429 body = %s, want SYS801 envelope", string(got429.Body))
	}
}

// v0.3.0-Suzume.7: discovery の limits.live_rate_limit_per_sec は設定連動で、
// 既定は 60 fps を余裕で覆う (70)。
func TestDiscoveryAdvertisesLiveRateLimitFromSetting(t *testing.T) {
	e := newEnv(t)
	w := e.raw("GET", "/.well-known/suzume-node", "", nil)
	if w.Code != 200 {
		t.Fatalf("discovery = %d %s", w.Code, w.Body.String())
	}
	var d struct {
		Limits struct {
			LiveRateLimitPerSec int64 `json:"live_rate_limit_per_sec"`
		} `json:"limits"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
		t.Fatalf("discovery JSON: %v", err)
	}
	if d.Limits.LiveRateLimitPerSec != 70 {
		t.Fatalf("limits.live_rate_limit_per_sec = %d, want 70 (default live_screenshot_rate_per_sec)", d.Limits.LiveRateLimitPerSec)
	}
	if d.Limits.LiveRateLimitPerSec < 60 {
		t.Fatalf("advertised live rate %d < 60 fps ceiling", d.Limits.LiveRateLimitPerSec)
	}
	// 設定を変えると広告値も変わる。
	e.h.db.Exec(`INSERT OR REPLACE INTO settings(key,value,updated_by,updated_at) VALUES('live_screenshot_rate_per_sec',90,'t',0)`)
	e.h.invalidateSettings()
	w2 := e.raw("GET", "/.well-known/suzume-node", "", nil)
	var d2 struct {
		Limits struct {
			LiveRateLimitPerSec int64 `json:"live_rate_limit_per_sec"`
		} `json:"limits"`
	}
	if json.Unmarshal(w2.Body.Bytes(), &d2) != nil || d2.Limits.LiveRateLimitPerSec != 90 {
		t.Fatalf("advertised live rate after setting change = %d, want 90 (%s)", d2.Limits.LiveRateLimitPerSec, w2.Body.String())
	}
}

// v0.3.0-Suzume.7: h.setting() はメモリキャッシュされ、putSettings で無効化される。
func TestSettingCacheInvalidatedByPutSettings(t *testing.T) {
	e := newEnv(t)
	if v := e.h.setting("live_screenshot_fps"); v != 5 {
		t.Fatalf("default live_screenshot_fps = %d, want 5", v)
	}
	// DB を直接書き換えても、キャッシュ中は古い値が返る (SELECT しない)。
	e.h.db.Exec(`INSERT OR REPLACE INTO settings(key,value,updated_by,updated_at) VALUES('live_screenshot_fps',9,'t',0)`)
	if v := e.h.setting("live_screenshot_fps"); v != 5 {
		t.Fatalf("cached setting = %d, want 5 (should not hit SQLite every call)", v)
	}
	// putSettings (API) はキャッシュを無効化して新しい値を返す。
	w := e.raw("PUT", "/api/admin/settings", e.admin, []byte(`{"live_screenshot_fps":30}`))
	if w.Code != 200 {
		t.Fatalf("PUT settings = %d %s", w.Code, w.Body.String())
	}
	if v := e.h.setting("live_screenshot_fps"); v != 30 {
		t.Fatalf("setting after putSettings = %d, want 30", v)
	}
}

// v0.3.0-Suzume.7: ライブ中の snp_jobs UPDATE は毎フレームではなく 1 秒に 1 回
// 程度に間引かれ、ジョブ終了時に必ず最新 seq が flush される。
func TestLivePushThrottlesJobRowUpdatesAndFlushesOnFinish(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	n := startLiveNode(e, d)
	defer n.stop()
	_, job := startLiveJob(t, e, d, n, 30)

	// 30ms 間隔で 20 フレーム (0.6 秒)。まだ 1 秒経っていないので DB は未更新。
	for seq := 1; seq <= 20; seq++ {
		if w := n.pushAt(t, job, seq, 30*time.Millisecond, []byte("\xff\xd8thr"), "cap-thr"); w.Code != 204 {
			t.Fatalf("push %d = %d", seq, w.Code)
		}
	}
	var dbSeq int64
	if err := e.h.db.QueryRow(`SELECT live_last_seq FROM snp_jobs WHERE id=?`, job).Scan(&dbSeq); err != nil {
		t.Fatal(err)
	}
	if dbSeq != 0 {
		t.Fatalf("live_last_seq written on every frame (db=%d after 0.6s), want throttled (0)", dbSeq)
	}
	// さらに 1.2 秒ぶん押すと、1 秒に 1 回の書戻しが走る。
	for seq := 21; seq <= 60; seq++ {
		if w := n.pushAt(t, job, seq, 30*time.Millisecond, []byte("\xff\xd8thr"), "cap-thr"); w.Code != 204 {
			t.Fatalf("push %d = %d", seq, w.Code)
		}
	}
	if err := e.h.db.QueryRow(`SELECT live_last_seq FROM snp_jobs WHERE id=?`, job).Scan(&dbSeq); err != nil {
		t.Fatal(err)
	}
	if dbSeq == 0 || dbSeq >= 60 {
		t.Fatalf("throttled live_last_seq = %d, want a periodic flush (0 < seq < 60)", dbSeq)
	}
	// ジョブ終了 (result) で最新 seq が確実に書き戻される。
	n.finish(t, job, "succeeded")
	if err := e.h.db.QueryRow(`SELECT live_last_seq FROM snp_jobs WHERE id=?`, job).Scan(&dbSeq); err != nil {
		t.Fatal(err)
	}
	if dbSeq != 60 {
		t.Fatalf("live_last_seq after finish = %d, want 60 (final flush)", dbSeq)
	}
}

// v0.3.0-Suzume.7: 30 fps 以上で品質未指定なら既定 JPEG 品質を 55 に下げる。
// 品質を明示した場合は尊重する。
func TestLiveHighFPSLowersDefaultJPEGQuality(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	n := startLiveNode(e, d)
	defer n.stop()
	url := "/api/v1/devices/" + d.id + "/windows/101/screenshot"

	liveFetch(e, url+"?live=1&binary=1&fps=60", nil)
	jobs := n.waitJobs(t, 1)
	saa := snpJobArgsOf(t, e, jobs[0])
	if saa["quality"] != float64(55) {
		t.Fatalf("fps=60 default quality = %v, want 55", saa["quality"])
	}
	if code := n.push(t, jobs[0], 1, []byte("\xff\xd8q"), "cap-q"); code != 204 {
		t.Fatalf("push = %d", code)
	}
	e.clock.add(6 * time.Second)
	e.h.liveSweepIdle()

	// 品質を明示した要求はそのまま渡す。
	liveFetch(e, url+"?live=1&binary=1&fps=60&quality=80", nil)
	jobs = n.waitJobs(t, 2)
	saa2 := snpJobArgsOf(t, e, jobs[1])
	if saa2["quality"] != float64(80) {
		t.Fatalf("explicit quality = %v, want 80", saa2["quality"])
	}
	// fps < 30 なら既定品質 (live_screenshot_quality=70) のまま。
	if code := n.push(t, jobs[1], 1, []byte("\xff\xd8q"), "cap-q2"); code != 204 {
		t.Fatalf("push = %d", code)
	}
	e.clock.add(6 * time.Second)
	e.h.liveSweepIdle()
	liveFetch(e, url+"?live=1&binary=1&fps=10", nil)
	jobs = n.waitJobs(t, 3)
	saa3 := snpJobArgsOf(t, e, jobs[2])
	if saa3["quality"] != float64(70) {
		t.Fatalf("fps=10 default quality = %v, want 70", saa3["quality"])
	}
}
