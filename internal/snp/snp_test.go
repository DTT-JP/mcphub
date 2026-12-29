package snp

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestJCSCanonical(t *testing.T) {
	in := `{"b":1,"a":[true,null,"x\/y"],"a2":1.0,"z":"é","n":-0.0,"big":1e21,"small":1e-7,"e":{},"arr":[{"y":2,"x":1}]}`
	v, err := DecodeJSON([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	got, err := JCS(v)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"a":[true,null,"x/y"],"a2":1,"arr":[{"x":1,"y":2}],"b":1,"big":1e+21,"e":{},"n":0,"small":1e-7,"z":"é"}`
	if string(got) != want {
		t.Fatalf("JCS mismatch\n got: %s\nwant: %s", got, want)
	}
}

func TestJCSStringEscaping(t *testing.T) {
	v, _ := DecodeJSON([]byte(`{"k":"a\"b\\c\n\t\u0001"}`))
	got, err := JCS(v)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"k":"a\"b\\c\n\t\u0001"}`
	if string(got) != want {
		t.Fatalf("got %s want %s", got, want)
	}
}

func TestJCSUTF16KeyOrder(t *testing.T) {
	// RFC 8785 orders keys by UTF-16 code units: U+1F600 (surrogate D83D DE00)
	// sorts before U+FFFD because D83D < FFFD.
	v := map[string]any{"\ufffd": 1, "\U0001F600": 2, "a": 3}
	got, err := JCS(v)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"a\":3,\"\U0001F600\":2,\"\ufffd\":1}"
	if string(got) != want {
		t.Fatalf("got %s want %s", got, want)
	}
}

func TestJWKThumbprintAndSign(t *testing.T) {
	k, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if len(k.KeyID) != 43 {
		t.Fatalf("thumbprint should be 43 chars of base64url, got %d %q", len(k.KeyID), k.KeyID)
	}
	pk, err := k.JWK.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	msg := []byte("hello world")
	sig, err := k.SignRaw(msg)
	if err != nil {
		t.Fatal(err)
	}
	if len(sig) != 64 {
		t.Fatalf("raw signature must be 64 bytes, got %d", len(sig))
	}
	if !VerifyRaw(pk, msg, sig) {
		t.Fatal("valid signature rejected")
	}
	sig[0] ^= 1
	if VerifyRaw(pk, msg, sig) {
		t.Fatal("tampered signature accepted")
	}
	// RFC 7638 thumbprint must equal the hash of the canonical JSON.
	if got := Thumbprint(k.JWK); got != k.KeyID {
		t.Fatalf("thumbprint unstable: %s vs %s", got, k.KeyID)
	}
}

func TestConfirmationCode(t *testing.T) {
	k1, _ := NewKey()
	k2, _ := NewKey()
	code := ConfirmationCode("p_abc", k1.JWK, k2.JWK, "node-nonce", "server-nonce")
	if len(code) != 8 {
		t.Fatalf("code length %d", len(code))
	}
	for _, c := range code {
		if !strings.ContainsRune(Crockford, c) {
			t.Fatalf("code has non-Crockford char %q", c)
		}
	}
	if strings.ContainsAny(code, "ILOU") {
		t.Fatalf("code contains excluded Crockford letters: %s", code)
	}
	// deterministic
	again := ConfirmationCode("p_abc", k1.JWK, k2.JWK, "node-nonce", "server-nonce")
	if again != code {
		t.Fatal("confirmation code not deterministic")
	}
	// any tuple change changes the code
	if ConfirmationCode("p_abd", k1.JWK, k2.JWK, "node-nonce", "server-nonce") == code {
		t.Fatal("pairing_id not bound into code")
	}
	if FormatConfirmationCode(code) != code[:4]+"-"+code[4:] {
		t.Fatal("format mismatch")
	}
	if NormalizeConfirmationCode(code[:4]+"-"+code[4:]) != code {
		t.Fatal("normalize roundtrip failed")
	}
	if NormalizeConfirmationCode("il o") != "110" {
		t.Fatalf("Crockford normalization broken: %q", NormalizeConfirmationCode("il o"))
	}
}

func TestRequestSignatureRoundTripAndDual(t *testing.T) {
	a, _ := NewKey()
	b, _ := NewKey()
	rl := &RequestLike{
		Method:    "PUT",
		Authority: "hub.example.com",
		Path:      "/node/v0/keys",
		Query:     "x=1",
		Headers: map[string]string{
			"content-type":   "application/json",
			"content-digest": ContentDigest([]byte(`{"node_key":{}}`)),
			"node-protocol":  "0.2",
		},
	}
	comps := RequestComponents(rl, nil)
	now := time.Now()
	in1, sg1, raw1, err := SignComponents(a, "sig1", comps, now.Unix(), "")
	if err != nil {
		t.Fatal(err)
	}
	in2, sg2, _, err := SignComponents(b, "sig2", comps, now.Unix(), "")
	if err != nil {
		t.Fatal(err)
	}
	inputs := AppendHeaderEntry(in1, in2)
	sigs := AppendHeaderEntry(sg1, sg2)
	parsed, err := ParseSignatureHeaders([]string{inputs}, []string{sigs})
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 2 {
		t.Fatalf("want 2 sigs got %d", len(parsed))
	}
	for i, ps := range parsed {
		if !CheckFreshness(ps, now, time.Minute) {
			t.Fatalf("sig %d failed freshness", i)
		}
		key := a
		if ps.Label == "sig2" {
			key = b
		}
		pk, _ := key.JWK.PublicKey()
		if err := VerifySignature(comps, ps, pk); err != nil {
			t.Fatalf("sig %d: %v", i, err)
		}
	}
	if len(raw1) != 64 {
		t.Fatal("raw1 not 64 bytes")
	}
	// tamper: change a covered header value
	bad := append([]Component(nil), comps...)
	bad[1].Value = "evil.example.com"
	pk, _ := a.JWK.PublicKey()
	if err := VerifySignature(bad, parsed[0], pk); err == nil {
		t.Fatal("tampered authority accepted")
	}
	// wrong key
	pk2, _ := b.JWK.PublicKey()
	if err := VerifySignature(comps, parsed[0], pk2); err == nil {
		t.Fatal("wrong key accepted")
	}
	// replay of response nonce
	rc := NewReplayCache(200 * time.Second)
	if rc.SeenOrAdd("kid", "nonce1234567890ab", now) {
		t.Fatal("first nonce flagged as replay")
	}
	if !rc.SeenOrAdd("kid", "nonce1234567890ab", now.Add(time.Second)) {
		t.Fatal("replayed nonce not detected")
	}
	if rc.SeenOrAdd("kid", "nonce1234567890ab", now.Add(201*time.Second)) {
		t.Fatal("expired nonce still flagged")
	}
}

func TestResponseSignatureBindsRequest(t *testing.T) {
	reqKey, _ := NewKey()
	srvKey, _ := NewKey()
	rl := &RequestLike{Method: "GET", Authority: "127.0.0.1:8797", Path: "/node/v0/keys", Headers: map[string]string{"node-protocol": "0.2"}}
	reqComps := RequestComponents(rl, nil)
	_, _, reqRaw, _ := SignComponents(reqKey, "sig1", reqComps, time.Now().Unix(), "")

	headers := map[string]string{
		"content-type":   "application/json",
		"content-digest": ContentDigest([]byte(`{}`)),
		"node-protocol":  "0.2",
	}
	respComps := ResponseComponents(200, headers, reqRaw, "sig1")
	in, sg, _, err := SignComponents(srvKey, "sig1", respComps, time.Now().Unix(), "")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseSignatureHeaders([]string{in}, []string{sg})
	if err != nil {
		t.Fatal(err)
	}
	pk, _ := srvKey.JWK.PublicKey()
	if err := VerifySignature(respComps, parsed[0], pk); err != nil {
		t.Fatal(err)
	}
	// response built with a different request signature must not verify
	otherRaw := append([]byte(nil), reqRaw...)
	otherRaw[0] ^= 0xff
	bad := ResponseComponents(200, headers, otherRaw, "sig1")
	if err := VerifySignature(bad, parsed[0], pk); err == nil {
		t.Fatal("response signature not bound to request sig1")
	}
}

func TestHPKESealOpen(t *testing.T) {
	sk, _ := NewKey()
	pt := []byte("secret payload")
	aad := E2EEAADRequest("POST", "hub.example.com", "/node/v0/heartbeat", sk.KeyID, "n", `kid="x", type="application/json"`, "", "")
	ct, err := HPKESeal(&sk.Private.PublicKey, pt, aad)
	if err != nil {
		t.Fatal(err)
	}
	if len(ct) != len(pt)+E2EEOverhead {
		t.Fatalf("overhead mismatch: %d vs %d", len(ct), len(pt)+E2EEOverhead)
	}
	got, err := HPKEOpen(sk.Private, ct, aad)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, pt) {
		t.Fatal("plaintext mismatch")
	}
	if _, err := HPKEOpen(sk.Private, ct, []byte("other aad")); err == nil {
		t.Fatal("wrong AAD accepted")
	}
	if _, err := HPKEOpen(sk.Private, ct[:80], aad); err == nil {
		t.Fatal("short body accepted")
	}
	// a different recipient cannot open
	other, _ := NewKey()
	if _, err := HPKEOpen(other.Private, ct, aad); err == nil {
		t.Fatal("wrong recipient accepted")
	}
	// empty plaintext still has 81 bytes
	ct0, err := HPKESeal(&sk.Private.PublicKey, nil, aad)
	if err != nil || len(ct0) != 81 {
		t.Fatalf("empty plaintext overhead: %d %v", len(ct0), err)
	}
}

func TestErrorCatalogIntegrity(t *testing.T) {
	codes := AllCodes()
	if len(codes) != 55 {
		t.Fatalf("expected 55 error codes, got %d", len(codes))
	}
	seen := map[string]bool{}
	for _, c := range codes {
		if seen[c.Code] {
			t.Fatalf("duplicate code %s", c.Code)
		}
		seen[c.Code] = true
		if c.Name == "" || c.Scope == "" || c.HTTPStatus == 0 {
			t.Fatalf("incomplete catalog entry %+v", c)
		}
	}
	// no message/message_ja keys anywhere in the catalog JSON
	var raw struct {
		Errors []map[string]any `json:"errors"`
	}
	if err := json.Unmarshal(EmbeddedErrorsJSON(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, e := range raw.Errors {
		if _, ok := e["message"]; ok {
			t.Fatalf("catalog entry %v carries message", e["code"])
		}
		if _, ok := e["message_ja"]; ok {
			t.Fatalf("catalog entry %v carries message_ja", e["code"])
		}
	}
	env := Envelope(NewError("OPS706", "locked"))
	b, _ := json.Marshal(env)
	if strings.Contains(string(b), "message") {
		t.Fatalf("wire error envelope carries message: %s", b)
	}
	if !strings.Contains(string(b), `"code":"OPS706"`) || !strings.Contains(string(b), `"name":"SECURE_DESKTOP"`) {
		t.Fatalf("unexpected envelope %s", b)
	}
	if HTTPStatus("TRN105") != 426 || HTTPStatus("DAT604") != 410 || HTTPStatus("OPS709") != 501 {
		t.Fatal("http status lookup wrong")
	}
}

func TestPinnedKeyMatchesRelease(t *testing.T) {
	if got := PinnedKeyID(); got != ReleasePinnedKeyID {
		t.Fatalf("pinned key id %s != release %s", got, ReleasePinnedKeyID)
	}
	pub, err := parseEd25519PEM(PinnedPublicKeyPEM())
	if err != nil || len(pub) != ed25519.PublicKeySize {
		t.Fatalf("pinned PEM invalid: %v", err)
	}
	b, err := EmbeddedBundle()
	if err != nil {
		t.Fatal(err)
	}
	if b.ProtocolMajor != 0 || b.ProtocolMinor != 2 || b.SpecRelease != "v0.2.0" {
		t.Fatalf("embedded bundle version wrong: %+v", b)
	}
	if b.DefaultLimits.JSONMaxBytes == 0 || b.DefaultLimits.JSONMaxBytes != 1048576 {
		t.Fatalf("default limits not parsed: %+v", b.DefaultLimits)
	}
	sb := EmbeddedSignedBundle()
	if sb.KeyID != ReleasePinnedKeyID || !strings.HasPrefix(sb.SHA256, "sha256:") {
		t.Fatalf("embedded signed bundle wrong: %+v", sb)
	}
	if !strings.HasSuffix(sb.URL, "/releases/download/v0.2.0/protocol.json") {
		t.Fatalf("embedded signed bundle URL: %s", sb.URL)
	}
}

func TestVerifyDiscoveryBundle(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(pub)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	keyID := "sha256:" + SHA256Hex(pemBytes)

	// A protocol.json with protocol 0.2 and one disabled entry.
	bundleBytes := []byte(`{"protocol_major":0,"protocol_minor":2,"spec_release":"v0.2.0","disabled":[{"kind":"operation","target":"std.kvm.power"}],"security_advisories":[]}`)
	sig := ed25519.Sign(priv, bundleBytes)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/protocol.json":
			w.Write(bundleBytes)
		case "/protocol.json.sig":
			w.Write(sig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	disc := &Discovery{
		ProtocolVersions: []string{"0.2"},
		SignedBundle: &SignedBundle{
			URL:    srvURL + "/protocol.json",
			SigURL: srvURL + "/protocol.json.sig",
			SHA256: SHA256Ref(bundleBytes),
			KeyID:  keyID,
		},
	}
	b, err := VerifyDiscoveryBundle(disc, HTTPFetch(srv.Client()), pemBytes, keyID)
	if err != nil {
		t.Fatalf("valid bundle rejected: %v", err)
	}
	if len(b.Disabled) != 1 || !OperationDisabled(b.Disabled, "std.kvm.power") {
		t.Fatal("disabled[] not applied from verified bundle")
	}

	// key_id mismatch (unpinned key) must fail closed
	disc.SignedBundle.KeyID = "sha256:" + strings.Repeat("0", 64)
	if _, err := VerifyDiscoveryBundle(disc, HTTPFetch(srv.Client()), pemBytes, keyID); err == nil {
		t.Fatal("key_id mismatch accepted")
	}
	disc.SignedBundle.KeyID = keyID

	// sha mismatch fails
	disc.SignedBundle.SHA256 = "sha256:" + strings.Repeat("1", 64)
	if _, err := VerifyDiscoveryBundle(disc, HTTPFetch(srv.Client()), pemBytes, keyID); err == nil {
		t.Fatal("sha256 mismatch accepted")
	}
	disc.SignedBundle.SHA256 = SHA256Ref(bundleBytes)

	// tampered signature fails
	badSig := append([]byte(nil), sig...)
	badSig[0] ^= 1
	sig = badSig
	if _, err := VerifyDiscoveryBundle(disc, HTTPFetch(srv.Client()), pemBytes, keyID); err == nil {
		t.Fatal("tampered signature accepted")
	}
	sig = ed25519.Sign(priv, bundleBytes)

	// https required for non-loopback URLs
	if err := ValidateFetchURL("http://example.com/protocol.json"); err == nil {
		t.Fatal("plain http non-loopback accepted")
	}
	if err := ValidateFetchURL("http://127.0.0.1:8797/protocol.json"); err != nil {
		t.Fatalf("loopback http rejected: %v", err)
	}
	if err := ValidateFetchURL("https://github.com/x"); err != nil {
		t.Fatal(err)
	}
}

func TestEmbeddedOperations(t *testing.T) {
	ops := StdOperations()
	if len(ops) != 22 {
		t.Fatalf("expected 22 std operations, got %d", len(ops))
	}
	for _, name := range []string{"std.node.info", "std.shell.exec", "std.fs.read", "std.fs.write", "std.desktop.screenshot", "std.input.send", "std.input.send_screen", "std.clipboard.get", "std.desktop.elements", "std.desktop.monitors", "std.desktop.window"} {
		op, ok := StdOperation(name)
		if !ok {
			t.Fatalf("missing %s", name)
		}
		mo, ok := ManifestOperationFor(name)
		if !ok || mo["name"] != name {
			t.Fatalf("manifest operation for %s missing", name)
		}
		h := OperationHash(mo)
		if !strings.HasPrefix(h, "sha256:") || len(h) != 71 {
			t.Fatalf("operation hash broken for %s: %s", name, h)
		}
		_ = op
	}
	if IsValidPrefixedName("std.fs.read") != true || IsValidPrefixedName("x.a.b") != false || IsValidPrefixedName("x.a.b.c") != true || IsValidPrefixedName("Bad.Name") != false {
		t.Fatal("prefixed name validation wrong")
	}
}

func TestManifestHashCanonical(t *testing.T) {
	a := []byte(`{"operations":[{"name":"std.node.info","input_schema":{"type":"object"},"output_schema":{"type":"object"}},{"name":"std.fs.stat","input_schema":{"type":"object"},"output_schema":{"type":"object"}}],"features":{"std.input.overlay":true}}`)
	b := []byte(`{ "features": {"std.input.overlay": true}, "operations": [ {"output_schema":{"type":"object"},"input_schema":{"type":"object"},"name":"std.node.info"}, {"name":"std.fs.stat","input_schema":{"type":"object"},"output_schema":{"type":"object"}} ] }`)
	ha, err := ManifestHash(a)
	if err != nil {
		t.Fatal(err)
	}
	hb, err := ManifestHash(b)
	if err != nil {
		t.Fatal(err)
	}
	if ha != hb {
		t.Fatalf("canonical manifest hash differs: %s vs %s", ha, hb)
	}
}
