package main

import (
	"fmt"
	"strconv"
	"strings"

	"mcphub/internal/hub"
)

func enabledLabel(disabled bool) string {
	if disabled {
		return "無効"
	}
	return "有効"
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func joinOr(parts []string) string {
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ", ")
}

// ---- 概要 ----

// printVersionLine は「Hub vX / shubctl vY」を先頭に出す (#32)。Hub の版が取れないときは shubctl 版だけ。
func printVersionLine(meta *HubMeta) {
	if meta != nil && meta.Version != "" {
		line := "Hub v" + strings.TrimPrefix(meta.Version, "v") + " / shubctl v" + Version
		if meta.MinHubctlVersion != "" && shubctlSemverLess(Version, meta.MinHubctlVersion) {
			line += "  ⚠ 互換下限 v" + strings.TrimPrefix(meta.MinHubctlVersion, "v") + " より古い"
		}
		fmt.Println(line)
		return
	}
	fmt.Println("shubctl v" + Version)
}

// cliVersionAll は Hub / shubctl / 各 Agent の版を1画面で比べる (#32)。
func cliVersionAll(s *state) error {
	meta, err := s.getMeta()
	if err != nil {
		fmt.Printf("shubctl v%s\n", Version)
		fmt.Printf("Hub の版を取得できません: %v\n", err)
		return nil
	}
	printVersionLine(meta)
	fmt.Printf("互換下限: shubctl v%s / WebUI v%s / Agent v%s\n",
		orDash(strings.TrimPrefix(meta.MinHubctlVersion, "v")), orDash(strings.TrimPrefix(meta.MinWebUIVersion, "v")), orDash(strings.TrimPrefix(meta.MinAgentVersion, "v")))
	if meta.MinHubctlVersion != "" && shubctlSemverLess(Version, meta.MinHubctlVersion) {
		fmt.Printf("  ⚠ shubctl が互換下限より古いです (最小 v%s)\n", strings.TrimPrefix(meta.MinHubctlVersion, "v"))
	}
	all, err := s.listPrincipals()
	if err != nil {
		return err
	}
	devs := filterKind(all, "device")
	fmt.Printf("Windows PC (device) — %d 台\n", len(devs))
	for _, d := range devs {
		if d.AgentVersion == "" {
			fmt.Printf("  ・%s  Agent版 不明\n", principalLabel(d))
			continue
		}
		line := fmt.Sprintf("  ・%s  Agent %s", principalLabel(d), agentVersionLabel(d, meta))
		if meta.MinAgentVersion != "" && shubctlSemverLess(d.AgentVersion, meta.MinAgentVersion) {
			line += "  ⚠ 互換下限 v" + strings.TrimPrefix(meta.MinAgentVersion, "v") + " より古い"
		}
		fmt.Println(line)
	}
	return nil
}

func cliStatus(s *state) error {
	meta, _ := s.getMeta()
	printVersionLine(meta)
	principals, err := s.listPrincipals()
	if err != nil {
		return err
	}
	clients, err := s.listClients()
	if err != nil {
		return err
	}
	approvals, err := s.listApprovals()
	if err != nil {
		return err
	}
	stops, err := s.listStops()
	if err != nil {
		return err
	}
	devs := filterKind(principals, "device")
	ais := filterKind(principals, "ai")
	devActive, aiActive := 0, 0
	for _, d := range devs {
		if !d.Disabled {
			devActive++
		}
	}
	for _, a := range ais {
		if !a.Disabled {
			aiActive++
		}
	}
	fmt.Printf("sMCPHub の状態 — %s\n\n", s.URL)
	fmt.Printf("  クライアント (shubctl端末) : %d 台\n", len(clients))
	for _, c := range clients {
		fmt.Printf("    ・%s (%s)  登録 %s\n", c.Name, c.ID, fmtTime(c.CreatedAt))
	}
	fmt.Printf("  Windows PC (device)      : %d 台（有効 %d / 無効 %d）\n", len(devs), devActive, len(devs)-devActive)
	for _, d := range devs {
		line := fmt.Sprintf("    ・%s  %s", principalLabel(d), enabledLabel(d.Disabled))
		if d.AgentVersion != "" {
			line += "  Agent " + agentVersionLabel(d, meta)
		}
		fmt.Println(line)
	}
	fmt.Printf("  AI                       : %d 件（有効 %d / 無効 %d）\n", len(ais), aiActive, len(ais)-aiActive)
	for _, a := range ais {
		fmt.Printf("    ・%s  %s\n", principalLabel(a), enabledLabel(a.Disabled))
	}
	fmt.Printf("  緊急停止                 : %d 件\n", len(stops))
	for _, st := range stops {
		fmt.Printf("    ・%s: %s  理由: %s  (ID %s)\n", scopeLabel(st.Scope), stopTargetLabel(principals, st), orDash(st.Reason), st.ID)
	}
	fmt.Printf("  承認待ち                 : %d 件\n", len(approvals))
	for _, a := range approvals {
		fmt.Printf("    ・[%s] %s — %s（%s）\n", a.ID, actorLabel(principals, a.RequesterID), joinOr(a.Permissions), orDash(a.Summary))
	}
	if len(approvals) > 0 {
		fmt.Println("\n  承認待ちを裁く: shubctl approvals / shubctl allow <ID> / shubctl deny <ID>")
	}
	return nil
}

// ---- Windows PC (device) ----

func cliDevices(s *state) error {
	all, err := s.listPrincipals()
	if err != nil {
		return err
	}
	devs := filterKind(all, "device")
	if len(devs) == 0 {
		fmt.Println("Windows PC はまだ登録されていません。")
		fmt.Println("  SNP の承認待ち: shubctl snp pending → shubctl snp approve <pairing_id> <確認コード>")
		return nil
	}
	rows := make([][]string, len(devs))
	for i, d := range devs {
		rows[i] = []string{d.ID, d.Name, enabledLabel(d.Disabled)}
	}
	fmt.Printf("Windows PC (device) — %d 台\n", len(devs))
	printTable([]string{"ID", "名前", "状態"}, rows)
	fmt.Println("\n  無効にする: shubctl device disable <ID|名前>")
	fmt.Println("  有効に戻す: shubctl device enable <ID|名前>")
	fmt.Println("  完全に抹消: shubctl device rm <ID|名前>  (トークン・権限・登録情報も削除)")
	return nil
}

func cliDevice(s *state, args []string) error {
	if len(args) == 0 {
		return cliDevices(s)
	}
	if args[0] == "caps" {
		return cliDeviceCaps(s, args[1:])
	}
	usage := fmt.Errorf("使い方: shubctl device <disable|enable|rm|caps> <ID|名前>")
	if len(args) < 2 {
		return usage
	}
	sub := args[0]
	query := strings.Join(args[1:], " ")
	switch sub {
	case "disable", "enable", "rm", "delete", "del", "remove":
	default:
		return usage
	}
	all, err := s.listPrincipals()
	if err != nil {
		return err
	}
	p, err := resolveDevice(all, query)
	if err != nil {
		return err
	}
	switch sub {
	case "disable":
		if err := s.setDisabled(p.ID, true); err != nil {
			return err
		}
		fmt.Printf("無効にしました: %s\n  一時停止です。戻すときは `shubctl device enable %s`\n", principalLabel(p), p.Name)
	case "enable":
		if err := s.setDisabled(p.ID, false); err != nil {
			return err
		}
		fmt.Printf("有効にしました: %s\n", principalLabel(p))
	default:
		if err := s.deletePrincipal(p.ID); err != nil {
			return err
		}
		fmt.Printf("抹消しました: %s\n  トークン・権限・登録情報も Hub から削除されました。この PC は次に使うときに再ペアリングが必要です。\n", principalLabel(p))
	}
	return nil
}

// ---- クライアント (shubctl端末) ----

func cliClients(s *state, args ...string) error {
	wantJSON, rest := extractJSONFlag(args)
	if len(rest) > 0 {
		return fmt.Errorf("使い方: shubctl clients [--json]\n  削除: shubctl client rm <ID|名前>")
	}
	if wantJSON {
		b, _, err := s.api("GET", "/api/admin/clients", nil)
		if err != nil {
			return err
		}
		return printRawJSON(b)
	}
	items, err := s.listClients()
	if err != nil {
		return err
	}
	if len(items) == 0 {
		fmt.Println("クライアントは登録されていません。")
		return nil
	}
	rows := make([][]string, len(items))
	for i, c := range items {
		rows[i] = []string{c.ID, c.Name, fmtTime(c.CreatedAt)}
	}
	fmt.Printf("登録済みのクライアント (shubctl端末) — %d 台\n", len(items))
	printTable([]string{"ID", "名前", "登録"}, rows)
	fmt.Println("\n  削除: shubctl client rm <ID|名前>  (最後の1台は削除できません)")
	return nil
}

func cliClient(s *state, args []string) error {
	if len(args) == 0 {
		return cliClients(s)
	}
	switch args[0] {
	case "rm", "delete", "del":
	default:
		return fmt.Errorf("使い方: shubctl client rm <ID|名前>")
	}
	if len(args) < 2 {
		return fmt.Errorf("使い方: shubctl client rm <ID|名前>")
	}
	items, err := s.listClients()
	if err != nil {
		return err
	}
	c, err := resolveClient(items, strings.Join(args[1:], " "))
	if err != nil {
		return err
	}
	if err := s.revokeClient(c.ID); err != nil {
		if statusOf(err) == 409 {
			return fmt.Errorf("最後の1台のクライアントは削除できません（全部なくす場合はサーバー上で `smcphub recover` を実行してください）")
		}
		return err
	}
	fmt.Printf("削除しました: %s\n", principalLabel(Principal{ID: c.ID, Name: c.Name}))
	return nil
}

// ---- AI ----

func cliAI(s *state, args []string) error {
	if len(args) == 0 {
		return cliAIList(s)
	}
	sub := args[0]
	switch sub {
	case "add":
		if len(args) < 2 {
			return fmt.Errorf("使い方: shubctl ai add <名前>")
		}
		name := strings.Join(args[1:], " ")
		p, err := s.addPrincipal(name, "ai")
		if err != nil {
			if statusOf(err) == 409 {
				return fmt.Errorf("同じ名前の主体がすでにあります: %s", name)
			}
			return err
		}
		fmt.Printf("AI を追加しました: %s\n  トークン発行: shubctl ai token %s\n  権限付与: shubctl grant %s pc-view\n", principalLabel(p), p.Name, p.Name)
		return nil
	case "token":
		if len(args) < 2 {
			return fmt.Errorf("使い方: shubctl ai token <ID|名前> [ラベル]")
		}
		all, err := s.listPrincipals()
		if err != nil {
			return err
		}
		p, err := resolveAI(all, args[1])
		if err != nil {
			return err
		}
		label := ""
		if len(args) > 2 {
			label = strings.Join(args[2:], " ")
		}
		id, tok, err := s.issueToken(p.ID, label)
		if err != nil {
			return err
		}
		fmt.Printf("トークンを発行しました: %s\n", principalLabel(p))
		if label != "" {
			fmt.Printf("  ラベル: %s\n", label)
		}
		fmt.Printf("  トークンID: %s\n\n", id)
		fmt.Println("────────────────────────────────────────────────────────────")
		fmt.Println(tok)
		fmt.Println("────────────────────────────────────────────────────────────")
		fmt.Println("※ このトークンは今しか表示されません。安全な場所に保管してください（ディスクには保存しません）。")
		return nil
	case "disable", "enable", "rm", "delete", "del", "remove":
		if len(args) < 2 {
			return fmt.Errorf("使い方: shubctl ai %s <ID|名前>", sub)
		}
		all, err := s.listPrincipals()
		if err != nil {
			return err
		}
		p, err := resolveAI(all, strings.Join(args[1:], " "))
		if err != nil {
			return err
		}
		switch sub {
		case "disable":
			if err := s.setDisabled(p.ID, true); err != nil {
				return err
			}
			fmt.Printf("無効にしました: %s\n  戻すときは `shubctl ai enable %s`\n", principalLabel(p), p.Name)
		case "enable":
			if err := s.setDisabled(p.ID, false); err != nil {
				return err
			}
			fmt.Printf("有効にしました: %s\n", principalLabel(p))
		default:
			if err := s.deletePrincipal(p.ID); err != nil {
				return err
			}
			fmt.Printf("抹消しました: %s\n  トークン・権限も Hub から削除されました。\n", principalLabel(p))
		}
		return nil
	}
	return fmt.Errorf("使い方:\n  shubctl ai\n  shubctl ai add <名前>\n  shubctl ai token <ID|名前> [ラベル]\n  shubctl ai disable|enable <ID|名前>\n  shubctl ai rm <ID|名前>")
}

func cliAIList(s *state) error {
	all, err := s.listPrincipals()
	if err != nil {
		return err
	}
	ais := filterKind(all, "ai")
	if len(ais) == 0 {
		fmt.Println("AI はまだ登録されていません。追加: shubctl ai add <名前>")
		return nil
	}
	rows := make([][]string, len(ais))
	for i, a := range ais {
		rows[i] = []string{a.ID, a.Name, enabledLabel(a.Disabled)}
	}
	fmt.Printf("AI — %d 件\n", len(ais))
	printTable([]string{"ID", "名前", "状態"}, rows)
	fmt.Println("\n  追加: shubctl ai add <名前>   トークン発行: shubctl ai token <ID|名前> [ラベル]")
	fmt.Println("  無効化: shubctl ai disable <ID|名前>   抹消: shubctl ai rm <ID|名前>")
	return nil
}

// ---- 権限 ----

func printGrantTable(grants []Grant) {
	if len(grants) == 0 {
		fmt.Println("  設定された権限はありません（初期値のみ）。")
		return
	}
	rows := make([][]string, len(grants))
	for i, g := range grants {
		rows[i] = []string{g.Permission, effectLabel(g.Effect), orDash(g.DeviceID), orDash(g.PathPrefix), fmtTime(g.ExpiresAt)}
	}
	for _, l := range formatRows([]string{"権限", "効果", "対象PC", "パス", "期限"}, rows) {
		fmt.Println("  " + l)
	}
}

func defaultPermNote(kind string) string {
	switch kind {
	case "ai":
		return "初期値: mail.use"
	case "human":
		return "初期値: device.view, mail.use"
	case "admin":
		return "初期値: なし（管理者も付与した権限だけ使えます）"
	}
	return ""
}

func cliGrants(s *state, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("使い方: shubctl grants <ID|名前>")
	}
	all, err := s.listPrincipals()
	if err != nil {
		return err
	}
	p, err := resolvePrincipal(all, strings.Join(args, " "))
	if err != nil {
		return err
	}
	grants, etag, err := s.listGrants(p.ID)
	if err != nil {
		return err
	}
	fmt.Printf("%s の権限 — 種類: %s\n", principalLabel(p), kindLabel(p.Kind))
	if note := defaultPermNote(p.Kind); note != "" {
		fmt.Printf("  %s\n", note)
	}
	if etag != "" {
		fmt.Printf("  ETag (版): %s\n", etag)
	}
	printGrantTable(grants)
	fmt.Printf("\n  変更: shubctl grant %s <プリセットまたは権限,...> [--replace]\n", p.Name)
	fmt.Printf("  プリセット: %s\n", presetNames())
	return nil
}

func cliGrant(s *state, args []string) error {
	replace := false
	var pos []string
	for _, a := range args {
		if a == "--replace" || a == "-replace" || a == "--set" {
			replace = true
			continue
		}
		pos = append(pos, a)
	}
	if len(pos) != 2 {
		return fmt.Errorf("使い方: shubctl grant <ID|名前> <プリセット|権限,...> [--replace]\n  プリセット: %s", presetNames())
	}
	perms, isPreset, err := grantSpec(pos[1])
	if err != nil {
		return err
	}
	if isPreset && strings.EqualFold(pos[1], "none") {
		replace = true
	}
	all, err := s.listPrincipals()
	if err != nil {
		return err
	}
	p, err := resolvePrincipal(all, pos[0])
	if err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		current, etag, err := s.listGrants(p.ID)
		if err != nil {
			return err
		}
		next := buildGrants(current, perms, replace)
		saved, newTag, err := s.putGrants(p.ID, etag, next)
		if err == nil {
			mode := "追加しました（他の権限はそのまま）"
			if replace {
				mode = "置き換えました"
			}
			fmt.Printf("%s の権限を%s。\n", principalLabel(p), mode)
			if newTag != "" {
				fmt.Printf("  ETag (版): %s\n", newTag)
			}
			printGrantTable(saved)
			return nil
		}
		if statusOf(err) != 412 {
			return err
		}
		lastErr = err
	}
	return fmt.Errorf("他の場所で同時に更新されたため反映できませんでした: %v", lastErr)
}

// grantSpec はプリセット名か権限の列を権限の一覧にする。
func grantSpec(spec string) (perms []string, isPreset bool, err error) {
	if pr, ok := presetByName(spec); ok {
		return append([]string{}, pr.Perms...), true, nil
	}
	perms, err = parsePermList(spec)
	return perms, false, err
}

// ---- 承認待ち ----

func cliApprovals(s *state) error {
	items, err := s.listApprovals()
	if err != nil {
		return err
	}
	if len(items) == 0 {
		fmt.Println("承認待ちはありません。")
		return nil
	}
	all, _ := s.listPrincipals()
	rows := make([][]string, len(items))
	for i, a := range items {
		rows[i] = []string{a.ID, actorLabel(all, a.RequesterID), joinOr(a.Permissions), truncateWidth(orDash(a.Summary), 40), fmtTime(a.ExpiresAt)}
	}
	fmt.Printf("承認待ち — %d 件\n", len(items))
	printTable([]string{"ID", "依頼元", "権限", "内容", "期限"}, rows)
	fmt.Println("\n  許可: shubctl allow <ID>   拒否: shubctl deny <ID>")
	return nil
}

func cliDecide(s *state, args []string, decision string) error {
	verb := "許可"
	if decision == "deny" {
		verb = "拒否"
	}
	if len(args) != 1 {
		return fmt.Errorf("使い方: shubctl %s <承認ID>", decision)
	}
	items, err := s.listApprovals()
	if err != nil {
		return err
	}
	a, err := resolveApproval(items, args[0])
	if err != nil {
		return err
	}
	if err := s.decideApproval(a.ID, decision); err != nil {
		return err
	}
	fmt.Printf("%sしました（今回だけ）: %s — %s\n", verb, a.ID, joinOr(a.Permissions))
	return nil
}

// ---- 監査ログ ----

func auditTargetLabel(principals []Principal, target string) string {
	if target == "" {
		return "-"
	}
	for _, p := range principals {
		if p.ID == target {
			return p.Name
		}
	}
	return target
}

func cliAudit(s *state, args []string) error {
	limit := 20
	if len(args) > 0 {
		n, err := strconv.Atoi(args[0])
		if err != nil || n <= 0 {
			return fmt.Errorf("件数は正の整数で指定してください: shubctl audit [件数]")
		}
		limit = n
	}
	items, err := s.listAudit()
	if err != nil {
		return err
	}
	all, _ := s.listPrincipals()
	if len(items) == 0 {
		fmt.Println("監査ログはまだありません。")
		return nil
	}
	if len(items) > limit {
		items = items[len(items)-limit:]
	}
	rows := make([][]string, 0, len(items))
	for i := len(items) - 1; i >= 0; i-- {
		e := items[i]
		res := "OK"
		if !e.Allowed {
			res = "拒否"
		}
		rows = append(rows, []string{
			fmtTime(e.At), actorLabel(all, e.ActorID), actionLabel(e.Action),
			truncateWidth(auditTargetLabel(all, e.Target), 16), res, truncateWidth(e.Detail, 40),
		})
	}
	fmt.Printf("監査ログ — 新しい順に %d 件\n", len(rows))
	printTable([]string{"時刻", "実行者", "動作", "対象", "結果", "詳細"}, rows)
	return nil
}

// ---- 緊急停止 ----

func cliStops(s *state) error {
	items, err := s.listStops()
	if err != nil {
		return err
	}
	all, err := s.listPrincipals()
	if err != nil {
		return err
	}
	if len(items) == 0 {
		fmt.Println("緊急停止はありません。")
		return nil
	}
	rows := make([][]string, len(items))
	for i, st := range items {
		rows[i] = []string{st.ID, scopeLabel(st.Scope), stopTargetLabel(all, st), orDash(st.Reason)}
	}
	fmt.Printf("緊急停止 — %d 件\n", len(items))
	printTable([]string{"ID", "対象", "値", "理由"}, rows)
	fmt.Println("\n  解除: shubctl resume <停止ID>   追加: shubctl stop <all|ID|名前|権限名> [理由]")
	return nil
}

func cliStop(s *state, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("使い方: shubctl stop <all|ID|名前|権限名> [理由]")
	}
	target := args[0]
	reason := strings.Join(args[1:], " ")
	var scope, value string
	switch {
	case target == "all" || target == "すべて" || target == "全体":
		scope = "all"
	case validPermission(target):
		scope, value = "permission", target
	default:
		all, err := s.listPrincipals()
		if err != nil {
			return err
		}
		p, err := resolvePrincipal(all, target)
		if err != nil {
			return fmt.Errorf("%v\n  （全体を止めるなら all、権限を止めるなら権限名を指定。権限: %s）", err, strings.Join(allPermissions, ", "))
		}
		value = p.ID
		if p.Kind == "device" {
			scope = "device"
		} else {
			scope = "principal"
		}
	}
	st, err := s.addStop(scope, value, reason)
	if err != nil {
		return err
	}
	label := scopeLabel(st.Scope)
	if st.Target != "" {
		label += ": " + st.Target
	}
	fmt.Printf("緊急停止を追加しました: %s (ID %s)\n  解除: shubctl resume %s\n", label, st.ID, st.ID)
	return nil
}

func cliResume(s *state, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("使い方: shubctl resume <停止ID>")
	}
	items, err := s.listStops()
	if err != nil {
		return err
	}
	st, err := resolveStop(items, args[0])
	if err != nil {
		return err
	}
	if err := s.deleteStop(st.ID); err != nil {
		return err
	}
	fmt.Printf("緊急停止を解除しました: %s (ID %s)\n", scopeLabel(st.Scope), st.ID)
	return nil
}

// ---- ペアリング承認 ----

func cliApprove(s *state, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("使い方: shubctl approve <コード>")
	}
	normalized, ok := hub.NormalizePairingCode(args[0])
	if !ok {
		return fmt.Errorf("ペアリングコードは英数字8文字で入力してください（例: ABCD-2345）")
	}
	code := hub.FormatPairingCode(normalized)
	if err := s.approvePairing(normalized); err != nil {
		switch statusOf(err) {
		case 404:
			return fmt.Errorf("コード %s は見つかりません（期限切れか入力ミスの可能性があります）", code)
		case 410:
			return fmt.Errorf("コード %s は有効期限切れです（端末側で新しいコードを再発行してください）", code)
		}
		return err
	}
	fmt.Printf("承認しました: %s\n  端末が受け取りを完了すると登録されます。\n", code)
	return nil
}
