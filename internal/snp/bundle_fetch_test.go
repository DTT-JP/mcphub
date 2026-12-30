package snp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// P0-2: signed_bundle fetch must follow redirects (GitHub Release assets answer
// 302), send an explicit User-Agent on every hop (Cloudflare BFM rejects Go's
// default), and fail closed on a redirect to plain HTTP on a non-loopback host.
func TestHTTPFetchFollowsRedirectsSetsUAAndRejectsInsecureHop(t *testing.T) {
	const ua = "sagent/test (suzume-node-protocol/0.2)"
	var seenUA []string
	final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUA = append(seenUA, r.Header.Get("User-Agent"))
		_, _ = w.Write([]byte("verified-bundle-bytes"))
	}))
	defer final.Close()
	hop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUA = append(seenUA, r.Header.Get("User-Agent"))
		http.Redirect(w, r, final.URL+"/protocol.json", http.StatusFound)
	}))
	defer hop.Close()
	insecureHop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Non-loopback plain HTTP must be rejected (fail closed).
		http.Redirect(w, r, "http://example.com/protocol.json", http.StatusFound)
	}))
	defer insecureHop.Close()

	client := NewFetchClient(5 * time.Second)
	body, err := HTTPFetchWithUA(client, ua)(hop.URL + "/protocol.json")
	if err != nil {
		t.Fatalf("redirect fetch failed: %v", err)
	}
	if string(body) != "verified-bundle-bytes" {
		t.Fatalf("body = %q", body)
	}
	if len(seenUA) != 2 {
		t.Fatalf("expected requests on both hops, got %d (%v)", len(seenUA), seenUA)
	}
	for i, got := range seenUA {
		if got != ua {
			t.Errorf("hop %d User-Agent = %q, want %q", i, got, ua)
		}
	}

	// Default UA is explicit too (never Go-http-client/1.1).
	seenUA = nil
	if _, err := HTTPFetch(client)(hop.URL + "/protocol.json"); err != nil {
		t.Fatalf("default UA fetch failed: %v", err)
	}
	if len(seenUA) == 0 || !strings.Contains(seenUA[0], "suzume-node-protocol") || strings.HasPrefix(seenUA[0], "Go-http-client") {
		t.Fatalf("default User-Agent = %v", seenUA)
	}

	// Redirect to plain HTTP on a non-loopback host must fail closed.
	if _, err := HTTPFetchWithUA(client, ua)(insecureHop.URL + "/protocol.json"); err == nil {
		t.Fatal("expected redirect to http://example.com to be rejected (fail closed)")
	}

	// A long redirect chain exceeds the 5-hop cap.
	var chain *httptest.Server
	chain = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, chain.URL+"/loop", http.StatusFound)
	}))
	defer chain.Close()
	if _, err := HTTPFetchWithUA(client, ua)(chain.URL + "/loop"); err == nil {
		t.Fatal("expected too many redirects to fail")
	}
}
