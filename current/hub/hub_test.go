package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestFlow(t *testing.T) {
	dataDir, adminPass = t.TempDir(), "test-password-123"
	s := httptest.NewServer(routes())
	defer s.Close()
	baseURL = s.URL
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, path, body string, h map[string]string) (*http.Response, map[string]any, string) {
		req, _ := http.NewRequest(method, s.URL+path, strings.NewReader(body))
		for k, v := range h {
			req.Header.Set(k, v)
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		var m map[string]any
		json.Unmarshal(b, &m)
		return res, m, string(b)
	}
	want := func(res *http.Response, code int) {
		t.Helper()
		if res.StatusCode != code {
			t.Fatalf("status %d, want %d", res.StatusCode, code)
		}
	}
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": s.URL}

	r, _, _ := do("POST", "/mcp", "{}", nil)
	want(r, 401)
	r, reg, _ := do("POST", "/register", `{"client_name":"t","redirect_uris":["https://ex.test/cb"],"token_endpoint_auth_method":"none"}`, nil)
	want(r, 201)
	id := reg["client_id"].(string)
	sum := sha256.Sum256([]byte("verifier"))
	q := url.Values{"client_id": {id}, "redirect_uri": {"https://ex.test/cb"}, "response_type": {"code"},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}}
	r, _, _ = do("GET", "/authorize?"+q.Encode(), "", nil)
	want(r, 200)
	r, _, _ = do("POST", "/authorize?"+q.Encode(), "password=test-password-123", form)
	want(r, 303)
	loc, _ := url.Parse(r.Header.Get("Location"))
	tf := url.Values{"grant_type": {"authorization_code"}, "client_id": {id}, "code": {loc.Query().Get("code")},
		"code_verifier": {"verifier"}, "redirect_uri": {"https://ex.test/cb"}}
	r, tok, _ := do("POST", "/token", tf.Encode(), form)
	want(r, 200)
	r, _, _ = do("POST", "/token", tf.Encode(), form) // 再利用は拒否
	want(r, 400)
	auth := map[string]string{"Authorization": "Bearer " + tok["access_token"].(string)}
	for _, m := range []string{"initialize", "tools/list"} {
		r, out, _ := do("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"`+m+`","params":{}}`, auth)
		want(r, 200)
		if out["result"] == nil {
			t.Fatal(m, out)
		}
	}
	_, _, body := do("POST", "/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ping"}}`, auth)
	if !strings.Contains(body, "pong") {
		t.Fatal(body)
	}
	r, _, _ = do("POST", "/admin/login", "password=test-password-123", form)
	want(r, 303)
	form["Cookie"] = r.Cookies()[0].Name + "=" + r.Cookies()[0].Value
	for range 2 {
		r, _, _ = do("POST", "/admin/create", "name=muse", form)
		want(r, 303)
	}
	_, _, body = do("GET", "/admin", "", form)
	n := 0
	for _, g := range state.Grants {
		if g.Name == "muse" {
			n++
		}
	}
	if n != 1 {
		t.Fatal("duplicate", n)
	}
	if !strings.Contains(body, "hub_") || !strings.Contains(body, "</html>") && !strings.Contains(body, "ログアウト") {
		t.Fatal(body)
	}
}
