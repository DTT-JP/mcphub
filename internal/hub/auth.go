// 持ち主の認証。クライアント鍵(正規のクライアント)と本人鍵(指紋・PINで使える)の
// 両方がそろわないと何もできない。Hubが持つのは公開鍵だけ。
package hub

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"math/big"
	"net/http"
	"strings"
)

type challenge struct {
	clientID string
	expires  int64
}

// RegisterChallenge は登録時(まだ client_id がない)の固定値。
const RegisterChallenge = "register"

// SignedMessage は署名対象。role は "client" か "user"。
func SignedMessage(role, challenge, method, uri string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(strings.Join([]string{"mcphub-v1", role, challenge, method, uri, hex.EncodeToString(sum[:])}, "\n"))
}

func parseKey(s string) *ecdsa.PublicKey {
	der, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil
	}
	k, err := x509.ParsePKIXPublicKey(der)
	if ec, ok := k.(*ecdsa.PublicKey); err == nil && ok && ec.Curve == elliptic.P256() {
		return ec
	}
	return nil
}

// verify はDER形式と、r||sの64バイト形式(WebCrypto)の両方を受け付ける。
func verify(key, sig string, msg []byte) bool {
	k := parseKey(key)
	b, err := base64.RawURLEncoding.DecodeString(sig)
	if k == nil || err != nil {
		return false
	}
	sum := sha256.Sum256(msg)
	if ecdsa.VerifyASN1(k, sum[:], b) {
		return true
	}
	return len(b) == 64 && ecdsa.Verify(k, sum[:], new(big.Int).SetBytes(b[:32]), new(big.Int).SetBytes(b[32:]))
}

func readBody(r *http.Request) ([]byte, *apiError) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, errBad
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}

func signatureOK(r *http.Request, role, key, challenge string, body []byte) bool {
	header := "X-Client-Signature"
	if role == "user" {
		header = "X-User-Signature"
	}
	return verify(key, r.Header.Get(header), SignedMessage(role, challenge, r.Method, r.URL.RequestURI(), body))
}

// proof はチャレンジを1回だけ消費して署名を確認する。
// 失敗の理由はクライアントには返さず (401 signature_required のまま)、サーバーのログにだけ出す。
func (h *Hub) proof(r *http.Request, clientID string, needUser bool) *apiError {
	bad := fail(401, "signature_required", "署名を確認できません")
	body, e := readBody(r)
	if e != nil {
		return e
	}
	c := r.Header.Get("X-Challenge")
	h.mu.Lock()
	got, ok := h.challenges[c]
	delete(h.challenges, c)
	h.mu.Unlock()
	switch {
	case !ok:
		logProofReject(r, clientID, "challenge_missing_or_expired")
		return bad
	case got.clientID != clientID:
		logProofReject(r, clientID, "challenge_client_mismatch")
		return bad
	case got.expires <= h.now().Unix():
		logProofReject(r, clientID, "challenge_expired")
		return bad
	}
	var clientKey, userKey string
	if h.db.QueryRow(`SELECT client_key,user_key FROM clients WHERE id=? AND revoked_at IS NULL`, clientID).
		Scan(&clientKey, &userKey) != nil {
		logProofReject(r, clientID, "client_not_found")
		return bad
	}
	if !signatureOK(r, "client", clientKey, c, body) {
		logProofReject(r, clientID, "client_sig_invalid")
		return bad
	}
	if needUser && !signatureOK(r, "user", userKey, c, body) {
		logProofReject(r, clientID, "user_sig_invalid")
		return bad
	}
	return nil
}

// logProofReject は署名確認に失敗した理由だけをサーバーログに1行で出す。
// チャレンジの値・署名・鍵は出さない。クライアントIDと対象のリクエストだけを添える。
func logProofReject(r *http.Request, clientID, reason string) {
	log.Printf("auth: signature rejected reason=%s client=%s %s %s", reason, clientID, r.Method, r.URL.Path)
}

// checkOwner: 全リクエストにクライアント署名が必要。
// 閲覧はロック解除中(reauth_valid_sec)のみ、変更は毎回本人鍵の署名が必要。
func (h *Hub) checkOwner(r *http.Request, s *session, level string) *apiError {
	needUser := level == "unlock" || (level != "logout" && r.Method != http.MethodGet)
	if e := h.proof(r, s.ClientID, needUser); e != nil {
		h.audit(s.ID, "auth.signature", r.Method+" "+r.URL.Path, false, s.ClientID)
		return e
	}
	if !needUser && level != "logout" && s.ReauthUntil <= h.now().Unix() {
		return fail(403, "reauth_required", "本人確認が必要です")
	}
	return nil
}

// newChallenge は単発使い捨てのチャレンジを発行する。
// v0.2.1: 任意で count (1..32) を受け付け、まとめて count 枚を返す (H1)。
// 各チャレンジは従来どおり独立・単発・同じ TTL。count 省略 (や 0) は 1 枚。
// 後方互換のため "challenge" に先頭の1枚を残し、"challenges" に全枚数を入れる。
func (h *Hub) newChallenge(r *http.Request, _ *session) (int, any, *apiError) {
	var in struct {
		ClientID string `json:"client_id"`
		Count    *int   `json:"count"`
	}
	body, e := readBody(r)
	if e != nil {
		return 0, nil, e
	}
	if len(bytes.TrimSpace(body)) > 0 {
		d := json.NewDecoder(bytes.NewReader(body))
		d.DisallowUnknownFields()
		if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF {
			return 0, nil, errBad
		}
	}
	var n int
	if h.db.QueryRow(`SELECT count(*) FROM clients WHERE id=? AND revoked_at IS NULL`, in.ClientID).Scan(&n) != nil || n != 1 {
		return 0, nil, errAuth
	}
	count := 1
	if in.Count != nil {
		if *in.Count < 0 || *in.Count > 32 {
			return 0, nil, failEx(400, "bad_request", "count は 1〜32 の整数で指定してください", false, false, "")
		}
		if *in.Count > 0 {
			count = *in.Count
		}
	}
	now := h.now().Unix()
	exp := now + h.setting("challenge_sec")
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, v := range h.challenges {
		if v.expires <= now {
			delete(h.challenges, k)
		}
	}
	if len(h.challenges)+count > 65536 {
		return 0, nil, fail(429, "rate_limited", "回数の上限を超えました")
	}
	list := make([]string, 0, count)
	for i := 0; i < count; i++ {
		c := randString(32)
		h.challenges[c] = challenge{in.ClientID, exp}
		list = append(list, c)
	}
	return 200, map[string]any{"challenge": list[0], "challenges": list}, nil
}

func (h *Hub) login(r *http.Request, _ *session) (int, any, *apiError) {
	body, e := readBody(r)
	if e != nil {
		return 0, nil, e
	}
	var in struct {
		ClientID string `json:"client_id"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if e := h.proof(r, in.ClientID, true); e != nil {
		h.audit("", "auth.login", "", false, "")
		return 0, nil, e
	}
	var owner string
	if h.db.QueryRow(`SELECT principal_id FROM clients WHERE id=?`, in.ClientID).Scan(&owner) != nil {
		return 0, nil, errInternal
	}
	tok, now := randString(32), h.now()
	tid := randString(12)
	nowUnix := now.Unix()
	exp := now.Add(h.seconds("admin_session_sec")).Unix()
	reauthUntil := now.Add(h.seconds("reauth_valid_sec")).Unix()
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE tokens SET revoked_at=? WHERE client_id=? AND type='session' AND revoked_at IS NULL`,
		nowUnix, in.ClientID); err != nil {
		return 0, nil, errInternal
	}
	if _, err := tx.Exec(`INSERT INTO tokens(id,principal_id,hash,type,client_id,reauth_until,expires_at,created_at)
		VALUES(?,?,?,'session',?,?,?,?)`, tid, owner, hashToken(tok), in.ClientID,
		reauthUntil, exp, nowUnix); err != nil {
		return 0, nil, errInternal
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, errInternal
	}
	h.audit(owner, "auth.login", in.ClientID, true, "")
	h.publishDomainEvent("session", tid, "login")
	return 200, map[string]any{"token": tok, "expires_at": rfc(exp)}, nil
}

func (h *Hub) logout(_ *http.Request, s *session) (int, any, *apiError) {
	if s.Type != "session" {
		return 0, nil, errForbid
	}
	if _, err := h.db.Exec(`UPDATE tokens SET revoked_at=? WHERE id=?`, h.now().Unix(), s.TokenID); err != nil {
		return 0, nil, errInternal
	}
	h.publishDomainEvent("session", s.TokenID, "logout")
	return 204, nil, nil
}

func (h *Hub) reauth(_ *http.Request, s *session) (int, any, *apiError) {
	if s.Type != "session" {
		return 0, nil, errForbid
	}
	until := h.now().Add(h.seconds("reauth_valid_sec")).Unix()
	if _, err := h.db.Exec(`UPDATE tokens SET reauth_until=? WHERE id=?`, until, s.TokenID); err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "auth.reauth", s.ClientID, true, "")
	return 200, map[string]any{"valid_until": rfc(until)}, nil
}

type clientKeys struct {
	ClientKey string `json:"client_key,omitempty"`
	UserKey   string `json:"user_key,omitempty"`
}

// valid は2本の鍵が別々で、両方の秘密鍵を持っていることを確認する。
func (k clientKeys) valid(r *http.Request, body []byte) bool {
	return k.ClientKey != k.UserKey &&
		signatureOK(r, "client", k.ClientKey, RegisterChallenge, body) &&
		signatureOK(r, "user", k.UserKey, RegisterChallenge, body)
}

func (h *Hub) addClient(owner, name string, k clientKeys) (string, error) {
	id := randString(12)
	_, err := h.db.Exec(`INSERT INTO clients(id,principal_id,name,client_key,user_key,created_at) VALUES(?,?,?,?,?,?)`,
		id, owner, name, k.ClientKey, k.UserKey, h.now().Unix())
	return id, err
}

// bootstrap は最初のクライアントを登録する。コードはサーバー上でしか出せない。
func (h *Hub) bootstrap(r *http.Request, _ *session) (int, any, *apiError) {
	body, e := readBody(r)
	if e != nil {
		return 0, nil, e
	}
	var in struct {
		Code, Name string
		clientKeys
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if in.Name == "" || !in.valid(r, body) {
		return 0, nil, errBad
	}
	// 条件付きUPDATEなので、同時に来ても成功は1件
	res, err := h.db.Exec(`UPDATE codes SET used_at=? WHERE type='bootstrap' AND hash=? AND used_at IS NULL
		AND expires_at>? AND NOT EXISTS(SELECT 1 FROM clients WHERE revoked_at IS NULL)`,
		h.now().Unix(), hashToken(in.Code), h.now().Unix())
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		h.audit("", "auth.bootstrap", "", false, "")
		return 0, nil, errForbid
	}
	var owner string
	if h.db.QueryRow(`SELECT id FROM principals WHERE kind='admin'`).Scan(&owner) != nil {
		owner = randString(12)
		if _, err := h.db.Exec(`INSERT INTO principals(id,name,kind,created_at) VALUES(?,'owner','admin',?)`,
			owner, h.now().Unix()); err != nil {
			return 0, nil, errInternal
		}
	}
	// 新規作成した Owner にもグローバル allow グラントを強制初期付与する (#20)
	if err := h.ensureAdminGrants(); err != nil {
		return 0, nil, errInternal
	}
	id, err := h.addClient(owner, in.Name, in.clientKeys)
	if err != nil {
		return 0, nil, errInternal
	}
	h.audit(owner, "auth.bootstrap", id, true, "")
	return 201, map[string]any{"client_id": id}, nil
}

func (h *Hub) listClients(_ *http.Request, s *session) (int, any, *apiError) {
	rows, err := h.db.Query(`SELECT id,name,created_at FROM clients WHERE revoked_at IS NULL ORDER BY rowid`)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name string
		var at int64
		if rows.Scan(&id, &name, &at) != nil {
			return 0, nil, errInternal
		}
		items = append(items, map[string]any{"id": id, "name": name, "created_at": rfc(at)})
	}
	rows.Close()
	h.audit(s.ID, "admin.clients.list", "", true, "")
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) revokeClient(r *http.Request, s *session) (int, any, *apiError) {
	id, now := r.PathValue("id"), h.now().Unix()
	res, err := h.db.Exec(`UPDATE clients SET revoked_at=? WHERE id=? AND revoked_at IS NULL
		AND (SELECT count(*) FROM clients WHERE revoked_at IS NULL)>1`, now, id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, fail(409, "conflict", "存在しないか、最後の1台です")
	}
	if _, err := h.db.Exec(`UPDATE tokens SET revoked_at=? WHERE client_id=? AND type='session' AND revoked_at IS NULL`, now, id); err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "client.revoke", id, true, "")
	h.publishDomainEvent("session", id, "revoked")
	return 204, nil, nil
}
