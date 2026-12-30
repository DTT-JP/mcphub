package hub

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCIMDValidation(t *testing.T) {
	good := "https://client.example/oauth/client.json"
	if _, err := validateCIMDURL(good); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"http://client.example/x.json", "https://client.example", "https://client.example/",
		"https://client.example:8443/x.json", "https://user@client.example/x.json",
		"https://client.example/x.json?x=1", "https://client.example/x.json#f",
		"https://client.example/a/../b.json", "https://client.example/a/./b.json",
		"https://client.example/a/%2e%2e/b.json", "https://client.example/a%2fb.json",
		"https://client.example\\x.json", "https://client.example/%0a", "ftp://client.example/x",
		"https://client.example:443/a b.json", "https://exa mple.com/x", "https://client.example/" + strings.Repeat("a", 2100),
		"", "https:///x", "https://client.example/x#",
	} {
		if _, err := validateCIMDURL(bad); err == nil {
			t.Errorf("通してはいけないURL: %q", bad)
		}
	}
	if _, err := validateCIMDURL("https://client.example:443/x.json"); err != nil {
		t.Errorf("443ポートは許すべき: %v", err)
	}

	for ip, want := range map[string]bool{
		"127.0.0.1": false, "10.0.0.1": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "224.0.0.1": false,
		"255.255.255.255": false, "198.18.0.1": false, "192.0.2.1": false,
		"::1": false, "::": false, "fc00::1": false, "fd00:ec2::254": false, "fe80::1": false,
		"::ffff:127.0.0.1": false, "::ffff:169.254.169.254": false, "64:ff9b::a00:1": false, "2001:db8::1": false,
		"93.184.216.34": true, "8.8.8.8": true, "2606:4700:4700::1111": true, "1.1.1.1": true,
	} {
		got := isPublicIP(netip.MustParseAddr(ip))
		if got != want {
			t.Errorf("isPublicIP(%s) = %v, want %v", ip, got, want)
		}
	}

	doc := cimdDoc{ClientID: good, ClientName: "Web", RedirectURIs: []string{"https://client.example/cb"},
		TokenEndpointAuthMethod: "none", GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"}}
	if err := validateCIMDDoc(good, doc); err != nil {
		t.Fatal(err)
	}
	badDocs := []func(d *cimdDoc){
		func(d *cimdDoc) { d.ClientID = "https://client.example/other.json" }, // 完全一致でない
		func(d *cimdDoc) { d.ClientName = "" },
		func(d *cimdDoc) { d.ClientName = strings.Repeat("a", 201) },
		func(d *cimdDoc) { d.RedirectURIs = nil },
		func(d *cimdDoc) { d.RedirectURIs = []string{"http://evil.example/cb"} },
		func(d *cimdDoc) { d.ClientSecret = json.RawMessage(`"s"`) },
		func(d *cimdDoc) { d.TokenEndpointAuthMethod = "client_secret_basic" },
		func(d *cimdDoc) { d.GrantTypes = []string{"client_credentials"} },
		func(d *cimdDoc) { d.ResponseTypes = []string{"token"} },
	}
	for i, f := range badDocs {
		d := doc
		f(&d)
		if err := validateCIMDDoc(good, d); err == nil {
			t.Errorf("不正な文書 %d を通した", i)
		}
	}
}

func TestCIMDFlow(t *testing.T) {
	e := newEnv(t)
	e.h.PublicURL, e.h.WebClientURL = "https://hub.test", "https://app.test"
	h := e.h.Handler()
	serve := func(method, path, ctype, body string, headers ...string) *httptest.ResponseRecorder {
		e.clock.add(time.Second)
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", ctype)
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const cid = "https://client.example/oauth/client.json"
	doc := cimdDoc{ClientID: cid, ClientName: "Claude Web", RedirectURIs: []string{"https://client.example/cb"},
		TokenEndpointAuthMethod: "none", GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"}}
	var fetches int32
	e.h.cimdTestFetch = func(ctx context.Context, raw string) (cimdDoc, error) {
		atomic.AddInt32(&fetches, 1)
		if raw != cid {
			return cimdDoc{}, errors.New("not found")
		}
		return doc, nil
	}

	// メタデータに CIMD 対応を宣言している
	w := serve("GET", "/.well-known/oauth-authorization-server", "", "")
	if !strings.Contains(w.Body.String(), `"client_id_metadata_document_supported":true`) {
		t.Fatal(w.Body)
	}

	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"response_type": {"code"}, "client_id": {cid}, "redirect_uri": {"https://client.example/cb"},
		"state": {"st"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"}, "resource": {"https://hub.test/mcp"}}
	w = serve("GET", "/authorize?"+q.Encode(), "", "")
	loc, _ := url.Parse(w.Header().Get("Location"))
	if w.Code != 302 || loc.Host != "app.test" {
		t.Fatalf("authorize: %d %s %s", w.Code, w.Body, w.Header())
	}
	reqID := loc.Query().Get("request_id")
	view := e.want(200, "GET", "/api/admin/oauth/requests/"+reqID, e.admin, "")
	if view["client_name"] != "Claude Web" {
		t.Fatal(view)
	}
	out := e.want(200, "POST", "/api/admin/oauth/requests/"+reqID, e.admin, `{"decision":"allow"}`)
	back, _ := url.Parse(out["redirect_uri"].(string))
	if back.Host != "client.example" || back.Query().Get("code") == "" || back.Query().Get("state") != "st" || back.Query().Get("iss") != "https://hub.test" {
		t.Fatal(out)
	}
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {cid}, "code": {back.Query().Get("code")},
		"redirect_uri": {"https://client.example/cb"}, "code_verifier": {verifier}, "resource": {"https://hub.test/mcp"}}
	w = serve("POST", "/token", "application/x-www-form-urlencoded", form.Encode())
	var tok map[string]any
	json.Unmarshal(w.Body.Bytes(), &tok)
	if w.Code != 200 || tok["access_token"] == nil {
		t.Fatalf("token: %d %s", w.Code, w.Body)
	}
	if w.Header().Get("Cache-Control") == "" {
		t.Fatal("token 応答に Cache-Control がない")
	}
	access := tok["access_token"].(string)
	e.want(200, "GET", "/api/v1/mail", access, "")
	e.want(403, "GET", "/api/admin/settings", access, "")
	var pname, pid string
	if e.h.db.QueryRow(`SELECT coalesce(p.name,''),o.principal_id FROM oauth_clients o LEFT JOIN principals p ON p.id=o.principal_id WHERE o.id=?`, cid).Scan(&pname, &pid) != nil || pid == "" {
		t.Fatal("CIMDクライアントが記録されていない")
	}
	if _, err := e.h.clientPrincipal(cid, "Claude Web", "https://client.example/cb"); err != nil {
		t.Fatal(err)
	}

	// キャッシュが効く(2回目は取得しない)
	if atomic.LoadInt32(&fetches) != 1 {
		t.Fatalf("fetch回数: %d", fetches)
	}
	q.Set("state", "st2")
	w = serve("GET", "/authorize?"+q.Encode(), "", "")
	if w.Code != 302 || atomic.LoadInt32(&fetches) != 1 {
		t.Fatalf("キャッシュされていない: %d %d", w.Code, fetches)
	}
	// 期限が過ぎたら取り直す
	atomic.StoreInt32(&fetches, 0)
	e.clock.add(2 * time.Hour)
	w = serve("GET", "/authorize?"+q.Encode(), "", "")
	if w.Code != 302 || atomic.LoadInt32(&fetches) != 1 {
		t.Fatalf("再取得していない: %d %d", w.Code, fetches)
	}

	// 文書にない redirect_uri は拒否
	q2 := url.Values{"response_type": {"code"}, "client_id": {cid}, "redirect_uri": {"https://evil.example/cb"},
		"state": {"x"}, "code_challenge": {q.Get("code_challenge")}, "code_challenge_method": {"S256"}}
	if w := serve("GET", "/authorize?"+q2.Encode(), "", ""); w.Code != 400 || w.Header().Get("Location") != "" {
		t.Fatalf("redirect_uri: %d", w.Code)
	}
	// 文書の client_id が一致しない・秘密を持つ文書は拒否
	e.h.cimdCache = map[string]cimdEntry{}
	e.h.cimdTestFetch = func(ctx context.Context, raw string) (cimdDoc, error) {
		d := doc
		d.ClientID = "https://client.example/other.json"
		return d, nil
	}
	q.Set("state", "st3")
	if w := serve("GET", "/authorize?"+q.Encode(), "", ""); w.Code != 400 {
		t.Fatalf("client_id不一致: %d", w.Code)
	}
	e.h.cimdTestFetch = func(ctx context.Context, raw string) (cimdDoc, error) {
		d := doc
		d.TokenEndpointAuthMethod = "client_secret_basic"
		return d, nil
	}
	if w := serve("GET", "/authorize?"+q.Encode(), "", ""); w.Code != 400 {
		t.Fatalf("共有秘密: %d", w.Code)
	}
	e.h.cimdTestFetch = func(ctx context.Context, raw string) (cimdDoc, error) { return doc, nil }

	// http の client_id は CIMD として扱わない
	q2 = url.Values{"response_type": {"code"}, "client_id": {"http://client.example/x.json"}, "redirect_uri": {"https://client.example/cb"},
		"state": {"x"}, "code_challenge": {q.Get("code_challenge")}, "code_challenge_method": {"S256"}}
	if w := serve("GET", "/authorize?"+q2.Encode(), "", ""); w.Code != 400 {
		t.Fatalf("http client_id: %d", w.Code)
	}
	// state が長すぎる
	q.Set("state", strings.Repeat("s", 4097))
	if w := serve("GET", "/authorize?"+q.Encode(), "", ""); w.Code != 400 {
		t.Fatalf("state: %d", w.Code)
	}
	// token の resource が違う
	f := url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {tok["refresh_token"].(string)}, "resource": {"https://other.example"}}
	if w := serve("POST", "/token", "application/x-www-form-urlencoded", f.Encode()); w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_target") {
		t.Fatalf("resource: %d %s", w.Code, w.Body)
	}
	// 正しい更新は通る
	f.Del("resource")
	if w := serve("POST", "/token", "application/x-www-form-urlencoded", f.Encode()); w.Code != 200 {
		t.Fatalf("refresh: %d %s", w.Code, w.Body)
	}
}

func newTestCert(t *testing.T, dns string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: dns},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{dns}, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

// SSRF: ループバックや内部アドレスへは接続すら試みない。
func TestCIMDSSRF(t *testing.T) {
	e := newEnv(t)
	var dials int32
	e.h.cimdTestLookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	e.h.cimdTestDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		atomic.AddInt32(&dials, 1)
		return nil, errors.New("dialed")
	}
	_, err := e.h.cimdDocFor(context.Background(), "https://client.example/doc.json")
	if err == nil || !strings.Contains(err.Error(), "公開されていない") {
		t.Fatalf("内部アドレスへ接続しようとした: %v", err)
	}
	if atomic.LoadInt32(&dials) != 0 {
		t.Fatal("接続を試みた")
	}
	// 169.254.169.254(クラウドメタデータ)も同様
	e.h.cimdTestLookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
	}
	if _, err := e.h.cimdDocFor(context.Background(), "https://client.example/doc.json"); err == nil {
		t.Fatal("メタデータアドレスを通した")
	}
	if atomic.LoadInt32(&dials) != 0 {
		t.Fatal("接続を試みた")
	}
}

// 実際の HTTPS で、リダイレクト先の再検証とサイズ・文書検証を確かめる。
func TestCIMDRealHTTPSAndRedirect(t *testing.T) {
	e := newEnv(t)
	cert, pool := newTestCert(t, "client.example")
	const cid = "https://client.example/meta.json"
	var redirectTo string
	var hits int32
	mux := http.NewServeMux()
	mux.HandleFunc("/meta.json", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if redirectTo != "" {
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "max-age=120")
		json.NewEncoder(w).Encode(map[string]any{"client_id": cid, "client_name": "Real", "redirect_uris": []string{"https://client.example/cb"}})
	})
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	var dials int32
	e.h.cimdTestLookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		if host == "client.example" {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}
		return net.DefaultResolver.LookupIPAddr(ctx, host)
	}
	e.h.cimdTestDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		atomic.AddInt32(&dials, 1)
		return net.Dial("tcp", ln.Addr().String())
	}
	e.h.cimdTestRoots = pool

	doc, err := e.h.cimdDocFor(context.Background(), cid)
	if err != nil || doc.ClientName != "Real" {
		t.Fatalf("実HTTPS: %v %+v", err, doc)
	}
	if atomic.LoadInt32(&dials) != 1 {
		t.Fatalf("dials=%d", dials)
	}

	// リダイレクト先が内部アドレスなら接続しない
	redirectTo = "https://127.0.0.1/secret.json"
	e.h.cimdCache = map[string]cimdEntry{}
	if _, err := e.h.cimdDocFor(context.Background(), cid); err == nil {
		t.Fatal("内部へのリダイレクトを通した")
	}
	if atomic.LoadInt32(&dials) != 2 { // 最初の1回だけ
		t.Fatalf("リダイレクト先へ接続した: dials=%d", dials)
	}

	// リダイレクトが多すぎる
	redirectTo = cid
	e.h.cimdCache = map[string]cimdEntry{}
	if _, err := e.h.cimdDocFor(context.Background(), cid); err == nil {
		t.Fatal("無限リダイレクトを通した")
	}
	if atomic.LoadInt32(&dials) > 6 {
		t.Fatalf("リダイレクトを制限していない: %d", dials)
	}

	// 応答が大きすぎる
	redirectTo = ""
	e.h.cimdCache = map[string]cimdEntry{}
	e.h.db.Exec(`INSERT OR REPLACE INTO settings(key,value,updated_by,updated_at) VALUES('cimd_max_bytes',1024,'t',0)`)
	e.h.invalidateSettings()
	big := http.NewServeMux()
	big.HandleFunc("/meta.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"client_id":"` + cid + `","client_name":"` + strings.Repeat("x", 1024) + `","redirect_uris":["https://client.example/cb"]}`))
	})
	srv.Handler = big
	if _, err := e.h.cimdDocFor(context.Background(), cid); err == nil {
		t.Fatal("大きすぎる応答を通した")
	}
	// JSONでない応答
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html>"))
	})
	if _, err := e.h.cimdDocFor(context.Background(), cid); err == nil {
		t.Fatal("JSONでない応答を通した")
	}
}
