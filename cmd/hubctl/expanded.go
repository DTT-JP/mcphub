// v0.2.2 #40: hubctl の CLI 大幅強化 (WebUI 相当の操作)。
// 呼び出し・掲示板・共有ファイル・ガイド提案・統合ログ・設定・AI タスク・ジョブ・
// セッション・OAuth 要求・サービス再起動の各サブコマンド。すべて --json 対応。
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"net/url"
)

// splitFlags は --key value / --key=value / 真偽フラグを簡易に分ける。
// bools に挙げたキーは値なしで true (--key=false も可)。"--" 以降は位置引数。
func splitFlags(args []string, bools ...string) (pos []string, vals map[string]string, set map[string]bool, err error) {
	vals, set = map[string]string{}, map[string]bool{}
	isBool := map[string]bool{}
	for _, b := range bools {
		isBool[b] = true
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' && !(len(a) == 2 && a[1] >= '0' && a[1] <= '9') {
			name := strings.TrimLeft(a, "-")
			val, hasEq := "", false
			if k, v, ok := strings.Cut(name, "="); ok {
				name, val, hasEq = k, v, true
			}
			if name == "" {
				pos = append(pos, a)
				continue
			}
			if isBool[name] {
				if hasEq && (val == "false" || val == "0" || val == "no") {
					set[name] = false
				} else {
					set[name] = true
				}
				continue
			}
			if !hasEq {
				if i+1 >= len(args) {
					return nil, nil, nil, fmt.Errorf("オプション --%s には値が必要です（例: --%s 値）", name, name)
				}
				i++
				val = args[i]
			}
			vals[name] = val
			set[name] = true
			continue
		}
		pos = append(pos, a)
	}
	return pos, vals, set, nil
}

func splitCSV(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func intFlag(pos []string, vals map[string]string, set map[string]bool, name string, def int, hint string) (int, error) {
	raw := vals[name]
	if !set[name] || raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("--%s は正の整数で指定してください（例: --%s %d）%s", name, name, def, hint)
	}
	return n, nil
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// ---- 統合監査ログ (logs / log) ----

type logRow struct {
	ID          string         `json:"id"`
	Seq         int64          `json:"seq"`
	At          string         `json:"at"`
	Source      string         `json:"source"`
	Kind        string         `json:"kind"`
	Summary     string         `json:"summary"`
	ActorID     string         `json:"actor_id"`
	ActorName   string         `json:"actor_name"`
	ActorKind   string         `json:"actor_kind"`
	DeviceID    string         `json:"device_id"`
	DeviceName  string         `json:"device_name"`
	WindowID    string         `json:"window_id"`
	WindowTitle string         `json:"window_title"`
	WindowLabel string         `json:"window_label"`
	Allowed     bool           `json:"allowed"`
	Read        bool           `json:"read"`
	Detail      map[string]any `json:"detail"`
	Action      string         `json:"action"`
	Target      string         `json:"target"`
	Cursor      string         `json:"cursor"`
	JobID       string         `json:"job_id"`
	HasImage    bool           `json:"has_image"`
	Image       map[string]any `json:"image"`
}

type logPage struct {
	Items      []logRow `json:"items"`
	Order      string   `json:"order"`
	HasMore    bool     `json:"has_more"`
	NextBefore string   `json:"next_before"`
	Limit      int      `json:"limit"`
}

var logKindJP = map[string]string{
	"all": "すべて", "op": "PC操作", "command": "コマンド", "mail": "メール", "call": "呼び出し",
	"board": "掲示板", "file": "ファイル", "approval": "承認", "stop": "緊急停止", "security": "セキュリティ", "admin": "管理",
}

func sourceLabel(s string) string {
	if s == "audit" {
		return "監査"
	}
	return "PC"
}

func logRowWho(it logRow) string {
	if it.ActorName != "" {
		return it.ActorName
	}
	return orDash(it.ActorID)
}

func logRowDevice(it logRow) string {
	if it.DeviceName != "" {
		return it.DeviceName
	}
	return orDash(it.DeviceID)
}

func logRowResult(it logRow) string {
	if it.Allowed {
		return "OK"
	}
	return "拒否"
}

func logRowSummary(it logRow) string {
	s := it.Summary
	if it.Kind == "command" && it.Detail != nil {
		extras := []string{}
		if cwd, _ := it.Detail["cwd"].(string); cwd != "" {
			extras = append(extras, "cwd: "+cwd)
		}
		if el, _ := it.Detail["elevated"].(bool); el {
			extras = append(extras, "管理者")
		}
		if ec, ok := it.Detail["exit_code"].(float64); ok {
			extras = append(extras, fmt.Sprintf("exit %d", int(ec)))
		}
		if st, _ := it.Detail["job_state"].(string); st != "" && st != "succeeded" {
			extras = append(extras, st)
		}
		if len(extras) > 0 {
			s += " (" + strings.Join(extras, ", ") + ")"
		}
	}
	if it.Read {
		s += " [閲覧]"
	}
	return s
}

func cliLogs(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	pos, vals, set, err := splitFlags(args, "include-read")
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("使い方: hubctl logs [--kind K] [--limit N] [--actor 名前|ID] [--result ok|fail] [--q 語] [--before カーソル] [--include-read] [--json]\n  種別: all, op, command, mail, call, board, file, approval, stop, security, admin")
	}
	limit, err := intFlag(pos, vals, set, "limit", 50, "")
	if err != nil {
		return err
	}
	params := url.Values{}
	params.Set("limit", strconv.Itoa(limit))
	if v := strings.TrimSpace(vals["kind"]); v != "" {
		params.Set("kind", v)
	}
	if v := strings.TrimSpace(vals["actor"]); v != "" {
		params.Set("actor", v)
	}
	if v := strings.TrimSpace(vals["result"]); v != "" {
		params.Set("result", v)
	}
	if v := strings.TrimSpace(vals["q"]); v != "" {
		params.Set("q", v)
	}
	if v := strings.TrimSpace(vals["before"]); v != "" {
		params.Set("before", v)
	}
	if set["include-read"] {
		params.Set("include_read", "1")
	}
	b, _, err := s.api("GET", "/api/admin/logs?"+params.Encode(), nil)
	if err != nil {
		if statusOf(err) == 400 {
			return fmt.Errorf("条件が不正です: %v\n  種別は all|op|command|mail|call|board|file|approval|stop|security|admin、結果は ok|fail です", err)
		}
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var page logPage
	if json.Unmarshal(b, &page) != nil {
		return printRawJSON(b)
	}
	if len(page.Items) == 0 {
		fmt.Println("条件に合うログはありません。")
		fmt.Println("  例: hubctl logs --kind command --limit 20   /   hubctl logs --include-read")
		return nil
	}
	rows := make([][]string, len(page.Items))
	for i, it := range page.Items {
		rows[i] = []string{
			it.ID, fmtTime(it.At), logKindJP[it.Kind], logRowWho(it), logRowDevice(it),
			logRowResult(it), truncateWidth(orDash(logRowSummary(it)), 60),
		}
	}
	printTable([]string{"ID", "時刻", "種別", "実行者", "PC", "結果", "要約"}, rows)
	if page.HasMore && page.NextBefore != "" {
		fmt.Printf("\n  続き (%d件): hubctl logs --kind %s --before %s\n", page.Limit, orDash(vals["kind"]), page.NextBefore)
	}
	fmt.Println("  詳細: hubctl log <ID>   (例: hubctl log " + page.Items[0].ID + ")")
	return nil
}

func cliLog(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) != 1 {
		return errors.New("使い方: hubctl log <ID>\n  ID は `hubctl logs` の表示から選びます（audit:123 または画面ログID）。")
	}
	id := strings.TrimSpace(args[0])
	if seqStr, ok := strings.CutPrefix(id, "audit:"); ok || isAllDigits(id) {
		if !ok {
			seqStr = id
		}
		seq, err := strconv.ParseInt(seqStr, 10, 64)
		if err != nil || seq < 0 {
			return fmt.Errorf("監査ログIDが不正です: %s\n  例: hubctl log audit:12", id)
		}
		b, _, err := s.api("GET", fmt.Sprintf("/api/admin/audit?order=desc&limit=1&before=%d", seq+1), nil)
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out struct {
			Items []struct {
				Seq     int64  `json:"seq"`
				At      string `json:"at"`
				ActorID string `json:"actor_id"`
				Action  string `json:"action"`
				Target  string `json:"target"`
				Allowed bool   `json:"allowed"`
				Detail  string `json:"detail"`
				Read    bool   `json:"read"`
			} `json:"items"`
		}
		if json.Unmarshal(b, &out) != nil || len(out.Items) == 0 || out.Items[0].Seq != seq {
			return fmt.Errorf("監査ログ audit:%d は見つかりません。\n  次: hubctl logs --include-read --limit 20 で一覧を確認してください", seq)
		}
		it := out.Items[0]
		res := "OK"
		if !it.Allowed {
			res = "拒否"
		}
		fmt.Printf("監査ログ audit:%d\n", it.Seq)
		fmt.Printf("  時刻  : %s\n", fmtTime(it.At))
		fmt.Printf("  動作  : %s (%s)\n", it.Action, actionLabel(it.Action))
		fmt.Printf("  結果  : %s\n", res)
		fmt.Printf("  実行者: %s\n", orDash(it.ActorID))
		fmt.Printf("  対象  : %s\n", orDash(it.Target))
		if it.Read {
			fmt.Println("  閲覧系: はい（既定の一覧では非表示）")
		}
		if it.Detail != "" {
			fmt.Printf("  詳細  : %s\n", truncateWidth(it.Detail, 200))
		}
		return nil
	}

	b, _, err := s.api("GET", "/api/admin/screen/logs/"+url.PathEscape(id), nil)
	if err != nil {
		if statusOf(err) == 404 {
			return fmt.Errorf("ログ %s は見つかりません。\n  ID は `hubctl logs` の表示から選んでください。", id)
		}
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var it map[string]any
	if json.Unmarshal(b, &it) != nil {
		return printRawJSON(b)
	}
	str := func(k string) string {
		v, _ := it[k].(string)
		return v
	}
	fmt.Printf("PC 操作ログ %s\n", id)
	fmt.Printf("  時刻  : %s\n", fmtTime(str("at")))
	fmt.Printf("  操作  : %s\n", str("action"))
	fmt.Printf("  実行者: %s (%s)\n", orDash(str("actor_name")), orDash(str("actor_id")))
	fmt.Printf("  端末  : %s (%s)\n", orDash(str("device_name")), orDash(str("device_id")))
	if wl := str("window_label"); wl != "" {
		fmt.Printf("  ウィンドウ: %s\n", wl)
	}
	if app := str("app"); app != "" {
		fmt.Printf("  アプリ: %s\n", app)
	}
	if cmd := str("command"); cmd != "" {
		fmt.Printf("  コマンド全文: %s\n", cmd)
	}
	if id, _ := it["job_id"].(string); id != "" {
		fmt.Printf("  ジョブ: %s (詳細: hubctl job %s)\n", id, id)
	}
	if ad, ok := it["action_detail"]; ok && ad != nil {
		if b, err := json.Marshal(ad); err == nil {
			fmt.Printf("  入力詳細: %s\n", truncateWidth(string(b), 200))
		}
	}
	if ps := str("payload_summary"); ps != "" {
		fmt.Printf("  要約  : %s\n", ps)
	}
	if img, ok := it["image_url"].(string); ok && img != "" {
		fmt.Printf("  画像  : %s (保存: hubctl screen image %s)\n", img, id)
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// ---- 設定 (settings / setting) ----

type settingMeta struct {
	Key         string `json:"-"`
	Value       int64  `json:"value"`
	Default     int64  `json:"default"`
	Min         int64  `json:"min"`
	Max         int64  `json:"max"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Unit        string `json:"unit"`
	Category    string `json:"category"`
	Deprecated  bool   `json:"deprecated"`
}

func (s *state) getSettingsMap() (map[string]settingMeta, []byte, error) {
	b, _, err := s.api("GET", "/api/admin/settings", nil)
	if err != nil {
		return nil, nil, err
	}
	raw := map[string]settingMeta{}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, b, fmt.Errorf("設定の応答を読めません: %v", err)
	}
	out := make(map[string]settingMeta, len(raw))
	for k, v := range raw {
		v.Key = k
		out[k] = v
	}
	return out, b, nil
}

func settingValueText(m settingMeta) string {
	unit := m.Unit
	if unit == "sec" {
		unit = "秒"
	}
	if unit != "" && unit != "bytes" && unit != "count" && unit != "chars" {
		return fmt.Sprintf("%d %s", m.Value, unit)
	}
	return fmt.Sprintf("%d", m.Value)
}

func cliSettings(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	pos, vals, _, err := splitFlags(args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return errors.New("使い方: hubctl settings [--q 語] [--category 分類] [--json]\n  変更: hubctl setting <キー> <値>")
	}
	metas, raw, err := s.getSettingsMap()
	if err != nil {
		return err
	}
	if wantJSON {
		return printRawJSON(raw)
	}
	q := strings.ToLower(strings.TrimSpace(vals["q"]))
	cat := strings.ToLower(strings.TrimSpace(vals["category"]))
	keys := make([]string, 0, len(metas))
	for k := range metas {
		keys = append(keys, k)
	}
	sortStrings(keys)
	rows := [][]string{}
	for _, k := range keys {
		m := metas[k]
		if cat != "" && strings.ToLower(m.Category) != cat {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(k+" "+m.Title+" "+m.Description+" "+m.Category), q) {
			continue
		}
		title := m.Title
		if title == "" {
			title = k
		}
		rows = append(rows, []string{k, title, settingValueText(m), fmt.Sprintf("%d〜%d", m.Min, m.Max), fmt.Sprintf("%d", m.Default)})
	}
	if len(rows) == 0 {
		fmt.Println("条件に合う設定はありません。")
		return nil
	}
	fmt.Printf("設定 — %d 件\n", len(rows))
	printTable([]string{"キー", "名前", "現在値", "範囲", "既定"}, rows)
	fmt.Println("\n  変更: hubctl setting <キー> <値>   (例: hubctl setting job_queue_expire_sec 300)")
	fmt.Println("  詳細: hubctl setting <キー>")
	return nil
}

func cliSetting(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) < 1 || len(args) > 2 {
		return errors.New("使い方:\n  hubctl setting <キー>         いまの値と説明を表示\n  hubctl setting <キー> <値>    値を変更（整数）")
	}
	metas, _, err := s.getSettingsMap()
	if err != nil {
		return err
	}
	key := strings.TrimSpace(args[0])
	m, ok := metas[key]
	if !ok {
		// 日本語タイトルや部分一致から一意に探す
		var hits []string
		for k, v := range metas {
			if strings.EqualFold(k, key) || (v.Title != "" && strings.Contains(v.Title, key)) {
				hits = append(hits, k)
			}
		}
		if len(hits) == 1 {
			key = hits[0]
			m = metas[key]
			ok = true
		}
	}
	if !ok {
		return fmt.Errorf("設定キー %q は見つかりません。\n  次: hubctl settings で一覧を確認してください", args[0])
	}
	if len(args) == 1 {
		if wantJSON {
			b, _ := json.Marshal(map[string]any{key: m})
			return printRawJSON(b)
		}
		fmt.Printf("%s — %s\n", key, orDash(m.Title))
		fmt.Printf("  現在値: %s（既定 %d、範囲 %d〜%d）\n", settingValueText(m), m.Default, m.Min, m.Max)
		if m.Description != "" {
			fmt.Printf("  説明  : %s\n", m.Description)
		}
		if m.Category != "" {
			fmt.Printf("  分類  : %s\n", m.Category)
		}
		fmt.Printf("  変更  : hubctl setting %s <値>\n", key)
		return nil
	}
	val, convErr := strconv.ParseInt(strings.TrimSpace(args[1]), 10, 64)
	if convErr != nil {
		return fmt.Errorf("値は整数で指定してください: %q\n  例: hubctl setting %s %d", args[1], key, m.Default)
	}
	b, _, err := s.api("PUT", "/api/admin/settings", map[string]int64{key: val})
	if err != nil {
		if statusOf(err) == 400 {
			return fmt.Errorf("値が範囲外か不正です: %v\n  範囲: %d〜%d（既定 %d）", err, m.Min, m.Max, m.Default)
		}
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var after map[string]settingMeta
	_ = json.Unmarshal(b, &after)
	if m2, ok := after[key]; ok {
		fmt.Printf("設定を変更しました: %s = %s\n", key, settingValueText(m2))
		fmt.Printf("  %s\n", orDash(m2.Title))
		return nil
	}
	fmt.Printf("設定を変更しました: %s = %d\n", key, val)
	return nil
}

func sortStrings(a []string) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}

// ---- 呼び出し (calls / call) ----

type adminCall struct {
	ID          string `json:"id"`
	CreatorID   string `json:"creator_id"`
	CreatorName string `json:"creator_name"`
	TargetID    string `json:"target_id"`
	TargetName  string `json:"target_name"`
	Kind        string `json:"kind"`
	Urgency     string `json:"urgency"`
	State       string `json:"state"`
	DetailRef   string `json:"detail_ref"`
	DetailLabel string `json:"detail_ref_label"`
	ResultRef   string `json:"result_ref"`
	UpdatedAt   string `json:"updated_at"`
	ExpiresAt   string `json:"expires_at"`
	NotBefore   string `json:"not_before"`
}

func (s *state) adminCalls(query string) ([]map[string]any, []byte, error) {
	b, _, err := s.api("GET", "/api/admin/calls"+query, nil)
	if err != nil {
		return nil, nil, err
	}
	var out struct {
		Items []map[string]any `json:"items"`
	}
	if json.Unmarshal(b, &out) != nil {
		return nil, b, fmt.Errorf("呼び出し一覧の応答を読めません")
	}
	return out.Items, b, nil
}

func callTypeLabel(k string) string {
	switch k {
	case "task":
		return "タスク"
	case "mail":
		return "メール"
	case "board":
		return "掲示板"
	case "approval":
		return "承認"
	case "human_call":
		return "人への呼び出し"
	case "job_done":
		return "ジョブ完了"
	}
	return orDash(k)
}

func callStateLabel(st string) string {
	switch st {
	case "pending":
		return "待ち"
	case "claimed":
		return "対応中"
	case "done":
		return "完了"
	case "failed":
		return "失敗"
	case "cancelled":
		return "取消"
	case "expired":
		return "期限切れ"
	}
	return orDash(st)
}

func cliCalls(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	pos, vals, set, err := splitFlags(args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return errors.New("使い方: hubctl calls [--status pending|claimed|done|failed|cancelled|expired] [--limit N] [--q 語] [--json]\n  作成: hubctl call create <宛先> --kind task [--urgency normal]")
	}
	limit, err := intFlag(pos, vals, set, "limit", 30, "")
	if err != nil {
		return err
	}
	params := url.Values{}
	params.Set("limit", strconv.Itoa(limit))
	for _, k := range []string{"status", "q"} {
		if v := strings.TrimSpace(vals[k]); v != "" {
			params.Set(k, v)
		}
	}
	items, raw, err := s.adminCalls("?" + params.Encode())
	if err != nil {
		return err
	}
	if wantJSON {
		return printRawJSON(raw)
	}
	if len(items) == 0 {
		fmt.Println("呼び出しはありません。")
		return nil
	}
	rows := make([][]string, len(items))
	for i, it := range items {
		rows[i] = []string{
			strField(it, "id"), callStateLabel(strField(it, "state")), strField(it, "urgency"),
			orDash(strField(it, "creator_name")), orDash(strField(it, "target_name")),
			callTypeLabel(strField(it, "kind")), truncateWidth(orDash(firstNonEmpty(strField(it, "detail_ref_label"), strField(it, "detail_ref"))), 40),
			fmtTime(strField(it, "updated_at")),
		}
	}
	printTable([]string{"ID", "状態", "緊急度", "依頼元", "宛先", "種類", "参照", "更新"}, rows)
	fmt.Println("\n  操作: hubctl call <ID> claim|done|cancel|snooze   新規: hubctl call create <宛先> --kind task")
	return nil
}

func strField(m map[string]any, k string) string {
	v, _ := m[k].(string)
	return v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func resolveCallPrefix(items []map[string]any, id string) (string, error) {
	id = strings.TrimSpace(id)
	for _, it := range items {
		if strField(it, "id") == id {
			return id, nil
		}
	}
	var hits []string
	for _, it := range items {
		if cid := strField(it, "id"); cid != "" && strings.HasPrefix(cid, id) {
			hits = append(hits, cid)
		}
	}
	if len(hits) == 1 {
		return hits[0], nil
	}
	if len(hits) > 1 {
		return "", fmt.Errorf("呼び出しID %q が複数に一致します: %s", id, strings.Join(hits, ", "))
	}
	return "", fmt.Errorf("呼び出し %s は見つかりません。\n  次: hubctl calls で一覧を確認してください", id)
}

func parseDurationOrTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if d, err := time.ParseDuration(s); err == nil {
		return time.Now().Add(d), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("時刻は 15m のような期間か RFC3339 (2026-01-02T15:04:05+09:00) で指定してください")
}

func cliCall(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) < 1 {
		return errors.New("使い方:\n  hubctl call create <宛先ID|名前> [--kind task] [--urgency normal] [--detail-ref 参照] [--not-before 時刻] [--expires 時刻]\n  hubctl call <ID> claim|done|cancel|snooze ...")
	}
	if args[0] == "create" {
		return cliCallCreate(s, args[1:], wantJSON)
	}
	items, _, err := s.adminCalls("?limit=200")
	if err != nil {
		return err
	}
	id, err := resolveCallPrefix(items, args[0])
	if err != nil {
		return err
	}
	if len(args) < 2 {
		return fmt.Errorf("操作を指定してください: hubctl call %s claim|done|cancel|snooze ...", id)
	}
	action := args[1]
	pos, vals, _, err := splitFlags(args[2:])
	if err != nil {
		return err
	}
	body := map[string]any{}
	var uri string
	switch action {
	case "claim":
		uri = "/api/v1/calls/" + url.PathEscape(id) + "/claim"
	case "done", "failed":
		claim := firstNonEmpty(vals["claim"], firstArg(pos))
		if claim == "" {
			return errors.New("done には claim のときの claim_id が必要です: hubctl call <ID> done --claim <claim_id> [--result 結果]")
		}
		body["claim_id"] = claim
		if r := vals["result"]; r != "" {
			body["result_ref"] = r
		}
		uri = "/api/v1/calls/" + url.PathEscape(id) + "/" + action
	case "snooze":
		nb := vals["until"]
		if nb == "" {
			if vals["in"] == "" {
				return errors.New("snooze には --in 15m か --until <RFC3339> を指定してください")
			}
			t, err := parseDurationOrTime(vals["in"])
			if err != nil {
				return err
			}
			nb = t.Format(time.RFC3339)
		} else if t, err := parseDurationOrTime(nb); err == nil {
			nb = t.Format(time.RFC3339)
		}
		claim := firstNonEmpty(vals["claim"], firstArg(pos))
		if claim == "" {
			return errors.New("snooze には claim のときの claim_id が必要です: hubctl call <ID> snooze --in 15m --claim <claim_id>")
		}
		body["claim_id"] = claim
		body["not_before"] = nb
		uri = "/api/v1/calls/" + url.PathEscape(id) + "/snooze"
	case "cancel":
		uri = "/api/admin/calls/" + url.PathEscape(id) + "/cancel"
	default:
		return fmt.Errorf("不明な操作です: %s\n  使い方: hubctl call <ID> claim|done|cancel|snooze ...", action)
	}
	b, _, err := s.api("POST", uri, body)
	if err != nil {
		return fmt.Errorf("%v\n  ヒント: claim/done/snooze は宛先本人のセッションが必要です（管理者は cancel できます）", err)
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	fmt.Printf("呼び出し %s を %s にしました。\n", id, callStateLabel(firstNonEmpty(strField(out, "state"), action)))
	if claim, _ := out["claim_id"].(string); claim != "" {
		fmt.Printf("  claim_id: %s\n", claim)
	}
	return nil
}

func firstArg(pos []string) string {
	if len(pos) > 0 {
		return pos[0]
	}
	return ""
}

func cliCallCreate(s *state, args []string, wantJSON bool) error {
	pos, vals, set, err := splitFlags(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("使い方: hubctl call create <宛先ID|名前> [--kind task|mail|board|approval|human_call|job_done] [--urgency low|normal|high|urgent] [--detail-ref 参照] [--not-before 時刻] [--expires 時刻] [--json]")
	}
	all, err := s.listPrincipals()
	if err != nil {
		return err
	}
	target, err := resolvePrincipal(all, pos[0])
	if err != nil {
		return err
	}
	kind := strings.TrimSpace(vals["kind"])
	if kind == "" {
		kind = "task"
	}
	urgency := strings.TrimSpace(vals["urgency"])
	if urgency == "" {
		urgency = "normal"
	}
	body := map[string]any{"target_id": target.ID, "kind": kind, "urgency": urgency}
	if v := strings.TrimSpace(vals["detail-ref"]); v != "" {
		body["detail_ref"] = v
	}
	for _, k := range []string{"not-before", "expires"} {
		if v, ok := vals[k]; ok && strings.TrimSpace(v) != "" {
			t, err := parseDurationOrTime(v)
			if err != nil {
				return err
			}
			body[strings.ReplaceAll(k, "-", "_")] = t.Format(time.RFC3339)
		}
	}
	_ = set
	b, _, err := s.api("POST", "/api/v1/calls", body)
	if err != nil {
		if statusOf(err) == 403 {
			return fmt.Errorf("呼び出しを作成する権限 call.create がありません: %v\n  次: hubctl grant <自分の名前> call,all ... で権限を確認してください", err)
		}
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	fmt.Printf("呼び出しを作成しました: %s → %s (%s, %s)\n", kind, principalLabel(target), urgency, orDash(strField(out, "id")))
	if exp := strField(out, "expires_at"); exp != "" {
		fmt.Printf("  期限: %s\n", fmtTime(exp))
	}
	if reason := strField(out, "downgraded_reason"); reason != "" {
		fmt.Printf("  ※ 緊急度が %s に調整されました: %s\n", orDash(strField(out, "urgency")), reason)
	}
	return nil
}

// ---- 共有ファイル (files) ----

func cliFiles(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	sub := "list"
	if len(args) > 0 {
		switch args[0] {
		case "list", "stats", "get", "rm", "delete", "del":
			sub = args[0]
			args = args[1:]
		}
	}
	switch sub {
	case "list":
		if _, _, _, err := splitFlags(args); err != nil {
			return err
		}
		b, _, err := s.api("GET", "/api/admin/files", nil)
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out struct {
			Items []struct {
				ID        string `json:"id"`
				Name      string `json:"name"`
				Size      int64  `json:"size"`
				OwnerID   string `json:"owner_id"`
				Version   int    `json:"version"`
				IsLatest  bool   `json:"is_latest"`
				LogicalID string `json:"logical_id"`
				CreatedAt string `json:"created_at"`
			} `json:"items"`
		}
		if json.Unmarshal(b, &out) != nil {
			return printRawJSON(b)
		}
		if len(out.Items) == 0 {
			fmt.Println("共有ファイルはありません。\n  追加: hubctl upload <ファイル>")
			return nil
		}
		names := map[string]string{}
		if ps, err := s.listPrincipals(); err == nil {
			for _, p := range ps {
				names[p.ID] = p.Name
			}
		}
		rows := make([][]string, len(out.Items))
		for i, it := range out.Items {
			ver := fmt.Sprintf("v%d", it.Version)
			if !it.IsLatest {
				ver += " (旧)"
			}
			rows[i] = []string{it.ID, truncateWidth(it.Name, 32), humanBytes(it.Size), ver, orDash(names[it.OwnerID]), fmtTime(it.CreatedAt)}
		}
		fmt.Printf("共有ファイル — %d 件\n", len(out.Items))
		printTable([]string{"ID", "名前", "サイズ", "版", "所有者", "作成"}, rows)
		fmt.Println("\n  容量: hubctl files stats   取得: hubctl files get <ID> [-o 保存先]   削除: hubctl files rm <ID>")
		return nil
	case "stats":
		b, _, err := s.api("GET", "/api/admin/files/stats", nil)
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var st struct {
			LimitBytes   int64 `json:"limit_bytes"`
			UsedBytes    int64 `json:"used_bytes"`
			FreeBytes    int64 `json:"free_bytes"`
			FileCount    int64 `json:"file_count"`
			VersionCount int64 `json:"version_count"`
			PendingCount int64 `json:"upload_pending_count"`
			PendingBytes int64 `json:"upload_pending_bytes"`
			ByOwner      []struct {
				OwnerID   string `json:"owner_id"`
				OwnerName string `json:"owner_name"`
				FileCount int64  `json:"file_count"`
				UsedBytes int64  `json:"used_bytes"`
			} `json:"by_owner"`
		}
		if json.Unmarshal(b, &st) != nil {
			return printRawJSON(b)
		}
		pct := 0.0
		if st.LimitBytes > 0 {
			pct = float64(st.UsedBytes) * 100 / float64(st.LimitBytes)
		}
		const barW = 30
		fill := int(pct / 100 * barW)
		if fill > barW {
			fill = barW
		}
		if fill < 0 {
			fill = 0
		}
		bar := "[" + strings.Repeat("■", fill) + strings.Repeat("・", barW-fill) + "]"
		fmt.Printf("共有ファイル容量 %s %.1f%%\n", bar, pct)
		fmt.Printf("  使用: %s / 上限 %s（空き %s）\n", humanBytes(st.UsedBytes), humanBytes(st.LimitBytes), humanBytes(st.FreeBytes))
		fmt.Printf("  ファイル %d 件（全 %d 版） / アップロード中 %d 件 (%s)\n", st.FileCount, st.VersionCount, st.PendingCount, humanBytes(st.PendingBytes))
		if len(st.ByOwner) > 0 {
			rows := make([][]string, len(st.ByOwner))
			for i, o := range st.ByOwner {
				rows[i] = []string{orDash(firstNonEmpty(o.OwnerName, o.OwnerID)), fmt.Sprintf("%d", o.FileCount), humanBytes(o.UsedBytes)}
			}
			fmt.Println()
			printTable([]string{"所有者", "ファイル数", "使用量"}, rows)
		}
		return nil
	case "get":
		pos, vals, _, err := splitFlags(args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("使い方: hubctl files get <ファイルID> [-o 保存先] [--json]")
		}
		id := strings.TrimSpace(pos[0])
		metaRaw, _, merr := s.api("GET", "/api/admin/files/"+url.PathEscape(id), nil)
		name := id
		if merr == nil {
			var meta map[string]any
			if json.Unmarshal(metaRaw, &meta) == nil {
				if n := strField(meta, "name"); n != "" {
					name = n
				}
			}
		}
		data, _, err := s.api("GET", "/api/admin/files/"+url.PathEscape(id)+"/content", nil)
		if err != nil {
			if statusOf(err) == 404 {
				return fmt.Errorf("ファイル %s は見つかりません。\n  次: hubctl files で一覧を確認してください", id)
			}
			return err
		}
		if wantJSON {
			return printRawJSON(metaRaw)
		}
		out := strings.TrimSpace(vals["out"])
		if out == "" {
			out = strings.TrimSpace(vals["o"])
		}
		if out == "" {
			out = filepath.Base(name)
			if out == "" || out == "." || out == string(filepath.Separator) {
				out = id + ".bin"
			}
		}
		if err := os.WriteFile(out, data, 0o600); err != nil {
			return fmt.Errorf("保存に失敗しました: %v\n  次: -o で書き込み可能なパスを指定してください（例: hubctl files get %s -o ./out.bin）", err, id)
		}
		fmt.Printf("保存しました: %s (%s)\n", out, humanBytes(int64(len(data))))
		return nil
	case "rm", "delete", "del":
		pos, _, _, err := splitFlags(args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("使い方: hubctl files rm <ファイルID> [--json]")
		}
		id := strings.TrimSpace(pos[0])
		b, _, err := s.api("DELETE", "/api/admin/files/"+url.PathEscape(id), nil)
		if err != nil {
			if statusOf(err) == 404 {
				return fmt.Errorf("ファイル %s は見つかりません。\n  次: hubctl files で一覧を確認してください", id)
			}
			return err
		}
		if wantJSON {
			if len(b) > 0 {
				return printRawJSON(b)
			}
			return printRawJSON([]byte(`{"deleted":"` + id + `"}`))
		}
		fmt.Printf("削除しました: %s\n", id)
		return nil
	}
	return errors.New("使い方: hubctl files [--json] | files stats | files get <ID> [-o 保存先] | files rm <ID>")
}

// ---- ジョブ・AI タスク (jobs / job / ai-tasks / ai-task) ----

type jobRow struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	State          string `json:"state"`
	DeviceID       string `json:"device_id"`
	DeviceName     string `json:"device_name"`
	RequesterID    string `json:"requester_id"`
	RequesterName  string `json:"requester_name"`
	Command        string `json:"command"`
	PayloadSummary string `json:"payload_summary"`
	Cwd            string `json:"cwd"`
	Elevated       bool   `json:"elevated"`
	ExitCode       *int64 `json:"exit_code"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

func cliJobs(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	pos, vals, set, err := splitFlags(args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return errors.New("使い方: hubctl jobs [--status queued|running|awaiting_approval|succeeded|failed|cancelled|unknown] [--device PC] [--limit N] [--q 語] [--json]\n  詳細: hubctl job <ID>")
	}
	limit, err := intFlag(pos, vals, set, "limit", 30, "")
	if err != nil {
		return err
	}
	params := url.Values{}
	params.Set("limit", strconv.Itoa(limit))
	if v := strings.TrimSpace(vals["status"]); v != "" {
		params.Set("status", v)
	}
	if v := strings.TrimSpace(vals["q"]); v != "" {
		params.Set("q", v)
	}
	if v := strings.TrimSpace(vals["device"]); v != "" {
		devID := v
		if ps, err := s.listPrincipals(); err == nil {
			if dev, err := resolveDevice(ps, v); err == nil {
				devID = dev.ID
			}
		}
		params.Set("device_id", devID)
	}
	b, _, err := s.api("GET", "/api/admin/jobs?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var out struct {
		Items []jobRow `json:"items"`
	}
	if json.Unmarshal(b, &out) != nil {
		return printRawJSON(b)
	}
	if len(out.Items) == 0 {
		fmt.Println("ジョブはありません。")
		return nil
	}
	rows := make([][]string, len(out.Items))
	for i, j := range out.Items {
		what := firstNonEmpty(j.Command, j.PayloadSummary, j.Kind)
		if j.ExitCode != nil {
			what += fmt.Sprintf(" [exit %d]", *j.ExitCode)
		}
		rows[i] = []string{j.ID, jobKindJP(j.Kind), j.State, truncateWidth(orDash(what), 52), orDash(firstNonEmpty(j.DeviceName, j.DeviceID)), fmtTime(j.UpdatedAt)}
	}
	printTable([]string{"ID", "種類", "状態", "内容", "PC", "更新"}, rows)
	fmt.Println("\n  詳細: hubctl job <ID>   中止: hubctl job cancel <ID>")
	return nil
}

func jobKindJP(k string) string {
	switch k {
	case "command":
		return "コマンド"
	case "input":
		return "画面入力"
	case "window_state":
		return "ウィンドウ操作"
	case "screenshot":
		return "画面撮影"
	case "windows":
		return "ウィンドウ一覧"
	case "file_read":
		return "ファイル読取"
	case "file_write":
		return "ファイル書込"
	case "file_delete":
		return "ファイル削除"
	case "file_push", "file_pull":
		return "ファイル転送"
	case "clipboard_get":
		return "クリップボード取得"
	case "clipboard_set":
		return "クリップボード設定"
	case "window_elements":
		return "UI要素ツリー"
	}
	return orDash(k)
}

func cliJob(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) < 1 {
		return errors.New("使い方: hubctl job <ジョブID> [--json]   中止: hubctl job cancel <ジョブID>")
	}
	if args[0] == "cancel" {
		if len(args) < 2 {
			return errors.New("使い方: hubctl job cancel <ジョブID>")
		}
		b, _, err := s.api("POST", "/api/admin/jobs/"+url.PathEscape(args[1])+"/cancel", map[string]any{})
		if err != nil {
			if statusOf(err) == 404 {
				return fmt.Errorf("ジョブ %s は見つかりません。\n  次: hubctl jobs で一覧を確認してください", args[1])
			}
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		fmt.Printf("ジョブ %s の中止を依頼しました。\n", args[1])
		return nil
	}
	id := strings.TrimSpace(args[0])
	b, _, err := s.api("GET", "/api/admin/jobs/"+url.PathEscape(id), nil)
	if err != nil {
		if statusOf(err) == 404 {
			return fmt.Errorf("ジョブ %s は見つかりません。\n  次: hubctl jobs で一覧を確認してください", id)
		}
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var j map[string]any
	if json.Unmarshal(b, &j) != nil {
		return printRawJSON(b)
	}
	fmt.Printf("ジョブ %s — %s / %s\n", id, jobKindJP(strField(j, "kind")), orDash(strField(j, "state")))
	fmt.Printf("  依頼元: %s    PC: %s\n", orDash(firstNonEmpty(strField(j, "requester_name"), strField(j, "requester_id"))), orDash(firstNonEmpty(strField(j, "device_name"), strField(j, "device_id"))))
	if cmd := strField(j, "command"); cmd != "" {
		fmt.Printf("  コマンド全文: %s\n", cmd)
	}
	if ps := strField(j, "payload_summary"); ps != "" {
		fmt.Printf("  内容  : %s\n", ps)
	}
	if cwd := strField(j, "cwd"); cwd != "" {
		fmt.Printf("  cwd   : %s\n", cwd)
	}
	if el, _ := j["elevated"].(bool); el {
		fmt.Println("  管理者: はい")
	}
	if ec, ok := j["exit_code"].(float64); ok {
		fmt.Printf("  終了コード: %d\n", int(ec))
	}
	if wl := firstNonEmpty(strField(j, "window_title"), strField(j, "window_id")); wl != "" {
		fmt.Printf("  ウィンドウ: %s\n", wl)
	}
	fmt.Printf("  作成: %s   更新: %s\n", fmtTime(strField(j, "created_at")), fmtTime(strField(j, "updated_at")))
	return nil
}

type aiTaskRow struct {
	ID            string `json:"id"`
	RequesterID   string `json:"requester_id"`
	RequesterName string `json:"requester_name"`
	State         string `json:"state"`
	Model         string `json:"model"`
	Result        string `json:"result"`
	Error         string `json:"error"`
	CreatedAt     string `json:"created_at"`
}

func cliAITasks(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	pos, vals, set, err := splitFlags(args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return errors.New("使い方: hubctl ai-tasks [--status running|succeeded|failed|cancelled] [--limit N] [--json]\n  詳細: hubctl ai-task <ID>")
	}
	limit, err := intFlag(pos, vals, set, "limit", 30, "")
	if err != nil {
		return err
	}
	params := url.Values{}
	params.Set("limit", strconv.Itoa(limit))
	for _, k := range []string{"status", "q"} {
		if v := strings.TrimSpace(vals[k]); v != "" {
			params.Set(k, v)
		}
	}
	b, _, err := s.api("GET", "/api/admin/ai/tasks?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var out struct {
		Items []aiTaskRow `json:"items"`
	}
	if json.Unmarshal(b, &out) != nil {
		return printRawJSON(b)
	}
	if len(out.Items) == 0 {
		fmt.Println("AI タスクはありません。")
		return nil
	}
	rows := make([][]string, len(out.Items))
	for i, t := range out.Items {
		rows[i] = []string{t.ID, orDash(t.State), orDash(firstNonEmpty(t.RequesterName, t.RequesterID)), orDash(truncateWidth(t.Model, 30)), fmtTime(t.CreatedAt)}
	}
	printTable([]string{"ID", "状態", "依頼元", "モデル", "作成"}, rows)
	fmt.Println("\n  詳細: hubctl ai-task <ID>")
	return nil
}

func cliAITask(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) < 1 {
		return errors.New("使い方: hubctl ai-task <タスクID> [--json]\n  ID は `hubctl ai-tasks` の表示から選びます。")
	}
	id := strings.TrimSpace(args[0])
	b, _, err := s.api("GET", "/api/admin/ai/tasks/"+url.PathEscape(id), nil)
	if err != nil {
		if statusOf(err) == 404 {
			return fmt.Errorf("AI タスク %s は見つかりません。\n  次: hubctl ai-tasks で一覧を確認してください", id)
		}
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var t aiTaskRow
	if json.Unmarshal(b, &t) != nil {
		return printRawJSON(b)
	}
	fmt.Printf("AI タスク %s — %s\n", t.ID, orDash(t.State))
	fmt.Printf("  依頼元: %s   モデル: %s   作成: %s\n", orDash(firstNonEmpty(t.RequesterName, t.RequesterID)), orDash(t.Model), fmtTime(t.CreatedAt))
	if t.Result != "" {
		fmt.Printf("  結果:\n%s\n", truncateWidth(t.Result, 4000))
	}
	if t.Error != "" {
		fmt.Printf("  エラー: %s\n", t.Error)
	}
	return nil
}

// ---- セッション・OAuth ----

func cliSessions(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) >= 2 && (args[0] == "rm" || args[0] == "revoke" || args[0] == "delete") {
		id := args[1]
		b, _, err := s.api("DELETE", "/api/admin/sessions/"+url.PathEscape(id), nil)
		if err != nil {
			if statusOf(err) == 404 {
				return fmt.Errorf("セッション %s は見つかりません。\n  次: hubctl sessions で一覧を確認してください", id)
			}
			return err
		}
		if wantJSON {
			if len(b) == 0 {
				return printRawJSON([]byte(`{"revoked":"` + id + `"}`))
			}
			return printRawJSON(b)
		}
		fmt.Printf("セッションを失効させました: %s\n", id)
		return nil
	}
	if len(args) > 0 {
		return errors.New("使い方: hubctl sessions [--json]  /  hubctl sessions rm <セッションID>")
	}
	b, _, err := s.api("GET", "/api/admin/sessions", nil)
	if err != nil {
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var out struct {
		Items []struct {
			ID          string `json:"id"`
			PrincipalID string `json:"principal_id"`
			Type        string `json:"type"`
			Label       string `json:"label"`
			ClientID    string `json:"client_id"`
			CreatedAt   string `json:"created_at"`
			ExpiresAt   string `json:"expires_at"`
			ReauthUntil string `json:"reauth_until"`
		} `json:"items"`
	}
	if json.Unmarshal(b, &out) != nil {
		return printRawJSON(b)
	}
	if len(out.Items) == 0 {
		fmt.Println("有効なセッションはありません。")
		return nil
	}
	names := map[string]string{}
	if ps, err := s.listPrincipals(); err == nil {
		for _, p := range ps {
			names[p.ID] = p.Name
		}
	}
	rows := make([][]string, len(out.Items))
	for i, it := range out.Items {
		rows[i] = []string{it.ID, orDash(firstNonEmpty(names[it.PrincipalID], it.PrincipalID)), orDash(it.Label), orDash(it.ClientID), fmtTime(it.CreatedAt), fmtTime(it.ExpiresAt)}
	}
	fmt.Printf("有効なセッション — %d 件\n", len(out.Items))
	printTable([]string{"ID", "主体", "ラベル", "クライアント", "作成", "期限"}, rows)
	fmt.Println("\n  失効: hubctl sessions rm <ID>")
	return nil
}

func cliOAuth(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) == 0 {
		args = []string{"requests"}
	}
	switch args[0] {
	case "requests", "list":
		b, _, err := s.api("GET", "/api/admin/oauth/requests", nil)
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out struct {
			Items []struct {
				ID          string `json:"id"`
				ClientID    string `json:"client_id"`
				ClientName  string `json:"client_name"`
				RedirectURI string `json:"redirect_uri"`
				ExpiresAt   string `json:"expires_at"`
			} `json:"items"`
		}
		if json.Unmarshal(b, &out) != nil {
			return printRawJSON(b)
		}
		if len(out.Items) == 0 {
			fmt.Println("未処理の OAuth 許可要求はありません。")
			return nil
		}
		rows := make([][]string, len(out.Items))
		for i, it := range out.Items {
			rows[i] = []string{it.ID, orDash(it.ClientName), it.ClientID, truncateWidth(it.RedirectURI, 40), fmtTime(it.ExpiresAt)}
		}
		fmt.Printf("OAuth 許可要求 — %d 件\n", len(out.Items))
		printTable([]string{"ID", "クライアント名", "クライアントID", "転送先", "期限"}, rows)
		fmt.Println("\n  許可: hubctl oauth approve <ID>    拒否: hubctl oauth deny <ID>")
		return nil
	case "approve", "allow", "deny", "reject":
		if len(args) < 2 {
			return errors.New("使い方: hubctl oauth approve|deny <要求ID> [--json]")
		}
		decision := "allow"
		if args[0] == "deny" || args[0] == "reject" {
			decision = "deny"
		}
		id := args[1]
		b, _, err := s.api("POST", "/api/admin/oauth/requests/"+url.PathEscape(id), map[string]string{"decision": decision})
		if err != nil {
			if statusOf(err) == 404 {
				return fmt.Errorf("OAuth 要求 %s は見つかりません（期限切れか処理済み）。\n  次: hubctl oauth requests で一覧を確認してください", id)
			}
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		if decision == "allow" {
			fmt.Printf("OAuth 要求 %s を許可しました。\n", id)
		} else {
			fmt.Printf("OAuth 要求 %s を拒否しました。\n", id)
		}
		return nil
	case "clients":
		b, _, err := s.api("GET", "/api/admin/oauth/clients", nil)
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out struct {
			Items []struct {
				ID           string   `json:"id"`
				Name         string   `json:"name"`
				RedirectURIs []string `json:"redirect_uris"`
				PrincipalID  string   `json:"principal_id"`
				CreatedAt    string   `json:"created_at"`
			} `json:"items"`
		}
		if json.Unmarshal(b, &out) != nil {
			return printRawJSON(b)
		}
		if len(out.Items) == 0 {
			fmt.Println("OAuth クライアントはありません。")
			return nil
		}
		rows := make([][]string, len(out.Items))
		for i, it := range out.Items {
			rows[i] = []string{it.ID, orDash(it.Name), orDash(strings.Join(it.RedirectURIs, ", ")), orDash(it.PrincipalID), fmtTime(it.CreatedAt)}
		}
		printTable([]string{"ID", "名前", "転送先", "主体ID", "作成"}, rows)
		fmt.Println("\n  削除: hubctl oauth clients rm <ID>")
		return nil
	case "client":
		if len(args) >= 3 && (args[1] == "rm" || args[1] == "delete") {
			id := args[2]
			b, _, err := s.api("DELETE", "/api/admin/oauth/clients/"+url.PathEscape(id), nil)
			if err != nil {
				if statusOf(err) == 404 {
					return fmt.Errorf("OAuth クライアント %s は見つかりません。\n  次: hubctl oauth clients で一覧を確認してください", id)
				}
				return err
			}
			if wantJSON {
				if len(b) == 0 {
					return printRawJSON([]byte(`{"deleted":"` + id + `"}`))
				}
				return printRawJSON(b)
			}
			fmt.Printf("OAuth クライアントを削除しました: %s\n", id)
			return nil
		}
		return errors.New("使い方: hubctl oauth clients rm <ID>")
	}
	return errors.New("使い方: hubctl oauth [requests | approve <ID> | deny <ID> | clients | clients rm <ID>] [--json]")
}

// ---- サービス再起動 (service restart) ----

var serviceGOOS = func() string { return runtime.GOOS }
var serviceIsRoot = func() bool { return os.Geteuid() == 0 }
var serviceRun = func(name string, args ...string) error { return exec.Command(name, args...).Run() }
var serviceWhich = exec.LookPath

func cliService(args []string) error {
	if len(args) != 1 || (args[0] != "restart" && args[0] != "status") {
		return errors.New("使い方: hubctl service <restart|status>\n  restart: mcphub サービスを再起動（Linux サーバー上で sudo で実行）")
	}
	if serviceGOOS() != "linux" {
		return errors.New("service は Linux の Hub サーバー上で実行するコマンドです。\n  Windows では管理者 PowerShell で Restart-Service mcphub を使ってください")
	}
	if _, err := serviceWhich("systemctl"); err != nil {
		return errors.New("systemctl が見つかりません。\n  次: sudo systemctl restart mcphub を直接実行してください")
	}
	if args[0] == "status" {
		if serviceRun("systemctl", "is-active", "--quiet", "mcphub") != nil {
			return errors.New("mcphub サービスは active ではありません。\n  次: journalctl -u mcphub -n 50 --no-pager で原因を確認してください")
		}
		fmt.Println("mcphub サービスは active です。")
		return nil
	}
	if !serviceIsRoot() {
		return errors.New("権限が足りません。次: sudo hubctl service restart  (または sudo systemctl restart mcphub)")
	}
	if err := serviceRun("systemctl", "restart", "mcphub"); err != nil {
		return fmt.Errorf("mcphub の再起動に失敗しました: %v\n  次: journalctl -u mcphub -n 50 --no-pager で原因を確認してください", err)
	}
	time.Sleep(500 * time.Millisecond)
	if serviceRun("systemctl", "is-active", "--quiet", "mcphub") != nil {
		return errors.New("再起動は実行しましたが mcphub が active になっていません。\n  次: journalctl -u mcphub -n 50 --no-pager でログを確認してください")
	}
	fmt.Println("mcphub サービスを再起動しました (active)。")
	return nil
}
