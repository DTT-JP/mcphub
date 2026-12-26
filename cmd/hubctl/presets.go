package main

import (
	"fmt"
	"strings"
)

// allPermissions は Hub が扱う権限の全部 (internal/hub/authz.go の permissions と同じ順)。
var allPermissions = []string{
	"device.view", "screen.view", "input.control", "file.read", "file.write", "file.delete",
	"cmd.run", "cmd.admin", "call.create", "mail.use", "ai.invoke",
}

// permissionDesc は権限の短い説明 (TUIとヘルプ用)。
var permissionDesc = map[string]string{
	"device.view":   "PCの一覧・状態を見る",
	"screen.view":   "画面のスクリーンショットを見る",
	"input.control": "マウス・キーボード操作",
	"file.read":     "ファイルを読む",
	"file.write":    "ファイルを書く",
	"file.delete":   "ファイルを消す",
	"cmd.run":       "コマンドを実行する",
	"cmd.admin":     "管理者コマンド (AIでは実行時に承認必須)",
	"call.create":   "呼び出しを行う",
	"mail.use":      "Hub のメール機能を使う",
	"ai.invoke":     "外部AI (Gemini) を呼ぶ",
}

// preset は権限のよくある組み合わせ。
type preset struct {
	Name  string
	Desc  string
	Perms []string
}

var presets = []preset{
	{"pc-view", "PCの様子を見るだけ", []string{"device.view", "screen.view"}},
	{"pc-full", "PCを一通り見て操作する", []string{"device.view", "screen.view", "input.control", "cmd.run", "file.read", "file.write", "file.delete"}},
	{"files", "ファイルの読み書き・削除", []string{"file.read", "file.write", "file.delete"}},
	{"mail", "Hub のメール機能", []string{"mail.use"}},
	{"none", "権限をすべて外す", []string{}},
	{"all", "すべての権限 (11種類)", allPermissions},
}

func presetByName(name string) (preset, bool) {
	q := strings.ToLower(strings.TrimSpace(name))
	for _, p := range presets {
		if strings.ToLower(p.Name) == q {
			return p, true
		}
	}
	return preset{}, false
}

func validPermission(p string) bool {
	for _, x := range allPermissions {
		if x == p {
			return true
		}
	}
	return false
}

// parsePermList は "file.read,file.write" のような権限の列を読む。
func parsePermList(spec string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(spec, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if !validPermission(p) {
			return nil, fmt.Errorf("知らない権限です: %s\n  使える権限: %s\n  プリセット: %s", p,
				strings.Join(allPermissions, ", "), presetNames())
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("権限名かプリセットを指定してください。\n  プリセット: %s\n  権限: %s", presetNames(), strings.Join(allPermissions, ", "))
	}
	return out, nil
}

func presetNames() string {
	names := make([]string, len(presets))
	for i, p := range presets {
		names[i] = p.Name
	}
	return strings.Join(names, ", ")
}

// isSimpleAllow は「条件なしの許可」1行を表す (TUIのチェックボックスで扱える形)。
func isSimpleAllow(g Grant) bool {
	return g.Effect == "allow" && g.DeviceID == "" && g.PathPrefix == "" && g.ExpiresAt == ""
}

// buildGrants は現在の権限に perms を「許可」として加える。
// replace=true なら現在の権限を捨てて perms だけにする。
func buildGrants(current []Grant, perms []string, replace bool) []Grant {
	if replace {
		out := make([]Grant, 0, len(perms))
		for _, p := range perms {
			out = append(out, Grant{Permission: p, Effect: "allow"})
		}
		return out
	}
	out := append([]Grant{}, current...)
	done := map[string]bool{}
	for _, p := range perms {
		if done[p] {
			continue
		}
		done[p] = true
		has := false
		for _, g := range out {
			if g.Permission == p && isSimpleAllow(g) {
				has = true
				break
			}
		}
		if has {
			continue
		}
		// 同じ権限に条件なしの拒否・承認必須があると、後から足す許可が効かないので外す。
		kept := make([]Grant, 0, len(out)+1)
		for _, g := range out {
			if g.Permission == p && g.DeviceID == "" && g.PathPrefix == "" && g.ExpiresAt == "" && g.Effect != "allow" {
				continue
			}
			kept = append(kept, g)
		}
		out = append(kept, Grant{Permission: p, Effect: "allow"})
	}
	return out
}

// checkboxState は条件なしの許可がある権限を true にする。
func checkboxState(grants []Grant) map[string]bool {
	m := map[string]bool{}
	for _, g := range grants {
		if isSimpleAllow(g) {
			m[g.Permission] = true
		}
	}
	return m
}

// hasExtraGrant はチェックボックスで表せない設定 (条件付きや拒否・承認必須) があるか。
func hasExtraGrant(grants []Grant, perm string) bool {
	for _, g := range grants {
		if g.Permission == perm && !isSimpleAllow(g) {
			return true
		}
	}
	return false
}

// syncCheckboxGrants は TUI のチェック状態を権限一覧に反映する。
// 条件付き・拒否・承認必須の設定はそのまま残し、条件なしの許可だけをチェックに合わせる。
func syncCheckboxGrants(current []Grant, checked map[string]bool) []Grant {
	out := []Grant{}
	for _, g := range current {
		if isSimpleAllow(g) {
			continue
		}
		out = append(out, g)
	}
	for _, p := range allPermissions {
		if checked[p] {
			out = append(out, Grant{Permission: p, Effect: "allow"})
		}
	}
	return out
}
