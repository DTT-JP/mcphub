package hub

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"
)

var (
	callKinds = []string{"mail", "task", "board", "approval", "human_call", "job_done"}
	urgencies = []string{"low", "normal", "high", "urgent"}
)

var errConflict = fail(409, "conflict", "claim済みか、leaseが切れています")

type Call struct {
	Seq         int64  `json:"seq"`
	ID          string `json:"id"`
	CreatorID   string `json:"creator_id,omitempty"`
	CreatorName string `json:"creator_name,omitempty"`
	TargetID    string `json:"target_id"`
	TargetName  string `json:"target_name,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Urgency     string `json:"urgency"`
	State       string `json:"state"`
	ClaimID     string `json:"claim_id,omitempty"`
	NotBefore   string `json:"not_before,omitempty"`
	ExpiresAt   string `json:"expires_at,omitempty"`
	DetailRef   string `json:"detail_ref,omitempty"`
	// v0.2.1: detail_ref の解決済みラベルと参照一覧 (admin 一覧・単体のみ。公開ボードでは常に空)
	DetailRefLabel string        `json:"detail_ref_label,omitempty"`
	Refs           []resolvedRef `json:"refs,omitempty"`
	ResultRef      string        `json:"result_ref,omitempty"`
	UpdatedAt      string        `json:"updated_at"`
}

type createdCall struct {
	Seq              int64  `json:"-"`
	ID               string `json:"id"`
	TargetID         string `json:"target_id"`
	Urgency          string `json:"urgency"`
	RequestedUrgency string `json:"requested_urgency,omitempty"`
	DowngradedReason string `json:"downgraded_reason,omitempty"`
	ExpiresAt        string `json:"expires_at"`
}

func (h *Hub) defaultCallExpireSec(urgency string) int64 {
	return h.defaultCallExpireSecQ(h.db, urgency)
}

func (h *Hub) defaultCallExpireSecQ(q rowQuerier, urgency string) int64 {
	switch urgency {
	case "low":
		return h.settingQ(q, "call_expire_low_sec")
	case "normal":
		return h.settingQ(q, "call_expire_normal_sec")
	case "high":
		return h.settingQ(q, "call_expire_high_sec")
	case "urgent":
		return h.settingQ(q, "call_expire_urgent_sec")
	default:
		return h.settingQ(q, "call_expire_sec")
	}
}

func (h *Hub) applyUrgencyBudgetTx(tx *sql.Tx, s *session, requested string, now int64) (effective, reason string, err error) {
	effective = requested
	if s.Kind != "ai" || (requested != "high" && requested != "urgent") {
		return effective, "", nil
	}
	var limit int64
	if requested == "high" {
		limit = h.settingTx(tx, "call_high_quota_per_window")
	} else {
		limit = h.settingTx(tx, "call_urgent_quota_per_window")
	}
	window := h.settingTx(tx, "call_urgency_window_sec")
	var used int64
	if err := tx.QueryRow(`SELECT count(*) FROM call_urgency_usage WHERE principal_id=? AND urgency=? AND at>?`,
		s.ID, requested, now-window).Scan(&used); err != nil {
		return "", "", err
	}
	if used >= limit {
		return "normal", requested + "_quota_exceeded", nil
	}
	if _, err := tx.Exec(`INSERT INTO call_urgency_usage(principal_id,urgency,at) VALUES(?,?,?)`, s.ID, requested, now); err != nil {
		return "", "", err
	}
	return effective, "", nil
}

// insertCallTx は呼び出しの作成(重要度予算・重要度別既定TTL適用)をトランザクション内で行う。
// expiresAtRaw が 0 の場合は有効重要度に応じた既定TTLを使う。
func (h *Hub) insertCallTx(tx *sql.Tx, s *session, targetID, kind, urgency string, notBeforeUnix, expiresAtRaw, now int64, detailRef string) (createdCall, *apiError) {
	requested := urgency
	effective, reason, err := h.applyUrgencyBudgetTx(tx, s, urgency, now)
	if err != nil {
		return createdCall{}, errInternal
	}
	exp := expiresAtRaw
	if exp == 0 {
		exp = now + h.defaultCallExpireSecQ(tx, effective)
	}
	if exp <= now || exp > now+h.defs["call_expire_sec"].Max || notBeforeUnix >= exp {
		return createdCall{}, errBad
	}
	var nb any
	if notBeforeUnix > 0 {
		nb = notBeforeUnix
	}
	id := randString(12)
	res, err := tx.Exec(`INSERT INTO calls(id,creator_id,target_id,kind,urgency,state,not_before,expires_at,detail_ref,updated_at)
		VALUES(?,?,?,?,?,'pending',?,?,?,?)`, id, s.ID, targetID, kind, effective, nb, exp, detailRef, now)
	if err != nil {
		return createdCall{}, errInternal
	}
	seq, _ := res.LastInsertId()
	cc := createdCall{
		Seq:       seq,
		ID:        id,
		TargetID:  targetID,
		Urgency:   effective,
		ExpiresAt: rfc(exp),
	}
	if reason != "" {
		cc.RequestedUrgency = requested
		cc.DowngradedReason = reason
	}
	return cc, nil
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
	collectIDs := func(q string, args ...any) []string {
		rows, err := h.db.Query(q, args...)
		if err != nil {
			return nil
		}
		var ids []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
		return ids
	}
	expiredIDs := collectIDs(`SELECT id FROM calls WHERE state IN('pending','claimed') AND expires_at<=?`, now)
	releasedIDs := collectIDs(`SELECT id FROM calls WHERE state='claimed' AND expires_at>? AND lease_until<=?`, now, now)
	r1, err := h.db.Exec(`UPDATE calls SET state='expired',claim_id=NULL,lease_until=NULL,updated_at=?
		WHERE state IN('pending','claimed') AND expires_at<=?`, now, now)
	if err != nil {
		return err
	}
	r2, err := h.db.Exec(`UPDATE calls SET state='pending',claim_id=NULL,lease_until=NULL,updated_at=?
		WHERE state='claimed' AND lease_until<=?`, now, now)
	n1, _ := r1.RowsAffected()
	n2, _ := r2.RowsAffected()
	for _, id := range expiredIDs {
		h.publishDomainEvent("call", id, "expired")
	}
	for _, id := range releasedIDs {
		h.publishDomainEvent("call", id, "pending")
	}
	if n1 > 0 || n2 > 0 {
		h.publishBadges()
	}
	return err
}

// SweepReminders は期限切れ間近の pending 呼び出しに対して作成者へ1回だけ再通知する。
func (h *Hub) SweepReminders() {
	_ = h.sweep()
	now := h.now().Unix()
	before := h.setting("call_remind_before_sec")
	rows, err := h.db.Query(`SELECT id,creator_id,target_id,expires_at FROM calls
		WHERE state='pending' AND reminded_at IS NULL AND expires_at>? AND expires_at<=? AND (expires_at-updated_at)>?
		LIMIT 100`, now, now+before, before)
	if err != nil {
		return
	}
	type cand struct {
		id, creator, target string
		expires             int64
	}
	var list []cand
	for rows.Next() {
		var c cand
		if rows.Scan(&c.id, &c.creator, &c.target, &c.expires) == nil {
			list = append(list, c)
		}
	}
	rows.Close()
	for _, c := range list {
		res, err := h.db.Exec(`UPDATE calls SET reminded_at=? WHERE id=? AND state='pending' AND reminded_at IS NULL`, now, c.id)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n != 1 {
			continue
		}
		if !h.canReceive(c.creator) {
			continue
		}
		remID := randString(12)
		remExp := now + h.defaultCallExpireSec("normal")
		insRes, err := h.db.Exec(`INSERT INTO calls(id,creator_id,target_id,kind,urgency,state,expires_at,detail_ref,updated_at,reminded_at)
			VALUES(?,?,?,'job_done','normal','pending',?,?,?,?)`,
			remID, c.creator, c.creator, remExp, "remind:"+c.id, now, now)
		if err == nil {
			seq, _ := insRes.LastInsertId()
			h.audit(c.creator, "call.remind", c.id, true, remID)
			h.emit(resCalls, c.creator)
			h.publishDomainEvent("call", remID, "pending")
			h.notifyCallTrigger(seq, remID, c.creator)
			h.publishBadges()
		}
	}
}

func (h *Hub) queryCalls(where string, args ...any) ([]Call, error) {
	args = append(args, 200)
	return h.queryCallsLimit(where, "seq ASC", args...)
}

func (h *Hub) queryCallsLimit(where, orderBy string, args ...any) ([]Call, error) {
	rows, err := h.db.Query(`SELECT seq,id,creator_id,target_id,kind,urgency,state,coalesce(claim_id,''),not_before,expires_at,
		coalesce(detail_ref,''),coalesce(result_ref,''),updated_at FROM calls `+where+` ORDER BY `+orderBy+` LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Call{}
	for rows.Next() {
		var c Call
		var notBefore sql.NullInt64
		var expires, updated int64
		if err := rows.Scan(&c.Seq, &c.ID, &c.CreatorID, &c.TargetID, &c.Kind, &c.Urgency, &c.State, &c.ClaimID,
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
	p, e := h.parseListParams(r, "asc")
	if e != nil {
		return 0, nil, e
	}
	if !h.Active(s.Principal) {
		return 0, nil, errForbid
	}
	if h.sweep() != nil {
		return 0, nil, errInternal
	}
	q := r.URL.Query()
	where := []string{"target_id=?"}
	args := []any{s.ID}
	p.applyCursorWhere("seq", "updated_at", &where, &args)
	if v := strings.TrimSpace(q.Get("status")); v != "" {
		if !slices.Contains([]string{"pending", "claimed", "done", "failed", "cancelled", "expired"}, v) {
			return 0, nil, failEx(400, "bad_request", "不明な status です: "+v, false, false, "")
		}
		where = append(where, "state=?")
		args = append(args, v)
	}
	if v, present, ok := parseOptionalBool(q.Get("unread_only")); !ok {
		return 0, nil, errBad
	} else if present && v {
		where = append(where, "state='pending'")
	}
	if p.Q != "" {
		like := likeContains(p.Q)
		where = append(where, `(coalesce(detail_ref,'') LIKE ? ESCAPE '\' OR coalesce(result_ref,'') LIKE ? ESCAPE '\' OR kind LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}
	args = append(args, p.Limit+1)
	items, err := h.queryCallsLimit(`WHERE `+strings.Join(where, " AND "), p.orderSQL("seq"), args...)
	if err != nil {
		return 0, nil, errInternal
	}
	h.enrichCallNames(items)
	hasMore := len(items) > p.Limit
	if hasMore {
		items = items[:p.Limit]
	}
	var minSeq, maxSeq int64
	for _, it := range items {
		if minSeq == 0 || it.Seq < minSeq {
			minSeq = it.Seq
		}
		if it.Seq > maxSeq {
			maxSeq = it.Seq
		}
	}
	return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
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
		if h.isStopped(s.Principal, Access{Permission: "call.create"}) {
			return 0, nil, permissionStoppedError("call.create")
		}
		return 0, nil, errForbid
	}
	if in.Urgency == "" {
		in.Urgency = "normal"
	}
	now := h.now().Unix()
	nb, ok1 := parseTime(in.NotBefore, 0)
	exp, ok2 := parseTime(in.ExpiresAt, 0)
	if !ok1 || !ok2 || !slices.Contains(callKinds, in.Kind) || !slices.Contains(urgencies, in.Urgency) || len(in.DetailRef) > 1024 {
		return 0, nil, errBad
	}
	in.TargetID = h.resolveTarget(in.TargetID)
	if !h.canReceive(in.TargetID) {
		return 0, nil, errNotFound
	}
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	cc, ce := h.insertCallTx(tx, s, in.TargetID, in.Kind, in.Urgency, nb, exp, now, in.DetailRef)
	if ce != nil {
		return 0, nil, ce
	}
	ev, err := h.recordActivityTx(tx, "call", s.ID, in.TargetID, "呼び出し("+in.Kind+"/"+cc.Urgency+"): "+in.DetailRef, "call", cc.ID, false, "")
	if err != nil {
		return 0, nil, errInternal
	}
	if tx.Commit() != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "call.create", cc.ID, true, cc.Urgency)
	h.emitActivityEvents([]activityPendingEvent{ev})
	h.emit(resCalls, in.TargetID)
	h.publishDomainEvent("call", cc.ID, "pending")
	h.notifyCallTrigger(cc.Seq, cc.ID, in.TargetID)
	out := map[string]any{"id": cc.ID, "call_id": cc.ID, "urgency": cc.Urgency, "expires_at": cc.ExpiresAt}
	if cc.DowngradedReason != "" {
		out["requested_urgency"] = cc.RequestedUrgency
		out["downgraded_reason"] = cc.DowngradedReason
	}
	h.publishBadges()
	return 201, out, nil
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
	if st, ok := out["state"].(string); ok {
		h.publishDomainEvent("call", id, st)
	}
	h.publishBadges()
	return 200, out, nil
}

// board は認証なし。最小限の情報(seq, id, target_id, kind, urgency, state, not_before, updated_at)だけを返す。
// 宛先個別の board_id が指定された場合は、その宛先宛の呼び出しだけを返す。
func (h *Hub) board(w http.ResponseWriter, r *http.Request) {
	if !h.allowRate(clientIP(r)) {
		write(w, 429, fail(429, "rate_limited", "回数の上限を超えました"))
		return
	}
	bid := r.PathValue("board_id")
	var targetFilter string
	// v0.2.0: グローバル公開ボード廃止。AI単位の個別 board_id のみ許可。
	if bid == "" || h.db.QueryRow(`SELECT id FROM principals WHERE board_id=? AND kind<>'device' AND disabled=0`, bid).Scan(&targetFilter) != nil {
		write(w, 404, errNotFound)
		return
	}
	var items []Call
	err := h.sweep()
	if err == nil {
		ret := h.now().Add(-time.Duration(h.setting("history_retention_hours")) * time.Hour).Unix()
		if targetFilter != "" {
			items, err = h.queryCalls(`WHERE target_id=? AND seq IN(SELECT seq FROM calls WHERE target_id=? AND (state IN('pending','claimed') OR updated_at>?)
				ORDER BY seq DESC LIMIT 200)`, targetFilter, targetFilter, ret)
		} else {
			items, err = h.queryCalls(`WHERE seq IN(SELECT seq FROM calls WHERE state IN('pending','claimed') OR updated_at>?
				ORDER BY seq DESC LIMIT 200)`, ret)
		}
	}
	if err != nil {
		write(w, 500, errInternal)
		return
	}
	for i, c := range items {
		items[i] = Call{
			Seq:       c.Seq,
			ID:        c.ID,
			TargetID:  c.TargetID,
			Kind:      c.Kind,
			Urgency:   c.Urgency,
			State:     c.State,
			NotBefore: c.NotBefore,
			UpdatedAt: c.UpdatedAt,
		}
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

func (h *Hub) enrichCallNames(items []Call) {
	if len(items) == 0 {
		return
	}
	ids := make([]string, 0, len(items)*2)
	for i := range items {
		ids = append(ids, items[i].CreatorID, items[i].TargetID)
	}
	names := batchPrincipalNames(h, ids)
	for i := range items {
		items[i].CreatorName = names[items[i].CreatorID]
		items[i].TargetName = names[items[i].TargetID]
	}
}

// enrichCallRefs は detail_ref を解決済みの refs / detail_ref_label にする (H4)。
// 呼び出しごとに IN クエリを取らないよう、全件をまとめて1回で解決する。
func (h *Hub) enrichCallRefs(items []Call) {
	if len(items) == 0 {
		return
	}
	var keys []refKey
	parsed := make([][]refKey, len(items))
	var autos []string
	for i := range items {
		ks := parseCallDetailRef(items[i].Kind, items[i].DetailRef)
		parsed[i] = ks
		for _, k := range ks {
			if k.Type == "auto" {
				autos = append(autos, k.ID)
			} else {
				keys = append(keys, k)
			}
		}
	}
	var resolved resolvedRefMap
	if len(keys) > 0 {
		resolved = h.resolveRefKeys(keys)
	}
	autoResolved := map[string]resolvedRef{}
	if len(autos) > 0 {
		autoResolved = h.resolveAutoRefs(autos)
	}
	for i := range items {
		var refs []resolvedRef
		for _, k := range parsed[i] {
			if k.Type == "auto" {
				if r, ok := autoResolved[k.ID]; ok {
					refs = append(refs, r)
				}
				continue
			}
			if r, ok := resolved.lookup(k.Type, k.ID); ok {
				refs = append(refs, r)
			}
		}
		if len(refs) > 0 {
			items[i].Refs = refs
			label := refs[0].Label
			if len(refs) > 1 {
				for j := 1; j < len(refs); j++ {
					if refs[j].Type == "board_post" && refs[j].Sub != "" {
						label = refs[j].Sub
					}
				}
			}
			items[i].DetailRefLabel = label
		} else if d := strings.TrimSpace(items[i].DetailRef); d != "" {
			items[i].DetailRefLabel = excerptText(oneLine(d), 80)
		}
	}
}
