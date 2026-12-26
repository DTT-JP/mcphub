package hub

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"time"
)

var (
	callKinds = []string{"mail", "task", "board", "approval", "human_call", "job_done"}
	urgencies = []string{"low", "normal", "high", "urgent"}
)

var errConflict = fail(409, "conflict", "claim済みか、leaseが切れています")

type Call struct {
	Seq       int64  `json:"seq"`
	ID        string `json:"id"`
	CreatorID string `json:"creator_id,omitempty"`
	TargetID  string `json:"target_id"`
	Kind      string `json:"kind,omitempty"`
	Urgency   string `json:"urgency"`
	State     string `json:"state"`
	NotBefore string `json:"not_before,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
	DetailRef string `json:"detail_ref,omitempty"`
	ResultRef string `json:"result_ref,omitempty"`
	UpdatedAt string `json:"updated_at"`
}

// canReceive は呼び出しやメールの宛先になれるか。PCは宛先にできない。
func (h *Hub) canReceive(id string) bool {
	var n int
	return h.db.QueryRow(`SELECT count(*) FROM principals WHERE id=? AND kind<>'device' AND disabled=0`, id).Scan(&n) == nil && n == 1
}

// resolveTarget は宛先の "owner" を持ち主のIDにする。AIは宛先の一覧を取れないため。
func (h *Hub) resolveTarget(id string) string {
	if id == "owner" {
		var owner string
		if h.db.QueryRow(`SELECT id FROM principals WHERE kind='admin'`).Scan(&owner) == nil {
			return owner
		}
	}
	return id
}

// sweep は期限切れとlease切れを反映する。呼び出しを読み書きする前に必ず通す。
func (h *Hub) sweep() error {
	now := h.now().Unix()
	if _, err := h.db.Exec(`UPDATE calls SET state='expired',claim_id=NULL,lease_until=NULL,updated_at=?
		WHERE state IN('pending','claimed') AND expires_at<=?`, now, now); err != nil {
		return err
	}
	_, err := h.db.Exec(`UPDATE calls SET state='pending',claim_id=NULL,lease_until=NULL,updated_at=?
		WHERE state='claimed' AND lease_until<=?`, now, now)
	return err
}

func (h *Hub) queryCalls(where string, args ...any) ([]Call, error) {
	rows, err := h.db.Query(`SELECT seq,id,creator_id,target_id,kind,urgency,state,not_before,expires_at,
		coalesce(detail_ref,''),coalesce(result_ref,''),updated_at FROM calls `+where+` ORDER BY seq LIMIT 200`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Call{}
	for rows.Next() {
		var c Call
		var notBefore sql.NullInt64
		var expires, updated int64
		if err := rows.Scan(&c.Seq, &c.ID, &c.CreatorID, &c.TargetID, &c.Kind, &c.Urgency, &c.State,
			&notBefore, &expires, &c.DetailRef, &c.ResultRef, &updated); err != nil {
			return nil, err
		}
		if notBefore.Valid {
			c.NotBefore = rfc(notBefore.Int64)
		}
		c.ExpiresAt, c.UpdatedAt = rfc(expires), rfc(updated)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (h *Hub) listCalls(r *http.Request, s *session) (int, any, *apiError) {
	from, e := after(r)
	if e != nil {
		return 0, nil, e
	}
	if !h.Active(s.Principal) {
		return 0, nil, errForbid
	}
	if h.sweep() != nil {
		return 0, nil, errInternal
	}
	items, err := h.queryCalls(`WHERE target_id=? AND seq>?`, s.ID, from)
	if err != nil {
		return 0, nil, errInternal
	}
	if len(items) > 0 {
		from = items[len(items)-1].Seq
	}
	return 200, map[string]any{"items": items, "next_after": from}, nil
}

// parseTime は省略なら def を返す。
func parseTime(s string, def int64) (int64, bool) {
	if s == "" {
		return def, true
	}
	t, err := time.Parse(time.RFC3339, s)
	return t.Unix(), err == nil
}

func (h *Hub) createCall(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		TargetID  string `json:"target_id"`
		Kind      string
		Urgency   string
		NotBefore string `json:"not_before"`
		ExpiresAt string `json:"expires_at"`
		DetailRef string `json:"detail_ref"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if h.Authorize(Access{Permission: "call.create"}, s.Principal) != Allow {
		return 0, nil, errForbid
	}
	if in.Urgency == "" {
		in.Urgency = "normal"
	}
	now := h.now().Unix()
	nb, ok1 := parseTime(in.NotBefore, 0)
	exp, ok2 := parseTime(in.ExpiresAt, now+h.setting("call_expire_sec"))
	if !ok1 || !ok2 || exp <= now || exp > now+h.defs["call_expire_sec"].Max || nb >= exp ||
		!slices.Contains(callKinds, in.Kind) || !slices.Contains(urgencies, in.Urgency) || len(in.DetailRef) > 1024 {
		return 0, nil, errBad
	}
	in.TargetID = h.resolveTarget(in.TargetID)
	if !h.canReceive(in.TargetID) {
		return 0, nil, errNotFound
	}
	var notBefore any
	if nb > 0 {
		notBefore = nb
	}
	id := randString(12)
	if _, err := h.db.Exec(`INSERT INTO calls(id,creator_id,target_id,kind,urgency,state,not_before,expires_at,detail_ref,updated_at)
		VALUES(?,?,?,?,?,'pending',?,?,?,?)`, id, s.ID, in.TargetID, in.Kind, in.Urgency, notBefore, exp, in.DetailRef, now); err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "call.create", id, true, "")
	h.emit(resCalls, in.TargetID)
	return 201, map[string]any{"id": id, "expires_at": rfc(exp)}, nil
}

// actCall の状態変更はすべて条件付きUPDATE1回なので、同時に来ても成功は1件。
func (h *Hub) actCall(r *http.Request, s *session) (int, any, *apiError) {
	id, action := r.PathValue("id"), r.PathValue("action")
	var in struct {
		ClaimID   string `json:"claim_id"`
		NotBefore string `json:"not_before"`
		ResultRef string `json:"result_ref"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if !h.Active(s.Principal) {
		return 0, nil, errForbid
	}
	if h.sweep() != nil {
		return 0, nil, errInternal
	}
	var creator, target string
	var expires int64
	if h.db.QueryRow(`SELECT creator_id,target_id,expires_at FROM calls WHERE id=?`, id).Scan(&creator, &target, &expires) != nil {
		return 0, nil, errNotFound
	}
	isTarget, canCancel := s.ID == target, s.ID == creator || s.Kind == "admin"
	if !isTarget && !canCancel {
		return 0, nil, errNotFound
	}
	now := h.now().Unix()
	lease := now + h.setting("call_lease_sec")
	out := map[string]any{"id": id}
	var query string
	var args []any
	const mine = ` WHERE id=? AND state='claimed' AND claim_id=?`
	switch action {
	case "claim":
		claim := randString(16)
		query = `UPDATE calls SET state='claimed',claim_id=?,lease_until=?,updated_at=? WHERE id=? AND state='pending'
			AND (not_before IS NULL OR not_before<=?)`
		args = []any{claim, lease, now, id, now}
		out["state"], out["claim_id"], out["lease_until"] = "claimed", claim, rfc(lease)
	case "renew":
		query, args = `UPDATE calls SET lease_until=?,updated_at=?`+mine, []any{lease, now, id, in.ClaimID}
		out["state"], out["lease_until"] = "claimed", rfc(lease)
	case "done", "failed":
		query = `UPDATE calls SET state=?,result_ref=?,claim_id=NULL,lease_until=NULL,updated_at=?` + mine
		args = []any{action, in.ResultRef, now, id, in.ClaimID}
		out["state"] = action
	case "snooze":
		nb, ok := parseTime(in.NotBefore, 0)
		if !ok || nb <= now || nb >= expires { // 期限より先へは延期できない
			return 0, nil, errBad
		}
		query = `UPDATE calls SET state='pending',not_before=?,claim_id=NULL,lease_until=NULL,updated_at=?` + mine
		args = []any{nb, now, id, in.ClaimID}
		out["state"] = "pending"
	case "cancel":
		if !canCancel {
			return 0, nil, errForbid
		}
		query = `UPDATE calls SET state='cancelled',claim_id=NULL,lease_until=NULL,updated_at=?
			WHERE id=? AND state IN('pending','claimed')`
		args = []any{now, id}
		out["state"] = "cancelled"
	default:
		return 0, nil, errNotFound
	}
	if action != "cancel" && !isTarget {
		return 0, nil, errForbid
	}
	res, err := h.db.Exec(query, args...)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, errConflict
	}
	h.audit(s.ID, "call."+action, id, true, "")
	h.emit(resCalls, creator, target)
	return 200, out, nil
}

// board は認証なし。最小限の情報だけを出し、board_id が違えば404。
func (h *Hub) board(w http.ResponseWriter, r *http.Request) {
	if !h.allowRate(clientIP(r)) {
		write(w, 429, fail(429, "rate_limited", "回数の上限を超えました"))
		return
	}
	if h.BoardID == "" || subtle.ConstantTimeCompare([]byte(r.PathValue("board_id")), []byte(h.BoardID)) != 1 {
		write(w, 404, errNotFound)
		return
	}
	var items []Call
	err := h.sweep()
	if err == nil {
		// 未完了と、保持期間内に終わったもの。新しい順に200件
		items, err = h.queryCalls(`WHERE seq IN(SELECT seq FROM calls WHERE state IN('pending','claimed') OR updated_at>?
			ORDER BY seq DESC LIMIT 200)`, h.now().Add(-time.Duration(h.setting("history_retention_hours"))*time.Hour).Unix())
	}
	if err != nil {
		write(w, 500, errInternal)
		return
	}
	for i, c := range items {
		items[i] = Call{Seq: c.Seq, ID: c.ID, TargetID: c.TargetID, Urgency: c.Urgency, State: c.State, UpdatedAt: c.UpdatedAt}
	}
	body, _ := json.Marshal(map[string]any{"items": items})
	sum := sha256.Sum256(body)
	tag := `"` + base64.RawURLEncoding.EncodeToString(sum[:12]) + `"`
	w.Header().Set("ETag", tag)
	w.Header().Set("Cache-Control", "no-cache")
	if r.Header.Get("If-None-Match") == tag {
		w.WriteHeader(304)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(body)
}
