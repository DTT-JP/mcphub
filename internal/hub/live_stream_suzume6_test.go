package hub

import (
	"bytes"
	"encoding/json"
	"strconv"
	"sync"
	"testing"
	"time"
)

// liveNode plays the SNP Node for continuous live tests: it long-polls the Hub,
// acks screenshot jobs and records the job IDs / SNP args it received.
type liveNode struct {
	e       *env
	d       pc
	mu      sync.Mutex
	jobs    []string
	cancels []string
	args    map[string]map[string]any
	stopCh  chan struct{}
	done    chan struct{}
	once    sync.Once
}

func startLiveNode(e *env, d pc) *liveNode {
	n := &liveNode{e: e, d: d, args: map[string]map[string]any{}, stopCh: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(n.done)
		for {
			select {
			case <-n.stopCh:
				return
			default:
			}
			n.pollOnce()
			time.Sleep(2 * time.Millisecond)
		}
	}()
	return n
}

func (n *liveNode) stop() {
	n.once.Do(func() { close(n.stopCh) })
	<-n.done
}

// waitCancelFor waits until the node has received the Hub's cancel for jobID.
func (n *liveNode) waitCancelFor(t *testing.T, jobID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		n.mu.Lock()
		for _, id := range n.cancels {
			if id == jobID {
				n.mu.Unlock()
				return
			}
		}
		n.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("node never received cancel for %s", jobID)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// waitJobs waits until the fake node has seen at least want screenshot jobs
// and returns the job IDs in arrival order.
func (n *liveNode) waitJobs(t *testing.T, want int) []string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		n.mu.Lock()
		jobs := append([]string(nil), n.jobs...)
		n.mu.Unlock()
		if len(jobs) >= want {
			return jobs
		}
		if time.Now().After(deadline) {
			t.Fatalf("node saw %d live jobs, want %d", len(jobs), want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// push sends one /node/v0/jobs/{id}/live frame (advancing the fake clock past
// the 10/s live rate limit).
func (n *liveNode) push(t *testing.T, jobID string, seq int, img []byte, capID string) int {
	t.Helper()
	n.e.clock.add(150 * time.Millisecond)
	w := n.d.snpRequest("POST", "/node/v0/jobs/"+jobID+"/live", img, map[string]string{
		"Content-Type": "image/jpeg", "Node-Frame-Seq": strconv.Itoa(seq), "Node-Frame-Meta": snpFrameMeta(capID),
	})
	return w.Code
}

// finish posts the SNP job result (succeeded / failed JOB504 / cancelled).
func (n *liveNode) finish(t *testing.T, jobID, state string) {
	t.Helper()
	if code, body := n.finishRaw(jobID, state); code != 204 {
		t.Fatalf("result %s %s = %d %s", jobID, state, code, body)
	}
}

func (n *liveNode) finishRaw(jobID, state string) (int, string) {
	n.e.clock.add(150 * time.Millisecond)
	res := map[string]any{"state": state, "last_seq": 0, "output": map[string]any{
		"live": true, "frames_sent": 1, "last_frame_seq": 1, "stopped_reason": "max_frames",
	}}
	if state == "failed" {
		res["error"] = map[string]any{"code": "JOB504", "name": "JOB_TIMEOUT", "detail": "job timed out"}
	}
	if state == "cancelled" {
		res["error"] = map[string]any{"code": "JOB505", "name": "JOB_CANCELLED"}
	}
	w := n.d.snpRequest("POST", "/node/v0/jobs/"+jobID+"/result", mustMarshal(res), nil)
	return w.Code, w.Body.String()
}

// pollOnce mimics one sagent poll: ack delivered jobs and end cancelled jobs
// (the real agent cancels its streaming loop and posts result cancelled).
func (n *liveNode) pollOnce() {
	n.d.beat()
	w := n.d.snpRequest("GET", "/node/v0/jobs?wait=0", nil, nil)
	if w.Code != 200 {
		return
	}
	var out struct {
		Jobs   []map[string]any `json:"jobs"`
		Cancel []string         `json:"cancel"`
	}
	if json.Unmarshal(w.Body.Bytes(), &out) != nil {
		return
	}
	for _, id := range out.Cancel {
		n.mu.Lock()
		n.cancels = append(n.cancels, id)
		n.mu.Unlock()
		n.finishRaw(id, "cancelled")
	}
	for _, j := range out.Jobs {
		id, _ := j["id"].(string)
		if id == "" {
			continue
		}
		n.d.ack(id, true)
		a, _ := j["args"].(map[string]any)
		n.mu.Lock()
		dup := false
		for _, x := range n.jobs {
			if x == id {
				dup = true
			}
		}
		if !dup {
			n.jobs = append(n.jobs, id)
			n.args[id] = a
		}
		n.mu.Unlock()
	}
}

type liveResp struct {
	code  int
	body  []byte
	ctype string
}

// liveFetch runs one admin live screenshot request in a goroutine.
func liveFetch(e *env, url string, body []byte, headers ...string) <-chan liveResp {
	ch := make(chan liveResp, 1)
	go func() {
		w := e.raw("POST", url, e.admin, body, headers...)
		ch <- liveResp{code: w.Code, body: append([]byte(nil), w.Body.Bytes()...), ctype: w.Header().Get("Content-Type")}
	}()
	return ch
}

func waitLiveResp(t *testing.T, ch <-chan liveResp) liveResp {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(4 * time.Second):
		t.Fatal("live screenshot request did not return")
		return liveResp{}
	}
}

func snpJobArgsOf(t *testing.T, e *env, jobID string) map[string]any {
	t.Helper()
	var raw string
	if err := e.h.db.QueryRow(`SELECT args FROM snp_jobs WHERE id=?`, jobID).Scan(&raw); err != nil {
		t.Fatalf("snp_jobs args of %s: %v", jobID, err)
	}
	var a map[string]any
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		t.Fatalf("snp args JSON: %v %s", err, raw)
	}
	return a
}

// 視聴セッション中は 1 ジョブで連続配信し、複数リクエストが同じジョブを
// 使い回す。古いフレームは溜めず、未配信の最新フレームをすぐ返す。
func TestContinuousLiveReusesOneJobAndServesLatestFrame(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	n := startLiveNode(e, d)
	defer n.stop()
	url := "/api/v1/devices/" + d.id + "/windows/101/screenshot"

	img1 := []byte("\xff\xd8first")
	img5 := []byte("\xff\xd8f5")

	// 1 回目: fps=8 を要求。ジョブには連続配信用の live_options が載る。
	r1ch := liveFetch(e, url+"?live=1&binary=1&fps=8", nil)
	jobs := n.waitJobs(t, 1)
	job1 := jobs[0]
	saa := snpJobArgsOf(t, e, job1)
	lo, _ := saa["live_options"].(map[string]any)
	if lo == nil || lo["fps"] != float64(8) || lo["max_frames"] != float64(8*liveJobStreamSec) {
		t.Fatalf("live_options = %#v, want fps=8 max_frames=%d", lo, 8*liveJobStreamSec)
	}
	if saa["live"] != true || saa["quality"] != float64(70) || saa["max_width"] != float64(1280) {
		t.Fatalf("snp live args = %#v", saa)
	}
	var timeoutSec int64
	e.h.db.QueryRow(`SELECT timeout_sec FROM snp_jobs WHERE id=?`, job1).Scan(&timeoutSec)
	if timeoutSec != int64(liveJobStreamSec+liveJobTimeoutSlackSec) {
		t.Fatalf("live job timeout_sec = %d, want %d", timeoutSec, liveJobStreamSec+liveJobTimeoutSlackSec)
	}
	if code := n.push(t, job1, 1, img1, "cap-1"); code != 204 {
		t.Fatalf("push seq1 = %d", code)
	}
	r1 := waitLiveResp(t, r1ch)
	if r1.code != 200 || !bytes.Equal(r1.body, img1) {
		t.Fatalf("first frame = %d %q", r1.code, r1.body)
	}

	// 視聴者が取りに来ない間に 4 フレーム進む (2..5)。古いフレームは捨てられ、
	// 次のリクエストには最新 (5 番目) がすぐ返る。
	for seq := 2; seq <= 5; seq++ {
		if code := n.push(t, job1, seq, []byte("\xff\xd8f"+strconv.Itoa(seq)), "cap-"+strconv.Itoa(seq)); code != 204 {
			t.Fatalf("push seq%d = %d", seq, code)
		}
	}
	r2 := waitLiveResp(t, liveFetch(e, url+"?live=1&binary=1&fps=8", nil))
	if r2.code != 200 || !bytes.Equal(r2.body, img5) {
		t.Fatalf("second frame should be the latest (seq5) = %d %q", r2.code, r2.body)
	}

	// 3 回目: 新しい 6 番目が届くのを待って返す (同じジョブ)。
	r3ch := liveFetch(e, url+"?live=1&binary=1&fps=8", nil)
	time.Sleep(30 * time.Millisecond)
	select {
	case r := <-r3ch:
		t.Fatalf("third request returned before a new frame arrived: %d %q", r.code, r.body)
	default:
	}
	img6 := []byte("\xff\xd8sixth")
	if code := n.push(t, job1, 6, img6, "cap-6"); code != 204 {
		t.Fatalf("push seq6 = %d", code)
	}
	r3 := waitLiveResp(t, r3ch)
	if r3.code != 200 || !bytes.Equal(r3.body, img6) {
		t.Fatalf("third frame = %d %q", r3.code, r3.body)
	}

	// 3 リクエストすべてが同じ 1 ジョブで賄われた。
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.jobs) != 1 {
		t.Fatalf("viewer requests spawned %d jobs, want 1 continuous job: %v", len(n.jobs), n.jobs)
	}
}

// ジョブが max_frames で正常終了しても、待っているリクエストが同じセッションの
// まま次の連続ジョブを自動で張り直し、視聴は切れない。
func TestContinuousLiveReissuesNextJobOnMaxFrames(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	n := startLiveNode(e, d)
	defer n.stop()
	url := "/api/v1/devices/" + d.id + "/windows/101/screenshot"

	img1 := []byte("\xff\xd8one")
	r1ch := liveFetch(e, url+"?live=1&binary=1", nil)
	job1 := n.waitJobs(t, 1)[0]
	if code := n.push(t, job1, 1, img1, "cap-1"); code != 204 {
		t.Fatalf("push = %d", code)
	}
	if r1 := waitLiveResp(t, r1ch); r1.code != 200 || !bytes.Equal(r1.body, img1) {
		t.Fatalf("first frame = %d %q", r1.code, r1.body)
	}

	// 2 回目のリクエストが次のフレームを待っている間に、1 つめのジョブが
	// max_frames に達して succeeded で終わる。
	r2ch := liveFetch(e, url+"?live=1&binary=1", nil)
	time.Sleep(30 * time.Millisecond)
	n.finish(t, job1, "succeeded")

	jobs := n.waitJobs(t, 2)
	job2 := jobs[1]
	img2 := []byte("\xff\xd8two")
	if code := n.push(t, job2, 1, img2, "cap-2"); code != 204 {
		t.Fatalf("push job2 = %d", code)
	}
	r2 := waitLiveResp(t, r2ch)
	if r2.code != 200 || !bytes.Equal(r2.body, img2) {
		t.Fatalf("reissued job frame = %d %q", r2.code, r2.body)
	}
	// 張り直しは同じ条件 (window/format/quality/max_width/fps) で行われる。
	saa := snpJobArgsOf(t, e, job2)
	if saa["window_id"] != "101" || saa["live"] != true {
		t.Fatalf("reissued job args = %#v", saa)
	}
	if lo, _ := saa["live_options"].(map[string]any); lo == nil || lo["fps"] != float64(liveDefaultFPS) {
		t.Fatalf("reissued live_options = %#v", saa["live_options"])
	}
}

// ジョブがタイムアウト (JOB504) で終わっても視聴は死なず、次の連続ジョブへ
// 自動で張り直す。権限なし等の本物の失敗は利用者に返す。
func TestContinuousLiveReissuesAfterJobTimeout(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	n := startLiveNode(e, d)
	defer n.stop()
	url := "/api/v1/devices/" + d.id + "/windows/101/screenshot"

	r1ch := liveFetch(e, url+"?live=1&binary=1", nil)
	job1 := n.waitJobs(t, 1)[0]
	if code := n.push(t, job1, 1, []byte("\xff\xd8a"), "cap-a"); code != 204 {
		t.Fatalf("push = %d", code)
	}
	waitLiveResp(t, r1ch)

	r2ch := liveFetch(e, url+"?live=1&binary=1", nil)
	time.Sleep(30 * time.Millisecond)
	n.finish(t, job1, "failed") // JOB504 timeout

	jobs := n.waitJobs(t, 2)
	job2 := jobs[1]
	img := []byte("\xff\xd8b")
	if code := n.push(t, job2, 1, img, "cap-b"); code != 204 {
		t.Fatalf("push job2 = %d", code)
	}
	r2 := waitLiveResp(t, r2ch)
	if r2.code != 200 || !bytes.Equal(r2.body, img) {
		t.Fatalf("after timeout reissue = %d %q", r2.code, r2.body)
	}
}

// 視聴者が来なくなったセッションは liveSweepIdle が畳み、ジョブを止める
// (旧 jobs=cancelled + snp_jobs.cancel=1)。待機中のリクエストがあるセッションは
// 畳まない。
func TestContinuousLiveIdleSweepCancelsJob(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	n := startLiveNode(e, d)
	defer n.stop()
	url := "/api/v1/devices/" + d.id + "/windows/101/screenshot"

	r1ch := liveFetch(e, url+"?live=1&binary=1", nil)
	job1 := n.waitJobs(t, 1)[0]
	if code := n.push(t, job1, 1, []byte("\xff\xd8x"), "cap-x"); code != 204 {
		t.Fatalf("push = %d", code)
	}
	waitLiveResp(t, r1ch)

	// 待機中のリクエストがあるうちは、時間が経っても畳まない。
	r2ch := liveFetch(e, url+"?live=1&binary=1", nil)
	time.Sleep(30 * time.Millisecond)
	e.clock.add(10 * time.Second)
	e.h.liveSweepIdle()
	var st1 string
	e.h.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, job1).Scan(&st1)
	if st1 != "running" {
		t.Fatalf("session with a waiting viewer must not be swept (job state=%s)", st1)
	}
	if code := n.push(t, job1, 2, []byte("\xff\xd8y"), "cap-y"); code != 204 {
		t.Fatalf("push while watched = %d", code)
	}
	if r2 := waitLiveResp(t, r2ch); r2.code != 200 {
		t.Fatalf("watched frame = %d %q", r2.code, r2.body)
	}

	// 視聴者が来なくなって 5 秒を過ぎたら掃除で畳む。
	e.clock.add(6 * time.Second)
	e.h.liveSweepIdle()
	var st string
	if err := e.h.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, job1).Scan(&st); err != nil || st != "cancelled" {
		t.Fatalf("idle job state = %q (%v), want cancelled", st, err)
	}
	var cancel int
	e.h.db.QueryRow(`SELECT cancel FROM snp_jobs WHERE id=?`, job1).Scan(&cancel)
	if cancel == 0 {
		t.Fatalf("idle snp job cancel = %d, want cancel requested for the node", cancel)
	}
	n.waitCancelFor(t, job1)
	if code := n.push(t, job1, 3, []byte("\xff\xd8z"), "cap-z"); code != 410 {
		t.Fatalf("push after idle cancel = %d, want 410", code)
	}
	e.h.liveMu.Lock()
	left := len(e.h.liveByKey)
	e.h.liveMu.Unlock()
	if left != 0 {
		t.Fatalf("idle sweep left %d sessions", left)
	}
}

// ウィンドウ切替 (別ターゲット) では前のセッションを畳んでジョブを止め、
// 新しいウィンドウで連続ジョブを始める。
func TestContinuousLiveWindowSwitchCancelsOldJob(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	n := startLiveNode(e, d)
	defer n.stop()
	url101 := "/api/v1/devices/" + d.id + "/windows/101/screenshot"
	url102 := "/api/v1/devices/" + d.id + "/windows/102/screenshot"

	r1ch := liveFetch(e, url101+"?live=1&binary=1", nil)
	job1 := n.waitJobs(t, 1)[0]
	if code := n.push(t, job1, 1, []byte("\xff\xd8w1"), "cap-w1"); code != 204 {
		t.Fatalf("push = %d", code)
	}
	waitLiveResp(t, r1ch)

	r2ch := liveFetch(e, url102+"?live=1&binary=1", nil)
	jobs := n.waitJobs(t, 2)
	job2 := jobs[1]
	saa := snpJobArgsOf(t, e, job2)
	if saa["window_id"] != "102" {
		t.Fatalf("new job window_id = %v, want 102", saa["window_id"])
	}
	var st1 string
	e.h.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, job1).Scan(&st1)
	var cancel1 int
	e.h.db.QueryRow(`SELECT cancel FROM snp_jobs WHERE id=?`, job1).Scan(&cancel1)
	if st1 != "cancelled" || cancel1 == 0 {
		t.Fatalf("old window job after switch: state=%q snp.cancel=%d, want cancelled with cancel requested", st1, cancel1)
	}
	n.waitCancelFor(t, job1)
	if code := n.push(t, job1, 2, []byte("\xff\xd8stale"), "cap-stale"); code != 410 {
		t.Fatalf("push to cancelled job = %d, want 410", code)
	}
	img2 := []byte("\xff\xd8w2")
	if code := n.push(t, job2, 1, img2, "cap-w2"); code != 204 {
		t.Fatalf("push job2 = %d", code)
	}
	if r2 := waitLiveResp(t, r2ch); r2.code != 200 || !bytes.Equal(r2.body, img2) {
		t.Fatalf("switched frame = %d %q", r2.code, r2.body)
	}
}

// fps は要求値が live_options に載る (1..60、v0.3.0-Suzume.7 で上限 60)。
// 未指定は設定の既定 (5)、範囲外・不正値は 400。body の fps も受け付ける。
func TestContinuousLiveFPSOptionsAndValidation(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	n := startLiveNode(e, d)
	defer n.stop()
	url := "/api/v1/devices/" + d.id + "/windows/101/screenshot"

	for _, tc := range []struct {
		name    string
		query   string
		body    string
		wantFPS float64
		wantMax float64
	}{
		{"default fps follows setting", "?live=1", "", float64(liveDefaultFPS), float64(liveDefaultFPS * liveJobStreamSec)},
		{"query fps requested", "?live=1&fps=7", "", 7, float64(7 * liveJobStreamSec)},
		{"query fps 25", "?live=1&fps=25", "", 25, float64(25 * liveJobStreamSec)},
		{"query fps 60 (ceiling)", "?live=1&fps=60", "", 60, float64(60 * liveJobStreamSec)},
		{"body fps requested", "", `{"live":true,"binary":true,"fps":8}`, 8, float64(8 * liveJobStreamSec)},
	} {
		before := len(n.jobs)
		rch := liveFetch(e, url+tc.query, []byte(tc.body))
		jobs := n.waitJobs(t, before+1)
		job := jobs[len(jobs)-1]
		saa := snpJobArgsOf(t, e, job)
		lo, _ := saa["live_options"].(map[string]any)
		if lo == nil || lo["fps"] != tc.wantFPS || lo["max_frames"] != tc.wantMax {
			t.Errorf("%s: live_options = %#v, want fps=%v max_frames=%v", tc.name, lo, tc.wantFPS, tc.wantMax)
		}
		if code := n.push(t, job, 1, []byte("\xff\xd8fps"), "cap-fps"); code != 204 {
			t.Fatalf("%s: push = %d", tc.name, code)
		}
		if r := waitLiveResp(t, rch); r.code != 200 {
			t.Errorf("%s: request = %d %s", tc.name, r.code, r.body)
		}
		// テストの応答を確認するためにセッションを畳む (次のケースは新規ジョブ)。
		e.clock.add(6 * time.Second)
		e.h.liveSweepIdle()
	}

	for _, q := range []string{"?live=1&fps=abc", "?live=1&fps=-1", "?live=1&fps=61", "?live=1&fps=500"} {
		if w := e.raw("POST", url+q, e.admin, nil); w.Code != 400 {
			t.Errorf("POST %s = %d, want 400 (%s)", q, w.Code, w.Body.String())
		}
	}
}
