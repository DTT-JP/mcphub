// 権限チェックはこのファイルだけで行う。/api と /mcp の両方がここを通る。
package hub

import (
	"database/sql"
	"path"
	"slices"
	"strings"
)

type Decision int

const (
	Deny Decision = iota
	Allow
	NeedApproval
)

var permissions = []string{"device.view", "screen.view", "input.control", "file.read", "file.write", "file.delete",
	"cmd.run", "cmd.admin", "call.create", "mail.use", "ai.invoke"}

// 仕様3の初期値。ここにないものは拒否。admin(Owner)は全権限を初期許可(無効化・緊急停止・明示拒否が優先)。
var defaults = map[string][]string{
	"admin": permissions,
	"human": {"device.view", "call.create", "mail.use"},
	"ai":    {"mail.use"},
}

type Principal struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Disabled bool   `json:"disabled"`
}

type Access struct {
	Permission string
	DeviceID   string
	Path       string
}

// Authorize は全主体に権限があるときだけ許可する。
// AIが別のAIに依頼した場合は、実行役と依頼元の両方を渡す。
func (h *Hub) Authorize(a Access, subjects ...Principal) Decision {
	result := Deny
	for i, p := range subjects {
		d := h.decide(p, a)
		h.audit(p.ID, a.Permission, a.DeviceID, d != Deny, "")
		switch {
		case d == Deny:
			return Deny
		case i == 0 || d == NeedApproval:
			result = d
		}
	}
	return result
}

func (h *Hub) decide(p Principal, a Access) Decision {
	if !slices.Contains(permissions, a.Permission) {
		return Deny
	}
	if a.Path != "" {
		var ok bool
		if a.Path, ok = cleanPath(a.Path); !ok {
			return Deny
		}
	}
	// (1) 無効化・緊急停止・表札の禁止。読み取れないときは拒否。
	var disabled bool
	if h.db.QueryRow(`SELECT disabled FROM principals WHERE id=?`, p.ID).Scan(&disabled) != nil || disabled {
		return Deny
	}
	var n int
	err := h.db.QueryRow(`SELECT count(*) FROM stops WHERE scope='all'
		OR (scope='principal' AND target=?) OR (scope='device' AND target=?) OR (scope='permission' AND target IN(?,?))`,
		p.ID, a.DeviceID, a.Permission, stopAlias(a.Permission)).Scan(&n)
	if err != nil || n > 0 {
		return Deny
	}
	// 表札の禁止は、出した本人以外のAIだけを止める(人間には警告を出す。sign.go)
	if p.Kind == "ai" && a.DeviceID != "" && a.Permission != "device.view" {
		err = h.db.QueryRow(`SELECT count(*) FROM signs WHERE device_id=? AND state='forbidden'
			AND set_by<>? AND (expires_at IS NULL OR expires_at>?)`, a.DeviceID, p.ID, h.now().Unix()).Scan(&n)
		if err != nil || n > 0 {
			return Deny
		}
	}
	// (2)(3) 付与。パスがより深い(子の)指定が優先。
	g := h.match(p, a.Permission, a)
	if a.Permission == "file.delete" {
		w := h.match(p, "file.write", a)
		switch {
		case g.effect == "": // 削除の指定がない範囲は書き込みに従い、AIは承認必須
			if g = w; g.effect == "allow" && p.Kind == "ai" {
				return NeedApproval
			}
		case w.effect == "deny" && w.depth > g.depth: // 子で書き込み禁止なら削除も禁止
			return Deny
		}
	}
	switch g.effect {
	case "deny":
		return Deny
	case "approve":
		return NeedApproval
	case "allow":
		if p.Kind == "ai" && a.Permission == "cmd.admin" {
			return NeedApproval
		}
		return Allow
	}
	if slices.Contains(defaults[p.Kind], a.Permission) { // (4) 初期値
		return Allow
	}
	return Deny
}

// file.write の緊急停止は削除も止める。
func stopAlias(permission string) string {
	if permission == "file.delete" {
		return "file.write"
	}
	return permission
}

type rule struct {
	effect string // "" は該当なし
	depth  int    // パス指定の深さ。指定なしと "/" は0
}

var strength = map[string]int{"allow": 1, "approve": 2, "deny": 3}

// match は最も深いパスの指定を返す。同じ深さなら 拒否 > 承認必須 > 許可。
// 読み取れないときは拒否。
func (h *Hub) match(p Principal, permission string, a Access) rule {
	failed := rule{"deny", 1 << 30}
	rows, err := h.db.Query(`SELECT effect,device_id,path_prefix FROM grants
		WHERE principal_id=? AND permission=? AND (expires_at IS NULL OR expires_at>?)`,
		p.ID, permission, h.now().Unix())
	if err != nil {
		return failed
	}
	defer rows.Close()
	var best rule
	for rows.Next() {
		var effect string
		var device, prefix sql.NullString
		if rows.Scan(&effect, &device, &prefix) != nil {
			return failed
		}
		if device.String != "" && device.String != a.DeviceID {
			continue
		}
		depth := 0
		if prefix.String != "" {
			clean, ok := cleanPath(prefix.String)
			if !ok {
				return failed
			}
			if clean != "/" {
				// Windowsは大文字小文字を区別しないので、付け合わせは全部大文字小文字を無視する
				if !under(a.Path, clean, true) {
					continue
				}
				depth = len(strings.Split(strings.Trim(clean, "/"), "/"))
			}
		}
		if depth > best.depth || best.effect == "" || (depth == best.depth && strength[effect] > strength[best.effect]) {
			best = rule{effect, depth}
		}
	}
	if rows.Err() != nil {
		return failed
	}
	return best
}

// cleanPath は区切りを / にそろえる。".." を含むパスは受け付けない。
func cleanPath(s string) (string, bool) {
	s = strings.ReplaceAll(s, `\`, "/")
	if s == "" || slices.Contains(strings.Split(s, "/"), "..") {
		return "", false
	}
	return path.Clean(s), true
}

func under(p, prefix string, fold bool) bool {
	if p == "" {
		return false
	}
	if fold {
		p, prefix = strings.ToLower(p), strings.ToLower(prefix)
	}
	return p == prefix || strings.HasPrefix(p, strings.TrimSuffix(prefix, "/")+"/")
}

// isStopped は主体・端末・権限のいずれかが緊急停止中かを確認する。
func (h *Hub) isStopped(p Principal, a Access) bool {
	var n int
	if a.DeviceID != "" {
		err := h.db.QueryRow(`SELECT count(*) FROM stops WHERE scope='all'
			OR (scope='principal' AND target=?) OR (scope='device' AND target=?) OR (scope='permission' AND target IN(?,?))`,
			p.ID, a.DeviceID, a.Permission, stopAlias(a.Permission)).Scan(&n)
		return err == nil && n > 0
	}
	err := h.db.QueryRow(`SELECT count(*) FROM stops WHERE scope='all'
		OR (scope='principal' AND target=?) OR (scope='permission' AND target IN(?,?))`,
		p.ID, a.Permission, stopAlias(a.Permission)).Scan(&n)
	return err == nil && n > 0
}

// Active は権限名のない操作(自分宛の呼び出しの取得や状態変更)用。無効化と緊急停止を確認する。
func (h *Hub) Active(p Principal) bool {
	var n int
	err := h.db.QueryRow(`SELECT (SELECT count(*) FROM principals WHERE id=? AND disabled<>0)
		+ (SELECT count(*) FROM stops WHERE scope='all' OR (scope='principal' AND target=?))`, p.ID, p.ID).Scan(&n)
	return err == nil && n == 0
}
