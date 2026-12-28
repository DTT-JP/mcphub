// v0.1.8 AI側向けブリーフィング (/api/v1/briefing) と権限事前判定 (/api/v1/access/check)。
package hub

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

func (h *Hub) briefing(_ *http.Request, s *session) (int, any, *apiError) {
	if !h.Active(s.Principal) {
		return 0, nil, failEx(403, "principal_stopped", "このアカウントは現在停止または無効です", false, false, "オーナーに連絡して状態を確認してください")
	}
	_ = h.sweep()

	var unreadCalls, unreadMail int64
	_ = h.db.QueryRow(`SELECT count(*) FROM calls WHERE target_id=? AND state='pending'`, s.ID).Scan(&unreadCalls)
	_ = h.db.QueryRow(`SELECT count(*) FROM mail_recipients WHERE principal_id=? AND read_at IS NULL`, s.ID).Scan(&unreadMail)

	allDevices, err := h.principals(`WHERE kind='device'`)
	if err != nil {
		return 0, nil, errInternal
	}
	devices := []map[string]any{}
	now := h.now().Unix()
	for _, d := range allDevices {
		if h.decide(s.Principal, Access{Permission: "device.view", DeviceID: d.ID}) != Allow {
			continue
		}
		online, stopped := h.agent(d.ID)
		var signState, signReason string
		var signExp sql.NullInt64
		if err := h.db.QueryRow(`SELECT state,coalesce(reason,''),expires_at FROM signs WHERE device_id=?`, d.ID).
			Scan(&signState, &signReason, &signExp); err == nil {
			if signExp.Valid && signExp.Int64 <= now {
				signState, signReason = "", ""
			}
		}
		signText := signState
		if signReason != "" {
			if signText != "" {
				signText += " — " + signReason
			} else {
				signText = signReason
			}
		}
		var devOS, devDisplay, capsJSON string
		_ = h.db.QueryRow(`SELECT coalesce(os,''),coalesce(display,''),coalesce(capabilities,'[]') FROM principals WHERE id=?`, d.ID).
			Scan(&devOS, &devDisplay, &capsJSON)
		devCaps := []string{}
		_ = json.Unmarshal([]byte(capsJSON), &devCaps)
		if devCaps == nil {
			devCaps = []string{}
		}
		devices = append(devices, map[string]any{
			"id":           d.ID,
			"name":         d.Name,
			"online":       online,
			"stopped":      stopped,
			"sign":         signText,
			"os":           devOS,
			"display":      devDisplay,
			"capabilities": devCaps,
		})
	}

	activeStops := []map[string]any{}
	stopRows, err := h.db.Query(`SELECT scope,coalesce(target,''),coalesce(reason,'') FROM stops
		WHERE scope='all' OR (scope='principal' AND target=?) OR scope='permission' ORDER BY rowid DESC`, s.ID)
	if err == nil {
		for stopRows.Next() {
			var scope, target, reason string
			if stopRows.Scan(&scope, &target, &reason) == nil {
				activeStops = append(activeStops, map[string]any{
					"scope":  scope,
					"target": target,
					"reason": reason,
				})
			}
		}
		stopRows.Close()
	}

	allowList := []string{}
	approveList := []string{}
	denyList := []string{}
	for _, perm := range permissions {
		switch h.decide(s.Principal, Access{Permission: perm}) {
		case Allow:
			allowList = append(allowList, perm)
		case NeedApproval:
			approveList = append(approveList, perm)
		default:
			denyList = append(denyList, perm)
		}
	}

	guides, gerr := h.guideHeadings()
	if gerr != nil {
		return 0, nil, errInternal
	}

	return 200, map[string]any{
		"me": map[string]any{
			"id":       s.ID,
			"name":     s.Name,
			"kind":     s.Kind,
			"board_id": h.ensureAndGetBoardID(s.ID, s.Kind),
		},
		"hub_version":    Version,
		"unread_calls":   unreadCalls,
		"unread_mail":    unreadMail,
		"unread_threads": h.countUnreadBoardThreads(s.ID),
		"devices":        devices,
		"active_stops":   activeStops,
		"permissions_summary": map[string]any{
			"allow":   allowList,
			"approve": approveList,
			"deny":    denyList,
		},
		"guides":      guides,
		"guides_hint": guidesHint,
	}, nil
}

func (h *Hub) checkAccess(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		Permission string `json:"permission"`
		DeviceID   string `json:"device_id"`
		Path       string `json:"path"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	perm := strings.TrimSpace(in.Permission)
	if !slices.Contains(permissions, perm) {
		return 0, nil, failEx(400, "bad_request", "不明な permission です: "+perm, false, false, "")
	}
	if in.Path != "" {
		if _, ok := cleanPath(in.Path); !ok {
			return 0, nil, failEx(400, "bad_request", "path が不正です", false, false, "")
		}
	}
	// デバイス指定時は先に閲覧権限を確認し、無権限の相手に端末の存在や停止理由を漏らさない
	if in.DeviceID != "" && h.decide(s.Principal, Access{Permission: "device.view", DeviceID: in.DeviceID}) != Allow {
		return 200, map[string]any{
			"decision":       "deny",
			"allowed_now":    false,
			"needs_approval": false,
			"stopped":        false,
			"reason":         "この操作は権限で許可されていません",
		}, nil
	}
	var stopReason string
	var stopErr error
	if in.DeviceID != "" {
		stopErr = h.db.QueryRow(`SELECT coalesce(reason,'') FROM stops WHERE scope='all'
			OR (scope='principal' AND target=?) OR (scope='device' AND target=?) OR (scope='permission' AND target IN(?,?))
			ORDER BY CASE scope WHEN 'principal' THEN 1 WHEN 'device' THEN 2 WHEN 'permission' THEN 3 ELSE 4 END, rowid DESC LIMIT 1`,
			s.ID, in.DeviceID, perm, stopAlias(perm)).Scan(&stopReason)
	} else {
		stopErr = h.db.QueryRow(`SELECT coalesce(reason,'') FROM stops WHERE scope='all'
			OR (scope='principal' AND target=?) OR (scope='permission' AND target IN(?,?))
			ORDER BY CASE scope WHEN 'principal' THEN 1 WHEN 'permission' THEN 2 ELSE 3 END, rowid DESC LIMIT 1`,
			s.ID, perm, stopAlias(perm)).Scan(&stopReason)
	}
	if stopErr == nil {
		msg := "現在 " + perm + " は緊急停止中です"
		if stopReason != "" {
			msg += ": " + stopReason
		}
		return 200, map[string]any{
			"decision":       "stopped",
			"allowed_now":    false,
			"needs_approval": false,
			"stopped":        true,
			"reason":         msg,
		}, nil
	}

	d := h.decide(s.Principal, Access{Permission: perm, DeviceID: in.DeviceID, Path: in.Path})
	switch d {
	case Allow:
		return 200, map[string]any{
			"decision":       "allow",
			"allowed_now":    true,
			"needs_approval": false,
			"stopped":        false,
			"reason":         "現在この操作は許可されています",
		}, nil
	case NeedApproval:
		return 200, map[string]any{
			"decision":       "require_approval",
			"allowed_now":    false,
			"needs_approval": true,
			"stopped":        false,
			"reason":         "この操作はオーナーの承認が必要です",
		}, nil
	default:
		return 200, map[string]any{
			"decision":       "deny",
			"allowed_now":    false,
			"needs_approval": false,
			"stopped":        false,
			"reason":         "この操作は権限で許可されていません",
		}, nil
	}
}

func (h *Hub) ensureAndGetBoardID(id, kind string) string {
	if kind == "device" || id == "" {
		return ""
	}
	var bid string
	_ = h.db.QueryRow(`SELECT coalesce(board_id,'') FROM principals WHERE id=?`, id).Scan(&bid)
	if bid == "" {
		cand := randString(24)
		res, err := h.db.Exec(`UPDATE principals SET board_id=? WHERE id=? AND (board_id IS NULL OR board_id='')`, cand, id)
		if err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				bid = cand
			} else {
				_ = h.db.QueryRow(`SELECT coalesce(board_id,'') FROM principals WHERE id=?`, id).Scan(&bid)
			}
		}
	}
	return bid
}
