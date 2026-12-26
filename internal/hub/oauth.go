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

func validRedirect(s string) bool {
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
	var in struct {
		Name      string   `json:"client_name"`
		Redirects []string `json:"redirect_uris"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil || json.Unmarshal(raw, &in) != nil || len(in.Redirects) == 0 || len(in.Redirects) > 10 || len(in.Name) > 200 ||
		slices.ContainsFunc(in.Redirects, func(s string) bool { return !validRedirect(s) }) {
		h.oauthError(w, 400, "invalid_client_metadata")
		return
	}
	id := randString(16)
	list, _ := json.Marshal(in.Redirects)
	res, err := h.db.Exec(`INSERT INTO oauth_clients(id,name,redirect_uris,created_at) SELECT ?,?,?,?
		WHERE (SELECT count(*) FROM oauth_clients)<?`, id, in.Name, string(list), h.now().Unix(), h.setting("oauth_client_max"))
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
		len(q.Get("state")) > 512 {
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
	http.Redirect(w, r, h.WebClientURL+"/oauth?request_id="+id, http.StatusFound)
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

func (h *Hub) getOAuthRequest(r *http.Request, _ *session) (int, any, *apiError) {
	q, name, exp, e := h.oauthRequest(r.PathValue("id"))
	if e != nil {
		return 0, nil, e
	}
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
	var id string
	if h.db.QueryRow(`SELECT coalesce(principal_id,'') FROM oauth_clients WHERE id=?`, client).Scan(&id) == nil && id != "" {
		return id, nil
	}
	var exists int
	if h.db.QueryRow(`SELECT count(*) FROM oauth_clients WHERE id=?`, client).Scan(&exists) == nil && exists == 0 {
		var total int
		h.db.QueryRow(`SELECT count(*) FROM oauth_clients`).Scan(&total)
		if total >= int(h.setting("oauth_client_max")) {
			return "", errTooManyClients
		}
		list, _ := json.Marshal([]string{redirect})
		if _, err := h.db.Exec(`INSERT OR IGNORE INTO oauth_clients(id,name,redirect_uris,created_at) VALUES(?,?,?,?)`,
			client, displayName(name), string(list), h.now().Unix()); err != nil {
			return "", err
		}
	}
	id = randString(12)
	sum := sha256.Sum256([]byte(client))
	if _, err := h.db.Exec(`INSERT INTO principals(id,name,kind,created_at) VALUES(?,?,'ai',?)`,
		id, "oauth:"+displayName(name)+" "+hex.EncodeToString(sum[:4]), h.now().Unix()); err != nil {
		return "", err
	}
	_, err := h.db.Exec(`UPDATE oauth_clients SET principal_id=? WHERE id=?`, id, client)
	return id, err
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
	res, err := h.db.Exec(`UPDATE codes SET used_at=? WHERE id=? AND used_at IS NULL`, h.now().Unix(), id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, errNotFound
	}
	u, err := url.Parse(q.Redirect)
	if err != nil {
		return 0, nil, errInternal
	}
	v := u.Query()
	if in.Decision == "deny" {
		v.Set("error", "access_denied")
	} else {
		q.Principal, err = h.clientPrincipal(q.Client, name, q.Redirect)
		if errors.Is(err, errTooManyClients) {
			return 0, nil, fail(429, "too_many_clients", "OAuthクライアントの上限です")
		}
		if err != nil {
			return 0, nil, errInternal
		}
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
		if h.db.QueryRow(`SELECT t.id,t.principal_id,t.revoked_at IS NOT NULL FROM tokens t JOIN principals p ON p.id=t.principal_id
			WHERE t.hash=? AND t.type='oauth_refresh' AND t.client_id=? AND t.expires_at>? AND p.disabled=0`,
			hashToken(f.Get("refresh_token")), client, now).Scan(&id, &principal, &revoked) != nil {
			h.oauthError(w, 400, "invalid_grant")
			return
		}
		if revoked { // 使い終わった更新トークンの再利用は漏えいとみなし、全部止める
			h.db.Exec(`UPDATE tokens SET revoked_at=? WHERE client_id=? AND type IN('oauth_access','oauth_refresh') AND revoked_at IS NULL`, now, client)
			h.audit(principal, "oauth.reuse", client, false, "")
			h.oauthError(w, 400, "invalid_grant")
			return
		}
		h.db.Exec(`UPDATE tokens SET revoked_at=? WHERE id=?`, now, id)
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
		if o != "" && o == origin(h.WebClientURL) {
			head := w.Header()
			head.Set("Access-Control-Allow-Origin", o)
			head.Set("Vary", "Origin")
			head.Set("Access-Control-Expose-Headers", "ETag, Content-Range, Content-Disposition")
			if r.Method == http.MethodOptions {
				head.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE")
				head.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Challenge, X-Client-Signature, X-User-Signature, If-Match, Idempotency-Key, Range, X-Poll-Secret")
				head.Set("Access-Control-Max-Age", "600")
				w.WriteHeader(204)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
