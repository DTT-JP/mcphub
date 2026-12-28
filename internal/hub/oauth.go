// 外部AI向けの OAuth 2.1(公開クライアント、PKCE S256 必須)。許可画面は外部のWebクライアント。
package hub

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

type oauthReq struct {
	Client, Redirect, Challenge, State, Principal, Name string
}

func (h *Hub) resourceURL() string { return h.PublicURL + "/mcp" }

func (h *Hub) oauthError(w http.ResponseWriter, status int, code string) {
	write(w, status, map[string]string{"error": code})
}

// limited は認証なしの入口の回数制限。
func (h *Hub) limited(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if h.allowRate(clientIP(r)) {
		return false
	}
	write(w, 429, fail(429, "rate_limited", "回数の上限を超えました"))
	return true
}

func (h *Hub) resourceMetadata(w http.ResponseWriter, _ *http.Request) {
	write(w, 200, map[string]any{"resource": h.resourceURL(), "authorization_servers": []string{h.PublicURL},
		"bearer_methods_supported": []string{"header"}})
}

func (h *Hub) serverMetadata(w http.ResponseWriter, _ *http.Request) {
	write(w, 200, map[string]any{
		"issuer": h.PublicURL, "authorization_endpoint": h.PublicURL + "/authorize",
		"token_endpoint": h.PublicURL + "/token", "registration_endpoint": h.PublicURL + "/register",
		"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"},
		"authorization_response_iss_parameter_supported": true,
		"client_id_metadata_document_supported":          true,
	})
}

func loopback(u *url.URL) bool {
	return u.Scheme == "http" && slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, u.Hostname())
}

// Google カスタムアプリ向けの 6 リダイレクト URI パターン
var googleRedirectRE = regexp.MustCompile(`^https://oauth-redirect(?:-sandbox|-test)?\.googleusercontent\.com/[ra]/[^\s#?]+$`)

func validRedirect(s string) bool {
	if strings.Contains(s, "..") {
		return false
	}
	if googleRedirectRE.MatchString(s) {
		return true
	}
	u, err := url.Parse(s)
	return err == nil && u.Host != "" && u.Fragment == "" && u.User == nil && (u.Scheme == "https" || loopback(u))
}

// sameRedirect は完全一致。ループバックだけはポート違いを許す(RFC 8252)。
func sameRedirect(registered, got string) bool {
	if registered == got {
		return true
	}
	a, err1 := url.Parse(registered)
	b, err2 := url.Parse(got)
	return err1 == nil && err2 == nil && loopback(a) && loopback(b) && a.Hostname() == b.Hostname() &&
		a.Path == b.Path && a.RawQuery == b.RawQuery && b.Fragment == "" && b.User == nil
}

func (h *Hub) register(w http.ResponseWriter, r *http.Request) {
	if h.limited(w, r) {
		return
	}
	if !h.allowDCRRate(clientIP(r)) {
		h.oauthError(w, 429, "too_many_requests")
		return
	}
	var in struct {
		Name      string   `json:"client_name"`
		Redirects []string `json:"redirect_uris"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil || json.Unmarshal(raw, &in) != nil || len(in.Redirects) == 0 || len(in.Redirects) > 20 || len(in.Name) > 200 ||
		slices.ContainsFunc(in.Redirects, func(s string) bool { return !validRedirect(s) }) {
		h.oauthError(w, 400, "invalid_client_metadata")
		return
	}
	id := randString(16)
	list, _ := json.Marshal(in.Redirects)
	res, err := h.db.Exec(`INSERT INTO oauth_clients(id,name,redirect_uris,created_at) SELECT ?,?,?,?
		WHERE (SELECT count(*) FROM oauth_clients)<?`, id, displayName(in.Name), string(list), h.now().Unix(), h.setting("oauth_client_max"))
	if err != nil {
		h.oauthError(w, 500, "server_error")
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		h.oauthError(w, 429, "too_many_clients")
		return
	}
	write(w, 201, map[string]any{"client_id": id, "client_name": in.Name, "redirect_uris": in.Redirects,
		"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}})
}

func (h *Hub) authorizeRequest(w http.ResponseWriter, r *http.Request) {
	if h.limited(w, r) {
		return
	}
	q := r.URL.Query()
	clientID, redir := q.Get("client_id"), q.Get("redirect_uri")
	var uris []string
	var name string
	if strings.Contains(clientID, "://") {
		// Client ID Metadata Documents: HTTPS URL からメタデータを取得して検証する
		doc, err := h.cimdDocFor(r.Context(), clientID)
		if err != nil {
			h.oauthError(w, 400, "invalid_client")
			return
		}
		uris, name = doc.RedirectURIs, doc.ClientName
		if !slices.Contains(uris, redir) { // CIMD は完全一致
			h.oauthError(w, 400, "invalid_client")
			return
		}
	} else {
		var list string
		if clientID == "" || len(clientID) > 128 ||
			h.db.QueryRow(`SELECT redirect_uris FROM oauth_clients WHERE id=?`, clientID).Scan(&list) != nil ||
			json.Unmarshal([]byte(list), &uris) != nil ||
			!slices.ContainsFunc(uris, func(s string) bool { return sameRedirect(s, redir) }) {
			h.oauthError(w, 400, "invalid_client") // 戻り先が確かでないので転送しない
			return
		}
		h.db.QueryRow(`SELECT coalesce(name,'') FROM oauth_clients WHERE id=?`, clientID).Scan(&name)
	}
	res := q.Get("resource")
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || !validPKCE(q.Get("code_challenge")) ||
		(res != "" && res != h.resourceURL() && res != h.PublicURL) || h.WebClientURL == "" ||
		len(q.Get("state")) > 4096 {
		h.oauthError(w, 400, "invalid_request")
		return
	}
	id := randString(16)
	data, _ := json.Marshal(oauthReq{Client: clientID, Redirect: redir,
		Challenge: q.Get("code_challenge"), State: q.Get("state"), Name: name})
	if _, err := h.db.Exec(`INSERT INTO codes(id,type,data,expires_at) VALUES(?,'oauth_request',?,?)`,
		id, string(data), h.now().Add(h.seconds("oauth_request_sec")).Unix()); err != nil {
		h.oauthError(w, 500, "server_error")
		return
	}
	h.publishBadges()
	base, err := url.Parse(h.WebClientURL)
	if err != nil || base.Host == "" || base.User != nil || (base.Scheme != "https" && !loopback(base)) {
		h.oauthError(w, 500, "server_error")
		return
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/oauth"
	qOut := base.Query()
	qOut.Set("request_id", id)
	base.RawQuery = qOut.Encode()
	base.Fragment = ""
	http.Redirect(w, r, base.String(), http.StatusFound)
}

// validPKCE は S256 の challenge (32バイトの base64url、43文字) を見る。
func validPKCE(s string) bool {
	if len(s) != 43 {
		return false
	}
	for _, c := range s {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (h *Hub) oauthRequest(id string) (q oauthReq, name string, exp int64, e *apiError) {
	var data string
	if h.db.QueryRow(`SELECT data,expires_at FROM codes WHERE type='oauth_request' AND id=? AND used_at IS NULL AND expires_at>?`,
		id, h.now().Unix()).Scan(&data, &exp) != nil || json.Unmarshal([]byte(data), &q) != nil {
		return q, "", 0, errNotFound
	}
	h.db.QueryRow(`SELECT coalesce(name,'') FROM oauth_clients WHERE id=?`, q.Client).Scan(&name)
	if name == "" {
		name = q.Name
	}
	return q, name, exp, nil
}

func (h *Hub) getOAuthRequest(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	q, name, exp, e := h.oauthRequest(id)
	if e != nil {
		h.audit(s.ID, "admin.oauth.request.read", id, false, "not_found")
		return 0, nil, e
	}
	h.audit(s.ID, "admin.oauth.request.read", id, true, "")
	return 200, map[string]any{"client_name": name, "client_id": q.Client, "redirect_uri": q.Redirect, "expires_at": rfc(exp)}, nil
}

var errTooManyClients = errors.New("too many clients")

// displayName は主体名に使えるよう制御文字を除き、長さを切り詰める。
func displayName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	r := []rune(s)
	if len(r) > 60 {
		r = r[:60]
	}
	return string(r)
}

// clientPrincipal は OAuth クライアントごとのAIを返す。権限は持ち主があとで付ける。
// CIMD のクライアントは初めて許可されたときに oauth_clients にも記録する。
func (h *Hub) clientPrincipal(client, name, redirect string) (string, error) {
	tx, err := h.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var id string
	if tx.QueryRow(`SELECT coalesce(principal_id,'') FROM oauth_clients WHERE id=?`, client).Scan(&id) == nil && id != "" {
		return id, nil
	}
	var exists int
	if tx.QueryRow(`SELECT count(*) FROM oauth_clients WHERE id=?`, client).Scan(&exists) == nil && exists == 0 {
		var total int
		tx.QueryRow(`SELECT count(*) FROM oauth_clients`).Scan(&total)
		if total >= int(h.settingQ(tx, "oauth_client_max")) {
			return "", errTooManyClients
		}
		list, _ := json.Marshal([]string{redirect})
		if _, err := tx.Exec(`INSERT OR IGNORE INTO oauth_clients(id,name,redirect_uris,created_at) VALUES(?,?,?,?)`,
			client, displayName(name), string(list), h.now().Unix()); err != nil {
			return "", err
		}
	}
	id = randString(12)
	sum := sha256.Sum256([]byte(client))
	if _, err := tx.Exec(`INSERT INTO principals(id,name,kind,created_at) VALUES(?,?,'ai',?)`,
		id, "oauth:"+displayName(name)+" "+hex.EncodeToString(sum[:4]), h.now().Unix()); err != nil {
		return "", err
	}
	res, err := tx.Exec(`UPDATE oauth_clients SET principal_id=? WHERE id=? AND (principal_id IS NULL OR principal_id='')`, id, client)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var existing string
		if err := tx.QueryRow(`SELECT coalesce(principal_id,'') FROM oauth_clients WHERE id=?`, client).Scan(&existing); err == nil && existing != "" {
			return existing, nil
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return id, nil
}

func (h *Hub) decideOAuth(r *http.Request, s *session) (int, any, *apiError) {
	var in struct{ Decision string }
	if e := decode(r, &in); e != nil || (in.Decision != "allow" && in.Decision != "deny") {
		return 0, nil, errBad
	}
	id := r.PathValue("id")
	q, name, _, e := h.oauthRequest(id)
	if e != nil {
		return 0, nil, e
	}
	u, err := url.Parse(q.Redirect)
	if err != nil {
		return 0, nil, errInternal
	}
	v := u.Query()
	if in.Decision == "allow" {
		q.Principal, err = h.clientPrincipal(q.Client, name, q.Redirect)
		if errors.Is(err, errTooManyClients) {
			return 0, nil, fail(429, "too_many_clients", "OAuthクライアントの上限です")
		}
		if err != nil {
			return 0, nil, errInternal
		}
	}
	res, err := h.db.Exec(`UPDATE codes SET used_at=? WHERE id=? AND used_at IS NULL`, h.now().Unix(), id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, errNotFound
	}
	if in.Decision == "deny" {
		v.Set("error", "access_denied")
	} else {
		code := randString(32)
		data, _ := json.Marshal(q)
		if _, err := h.db.Exec(`INSERT INTO codes(id,type,hash,data,expires_at) VALUES(?,'oauth_code',?,?,?)`,
			randString(12), hashToken(code), string(data), h.now().Add(h.seconds("oauth_code_sec")).Unix()); err != nil {
			return 0, nil, errInternal
		}
		v.Set("code", code)
	}
	if q.State != "" {
		v.Set("state", q.State)
	}
	v.Set("iss", h.PublicURL)
	u.RawQuery = v.Encode()
	h.audit(s.ID, "oauth."+in.Decision, q.Client, true, "")
	h.publishBadges()
	return 200, map[string]any{"redirect_uri": u.String(), "principal_id": q.Principal}, nil
}

func (h *Hub) token(w http.ResponseWriter, r *http.Request) {
	if h.limited(w, r) {
		return
	}
	w.Header().Set("Pragma", "no-cache")
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if r.ParseForm() != nil {
		h.oauthError(w, 400, "invalid_request")
		return
	}
	f, now := r.PostForm, h.now().Unix()
	client := f.Get("client_id")
	if client == "" || len(client) > 2048 {
		h.oauthError(w, 400, "invalid_client")
		return
	}
	if res := f.Get("resource"); res != "" && res != h.resourceURL() && res != h.PublicURL {
		h.oauthError(w, 400, "invalid_target")
		return
	}
	var principal string
	switch f.Get("grant_type") {
	case "authorization_code":
		var id, data string
		var q oauthReq
		sum := sha256.Sum256([]byte(f.Get("code_verifier")))
		if h.db.QueryRow(`SELECT id,data FROM codes WHERE type='oauth_code' AND hash=? AND used_at IS NULL AND expires_at>?`,
			hashToken(f.Get("code")), now).Scan(&id, &data) != nil || json.Unmarshal([]byte(data), &q) != nil ||
			q.Client != client || q.Redirect != f.Get("redirect_uri") ||
			subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(q.Challenge)) != 1 {
			h.oauthError(w, 400, "invalid_grant")
			return
		}
		res, err := h.db.Exec(`UPDATE codes SET used_at=? WHERE id=? AND used_at IS NULL`, now, id)
		if err != nil {
			h.oauthError(w, 500, "server_error")
			return
		}
		if n, _ := res.RowsAffected(); n != 1 {
			h.oauthError(w, 400, "invalid_grant")
			return
		}
		principal = q.Principal
	case "refresh_token":
		var id string
		var revoked bool
		refreshIn := f.Get("refresh_token")
		if h.db.QueryRow(`SELECT t.id,t.principal_id,t.revoked_at IS NOT NULL FROM tokens t JOIN principals p ON p.id=t.principal_id
			WHERE t.hash=? AND t.type='oauth_refresh' AND t.client_id=? AND t.expires_at>? AND p.disabled=0`,
			hashToken(refreshIn), client, now).Scan(&id, &principal, &revoked) != nil {
			h.oauthError(w, 400, "invalid_grant")
			return
		}
		if revoked {
			h.audit(principal, "oauth.reuse", client, false, "")
			h.oauthError(w, 400, "invalid_grant")
			return
		}
		// ローテーションせず、同じリフレッシュトークンの有効期限だけを延長する
		if _, err := h.db.Exec(`UPDATE tokens SET expires_at=? WHERE id=? AND revoked_at IS NULL`,
			now+h.setting("oauth_refresh_sec"), id); err != nil {
			h.oauthError(w, 500, "server_error")
			return
		}
		access := randString(32)
		if _, err := h.db.Exec(`INSERT INTO tokens(id,principal_id,hash,type,client_id,expires_at,created_at) VALUES(?,?,?,?,?,?,?)`,
			randString(12), principal, hashToken(access), "oauth_access", client, now+h.setting("oauth_access_sec"), now); err != nil {
			h.oauthError(w, 500, "server_error")
			return
		}
		write(w, 200, map[string]any{"access_token": access, "token_type": "Bearer", "refresh_token": refreshIn,
			"expires_in": h.setting("oauth_access_sec")})
		return
	default:
		h.oauthError(w, 400, "unsupported_grant_type")
		return
	}
	access, refresh := randString(32), randString(32)
	for _, t := range []struct{ tok, kind, ttl string }{{access, "oauth_access", "oauth_access_sec"}, {refresh, "oauth_refresh", "oauth_refresh_sec"}} {
		if _, err := h.db.Exec(`INSERT INTO tokens(id,principal_id,hash,type,client_id,expires_at,created_at) VALUES(?,?,?,?,?,?,?)`,
			randString(12), principal, hashToken(t.tok), t.kind, client, now+h.setting(t.ttl), now); err != nil {
			h.oauthError(w, 500, "server_error")
			return
		}
	}
	write(w, 200, map[string]any{"access_token": access, "token_type": "Bearer", "refresh_token": refresh,
		"expires_in": h.setting("oauth_access_sec")})
}

func origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

// cors は設定した Web クライアントのオリジンだけを許可する。
func (h *Hub) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o := r.Header.Get("Origin")
		if o != "" && strings.ToLower(o) == origin(h.WebClientURL) {
			head := w.Header()
			head.Set("Access-Control-Allow-Origin", o)
			head.Set("Vary", "Origin")
			head.Set("Access-Control-Expose-Headers", "ETag, Content-Range, Content-Disposition, X-Mcphub-Capture-Id, X-Mcphub-Width, X-Mcphub-Height, X-Mcphub-Rect-X, X-Mcphub-Rect-Y, X-Mcphub-Rect-Width, X-Mcphub-Rect-Height, X-Mcphub-Window-Title, X-Mcphub-App")
			if r.Method == http.MethodOptions {
				head.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE")
				head.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Challenge, X-Client-Signature, X-User-Signature, If-Match, Idempotency-Key, Range, X-Poll-Secret, Last-Event-ID, Cache-Control")
				head.Set("Access-Control-Max-Age", "600")
				w.WriteHeader(204)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// OAuth 承認は適合する Web クライアント(web_client_url)必須。
// Hub 内蔵の承認フォームは安全上の理由から提供せず、最低限の案内のみ返す。
func (h *Hub) oauthApprovePage(w http.ResponseWriter, r *http.Request) {
	if h.limited(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(403)
	_, _ = io.WriteString(w, `<!doctype html><html lang="ja"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>OAuth 承認 - MCP Hub</title><style>body{margin:0;padding:40px 20px;background:#FAFAFA;color:#1A1B1D;font-family:system-ui,-apple-system,sans-serif;line-height:1.6}main{max-width:460px;margin:0 auto;background:#F2F2F2;padding:24px}h1{margin:0 0 12px;font-size:17px;font-weight:600}p{margin:0;font-size:14px;color:#3F4247}</style></head><body><main><h1>Web クライアントでの承認が必要です</h1><p>安全のため、内蔵 HTML 承認フォームは無効化されています。管理者が hub.toml に適合する web_client_url を設定し、署名付き Web クライアントから承認してください。</p></main></body></html>`)
}
