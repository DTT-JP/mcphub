package main

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

// ---- 引数の振り分け ----

func TestParseRouteRawAPI(t *testing.T) {
	cases := []struct {
		args    []string
		method  string
		path    string
		body    string
		ifMatch string
	}{
		{[]string{"GET", "/api/admin/principals"}, "GET", "/api/admin/principals", "", ""},
		{[]string{"get", "/api/admin/settings"}, "GET", "/api/admin/settings", "", ""},
		{[]string{"POST", "/api/admin/pairing/approve", `{"code":"ABCD"}`, `"1"`}, "POST", "/api/admin/pairing/approve", `{"code":"ABCD"}`, `"1"`},
		{[]string{"PUT", "/api/admin/principals/x", `{"disabled":true}`, `"3"`}, "PUT", "/api/admin/principals/x", `{"disabled":true}`, `"3"`},
		{[]string{"delete", "/api/admin/principals/x"}, "DELETE", "/api/admin/principals/x", "", ""},
		{[]string{"PATCH", "/api/v1/whatever"}, "PATCH", "/api/v1/whatever", "", ""},
	}
	for _, c := range cases {
		r, err := parseRoute(c.args)
		if err != nil {
			t.Fatalf("parseRoute(%v) エラー: %v", c.args, err)
		}
		if r.cmd != "raw" || r.method != c.method || r.path != c.path || r.body != c.body || r.ifMatch != c.ifMatch {
			t.Errorf("parseRoute(%v) = %+v, want raw %s %s body=%q ifmatch=%q", c.args, r, c.method, c.path, c.body, c.ifMatch)
		}
	}
	for _, bad := range [][]string{{"GET"}, {"POST", "/api/x", "{}", `"1"`, "extra"}} {
		if _, err := parseRoute(bad); err == nil {
			t.Errorf("parseRoute(%v) はエラーのはず", bad)
		}
	}
}

func TestParseRouteCommands(t *testing.T) {
	cases := []struct {
		args []string
		cmd  string
		rest []string
	}{
		{[]string{}, "tui-or-help", nil},
		{[]string{"tui"}, "tui", nil},
		{[]string{"help"}, "help", nil},
		{[]string{"-h"}, "help", nil},
		{[]string{"--help"}, "help", nil},
		{[]string{"version"}, "version", nil},
		{[]string{"-version"}, "version", nil},
		{[]string{"--version"}, "version", nil},
		{[]string{"register", "https://h", "CODE", "my-pc"}, "register", []string{"https://h", "CODE", "my-pc"}},
		{[]string{"pair", "https://h", "phone"}, "pair", []string{"https://h", "phone"}},
		{[]string{"upload", "file.bin"}, "upload", []string{"file.bin"}},
		{[]string{"download", "fid", "out.bin"}, "download", []string{"fid", "out.bin"}},
		{[]string{"push", "pc1", `C:\a`}, "push", []string{"pc1", `C:\a`}},
		{[]string{"pull", "pc1", "fid", `C:\a`}, "pull", []string{"pc1", "fid", `C:\a`}},
		{[]string{"status"}, "status", nil},
		{[]string{"approve", "abcd1234"}, "approve", []string{"abcd1234"}},
		{[]string{"devices"}, "devices", nil},
		{[]string{"device", "rm", "pc1"}, "device", []string{"rm", "pc1"}},
		{[]string{"clients"}, "clients", nil},
		{[]string{"client", "rm", "old"}, "client", []string{"rm", "old"}},
		{[]string{"ai", "add", "claude"}, "ai", []string{"add", "claude"}},
		{[]string{"ai", "rm", "claude"}, "ai", []string{"rm", "claude"}},
		{[]string{"grants", "claude"}, "grants", []string{"claude"}},
		{[]string{"grant", "claude", "pc-view"}, "grant", []string{"claude", "pc-view"}},
		{[]string{"approvals"}, "approvals", nil},
		{[]string{"allow", "abc"}, "allow", []string{"abc"}},
		{[]string{"deny", "abc"}, "deny", []string{"abc"}},
		{[]string{"audit", "30"}, "audit", []string{"30"}},
		{[]string{"stops"}, "stops", nil},
		{[]string{"stop", "all", "庭工事"}, "stop", []string{"all", "庭工事"}},
		{[]string{"resume", "sid"}, "resume", []string{"sid"}},
	}
	for _, c := range cases {
		r, err := parseRoute(c.args)
		if err != nil {
			t.Fatalf("parseRoute(%v) エラー: %v", c.args, err)
		}
		if r.cmd != c.cmd {
			t.Errorf("parseRoute(%v).cmd = %q, want %q", c.args, r.cmd, c.cmd)
		}
		if len(r.args) != len(c.rest) {
			t.Errorf("parseRoute(%v).args = %v, want %v", c.args, r.args, c.rest)
			continue
		}
		for i := range c.rest {
			if r.args[i] != c.rest[i] {
				t.Errorf("parseRoute(%v).args = %v, want %v", c.args, r.args, c.rest)
			}
		}
	}
	if _, err := parseRoute([]string{"nope"}); err == nil || !strings.Contains(err.Error(), "不明なコマンド") {
		t.Errorf("未知のコマンドのエラー = %v", err)
	}
}

// ---- 名前か ID の解決 ----

func testPrincipals() []Principal {
	return []Principal{
		{ID: "id-pc1", Name: "pc1", Kind: "device"},
		{ID: "id-pc2", Name: "PC1", Kind: "device"},
		{ID: "id-ai", Name: "claude", Kind: "ai"},
		{ID: "id-admin", Name: "owner", Kind: "admin"},
	}
}

func TestResolvePrincipal(t *testing.T) {
	ps := testPrincipals()
	// ID の完全一致
	if p, err := resolvePrincipal(ps, "id-ai"); err != nil || p.Name != "claude" {
		t.Errorf("ID一致: %+v %v", p, err)
	}
	// 名前の一意な一致 (大文字小文字を無視)
	if p, err := resolvePrincipal(ps, "CLAUDE"); err != nil || p.ID != "id-ai" {
		t.Errorf("名前一致: %+v %v", p, err)
	}
	// 名前が複数に一致 → 候補の ID と ID 指定の案内
	_, err := resolvePrincipal(ps, "pc1")
	if err == nil {
		t.Fatal("同名2件はエラーのはず")
	}
	for _, want := range []string{"複数", "id-pc1", "id-pc2", "ID で指定"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("曖昧エラーに %q がない: %v", want, err)
		}
	}
	// 見つからない
	if _, err := resolvePrincipal(ps, "missing"); err == nil {
		t.Error("存在しない名前はエラーのはず")
	}
	// 空
	if _, err := resolvePrincipal(ps, "  "); err == nil {
		t.Error("空はエラーのはず")
	}
	// 種類を絞る: AI 名を device として引くと種類違いが分かる
	if _, err := resolveDevice(ps, "claude"); err == nil || !strings.Contains(err.Error(), "AI") {
		t.Errorf("種類違いのエラー = %v", err)
	}
	if p, err := resolveDevice(ps, "id-pc1"); err != nil || p.Name != "pc1" {
		t.Errorf("device 解決: %+v %v", p, err)
	}
	if p, err := resolveAI(ps, "claude"); err != nil || p.ID != "id-ai" {
		t.Errorf("ai 解決: %+v %v", p, err)
	}
}

func TestResolveClientApprovalStop(t *testing.T) {
	cs := []ClientInfo{{ID: "c-1", Name: "my-pc"}, {ID: "c-2", Name: "phone"}, {ID: "c-3", Name: "phone"}}
	if c, err := resolveClient(cs, "my-pc"); err != nil || c.ID != "c-1" {
		t.Errorf("client 名前: %+v %v", c, err)
	}
	if c, err := resolveClient(cs, "c-2"); err != nil || c.Name != "phone" {
		t.Errorf("client ID: %+v %v", c, err)
	}
	if _, err := resolveClient(cs, "phone"); err == nil || !strings.Contains(err.Error(), "c-2") || !strings.Contains(err.Error(), "c-3") {
		t.Errorf("client 曖昧: %v", err)
	}
	if _, err := resolveClient(cs, "none"); err == nil {
		t.Error("client 不在はエラーのはず")
	}

	as := []Approval{{ID: "ab12cd34ef56"}, {ID: "ab99zz998877"}}
	if a, err := resolveApproval(as, "ab12cd34ef56"); err != nil || a.ID != "ab12cd34ef56" {
		t.Errorf("approval 完全一致: %+v %v", a, err)
	}
	if a, err := resolveApproval(as, "ab12"); err != nil || a.ID != "ab12cd34ef56" {
		t.Errorf("approval 一意な先頭一致: %+v %v", a, err)
	}
	if _, err := resolveApproval(as, "ab"); err == nil {
		t.Error("approval 曖昧な先頭はエラーのはず")
	}
	if _, err := resolveApproval(as, "zz"); err == nil {
		t.Error("approval 不在はエラーのはず")
	}

	ss := []Stop{{ID: "st-aaa111"}, {ID: "st-bbb222"}}
	if s, err := resolveStop(ss, "st-b"); err != nil || s.ID != "st-bbb222" {
		t.Errorf("stop 先頭一致: %+v %v", s, err)
	}
	if _, err := resolveStop(ss, "st-"); err == nil {
		t.Error("stop 曖昧はエラーのはず")
	}
	if s, err := resolveStop(ss, "st-aaa111"); err != nil || s.ID != "st-aaa111" {
		t.Errorf("stop 完全一致: %+v %v", s, err)
	}
}

// ---- プリセットと権限の合成 ----

func TestPresetExpansion(t *testing.T) {
	want := map[string][]string{
		"pc-view": {"device.view", "screen.view"},
		"pc-full": {"device.view", "screen.view", "input.control", "cmd.run", "file.read", "file.write", "file.delete"},
		"files":   {"file.read", "file.write", "file.delete"},
		"mail":    {"mail.use"},
		"none":    {},
		"all":     allPermissions,
	}
	for name, perms := range want {
		got, isPreset, err := grantSpec(name)
		if err != nil || !isPreset {
			t.Fatalf("grantSpec(%q) = %v %v %v", name, got, isPreset, err)
		}
		if len(got) != len(perms) {
			t.Errorf("%s の展開 = %v, want %v", name, got, perms)
			continue
		}
		for i := range perms {
			if got[i] != perms[i] {
				t.Errorf("%s の展開 = %v, want %v", name, got, perms)
			}
		}
	}
	// 大文字小文字は無視
	if p, ok := presetByName("PC-VIEW"); !ok || p.Name != "pc-view" {
		t.Errorf("presetByName 大文字 = %+v %v", p, ok)
	}
	// 明示の権限列
	got, isPreset, err := grantSpec("file.read, file.write,file.read")
	if err != nil || isPreset || len(got) != 2 || got[0] != "file.read" || got[1] != "file.write" {
		t.Errorf("grantSpec(明示) = %v %v %v", got, isPreset, err)
	}
	if _, _, err := grantSpec("file.read,make.coffee"); err == nil || !strings.Contains(err.Error(), "make.coffee") {
		t.Errorf("不明な権限のエラー = %v", err)
	}
	if _, _, err := grantSpec(" , "); err == nil {
		t.Error("空の指定はエラーのはず")
	}
}

func TestBuildGrantsMergeAndReplace(t *testing.T) {
	current := []Grant{
		{Permission: "file.read", Effect: "allow"},
		{Permission: "file.write", Effect: "deny"},
		{Permission: "cmd.run", Effect: "allow", PathPrefix: `C:\work`},
		{Permission: "mail.use", Effect: "approve"},
	}
	// マージ: 条件なし deny は許可で上書きできるよう外し、条件付きや他の権限はそのまま。screen.view を追加。
	got := buildGrants(current, []string{"file.write", "screen.view", "file.read"}, false)
	has := func(gs []Grant, perm, effect, prefix string) bool {
		for _, g := range gs {
			if g.Permission == perm && g.Effect == effect && g.PathPrefix == prefix {
				return true
			}
		}
		return false
	}
	if !has(got, "file.read", "allow", "") {
		t.Error("file.read の許可が残っていない")
	}
	if !has(got, "file.write", "allow", "") || has(got, "file.write", "deny", "") {
		t.Errorf("file.write が許可で上書きされていない: %+v", got)
	}
	if !has(got, "screen.view", "allow", "") {
		t.Error("screen.view の許可が追加されていない")
	}
	if !has(got, "cmd.run", "allow", `C:\work`) {
		t.Error("条件付きの cmd.run が消えた")
	}
	if !has(got, "mail.use", "approve", "") {
		t.Error("関係のない mail.use が消えた")
	}
	if len(got) != 5 {
		t.Errorf("マージ結果 = %d 件, want 5: %+v", len(got), got)
	}
	// 同じ権限をもう一度付けても重複しない
	again := buildGrants(got, []string{"file.read", "screen.view"}, false)
	if len(again) != len(got) {
		t.Errorf("重複が増えた: %d -> %d", len(got), len(again))
	}

	// 置き換え: 指定の許可だけ (順番も指定どおり)
	rep := buildGrants(current, []string{"mail.use", "screen.view"}, true)
	if len(rep) != 2 || rep[0].Permission != "mail.use" || rep[1].Permission != "screen.view" ||
		rep[0].Effect != "allow" || rep[1].Effect != "allow" {
		t.Errorf("置き換え = %+v", rep)
	}
	// 置き換えで空 (none)
	if none := buildGrants(current, nil, true); len(none) != 0 {
		t.Errorf("none の置き換え = %+v", none)
	}
	// マージでは条件なし approve も外れて許可になる
	approve := []Grant{{Permission: "mail.use", Effect: "approve"}}
	if got := buildGrants(approve, []string{"mail.use"}, false); len(got) != 1 || got[0].Effect != "allow" {
		t.Errorf("承認必須の置き換え = %+v", got)
	}
}

func TestCheckboxSync(t *testing.T) {
	current := []Grant{
		{Permission: "file.read", Effect: "allow"},
		{Permission: "file.write", Effect: "deny"},
		{Permission: "cmd.run", Effect: "allow", PathPrefix: `C:\work`},
		{Permission: "mail.use", Effect: "approve"},
	}
	checked := checkboxState(current)
	if !checked["file.read"] || checked["mail.use"] || checked["cmd.run"] {
		t.Errorf("checkboxState = %v", checked)
	}
	if !hasExtraGrant(current, "file.write") || !hasExtraGrant(current, "cmd.run") || hasExtraGrant(current, "file.read") {
		t.Error("hasExtraGrant が正しくない")
	}
	next := syncCheckboxGrants(current, map[string]bool{"screen.view": true, "file.write": true})
	// 条件なしの許可(file.read)は消え、チェックした screen.view と file.write の許可が付く。extra は残る。
	gotAllow := map[string]bool{}
	extras := 0
	for _, g := range next {
		if isSimpleAllow(g) {
			gotAllow[g.Permission] = true
		} else {
			extras++
		}
	}
	if gotAllow["file.read"] || !gotAllow["screen.view"] || !gotAllow["file.write"] {
		t.Errorf("syncCheckboxGrants の単純許可 = %v", gotAllow)
	}
	if extras != 3 {
		t.Errorf("extra が %d 件, want 3: %+v", extras, next)
	}
}

// ---- 表示の小さな道具 ----

func TestTableAndFormatHelpers(t *testing.T) {
	lines := formatRows([]string{"名前", "状態"}, [][]string{{"あいう", "有効"}, {"ab", "無効"}})
	if len(lines) != 4 {
		t.Fatalf("formatRows の行数 = %d", len(lines))
	}
	// 「あいう」(全角3=幅6) が最長 → 2列目の開始桁 (表示幅) がそろう
	p2 := strings.TrimSuffix(lines[2], "有効")
	p3 := strings.TrimSuffix(lines[3], "無効")
	if runewidth.StringWidth(p2) != runewidth.StringWidth(p3) {
		t.Errorf("全角幅で桁がそろっていない:\n%q\n%q", lines[2], lines[3])
	}
	if runewidth.StringWidth(p2) != runewidth.StringWidth("あいう")+2 {
		t.Errorf("2列目の開始幅 = %d", runewidth.StringWidth(p2))
	}
	if truncateWidth("あいうえお", 5) != "あい…" {
		t.Errorf("truncateWidth = %q", truncateWidth("あいうえお", 5))
	}
	if truncateWidth("abc", 10) != "abc" {
		t.Errorf("truncateWidth 短い = %q", truncateWidth("abc", 10))
	}
	if got := apiErrSummary(409, []byte(`{"code":"conflict","message":"最後の1台です"}`)); !strings.Contains(got, "最後の1台です") || !strings.Contains(got, "409") {
		t.Errorf("apiErrSummary = %q", got)
	}
	err := newAPIError(412, []byte(`{"code":"precondition_failed","message":"他で更新されています"}`))
	if statusOf(err) != 412 {
		t.Errorf("statusOf = %d", statusOf(err))
	}
	if statusOf(errString("x")) != 0 {
		t.Error("apiError 以外は 0 のはず")
	}
	if fmtTime("") != "-" {
		t.Errorf("fmtTime(\"\") = %q", fmtTime(""))
	}
	if got := fmtTime("2026-12-26T00:00:00Z"); len(got) != len("2026-12-26 09:00") && len(got) != len("2026-12-26 00:00") {
		t.Errorf("fmtTime = %q", got)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestHelpText(t *testing.T) {
	h := helpText()
	for _, want := range []string{
		"shubctl status", "shubctl approve", "shubctl devices",
		"shubctl device disable", "shubctl device enable", "shubctl device rm",
		"shubctl ai add", "shubctl ai token", "shubctl ai rm",
		"shubctl grants", "shubctl grant", "shubctl approvals", "shubctl allow", "shubctl deny",
		"shubctl audit", "shubctl clients", "shubctl client rm",
		"pc-view", "pc-full", "files", "mail", "none",
		"device.view", "screen.view", "input.control", "file.read", "file.write", "file.delete",
		"cmd.run", "cmd.admin", "mail.use", "ai.invoke",
		"shubctl register", "shubctl pair", "shubctl upload", "shubctl download", "shubctl push", "shubctl pull",
		"smcphub recover", "reauth_required", "x/Delete 抹消", "? ヘルプ",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("ヘルプに %q がない", want)
		}
	}
}

// ---- TUI モデル ----

func keyMsg(s string) tea.KeyMsg {
	switch s {
	case "tab":
		return tea.KeyMsg{Type: tea.KeyTab}
	case "shift+tab":
		return tea.KeyMsg{Type: tea.KeyShiftTab}
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEsc}
	case "up":
		return tea.KeyMsg{Type: tea.KeyUp}
	case "down":
		return tea.KeyMsg{Type: tea.KeyDown}
	case "left":
		return tea.KeyMsg{Type: tea.KeyLeft}
	case "right":
		return tea.KeyMsg{Type: tea.KeyRight}
	case "delete":
		return tea.KeyMsg{Type: tea.KeyDelete}
	case "backspace":
		return tea.KeyMsg{Type: tea.KeyBackspace}
	case " ":
		return tea.KeyMsg{Type: tea.KeySpace}
	default:
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
	}
}

func press(m *tuiModel, s string) tea.Cmd {
	_, cmd := m.Update(keyMsg(s))
	return cmd
}

func newTestModel() *tuiModel {
	st := &state{URL: "https://hub.example.com", ClientID: "client-1"}
	m := newTUIModel(st)
	m.width, m.height = 100, 30
	m.principals = []Principal{
		{ID: "id-pc1", Name: "pc1", Kind: "device"},
		{ID: "id-pc2", Name: "pc2", Kind: "device", Disabled: true},
		{ID: "id-ai", Name: "claude", Kind: "ai"},
		{ID: "id-admin", Name: "owner", Kind: "admin"},
	}
	m.clients = []ClientInfo{{ID: "client-1", Name: "my-pc"}, {ID: "client-2", Name: "old-pc"}}
	m.approvals = []Approval{{ID: "ap-1", RequesterID: "id-ai", Permissions: []string{"file.write"}, Summary: "C:\\work\\a.txt"}}
	m.stops = []Stop{{ID: "st-1", Scope: "permission", Target: "file.write"}}
	m.grantTargetID = "id-ai"
	m.grantGrants = []Grant{{Permission: "file.read", Effect: "allow"}}
	m.grantChecked = checkboxState(m.grantGrants)
	m.grantETag = `"1"`
	m.status = ""
	return m
}

func TestTUIKeyNavigation(t *testing.T) {
	m := newTestModel()
	if m.scr != scrStatus {
		t.Fatalf("初期画面 = %v", m.scr)
	}
	// Tab で次の画面へ (読み込みコマンドが返る)
	if cmd := press(m, "tab"); cmd == nil {
		t.Error("Tab で読み込みコマンドが返らない")
	}
	if m.scr != scrDevices {
		t.Errorf("Tab 後の画面 = %v, want scrDevices", m.scr)
	}
	m.loading = false
	// 数字キーで直接 (v0.2.2 #40: 14 タブ。3=操作, 4=AI, 9=権限)
	press(m, "3")
	if m.scr != scrOps {
		t.Errorf("3 キー後の画面 = %v", m.scr)
	}
	m.loading = false
	press(m, "4")
	if m.scr != scrAI {
		t.Errorf("4 キー後の画面 = %v", m.scr)
	}
	m.loading = false
	// 矢印で左右
	press(m, "right")
	if m.scr != scrMail {
		t.Errorf("→ の画面 = %v", m.scr)
	}
	m.loading = false
	press(m, "left")
	if m.scr != scrAI {
		t.Errorf("← の画面 = %v", m.scr)
	}
	m.loading = false
	// Shift+Tab で逆戻り
	press(m, "shift+tab")
	if m.scr != scrOps {
		t.Errorf("Shift+Tab の画面 = %v", m.scr)
	}
	m.loading = false
	press(m, "shift+tab")
	if m.scr != scrDevices {
		t.Errorf("Shift+Tab 2回の画面 = %v", m.scr)
	}
	m.loading = false
	// 9 → 承認待ち、8 → 権限、7 → 共有ファイル、1 → 概要
	press(m, "9")
	if m.scr != scrApprovals {
		t.Errorf("9 キー後の画面 = %v", m.scr)
	}
	m.loading = false
	press(m, "8")
	if m.scr != scrGrants {
		t.Errorf("8 キー後の画面 = %v", m.scr)
	}
	m.loading = false
	press(m, "7")
	if m.scr != scrFiles {
		t.Errorf("7 キー後の画面 = %v", m.scr)
	}
	m.loading = false
	press(m, "1")
	if m.scr != scrStatus {
		t.Errorf("1 キー後の画面 = %v", m.scr)
	}
	m.loading = false

	// カーソル移動と端の丸め
	press(m, "2")
	m.loading = false
	press(m, "j")
	if m.cursor[scrDevices] != 1 {
		t.Errorf("j 後のカーソル = %d", m.cursor[scrDevices])
	}
	press(m, "j") // 端で止まる
	if m.cursor[scrDevices] != 1 {
		t.Errorf("端のカーソル = %d", m.cursor[scrDevices])
	}
	press(m, "k")
	press(m, "k")
	if m.cursor[scrDevices] != 0 {
		t.Errorf("k 後のカーソル = %d", m.cursor[scrDevices])
	}
	// r で再読み込み
	if cmd := press(m, "r"); cmd == nil || !m.loading {
		t.Error("r で再読み込みされない")
	}
	m.loading = false
	// q で終了
	if _, cmd := m.Update(keyMsg("q")); cmd == nil {
		t.Error("q で終了コマンドが返らない")
	}
}

func TestTUIHelpToggle(t *testing.T) {
	m := newTestModel()
	if cmd := press(m, "?"); cmd != nil {
		t.Error("? でコマンドは返らないはず")
	}
	if !m.helpOpen {
		t.Fatal("? でヘルプが開かない")
	}
	// ヘルプ中の Tab は画面を変えない
	press(m, "tab")
	if m.scr != scrStatus || !m.helpOpen {
		t.Error("ヘルプ中に画面が変わった")
	}
	// ↓ でスクロール
	press(m, "down")
	if m.helpScroll != 1 {
		t.Errorf("ヘルプのスクロール = %d, want 1", m.helpScroll)
	}
	press(m, "up")
	if m.helpScroll != 0 {
		t.Errorf("ヘルプのスクロール = %d, want 0", m.helpScroll)
	}
	// ヘルプ表示が空でない
	v := m.View()
	if !strings.Contains(v, "ヘルプ") || !strings.Contains(v, "shubctl v"+Version) {
		t.Error("ヘルプ画面の表示がおかしい")
	}
	// ? でもう一度押すと閉じる
	press(m, "?")
	if m.helpOpen {
		t.Error("? でヘルプが閉じない")
	}
	// Esc でも閉じる
	press(m, "?")
	press(m, "esc")
	if m.helpOpen {
		t.Error("Esc でヘルプが閉じない")
	}
}

func TestTUIDeviceDeleteAndConfirm(t *testing.T) {
	m := newTestModel()
	m.scr = scrDevices
	press(m, "x")
	if m.confirm == nil || m.confirm.action != "device.delete" || m.confirm.id != "id-pc1" {
		t.Fatalf("x で抹消の確認が出ない: %+v", m.confirm)
	}
	if !strings.Contains(m.confirm.message, "完全に抹消") || !strings.Contains(m.confirm.message, "トークン・権限・登録情報") {
		t.Errorf("確認メッセージ = %q", m.confirm.message)
	}
	if !strings.Contains(m.View(), "完全に抹消") || !strings.Contains(m.View(), "y = 実行する") {
		t.Error("確認ダイアログが表示されない")
	}
	// n で取り消し
	if cmd := press(m, "n"); cmd != nil || m.confirm != nil {
		t.Error("n で確認が閉じない")
	}
	// もう一度 x → y で実行コマンド
	press(m, "x")
	if cmd := press(m, "y"); cmd == nil || m.confirm != nil || !m.loading {
		t.Error("y で実行コマンドが返らない")
	}
	// Delete キーでも確認が出る (pc2 を選ぶ)
	m.loading = false
	m.cursor[scrDevices] = 1
	press(m, "delete")
	if m.confirm == nil || m.confirm.id != "id-pc2" {
		t.Fatalf("Delete で確認が出ない: %+v", m.confirm)
	}
	press(m, "n")

	// e: 有効な PC は確認してから無効化
	m.cursor[scrDevices] = 0
	press(m, "e")
	if m.confirm == nil || m.confirm.action != "device.disable" {
		t.Fatalf("有効な PC の e は確認のはず: %+v", m.confirm)
	}
	press(m, "n")
	// 無効な PC は確認なしで有効に戻す
	m.cursor[scrDevices] = 1
	if cmd := press(m, "e"); cmd == nil {
		t.Error("無効な PC の e でコマンドが返らない")
	}
	m.loading = false
	// a: ペアリング承認の入力 → 大文字化して承認
	press(m, "a")
	if m.prompt == nil || m.prompt.action != "pairing.approve" {
		t.Fatalf("a でプロンプトが出ない: %+v", m.prompt)
	}
	press(m, "abcd1234")
	if m.prompt.value != "abcd1234" {
		t.Errorf("入力値 = %q", m.prompt.value)
	}
	if cmd := press(m, "enter"); cmd == nil || m.prompt != nil {
		t.Error("Enter で承認コマンドが返らない")
	}
}

func TestTUIAIAndOtherTabs(t *testing.T) {
	m := newTestModel()
	m.scr = scrAI
	press(m, "x")
	if m.confirm == nil || m.confirm.action != "ai.delete" || m.confirm.id != "id-ai" {
		t.Fatalf("AI の x で抹消確認が出ない: %+v", m.confirm)
	}
	if !strings.Contains(m.confirm.message, "完全に抹消") {
		t.Errorf("AI 抹消メッセージ = %q", m.confirm.message)
	}
	press(m, "n")
	press(m, "e")
	if m.confirm == nil || m.confirm.action != "ai.disable" {
		t.Fatalf("AI の e で確認が出ない: %+v", m.confirm)
	}
	press(m, "n")
	press(m, "n")
	if m.prompt == nil || m.prompt.action != "ai.add" {
		t.Fatalf("n で AI 追加プロンプトが出ない: %+v", m.prompt)
	}
	press(m, "esc")
	press(m, "t")
	if m.prompt == nil || m.prompt.action != "ai.token" || m.prompt.id != "id-ai" {
		t.Fatalf("t でトークンプロンプトが出ない: %+v", m.prompt)
	}
	press(m, "esc")

	// 承認待ち
	m.scr = scrApprovals
	press(m, "a")
	if m.confirm == nil || m.confirm.action != "approval.allow" {
		t.Fatalf("a で許可の確認が出ない: %+v", m.confirm)
	}
	press(m, "n")
	press(m, "d")
	if m.confirm == nil || m.confirm.action != "approval.deny" {
		t.Fatalf("d で拒否の確認が出ない: %+v", m.confirm)
	}
	press(m, "n")

	// 端末 (設定・端末・セッション タブの「端末」サブ画面)
	m.scr = scrSettings
	m.settingsView = 1
	press(m, "x")
	if m.confirm == nil || m.confirm.action != "client.delete" || m.confirm.id != "client-1" {
		t.Fatalf("クライアント削除の確認が出ない: %+v", m.confirm)
	}
	press(m, "n")
	m.settingsView = 0

	// 緊急停止: 一覧から解除、n で追加候補
	m.scr = scrStops
	press(m, "d")
	if m.confirm == nil || m.confirm.action != "stop.delete" || m.confirm.id != "st-1" {
		t.Fatalf("停止解除の確認が出ない: %+v", m.confirm)
	}
	press(m, "n")
	press(m, "n")
	if !m.stopAdd {
		t.Fatal("n で停止追加の候補が出ない")
	}
	cands := m.stopCandidates()
	// 先頭は all、そのあと admin 以外の主体、最後に権限
	if cands[0].scope != "all" {
		t.Errorf("候補の先頭 = %+v", cands[0])
	}
	foundDev, foundPerm := false, false
	for _, c := range cands {
		if c.scope == "device" && c.target == "id-pc1" {
			foundDev = true
		}
		if c.scope == "permission" && c.target == "ai.invoke" {
			foundPerm = true
		}
		if c.target == "id-admin" {
			t.Error("管理者は停止候補に出ないはず")
		}
	}
	if !foundDev || !foundPerm {
		t.Error("候補に device / permission がない")
	}
	press(m, "down")
	press(m, "enter")
	if m.stopAdd || m.confirm == nil || m.confirm.action != "stop.create" || m.confirm.stop == nil || m.confirm.stop.Scope != "device" {
		t.Fatalf("停止追加の確認が出ない: %+v", m.confirm)
	}
	press(m, "n")
}

func TestTUIGrantsEditing(t *testing.T) {
	m := newTestModel()
	m.scr = scrGrants
	// Space でチェックを切り替え
	press(m, " ")
	if !m.grantChecked["device.view"] || !m.grantDirty {
		t.Errorf("Space でチェックが付かない: %v dirty=%v", m.grantChecked, m.grantDirty)
	}
	press(m, " ")
	if m.grantChecked["device.view"] {
		t.Error("Space でもう一度押しても消えない")
	}
	// 4つ下へ = file.write
	for range 4 {
		press(m, "down")
	}
	if m.cursor[scrGrants] != 4 || allPermissions[m.cursor[scrGrants]] != "file.write" {
		t.Fatalf("カーソル = %d (%s)", m.cursor[scrGrants], allPermissions[m.cursor[scrGrants]])
	}
	// p でプリセットを開き、1 (pc-view) を当てる
	press(m, "p")
	if !m.presetOpen {
		t.Fatal("p でプリセットが開かない")
	}
	if !strings.Contains(m.View(), "プリセットを当てる") {
		t.Error("プリセット画面が表示されない")
	}
	press(m, "1")
	if m.presetOpen || !m.grantChecked["device.view"] || !m.grantChecked["screen.view"] || m.grantChecked["file.write"] || m.grantChecked["file.read"] {
		t.Errorf("pc-view の適用後 = %v", m.grantChecked)
	}
	// プリセットの ↑↓ + Enter
	press(m, "p")
	press(m, "down")
	press(m, "down")
	press(m, "enter") // files
	if !m.grantChecked["file.read"] || m.grantChecked["device.view"] {
		t.Errorf("files の適用後 = %v", m.grantChecked)
	}
	// s で保存コマンド (ETag を自動で付ける)
	if cmd := press(m, "s"); cmd == nil || !m.loading {
		t.Error("s で保存コマンドが返らない")
	}
	// 未変更の s はコマンドなし
	m.loading = false
	m.grantDirty = false
	if cmd := press(m, "s"); cmd != nil || !strings.Contains(m.status, "変更はありません") {
		t.Errorf("未変更の s: cmd=%v status=%q", cmd, m.status)
	}
	// [ で対象の主体を切り替える (claude → owner)
	if cmd := press(m, "["); cmd == nil || m.grantTargetID != "id-admin" || !m.loading {
		t.Errorf("対象切替: cmd=%v id=%q", cmd, m.grantTargetID)
	}
	m.loading = false
	press(m, "]")
	if m.grantTargetID != "id-ai" {
		t.Errorf("] で戻らない: %q", m.grantTargetID)
	}
	// 一覧表示
	m.loading = false
	v := m.View()
	for _, want := range []string{"対象:", "claude", "device.view", "[x] file.read", "[ ] device.view"} {
		if !strings.Contains(v, want) {
			t.Errorf("権限画面に %q がない", want)
		}
	}
}

func TestTUIPINModal(t *testing.T) {
	m := newTestModel()
	reply := make(chan pinAnswer, 1)
	m.Update(pinRequestMsg{reply: reply})
	if m.pin == nil {
		t.Fatal("PIN 入力欄が開かない")
	}
	for _, r := range "123456" {
		press(m, string(r))
	}
	if m.pin.value != "123456" {
		t.Errorf("PIN 入力 = %q", m.pin.value)
	}
	if !strings.Contains(m.View(), "******") {
		t.Error("PIN が * で隠れて表示されない")
	}
	press(m, "enter")
	if m.pin != nil {
		t.Error("Enter で PIN 入力欄が閉じない")
	}
	select {
	case a := <-reply:
		if a.value != "123456" || a.err != nil {
			t.Errorf("PIN の返答 = %+v", a)
		}
	default:
		t.Error("PIN の返答がない")
	}
	// Esc でキャンセル
	reply2 := make(chan pinAnswer, 1)
	m.Update(pinRequestMsg{reply: reply2})
	press(m, "esc")
	a := <-reply2
	if a.err == nil {
		t.Error("Esc キャンセルでエラーが返らない")
	}
	if m.pin != nil {
		t.Error("Esc で PIN 入力欄が閉じない")
	}
	// 入力中は他のキーで画面が変わらない
	m.Update(pinRequestMsg{reply: make(chan pinAnswer, 1)})
	press(m, "tab")
	if m.scr != scrStatus {
		t.Error("PIN 入力中に画面が変わった")
	}
}

func TestTUITokenModal(t *testing.T) {
	m := newTestModel()
	m.Update(tokenIssuedMsg{owner: "claude (id-ai)", tokID: "tid", token: "SECRET-TOKEN-VALUE", label: "pc"})
	if m.token == nil {
		t.Fatal("トークン表示が開かない")
	}
	v := m.View()
	if !strings.Contains(v, "SECRET-TOKEN-VALUE") || !strings.Contains(v, "一度だけ") {
		t.Error("トークンが表示されない")
	}
	press(m, "x") // 任意のキーで閉じる
	if m.token != nil {
		t.Error("キーで閉じない")
	}
	if strings.Contains(m.View(), "SECRET-TOKEN-VALUE") {
		t.Error("閉じたあともトークンが表示されている")
	}
}

func TestTUIViewSmokeAllScreens(t *testing.T) {
	m := newTestModel()
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	for s := screenID(0); s < numScreens; s++ {
		m.scr = s
		v := m.View()
		if v == "" {
			t.Errorf("画面 %v の表示が空", s)
		}
		if !strings.Contains(v, "sMCPHub 管理") || !strings.Contains(v, "ログイン中: my-pc") {
			t.Errorf("画面 %v のヘッダがない", s)
		}
	}
	// 狭い画面でも落ちない
	m.width, m.height = 40, 12
	m.helpOpen = true
	if m.View() == "" {
		t.Error("狭い画面のヘルプが空")
	}
}
