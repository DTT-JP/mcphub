// OAuth Client ID Metadata Documents (CIMD, draft-ietf-oauth-client-id-metadata-document-00)。
// HTTPS の client_id URL からメタデータ JSON を取得して検証する。
// SSRF 対策:
//   - https のみ / ポートは 443 だけ / ユーザー情報・フラグメント・クエリ・ドット要素なし / パス必須
//   - 接続前に DNS を解決し、公開 IP 以外 (ループバック・プライベート・リンクローカル・
//     CGNAT・メタデータ 169.254.169.254・fc00::/7・fe80::/10・文書用など) を全部拒否
//   - 検証した IP にだけ接続する(DNS リバインディング対策)
//   - リダイレクトは最大 cimd_max_redirects 回、各回の URL を再検証
//   - プロキシ環境変数は使わない / 応答サイズと時間に上限
package hub

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type cimdDoc struct {
	ClientID                string          `json:"client_id"`
	ClientName              string          `json:"client_name"`
	RedirectURIs            []string        `json:"redirect_uris"`
	TokenEndpointAuthMethod string          `json:"token_endpoint_auth_method"`
	GrantTypes              []string        `json:"grant_types"`
	ResponseTypes           []string        `json:"response_types"`
	ClientSecret            json.RawMessage `json:"client_secret,omitempty"`
	ClientSecretExpiresAt   json.RawMessage `json:"client_secret_expires_at,omitempty"`
}

type cimdEntry struct {
	doc     cimdDoc
	expires time.Time
}

var cimdBlocked = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("224.0.0.0/4"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"), netip.MustParsePrefix("::1/128"), netip.MustParsePrefix("::ffff:0:0/96"),
	netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2001:10::/28"), netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("fc00::/7"), netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

// isPublicIP は「公開されたユニキャスト IP」だけを true にする。判定できないものは false。
func isPublicIP(a netip.Addr) bool {
	if !a.IsValid() {
		return false
	}
	a = a.Unmap()
	if !a.IsGlobalUnicast() {
		return false
	}
	for _, p := range cimdBlocked {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// validateCIMDURL は client_id として許す URL の形を厳密に確認する。
func validateCIMDURL(raw string) (*url.URL, error) {
	bad := errors.New("cimd: URLが不正です")
	if raw == "" || len(raw) > 2048 {
		return nil, bad
	}
	for _, r := range raw {
		if r <= 0x20 || r >= 0x7f {
			return nil, bad
		}
	}
	if strings.ContainsAny(raw, "?#\\") {
		return nil, bad
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Fragment != "" || u.Host == "" {
		return nil, bad
	}
	host := u.Hostname()
	if host == "" {
		return nil, bad
	}
	if u.Port() != "" && u.Port() != "443" {
		return nil, bad
	}
	if ip := net.ParseIP(host); ip == nil {
		// ドメイン名。ASCII のラベル文字だけを許す
		trimmed := strings.TrimSuffix(host, ".")
		if trimmed == "" || len(trimmed) > 253 {
			return nil, bad
		}
		for _, label := range strings.Split(trimmed, ".") {
			if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
				return nil, bad
			}
			for _, c := range label {
				if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
					return nil, bad
				}
			}
		}
	} else if strings.Contains(host, "%") {
		return nil, bad
	}
	if u.Path == "" || u.Path == "/" {
		return nil, bad
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return nil, bad
		}
	}
	for _, seg := range strings.Split(u.EscapedPath(), "/") {
		switch strings.ToLower(seg) {
		case "%2e", "%2e%2e", ".%2e", "%2e.":
			return nil, bad
		}
	}
	decoded, err := url.PathUnescape(u.EscapedPath())
	if err != nil {
		return nil, bad
	}
	for _, r := range decoded {
		if r <= 0x20 || r == 0x7f || r == '\\' {
			return nil, bad
		}
	}
	if strings.Contains(strings.ToLower(u.EscapedPath()), "%2f") {
		return nil, bad
	}
	return u, nil
}

// cimdClient は SSRF を防ぐトランスポートを持つ HTTP クライアントを返す。
func (h *Hub) cimdClient() *http.Client {
	timeout := h.seconds("cimd_timeout_sec")
	lookup := h.cimdTestLookup
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return net.DefaultResolver.LookupIPAddr(ctx, host)
		}
	}
	dialOverride := h.cimdTestDial
	tr := &http.Transport{
		Proxy:                 nil, // プロキシ環境変数を使って内部へ飛ばされないように
		DisableKeepAlives:     true,
		MaxIdleConns:          1,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: h.cimdTestRoots},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			dctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			ips, err := lookup(dctx, host)
			if err != nil || len(ips) == 0 {
				return nil, errors.New("cimd: 名前を解決できません")
			}
			for _, ip := range ips {
				a, ok := netip.AddrFromSlice(ip.IP)
				if !ok || !isPublicIP(a) {
					return nil, errors.New("cimd: 公開されていない宛先には接続しません")
				}
			}
			if dialOverride != nil {
				return dialOverride(ctx, network, addr)
			}
			var lastErr error
			for _, ip := range ips {
				d := net.Dialer{Timeout: timeout, KeepAlive: -1}
				c, err := d.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
				if err == nil {
					return c, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
	maxRedirects := int(h.setting("cimd_max_redirects"))
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return errors.New("cimd: リダイレクトが多すぎます")
			}
			if _, err := validateCIMDURL(req.URL.String()); err != nil {
				return err
			}
			return nil
		},
	}
}

// validateCIMDDoc はメタデータの中身を検証する。
func validateCIMDDoc(raw string, doc cimdDoc) error {
	bad := errors.New("cimd: メタデータが不正です")
	if doc.ClientID != raw { // RFC 3986 6.2.1 の単純比較で完全一致
		return bad
	}
	if doc.ClientName == "" || len(doc.ClientName) > 200 || !utf8.ValidString(doc.ClientName) ||
		strings.IndexFunc(doc.ClientName, unicode.IsControl) >= 0 {
		return bad
	}
	if len(doc.RedirectURIs) == 0 || len(doc.RedirectURIs) > 10 {
		return bad
	}
	for _, r := range doc.RedirectURIs {
		if !validRedirect(r) {
			return bad
		}
	}
	present := func(b json.RawMessage) bool {
		s := strings.TrimSpace(string(b))
		return s != "" && s != "null"
	}
	if present(doc.ClientSecret) || present(doc.ClientSecretExpiresAt) {
		return bad // 共有秘密は使わない
	}
	switch doc.TokenEndpointAuthMethod {
	case "", "none":
	default:
		return bad // private_key_jwt などは未対応
	}
	if len(doc.GrantTypes) > 0 {
		hasCode := false
		for _, g := range doc.GrantTypes {
			switch g {
			case "authorization_code":
				hasCode = true
			case "refresh_token":
			default:
				return bad
			}
		}
		if !hasCode {
			return bad
		}
	}
	if len(doc.ResponseTypes) > 0 {
		ok := false
		for _, t := range doc.ResponseTypes {
			if t == "code" {
				ok = true
			}
		}
		if !ok {
			return bad
		}
	}
	return nil
}

// parseCIMD は本文を読み、キャッシュの有効期間を返す(0は保存しない)。
func (h *Hub) parseCIMD(raw string, body []byte, cacheControl string) (cimdDoc, time.Duration, error) {
	var doc cimdDoc
	dec := json.NewDecoder(strings.NewReader(string(body)))
	if err := dec.Decode(&doc); err != nil {
		return doc, 0, errors.New("cimd: JSONが不正です")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return doc, 0, errors.New("cimd: JSONが不正です")
	}
	if err := validateCIMDDoc(raw, doc); err != nil {
		return doc, 0, err
	}
	ttl := h.seconds("cimd_cache_sec")
	cc := strings.ToLower(cacheControl)
	if strings.Contains(cc, "no-store") {
		ttl = 0
	} else if i := strings.Index(cc, "max-age="); i >= 0 {
		v := cc[i+len("max-age="):]
		if j := strings.IndexAny(v, ", "); j >= 0 {
			v = v[:j]
		}
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			ttl = time.Duration(n) * time.Second
		}
	}
	if max := h.seconds("cimd_cache_sec"); max > 0 && ttl > max {
		ttl = max
	}
	if ttl < 0 {
		ttl = 0
	}
	if ttl > 0 && ttl < 5*time.Second {
		ttl = 5 * time.Second
	}
	return doc, ttl, nil
}

// cimdDocFor は client_id URL のメタデータを取得・検証し、短時間キャッシュする。
func (h *Hub) cimdDocFor(ctx context.Context, raw string) (cimdDoc, error) {
	if _, err := validateCIMDURL(raw); err != nil {
		return cimdDoc{}, err
	}
	now := h.now()
	h.cimdMu.Lock()
	if e, ok := h.cimdCache[raw]; ok && now.Before(e.expires) {
		h.cimdMu.Unlock()
		return e.doc, nil
	}
	h.cimdMu.Unlock()
	if h.cimdTestFetch != nil {
		doc, err := h.cimdTestFetch(ctx, raw)
		if err != nil {
			return doc, err
		}
		if err := validateCIMDDoc(raw, doc); err != nil {
			return doc, err
		}
		h.cacheCIMD(raw, doc, h.seconds("cimd_cache_sec"))
		return doc, nil
	}
	h.cimdMu.Lock()
	if h.cimdSem == nil {
		h.cimdSem = make(chan struct{}, max(1, int(h.setting("cimd_max_concurrent"))))
	}
	sem := h.cimdSem
	h.cimdMu.Unlock()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return cimdDoc{}, errors.New("cimd: 混み合っています")
	}
	timeout := h.seconds("cimd_timeout_sec")
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return cimdDoc{}, err
	}
	req.Header.Set("Accept", "application/json, application/*+json")
	req.Header.Set("User-Agent", "mcphub-cimd/1")
	res, err := h.cimdClient().Do(req)
	if err != nil {
		return cimdDoc{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return cimdDoc{}, errors.New("cimd: 取得できません")
	}
	mt, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || !(mt == "application/json" || strings.HasSuffix(mt, "+json")) {
		return cimdDoc{}, errors.New("cimd: JSONの応答ではありません")
	}
	limit := h.setting("cimd_max_bytes")
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return cimdDoc{}, errors.New("cimd: 応答が大きすぎます")
	}
	doc, ttl, err := h.parseCIMD(raw, body, res.Header.Get("Cache-Control"))
	if err != nil {
		return cimdDoc{}, err // 不正な文書はキャッシュしない
	}
	if ttl > 0 {
		h.cacheCIMD(raw, doc, ttl)
	}
	return doc, nil
}

func (h *Hub) cacheCIMD(raw string, doc cimdDoc, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	h.cimdMu.Lock()
	defer h.cimdMu.Unlock()
	if len(h.cimdCache) >= 256 {
		now := h.now()
		for k, v := range h.cimdCache {
			if !now.Before(v.expires) {
				delete(h.cimdCache, k)
			}
		}
		if len(h.cimdCache) >= 256 {
			h.cimdCache = map[string]cimdEntry{}
		}
	}
	h.cimdCache[raw] = cimdEntry{doc: doc, expires: h.now().Add(ttl)}
}
