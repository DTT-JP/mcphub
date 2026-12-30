// v0.2.1: 端末一覧 (/api/v1/devices) と管理ダッシュボードで共用する端末 enrichment (H4)。
package hub

import (
	"database/sql"
	"encoding/json"
	"strings"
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
		devOS, devCaps, devDisplay := h.snpDeviceProfile(d.ID, d.OS, d.Display, d.CapsJSON)
		m := map[string]any{
			"id": d.ID, "name": d.Name, "kind": "device", "disabled": d.Disabled,
			"sign": sg, "online": online, "stopped": stopped,
			"os": devOS, "display": devDisplay, "capabilities": devCaps,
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

// snpDeviceProfile synthesizes os/display/capabilities for a Suzume Node
// Protocol (SNP v0.2) device when the legacy principals columns are empty.
// SNP pairing never writes principals.os/capabilities, so briefing and
// /api/v1/devices read the node's platform and approved manifest operations
// (std.desktop.windows, std.shell.exec, ...) instead. Non-SNP devices are
// returned unchanged.
func (h *Hub) snpDeviceProfile(deviceID, curOS, curDisplay, capsJSON string) (osName string, caps []string, display string) {
	osName, display = curOS, curDisplay
	caps = []string{}
	if capsJSON != "" {
		_ = json.Unmarshal([]byte(capsJSON), &caps)
	}
	if caps == nil {
		caps = []string{}
	}
	var platform string
	if err := h.db.QueryRow(`SELECT coalesce(platform,'') FROM snp_nodes WHERE node_id=?`, deviceID).Scan(&platform); err != nil {
		return osName, caps, display
	}
	if osName == "" && platform != "" {
		osName = snpPlatformOS(platform)
	}
	if len(caps) == 0 {
		rows, err := h.db.Query(`SELECT name FROM snp_manifest_ops WHERE node_id=? AND status='approved' ORDER BY rowid`, deviceID)
		if err == nil {
			for rows.Next() {
				var name string
				if rows.Scan(&name) == nil && name != "" {
					caps = append(caps, name)
				}
			}
			rows.Close()
		}
	}
	if display == "" && len(caps) > 0 {
		display = snpDisplayFromCaps(caps)
	}
	return osName, caps, display
}

// snpPlatformOS maps snp_nodes.platform (e.g. "windows/amd64") to the legacy
// principals.os vocabulary (windows, macos, linux, android, ios).
func snpPlatformOS(platform string) string {
	p := strings.ToLower(strings.TrimSpace(platform))
	if i := strings.IndexAny(p, "/_- "); i > 0 {
		p = p[:i]
	}
	switch p {
	case "darwin", "macos":
		return "macos"
	case "windows", "linux", "android", "ios":
		return p
	}
	return p
}

// snpDisplayFromCaps derives the legacy display environment from approved SNP
// operations: any desktop/screen/input operation implies a desktop session,
// otherwise the node is headless.
func snpDisplayFromCaps(caps []string) string {
	for _, c := range caps {
		switch c {
		case "std.desktop.screenshot", "std.desktop.windows", "std.desktop.monitors",
			"std.desktop.elements", "std.desktop.window", "std.input.send", "std.input.send_screen":
			return "desktop"
		}
	}
	return "headless"
}

// snpSyncDeviceProfile mirrors the synthesized SNP profile into the legacy
// principals columns when they are still empty, so /api/admin/principals and
// other consumers that read the columns directly see the same values.
func (h *Hub) snpSyncDeviceProfile(nodeID string) {
	osName, caps, display := h.snpDeviceProfile(nodeID, "", "", "")
	if osName == "" && display == "" && len(caps) == 0 {
		return
	}
	b, _ := json.Marshal(caps)
	_, _ = h.db.Exec(`UPDATE principals SET
		os=CASE WHEN coalesce(os,'')='' THEN ? ELSE os END,
		display=CASE WHEN coalesce(display,'')='' THEN ? ELSE display END,
		capabilities=CASE WHEN coalesce(capabilities,'') IN ('','[]') THEN ? ELSE capabilities END
		WHERE id=? AND kind='device'`, osName, display, string(b), nodeID)
}
