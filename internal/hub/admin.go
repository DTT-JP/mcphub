package hub

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type versioned struct {
	version int64
	body    any
}

func etag(v int64) string { return `"` + strconv.FormatInt(v, 10) + `"` }

func (h *Hub) principals(where string) ([]Principal, error) {
	rows, err := h.db.Query(`SELECT id,name,kind,disabled FROM principals ` + where + ` ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Principal{}
	for rows.Next() {
		var p Principal
		if err := rows.Scan(&p.ID, &p.Name, &p.Kind, &p.Disabled); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (h *Hub) listPrincipals(_ *http.Request, s *session) (int, any, *apiError) {
	items, err := h.principals("")
	if err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "admin.principals.list", "", true, "")
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) addPrincipal(r *http.Request, s *session) (int, any, *apiError) {
	var in struct{ Name, Kind string }
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if in.Name == "" || len(in.Name) > 100 || strings.IndexFunc(in.Name, unicode.IsControl) >= 0 ||
		(in.Kind != "ai" && in.Kind != "device") {
		return 0, nil, errBad
	}
	id := randString(12)
	var boardID any
	if in.Kind != "device" {
		boardID = randString(24)
	}
	if _, err := h.db.Exec(`INSERT INTO principals(id,name,kind,created_at,board_id) VALUES(?,?,?,?,?)`,
		id, in.Name, in.Kind, h.now().Unix(), boardID); err != nil {
		return 0, nil, fail(409, "conflict", "同じ名前があります")
	}
	h.audit(s.ID, "principal.create", id, true, in.Kind)
	return 201, Principal{ID: id, Name: in.Name, Kind: in.Kind}, nil
}

// setDisabled は主体の無効化と名前を更新する。持ち主の無効化は不可。
func (h *Hub) setDisabled(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		Disabled *bool   `json:"disabled"`
		Name     *string `json:"name"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if in.Disabled == nil && in.Name == nil {
		return 0, nil, errBad
	}
	id := r.PathValue("id")
	var kind string
	if err := h.db.QueryRow(`SELECT kind FROM principals WHERE id=?`, id).Scan(&kind); err != nil {
		return 0, nil, errNotFound
	}
	if in.Disabled != nil {
		if kind == "admin" {
			return 0, nil, fail(403, "forbidden", "管理者は無効化できません")
		}
		if _, err := h.db.Exec(`UPDATE principals SET disabled=? WHERE id=?`, *in.Disabled, id); err != nil {
			return 0, nil, errInternal
		}
		h.audit(s.ID, "principal.disable", id, true, strconv.FormatBool(*in.Disabled))
	}
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if name == "" || len(name) > 100 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return 0, nil, errBad
		}
		if _, err := h.db.Exec(`UPDATE principals SET name=? WHERE id=?`, name, id); err != nil {
			return 0, nil, fail(409, "conflict", "同じ名前があります")
		}
		h.audit(s.ID, "principal.rename", id, true, "")
	}
	return 204, nil, nil
}

// setPrincipalNotify は主体のメール通知設定だけを更新する。
func (h *Hub) setPrincipalNotify(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		NotifyEmail   *string `json:"notify_email"`
		NotifyEnabled *bool   `json:"notify_enabled"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if in.NotifyEmail == nil && in.NotifyEnabled == nil {
		return 0, nil, errBad
	}
	id := r.PathValue("id")
	var kind string
	if err := h.db.QueryRow(`SELECT kind FROM principals WHERE id=?`, id).Scan(&kind); err != nil {
		return 0, nil, errNotFound
	}
	if in.NotifyEmail != nil {
		em := strings.TrimSpace(*in.NotifyEmail)
		if len(em) > 254 || strings.ContainsAny(em, "\r\n") || (em != "" && !strings.Contains(em, "@")) {
			return 0, nil, errBad
		}
		if _, err := h.db.Exec(`UPDATE principals SET notify_email=? WHERE id=?`, em, id); err != nil {
			return 0, nil, errInternal
		}
		h.audit(s.ID, "principal.notify_email", id, true, "")
	}
	if in.NotifyEnabled != nil {
		if _, err := h.db.Exec(`UPDATE principals SET notify_enabled=? WHERE id=?`, *in.NotifyEnabled, id); err != nil {
			return 0, nil, errInternal
		}
		h.audit(s.ID, "principal.notify_enabled", id, true, strconv.FormatBool(*in.NotifyEnabled))
	}
	return 204, nil, nil
}

// setPrincipalWake は主体の起き方(wake_policy / wake_detail)だけを更新する。
func (h *Hub) setPrincipalWake(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		WakePolicy *string `json:"wake_policy"`
		WakeDetail *string `json:"wake_detail"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if in.WakePolicy == nil && in.WakeDetail == nil {
		return 0, nil, errBad
	}
	id := r.PathValue("id")
	var kind string
	if err := h.db.QueryRow(`SELECT kind FROM principals WHERE id=?`, id).Scan(&kind); err != nil {
		return 0, nil, errNotFound
	}
	if in.WakePolicy != nil {
		wp := strings.TrimSpace(*in.WakePolicy)
		if len(wp) > 64 || strings.IndexFunc(wp, unicode.IsControl) >= 0 {
			return 0, nil, errBad
		}
		if _, err := h.db.Exec(`UPDATE principals SET wake_policy=? WHERE id=?`, wp, id); err != nil {
			return 0, nil, errInternal
		}
		h.audit(s.ID, "principal.wake_policy", id, true, wp)
	}
	if in.WakeDetail != nil {
		wd := strings.TrimSpace(*in.WakeDetail)
		if len(wd) > 256 || strings.IndexFunc(wd, unicode.IsControl) >= 0 {
			return 0, nil, errBad
		}
		if _, err := h.db.Exec(`UPDATE principals SET wake_detail=? WHERE id=?`, wd, id); err != nil {
			return 0, nil, errInternal
		}
		h.audit(s.ID, "principal.wake_detail", id, true, "")
	}
	return 204, nil, nil
}

// deletePrincipal は主体(端末・AI)をDBから完全に削除する(端末の抹消)。
// トークン・権限・表札・クライアント・その主体宛ての停止と承認待ちも片付ける。
// 履歴(監査・メール・呼び出し・ジョブ)は残す。管理者(持ち主)は締め出しを防ぐため消せない。
func (h *Hub) deletePrincipal(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var name, kind string
	err := h.db.QueryRow(`SELECT name,kind FROM principals WHERE id=?`, id).Scan(&name, &kind)
	if err == sql.ErrNoRows {
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	if kind == "admin" {
		return 0, nil, fail(403, "forbidden", "管理者は削除できません")
	}
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	now := h.now().Unix()
	// 外部キーで principals を指す表(トークン・クライアント・権限・表札)を先に消す。
	// 履歴の表(監査・メール・呼び出し・ジョブ・承認)は残し、参照だけ閉じる。
	for _, q := range []string{
		`DELETE FROM tokens WHERE principal_id=?`,
		`DELETE FROM grants WHERE principal_id=?`,
		`DELETE FROM signs WHERE device_id=?`,
		`DELETE FROM clients WHERE principal_id=?`,
		`DELETE FROM stops WHERE scope IN ('principal','device') AND target=?`,
		`DELETE FROM idempotency WHERE principal_id=?`,
		`UPDATE oauth_clients SET principal_id=NULL WHERE principal_id=?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return 0, nil, errInternal
		}
	}
	// この主体が待っている承認とジョブを閉じる(消えた依頼者を待ち続けない)。
	if _, err := tx.Exec(`UPDATE approvals SET state='denied' WHERE state='pending' AND (requester_id=? OR device_id=?)`, id, id); err != nil {
		return 0, nil, errInternal
	}
	if _, err := tx.Exec(`UPDATE jobs SET state='cancelled',updated_at=? WHERE state IN('queued','running','awaiting_approval') AND (requester_id=? OR device_id=?)`, now, id, id); err != nil {
		return 0, nil, errInternal
	}
	// 承認済みで受け取り前のペアリング記録も消す(この主体を指すものだけで、クライアントの分は残す)。
	if err := dropPairingCodes(tx, id); err != nil {
		return 0, nil, errInternal
	}
	res, err := tx.Exec(`DELETE FROM principals WHERE id=? AND kind<>'admin'`, id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, errNotFound
	}
	if tx.Commit() != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "principal.delete", id, true, kind+" "+name)
	return 204, nil, nil
}

// dropPairingCodes は data の中の主体IDが id を指すペアリング記録(codes.type='pairing')を消す。
func dropPairingCodes(tx *sql.Tx, id string) error {
	rows, err := tx.Query(`SELECT id,data FROM codes WHERE type='pairing'`)
	if err != nil {
		return err
	}
	var drop []string
	for rows.Next() {
		var cid, data string
		if err := rows.Scan(&cid, &data); err != nil {
			rows.Close()
			return err
		}
		var p pairing
		if json.Unmarshal([]byte(data), &p) == nil && p.PrincipalID == id {
			drop = append(drop, cid)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, cid := range drop {
		if _, err := tx.Exec(`DELETE FROM codes WHERE id=?`, cid); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hub) issueToken(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		Label   string
		Expires *int64 `json:"expires_in_sec"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	id := r.PathValue("id")
	var kind string
	if h.db.QueryRow(`SELECT kind FROM principals WHERE id=?`, id).Scan(&kind) != nil {
		return 0, nil, errNotFound
	}
	if kind != "ai" && kind != "device" {
		return 0, nil, errBad
	}
	var exp any
	ttl := int64(0)
	if kind == "ai" {
		ttl = h.setting("ai_token_max_sec")
		if in.Expires != nil && *in.Expires > ttl {
			return 0, nil, errBad
		}
	}
	if in.Expires != nil {
		if *in.Expires <= 0 || *in.Expires > h.defs["ai_token_max_sec"].Max {
			return 0, nil, errBad
		}
		ttl = *in.Expires
	}
	if ttl > 0 {
		exp = h.now().Add(time.Duration(ttl) * time.Second).Unix()
	}
	tok, tid := randString(32), randString(12)
	if _, err := h.db.Exec(`INSERT INTO tokens(id,principal_id,hash,type,label,expires_at,created_at) VALUES(?,?,?,?,?,?,?)`,
		tid, id, hashToken(tok), kind, in.Label, exp, h.now().Unix()); err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "token.create", tid, true, "")
	return 201, map[string]any{"id": tid, "token": tok}, nil
}

func (h *Hub) revokeToken(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	res, err := h.db.Exec(`UPDATE tokens SET revoked_at=? WHERE id=? AND revoked_at IS NULL`, h.now().Unix(), id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, nil, errNotFound
	}
	h.audit(s.ID, "token.revoke", id, true, "")
	return 204, nil, nil
}

// ---- 権限 ----

type Grant struct {
	Permission string `json:"permission"`
	Effect     string `json:"effect"`
	DeviceID   string `json:"device_id,omitempty"`
	PathPrefix string `json:"path_prefix,omitempty"`
	ExpiresAt  string `json:"expires_at,omitempty"`
}

func (h *Hub) grantsVersion(id string) (v int64, e *apiError) {
	if h.db.QueryRow(`SELECT grants_version FROM principals WHERE id=?`, id).Scan(&v) != nil {
		return 0, errNotFound
	}
	return v, nil
}

func (h *Hub) getGrants(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	v, e := h.grantsVersion(id)
	if e != nil {
		return 0, nil, e
	}
	rows, err := h.db.Query(`SELECT permission,effect,device_id,path_prefix,expires_at FROM grants WHERE principal_id=? ORDER BY id`, id)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	out := []Grant{}
	for rows.Next() {
		var g Grant
		var dev, prefix sql.NullString
		var exp sql.NullInt64
		if rows.Scan(&g.Permission, &g.Effect, &dev, &prefix, &exp) != nil {
			return 0, nil, errInternal
		}
		g.DeviceID, g.PathPrefix = dev.String, prefix.String
		if exp.Valid {
			g.ExpiresAt = rfc(exp.Int64)
		}
		out = append(out, g)
	}
	return 200, versioned{v, out}, nil
}

func (h *Hub) putGrants(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	v, e := h.grantsVersion(id)
	if e != nil {
		return 0, nil, e
	}
	switch r.Header.Get("If-Match") {
	case "":
		return 0, nil, fail(428, "precondition_required", "If-Matchが必要です")
	case etag(v):
	default:
		return 0, nil, fail(412, "precondition_failed", "他で更新されています")
	}
	var list []Grant
	if e := decode(r, &list); e != nil || list == nil {
		return 0, nil, errBad
	}
	exps := make([]any, len(list))
	for i, g := range list {
		if !slices.Contains(permissions, g.Permission) || !slices.Contains([]string{"allow", "deny", "approve"}, g.Effect) {
			return 0, nil, errBad
		}
		if g.PathPrefix != "" {
			if _, ok := cleanPath(g.PathPrefix); !ok {
				return 0, nil, errBad
			}
		}
		if g.DeviceID != "" {
			var kind string
			if h.db.QueryRow(`SELECT kind FROM principals WHERE id=?`, g.DeviceID).Scan(&kind) != nil || kind != "device" {
				return 0, nil, errBad
			}
		}
		if g.ExpiresAt != "" {
			t, err := time.Parse(time.RFC3339, g.ExpiresAt)
			if err != nil {
				return 0, nil, errBad
			}
			exps[i] = t.Unix()
		}
	}
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE principals SET grants_version=grants_version+1 WHERE id=? AND grants_version=?`, id, v)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, fail(412, "precondition_failed", "他で更新されています")
	}
	if _, err := tx.Exec(`DELETE FROM grants WHERE principal_id=?`, id); err != nil {
		return 0, nil, errInternal
	}
	for i, g := range list {
		if _, err := tx.Exec(`INSERT INTO grants(principal_id,permission,effect,device_id,path_prefix,expires_at) VALUES(?,?,?,?,?,?)`,
			id, g.Permission, g.Effect, g.DeviceID, g.PathPrefix, exps[i]); err != nil {
			return 0, nil, errInternal
		}
	}
	if tx.Commit() != nil {
		return 0, nil, errInternal
	}
	detail, _ := json.Marshal(list)
	h.audit(s.ID, "grants.replace", id, true, string(detail))
	return 200, versioned{v + 1, list}, nil
}

// ---- 緊急停止 ----

type Stop struct {
	ID     string `json:"id"`
	Scope  string `json:"scope"`
	Target string `json:"target,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func (h *Hub) listStops(_ *http.Request, s *session) (int, any, *apiError) {
	rows, err := h.db.Query(`SELECT id,scope,coalesce(target,''),coalesce(reason,'') FROM stops ORDER BY rowid`)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	out := []Stop{}
	for rows.Next() {
		var x Stop
		if rows.Scan(&x.ID, &x.Scope, &x.Target, &x.Reason) != nil {
			return 0, nil, errInternal
		}
		out = append(out, x)
	}
	return 200, map[string]any{"items": out}, nil
}

func (h *Hub) addStop(r *http.Request, s *session) (int, any, *apiError) {
	var in Stop
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	var n int
	ok := false
	switch in.Scope {
	case "all":
		ok = in.Target == ""
	case "principal", "device":
		h.db.QueryRow(`SELECT count(*) FROM principals WHERE id=? AND (?='principal' OR kind='device')`,
			in.Target, in.Scope).Scan(&n)
		ok = n == 1
	case "permission":
		ok = slices.Contains(permissions, in.Target)
	}
	if !ok {
		return 0, nil, errBad
	}
	in.ID = randString(12)
	if _, err := h.db.Exec(`INSERT INTO stops(id,scope,target,reason,created_at) VALUES(?,?,?,?,?)`,
		in.ID, in.Scope, in.Target, in.Reason, h.now().Unix()); err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "stop.create", in.ID, true, in.Scope+" "+in.Target)
	return 201, in, nil
}

func (h *Hub) deleteStop(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	res, err := h.db.Exec(`DELETE FROM stops WHERE id=?`, id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, nil, errNotFound
	}
	h.audit(s.ID, "stop.delete", id, true, "")
	return 204, nil, nil
}

// ---- 設定と監査 ----

func (h *Hub) getSettings(_ *http.Request, s *session) (int, any, *apiError) {
	out := map[string]bound{}
	for k, d := range h.defs {
		d.Value = h.setting(k)
		out[k] = d
	}
	h.audit(s.ID, "admin.settings.read", "", true, "")
	return 200, out, nil
}

func (h *Hub) putSettings(r *http.Request, s *session) (int, any, *apiError) {
	var in map[string]*int64
	if e := decode(r, &in); e != nil || len(in) == 0 {
		return 0, nil, errBad
	}
	for k, v := range in { // 1件でも不正なら何も変えない
		d, ok := h.defs[k]
		if !ok || v == nil || *v < d.Min || *v > d.Max {
			return 0, nil, fail(400, "out_of_range", "範囲外か不明なキーです: "+k)
		}
	}
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	for k, v := range in {
		if _, err := tx.Exec(`INSERT INTO settings(key,value,updated_by,updated_at) VALUES(?,?,?,?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_by=excluded.updated_by,updated_at=excluded.updated_at`,
			k, *v, s.ID, h.now().Unix()); err != nil {
			return 0, nil, errInternal
		}
	}
	if tx.Commit() != nil {
		return 0, nil, errInternal
	}
	detail, _ := json.Marshal(in)
	h.audit(s.ID, "settings.update", "", true, string(detail))
	return h.getSettings(r, s)
}

func (h *Hub) listAudit(r *http.Request, s *session) (int, any, *apiError) {
	from, e := after(r)
	if e != nil {
		return 0, nil, e
	}
	q := r.URL.Query()
	where := []string{"seq>?"}
	args := []any{from}
	if v := strings.TrimSpace(q.Get("actor_id")); v != "" {
		where = append(where, "actor_id=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("action")); v != "" {
		esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(v)
		where = append(where, `action LIKE ? ESCAPE '\'`)
		args = append(args, esc+"%")
	}
	if v := strings.TrimSpace(q.Get("target")); v != "" {
		where = append(where, "target=?")
		args = append(args, v)
	}
	if v := q.Get("allowed"); v == "true" || v == "1" {
		where = append(where, "allowed=1")
	} else if v == "false" || v == "0" {
		where = append(where, "allowed=0")
	}
	if v := q.Get("from"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			where = append(where, "at>=?")
			args = append(args, t.Unix())
		} else {
			return 0, nil, errBad
		}
	}
	if v := q.Get("to"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			where = append(where, "at<=?")
			args = append(args, t.Unix())
		} else {
			return 0, nil, errBad
		}
	}
	limit := 200
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		} else {
			return 0, nil, errBad
		}
	}
	args = append(args, limit)
	rows, err := h.db.Query(`SELECT seq,at,coalesce(actor_id,''),action,coalesce(target,''),allowed,coalesce(detail,'')
		FROM audit WHERE `+strings.Join(where, " AND ")+` ORDER BY seq LIMIT ?`, args...)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items, next := []map[string]any{}, from
	for rows.Next() {
		var seq, at int64
		var actor, action, target, detail string
		var allowed bool
		if rows.Scan(&seq, &at, &actor, &action, &target, &allowed, &detail) != nil {
			return 0, nil, errInternal
		}
		next = seq
		items = append(items, map[string]any{"seq": seq, "at": rfc(at), "actor_id": actor,
			"action": action, "target": target, "allowed": allowed, "detail": detail})
	}
	h.audit(s.ID, "admin.audit.list", "", true, "")
	return 200, map[string]any{"items": items, "next_after": next}, nil
}

// whoami は認証された主体自身のID・名前・種別・個別ボードID・起き方を返す。
func (h *Hub) whoami(_ *http.Request, s *session) (int, any, *apiError) {
	var lastSeen sql.NullInt64
	var wakePolicy, wakeDetail, boardID string
	_ = h.db.QueryRow(`SELECT last_seen_at,coalesce(wake_policy,''),coalesce(wake_detail,''),coalesce(board_id,'') FROM principals WHERE id=?`, s.ID).
		Scan(&lastSeen, &wakePolicy, &wakeDetail, &boardID)
	if boardID == "" && s.Kind != "device" {
		boardID = randString(24)
		_, _ = h.db.Exec(`UPDATE principals SET board_id=? WHERE id=? AND (board_id IS NULL OR board_id='')`, boardID, s.ID)
	}
	out := map[string]any{
		"id": s.ID, "name": s.Name, "kind": s.Kind, "disabled": s.Disabled,
		"wake_policy": wakePolicy, "wake_detail": wakeDetail, "board_id": boardID,
	}
	if lastSeen.Valid && lastSeen.Int64 > 0 {
		out["last_seen_at"] = rfc(lastSeen.Int64)
	}
	return 200, out, nil
}

// directory は device 以外の主体(AI・オーナー・人間)の名前・種別・ID・最終接続・起き方一覧を返す。
// 他主体の board_id やパスワードハッシュ、トークン情報は絶対に返さない。
func (h *Hub) directory(_ *http.Request, s *session) (int, any, *apiError) {
	if !h.Active(s.Principal) {
		return 0, nil, errForbid
	}
	rows, err := h.db.Query(`SELECT id,name,kind,disabled,last_seen_at,coalesce(wake_policy,''),coalesce(wake_detail,'')
		FROM principals WHERE kind<>'device' ORDER BY kind, name`)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, kind, wakePolicy, wakeDetail string
		var disabled bool
		var lastSeen sql.NullInt64
		if rows.Scan(&id, &name, &kind, &disabled, &lastSeen, &wakePolicy, &wakeDetail) != nil {
			return 0, nil, errInternal
		}
		m := map[string]any{
			"id": id, "name": name, "kind": kind, "disabled": disabled,
			"wake_policy": wakePolicy, "wake_detail": wakeDetail,
		}
		if lastSeen.Valid && lastSeen.Int64 > 0 {
			m["last_seen_at"] = rfc(lastSeen.Int64)
		}
		items = append(items, m)
	}
	if rows.Err() != nil {
		return 0, nil, errInternal
	}
	return 200, map[string]any{"items": items}, nil
}
