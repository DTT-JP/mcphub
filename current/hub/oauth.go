// OAuth 2.1: 動的クライアント登録 + 認可コード(PKCE) + リフレッシュ
package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"time"
)

type authCode struct {
	ClientID, Redirect, Challenge string
	Exp                           time.Time
}

var codes = map[string]authCode{} // mu で保護

func oauthRoutes(m *http.ServeMux) {
	resource := func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"resource": baseURL + "/mcp", "authorization_servers": []string{baseURL}})
	}
	m.HandleFunc("GET /.well-known/oauth-protected-resource", resource)
	m.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", resource)
	m.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"issuer": baseURL, "authorization_endpoint": baseURL + "/authorize",
			"token_endpoint": baseURL + "/token", "registration_endpoint": baseURL + "/register",
			"response_types_supported":                       []string{"code"},
			"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":               []string{"S256"},
			"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_post", "client_secret_basic"},
			"authorization_response_iss_parameter_supported": true,
		})
	})
	m.HandleFunc("POST /register", register)
	m.HandleFunc("GET /authorize", authorize)
	m.HandleFunc("POST /authorize", authorize)
	m.HandleFunc("POST /token", token)
}

func oauthError(w http.ResponseWriter, code int, e string) {
	writeJSON(w, code, map[string]string{"error": e})
}

func register(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name   string   `json:"client_name"`
		URIs   []string `json:"redirect_uris"`
		Method string   `json:"token_endpoint_auth_method"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.URIs) == 0 || len(in.URIs) > 10 {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	for _, s := range in.URIs {
		u, err := url.Parse(s)
		local := err == nil && u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1")
		if err != nil || u.Fragment != "" || !(u.Scheme == "https" || local) {
			oauthError(w, 400, "invalid_redirect_uri")
			return
		}
	}
	if len([]rune(in.Name)) > 80 {
		in.Name = string([]rune(in.Name)[:80])
	}
	c := &Client{ID: random(), Name: in.Name, RedirectURIs: in.URIs, Created: time.Now()}
	if in.Method == "" {
		in.Method = "client_secret_basic"
	}
	out := map[string]any{"client_id": c.ID, "client_name": c.Name, "redirect_uris": c.RedirectURIs, "token_endpoint_auth_method": in.Method}
	if in.Method != "none" {
		secret := random()
		c.SecretHash = hash(secret)
		out["client_secret"], out["client_secret_expires_at"] = secret, 0
	}
	mu.Lock()
	defer mu.Unlock()
	if len(state.Clients) >= 200 { // 使われていない登録を掃除
		used := map[string]bool{}
		for _, g := range state.Grants {
			used[g.ClientID] = true
		}
		for id := range state.Clients {
			if !used[id] {
				delete(state.Clients, id)
			}
		}
	}
	state.Clients[c.ID] = c
	save()
	writeJSON(w, 201, out)
}

func authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mu.Lock()
	c := state.Clients[q.Get("client_id")]
	mu.Unlock()
	redirect := q.Get("redirect_uri")
	if c == nil || !slices.Contains(c.RedirectURIs, redirect) {
		http.Error(w, "不明なクライアントか redirect_uri です", 400)
		return
	}
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		http.Error(w, "PKCE(S256)付きの認可コードフローのみ対応です", 400)
		return
	}
	u, _ := url.Parse(redirect)
	msg := ""
	if r.Method == "POST" {
		if !sameOrigin(r) {
			http.Error(w, "forbidden", 403)
			return
		}
		if ok, why := checkPassword(r, r.PostFormValue("password")); ok {
			code := random()
			mu.Lock()
			codes[hash(code)] = authCode{c.ID, redirect, q.Get("code_challenge"), time.Now().Add(5 * time.Minute)}
			mu.Unlock()
			v := u.Query()
			v.Set("code", code)
			v.Set("iss", baseURL)
			if s := q.Get("state"); s != "" {
				v.Set("state", s)
			}
			u.RawQuery = v.Encode()
			addLog(LogEntry{Who: c.Name, IP: clientIP(r), Method: "oauth/authorize", Note: "許可 → " + u.Host})
			http.Redirect(w, r, u.String(), http.StatusSeeOther)
			return
		} else {
			msg = why
		}
	}
	render(w, "consent", map[string]any{"Name": c.Name, "Host": u.Host, "Msg": msg})
}

func token(w http.ResponseWriter, r *http.Request) {
	if r.ParseForm() != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	id, secret, basic := r.BasicAuth()
	if basic {
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
	} else {
		id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	mu.Lock()
	defer mu.Unlock()
	c := state.Clients[id]
	if c == nil || (c.SecretHash != "" && subtle.ConstantTimeCompare([]byte(hash(secret)), []byte(c.SecretHash)) != 1) {
		oauthError(w, 401, "invalid_client")
		return
	}
	var g *Grant
	switch r.PostFormValue("grant_type") {
	case "authorization_code":
		k := hash(r.PostFormValue("code"))
		a, ok := codes[k]
		delete(codes, k) // 一回きり
		sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		if !ok || time.Now().After(a.Exp) || a.ClientID != id || a.Redirect != r.PostFormValue("redirect_uri") ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != a.Challenge {
			oauthError(w, 400, "invalid_grant")
			return
		}
		g = &Grant{ID: random()[:12], Kind: "oauth", Name: c.Name, ClientID: id, Created: time.Now()}
		for gid, old := range state.Grants {
			oc := state.Clients[old.ClientID]
			if old.Kind == "oauth" && (old.ClientID == id || oc != nil && oc.Name == c.Name && slices.Equal(oc.RedirectURIs, c.RedirectURIs)) {
				delete(state.Grants, gid)
			}
		}
		state.Grants[g.ID] = g
	case "refresh_token":
		h := hash(r.PostFormValue("refresh_token"))
		for _, x := range state.Grants {
			if x.ClientID == id && x.RefreshHash == h && !x.Disabled && time.Now().Before(x.RefreshExp) {
				g = x
			}
		}
		if g == nil {
			oauthError(w, 400, "invalid_grant")
			return
		}
	default:
		oauthError(w, 400, "unsupported_grant_type")
		return
	}
	access, refresh := random(), random()
	g.AccessHash, g.AccessExp = hash(access), time.Now().Add(time.Hour)
	g.RefreshHash, g.RefreshExp = hash(refresh), time.Now().Add(30*24*time.Hour)
	save()
	writeJSON(w, 200, map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 3600, "refresh_token": refresh})
}
