package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

const agentVersion = "0.3.0-Suzume.7"

// exitError はコマンドが 0 以外で終わったことを表す。
type exitError struct{ code int }

func (e *exitError) Error() string { return fmt.Sprintf("exit code %d", e.code) }

type execResult struct {
	stdout   []byte
	exitCode *int
}

// emitter は events を seq 1 から順に送る。
type emitter struct {
	c     *client
	jobID string
	mu    sync.Mutex
	seq   int64
}

func (e *emitter) nextSeq() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seq++
	return e.seq
}

func (e *emitter) send(payload map[string]any) error {
	payload["seq"] = e.nextSeq()
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var last error
	for try := 0; try < 3; try++ {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := e.c.event(ctx, e.jobID, b)
		cancel()
		if err == nil {
			return nil
		}
		last = err
		if he, ok := err.(*httpErr); ok && he.Status >= 400 && he.Status < 500 && he.Status != 429 {
			return err // 409(実行中でない)などは繰り返しても同じ
		}
		time.Sleep(time.Duration(try+1) * 300 * time.Millisecond)
	}
	return last
}

func (e *emitter) stream(stream string, data []byte) {
	if len(data) == 0 {
		return
	}
	e.send(map[string]any{"state": "running", "stream": stream, "data": data})
}

func (e *emitter) finish(state string, stdout []byte, stderr *jobError, exit *int) {
	p := map[string]any{"state": state}
	if len(stdout) > 0 {
		p["stream"] = "stdout"
		p["data"] = stdout
	}
	if stderr != nil {
		b, _ := json.Marshal(stderr)
		p["stream"] = "stderr"
		p["data"] = b
	}
	if exit != nil {
		p["exit_code"] = *exit
	}
	e.send(p)
}

// Agent はポーリングと仕事の実行を受け持つ。
type Agent struct {
	c        *client
	backend  Backend
	fs       fileOps
	captures *captureRegistry
	log      *log.Logger

	mu          sync.Mutex
	running     map[string]context.CancelFunc
	cancelled   map[string]time.Time
	localStop   bool
	hubStop     bool
	lastContact time.Time
	settings    heartbeatSettings

	// Hub の版と Agent 互換下限 (heartbeat 応答から更新)
	hubVersion      string
	minAgentVersion string

	now     func() time.Time
	sysInfo func() (cpu float64, memUsed, memTotal int64)

	// ウィンドウのタイトル/アプリ名の短い TTL キャッシュ (ライブ配信で毎フレーム
	// WindowMeta を呼んでプロセス照会しないようにする)。
	metaMu    sync.Mutex
	metaCache map[string]windowMetaEntry
	metaTTL   time.Duration

	// Suzume Node Protocol v0.2 session (sagent runtime)
	snp *snpSession
}

type windowMetaEntry struct {
	title, app string
	at         time.Time
}

// setHubVersions は heartbeat 応答の Hub 版・Agent 互換下限を記録する。
func (a *Agent) setHubVersions(hubVer, minAgent string) {
	a.mu.Lock()
	a.hubVersion, a.minAgentVersion = hubVer, minAgent
	a.mu.Unlock()
}

// hubVersionInfo は Hub の版と Agent 互換下限を返す。
func (a *Agent) hubVersionInfo() (hubVer, minAgent string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hubVersion, a.minAgentVersion
}

// agentVersionOutdated は Hub が示す Agent 互換下限より古いかどうかを返す。
func (a *Agent) agentVersionOutdated() bool {
	_, minAgent := a.hubVersionInfo()
	return minAgent != "" && semverLess(agentVersion, minAgent)
}

func parseSemver(s string) [3]int {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	var out [3]int
	for i, part := range strings.SplitN(s, ".", 3) {
		n, _ := strconv.Atoi(part)
		if i < 3 {
			out[i] = n
		}
	}
	return out
}

// semverLess は v 付き/なしの x.y.z を比べ、a < b なら true。
func semverLess(a, b string) bool {
	va, vb := parseSemver(a), parseSemver(b)
	for i := 0; i < 3; i++ {
		if va[i] != vb[i] {
			return va[i] < vb[i]
		}
	}
	return false
}

type heartbeatSettings struct {
	OfflineStopSec     int64
	PollSec            int64
	JobOutputMaxBytes  int64
	ScreenshotMaxBytes int64
	DeviceFileMaxBytes int64
	TransferMaxBytes   int64
	TransferTimeoutSec int64
}

func defaultSettings() heartbeatSettings {
	return heartbeatSettings{OfflineStopSec: 30, PollSec: 25, JobOutputMaxBytes: 10 << 20,
		ScreenshotMaxBytes: 20 << 20, DeviceFileMaxBytes: 8 << 20, TransferMaxBytes: 1 << 30, TransferTimeoutSec: 1800}
}

func newAgent(c *client, backend Backend, lg *log.Logger) *Agent {
	if lg == nil {
		lg = log.New(io.Discard, "", 0)
	}
	a := &Agent{c: c, backend: backend, captures: newCaptureRegistry(), log: lg,
		running: map[string]context.CancelFunc{}, cancelled: map[string]time.Time{},
		settings: defaultSettings(), now: time.Now, sysInfo: defaultSysInfo}
	a.lastContact = a.now()
	return a
}

func (a *Agent) Touch() {
	a.mu.Lock()
	a.lastContact = a.now()
	a.mu.Unlock()
}

func (a *Agent) online() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	limit := time.Duration(a.settings.OfflineStopSec) * time.Second
	if limit <= 0 {
		limit = 30 * time.Second
	}
	return a.now().Sub(a.lastContact) <= limit
}

func (a *Agent) isStopped() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.localStop || a.hubStop
}

// localStopActive reports whether the local pause (tray / status window) is on.
func (a *Agent) localStopActive() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.localStop
}

// SetLocalStop はトレイの「停止/再開」。
func (a *Agent) SetLocalStop(stop bool) {
	a.mu.Lock()
	a.localStop = stop
	a.mu.Unlock()
}

// SetHubStop は heartbeat の応答 stopped。true なら即座に画面操作を止める。
func (a *Agent) SetHubStop(stop bool) {
	a.mu.Lock()
	a.hubStop = stop
	a.mu.Unlock()
	if stop {
		a.CancelAll() // 実行中の画面操作も打ち切る
	}
}

func (a *Agent) applySettings(m map[string]int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	set := func(key string, dst *int64, min, max int64) {
		if v, ok := m[key]; ok && v >= min && v <= max {
			*dst = v
		}
	}
	set("agent_offline_stop_sec", &a.settings.OfflineStopSec, 10, 300)
	set("agent_poll_sec", &a.settings.PollSec, 5, 60)
	set("job_output_max_bytes", &a.settings.JobOutputMaxBytes, 65536, 52428800)
	set("screenshot_max_bytes", &a.settings.ScreenshotMaxBytes, 1048576, 31457280)
	set("device_file_max_bytes", &a.settings.DeviceFileMaxBytes, 65536, 20971520)
	set("transfer_max_bytes", &a.settings.TransferMaxBytes, 1048576, 10737418240)
	set("transfer_timeout_sec", &a.settings.TransferTimeoutSec, 60, 7200)
}

func (a *Agent) maxScreenshotBytes() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.settings.ScreenshotMaxBytes
}

func (a *Agent) maxDeviceFileBytes() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.settings.DeviceFileMaxBytes
}

func (a *Agent) maxTransferBytes() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.settings.TransferMaxBytes
}

func (a *Agent) offlineStopSec() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.settings.OfflineStopSec
}

func (a *Agent) heartbeatInterval() time.Duration {
	iv := time.Duration(a.offlineStopSec()) * time.Second / 3
	if iv < 2*time.Second {
		iv = 2 * time.Second
	}
	if iv > 20*time.Second {
		iv = 20 * time.Second
	}
	return iv
}

// Cancel は実行中の仕事を止める。まだ届いていない仕事への指示は覚えておく。
func (a *Agent) Cancel(id string) {
	a.mu.Lock()
	cancel, ok := a.running[id]
	if !ok {
		a.cancelled[id] = a.now()
		if len(a.cancelled) > 256 {
			for k := range a.cancelled {
				delete(a.cancelled, k)
				break
			}
		}
	}
	a.mu.Unlock()
	if ok {
		cancel()
	}
}

func (a *Agent) CancelAll() {
	a.mu.Lock()
	var fns []context.CancelFunc
	for _, f := range a.running {
		fns = append(fns, f)
	}
	a.mu.Unlock()
	for _, f := range fns {
		f()
	}
}

func (a *Agent) takeCancelled(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.cancelled[id]; ok {
		delete(a.cancelled, id)
		return true
	}
	return false
}

// Run は heartbeat と poll のループ。ctx が終わるまで動く。
func (a *Agent) Run(ctx context.Context) error {
	go a.heartbeatLoop(ctx)
	backoff := time.Second
	for ctx.Err() == nil {
		pctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		resp, err := a.c.poll(pctx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			a.log.Printf("poll: %v", err)
			sleepCtx(ctx, backoff)
			if backoff < 15*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		a.Touch()
		if resp == nil {
			continue
		}
		for _, id := range resp.Cancel {
			a.Cancel(id)
		}
		for _, j := range resp.Jobs {
			go a.runJob(ctx, j)
		}
	}
	a.CancelAll()
	return ctx.Err()
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (a *Agent) heartbeatLoop(ctx context.Context) {
	for {
		a.heartbeatOnce(ctx)
		sleepCtx(ctx, a.heartbeatInterval())
		if ctx.Err() != nil {
			return
		}
	}
}

func (a *Agent) heartbeatOnce(ctx context.Context) {
	cpu, used, total := a.sysInfo()
	hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res, err := a.c.heartbeat(hctx, heartbeatBody{Version: agentVersion, Stopped: a.isStopped(), CPU: cpu, MemUsed: used, MemTotal: total})
	if err != nil {
		if ctx.Err() == nil {
			a.log.Printf("heartbeat: %v", err)
		}
		return
	}
	a.Touch()
	a.setHubStopOnly(res.Stopped)
	a.setHubVersions(res.HubVersion, res.MinAgentVersion)
	a.applySettings(res.Settings)
}

// setHubStopOnly は heartbeat の応答を反映するだけ(画面操作の実行中ジョブは Hub 側が cancel で止める)。
func (a *Agent) setHubStopOnly(stop bool) {
	a.mu.Lock()
	a.hubStop = stop
	a.mu.Unlock()
}

func (a *Agent) runJob(parent context.Context, j job) {
	em := &emitter{c: a.c, jobID: j.ID}
	if a.takeCancelled(j.ID) {
		em.finish("cancelled", nil, jobErr("cancelled", "中止しました"), nil)
		return
	}
	timeout := time.Duration(j.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 12 * time.Hour
	}
	jctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	a.mu.Lock()
	a.running[j.ID] = cancel
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.running, j.ID)
		a.mu.Unlock()
		cancel()
	}()

	res, err := a.execute(jctx, j, em)
	state := "succeeded"
	var stdout []byte
	var exit *int
	var stderr *jobError
	if res != nil {
		stdout = res.stdout
		exit = res.exitCode
	}
	switch {
	case parent.Err() != nil || errors.Is(jctx.Err(), context.Canceled):
		state, stdout = "cancelled", nil
		stderr = jobErr("cancelled", "中止しました")
	case jctx.Err() == context.DeadlineExceeded:
		state, stdout = "failed", nil
		stderr = jobErr("timeout", "時間切れで止めました")
	case err != nil:
		var ee *exitError
		if errors.As(err, &ee) {
			state, stdout = "failed", nil
			exit = &ee.code
		} else {
			state, stdout = "failed", nil
			stderr = asJobError(err)
		}
	case exit != nil && *exit != 0:
		state, stdout = "failed", nil
	}
	em.finish(state, stdout, stderr, exit)
}

func (a *Agent) execute(ctx context.Context, j job, em *emitter) (*execResult, error) {
	switch j.Kind {
	case "windows":
		ws, err := a.windowsList()
		if err != nil {
			return nil, err
		}
		if ws == nil {
			ws = []Window{}
		}
		b, err := json.Marshal(ws)
		return &execResult{stdout: b}, err
	case "screenshot":
		opts, je := normalizeCaptureOptsMode(strArg(j.Args, "format"), int(numArg(j.Args, "quality", 0)), int(numArg(j.Args, "max_width", 0)), strArg(j.Args, "capture_mode"))
		if je != nil {
			return nil, je
		}
		c, err := a.screenshotWithOpts(strArg(j.Args, "window_id"), opts)
		if err != nil {
			return nil, err
		}
		if boolArg(j.Args, "live") {
			uctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := a.c.uploadLive(uctx, j.ID, c)
			cancel()
			if err != nil {
				return nil, asJobError(err)
			}
			return &execResult{stdout: []byte("{}")}, nil
		}
		b, _ := json.Marshal(c)
		return &execResult{stdout: b}, nil
	case "clipboard_get":
		res, err := a.clipboardGet()
		if err != nil {
			return nil, err
		}
		b, _ := json.Marshal(res)
		return &execResult{stdout: b}, nil
	case "clipboard_set":
		if err := a.clipboardSet(strArg(j.Args, "text")); err != nil {
			return nil, err
		}
		return &execResult{stdout: []byte("{}")}, nil
	case "window_elements":
		els, err := a.windowElements(strArg(j.Args, "window_id"))
		if err != nil {
			return nil, err
		}
		if els == nil {
			els = []UIElement{}
		}
		b, err := json.Marshal(els)
		return &execResult{stdout: b}, err
	case "input":
		wid := strArg(j.Args, "window_id")
		title, app := a.backend.WindowMeta(wid)
		if hasBatchInput(j.Args) {
			if err := a.inputBatchOp(ctx, j.Args); err != nil {
				return nil, err
			}
			return &execResult{stdout: a.windowMetaJSON(wid, title, app)}, nil
		}
		op, err := parseInputOp(j.Args)
		if err != nil {
			return nil, err
		}
		if err := a.inputOp(op); err != nil {
			return nil, err
		}
		return &execResult{stdout: a.windowMetaJSON(wid, title, app)}, nil
	case "window_state":
		op, err := parseWindowStateOp(j.Args)
		if err != nil {
			return nil, err
		}
		title, app := a.backend.WindowMeta(op.WindowID)
		if err := a.windowStateOp(op); err != nil {
			return nil, err
		}
		return &execResult{stdout: a.windowMetaJSON(op.WindowID, title, app)}, nil
	case "command":
		return a.runCommandJob(ctx, j, em)
	case "file_read":
		max := int64(numArg(j.Args, "max_bytes", float64(a.maxDeviceFileBytes())))
		res, err := a.fs.Read(strArg(j.Args, "path"), max)
		if err != nil {
			return nil, err
		}
		b, _ := json.Marshal(res)
		return &execResult{stdout: b}, nil
	case "file_write":
		data, err := base64.StdEncoding.DecodeString(strArg(j.Args, "data"))
		if err != nil {
			return nil, jobErr("bad_args", "data が base64 ではありません")
		}
		sha, size, err := a.fs.Write(strArg(j.Args, "path"), data, strArg(j.Args, "if_match"))
		if err != nil {
			return nil, err
		}
		b, _ := json.Marshal(map[string]any{"sha256": sha, "size": size})
		return &execResult{stdout: b}, nil
	case "file_delete":
		if err := a.fs.Delete(strArg(j.Args, "path")); err != nil {
			return nil, err
		}
		return &execResult{stdout: []byte("{}")}, nil
	case "file_push":
		return a.pushJob(ctx, j)
	case "file_pull":
		return a.pullJob(ctx, j)
	}
	return nil, jobErr("bad_args", "知らない kind です: "+j.Kind)
}

func (a *Agent) windowMetaJSON(windowID, title, app string) []byte {
	m := map[string]string{}
	if windowID != "" {
		m["window_id"] = windowID
	}
	if title != "" {
		m["window_title"] = title
	}
	if app != "" {
		m["app"] = app
	}
	b, _ := json.Marshal(m)
	return b
}

func (a *Agent) runCommandJob(ctx context.Context, j job, em *emitter) (*execResult, error) {
	req := CommandReq{Command: strArg(j.Args, "command"), Cwd: strArg(j.Args, "cwd"), Elevated: boolArg(j.Args, "elevated")}
	if req.Command == "" || len(req.Command) > 32768 || len(req.Cwd) > 4096 {
		return nil, jobErr("bad_args", "command か cwd が不正です")
	}
	if req.Cwd != "" {
		norm, err := ValidatePath(req.Cwd)
		if err != nil {
			return nil, err
		}
		req.Cwd = norm
	}
	var mu sync.Mutex
	emit := func(stream string, data []byte) {
		mu.Lock()
		defer mu.Unlock()
		em.stream(stream, data)
	}
	code, err := a.backend.Command(ctx, req, emit)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if code != 0 {
		return &execResult{exitCode: &code}, &exitError{code: code}
	}
	return &execResult{}, nil
}

func (a *Agent) pushJob(ctx context.Context, j job) (*execResult, error) {
	max := int64(numArg(j.Args, "max_bytes", float64(a.maxTransferBytes())))
	f, size, err := a.fs.OpenPushSource(strArg(j.Args, "path"), max)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	r := io.TeeReader(io.LimitReader(f, size), h)
	if err := a.c.upload(ctx, j.ID, r, size); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, jobErr("io_error", "Hubへ送れません: "+err.Error())
	}
	if _, err := io.Copy(io.Discard, r); err != nil {
		return nil, jobErr("io_error", "ファイルを読み切れません")
	}
	b, _ := json.Marshal(map[string]any{"sha256": hex.EncodeToString(h.Sum(nil)), "size": size})
	return &execResult{stdout: b}, nil
}

func (a *Agent) pullJob(ctx context.Context, j job) (*execResult, error) {
	path := strArg(j.Args, "path")
	ifMatch := strArg(j.Args, "if_match")
	size := int64(numArg(j.Args, "size", -1))
	sha := strArg(j.Args, "sha256")
	// ダウンロードの前に保存先の条件を確認する(上書き不可なら無駄に転送しない)
	if err := a.fs.PrecheckPull(path, ifMatch); err != nil {
		return nil, err
	}
	rc, err := a.c.download(ctx, j.ID)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, jobErr("io_error", "Hubから取得できません: "+err.Error())
	}
	defer rc.Close()
	n, sum, err := a.fs.Pull(path, ifMatch, size, sha, rc)
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(map[string]any{"sha256": sum, "size": n})
	return &execResult{stdout: b}, nil
}

// ---- 引数の読み取り ----

func strArg(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}

// numValue converts a numeric map value into float64. JSON-decoded job args
// arrive as float64, while in-memory arg maps built by buildLegacyInputArgs
// carry Go ints (and callers may use json.Number with UseNumber), so every
// numeric shape must be accepted or coordinates/durations silently read as 0.
func numValue(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func numArg(args map[string]any, key string, def float64) float64 {
	if f, ok := numValue(args[key]); ok {
		return f
	}
	return def
}

func boolArg(args map[string]any, key string) bool {
	b, _ := args[key].(bool)
	return b
}

func intPtrArg(args map[string]any, key string) *int {
	if f, ok := numValue(args[key]); ok && f == float64(int(f)) {
		v := int(f)
		return &v
	}
	return nil
}

func parsePoint(v any) *Point {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	x, ok1 := numValue(m["x"])
	y, ok2 := numValue(m["y"])
	if !ok1 || !ok2 || x != float64(int(x)) || y != float64(int(y)) {
		return nil
	}
	return &Point{X: int(x), Y: int(y)}
}

func parseInputOp(args map[string]any) (InputOp, error) {
	op := InputOp{
		WindowID: strArg(args, "window_id"), CaptureID: strArg(args, "capture_id"),
		Action: strArg(args, "action"), Button: strArg(args, "button"), Text: strArg(args, "text"),
		At: parsePoint(args["at"]), To: parsePoint(args["to"]),
		DeltaX: int(numArg(args, "delta_x", 0)), DeltaY: int(numArg(args, "delta_y", 0)),
		DelayMs: intPtrArg(args, "delay_ms"),
	}
	if b, ok := args["restore_clipboard"].(bool); ok {
		op.RestoreClipboard = &b
	}
	if ks, ok := args["keys"].([]any); ok {
		for _, k := range ks {
			if s, ok := k.(string); ok {
				op.Keys = append(op.Keys, s)
			}
		}
	}
	return op, nil
}

func parseWindowStateOp(args map[string]any) (WindowStateOp, error) {
	return WindowStateOp{
		WindowID: strArg(args, "window_id"), Action: strArg(args, "action"),
		X: intPtrArg(args, "x"), Y: intPtrArg(args, "y"), Width: intPtrArg(args, "width"), Height: intPtrArg(args, "height"),
	}, nil
}
