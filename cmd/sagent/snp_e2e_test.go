package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mcphub/internal/hub"
	"mcphub/internal/snp"
)

type e2eAdmin struct {
	base      string
	hc        *http.Client
	clientID  string
	aiTok     string
	pool      []string
	clientKey *ecdsa.PrivateKey
	userKey   *ecdsa.PrivateKey
	token     string
	mu        sync.Mutex
}

func e2ePub(k *ecdsa.PrivateKey) string {
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	return base64.RawURLEncoding.EncodeToString(der)
}

func (a *e2eAdmin) sign(challenge, method, path, body string, withUser bool) []string {
	out := []string{"X-Challenge", challenge}
	pairs := [][3]string{}
	_ = pairs
	for _, x := range []struct {
		role, header string
		key          *ecdsa.PrivateKey
	}{{"client", "X-Client-Signature", a.clientKey}, {"user", "X-User-Signature", a.userKey}} {
		if x.key == nil || (x.role == "user" && !withUser) {
			continue
		}
		sum := sha256.Sum256(hub.SignedMessage(x.role, challenge, method, path, []byte(body)))
		sig, err := ecdsa.SignASN1(rand.Reader, x.key, sum[:])
		if err != nil {
			panic(err)
		}
		out = append(out, x.header, base64.RawURLEncoding.EncodeToString(sig))
	}
	return out
}

func (a *e2eAdmin) do(method, path string, token, body string, hdr ...string) (int, map[string]any, string) {
	r, _ := http.NewRequest(method, a.base+path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := a.hc.Do(r)
	if err != nil {
		return 0, nil, err.Error()
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return res.StatusCode, out, string(raw)
}

func (a *e2eAdmin) challenge() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.pool) == 0 {
		code, out, raw := a.do("POST", "/api/v1/auth/challenge", "", `{"client_id":"`+a.clientID+`","count":32}`)
		if list, ok := out["challenges"].([]any); ok {
			for _, it := range list {
				if c, ok := it.(string); ok {
					a.pool = append(a.pool, c)
				}
			}
		}
		if len(a.pool) == 0 {
			panic("challenge failed: " + itoaTest(code) + " " + raw)
		}
	}
	c := a.pool[0]
	a.pool = a.pool[1:]
	return c
}

// adminCall sends a signed admin-session request (mutations sign client+user,
// GET signs client only).
func (a *e2eAdmin) adminCall(t *testing.T, want int, method, path, body string, extra ...string) map[string]any {
	t.Helper()
	withUser := method != "GET"
	hdr := append(extra, a.sign(a.challenge(), method, path, body, withUser)...)
	code, out, raw := a.do(method, path, a.token, body, hdr...)
	if code != want {
		t.Fatalf("%s %s = %d want %d: %s", method, path, code, want, raw)
	}
	return out
}

func (a *e2eAdmin) aiCall(t *testing.T, want int, method, path, body string) map[string]any {
	t.Helper()
	code, out, raw := a.do(method, path, a.aiTok, body)
	if code != want {
		t.Fatalf("%s %s = %d want %d: %s", method, path, code, want, raw)
	}
	return out
}

func TestSNPEndToEndLoopback(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "e2e.db")
	h, err := hub.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	srv := httptest.NewServer(h.Handler())
	defer srv.Close()
	base := srv.URL // loopback HTTP: http://127.0.0.1:port

	// ---- owner bootstrap (client pairing + login) ----
	clientKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	userKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	adm := &e2eAdmin{base: base, hc: &http.Client{Timeout: 30 * time.Second}, clientKey: clientKey, userKey: userKey}
	pairBody := `{"name":"owner-pc","kind":"client","client_key":"` + e2ePub(clientKey) + `","user_key":"` + e2ePub(userKey) + `"}`
	code, pOut, raw := adm.do("POST", "/api/v1/pairing", "", pairBody, adm.sign(hub.RegisterChallenge, "POST", "/api/v1/pairing", pairBody, true)...)
	if code != 201 {
		t.Fatalf("client pairing = %d %s", code, raw)
	}
	if _, pe := h.ApprovePairingCode(pOut["code"].(string), ""); pe != nil {
		t.Fatalf("ApprovePairingCode: %+v", pe)
	}
	code, pollOut, raw := adm.do("GET", "/api/v1/pairing/"+pOut["id"].(string), "", "", "X-Poll-Secret", pOut["poll_secret"].(string))
	if code != 200 {
		t.Fatalf("pair poll = %d %s", code, raw)
	}
	adm.clientID = pollOut["client_id"].(string)

	loginBody := `{"client_id":"` + adm.clientID + `"}`
	code, loginOut, raw := adm.do("POST", "/api/v1/auth/login", "", loginBody, adm.sign(adm.challenge(), "POST", "/api/v1/auth/login", loginBody, true)...)
	if code != 200 {
		t.Fatalf("login = %d %s", code, raw)
	}
	adm.token = loginOut["token"].(string)

	// Require E2EE: production bodies must be HPKE encrypted in both directions.
	adm.adminCall(t, 200, "PUT", "/api/admin/settings", `{"snp_e2ee_policy":1,"rate_limit_per_sec":100,"rate_limit_burst":200}`)

	// ---- discovery + signed_bundle verification (pinned key, fail closed) ----
	fetch := func(u string) ([]byte, error) {
		if strings.HasSuffix(u, ".sig") {
			return snp.EmbeddedBundleSignature(), nil
		}
		return snp.EmbeddedProtocolJSON(), nil
	}
	disc, bundle, err := snpDiscover(context.Background(), base, fetch)
	if err != nil || bundle == nil || len(disc.ProtocolVersions) == 0 || disc.ProtocolVersions[0] != "0.2" || disc.BaseURL == "" {
		t.Fatalf("discovery/signed_bundle: %v %+v", err, disc)
	}
	// A tampered bundle must fail closed.
	badFetch := func(u string) ([]byte, error) {
		if strings.HasSuffix(u, ".sig") {
			return snp.EmbeddedBundleSignature(), nil
		}
		b := append([]byte(nil), snp.EmbeddedProtocolJSON()...)
		b = append(b, ' ')
		return b, nil
	}
	if _, b2, err := snpDiscover(context.Background(), base, badFetch); err == nil || b2 != nil {
		t.Fatalf("tampered bundle must fail closed, got %v", err)
	}

	// ---- pairing: POST /pair → confirmation code → owner approve → reveal/poll ----
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type pr struct {
		st  *snpState
		err error
	}
	pairCh := make(chan pr, 1)
	var codeLine, idLine string
	var outMu sync.Mutex
	var gotMsg []string
	go func() {
		st, err := snpPair(ctx, base, "e2e-node", t.TempDir(), func(msg string) {
			outMu.Lock()
			gotMsg = append(gotMsg, msg)
			outMu.Unlock()
		}, fetch)
		pairCh <- pr{st, err}
	}()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		outMu.Lock()
		for _, m := range gotMsg {
			for _, line := range strings.Split(m, "\n") {
				if strings.HasPrefix(line, "確認コード: ") {
					codeLine = strings.TrimSpace(strings.TrimPrefix(line, "確認コード: "))
				}
				if strings.HasPrefix(line, "pairing_id: ") {
					idLine = strings.TrimSpace(strings.TrimPrefix(line, "pairing_id: "))
				}
			}
		}
		outMu.Unlock()
		if codeLine != "" && idLine != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if codeLine == "" || idLine == "" {
		t.Fatalf("pairing did not emit confirmation code: %v", gotMsg)
	}
	// Wrong code is rejected (401), correct one approves.
	if c, _, _ := adm.do("POST", "/api/admin/snp/pairings/"+idLine+"/approve", adm.token, `{"code":"0000-0000"}`, adm.sign(adm.challenge(), "POST", "/api/admin/snp/pairings/"+idLine+"/approve", `{"code":"0000-0000"}`, true)...); c != 401 && c != 400 && c != 404 {
		t.Fatalf("wrong code = %d", c)
	}
	approveBody := `{"code":"` + codeLine + `"}`
	adm.adminCall(t, 204, "POST", "/api/admin/snp/pairings/"+idLine+"/approve", approveBody)
	var st *snpState
	select {
	case r := <-pairCh:
		if r.err != nil {
			t.Fatalf("snpPair: %v", r.err)
		}
		st = r.st
	case <-time.After(15 * time.Second):
		t.Fatal("pairing did not complete")
	}
	nodeID := st.NodeID
	if nodeID == "" || st.ServerKey == nil {
		t.Fatalf("bad state: %+v", st)
	}

	// ---- run sagent SNP runtime against the real Hub (loopback) ----
	lg := log.New(testLogWriter{t}, "", log.Lmicroseconds)
	agent := newAgent(nil, newBackend(lg), lg)
	sess, err := newSNPSession(agent, st, lg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stopRun := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- agent.RunSNP(runCtx, sess) }()
	defer func() {
		stopRun()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
		}
	}()

	// Wait for the manifest and approve every operation.
	var ops []map[string]any
	for i := 0; i < 100 && len(ops) == 0; i++ {
		time.Sleep(100 * time.Millisecond)
		code, out, _ := adm.do("GET", "/api/admin/snp/nodes/"+nodeID+"/manifest", adm.token, "", adm.sign(adm.challenge(), "GET", "/api/admin/snp/nodes/"+nodeID+"/manifest", "", false)...)
		if code == 200 {
			if list, ok := out["operations"].([]any); ok {
				for _, it := range list {
					if m, ok := it.(map[string]any); ok {
						ops = append(ops, m)
					}
				}
			}
		}
	}
	if len(ops) == 0 {
		t.Fatal("agent manifest not published")
	}
	for _, op := range ops {
		name, _ := op["name"].(string)
		adm.adminCall(t, 204, "PUT", "/api/admin/snp/nodes/"+nodeID+"/manifest/operations/"+name, `{"status":"approved"}`)
	}
	// Confirm E2EE was negotiated (require policy → e2ee).
	sess.c.mu.Lock()
	mode := sess.c.mode
	sess.c.mu.Unlock()
	if mode != "e2ee" {
		t.Fatalf("agent E2EE mode = %q, want e2ee", mode)
	}

	// ---- AI principal + grants + token for legacy API calls ----
	pOut2 := adm.adminCall(t, 201, "POST", "/api/admin/principals", `{"name":"e2e-ai","kind":"ai"}`)
	aiID := pOut2["id"].(string)
	grants := `[{"permission":"device.view","effect":"allow"},{"permission":"cmd.run","effect":"allow"},{"permission":"screen.view","effect":"allow"},{"permission":"input.control","effect":"allow"},{"permission":"file.read","effect":"allow"},{"permission":"file.write","effect":"allow"}]`
	adm.adminCall(t, 200, "PUT", "/api/admin/principals/"+aiID+"/grants", grants, "If-Match", `"1"`)
	tokOut := adm.adminCall(t, 201, "POST", "/api/admin/principals/"+aiID+"/tokens", `{"label":"e2e"}`)
	adm.aiTok = tokOut["token"].(string)

	// ---- std.shell.exec through the legacy jobs API ----
	jobOut := adm.aiCall(t, 202, "POST", "/api/v1/devices/"+nodeID+"/jobs", `{"command":"echo snp-e2e-ok"}`)
	jobID := jobOut["job_id"].(string)
	var job map[string]any
	for i := 0; i < 100; i++ {
		job = adm.aiCall(t, 200, "GET", "/api/v1/jobs/"+jobID, "")
		if st, _ := job["state"].(string); st == "succeeded" || st == "failed" || st == "cancelled" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if job["state"] != "succeeded" {
		t.Fatalf("shell job: %s", mustJSON(job))
	}
	var outText strings.Builder
	if outs, ok := job["output"].([]any); ok {
		for _, it := range outs {
			if m, ok := it.(map[string]any); ok {
				if d, ok := m["data"].(string); ok {
					if raw, err := base64.StdEncoding.DecodeString(d); err == nil {
						outText.Write(raw)
					}
				}
			}
		}
	}
	if !strings.Contains(outText.String(), "snp-e2e-ok") {
		t.Fatalf("shell job output: %q (%s)", outText.String(), mustJSON(job))
	}

	// ---- std.desktop.windows / screenshot / live / elements ----
	codeW, _, rawW := adm.do("GET", "/api/v1/devices/"+nodeID+"/windows", adm.aiTok, "")
	if codeW != 200 || !strings.Contains(rawW, "101") {
		t.Fatalf("windows: %d %s", codeW, rawW)
	}
	shot := adm.aiCall(t, 200, "POST", "/api/v1/devices/"+nodeID+"/windows/101/screenshot", `{}`)
	imgB64, _ := shot["image_base64"].(string)
	if imgB64 == "" {
		t.Fatalf("screenshot: %s", mustJSON(shot))
	}
	img, _ := base64.StdEncoding.DecodeString(imgB64)
	if !bytes.HasPrefix(img, []byte("\x89PNG")) {
		t.Fatalf("screenshot is not PNG (%d bytes)", len(img))
	}
	capID, _ := shot["capture_id"].(string)
	if capID == "" {
		t.Fatalf("missing capture_id")
	}
	liveShot := adm.aiCall(t, 200, "POST", "/api/v1/devices/"+nodeID+"/windows/101/screenshot?live=1", `{}`)
	if liveShot["image_base64"] == nil {
		t.Fatalf("live screenshot: %s", mustJSON(liveShot))
	}
	codeE, _, rawE := adm.do("GET", "/api/v1/devices/"+nodeID+"/windows/101/elements", adm.aiTok, "")
	if codeE != 200 || !strings.Contains(rawE, "bounds_norm") || !strings.Contains(rawE, "el-101-ok") {
		t.Fatalf("elements: %d %s", codeE, rawE)
	}

	// ---- std.input.send: legacy scroll delta_y is flipped to SNP (+ = down) ----
	codeIn, inOut, rawIn := adm.do("POST", "/api/v1/devices/"+nodeID+"/windows/101/input", adm.aiTok,
		`{"capture_id":"`+capID+`","action":"scroll","at":{"x":100,"y":100},"delta_y":3}`)
	if codeIn != 200 && codeIn != 202 {
		t.Fatalf("input: %d %s", codeIn, rawIn)
	}
	if codeIn == 202 {
		inID, _ := inOut["job_id"].(string)
		for i := 0; i < 100; i++ {
			r := adm.aiCall(t, 200, "GET", "/api/v1/jobs/"+inID, "")
			if st, _ := r["state"].(string); st == "succeeded" || st == "failed" || st == "cancelled" {
				if st != "succeeded" {
					t.Fatalf("input job: %s", mustJSON(r))
				}
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	hl, ok := sess.desktop.(*headlessDesktop)
	if !ok {
		t.Fatalf("expected headless desktop in test, got %T", sess.desktop)
	}
	hl.mu.Lock()
	var sawScroll bool
	var scrollDelta int
	for _, rec := range hl.inputLog {
		if rec["kind"] == "scroll" {
			sawScroll = true
			if f, ok := rec["delta_y"].(int); ok {
				scrollDelta = f
			}
		}
	}
	hl.mu.Unlock()
	if !sawScroll || scrollDelta != -3 {
		t.Fatalf("SNP scroll delta_y = %d (saw=%v), want -3 (legacy +3 flipped)", scrollDelta, sawScroll)
	}

	// ---- overlay fail-closed (OPS709) when the overlay is unavailable ----
	args := map[string]any{
		"window_id": "101", "capture_id": capID,
		"actions": []any{map[string]any{"kind": "click", "x": 10.0, "y": 10.0}},
	}
	if _, oerr := hl.Input(context.Background(), args, false, true, false, "AI tester"); oerr == nil || oerr.Code != "OPS709" {
		t.Fatalf("overlay fail-closed: %v, want OPS709", oerr)
	}
	if globalOverlay.supported() {
		t.Fatal("test host must not report overlay support")
	}

	// ---- std.clipboard.set / get ----
	adm.aiCall(t, 200, "PUT", "/api/v1/devices/"+nodeID+"/clipboard", `{"text":"hello-snp"}`)
	clip := adm.aiCall(t, 200, "GET", "/api/v1/devices/"+nodeID+"/clipboard", "")
	if clip["text"] != "hello-snp" {
		t.Fatalf("clipboard: %s", mustJSON(clip))
	}

	// ---- std.desktop.window (move / resize / minimize / restore / close) via legacy API ----
	stOut := adm.aiCall(t, 200, "POST", "/api/v1/devices/"+nodeID+"/windows/102/state", `{"action":"move","x":300,"y":200}`)
	if stOut["window_id"] != "102" {
		t.Fatalf("window move: %s", mustJSON(stOut))
	}
	hl.mu.Lock()
	if hl.windows["102"] == nil || hl.windows["102"].Rect.X != 300 || hl.windows["102"].Rect.Y != 200 {
		hl.mu.Unlock()
		t.Fatalf("window move not applied: %+v", hl.windows["102"])
	}
	hl.mu.Unlock()
	adm.aiCall(t, 200, "POST", "/api/v1/devices/"+nodeID+"/windows/102/state", `{"action":"resize","width":640,"height":480}`)
	hl.mu.Lock()
	if hl.windows["102"].Rect.Width != 640 || hl.windows["102"].Rect.Height != 480 {
		hl.mu.Unlock()
		t.Fatalf("window resize not applied: %+v", hl.windows["102"])
	}
	hl.mu.Unlock()
	adm.aiCall(t, 200, "POST", "/api/v1/devices/"+nodeID+"/windows/102/state", `{"action":"minimize"}`)
	hl.mu.Lock()
	if hl.windows["102"].State != "minimized" {
		hl.mu.Unlock()
		t.Fatal("window minimize not applied")
	}
	hl.mu.Unlock()
	adm.aiCall(t, 200, "POST", "/api/v1/devices/"+nodeID+"/windows/102/state", `{"action":"restore"}`)
	adm.aiCall(t, 200, "POST", "/api/v1/devices/"+nodeID+"/windows/102/state", `{"action":"close"}`)
	hl.mu.Lock()
	if hl.windows["102"] != nil {
		hl.mu.Unlock()
		t.Fatal("window close not applied")
	}
	hl.mu.Unlock()

	// ---- input batch: element_id center fill, canonical keys, type_keys, wait, long_press, drag ----
	inBatch := `{"capture_id":"` + capID + `","element_id":"el-101-ok","actions":[{"action":"click"},` +
		`{"action":"key_press","key":"page_down"},{"action":"type_keys","text":"ab"},{"action":"wait","ms":5},` +
		`{"action":"long_press","at":{"x":20,"y":20},"duration_ms":50},` +
		`{"action":"drag","at":{"x":10,"y":10},"to":{"x":50,"y":50},"duration_ms":10}]}`
	adm.aiCall(t, 200, "POST", "/api/v1/devices/"+nodeID+"/windows/101/input", inBatch)
	hl.mu.Lock()
	var sawClickCenter, sawKey, sawTypeKeys, sawWait, sawLongPress, sawDrag bool
	for _, rec := range hl.inputLog {
		k, _ := rec["kind"].(string)
		switch k {
		case "click":
			if x, _ := rec["x"].(int); x == 100 {
				if y, _ := rec["y"].(int); y == 540 {
					sawClickCenter = true
				}
			}
		case "key":
			if rec["key"] == "page_down" {
				sawKey = true
			}
		case "type_keys":
			if rec["keys"] == "ab" {
				sawTypeKeys = true
			}
		case "wait":
			if rec["ms"] == 5 {
				sawWait = true
			}
		case "long_press":
			if rec["duration_ms"] == 50 {
				sawLongPress = true
			}
		case "drag":
			if rec["x1"] == 10 && rec["y1"] == 10 && rec["x2"] == 50 && rec["y2"] == 50 {
				sawDrag = true
			}
		}
	}
	hl.mu.Unlock()
	if !sawClickCenter || !sawKey || !sawTypeKeys || !sawWait || !sawLongPress || !sawDrag {
		t.Fatalf("input batch coverage: center=%v key=%v type_keys=%v wait=%v long=%v drag=%v",
			sawClickCenter, sawKey, sawTypeKeys, sawWait, sawLongPress, sawDrag)
	}

	// ---- live screenshot via an admin session (exercises the E2EE live frame format) ----
	liveBody := adm.adminCall(t, 200, "POST", "/api/v1/devices/"+nodeID+"/windows/101/screenshot?live=1", `{}`)
	liveB64, _ := liveBody["image_base64"].(string)
	liveImg, _ := base64.StdEncoding.DecodeString(liveB64)
	if len(liveImg) == 0 || !(bytes.HasPrefix(liveImg, []byte("\x89PNG")) || bytes.HasPrefix(liveImg, []byte("\xff\xd8"))) {
		t.Fatalf("live frame invalid (%d bytes): %s", len(liveImg), mustJSON(liveBody))
	}
	if liveBody["capture_id"] == nil || liveBody["capture_id"] == "" {
		t.Fatalf("live frame missing capture_id: %s", mustJSON(liveBody))
	}

	// ---- raw SNP operations: std.fs.mkdir/stat/list/write/read/move/delete ----
	submitRaw := func(op string, args map[string]any, content []byte) string {
		t.Helper()
		body := map[string]any{"operation": op, "args": args}
		if content != nil {
			body["content_base64"] = base64.StdEncoding.EncodeToString(content)
		}
		b, _ := json.Marshal(body)
		out := adm.adminCall(t, 201, "POST", "/api/admin/snp/nodes/"+nodeID+"/jobs", string(b))
		return out["job_id"].(string)
	}
	waitRaw := func(jobID string) map[string]any {
		t.Helper()
		var last map[string]any
		for i := 0; i < 400; i++ {
			last = adm.adminCall(t, 200, "GET", "/api/admin/snp/jobs/"+jobID, "")
			if rs, _ := last["result_state"].(string); rs != "" {
				return last
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("raw SNP job %s did not finish: %s", jobID, mustJSON(last))
		return nil
	}
	rawOutput := func(job map[string]any) map[string]any {
		out, _ := job["output"].(map[string]any)
		return out
	}
	rawErrCode := func(job map[string]any) string {
		e, _ := job["error"].(map[string]any)
		code, _ := e["code"].(string)
		return code
	}
	fsBase := filepath.Join(t.TempDir(), "snpfs")
	// mkdir (parents=true) -> created true, repeated -> created false
	mk := waitRaw(submitRaw("std.fs.mkdir", map[string]any{"path_mode": "native", "path": fsBase, "parents": true}, nil))
	if mk["result_state"] != "succeeded" || rawOutput(mk)["created"] != true {
		t.Fatalf("mkdir: %s", mustJSON(mk))
	}
	mk2 := waitRaw(submitRaw("std.fs.mkdir", map[string]any{"path_mode": "native", "path": fsBase, "parents": true}, nil))
	if mk2["result_state"] != "succeeded" || rawOutput(mk2)["created"] != false {
		t.Fatalf("mkdir repeat: %s", mustJSON(mk2))
	}
	mk3 := waitRaw(submitRaw("std.fs.mkdir", map[string]any{"path_mode": "native", "path": fsBase, "parents": false}, nil))
	if mk3["result_state"] != "failed" || rawErrCode(mk3) != "OPS714" {
		t.Fatalf("mkdir existing parents=false: %s", mustJSON(mk3))
	}
	mk4 := waitRaw(submitRaw("std.fs.mkdir", map[string]any{"path_mode": "native", "path": filepath.Join(fsBase, "no", "parent"), "parents": false}, nil))
	if mk4["result_state"] != "failed" || rawErrCode(mk4) != "OPS716" {
		t.Fatalf("mkdir missing parent: %s", mustJSON(mk4))
	}
	// stat directory
	stDir := waitRaw(submitRaw("std.fs.stat", map[string]any{"path_mode": "native", "path": fsBase}, nil))
	if stDir["result_state"] != "succeeded" || rawOutput(stDir)["exists"] != true || rawOutput(stDir)["kind"] != "directory" {
		t.Fatalf("stat dir: %s", mustJSON(stDir))
	}
	// std.fs.write with content over GET /content (Node-Range chunks, E2EE)
	filePath := filepath.Join(fsBase, "a.txt")
	content1 := []byte("hello-snp-content-0123456789")
	sha1 := snp.SHA256Ref(content1)
	wr := waitRaw(submitRaw("std.fs.write", map[string]any{
		"path_mode": "native", "path": filePath, "if_mode": "create_only",
		"content": map[string]any{"direction": "upload", "size": len(content1), "sha256": sha1, "mime_type": "application/octet-stream"},
	}, content1))
	if wr["result_state"] != "succeeded" || rawOutput(wr)["sha256"] != sha1 {
		t.Fatalf("fs.write: %s", mustJSON(wr))
	}
	if disk, err := os.ReadFile(filePath); err != nil || !bytes.Equal(disk, content1) {
		t.Fatalf("fs.write disk mismatch: %v %q", err, disk)
	}
	// create_only on existing -> OPS714
	wrDup := waitRaw(submitRaw("std.fs.write", map[string]any{
		"path_mode": "native", "path": filePath, "if_mode": "create_only",
		"content": map[string]any{"direction": "upload", "size": len(content1), "sha256": sha1, "mime_type": "application/octet-stream"},
	}, content1))
	if wrDup["result_state"] != "failed" || rawErrCode(wrDup) != "OPS714" {
		t.Fatalf("fs.write create_only existing: %s", mustJSON(wrDup))
	}
	// if_match mismatch -> DAT603
	content2 := []byte("rewritten-snp-content-abcdef")
	sha2 := snp.SHA256Ref(content2)
	wrMis := waitRaw(submitRaw("std.fs.write", map[string]any{
		"path_mode": "native", "path": filePath, "if_mode": "if_match", "if_match": "sha256:" + strings.Repeat("0", 64),
		"content": map[string]any{"direction": "upload", "size": len(content2), "sha256": sha2, "mime_type": "application/octet-stream"},
	}, content2))
	if wrMis["result_state"] != "failed" || rawErrCode(wrMis) != "DAT603" {
		t.Fatalf("fs.write if_match mismatch: %s", mustJSON(wrMis))
	}
	// if_match correct -> overwrite atomic
	wrOk := waitRaw(submitRaw("std.fs.write", map[string]any{
		"path_mode": "native", "path": filePath, "if_mode": "if_match", "if_match": sha1,
		"content": map[string]any{"direction": "upload", "size": len(content2), "sha256": sha2, "mime_type": "application/octet-stream"},
	}, content2))
	if wrOk["result_state"] != "succeeded" {
		t.Fatalf("fs.write if_match ok: %s", mustJSON(wrOk))
	}
	if disk, err := os.ReadFile(filePath); err != nil || !bytes.Equal(disk, content2) {
		t.Fatalf("fs.write overwrite disk mismatch: %v", err)
	}
	// stat file
	stFile := waitRaw(submitRaw("std.fs.stat", map[string]any{"path_mode": "native", "path": filePath}, nil))
	if stFile["result_state"] != "succeeded" || rawOutput(stFile)["kind"] != "file" || rawOutput(stFile)["sha256"] != sha2 {
		t.Fatalf("stat file: %s", mustJSON(stFile))
	}
	// list directory
	ls := waitRaw(submitRaw("std.fs.list", map[string]any{"path_mode": "native", "path": fsBase}, nil))
	if ls["result_state"] != "succeeded" || rawOutput(ls)["truncated"] != false {
		t.Fatalf("fs.list: %s", mustJSON(ls))
	}
	if entries, ok := rawOutput(ls)["entries"].([]any); !ok || len(entries) != 1 {
		t.Fatalf("fs.list entries: %s", mustJSON(ls))
	} else if e0, _ := entries[0].(map[string]any); e0["name"] != "a.txt" || e0["kind"] != "file" {
		t.Fatalf("fs.list entry: %s", mustJSON(ls))
	}
	// std.fs.read with content over PUT /content (Node-Range chunks, E2EE)
	readJob := submitRaw("std.fs.read", map[string]any{
		"path_mode": "native", "path": filePath,
		"content": map[string]any{"direction": "download", "size": len(content2), "sha256": sha2, "mime_type": "application/octet-stream"},
	}, nil)
	rd := waitRaw(readJob)
	if rd["result_state"] != "succeeded" {
		t.Fatalf("fs.read: %s", mustJSON(rd))
	}
	ro := rawOutput(rd)
	if int(ro["slice_size"].(float64)) != len(content2) || ro["sha256"] != sha2 || ro["eof"] != true {
		t.Fatalf("fs.read output: %s", mustJSON(rd))
	}
	if int(rd["upload_total"].(float64)) != len(content2) {
		t.Fatalf("fs.read upload_total: %s", mustJSON(rd))
	}
	gotContent := adm.adminCall(t, 200, "GET", "/api/admin/snp/jobs/"+readJob+"/content", "")
	gotB64, _ := gotContent["data_base64"].(string)
	gotBytes, _ := base64.StdEncoding.DecodeString(gotB64)
	if !bytes.Equal(gotBytes, content2) {
		t.Fatalf("fs.read round-trip content mismatch: %d bytes", len(gotBytes))
	}
	// std.fs.read slice (offset/length) metadata only
	rdSlice := waitRaw(submitRaw("std.fs.read", map[string]any{"path_mode": "native", "path": filePath, "offset": 10, "length": 5}, nil))
	if rdSlice["result_state"] != "succeeded" {
		t.Fatalf("fs.read slice: %s", mustJSON(rdSlice))
	}
	so := rawOutput(rdSlice)
	if int(so["slice_offset"].(float64)) != 10 || int(so["slice_size"].(float64)) != 5 || so["eof"] != false {
		t.Fatalf("fs.read slice output: %s", mustJSON(rdSlice))
	}
	// fs.read on a directory -> OPS718
	rdDir := waitRaw(submitRaw("std.fs.read", map[string]any{"path_mode": "native", "path": fsBase}, nil))
	if rdDir["result_state"] != "failed" || rawErrCode(rdDir) != "OPS718" {
		t.Fatalf("fs.read directory: %s", mustJSON(rdDir))
	}
	// std.fs.move then delete
	movedPath := filepath.Join(fsBase, "b.txt")
	mv := waitRaw(submitRaw("std.fs.move", map[string]any{
		"src": map[string]any{"path_mode": "native", "path": filePath},
		"dst": map[string]any{"path_mode": "native", "path": movedPath},
	}, nil))
	if mv["result_state"] != "succeeded" || rawOutput(mv)["moved"] != true {
		t.Fatalf("fs.move: %s", mustJSON(mv))
	}
	if _, err := os.Stat(filePath); !os.IsNotExist(err) {
		t.Fatalf("fs.move left the source behind: %v", err)
	}
	if disk, err := os.ReadFile(movedPath); err != nil || !bytes.Equal(disk, content2) {
		t.Fatalf("fs.move lost the content: %v", err)
	}
	// delete non-empty directory -> OPS710
	delNonEmpty := waitRaw(submitRaw("std.fs.delete", map[string]any{"path_mode": "native", "path": fsBase}, nil))
	if delNonEmpty["result_state"] != "failed" || rawErrCode(delNonEmpty) != "OPS710" {
		t.Fatalf("fs.delete non-empty dir: %s", mustJSON(delNonEmpty))
	}
	delFile := waitRaw(submitRaw("std.fs.delete", map[string]any{"path_mode": "native", "path": movedPath}, nil))
	if delFile["result_state"] != "succeeded" || rawOutput(delFile)["deleted"] != true {
		t.Fatalf("fs.delete file: %s", mustJSON(delFile))
	}
	delMiss := waitRaw(submitRaw("std.fs.delete", map[string]any{"path_mode": "native", "path": movedPath}, nil))
	if delMiss["result_state"] != "failed" || rawErrCode(delMiss) != "OPS716" {
		t.Fatalf("fs.delete missing: %s", mustJSON(delMiss))
	}
	delDir := waitRaw(submitRaw("std.fs.delete", map[string]any{"path_mode": "native", "path": fsBase}, nil))
	if delDir["result_state"] != "succeeded" {
		t.Fatalf("fs.delete empty dir: %s", mustJSON(delDir))
	}

	// ---- error envelopes: no message/message_ja, SNP codes ----
	// unsigned production request → 401 AUT201
	req, _ := http.NewRequest("POST", base+"/node/v0/heartbeat", strings.NewReader(`{"stopped":false}`))
	req.Header.Set("Node-Protocol", "0.2")
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatalf("unsigned request = %d %s", res.StatusCode, body)
	}
	if strings.Contains(string(body), `"message"`) || strings.Contains(string(body), `"message_ja"`) {
		t.Fatalf("SNP error payload must not carry message fields: %s", body)
	}
	if obj, perr := snp.ParseErrorEnvelope(body); perr != nil || obj.Code != "AUT201" {
		t.Fatalf("unsigned error envelope: %s", body)
	}
	// unsupported protocol version → 426 TRN105
	req2, _ := http.NewRequest("GET", base+"/node/v0/jobs?wait=0", nil)
	req2.Header.Set("Node-Protocol", "9.9")
	res2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(res2.Body)
	res2.Body.Close()
	if res2.StatusCode != 426 {
		t.Fatalf("unsupported version = %d %s", res2.StatusCode, body2)
	}
	if obj, perr := snp.ParseErrorEnvelope(body2); perr != nil || obj.Code != "TRN105" {
		t.Fatalf("version error envelope: %s", body2)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func itoaTest(n int) string { b, _ := json.Marshal(n); return string(b) }

type testLogWriter struct{ t *testing.T }

func (w testLogWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}
