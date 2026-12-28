package hub

import (
	"database/sql"
	"net/http"
	"slices"
	"time"
)

type Sign struct {
	State     string `json:"state"`
	Reason    string `json:"reason,omitempty"`
	SetBy     string `json:"set_by,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
	Warning   string `json:"warning,omitempty"`
}

// sign は有効な表札を返す。期限切れや未設定は free。
func (h *Hub) sign(deviceID string, viewer Principal) (Sign, error) {
	s := Sign{State: "free"}
	var reason sql.NullString
	var exp sql.NullInt64
	err := h.db.QueryRow(`SELECT state,reason,set_by,expires_at FROM signs
		WHERE device_id=? AND (expires_at IS NULL OR expires_at>?)`, deviceID, h.now().Unix()).
		Scan(&s.State, &reason, &s.SetBy, &exp)
	if err == sql.ErrNoRows {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	s.Reason = reason.String
	if exp.Valid {
		s.ExpiresAt = rfc(exp.Int64)
	}
	// 人間は禁止中でも操作できるが、警告を出す
	if s.State == "forbidden" && viewer.Kind != "ai" {
		var name, kind string
		h.db.QueryRow(`SELECT name,kind FROM principals WHERE id=?`, s.SetBy).Scan(&name, &kind)
		who := name + " さん"
		if kind == "ai" {
			who = "AI(" + name + ")"
		}
		s.Warning = "注意: " + who + "がこのPCを禁止にしています"
		if s.Reason != "" {
			s.Warning += "(理由: " + s.Reason + ")"
		}
	}
	return s, nil
}

// visibleDevice は見えないPCを404にする。
func (h *Hub) visibleDevice(r *http.Request, s *session) (string, *apiError) {
	id := r.PathValue("id")
	var kind string
	if h.db.QueryRow(`SELECT kind FROM principals WHERE id=?`, id).Scan(&kind) != nil || kind != "device" ||
		h.Authorize(Access{Permission: "device.view", DeviceID: id}, s.Principal) != Allow {
		return "", errNotFound
	}
	return id, nil
}

func (h *Hub) getSign(r *http.Request, s *session) (int, any, *apiError) {
	id, e := h.visibleDevice(r, s)
	if e != nil {
		return 0, nil, e
	}
	out, err := h.sign(id, s.Principal)
	if err != nil {
		return 0, nil, errInternal
	}
	return 200, out, nil
}

func (h *Hub) putSign(r *http.Request, s *session) (int, any, *apiError) {
	id, e := h.visibleDevice(r, s)
	if e != nil {
		return 0, nil, e
	}
	var in struct {
		State, Reason string
		TTL           *int64 `json:"ttl_sec"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if !slices.Contains([]string{"free", "in_use", "forbidden"}, in.State) ||
		(in.TTL != nil && (*in.TTL <= 0 || *in.TTL > 1<<31)) || len(in.Reason) > 500 ||
		(s.Kind == "ai" && in.State != "free" && in.TTL == nil) {
		return 0, nil, errBad
	}
	cur, err := h.sign(id, s.Principal)
	if err != nil {
		return 0, nil, errInternal
	}
	// AIは他の主体が出した禁止を書き換えられない
	if s.Kind == "ai" && cur.State == "forbidden" && cur.SetBy != s.ID {
		h.audit(s.ID, "sign.set", id, false, in.State)
		return 0, nil, errForbid
	}
	var exp any
	if in.TTL != nil {
		exp = h.now().Add(time.Duration(*in.TTL) * time.Second).Unix()
	}
	if _, err := h.db.Exec(`INSERT OR REPLACE INTO signs(device_id,state,reason,set_by,expires_at) VALUES(?,?,?,?,?)`,
		id, in.State, in.Reason, s.ID, exp); err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "sign.set", id, true, in.State)
	h.publishDomainEvent("sign", id, in.State)
	return h.getSign(r, s)
}

// sweepExpiredSigns は期限切れの表札を削除し、SSE sign (expired) を配信する。
func (h *Hub) sweepExpiredSigns() {
	now := h.now().Unix()
	rows, err := h.db.Query(`SELECT device_id FROM signs WHERE expires_at IS NOT NULL AND expires_at<=?`, now)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if len(ids) == 0 {
		return
	}
	if _, err := h.db.Exec(`DELETE FROM signs WHERE expires_at IS NOT NULL AND expires_at<=?`, now); err != nil {
		return
	}
	for _, id := range ids {
		h.publishDomainEvent("sign", id, "expired")
	}
}
