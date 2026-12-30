package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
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
		case r.Method == "POST" && r.URL.Path == "/api/admin/snp/pairings/p_409/approve":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"code":"pairing_not_revealed","message":"端末の鍵公開より前は承認できません"}`))
		case r.Method == "POST" && r.URL.Path == "/api/admin/snp/pairings/p_2/deny":
			w.WriteHeader(204)
		case r.Method == "DELETE" && r.URL.Path == "/api/admin/snp/nodes/n_1":
			w.WriteHeader(204)
		case r.Method == "GET" && r.URL.Path == "/api/admin/snp/nodes/n_1/manifest":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"node_id":"n_1","name":"PC1","manifest_hash":"h1","operations":[{"name":"std.desktop.windows","hash":"a","status":"approved"},{"name":"std.shell.exec","hash":"b","status":"pending"}]}`))
		case r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/api/admin/snp/nodes/n_1/manifest/operations/"):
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
		{[]string{"snp", "ops", "n_1", "--json"}, []string{"ops", "n_1", "--json"}},
		{[]string{"snp", "approve-ops", "n_1", "--all"}, []string{"approve-ops", "n_1", "--all"}},
		{[]string{"snp", "approve-ops", "n_1", "std.shell.exec"}, []string{"approve-ops", "n_1", "std.shell.exec"}},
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
	if h := helpText(); !strings.Contains(h, "shubctl snp approve <pairing_id> <確認コード>") || !strings.Contains(h, "shubctl snp pending") || !strings.Contains(h, "shubctl snp revoke") || !strings.Contains(h, "shubctl snp ops <node_id>") || !strings.Contains(h, "shubctl snp approve-ops <node_id>") {
		t.Error("help text is missing the shubctl snp commands")
	}
	if regexp.MustCompile(`\bhubctl\b`).MatchString(helpText()) {
		t.Error("help text still has a stray hubctl command name")
	}
	// parseRoute must preserve `help` subcommand arguments so `shubctl help snp` works.
	if r, err := parseRoute([]string{"help", "snp"}); err != nil || r.cmd != "help" || len(r.args) != 1 || r.args[0] != "snp" {
		t.Fatalf("parseRoute(help snp) = %+v %v", r, err)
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
	if err := cliSNP(s, []string{"ops", "n_1"}); err != nil {
		t.Fatalf("ops: %v", err)
	}
	if err := cliSNP(s, []string{"approve-ops", "n_1", "--all"}); err != nil {
		t.Fatalf("approve-ops --all: %v", err)
	}

	reqs := snpAdminReqs(getReqs())
	want := []struct{ method, uri, body string }{
		{"GET", "/api/admin/snp/pairings", ""},
		{"POST", "/api/admin/snp/pairings/p_1/approve", `{"code":"ABCD-2345"}`},
		{"POST", "/api/admin/snp/pairings/p_2/deny", ""},
		{"GET", "/api/admin/snp/nodes", ""},
		{"DELETE", "/api/admin/snp/nodes/n_1", ""},
		{"GET", "/api/admin/snp/nodes/n_1/manifest", ""},
		{"GET", "/api/admin/snp/nodes/n_1/manifest", ""},
		{"PUT", "/api/admin/snp/nodes/n_1/manifest/operations/std.desktop.windows", `{"status":"approved"}`},
		{"PUT", "/api/admin/snp/nodes/n_1/manifest/operations/std.shell.exec", `{"status":"approved"}`},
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
			} else if exp["code"] != "" && got["code"] != exp["code"] {
				t.Errorf("req[%d] code = %q, want %q", i, got["code"], exp["code"])
			} else if exp["status"] != "" && got["status"] != exp["status"] {
				t.Errorf("req[%d] status = %q, want %q", i, got["status"], exp["status"])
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
	// No args / help flags show the dedicated snp help (no error, no client.json needed).
	for _, args := range [][]string{nil, {"--help"}, {"-h"}, {"help"}} {
		if err := cliSNP(s, args); err != nil {
			t.Errorf("cliSNP(%v) should print help, got %v", args, err)
		}
	}
	// 409 pairing_not_revealed / already handled gets a clear Japanese hint.
	err := cliSNP(s, []string{"approve", "p_409", "ABCD-2345"})
	if err == nil || !strings.Contains(err.Error(), "端末の鍵公開待ち") || !strings.Contains(err.Error(), "shubctl snp pending") {
		t.Errorf("409 error wording = %v", err)
	}
}

// Help must work BEFORE load(): no client.json is required for `shubctl snp --help`
// and `shubctl help snp`.
func TestSNPHelpWithoutClientJSON(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	orig := cached
	cached = nil
	t.Cleanup(func() { cached = orig })
	for _, args := range [][]string{{"snp", "--help"}, {"snp", "-h"}, {"snp", "help"}, {"snp"}, {"help", "snp"}, {"snp", "approve", "--help"}} {
		if err := execArgs(args); err != nil {
			t.Errorf("execArgs(%v) without client.json = %v", args, err)
		}
	}
	for _, want := range []string{"snp pending", "snp approve", "snp deny", "snp nodes", "snp revoke", "snp ops", "snp approve-ops"} {
		if !strings.Contains(snpHelpText(), want) {
			t.Errorf("snpHelpText missing %q", want)
		}
	}
	if regexp.MustCompile(`\bhubctl\b`).MatchString(snpHelpText()) {
		t.Error("snpHelpText still mentions hubctl")
	}
}
