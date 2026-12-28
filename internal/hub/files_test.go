package hub

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/rand/v2"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func (e *env) raw(method, path, token string, body []byte, headers ...string) *httptest.ResponseRecorder {
	e.clock = e.clock.Add(time.Second)
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	if token == e.admin {
		k := e.keys
		if method == "GET" {
			k.user = nil
		}
		headers = append(headers, sign(e.challenge(), method, path, string(body), k)...)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	e.h.Handler().ServeHTTP(w, r)
	return w
}

func sha(b []byte) string { x := sha256.Sum256(b); return hex.EncodeToString(x[:]) }

func (e *env) start(token string, data []byte) (string, int) {
	body, _ := json.Marshal(map[string]any{"name": "資料.bin", "size": len(data), "sha256": sha(data)})
	out := e.want(201, "POST", "/api/v1/uploads", token, string(body))
	return out["upload_id"].(string), int(out["part_size"].(float64))
}

func TestFiles(t *testing.T) {
	e := newEnv(t)
	a, b := e.principal("a", "ai"), e.principal("b", "ai")
	aTok, bTok := e.token(a), e.token(b)
	e.want(403, "POST", "/api/v1/uploads", aTok, `{"name":"x","size":1,"sha256":"`+sha([]byte("x"))+`"}`)
	e.grant(a.ID, `[{"permission":"file.read","effect":"allow"},{"permission":"file.write","effect":"allow"}]`)

	// 100MB超を分割し、途中で止めて再開する
	data := make([]byte, 101<<20+123)
	rand.NewChaCha8([32]byte{}).Read(data)
	id, ps := e.start(aTok, data)
	n := (len(data) + ps - 1) / ps
	url := "/api/v1/uploads/" + id
	put := func(i int, p []byte) int {
		return e.raw("PUT", url+"/parts/"+itoa(i), aTok, p).Code
	}
	part := func(i int) []byte { return data[(i-1)*ps : min(i*ps, len(data))] }
	complete := `{"sha256":"` + sha(data) + `"}`
	for i := n; i > 3; i-- { // 順不同で送る
		if c := put(i, part(i)); c != 204 {
			t.Fatal("part", i, c)
		}
	}
	if put(1, part(1)[:10]) != 400 || put(n+1, part(n)) != 400 || put(n, part(1)) != 400 {
		t.Fatal("長さや番号の誤りを受け付けた")
	}
	e.want(409, "POST", url+"/complete", aTok, complete)
	if got := e.want(200, "GET", url, aTok, "")["parts"].([]any); len(got) != n-3 {
		t.Fatal(got)
	}
	bad := bytes.Clone(part(2))
	bad[0] ^= 1
	if c := put(1, part(1)); c != 204 {
		t.Fatalf("part 1 = %d, want 204", c)
	}
	if c := put(2, bad); c != 204 {
		t.Fatalf("part 2 (bad) = %d, want 204", c)
	}
	if c := put(3, part(3)); c != 204 {
		t.Fatalf("part 3 = %d, want 204", c)
	}
	e.want(422, "POST", url+"/complete", aTok, complete)
	e.want(404, "GET", "/api/v1/files/"+id, aTok, "") // 確定前は読めない
	put(2, part(2))
	e.want(201, "POST", url+"/complete", aTok, complete)
	e.want(201, "POST", url+"/complete", aTok, complete) // 再送
	if put(1, part(1)) != 409 {
		t.Fatal("確定後に書き換えた")
	}

	file := "/api/v1/files/" + id
	if w := e.raw("GET", file, aTok, nil); w.Code != 200 || sha(w.Body.Bytes()) != sha(data) {
		t.Fatal(w.Code)
	}
	if w := e.raw("GET", file, aTok, nil, "Range", "bytes=1000-1999"); w.Code != 206 || !bytes.Equal(w.Body.Bytes(), data[1000:2000]) {
		t.Fatal(w.Code)
	}

	// 権限のない相手には見えない
	e.want(403, "GET", "/api/v1/files", bTok, "")
	e.want(404, "GET", file, bTok, "")
	e.want(404, "DELETE", file, bTok, "")
	e.want(404, "POST", "/api/v1/mail", bTok, `{"to":["owner"],"attachment_ids":["`+id+`"]}`)
	// file.write だけのAIの削除は承認必須
	ap := e.want(202, "DELETE", file, aTok, "")["approval_id"].(string)
	e.reauth()
	e.want(204, "POST", "/api/admin/approvals/"+ap, e.admin, `{"decision":"deny"}`)
	e.want(200, "GET", "/api/v1/files", aTok, "")
	e.want(201, "POST", "/api/v1/mail", aTok, `{"to":["owner","`+b.ID+`"],"attachment_ids":["`+id+`"]}`)
	got := e.want(200, "GET", "/api/v1/mail", bTok, "")["items"].([]any)[0].(map[string]any)
	if got["attachment_ids"].([]any)[0] != id {
		t.Fatal(got)
	}

	// 添付を受け取った相手は file.read がなくても読める。緊急停止は効く
	if w := e.raw("GET", file, bTok, nil, "Range", "bytes=0-9"); w.Code != 206 {
		t.Fatal(w.Code)
	}
	stop := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"permission","target":"file.read"}`)["id"].(string)
	e.want(404, "GET", file, bTok, "")
	e.want(204, "DELETE", "/api/admin/stops/"+stop, e.admin, "")

	// 受け取っただけでは、ほかの人へ添付し直せない
	e.want(404, "POST", "/api/v1/mail", bTok, `{"to":["owner"],"attachment_ids":["`+id+`"]}`)

	// 他人のアップロードには触れない
	other, _ := e.start(aTok, []byte("abc"))
	e.want(403, "GET", "/api/v1/uploads/"+other, bTok, "")
	// 放置分は期限で消える
	e.raw("PUT", "/api/v1/uploads/"+other+"/parts/1", aTok, []byte("abc"))
	e.clock = e.clock.Add(49 * time.Hour)
	e.h.Cleanup()
	if _, err := os.Stat(e.h.filePath(other)); !os.IsNotExist(err) {
		t.Fatal("残っている")
	}
	e.want(404, "GET", "/api/v1/uploads/"+other, aTok, "")

	// file.delete があれば削除できる
	e.admin = e.login()
	e.want(200, "PUT", "/api/admin/principals/"+a.ID+"/grants", e.admin,
		`[{"permission":"file.read","effect":"allow"},{"permission":"file.delete","effect":"allow"}]`, "If-Match", `"2"`)
	e.want(204, "DELETE", file, aTok, "")
	e.want(404, "GET", file, aTok, "")
}

// 持ち主は分割の送信にも本人鍵の署名が必要。1MiBを超える本文も受け付ける。
func TestOwnerUpload(t *testing.T) {
	e := newEnv(t)
	var owner string
	e.h.db.QueryRow(`SELECT id FROM principals WHERE kind='admin'`).Scan(&owner)
	// Owner には 1台目のペアリング承認時に初期グラントが入るため、現在の grants_version に合わせる (#20)
	var gv int64
	if err := e.h.db.QueryRow(`SELECT grants_version FROM principals WHERE id=?`, owner).Scan(&gv); err != nil {
		t.Fatal(err)
	}
	e.want(200, "PUT", "/api/admin/principals/"+owner+"/grants", e.admin,
		`[{"permission":"file.write","effect":"allow"}]`, "If-Match", `"`+itoa(int(gv))+`"`)
	data := bytes.Repeat([]byte("z"), 2<<20)
	id, _ := e.start(e.admin, data)
	url := "/api/v1/uploads/" + id
	if w := e.raw("PUT", url+"/parts/1", e.admin, data); w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	e.want(201, "POST", url+"/complete", e.admin, `{"sha256":"`+sha(data)+`"}`)
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }
