package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"slices"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
	"strconv"
	"strings"

	"mcphub/internal/selfupdate"
)

func extractJSONFlag(args []string) (bool, []string) {
	out := make([]string, 0, len(args))
	wantJSON := false
	for _, a := range args {
		if a == "--json" {
			wantJSON = true
			continue
		}
		out = append(out, a)
	}
	return wantJSON, out
}

func printRawJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		fmt.Println(string(b))
		return nil
	}
	pretty, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fmt.Println(string(b))
		return nil
	}
	fmt.Println(string(pretty))
	return nil
}

// ---- badges ----

func cliBadges(s *state, args []string) error {
	wantJSON, rest := extractJSONFlag(args)
	if len(rest) > 0 {
		return errors.New("使い方: hubctl badges [--json]")
	}
	b, _, err := s.api("GET", "/api/admin/badges", nil)
	if err != nil {
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return printRawJSON(b)
	}
	fmt.Println("未対応・通知件数 (badges)")
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	rows := make([][]string, 0, len(keys))
	for _, k := range keys {
		rows = append(rows, []string{k, fmt.Sprint(m[k])})
	}
	printTable([]string{"項目", "件数"}, rows)
	return nil
}

// ---- activity ----

func cliActivity(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) > 0 && args[0] == "review" {
		if len(args) < 3 {
			return errors.New("使い方: hubctl activity review <ID> <ok|note> [メモ]")
		}
		note := ""
		if len(args) > 3 {
			note = strings.Join(args[3:], " ")
		}
		body := map[string]any{"status": args[2], "note": note}
		b, _, err := s.api("POST", "/api/admin/activity/"+url.PathEscape(args[1])+"/review", body)
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		fmt.Printf("レビューを記録しました: %s → %s\n", args[1], args[2])
		return nil
	}

	fs := flag.NewFlagSet("activity", flag.ContinueOnError)
	flagged := fs.Bool("flagged", false, "フラグ付きのみ表示")
	limit := fs.Int("limit", 30, "取得件数")
	q := fs.String("q", "", "検索語")
	if err := fs.Parse(args); err != nil {
		return err
	}
	params := url.Values{}
	if *flagged {
		params.Set("flagged", "true")
	}
	if *limit > 0 {
		params.Set("limit", strconv.Itoa(*limit))
	}
	if *q != "" {
		params.Set("q", *q)
	}
	uri := "/api/admin/activity"
	if enc := params.Encode(); enc != "" {
		uri += "?" + enc
	}
	b, _, err := s.api("GET", uri, nil)
	if err != nil {
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var out struct {
		Items []struct {
			ID       string `json:"id"`
			At       string `json:"at"`
			ActorID  string `json:"actor_id"`
			Kind     string `json:"kind"`
			Summary  string `json:"summary"`
			Flagged  bool   `json:"flagged"`
			Reviewed bool   `json:"reviewed"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return printRawJSON(b)
	}
	if len(out.Items) == 0 {
		fmt.Println("アクティビティはありません。")
		return nil
	}
	rows := make([][]string, len(out.Items))
	for i, it := range out.Items {
		statusMark := ""
		if it.Flagged {
			statusMark = "!"
		}
		if it.Reviewed {
			statusMark += "✓"
		}
		rows[i] = []string{it.ID, fmtTime(it.At), orDash(it.ActorID), it.Kind, orDash(statusMark), orDash(it.Summary)}
	}
	printTable([]string{"ID", "日時", "主体", "操作", "状態", "内容"}, rows)
	return nil
}

// ---- board rotate ----

func cliBoard(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) < 2 || args[0] != "rotate" {
		return errors.New("使い方: hubctl board rotate <AIのID|名前> [--mail] [--call] [--msg \"...\"] [--json]")
	}
	targetQuery := args[1]
	fs := flag.NewFlagSet("board rotate", flag.ContinueOnError)
	notifyMail := fs.Bool("mail", false, "新しい board_id をメールで通知")
	notifyCall := fs.Bool("call", false, "新しい board_id を通話で通知")
	msg := fs.String("msg", "", "通知メッセージ")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	principals, err := s.listPrincipals()
	if err != nil {
		return err
	}
	ai, err := resolveAI(principals, targetQuery)
	if err != nil {
		return err
	}
	body := map[string]any{
		"notify_mail": *notifyMail,
		"notify_call": *notifyCall,
		"message":     *msg,
	}
	b, _, err := s.api("POST", "/api/admin/principals/"+url.PathEscape(ai.ID)+"/board/rotate", body)
	if err != nil {
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var out struct {
		BoardID string `json:"board_id"`
	}
	_ = json.Unmarshal(b, &out)
	fmt.Printf("%s の board_id を再発行しました:\n  %s\n", principalLabel(ai), orDash(out.BoardID))
	return nil
}

// ---- device caps ----

func cliDeviceCaps(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) < 1 {
		return errors.New("使い方: hubctl device caps <端末ID|名前> --os <os> --display <display> --caps a,b,c [--json]")
	}
	devQuery := args[0]
	fs := flag.NewFlagSet("device caps", flag.ContinueOnError)
	osName := fs.String("os", "", "OS (windows|macos|linux|android|ios)")
	display := fs.String("display", "", "表示環境 (desktop|x11|wayland|mobile|headless)")
	capsCSV := fs.String("caps", "", "ケイパビリティ一覧 (カンマ区切り)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	var caps []string
	for _, c := range strings.Split(*capsCSV, ",") {
		c = strings.TrimSpace(c)
		if c != "" {
			caps = append(caps, c)
		}
	}
	principals, err := s.listPrincipals()
	if err != nil {
		return err
	}
	dev, err := resolveDevice(principals, devQuery)
	if err != nil {
		return err
	}
	body := map[string]any{
		"os":           strings.TrimSpace(*osName),
		"display":      strings.TrimSpace(*display),
		"capabilities": caps,
	}
	b, _, err := s.api("PUT", "/api/admin/principals/"+url.PathEscape(dev.ID)+"/capabilities", body)
	if err != nil {
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	fmt.Printf("%s の環境情報を更新しました (os=%s display=%s caps=%s)\n", principalLabel(dev), orDash(*osName), orDash(*display), joinOr(caps))
	return nil
}

// ---- screen logs & image ----

func cliScreen(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) == 0 {
		return errors.New("使い方: hubctl screen <logs|image> ...")
	}
	switch args[0] {
	case "logs":
		fs := flag.NewFlagSet("screen logs", flag.ContinueOnError)
		device := fs.String("device", "", "端末IDまたは名前")
		actor := fs.String("actor", "", "操作主体ID")
		hasImage := fs.Bool("has-image", false, "画像付きのみ")
		limit := fs.Int("limit", 30, "取得件数")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		params := url.Values{}
		if *device != "" {
			devID := *device
			if ps, err := s.listPrincipals(); err == nil {
				if dev, err := resolveDevice(ps, *device); err == nil {
					devID = dev.ID
				}
			}
			params.Set("device_id", devID)
		}
		if *actor != "" {
			params.Set("actor_id", *actor)
		}
		if *hasImage {
			params.Set("has_image", "true")
		}
		if *limit > 0 {
			params.Set("limit", strconv.Itoa(*limit))
		}
		uri := "/api/admin/screen/logs"
		if enc := params.Encode(); enc != "" {
			uri += "?" + enc
		}
		b, _, err := s.api("GET", uri, nil)
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out struct {
			Items []struct {
				ID       string `json:"id"`
				At       string `json:"at"`
				DeviceID string `json:"device_id"`
				ActorID  string `json:"actor_id"`
				Action   string `json:"action"`
				WindowID string `json:"window_id"`
				HasImage bool   `json:"has_image"`
			} `json:"items"`
		}
		if err := json.Unmarshal(b, &out); err != nil {
			return printRawJSON(b)
		}
		if len(out.Items) == 0 {
			fmt.Println("画面操作ログはありません。")
			return nil
		}
		rows := make([][]string, len(out.Items))
		for i, it := range out.Items {
			img := "-"
			if it.HasImage {
				img = "あり"
			}
			rows[i] = []string{it.ID, fmtTime(it.At), orDash(it.DeviceID), orDash(it.ActorID), it.Action, orDash(it.WindowID), img}
		}
		printTable([]string{"ID", "日時", "端末", "主体", "操作", "対象", "画像"}, rows)
		return nil

	case "image":
		if len(args) < 2 {
			return errors.New("使い方: hubctl screen image <ログID> [-o 保存先]")
		}
		logID := args[1]
		safeName := filepath.Base(logID)
		if safeName == "" || safeName == "." || safeName == ".." {
			return errors.New("ログIDが不正です")
		}
		fs := flag.NewFlagSet("screen image", flag.ContinueOnError)
		outPath := fs.String("o", safeName+".png", "保存先ファイルパス")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		b, _, err := s.api("GET", "/api/admin/screen/logs/"+url.PathEscape(logID)+"/image", nil)
		if err != nil {
			return err
		}
		if err := os.WriteFile(*outPath, b, 0o600); err != nil {
			return err
		}
		fmt.Printf("画像を保存しました: %s (%d bytes)\n", *outPath, len(b))
		return nil
	default:
		return errors.New("使い方: hubctl screen <logs|image> ...")
	}
}

// ---- clipboard ----

func cliClipboard(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) < 2 {
		return errors.New("使い方: hubctl clipboard <get|set> <端末ID|名前> [テキスト] [--json]")
	}
	principals, err := s.listPrincipals()
	if err != nil {
		return err
	}
	dev, err := resolveDevice(principals, args[1])
	if err != nil {
		return err
	}
	switch args[0] {
	case "get":
		b, _, err := s.api("GET", "/api/v1/devices/"+url.PathEscape(dev.ID)+"/clipboard", nil)
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var jobOut struct {
			JobID string `json:"job_id"`
			State string `json:"state"`
			Text  string `json:"text"`
		}
		if json.Unmarshal(b, &jobOut) == nil {
			if jobOut.JobID != "" {
				fmt.Printf("ジョブを受け付けました: %s (状態: %s)\n確認: hubctl job %s\n", jobOut.JobID, orDash(jobOut.State), jobOut.JobID)
				return nil
			}
			fmt.Println(jobOut.Text)
			return nil
		}
		return printRawJSON(b)
	case "set":
		if len(args) < 3 {
			return errors.New("使い方: hubctl clipboard set <端末ID|名前> <テキスト>")
		}
		text := strings.Join(args[2:], " ")
		b, _, err := s.api("PUT", "/api/v1/devices/"+url.PathEscape(dev.ID)+"/clipboard", map[string]any{"text": text})
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var jobOut struct {
			JobID string `json:"job_id"`
			State string `json:"state"`
		}
		if json.Unmarshal(b, &jobOut) == nil && jobOut.JobID != "" {
			fmt.Printf("%s へのクリップボード更新を受け付けました: %s (状態: %s)\n", principalLabel(dev), jobOut.JobID, orDash(jobOut.State))
			return nil
		}
		fmt.Printf("%s のクリップボードを更新しました (%d bytes)\n", principalLabel(dev), len(text))
		return nil
	default:
		return errors.New("使い方: hubctl clipboard <get|set> <端末ID|名前> [テキスト]")
	}
}

// ---- mail ----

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

func cliMail(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) == 0 {
		args = []string{"list"}
	}
	switch args[0] {
	case "list":
		fs := flag.NewFlagSet("mail list", flag.ContinueOnError)
		box := fs.String("box", "inbox", "inbox|sent|all")
		unread := fs.Bool("unread", false, "未読のみ")
		limit := fs.Int("limit", 30, "取得件数")
		q := fs.String("q", "", "検索語")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		params := url.Values{}
		if *box != "" {
			params.Set("box", *box)
		}
		if *unread {
			params.Set("unread_only", "true")
		}
		if *limit > 0 {
			params.Set("limit", strconv.Itoa(*limit))
		}
		if *q != "" {
			params.Set("q", *q)
		}
		b, _, err := s.api("GET", "/api/v1/mail?"+params.Encode(), nil)
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out struct {
			Items []struct {
				ID      string `json:"id"`
				At      string `json:"created_at"`
				FromID  string `json:"from_id"`
				Subject string `json:"subject"`
			} `json:"items"`
		}
		if err := json.Unmarshal(b, &out); err != nil {
			return printRawJSON(b)
		}
		if len(out.Items) == 0 {
			fmt.Println("メールはありません。")
			return nil
		}
		rows := make([][]string, len(out.Items))
		for i, it := range out.Items {
			rows[i] = []string{it.ID, fmtTime(it.At), orDash(it.FromID), orDash(it.Subject)}
		}
		printTable([]string{"ID", "日時", "差出人", "件名"}, rows)
		return nil

	case "get":
		if len(args) < 2 {
			return errors.New("使い方: hubctl mail get <メールID> [--json]")
		}
		b, _, err := s.api("GET", "/api/v1/mail/"+url.PathEscape(args[1]), nil)
		if err != nil {
			return err
		}
		return printRawJSON(b)

	case "send":
		fs := flag.NewFlagSet("mail send", flag.ContinueOnError)
		to := fs.String("to", "", "宛先 (カンマ区切り)")
		cc := fs.String("cc", "", "CC (カンマ区切り)")
		bcc := fs.String("bcc", "", "BCC (カンマ区切り)")
		notifyCC := fs.Bool("notify-cc", false, "CCにも通知")
		notifyBCC := fs.Bool("notify-bcc", false, "BCCにも通知")
		createCall := fs.Bool("call", false, "同時に call を作成")
		subject := fs.String("subject", "", "件名")
		bodyText := fs.String("body", "", "本文")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		toList := splitCSV(*to)
		if len(toList) == 0 {
			return errors.New("--to を1件以上指定してください")
		}
		payload := map[string]any{
			"to":          toList,
			"subject":     *subject,
			"body":        *bodyText,
			"create_call": *createCall,
			"notify_cc":   *notifyCC,
			"notify_bcc":  *notifyBCC,
		}
		if c := splitCSV(*cc); len(c) > 0 {
			payload["cc"] = c
		}
		if bc := splitCSV(*bcc); len(bc) > 0 {
			payload["bcc"] = bc
		}
		b, _, err := s.api("POST", "/api/v1/mail", payload)
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		fmt.Println("送信しました。")
		return printRawJSON(b)
	default:
		return errors.New("使い方: hubctl mail <list|get|send> ...")
	}
}

// ---- guides ----

func cliGuides(s *state, args []string) error {
	wantJSON, _ := extractJSONFlag(args)
	b, _, err := s.api("GET", "/api/v1/guides", nil)
	if err != nil {
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var out struct {
		Items []struct {
			ID      string `json:"id"`
			Title   string `json:"title"`
			Summary string `json:"summary"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return printRawJSON(b)
	}
	rows := make([][]string, len(out.Items))
	for i, g := range out.Items {
		rows[i] = []string{g.ID, g.Title, g.Summary}
	}
	printTable([]string{"ID", "タイトル", "概要"}, rows)
	return nil
}

func cliGuide(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) < 1 {
		return errors.New("使い方: hubctl guide <ID> [--json]")
	}
	b, _, err := s.api("GET", "/api/v1/guides/"+url.PathEscape(args[0]), nil)
	if err != nil {
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var out struct {
		ID      string `json:"id"`
		Title   string `json:"title"`
		Body    string `json:"body"`
	}
	if err := json.Unmarshal(b, &out); err == nil && out.Body != "" {
		fmt.Printf("# %s (%s)\n\n%s\n", out.Title, out.ID, out.Body)
		return nil
	}
	return printRawJSON(b)
}

// ---- self-update ----

func cliUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	manifestURL := fs.String("manifest", os.Getenv("MCPHUB_UPDATE_MANIFEST"), "更新マニフェストの HTTPS URL (省略時は DTT-JP/mcphub Releases)")
	checkOnly := fs.Bool("check", false, "確認のみ（更新は適用しない）")
	yes := fs.Bool("yes", false, "確認プロンプトを省略して適用")
	pubKey := fs.String("pubkey", os.Getenv("MCPHUB_UPDATE_PUBKEY"), "Ed25519 公開鍵 (hex、任意)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	selfPath, selfErr := os.Executable()
	if !*checkOnly && selfErr == nil {
		if err := selfupdate.CheckWritable(selfPath); err != nil {
			return fmt.Errorf("書き込み権限がありません: %w\n`sudo hubctl update` で実行してください（または `sudo bash update.sh`）", err)
		}
	}
	effectivePub := strings.TrimSpace(*pubKey)
	if effectivePub == "" {
		effectivePub = selfupdate.DefaultPubKey
	}
	opts := selfupdate.Options{ExpectedPubKey: effectivePub}
	res, m, err := selfupdate.CheckAuto(*manifestURL, "hubctl", Version, opts)
	if err != nil {
		return err
	}
	fmt.Printf("現在: v%s / 最新: %s (%s)\n取得元: %s\n", res.CurrentVersion, res.LatestVersion, res.Platform, res.Source)
	if !res.UpdateAvailable {
		fmt.Println("すでに最新版です。")
		return nil
	}
	if res.Notes != "" {
		fmt.Printf("リリースノート: %s\n", res.Notes)
	}
	if res.AssetURL == "" {
		return fmt.Errorf("この環境 (%s) 向けのリリースファイルが見つかりません", res.Platform)
	}
	if *checkOnly {
		return nil
	}
	if !*yes {
		fmt.Print("更新を適用しますか？ [y/N]: ")
		ans, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		ans = strings.ToLower(strings.TrimSpace(ans))
		if ans != "y" && ans != "yes" {
			fmt.Println("中止しました。")
			return nil
		}
	}
	if effectivePub == "" {
		fmt.Fprintln(os.Stderr, "警告: Ed25519 公開鍵 (--pubkey / MCPHUB_UPDATE_PUBKEY) が未指定のため、HTTPS と SHA-256 のみで検証します。")
	}
	if err := selfupdate.ApplyManifest(m, Version, effectivePub, opts); err != nil {
		return err
	}
	fmt.Printf("hubctl を %s に更新しました。\n", res.LatestVersion)

	// Linux で同じディレクトリに mcphub があれば一緒に更新し、VERSION 更新とサービス再起動を行う (#13)
	if runtime.GOOS == "linux" && selfErr == nil {
		mcphubPath := filepath.Join(filepath.Dir(selfPath), "mcphub")
		if _, statErr := os.Stat(mcphubPath); statErr == nil {
			if mRes, mMan, mErr := selfupdate.CheckAuto(*manifestURL, "mcphub", Version, opts); mErr == nil && mRes.UpdateAvailable && mRes.AssetURL != "" {
				if err := selfupdate.ApplyToPath(mMan, mcphubPath, opts); err != nil {
					fmt.Fprintf(os.Stderr, "警告: mcphub の更新に失敗しました: %v\n", err)
				} else {
					fmt.Printf("mcphub を %s に更新しました。\n", mRes.LatestVersion)
				}
			}
			v := strings.TrimSpace(res.LatestVersion)
			if v != "" && !strings.HasPrefix(v, "v") {
				v = "v" + v
			}
			if v != "" {
				if _, etcErr := os.Stat("/etc/mcphub"); etcErr == nil {
					_ = os.WriteFile("/etc/mcphub/VERSION", []byte(v+"\n"), 0o644)
				}
			}
			if os.Geteuid() == 0 {
				if _, lookErr := exec.LookPath("systemctl"); lookErr == nil {
					if exec.Command("systemctl", "is-active", "--quiet", "mcphub").Run() == nil {
						if err := exec.Command("systemctl", "restart", "mcphub").Run(); err == nil {
							time.Sleep(500 * time.Millisecond)
							if exec.Command("systemctl", "is-active", "--quiet", "mcphub").Run() == nil {
								fmt.Println("mcphub サービスを再起動しました。")
							} else {
								fmt.Println("警告: 再起動後に mcphub が active になっていません。ログ: journalctl -u mcphub -n 50 --no-pager")
							}
						} else {
							fmt.Printf("警告: mcphub の再起動に失敗しました: %v\n", err)
						}
					}
				}
			} else {
				fmt.Println("mcphub サービスを再起動するには: sudo systemctl restart mcphub")
			}
		}
	}
	return nil
}
