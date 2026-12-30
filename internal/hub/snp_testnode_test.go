package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mcphub/internal/snp"
)

// snpTestOps are the operations a simulated test Node declares in its manifest.
var snpTestOps = []string{
	"std.node.ping", "std.node.info", "std.shell.exec",
	"std.fs.list", "std.fs.stat", "std.fs.read", "std.fs.write", "std.fs.mkdir", "std.fs.move", "std.fs.delete",
	"std.desktop.monitors", "std.desktop.windows", "std.desktop.screenshot", "std.desktop.elements", "std.desktop.window",
	"std.input.send", "std.input.send_screen", "std.clipboard.get", "std.clipboard.set",
}

// pc is a simulated Suzume Node (SNP v0.2) used by the Hub tests.
type pc struct {
	e     *env
	id    string
	name  string
	key   *snp.Key
	token string // legacy field, unused since /agent/v1 removal
	seq   int64
}

func (d pc) handler() http.Handler { return d.e.h.Handler() }

// snpRequest signs and executes one /node/v0 request against the Hub handler.
func (d pc) snpRequest(method, path string, body []byte, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	r.Header.Set("Node-Protocol", snp.ProtocolVersion)
	if len(body) > 0 {
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("Content-Digest", snp.ContentDigest(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	return d.signAndServe(r, body)
}

// signedRecorder signs an already-built request (its body is read here).
func (d pc) signedRecorder(r *http.Request) *httptest.ResponseRecorder {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	r.Header.Set("Node-Protocol", snp.ProtocolVersion)
	r.Header.Set("Content-Digest", snp.ContentDigest(body))
	return d.signAndServe(r, body)
}

func (d pc) signAndServe(r *http.Request, body []byte) *httptest.ResponseRecorder {
	headers := map[string]string{}
	for _, name := range []string{"content-digest", "content-type", "content-range", "node-range", "range", "node-protocol", "node-e2ee", "node-frame-seq", "node-frame-meta"} {
		if v := r.Header.Get(name); v != "" {
			headers[name] = v
		}
	}
	rl := &snp.RequestLike{Method: r.Method, Authority: strings.ToLower(r.Host), Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Headers: headers}
	comps := snp.RequestComponents(rl, body)
	now := d.e.h.snpNow().Unix()
	inputEntry, sigEntry, _, err := snp.SignComponents(d.key, "sig1", comps, now, "")
	if err != nil {
		panic(err)
	}
	r.Header.Set("Signature-Input", inputEntry)
	r.Header.Set("Signature", sigEntry)
	w := httptest.NewRecorder()
	d.handler().ServeHTTP(w, r)
	return w
}

func (d pc) mustSNP(t *testing.T, status int, method, path string, body any, hdr map[string]string) map[string]any {
	t.Helper()
	var b []byte
	switch v := body.(type) {
	case nil:
	case string:
		b = []byte(v)
	case []byte:
		b = v
	default:
		b, _ = json.Marshal(v)
	}
	w := d.snpRequest(method, path, b, hdr)
	if w.Code != status {
		t.Fatalf("SNP %s %s = %d %s, want %d", method, path, w.Code, w.Body.String(), status)
	}
	if w.Code == 204 || len(w.Body.Bytes()) == 0 {
		return map[string]any{}
	}
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

// e.newPC creates a simulated node named "win" via the full SNP pairing flow.
func (e *env) newPC() pc { return e.newPCNamed("win") }

func (e *env) newPCNamed(name string) pc { return e.newPCWithOps(name, snpTestOps, true) }

// newPCWithOps runs the full SNP pairing flow and publishes the given manifest
// operations. With manualApprove=false it skips the admin approve loop so tests
// can verify Hub-side auto-approval of standard std.* operations.
func (e *env) newPCWithOps(name string, manifestOps []string, manualApprove bool) pc {
	e.t.Helper()
	key, err := snp.NewKey()
	if err != nil {
		e.t.Fatal(err)
	}
	nonce, _ := snp.RandomB64(32)
	commitInput, _ := snp.JCS(map[string]any{
		"node_key":   map[string]any{"crv": key.JWK.Crv, "kty": key.JWK.Kty, "x": key.JWK.X, "y": key.JWK.Y},
		"node_nonce": nonce,
	})
	pairBody, _ := json.Marshal(map[string]any{
		"name": name, "platform": "windows/amd64", "software": "sagent/0.3.0-Suzume.0",
		"protocol_versions": []string{snp.ProtocolVersion},
		"node_commit":       snp.B64(sha256sum(commitInput)),
	})
	e.clock.add(time.Second)
	r := httptest.NewRequest("POST", "/node/v0/pair", bytes.NewReader(pairBody))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.h.Handler().ServeHTTP(w, r)
	if w.Code != 201 {
		e.t.Fatalf("POST /node/v0/pair = %d %s", w.Code, w.Body.String())
	}
	var pr struct {
		PairingID string `json:"pairing_id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &pr)

	d := pc{e: e, name: name, key: key}
	// reveal (signed with the new node key)
	revBody, _ := json.Marshal(map[string]any{"node_key": key.JWK, "node_nonce": nonce})
	if rw := d.snpRequest("POST", "/node/v0/pair/"+pr.PairingID+"/reveal", revBody, nil); rw.Code != 204 {
		e.t.Fatalf("reveal = %d %s", rw.Code, rw.Body.String())
	}
	// owner approves using the confirmation code shown in the admin listing
	list := e.want(200, "GET", "/api/admin/snp/pairings", e.admin, "")
	var code string
	for _, it := range list["items"].([]any) {
		m := it.(map[string]any)
		if m["pairing_id"] == pr.PairingID {
			code, _ = m["confirmation_code"].(string)
		}
	}
	if code == "" {
		e.t.Fatal("confirmation code not listed")
	}
	e.reauth()
	e.want(204, "POST", "/api/admin/snp/pairings/"+pr.PairingID+"/approve", e.admin, `{"code":"`+code+`"}`)
	st := d.mustSNP(e.t, 200, "GET", "/node/v0/pair/"+pr.PairingID+"?wait=0", nil, nil)
	if st["status"] != "approved" {
		e.t.Fatalf("pair status: %v", st)
	}
	d.id = st["node_id"].(string)

	// E2EE: the simulated test node negotiates plaintext.
	d.mustSNP(e.t, 200, "PUT", "/node/v0/e2ee", map[string]any{"supported": false, "policy": "off"}, nil)
	d.beat()
	d.mustSNP(e.t, 200, "GET", "/node/v0/manifest", nil, nil)
	// publish manifest
	var ops []any
	for _, op := range manifestOps {
		if op == "dev.acme.hello" {
			ops = append(ops, map[string]any{
				"name": op, "input_schema": map[string]any{"type": "object"}, "output_schema": map[string]any{"type": "object"},
			})
			continue
		}
		mo, ok := snp.ManifestOperationFor(op)
		if !ok {
			e.t.Fatalf("missing std op %s", op)
		}
		ops = append(ops, mo)
	}
	manifest := map[string]any{
		"operations": ops,
		"features":   map[string]bool{"std.input.overlay": true},
		"mounts":     []any{},
	}
	mw := d.snpRequest("PUT", "/node/v0/manifest", mustMarshal(manifest), nil)
	if mw.Code != 200 {
		e.t.Fatalf("PUT manifest = %d %s", mw.Code, mw.Body.String())
	}
	if manualApprove {
		e.reauth()
		for _, op := range manifestOps {
			if aw := e.raw("PUT", "/api/admin/snp/nodes/"+d.id+"/manifest/operations/"+op, e.admin, []byte(`{"status":"approved"}`)); aw.Code != 204 {
				e.t.Fatalf("approve %s = %d %s", op, aw.Code, aw.Body.String())
			}
		}
	}
	d.beat()
	return d
}

func mustMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// beat sends a signed SNP heartbeat.
func (d pc) beat() {
	d.mustSNP(d.e.t, 200, "POST", "/node/v0/heartbeat", map[string]any{
		"stopped": false, "software": "sagent/0.3.0-Suzume.0", "platform": "windows/amd64",
	}, nil)
}

// poll returns the delivered SNP jobs in the legacy-ish map shape (id, kind,
// args, operation) and acknowledges them (so they become running).
func (d pc) poll() []any {
	d.beat()
	w := d.snpRequest("GET", "/node/v0/jobs?wait=0", nil, nil)
	if w.Code == 204 || w.Code != 200 {
		return nil
	}
	var out struct {
		Jobs   []map[string]any `json:"jobs"`
		Cancel []string         `json:"cancel"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	res := make([]any, 0, len(out.Jobs))
	for _, j := range out.Jobs {
		id := j["id"].(string)
		d.ack(id, true)
		// Present a legacy-compatible view (kind + legacy args) so existing
		// tests keep asserting on their original vocabulary.
		var legacyKind string
		d.e.h.db.QueryRow(`SELECT kind FROM jobs WHERE id=?`, id).Scan(&legacyKind)
		if legacyKind != "" {
			j["kind"] = legacyKind
			if a, ok := j["args"].(map[string]any); ok {
				j["args"] = d.snpReverseArgs(legacyKind, a)
			}
		}
		res = append(res, j)
	}
	return res
}

// snpReverseArgs turns SNP operation args back into the legacy args shape.
func (d pc) snpReverseArgs(kind string, a map[string]any) map[string]any {
	out := map[string]any{}
	str := func(k string) string { s, _ := a[k].(string); return s }
	switch kind {
	case "command":
		out["command"] = a["command"]
		out["cwd"] = str("cwd")
		out["elevated"] = a["elevated"] == true
	case "screenshot":
		win := str("window_id")
		if win == "" {
			win = str("screen")
		}
		out["window_id"] = win
		if f := str("format"); f != "" && f != "auto" {
			out["format"] = f
		}
		for _, k := range []string{"quality", "max_width"} {
			if v, ok := a[k]; ok {
				out[k] = v
			}
		}
		if a["live"] == true {
			out["live"] = true
		}
	case "window_elements", "window_state":
		for _, k := range []string{"window_id", "action", "x", "y", "width", "height"} {
			if v, ok := a[k]; ok {
				out[k] = v
			}
		}
	case "input":
		win := str("window_id")
		if win == "" {
			win = str("screen")
		}
		out["window_id"] = win
		for _, k := range []string{"capture_id", "element_id", "coord_mode"} {
			if v, ok := a[k]; ok {
				out[k] = v
			}
		}
		if acts, ok := a["actions"].([]any); ok {
			conv := make([]any, 0, len(acts))
			for _, it := range acts {
				m, ok := it.(map[string]any)
				if !ok {
					continue
				}
				copy := map[string]any{}
				for k, v := range m {
					copy[k] = v
				}
				if k, _ := copy["kind"].(string); k != "" {
					copy["action"] = k
					delete(copy, "kind")
				}
				if dy, ok := copy["delta_y"].(float64); ok {
					copy["delta_y"] = -dy
				}
				if dy, ok := copy["delta_y"].(int); ok {
					copy["delta_y"] = -dy
				}
				conv = append(conv, copy)
			}
			out["actions"] = conv
		}
	case "clipboard_set":
		out["text"] = str("text")
	case "file_read", "file_delete":
		out["path"] = str("path")
	case "file_push":
		out["path"] = str("path")
		out["max_bytes"] = float64(d.e.h.setting("transfer_max_bytes"))
	case "file_write":
		out["path"] = str("path")
		if im := str("if_match"); im != "" {
			out["if_match"] = strings.TrimPrefix(im, "sha256:")
		} else {
			out["if_match"] = ""
		}
	case "file_pull":
		out["path"] = str("path")
		if c, ok := a["content"].(map[string]any); ok {
			out["sha256"] = strings.TrimPrefix(str2(c["sha256"]), "sha256:")
			out["size"] = c["size"]
		}
		if im := str("if_match"); im != "" {
			out["if_match"] = strings.TrimPrefix(im, "sha256:")
		} else {
			out["if_match"] = ""
		}
		out["max_bytes"] = float64(d.e.h.setting("transfer_max_bytes"))
	}
	return out
}

func str2(v any) string {
	s, _ := v.(string)
	return s
}

// snpLegacyEvent emulates the old agent event payloads over SNP events/result.
func (d pc) snpLegacyEvent(job string, payload map[string]any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(payload)
	var in struct {
		Seq    int64
		State  string
		Stream string
		Data   []byte
	}
	_ = json.Unmarshal(b, &in)
	last := int64(0)
	if len(in.Data) > 0 {
		stream := in.Stream
		if stream == "" {
			stream = "stdout"
		}
		if in.Seq == 0 {
			in.Seq = 1
		}
		ev := map[string]any{"events": []any{map[string]any{
			"seq": in.Seq, "type": "output", "stream": stream, "encoding": "base64",
			"data": base64.StdEncoding.EncodeToString(in.Data),
		}}}
		w := d.snpRequest("POST", "/node/v0/jobs/"+job+"/events", mustMarshal(ev), nil)
		if in.State == "" {
			return w
		}
		last = in.Seq
	}
	if in.State == "" {
		return httptest.NewRecorder()
	}
	res := map[string]any{"state": in.State, "last_seq": last}
	switch in.State {
	case "succeeded":
		out := map[string]any{}
		if json.Unmarshal(in.Data, &out) == nil && len(out) > 0 {
			if sha, ok := out["sha256"].(string); ok && !strings.HasPrefix(sha, "sha256:") {
				out["sha256"] = "sha256:" + sha
			}
			res["output"] = out
		} else {
			res["output"] = map[string]any{"exit_code": 0}
		}
	case "failed":
		detail := ""
		if len(in.Data) > 0 {
			detail = string(in.Data)
		}
		res["error"] = map[string]any{"code": "OPS708", "name": "COMMAND_FAILED", "retryable": false, "detail": detail}
	case "cancelled":
		res["error"] = map[string]any{"code": "JOB505", "name": "JOB_CANCELLED", "retryable": false}
	}
	return d.snpRequest("POST", "/node/v0/jobs/"+job+"/result", mustMarshal(res), nil)
}

// pollCancel requests the job list without acknowledging and returns cancel[].
func (d pc) pollCancel() (jobs []map[string]any, cancel []string) {
	d.beat()
	w := d.snpRequest("GET", "/node/v0/jobs?wait=0", nil, nil)
	if w.Code != 200 {
		return nil, nil
	}
	var out struct {
		Jobs   []map[string]any `json:"jobs"`
		Cancel []string         `json:"cancel"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out.Jobs, out.Cancel
}

// finishSucceeded sends result succeeded with the given output object.
func (d pc) finishSucceeded(job string, output map[string]any) *httptest.ResponseRecorder {
	return d.snpRequest("POST", "/node/v0/jobs/"+job+"/result", mustMarshal(map[string]any{
		"state": "succeeded", "last_seq": 0, "output": output,
	}), nil)
}

// putContent uploads data over PUT /node/v0/jobs/{id}/content (single chunk).
func (d pc) putContent(jobID string, data []byte) *httptest.ResponseRecorder {
	return d.snpUploadContent(jobID, data)
}

// getContent downloads /node/v0/jobs/{id}/content (full file).
func (d pc) getContent(jobID string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "/node/v0/jobs/"+jobID+"/content", nil)
	return d.signedRecorder(r)
}

func (d pc) ack(jobID string, accepted bool) *httptest.ResponseRecorder {
	body := map[string]any{"accepted": accepted}
	if !accepted {
		body["error"] = map[string]any{"code": "OPS709", "name": "UNSUPPORTED_OPERATION", "retryable": false}
	}
	return d.snpRequest("POST", "/node/v0/jobs/"+jobID+"/ack", mustMarshal(body), nil)
}

// finish reports a terminal job state the way the legacy tests did.
func (d pc) finish(job, state, stdout string) {
	d.finishErr(job, state, stdout, "")
}

func (d pc) finishErr(job, state, stdout, errCode string) {
	t := d.e.t
	var last int64
	// A JSON object stdout (structured results such as window meta) becomes the
	// SNP result.output directly.
	if strings.HasPrefix(strings.TrimSpace(stdout), "{") {
		var out map[string]any
		if json.Unmarshal([]byte(stdout), &out) == nil {
			if _, ok := out["exit_code"]; !ok {
				out["exit_code"] = 0
			}
			res := map[string]any{"state": state, "last_seq": 0, "output": out}
			w := d.snpRequest("POST", "/node/v0/jobs/"+job+"/result", mustMarshal(res), nil)
			if w.Code != 204 {
				t.Fatalf("result = %d %s", w.Code, w.Body.String())
			}
			return
		}
	}
	if stdout != "" {
		last = 1
		ev := map[string]any{"events": []any{map[string]any{
			"seq": 1, "type": "output", "stream": "stdout", "encoding": "base64",
			"data": base64.StdEncoding.EncodeToString([]byte(stdout)),
		}}}
		w := d.snpRequest("POST", "/node/v0/jobs/"+job+"/events", mustMarshal(ev), nil)
		if w.Code != 200 {
			t.Fatalf("events = %d %s", w.Code, w.Body.String())
		}
	}
	res := map[string]any{"state": state, "last_seq": last}
	switch state {
	case "succeeded":
		res["output"] = map[string]any{"exit_code": 0}
	case "failed":
		code := errCode
		if code == "" {
			code = "OPS708"
		}
		res["error"] = map[string]any{"code": code, "name": "COMMAND_FAILED", "retryable": false, "detail": stdout}
	case "cancelled":
		res["error"] = map[string]any{"code": "JOB505", "name": "JOB_CANCELLED", "retryable": false}
	}
	w := d.snpRequest("POST", "/node/v0/jobs/"+job+"/result", mustMarshal(res), nil)
	if w.Code != 204 {
		t.Fatalf("result = %d %s", w.Code, w.Body.String())
	}
}

func (d pc) next(h http.Handler) string {
	jobs := d.poll()
	if len(jobs) == 0 {
		return ""
	}
	return jobs[0].(map[string]any)["id"].(string)
}

// snpUploadContent uploads data to /node/v0/jobs/{id}/content as the node.
func (d pc) snpUploadContent(jobID string, data []byte) *httptest.ResponseRecorder {
	total := len(data)
	body := data
	rng := "bytes */0"
	if total > 0 {
		rng = "bytes 0-" + snpItoa(total-1) + "/" + snpItoa(total)
	}
	return d.snpRequest("PUT", "/node/v0/jobs/"+jobID+"/content", body, map[string]string{
		"Content-Type": "application/octet-stream", "Node-Range": rng,
	})
}

func snpItoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
