package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type snpMockReq struct {
	Method string
	URI    string
	Body   string
}

func newSNPMockState(t *testing.T) (*state, func() []snpMockReq) {
	t.Helper()
	var mu sync.Mutex
	var reqs []snpMockReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, snpMockReq{r.Method, r.URL.RequestURI(), string(body)})
		mu.Unlock()
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v1/auth/challenge":
			_, _ = w.Write([]byte(`{"challenge":"c1"}`))
		case r.Method == "GET" && r.URL.Path == "/api/admin/snp/pairings":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"pairing_id":"p_1","name":"PC1","platform":"windows/amd64","software":"sagent/0.3.0-Suzume.3","state":"pending","confirmation_code":"ABCD-2345","expires_in":300}]}`))
		case r.Method == "GET" && r.URL.Path == "/api/admin/snp/nodes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"node_id":"n_1","name":"PC1","platform":"windows/amd64","software":"sagent/0.3.0-Suzume.3","status":"active","last_seen_at":1767000000}]}`))
		case r.Method == "POST" && r.URL.Path == "/api/admin/snp/pairings/p_1/approve":
			w.WriteHeader(204)
		case r.Method == "POST" && r.URL.Path == "/api/admin/snp/pairings/p_2/deny":
			w.WriteHeader(204)
		case r.Method == "DELETE" && r.URL.Path == "/api/admin/snp/nodes/n_1":
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	orig := cached
	cached = nil
	t.Cleanup(func() { cached = orig })
	s := newState(srv.URL, "123456")
	s.pinFunc = func() (string, error) { return "123456", nil }
	s.Token = "test-token"
	return s, func() []snpMockReq {
		mu.Lock()
		defer mu.Unlock()
		out := make([]snpMockReq, len(reqs))
		copy(out, reqs)
		return out
	}
}

func snpAdminReqs(reqs []snpMockReq) []snpMockReq {
	var out []snpMockReq
	for _, r := range reqs {
		if strings.HasPrefix(r.URI, "/api/admin/snp/") {
			out = append(out, r)
		}
	}
	return out
}

// P1-2: `shubctl snp ...` routing.
func TestParseRouteSNP(t *testing.T) {
	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"snp"}, []string{}},
		{[]string{"snp", "pending"}, []string{"pending"}},
		{[]string{"snp", "pending", "--json"}, []string{"pending", "--json"}},
		{[]string{"snp", "approve", "p_1", "ABCD-2345"}, []string{"approve", "p_1", "ABCD-2345"}},
		{[]string{"snp", "deny", "p_2"}, []string{"deny", "p_2"}},
		{[]string{"snp", "nodes"}, []string{"nodes"}},
		{[]string{"snp", "revoke", "n_1"}, []string{"revoke", "n_1"}},
	}
	for _, c := range cases {
		r, err := parseRoute(c.args)
		if err != nil {
			t.Fatalf("parseRoute(%v): %v", c.args, err)
		}
		if r.cmd != "snp" || len(r.args) != len(c.want) {
			t.Fatalf("parseRoute(%v) = %+v, want cmd=snp args=%v", c.args, r, c.want)
		}
		for i := range c.want {
			if r.args[i] != c.want[i] {
				t.Fatalf("parseRoute(%v) args = %v, want %v", c.args, r.args, c.want)
			}
		}
	}
	if h := helpText(); !strings.Contains(h, "hubctl snp approve <pairing_id> <確認コード>") || !strings.Contains(h, "hubctl snp pending") || !strings.Contains(h, "hubctl snp revoke") {
		t.Error("help text is missing the shubctl snp commands")
	}
}

// P1-2: `shubctl snp` commands call the right admin endpoints with the right
// methods and payloads.
func TestSNPCommandsEndpointsAndPayloads(t *testing.T) {
	s, getReqs := newSNPMockState(t)

	if err := cliSNP(s, []string{"pending"}); err != nil {
		t.Fatalf("pending: %v", err)
	}
	if err := cliSNP(s, []string{"approve", "p_1", "abcd 2345"}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if err := cliSNP(s, []string{"deny", "p_2"}); err != nil {
		t.Fatalf("deny: %v", err)
	}
	if err := cliSNP(s, []string{"nodes"}); err != nil {
		t.Fatalf("nodes: %v", err)
	}
	if err := cliSNP(s, []string{"revoke", "n_1"}); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	reqs := snpAdminReqs(getReqs())
	want := []struct{ method, uri, body string }{
		{"GET", "/api/admin/snp/pairings", ""},
		{"POST", "/api/admin/snp/pairings/p_1/approve", `{"code":"ABCD-2345"}`},
		{"POST", "/api/admin/snp/pairings/p_2/deny", ""},
		{"GET", "/api/admin/snp/nodes", ""},
		{"DELETE", "/api/admin/snp/nodes/n_1", ""},
	}
	if len(reqs) != len(want) {
		t.Fatalf("got %d admin snp requests, want %d: %+v", len(reqs), len(want), reqs)
	}
	for i, w := range want {
		if reqs[i].Method != w.method || reqs[i].URI != w.uri {
			t.Errorf("req[%d] = %s %s, want %s %s", i, reqs[i].Method, reqs[i].URI, w.method, w.uri)
		}
		if w.body != "" {
			var got, exp map[string]string
			if json.Unmarshal([]byte(reqs[i].Body), &got) != nil || json.Unmarshal([]byte(w.body), &exp) != nil {
				t.Errorf("req[%d] body = %q, want %q", i, reqs[i].Body, w.body)
			} else if got["code"] != exp["code"] {
				t.Errorf("req[%d] code = %q, want %q", i, got["code"], exp["code"])
			}
		}
	}
}

// P1-2: validation errors and Hub errors are reported in Japanese without
// calling the approve endpoint for a malformed code.
func TestSNPCommandErrors(t *testing.T) {
	s, getReqs := newSNPMockState(t)
	if err := cliSNP(s, []string{"approve", "p_1", "abc"}); err == nil || !strings.Contains(err.Error(), "8 文字") {
		t.Errorf("malformed code error = %v", err)
	}
	if n := len(snpAdminReqs(getReqs())); n != 0 {
		t.Errorf("malformed code still called admin API (%d requests)", n)
	}
	if err := cliSNP(s, []string{"approve", "nope", "ABCD-2345"}); err == nil || !strings.Contains(err.Error(), "見つかりません") {
		t.Errorf("404 approve error = %v", err)
	}
	if err := cliSNP(s, []string{"revoke", "nope"}); err == nil || !strings.Contains(err.Error(), "見つかりません") {
		t.Errorf("404 revoke error = %v", err)
	}
	if err := cliSNP(s, []string{"bogus"}); err == nil || !strings.Contains(err.Error(), "不明な snp サブコマンド") {
		t.Errorf("unknown subcommand error = %v", err)
	}
	if err := cliSNP(s, nil); err == nil || !strings.Contains(err.Error(), "使い方") {
		t.Errorf("usage error = %v", err)
	}
}
