package hub

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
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

// shortCode は英数字8文字のペアリングコードを作る。
// 読み間違えやすい I・O・0・1 を除いた32文字から crypto/rand で一様に選ぶ
// (256 は 32 の倍数なので剰余でも偏りはない)。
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

// normalizePairingCode は入力されたコードを英数字8文字に正規化して検証する。
func normalizePairingCode(raw string) (string, bool) {
	return NormalizePairingCode(raw)
}

// NormalizePairingCode は入力された英数字8文字コードを正規化する。
// 前後の空白、ハイフン (半角・全角・各種ダッシュ)、空白 (半角・全角)、
// 全角英数字・小文字を吸収し、大文字の英数字8文字にして返す。
func NormalizePairingCode(raw string) (string, bool) {
	var b strings.Builder
	for _, r := range raw {
		switch {
		case unicode.IsSpace(r),
			r == '-' || r == '\u2010' || r == '\u2011' || r == '\u2012' || r == '\u2013' || r == '\u2014' || r == '\u2212' || r == '\uFF0D' || r == '\u30FC':
			continue
		case r >= '０' && r <= '９': // 全角数字 U+FF10..U+FF19
			b.WriteRune('0' + (r - '０'))
		case r >= 'Ａ' && r <= 'Ｚ':
			b.WriteRune('A' + (r - 'Ａ'))
		case r >= 'ａ' && r <= 'ｚ':
			b.WriteRune('A' + (r - 'ａ'))
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - 'a' + 'A')
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		default:
			return "", false
		}
	}
	out := b.String()
	if len(out) != 8 {
		return "", false
	}
	return out, true
}

// FormatPairingCode は8文字の英数字コードを表示用の XXXX-XXXX 形式にする。
// すでにハイフン付きでも正規化してから整形する。8文字として読めないときはそのまま返す。
func FormatPairingCode(code string) string {
	if c, ok := NormalizePairingCode(code); ok {
		return c[:4] + "-" + c[4:]
	}
	return code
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
	id, rawCode, secret := randString(12), shortCode(), randString(32)
	data, _ := json.Marshal(pairing{Name: in.Name, Kind: in.Kind, Secret: hashToken(secret), Keys: in.clientKeys})
	if _, err := h.db.Exec(`INSERT INTO codes(id,type,hash,data,expires_at) VALUES(?,'pairing',?,?,?)`,
		id, hashToken(rawCode), string(data), h.now().Add(h.seconds("pairing_code_sec")).Unix()); err != nil {
		return 0, nil, errInternal
	}
	h.publishDomainEvent("pairing", id, "pending")
	h.publishBadges()
	// 表示は XXXX-XXXX。承認時の入力はハイフンなしでも正規化して受け付ける。
	return 201, map[string]any{"id": id, "code": FormatPairingCode(rawCode), "poll_secret": secret}, nil
}

// PairingError はペアリング承認ができなかった理由。HTTP 応答とローカル CLI の両方に使う。
type PairingError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

func (e *PairingError) Error() string { return e.Message }

// PairingApproval はペアリング承認の結果。
type PairingApproval struct {
	ID           string
	Name         string
	Kind         string // "device" | "client"
	PrincipalID  string // device は新しい端末主体ID、client は新しいクライアントID
	OwnerID      string // 紐づけた Owner (kind='admin') のID
	OwnerCreated bool   // 1台目として Owner を自動作成したか
}

func pairingFail(status int, code, msg, hint string) *PairingError {
	return &PairingError{Status: status, Code: code, Message: msg, Hint: hint}
}

// ApprovePairingCode は英数字8文字のペアリングコードを承認する共通ロジック。
// HTTP の POST /api/admin/pairing/approve と、ローカル CLI の `mcphub pair` の両方が使う。
// actorID は承認者の主体ID (管理者セッション、または CLI の場合は空)。
// kind='admin' がまだ居ないときは name="owner" の admin 主体を自動作成し、
// Owner 権限 (全権限の許可) を強制付与してから紐づける (1台目)。
func (h *Hub) ApprovePairingCode(rawCode, actorID string) (PairingApproval, *PairingError) {
	code, ok := normalizePairingCode(rawCode)
	if !ok {
		return PairingApproval{}, pairingFail(400, "PAIRING_INVALID_CODE", "ペアリングキーは8桁の英数字で入力してください", "ハイフンを除いた8桁の英数字を確認してください")
	}
	var id, data string
	var expiresAt int64
	var usedAt sql.NullInt64
	err := h.db.QueryRow(`SELECT id,data,expires_at,used_at FROM codes WHERE type='pairing' AND hash=?`,
		hashToken(code)).Scan(&id, &data, &expiresAt, &usedAt)
	if err == sql.ErrNoRows {
		return PairingApproval{}, pairingFail(404, "PAIRING_INVALID_CODE", "該当するペアリングキーが見つかりません", "端末に表示されている8桁キーを再確認してください")
	}
	if err != nil {
		return PairingApproval{}, pairingFail(500, "internal", "内部エラー", "")
	}
	var p pairing
	if json.Unmarshal([]byte(data), &p) != nil {
		return PairingApproval{}, pairingFail(500, "internal", "内部エラー", "")
	}
	if p.PrincipalID != "" || usedAt.Valid {
		return PairingApproval{}, pairingFail(409, "PAIRING_ALREADY_USED", "このペアリングキーはすでに使用されています", "新しいキーを発行してください")
	}
	now := h.now()
	if expiresAt <= now.Unix() {
		return PairingApproval{}, pairingFail(410, "PAIRING_EXPIRED", "このペアリングキーは有効期限切れです", "端末側で新しいキーを再発行してください")
	}

	// SetMaxOpenConns(1) なので、トランザクション中は tx だけを使う (h.db.* / h.setting は呼ばない)。
	tx, err := h.db.Begin()
	if err != nil {
		return PairingApproval{}, pairingFail(500, "internal", "内部エラー", "")
	}
	defer tx.Rollback()

	// 1台目 (kind='admin' が不在) の承認では name="owner" の admin 主体を自動作成し、
	// Owner 権限を強制付与する (D-2)。
	var ownerID string
	ownerCreated := false
	err = tx.QueryRow(`SELECT id FROM principals WHERE kind='admin' ORDER BY created_at, rowid LIMIT 1`).Scan(&ownerID)
	switch {
	case err == sql.ErrNoRows:
		ownerID = randString(12)
		ownerCreated = true
		if _, err := tx.Exec(`INSERT INTO principals(id,name,kind,created_at) VALUES(?,?,?,?)`,
			ownerID, "owner", "admin", now.Unix()); err != nil {
			return PairingApproval{}, pairingFail(409, "conflict", "owner を作成できませんでした（同名の主体が存在します）", "")
		}
		for _, perm := range permissions {
			if _, err := tx.Exec(`INSERT INTO grants(principal_id,permission,effect,device_id,path_prefix,expires_at) VALUES(?,?,'allow','','',NULL)`,
				ownerID, perm); err != nil {
				return PairingApproval{}, pairingFail(500, "internal", "内部エラー", "")
			}
		}
		if _, err := tx.Exec(`UPDATE principals SET grants_version=grants_version+1 WHERE id=?`, ownerID); err != nil {
			return PairingApproval{}, pairingFail(500, "internal", "内部エラー", "")
		}
	case err != nil:
		return PairingApproval{}, pairingFail(500, "internal", "内部エラー", "")
	}

	if p.Kind == "client" { // 持ち主のクライアントを追加する
		// 管理者セッションからの承認はその持ち主に、ローカル CLI (actorID が空) からの承認は Owner に紐づける。
		link := actorID
		if link == "" {
			link = ownerID
		}
		cid := randString(12)
		if _, err := tx.Exec(`INSERT INTO clients(id,principal_id,name,client_key,user_key,created_at) VALUES(?,?,?,?,?,?)`,
			cid, link, p.Name, p.Keys.ClientKey, p.Keys.UserKey, now.Unix()); err != nil {
			return PairingApproval{}, pairingFail(500, "internal", "内部エラー", "")
		}
		p.PrincipalID = cid
	} else {
		p.PrincipalID = randString(12)
		if _, err := tx.Exec(`INSERT INTO principals(id,name,kind,created_at) VALUES(?,?,?,?)`,
			p.PrincipalID, p.Name, p.Kind, now.Unix()); err != nil {
			return PairingApproval{}, pairingFail(409, "conflict", "同じ名前があります", "")
		}
	}
	updated, _ := json.Marshal(p)
	res, err := tx.Exec(`UPDATE codes SET data=? WHERE id=? AND data=? AND used_at IS NULL AND expires_at>?`, string(updated), id, data, now.Unix())
	if err != nil {
		return PairingApproval{}, pairingFail(500, "internal", "内部エラー", "")
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return PairingApproval{}, pairingFail(409, "PAIRING_ALREADY_USED", "このペアリングキーはすでに使用されています", "新しいキーを発行してください")
	}
	if p.Kind == "client" {
		// クライアントは承認で完了。承認待ち一覧・件数に残らないよう使用済みにする
		// (poll は used_at を見ず data.PrincipalID を返すので承認後のログインはそのままできる)。
		if _, err := tx.Exec(`UPDATE codes SET used_at=? WHERE id=? AND used_at IS NULL`, now.Unix(), id); err != nil {
			return PairingApproval{}, pairingFail(500, "internal", "内部エラー", "")
		}
	}
	if tx.Commit() != nil {
		return PairingApproval{}, pairingFail(500, "internal", "内部エラー", "")
	}

	approver := actorID
	if approver == "" {
		approver = ownerID
	}
	h.audit(approver, "pairing.approve", p.PrincipalID, true, p.Kind)
	h.publishDomainEvent("pairing", id, "approved")
	if p.Kind == "device" {
		h.publishDomainEvent("principal", p.PrincipalID, "created")
	}
	h.publishBadges()
	return PairingApproval{ID: id, Name: p.Name, Kind: p.Kind, PrincipalID: p.PrincipalID, OwnerID: ownerID, OwnerCreated: ownerCreated}, nil
}

// approvePairing は POST /api/admin/pairing/approve。実体は ApprovePairingCode。
func (h *Hub) approvePairing(r *http.Request, s *session) (int, any, *apiError) {
	var in struct{ Code string }
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if _, pe := h.ApprovePairingCode(in.Code, s.ID); pe != nil {
		return 0, nil, failEx(pe.Status, pe.Code, pe.Message, false, false, pe.Hint)
	}
	return 204, nil, nil
}

// bootstrapRemoved は廃止した POST /api/v1/auth/bootstrap の代わりに 410 Gone を返す。
func (h *Hub) bootstrapRemoved(_ *http.Request, _ *session) (int, any, *apiError) {
	return 0, nil, failEx(410, "bootstrap_removed",
		"ブートストラップは廃止されました。端末の『登録』で英数字 8 文字コードを発行し、サーバーで `mcphub pair <8文字>` または既存の WebUI / `hubctl approve <8文字>` で承認してください",
		false, false, "端末で POST /api/v1/pairing を実行して表示された XXXX-XXXX を入力してください")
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
