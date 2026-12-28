// v0.2.1: 端末一覧 (/api/v1/devices) と管理ダッシュボードで共用する端末 enrichment (H4)。
package hub

import (
	"database/sql"
	"encoding/json"
	"time"
)

type deviceRecord struct {
	ID       string
	Name     string
	Disabled bool
	LastSeen sql.NullInt64
	OS       string
	Display  string
	CapsJSON string
}

type signRow struct {
	state   string
	reason  string
	setBy   string
	expires sql.NullInt64
}

func (h *Hub) loadDeviceRecords() ([]deviceRecord, error) {
	rows, err := h.db.Query(`SELECT id,name,disabled,last_seen_at,coalesce(os,''),coalesce(display,''),coalesce(capabilities,'[]')
		FROM principals WHERE kind='device' ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []deviceRecord{}
	for rows.Next() {
		var d deviceRecord
		if rows.Scan(&d.ID, &d.Name, &d.Disabled, &d.LastSeen, &d.OS, &d.Display, &d.CapsJSON) != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (h *Hub) loadSignsMap() map[string]signRow {
	out := map[string]signRow{}
	rows, err := h.db.Query(`SELECT device_id,state,coalesce(reason,''),coalesce(set_by,''),expires_at FROM signs`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var dev string
		var s signRow
		if rows.Scan(&dev, &s.state, &s.reason, &s.setBy, &s.expires) == nil {
			out[dev] = s
		}
	}
	return out
}

// deviceItems は端末レコードを、表札・警告・オンライン・OS・画面環境・ケイパビリティ付きの
// 一覧アイテムへ変換する。signs / set_by の名前は IN でまとめて引く。
func (h *Hub) deviceItems(records []deviceRecord, viewer Principal) []map[string]any {
	if len(records) == 0 {
		return []map[string]any{}
	}
	signs := h.loadSignsMap()
	var setByIDs []string
	for dev, s := range signs {
		if s.state == "forbidden" && s.setBy != "" {
			if _, ok := findDeviceRecord(records, dev); ok {
				setByIDs = append(setByIDs, s.setBy)
			}
		}
	}
	setByInfo := batchPrincipalKinds(h, setByIDs)
	now := h.now().Unix()
	items := make([]map[string]any, 0, len(records))
	for _, d := range records {
		sg := Sign{State: "free"}
		if row, ok := signs[d.ID]; ok && (!row.expires.Valid || row.expires.Int64 > now) {
			sg.State = row.state
			sg.Reason = row.reason
			sg.SetBy = row.setBy
			if row.expires.Valid {
				sg.ExpiresAt = rfc(row.expires.Int64)
			}
			if sg.State == "forbidden" && viewer.Kind != "ai" {
				name, kind := setByInfo[row.setBy][0], setByInfo[row.setBy][1]
				who := name + " さん"
				if kind == "ai" {
					who = "AI(" + name + ")"
				}
				sg.Warning = "注意: " + who + "がこのPCを禁止にしています"
				if sg.Reason != "" {
					sg.Warning += "(理由: " + sg.Reason + ")"
				}
			}
		}
		online, stopped, metrics := h.agentStatus(d.ID)
		caps := []string{}
		_ = json.Unmarshal([]byte(d.CapsJSON), &caps)
		if caps == nil {
			caps = []string{}
		}
		m := map[string]any{
			"id": d.ID, "name": d.Name, "kind": "device", "disabled": d.Disabled,
			"sign": sg, "online": online, "stopped": stopped,
			"os": d.OS, "display": d.Display, "capabilities": caps,
		}
		if metrics.hasInfo {
			m["agent_version"] = metrics.version
			m["cpu"] = metrics.cpu
			m["mem_used"] = metrics.memUsed
			m["mem_total"] = metrics.memTotal
		}
		if sg.Warning != "" {
			m["warning"] = sg.Warning
		}
		if d.LastSeen.Valid && d.LastSeen.Int64 > 0 {
			m["last_seen_at"] = rfc(d.LastSeen.Int64)
		} else {
			m["last_seen_at"] = nil
		}
		items = append(items, m)
	}
	return items
}

func findDeviceRecord(records []deviceRecord, id string) (deviceRecord, bool) {
	for _, d := range records {
		if d.ID == id {
			return d, true
		}
	}
	return deviceRecord{}, false
}

// onlineWithin は last_seen_at が一定秒数以内かを返す (directory と同じ 300 秒基準)。
func onlineWithin(lastSeen sql.NullInt64, now time.Time, windowSec int64) bool {
	return lastSeen.Valid && lastSeen.Int64 > 0 && (now.Unix()-lastSeen.Int64) <= windowSec
}
