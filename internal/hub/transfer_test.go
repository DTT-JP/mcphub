package hub

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func (e *env) putGrants(id string, version int, js string) map[string]any {
	e.t.Helper()
	return e.want(200, "PUT", "/api/admin/principals/"+id+"/grants", e.admin, js, "If-Match", `"`+itoa(version)+`"`)
}

// uploadSmall は共有ファイルを分割アップロードで1つ作る。
func (e *env) uploadSmall(token, name string, data []byte) string {
	e.t.Helper()
	body, _ := json.Marshal(map[string]any{"name": name, "size": len(data), "sha256": sha(data)})
	out := e.want(201, "POST", "/api/v1/uploads", token, string(body))
	id := out["upload_id"].(string)
	if w := e.raw("PUT", "/api/v1/uploads/"+id+"/parts/1", token, data); w.Code != 204 {
		e.t.Fatalf("part: %d %s", w.Code, w.Body)
	}
	e.want(201, "POST", "/api/v1/uploads/"+id+"/complete", token, `{"sha256":"`+sha(data)+`"}`)
	return id
}

// addPC は名前を指定して端末を追加する(newPC は毎回 "win" なので2台目用)。
func (e *env) addPC(name string) pc {
	p := e.want(201, "POST", "/api/v1/pairing", "", `{"name":"`+name+`","kind":"device"}`)
	e.reauth()
	e.want(204, "POST", "/api/admin/pairing/approve", e.admin, `{"code":"`+p["code"].(string)+`"}`)
	out := e.want(200, "GET", "/api/v1/pairing/"+p["id"].(string), "", "", "X-Poll-Secret", p["poll_secret"].(string))
	d := pc{e: e, token: out["token"].(string)}
	e.h.db.QueryRow(`SELECT id FROM principals WHERE name=? AND kind='device'`, name).Scan(&d.id)
	d.beat()
	return d
}

func (e *env) jobEvents(token, job string, payload map[string]any) *httptest.ResponseRecorder {
	e.t.Helper()
	b, _ := json.Marshal(payload)
	return e.raw("POST", "/agent/v1/jobs/"+job+"/events", token, b)
}

func TestDirectPushAndPull(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	ai := e.principal("a", "ai")
	tok := e.token(ai)
	e.putGrants(ai.ID, 1, `[{"permission":"device.view","effect":"allow"},
		{"permission":"file.write","effect":"allow"},
		{"permission":"file.read","effect":"allow"},
		{"permission":"file.write","effect":"allow","device_id":"`+d.id+`","path_prefix":"C:/out"}]`)
	d.beat()

	data := bytes.Repeat([]byte("0123456789abcdef"), 1024*8) // 128KiB
	sum := sha256.Sum256(data)
	hexSum := hex.EncodeToString(sum[:])

	// --- PC → Hub (file_push) ---
	out := e.want(202, "POST", "/api/v1/devices/"+d.id+"/file-push", tok, `{"path":"C:/work/photo.bin"}`)
	job := out["job_id"].(string)
	if out["state"] != "queued" {
		t.Fatal(out)
	}
	got := d.poll()
	if len(got) != 1 {
		t.Fatal(got)
	}
	j := got[0].(map[string]any)
	if j["kind"] != "file_push" {
		t.Fatal(j)
	}
	args := j["args"].(map[string]any)
	if args["path"] != "C:/work/photo.bin" || args["max_bytes"].(float64) != float64(e.h.setting("transfer_max_bytes")) {
		t.Fatal(args)
	}
	// 本文をストリームで送る(JSON/base64ではない)
	if w := e.raw("PUT", "/agent/v1/jobs/"+job+"/content", d.token, data); w.Code != 204 {
		t.Fatalf("content: %d %s", w.Code, w.Body)
	}
	// 二度目は拒否
	if w := e.raw("PUT", "/agent/v1/jobs/"+job+"/content", d.token, data); w.Code != 409 {
		t.Fatalf("二重受信: %d", w.Code)
	}
	// エージェントがハッシュとサイズを報告して完了
	rep, _ := json.Marshal(map[string]any{"sha256": hexSum, "size": len(data)})
	w := d.e.raw("POST", "/agent/v1/jobs/"+job+"/events", d.token,
		[]byte(`{"seq":1,"state":"succeeded","stream":"stdout","data":"`+base64.StdEncoding.EncodeToString(rep)+`"}`))
	if w.Code != 204 {
		t.Fatalf("event: %d %s", w.Code, w.Body)
	}
	jo := e.want(200, "GET", "/api/v1/jobs/"+job, tok, "")
	if jo["state"] != "succeeded" {
		t.Fatal(jo)
	}
	raw, _ := base64.StdEncoding.DecodeString(jo["output"].([]any)[0].(map[string]any)["data"].(string))
	var fi struct {
		FileID string `json:"file_id"`
		Name   string `json:"name"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}
	if json.Unmarshal(raw, &fi) != nil || fi.Name != "photo.bin" || fi.Size != int64(len(data)) || fi.SHA256 != hexSum || fi.FileID == "" {
		t.Fatalf("file info: %s", raw)
	}
	// 共有ファイルとして読める
	if w := e.raw("GET", "/api/v1/files/"+fi.FileID, tok, nil); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatalf("download: %d %d", w.Code, len(w.Body.Bytes()))
	}
	if w := e.raw("GET", "/api/v1/files/"+fi.FileID, tok, nil, "Range", "bytes=10-19"); w.Code != 206 || string(w.Body.Bytes()) != "abcdef0123" {
		t.Fatalf("range: %d %s", w.Code, w.Body)
	}
	// 一覧に出る
	list := e.want(200, "GET", "/api/v1/files", tok, "")
	if len(list["items"].([]any)) != 1 {
		t.Fatal(list)
	}

	// --- ハッシュ偽装は失敗にする ---
	out = e.want(202, "POST", "/api/v1/devices/"+d.id+"/file-push", tok, `{"path":"C:/work/photo.bin","name":"x2.bin"}`)
	job2 := out["job_id"].(string)
	d.poll()
	if w := e.raw("PUT", "/agent/v1/jobs/"+job2+"/content", d.token, data); w.Code != 204 {
		t.Fatal(w.Code)
	}
	w = e.raw("POST", "/agent/v1/jobs/"+job2+"/events", d.token,
		[]byte(`{"seq":1,"state":"succeeded","stream":"stdout","data":"`+base64.StdEncoding.EncodeToString([]byte(`{"sha256":"`+strings.Repeat("0", 64)+`","size":`+itoa(len(data))+`}`))+`"}`))
	if w.Code != 204 {
		t.Fatal(w.Code)
	}
	if jo := e.want(200, "GET", "/api/v1/jobs/"+job2, tok, ""); jo["state"] != "failed" {
		t.Fatalf("hash偽装が通った: %v", jo)
	}
	// 本文なしで成功を報告しても失敗
	out = e.want(202, "POST", "/api/v1/devices/"+d.id+"/file-push", tok, `{"path":"C:/work/photo.bin","name":"x3.bin"}`)
	job3 := out["job_id"].(string)
	d.poll()
	w = e.raw("POST", "/agent/v1/jobs/"+job3+"/events", d.token,
		[]byte(`{"seq":1,"state":"succeeded","stream":"stdout","data":"`+base64.StdEncoding.EncodeToString(rep)+`"}`))
	if w.Code != 204 {
		t.Fatal(w.Code)
	}
	if jo := e.want(200, "GET", "/api/v1/jobs/"+job3, tok, ""); jo["state"] != "failed" {
		t.Fatalf("本文なしで成功になった: %v", jo)
	}

	// --- Hub → PC (file_pull) ---
	out = e.want(202, "POST", "/api/v1/devices/"+d.id+"/file-pull", tok,
		`{"file_id":"`+fi.FileID+`","path":"C:/out/copy.bin"}`)
	job4 := out["job_id"].(string)
	got = d.poll()
	j = got[0].(map[string]any)
	if j["kind"] != "file_pull" {
		t.Fatal(j)
	}
	pargs := j["args"].(map[string]any)
	if pargs["sha256"] != hexSum || pargs["size"].(float64) != float64(len(data)) || pargs["if_match"] != "" || pargs["path"] != "C:/out/copy.bin" {
		t.Fatal(pargs)
	}
	w = e.raw("GET", "/agent/v1/jobs/"+job4+"/content", d.token, nil)
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatalf("pull content: %d %d", w.Code, len(w.Body.Bytes()))
	}
	w = e.raw("POST", "/agent/v1/jobs/"+job4+"/events", d.token,
		[]byte(`{"seq":1,"state":"succeeded","stream":"stdout","data":"`+base64.StdEncoding.EncodeToString(rep)+`"}`))
	if w.Code != 204 {
		t.Fatal(w.Code)
	}
	if jo := e.want(200, "GET", "/api/v1/jobs/"+job4, tok, ""); jo["state"] != "succeeded" {
		t.Fatal(jo)
	}

	// if_match の形式が変なら400
	e.want(400, "POST", "/api/v1/devices/"+d.id+"/file-pull", tok, `{"file_id":"`+fi.FileID+`","path":"C:/out/copy.bin","if_match":"not-a-hash"}`)
	// 変な保存先パスは400
	e.want(400, "POST", "/api/v1/devices/"+d.id+"/file-pull", tok, `{"file_id":"`+fi.FileID+`","path":"C:/out/evil."}`)
	// 別のPCの端末トークンでは本文を取れない
	other := e.addPC("win2")
	if w := e.raw("GET", "/agent/v1/jobs/"+job4+"/content", other.token, nil); w.Code != 404 {
		t.Fatalf("他人のジョブの本文: %d", w.Code)
	}
	// 通常の deviceFile は if_match 形式を検証する
	d.beat()
	e.want(400, "PUT", "/api/v1/devices/"+d.id+"/files?path="+`C:/work/a.txt`, tok, "abc", "If-Match", "xyz")
	e.want(400, "PUT", "/api/v1/devices/"+d.id+"/files?path="+`C:/work/a.txt`, tok, "abc", "If-Match", "`"+strings.Repeat("A", 60)+"`")

	// 緊急停止中は本文の取得も拒否
	out = e.want(202, "POST", "/api/v1/devices/"+d.id+"/file-pull", tok, `{"file_id":"`+fi.FileID+`","path":"C:/out/copy2.bin"}`)
	job5 := out["job_id"].(string)
	got = d.poll()
	if len(got) != 1 {
		t.Fatal("pull job not dispatched", got)
	}
	e.reauth()
	stopID := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"principal","target":"`+ai.ID+`"}`)["id"].(string)
	if w := e.raw("GET", "/agent/v1/jobs/"+job5+"/content", d.token, nil); w.Code != 403 {
		t.Fatalf("停止中の本文取得: %d %s", w.Code, w.Body)
	}
	e.want(204, "DELETE", "/api/admin/stops/"+stopID, e.admin, "")
}

func TestTransferSizeLimitAndCancel(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	ai := e.principal("a", "ai")
	tok := e.token(ai)
	e.putGrants(ai.ID, 1, `[{"permission":"device.view","effect":"allow"},
		{"permission":"file.write","effect":"allow"},
		{"permission":"file.read","effect":"allow"}]`)
	// 上限を最小の1MiBにする
	e.h.db.Exec(`INSERT OR REPLACE INTO settings(key,value,updated_by,updated_at) VALUES('transfer_max_bytes',1048576,'t',0)`)
	d.beat()
	out := e.want(202, "POST", "/api/v1/devices/"+d.id+"/file-push", tok, `{"path":"C:/work/big.bin"}`)
	job := out["job_id"].(string)
	d.poll()
	big := bytes.Repeat([]byte("a"), 1048576+1)
	if w := e.raw("PUT", "/agent/v1/jobs/"+job+"/content", d.token, big); w.Code != 413 {
		t.Fatalf("上限超え: %d", w.Code)
	}
	// 途中の一時ファイルが残らない
	if _, err := e.h.getTransfer(job); err != nil {
		t.Fatal(err)
	}
	// 中止すると一時ファイルは消えジョブは cancelled
	out = e.want(202, "POST", "/api/v1/devices/"+d.id+"/file-push", tok, `{"path":"C:/work/big.bin"}`)
	job2 := out["job_id"].(string)
	d.poll()
	small := []byte("hello")
	if w := e.raw("PUT", "/agent/v1/jobs/"+job2+"/content", d.token, small); w.Code != 204 {
		t.Fatal(w.Code)
	}
	e.want(202, "DELETE", "/api/v1/jobs/"+job2, tok, "")
	jobs, cancel := e.h.dispatch(d.id)
	if len(jobs) != 0 || len(cancel) != 1 || cancel[0] != job2 {
		t.Fatal(jobs, cancel)
	}
	e.jobEvents(d.token, job2, map[string]any{"seq": 1, "state": "cancelled"})
	if jo := e.want(200, "GET", "/api/v1/jobs/"+job2, tok, ""); jo["state"] != "cancelled" {
		t.Fatal(jo)
	}
}

func TestTransferPermissions(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	ai := e.principal("a", "ai")
	tok := e.token(ai)
	// device.view がなければ見えない
	e.want(404, "POST", "/api/v1/devices/"+d.id+"/file-push", tok, `{"path":"C:/work/a.bin"}`)
	e.putGrants(ai.ID, 1, `[{"permission":"device.view","effect":"allow"},{"permission":"file.read","effect":"allow","path_prefix":"C:/work"}]`)
	d.beat()
	// file.write(共有) がないので拒否
	e.want(403, "POST", "/api/v1/devices/"+d.id+"/file-push", tok, `{"path":"C:/work/a.bin"}`)
	// フォルダ外は拒否
	e.want(403, "POST", "/api/v1/devices/"+d.id+"/file-push", tok, `{"path":"D:/other/a.bin"}`)
	// 変なパスは400
	for _, p := range []string{"C:/work/../a", "C:/work/a.", "work/a", "C:/work/a:stream", "C:/work/CON", "C:/work/a.txt "} {
		e.want(400, "POST", "/api/v1/devices/"+d.id+"/file-push", tok, `{"path":"`+p+`"}`)
	}
	// 共有ファイルIDが無ければ404
	e.putGrants(ai.ID, 2, `[{"permission":"device.view","effect":"allow"},{"permission":"file.write","effect":"allow","device_id":"`+d.id+`","path_prefix":"C:/out"}]`)
	e.want(404, "POST", "/api/v1/devices/"+d.id+"/file-pull", tok, `{"file_id":"nope","path":"C:/out/a.bin"}`)
}
