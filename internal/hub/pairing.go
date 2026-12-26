package hub

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"unicode"
)

type pairing struct {
	Name, Kind, PrincipalID string
	Secret                  []byte // poll_secret のSHA-256
	Keys                    clientKeys
}

func shortCode() string {
	const letters = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // 32文字
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = letters[b[i]%32]
	}
	return string(b)
}

func (h *Hub) startPairing(r *http.Request, _ *session) (int, any, *apiError) {
	body, e := readBody(r)
	if e != nil {
		return 0, nil, e
	}
	var in struct {
		Name, Kind string
		clientKeys
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if in.Name == "" || len(in.Name) > 64 || strings.IndexFunc(in.Name, unicode.IsControl) >= 0 ||
		(in.Kind != "device" && in.Kind != "client") || (in.Kind == "client" && !in.valid(r, body)) {
		return 0, nil, errBad
	}
	// 期限切れを寄付けてから、承認待ちの数を上限で抑える
	h.db.Exec(`DELETE FROM codes WHERE type='pairing' AND expires_at<=?`, h.now().Unix())
	var pending int
	if h.db.QueryRow(`SELECT count(*) FROM codes WHERE type='pairing' AND used_at IS NULL`).Scan(&pending) == nil &&
		pending >= int(h.setting("pairing_pending_max")) {
		return 0, nil, fail(429, "busy", "承認待ちの端末が多すぎます")
	}
	id, code, secret := randString(12), shortCode(), randString(32)
	data, _ := json.Marshal(pairing{Name: in.Name, Kind: in.Kind, Secret: hashToken(secret), Keys: in.clientKeys})
	if _, err := h.db.Exec(`INSERT INTO codes(id,type,hash,data,expires_at) VALUES(?,'pairing',?,?,?)`,
		id, hashToken(code), string(data), h.now().Add(h.seconds("pairing_code_sec")).Unix()); err != nil {
		return 0, nil, errInternal
	}
	return 201, map[string]any{"id": id, "code": code, "poll_secret": secret}, nil
}

// 同じ名前の主体があるときは拒否する(既存の人になりすませないように)。
func (h *Hub) approvePairing(r *http.Request, s *session) (int, any, *apiError) {
	var in struct{ Code string }
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	var id, data string
	if h.db.QueryRow(`SELECT id,data FROM codes WHERE type='pairing' AND hash=? AND expires_at>?`,
		hashToken(strings.ToUpper(in.Code)), h.now().Unix()).Scan(&id, &data) != nil {
		return 0, nil, errNotFound
	}
	var p pairing
	if json.Unmarshal([]byte(data), &p) != nil {
		return 0, nil, errInternal
	}
	if p.PrincipalID != "" {
		return 0, nil, fail(409, "conflict", "承認済みです")
	}
	if p.Kind == "client" { // 持ち主のクライアントを追加する
		id, err := h.addClient(s.ID, p.Name, p.Keys)
		if err != nil {
			return 0, nil, errInternal
		}
		p.PrincipalID = id
	} else {
		p.PrincipalID = randString(12)
		if _, err := h.db.Exec(`INSERT INTO principals(id,name,kind,created_at) VALUES(?,?,?,?)`,
			p.PrincipalID, p.Name, p.Kind, h.now().Unix()); err != nil {
			return 0, nil, fail(409, "conflict", "同じ名前があります")
		}
	}
	updated, _ := json.Marshal(p)
	res, err := h.db.Exec(`UPDATE codes SET data=? WHERE id=? AND data=?`, string(updated), id, data)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "pairing.approve", p.PrincipalID, true, p.Kind)
	return 204, nil, nil
}

// トークンは受け取りのときに作り、一度だけ返す。
func (h *Hub) pollPairing(r *http.Request, _ *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var data string
	var p pairing
	if h.db.QueryRow(`SELECT data FROM codes WHERE type='pairing' AND id=? AND expires_at>?`, id, h.now().Unix()).Scan(&data) != nil ||
		json.Unmarshal([]byte(data), &p) != nil ||
		subtle.ConstantTimeCompare(p.Secret, hashToken(r.Header.Get("X-Poll-Secret"))) != 1 {
		return 0, nil, errNotFound
	}
	if p.PrincipalID == "" {
		return 200, map[string]any{"status": "pending"}, nil
	}
	// クライアントには秘密を渡さない。このあと2本の鍵でログインする。
	if p.Kind == "client" {
		return 200, map[string]any{"status": "approved", "client_id": p.PrincipalID}, nil
	}
	res, err := h.db.Exec(`UPDATE codes SET used_at=? WHERE id=? AND used_at IS NULL`, h.now().Unix(), id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 200, map[string]any{"status": "used"}, nil
	}
	tok := randString(32)
	if _, err := h.db.Exec(`INSERT INTO tokens(id,principal_id,hash,type,created_at) VALUES(?,?,?,'device',?)`,
		randString(12), p.PrincipalID, hashToken(tok), h.now().Unix()); err != nil {
		return 0, nil, errInternal
	}
	return 200, map[string]any{"status": "approved", "token": tok}, nil
}
