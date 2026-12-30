package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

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
		return errors.New("使い方: shubctl badges [--json]")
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
			return errors.New("使い方: shubctl activity review <ID> <ok|note> [メモ]")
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

// ---- board ----

func boardThreadLines(it map[string]any) (id, title, creator, state, updated string, posts int) {
	id = strField(it, "id")
	title = strField(it, "title")
	creator = firstNonEmpty(strField(it, "creator_name"), strField(it, "creator_id"))
	state = "通常"
	if b, _ := it["pinned"].(bool); b {
		state = "固定"
	}
	if b, _ := it["locked"].(bool); b {
		if state == "固定" {
			state += "・ロック"
		} else {
			state = "ロック"
		}
	}
	updated = fmtTime(strField(it, "updated_at"))
	if n, ok := it["post_count"].(float64); ok {
		posts = int(n)
	}
	return
}

func cliBoard(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) == 0 {
		args = []string{"threads"}
	}
	switch args[0] {
	case "threads", "list":
		pos, vals, set, err := splitFlags(args[1:], "pinned")
		if err != nil {
			return err
		}
		if len(pos) > 0 {
			return errors.New("使い方: shubctl board threads [--q 語] [--limit N] [--pinned] [--json]\n  読む: shubctl board thread <ID>   投稿: shubctl board post <ID> <本文>")
		}
		limit, err := intFlag(pos, vals, set, "limit", 30, "")
		if err != nil {
			return err
		}
		params := url.Values{}
		params.Set("limit", strconv.Itoa(limit))
		if v := strings.TrimSpace(vals["q"]); v != "" {
			params.Set("q", v)
		}
		if set["pinned"] {
			params.Set("pinned", "true")
		}
		b, _, err := s.api("GET", "/api/v1/board/threads?"+params.Encode(), nil)
		if err != nil {
			if statusOf(err) == 403 {
				return fmt.Errorf("掲示板を読む権限がありません: %v", err)
			}
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out struct {
			Items []map[string]any `json:"items"`
		}
		if json.Unmarshal(b, &out) != nil {
			return printRawJSON(b)
		}
		if len(out.Items) == 0 {
			fmt.Println("掲示板のスレッドはありません。\n  作成: shubctl board new \"タイトル\" --body \"本文\"")
			return nil
		}
		rows := make([][]string, len(out.Items))
		for i, it := range out.Items {
			id, title, creator, state, updated, posts := boardThreadLines(it)
			rows[i] = []string{id, state, fmt.Sprintf("%d", posts), orDash(creator), updated, truncateWidth(title, 48)}
		}
		fmt.Printf("掲示板スレッド — %d 件\n", len(out.Items))
		printTable([]string{"ID", "状態", "投稿", "作成者", "更新", "タイトル"}, rows)
		fmt.Println("\n  読む: shubctl board thread <ID>   投稿: shubctl board post <ID> --body \"本文\"")
		return nil

	case "thread", "show":
		pos, _, _, err := splitFlags(args[1:])
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("使い方: shubctl board thread <スレッドID> [--json]")
		}
		id := strings.TrimSpace(pos[0])
		b, _, err := s.api("GET", "/api/admin/board/threads/"+url.PathEscape(id), nil)
		if err != nil {
			if statusOf(err) == 404 {
				return fmt.Errorf("スレッド %s は見つかりません。\n  次: shubctl board threads で一覧を確認してください", id)
			}
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out struct {
			Thread map[string]any   `json:"thread"`
			Posts  []map[string]any `json:"posts"`
		}
		if json.Unmarshal(b, &out) != nil {
			return printRawJSON(b)
		}
		_, title, creator, state, updated, _ := boardThreadLines(out.Thread)
		fmt.Printf("スレッド %s — %s (%s, 作成者 %s, 更新 %s)\n", id, title, state, orDash(creator), updated)
		fmt.Println(strings.Repeat("─", 60))
		for _, p := range out.Posts {
			author := firstNonEmpty(strField(p, "author_name"), strField(p, "author_id"))
			fmt.Printf("[%s] %s (%s)\n%s\n\n", fmtTime(strField(p, "created_at")), orDash(author), strField(p, "id"), strField(p, "body"))
		}
		fmt.Printf("  投稿: shubctl board post %s --body \"本文\"\n", id)
		return nil

	case "new":
		pos, vals, _, err := splitFlags(args[1:])
		if err != nil {
			return err
		}
		if len(pos) < 1 {
			return errors.New("使い方: shubctl board new \"タイトル\" --body \"本文\" [--json]")
		}
		title := strings.Join(pos, " ")
		body := vals["body"]
		if f := vals["body-file"]; f != "" {
			data, err := os.ReadFile(f)
			if err != nil {
				return fmt.Errorf("本文ファイルが読めません: %v", err)
			}
			body = string(data)
		}
		if strings.TrimSpace(body) == "" {
			return errors.New("本文がありません。--body \"本文\" か --body-file <ファイル> を指定してください。")
		}
		payload := map[string]any{"title": title, "body": body}
		b, _, err := s.api("POST", "/api/v1/board/threads", payload)
		if err != nil {
			return boardError(err)
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		fmt.Printf("スレッドを作成しました: %s — %s\n  読む: shubctl board thread %s\n", orDash(strField(out, "id")), title, orDash(strField(out, "id")))
		return nil

	case "post", "reply":
		pos, vals, _, err := splitFlags(args[1:])
		if err != nil {
			return err
		}
		if len(pos) < 1 {
			return errors.New("使い方: shubctl board post <スレッドID> [--body \"本文\" | 本文...] [--reply-to 投稿ID] [--json]")
		}
		tid := strings.TrimSpace(pos[0])
		body := vals["body"]
		if f := vals["body-file"]; f != "" {
			data, err := os.ReadFile(f)
			if err != nil {
				return fmt.Errorf("本文ファイルが読めません: %v", err)
			}
			body = string(data)
		}
		if body == "" && len(pos) > 1 {
			body = strings.Join(pos[1:], " ")
		}
		if strings.TrimSpace(body) == "" {
			return errors.New("本文がありません。--body \"本文\" を指定してください（例: shubctl board post " + tid + " --body \"了解です\"）")
		}
		payload := map[string]any{"body": body}
		if v := vals["reply-to"]; v != "" {
			payload["reply_to"] = v
		}
		b, _, err := s.api("POST", "/api/v1/board/threads/"+url.PathEscape(tid)+"/posts", payload)
		if err != nil {
			return boardError(err)
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		fmt.Printf("投稿しました: %s (スレッド %s)\n", orDash(strField(out, "id")), tid)
		return nil

	case "pin", "lock":
		field := args[0]
		jsonKey := "pinned"
		if field == "lock" {
			jsonKey = "locked"
		}
		pos, _, _, err := splitFlags(args[1:])
		if err != nil {
			return err
		}
		if len(pos) < 1 {
			return fmt.Errorf("使い方: shubctl board %s <スレッドID> [on|off] [--json]", field)
		}
		tid := pos[0]
		b, _, err := s.api("GET", "/api/admin/board/threads/"+url.PathEscape(tid), nil)
		if err != nil {
			if statusOf(err) == 404 {
				return fmt.Errorf("スレッド %s は見つかりません。\n  次: shubctl board threads で一覧を確認してください", tid)
			}
			return err
		}
		var out struct {
			Thread map[string]any `json:"thread"`
		}
		_ = json.Unmarshal(b, &out)
		cur, _ := out.Thread[jsonKey].(bool)
		want := !cur
		if len(pos) > 1 {
			switch strings.ToLower(pos[1]) {
			case "on", "true", "1", "yes":
				want = true
			case "off", "false", "0", "no":
				want = false
			default:
				return fmt.Errorf("%s は on か off で指定してください（例: shubctl board %s %s on）", pos[1], field, tid)
			}
		}
		upd, _, err := s.api("PUT", "/api/admin/board/threads/"+url.PathEscape(tid), map[string]bool{jsonKey: want})
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(upd)
		}
		label := map[string]string{"pin": "固定", "lock": "ロック"}[field]
		stateText := "解除"
		if want {
			stateText = "設定"
		}
		fmt.Printf("スレッド %s の%sを%sしました。\n", tid, label, stateText)
		return nil

	case "delete", "del", "rm":
		pos, vals, _, err := splitFlags(args[1:])
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("使い方: shubctl board delete <スレッドID> [--post <投稿ID>] [--json]")
		}
		uri := "/api/admin/board/threads/" + url.PathEscape(pos[0])
		if pid := vals["post"]; pid != "" {
			uri = "/api/admin/board/posts/" + url.PathEscape(pid)
		}
		b, _, err := s.api("DELETE", uri, nil)
		if err != nil {
			if statusOf(err) == 404 {
				return fmt.Errorf("対象は見つかりません: %v\n  次: shubctl board threads で一覧を確認してください", err)
			}
			return err
		}
		if wantJSON {
			if len(b) == 0 {
				return printRawJSON([]byte(`{"deleted":"` + pos[0] + `"}`))
			}
			return printRawJSON(b)
		}
		if vals["post"] != "" {
			fmt.Printf("投稿を削除しました: %s\n", vals["post"])
		} else {
			fmt.Printf("スレッドを削除しました: %s\n", pos[0])
		}
		return nil

	}
	return errors.New("使い方: shubctl board <threads|thread|new|post|pin|lock|delete> ...\n  一覧: shubctl board threads")
}

func boardError(err error) error {
	if statusOf(err) == 403 {
		return fmt.Errorf("掲示板へ投稿できません: %v\n  ヒント: ロックされたスレッドには管理者以外は投稿できません。オーナーの権限も確認してください。", err)
	}
	return err
}

// ---- device caps ----

func cliDeviceCaps(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) < 1 {
		return errors.New("使い方: shubctl device caps <端末ID|名前> --os <os> --display <display> --caps a,b,c [--json]")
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
		return errors.New("使い方: shubctl screen <logs|image> ...")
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
			return errors.New("使い方: shubctl screen image <ログID> [-o 保存先]")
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
		return errors.New("使い方: shubctl screen <logs|image> ...")
	}
}

// ---- clipboard ----

func cliClipboard(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) < 2 {
		return errors.New("使い方: shubctl clipboard <get|set> <端末ID|名前> [テキスト] [--json]")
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
				fmt.Printf("ジョブを受け付けました: %s (状態: %s)\n確認: shubctl job %s\n", jobOut.JobID, orDash(jobOut.State), jobOut.JobID)
				return nil
			}
			fmt.Println(jobOut.Text)
			return nil
		}
		return printRawJSON(b)
	case "set":
		if len(args) < 3 {
			return errors.New("使い方: shubctl clipboard set <端末ID|名前> <テキスト>")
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
		return errors.New("使い方: shubctl clipboard <get|set> <端末ID|名前> [テキスト]")
	}
}

// ---- mail ----

func cliMail(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) == 0 {
		args = []string{"list"}
	}
	switch args[0] {
	case "list", "ls":
		pos, vals, set, err := splitFlags(args[1:], "unread")
		if err != nil {
			return err
		}
		if len(pos) > 0 {
			return errors.New("使い方: shubctl mail list [--box inbox|sent|others|all|unread] [--unread] [--q 語] [--limit N] [--json]")
		}
		limit, err := intFlag(pos, vals, set, "limit", 30, "")
		if err != nil {
			return err
		}
		box := strings.TrimSpace(vals["box"])
		if box == "" {
			box = "inbox"
		}
		if set["unread"] {
			box = "unread"
		}
		params := url.Values{}
		params.Set("box", box)
		params.Set("limit", strconv.Itoa(limit))
		if q := strings.TrimSpace(vals["q"]); q != "" {
			params.Set("q", q)
		}
		b, _, err := s.api("GET", "/api/admin/mail?"+params.Encode(), nil)
		if err != nil {
			if statusOf(err) == 400 {
				return fmt.Errorf("%v\n  --box は inbox|sent|others|all|unread から選んでください", err)
			}
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out struct {
			Items []struct {
				ID            string `json:"id"`
				At            string `json:"created_at"`
				FromID        string `json:"from_id"`
				FromName      string `json:"from_name"`
				Subject       string `json:"subject"`
				ReadByOwner   bool   `json:"read_by_owner"`
				ThreadCount   int    `json:"thread_count"`
				HasAttachemnt bool   `json:"has_attachments"`
			} `json:"items"`
		}
		if json.Unmarshal(b, &out) != nil {
			return printRawJSON(b)
		}
		if len(out.Items) == 0 {
			fmt.Printf("メールはありません（フォルダ: %s）。\n  --box all で全件、--box sent で送信済みを表示します。\n", box)
			return nil
		}
		rows := make([][]string, len(out.Items))
		for i, it := range out.Items {
			mark := " "
			if !it.ReadByOwner && (box == "inbox" || box == "unread") {
				mark = "●"
			}
			rows[i] = []string{mark, it.ID, fmtTime(it.At), orDash(firstNonEmpty(it.FromName, it.FromID)), truncateWidth(orDash(it.Subject), 50)}
		}
		fmt.Printf("メール [%s] — %d 件\n", box, len(out.Items))
		printTable([]string{"", "ID", "日時", "差出人", "件名"}, rows)
		fmt.Println("\n  読む: shubctl mail get <ID>   送信: shubctl mail send --to 宛先 --subject 件名 --body 本文")
		return nil

	case "get", "read":
		pos, _, _, err := splitFlags(args[1:])
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("使い方: shubctl mail get <メールID> [--json]")
		}
		b, _, err := s.api("GET", "/api/admin/mail/"+url.PathEscape(pos[0]), nil)
		if err != nil {
			if statusOf(err) == 404 {
				return fmt.Errorf("メール %s は見つかりません。\n  次: shubctl mail list で一覧を確認してください", pos[0])
			}
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var m map[string]any
		if json.Unmarshal(b, &m) != nil {
			return printRawJSON(b)
		}
		subj := strField(m, "subject")
		fmt.Printf("件名: %s\n", orDash(subj))
		fmt.Printf("  差出人: %s\n", orDash(firstNonEmpty(strField(m, "from_name"), strField(m, "from_id"))))
		if to, ok := m["to_names"].([]any); ok && len(to) > 0 {
			parts := make([]string, 0, len(to))
			for _, t := range to {
				parts = append(parts, fmt.Sprint(t))
			}
			fmt.Printf("  宛先  : %s\n", strings.Join(parts, ", "))
		}
		fmt.Printf("  日時  : %s   緊急度: %s   スレッド: %s\n", fmtTime(strField(m, "created_at")), orDash(strField(m, "urgency")), orDash(strField(m, "thread_id")))
		if att, ok := m["attachment_ids"].([]any); ok && len(att) > 0 {
			parts := make([]string, 0, len(att))
			for _, a := range att {
				parts = append(parts, fmt.Sprint(a))
			}
			fmt.Printf("  添付  : %s\n", strings.Join(parts, ", "))
		}
		fmt.Println(strings.Repeat("─", 60))
		fmt.Println(strField(m, "body"))
		return nil

	case "send":
		if err := cliMailSend(s, args[1:], wantJSON); err != nil {
			return err
		}
		return nil
	}
	return errors.New("使い方: shubctl mail <list|get|send> ...\n  一覧: shubctl mail list [--box inbox|sent|others|all|unread] [--unread] [--q 語]\n  詳細: shubctl mail get <ID>\n  送信: shubctl mail send --to 宛先,宛先 --subject 件名 --body 本文 [--cc] [--bcc]")
}

func cliMailSend(s *state, args []string, wantJSON bool) error {
	pos, vals, set, err := splitFlags(args, "notify-cc", "notify-bcc")
	if err != nil {
		return err
	}
	if len(pos) > 0 && vals["body"] == "" {
		vals["body"] = strings.Join(pos, " ")
	}
	toList := splitCSV(vals["to"])
	if len(toList) == 0 {
		return errors.New("--to を1件以上指定してください（例: shubctl mail send --to owner --subject \"件名\" --body \"本文\"）")
	}
	all, err := s.listPrincipals()
	if err != nil {
		return err
	}
	resolveList := func(csv string) ([]string, error) {
		var out []string
		for _, r := range splitCSV(csv) {
			p, err := resolvePrincipal(all, r)
			if err != nil {
				return nil, err
			}
			out = append(out, p.ID)
		}
		return out, nil
	}
	toIDs, err := resolveList(vals["to"])
	if err != nil {
		return err
	}
	payload := map[string]any{
		"to":         toIDs,
		"subject":    vals["subject"],
		"body":       vals["body"],
		"notify_cc":  set["notify-cc"],
		"notify_bcc": set["notify-bcc"],
	}
	if v := vals["cc"]; v != "" {
		ids, err := resolveList(v)
		if err != nil {
			return err
		}
		payload["cc"] = ids
	}
	if v := vals["bcc"]; v != "" {
		ids, err := resolveList(v)
		if err != nil {
			return err
		}
		payload["bcc"] = ids
	}
	if v := vals["reply-to"]; v != "" {
		payload["reply_to"] = v
	}
	if v := vals["urgency"]; v != "" {
		payload["urgency"] = v
	}
	b, _, err := s.api("POST", "/api/v1/mail", payload)
	if err != nil {
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	fmt.Printf("送信しました: %s\n", orDash(strField(out, "id")))
	return nil
}

// ---- guides ----

func cliGuides(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if _, _, _, err := splitFlags(args); err != nil {
		return err
	}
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
	if json.Unmarshal(b, &out) != nil {
		return printRawJSON(b)
	}
	rows := make([][]string, len(out.Items))
	for i, g := range out.Items {
		rows[i] = []string{g.ID, g.Title, truncateWidth(g.Summary, 44)}
	}
	printTable([]string{"ID", "タイトル", "概要"}, rows)
	fmt.Println("\n  読む: shubctl guide <ID>   変更提案: shubctl guide proposals [--status pending]")
	return nil
}

func cliGuide(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) < 1 {
		return errors.New("使い方:\n  shubctl guide <ID>                       ガイド本文を表示\n  shubctl guide proposals [--status pending] [--guide ID]\n  shubctl guide proposal <提案ID>\n  shubctl guide approve <提案ID> [--reason 理由]\n  shubctl guide reject <提案ID> [--reason 理由]")
	}
	switch args[0] {
	case "proposals", "proposal-list":
		pos, vals, _, err := splitFlags(args[1:], "json")
		if err != nil {
			return err
		}
		if len(pos) > 0 {
			return errors.New("使い方: shubctl guide proposals [--status pending|approved|rejected|withdrawn|all] [--guide ガイドID] [--json]")
		}
		params := url.Values{}
		if v := vals["status"]; v != "" && v != "all" {
			params.Set("status", v)
		}
		if v := vals["guide"]; v != "" {
			params.Set("guide_id", v)
		}
		b, _, err := s.api("GET", "/api/v1/guides/proposals?"+params.Encode(), nil)
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out struct {
			Items []map[string]any `json:"items"`
		}
		if json.Unmarshal(b, &out) != nil {
			return printRawJSON(b)
		}
		if len(out.Items) == 0 {
			fmt.Println("ガイドの変更提案はありません。")
			return nil
		}
		rows := make([][]string, len(out.Items))
		for i, p := range out.Items {
			rows[i] = []string{strField(p, "id"), orDash(strField(p, "action")), orDash(strField(p, "status")), orDash(strField(p, "guide_id")), orDash(firstNonEmpty(strField(p, "author_name"), strField(p, "author_id"))), truncateWidth(orDash(strField(p, "title")), 36)}
		}
		printTable([]string{"提案ID", "種類", "状態", "ガイド", "提案者", "タイトル"}, rows)
		fmt.Println("\n  詳細: shubctl guide proposal <提案ID>   承認/拒否: shubctl guide approve|reject <提案ID> [--reason 理由]")
		return nil

	case "proposal":
		pos, _, _, err := splitFlags(args[1:])
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("使い方: shubctl guide proposal <提案ID> [--json]")
		}
		id := pos[0]
		b, _, err := s.api("GET", "/api/v1/guides/proposals/"+url.PathEscape(id), nil)
		if err != nil {
			if statusOf(err) == 404 {
				return fmt.Errorf("提案 %s は見つかりません。\n  次: shubctl guide proposals で一覧を確認してください", id)
			}
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var p map[string]any
		if json.Unmarshal(b, &p) != nil {
			return printRawJSON(b)
		}
		fmt.Printf("提案 %s — %s / %s (ガイド %s)\n", id, orDash(strField(p, "action")), orDash(strField(p, "status")), orDash(strField(p, "guide_id")))
		fmt.Printf("  タイトル: %s\n", orDash(strField(p, "title")))
		fmt.Printf("  提案者  : %s   基準版: %d\n", orDash(firstNonEmpty(strField(p, "author_name"), strField(p, "author_id"))), intField(p, "base_version"))
		if note := strField(p, "note"); note != "" {
			fmt.Printf("  メモ    : %s\n", note)
		}
		if stale, _ := p["base_version_stale"].(bool); stale {
			fmt.Println("  ⚠ 基準版が最新ではありません（承認すると最新版に適用されます）")
		}
		fmt.Printf("  概要    : %s\n", orDash(strField(p, "summary")))
		fmt.Println(strings.Repeat("─", 60))
		fmt.Println(strField(p, "body"))
		if cur, ok := p["current_guide"].(map[string]any); ok && cur != nil {
			fmt.Println(strings.Repeat("─", 60))
			fmt.Println("現在の本文:")
			fmt.Println(strField(cur, "body"))
		}
		if s := strField(p, "status"); s == "pending" {
			fmt.Printf("\n  承認: shubctl guide approve %s   拒否: shubctl guide reject %s --reason \"理由\"\n", id, id)
		}
		return nil

	case "approve", "reject":
		decision := args[0]
		pos, vals, _, err := splitFlags(args[1:])
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return fmt.Errorf("使い方: shubctl guide %s <提案ID> [--reason 理由] [--json]", decision)
		}
		id := pos[0]
		body := map[string]string{"decision": decision}
		if r := vals["reason"]; r != "" {
			body["reason"] = r
		}
		b, _, err := s.api("POST", "/api/admin/guides/proposals/"+url.PathEscape(id)+"/decision", body)
		if err != nil {
			if statusOf(err) == 409 {
				return fmt.Errorf("提案 %s はすでに処理済みです。\n  次: shubctl guide proposal %s で状態を確認してください", id, id)
			}
			if statusOf(err) == 404 {
				return fmt.Errorf("提案 %s は見つかりません。\n  次: shubctl guide proposals で一覧を確認してください", id)
			}
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		if decision == "approve" {
			fmt.Printf("提案 %s を承認しました (ガイド %s v%d)。\n", id, orDash(strField(out, "guide_id")), intField(out, "applied_version"))
		} else {
			fmt.Printf("提案 %s を拒否しました。\n", id)
		}
		return nil
	}

	id := args[0]
	b, _, err := s.api("GET", "/api/v1/guides/"+url.PathEscape(id), nil)
	if err != nil {
		if statusOf(err) == 404 {
			return fmt.Errorf("ガイド %s は見つかりません。\n  次: shubctl guides で一覧を確認してください", id)
		}
		return err
	}
	if wantJSON {
		return printRawJSON(b)
	}
	var out struct {
		ID      string `json:"id"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		Version int    `json:"version"`
	}
	if json.Unmarshal(b, &out); err == nil && out.Body != "" {
		fmt.Printf("# %s (%s v%d)\n\n%s\n", out.Title, out.ID, out.Version, out.Body)
		return nil
	}
	return printRawJSON(b)
}

func intField(m map[string]any, k string) int {
	if v, ok := m[k].(float64); ok {
		return int(v)
	}
	return 0
}

// ---- self-update ----

// Indirections so tests can exercise cliUpdate against an httptest release
// server and a temporary sibling smcphub.
var (
	updateCheck         = selfupdate.CheckAuto
	updateApply         = selfupdate.ApplyManifest
	updateApplyToPath   = selfupdate.ApplyToPath
	executablePath      = os.Executable
	stdinIsTTY          = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) }
	updateAPIBase       = ""
	updateAllowLoopback = false
	// smcphubVersionFile is where the installed smcphub version is recorded
	// when `smcphub --version` cannot be read.
	smcphubVersionFile = "/etc/smcphub/VERSION"
	// service probes (tests replace them).
	smcphubActive     = func() bool { return systemctlQuiet("is-active", "smcphub") }
	smcphubLegacyUnit = func() bool { return legacyUnitPresent("mcphub") }
	serviceRestartCmd = func() error { return exec.Command("systemctl", "restart", "smcphub").Run() }
)

func systemctlQuiet(args ...string) bool {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	return exec.Command("systemctl", args...).Run() == nil
}

// legacyUnitPresent reports whether the legacy mcphub.service unit file exists.
// It is never started/stopped/restarted by Suzume tools (warning only).
func legacyUnitPresent(name string) bool {
	for _, d := range []string{"/etc/systemd/system", "/run/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system"} {
		if _, err := os.Stat(filepath.Join(d, name+".service")); err == nil {
			return true
		}
	}
	return false
}

// parseVersionLine extracts a version like 0.3.0-Suzume.7 from command output
// such as "smcphub v0.3.0-Suzume.7" or a VERSION file line "v0.3.0-Suzume.7".
func parseVersionLine(s string) string {
	for _, f := range strings.Fields(s) {
		f = strings.TrimPrefix(strings.TrimSpace(f), "v")
		if f == "" || !strings.Contains(f, ".") {
			continue
		}
		ok := true
		for _, r := range f {
			if (r < '0' || r > '9') && r != '.' && r != '-' && r != '+' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
				ok = false
				break
			}
		}
		if ok {
			return f
		}
	}
	return ""
}

// smcphubInstalledVersion reads the actual version of the sibling smcphub
// binary: `smcphub --version` first, then /etc/smcphub/VERSION. Returns ""
// when neither can be read.
func smcphubInstalledVersion(path string) string {
	if path != "" {
		if out, err := exec.Command(path, "--version").Output(); err == nil {
			if v := parseVersionLine(string(out)); v != "" {
				return v
			}
		}
	}
	if b, err := os.ReadFile(smcphubVersionFile); err == nil {
		if v := parseVersionLine(string(b)); v != "" {
			return v
		}
	}
	return ""
}

// writeSmcphubVersionFile records the installed smcphub version next to its
// config (/etc/smcphub/VERSION) when that directory exists.
func writeSmcphubVersionFile(ver string) {
	v := strings.TrimSpace(ver)
	if v == "" {
		return
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if _, err := os.Stat(filepath.Dir(smcphubVersionFile)); err != nil {
		return
	}
	_ = os.WriteFile(smcphubVersionFile, []byte(v+"\n"), 0o644)
}

// restartSmcphubIfActive restarts smcphub.service when it is active. 旧
// mcphub.service には触らない (存在すれば警告のみ)。
func restartSmcphubIfActive() {
	if os.Geteuid() != 0 {
		fmt.Println("smcphub サービスを再起動するには: sudo systemctl restart smcphub")
		return
	}
	if _, lookErr := exec.LookPath("systemctl"); lookErr != nil {
		return
	}
	if !smcphubActive() {
		if smcphubLegacyUnit() {
			fmt.Println("警告: 旧 mcphub.service は存在しますが、別サービスなので操作しません (停止・再起動しません)。")
		}
		return
	}
	if err := serviceRestartCmd(); err != nil {
		fmt.Printf("警告: smcphub の再起動に失敗しました: %v\n", err)
		return
	}
	time.Sleep(500 * time.Millisecond)
	if smcphubActive() {
		fmt.Println("smcphub サービスを再起動しました。")
	} else {
		fmt.Println("警告: 再起動後に smcphub が active になっていません。ログ: journalctl -u smcphub -n 50 --no-pager")
	}
}

// cliUpdate updates shubctl and, independently of shubctl's own version, the
// sibling smcphub binary on Linux when it is older than the latest Suzume
// release. `shubctl update --check` reports both. Non-interactive runs must
// pass --yes (same as `smcphub update`).
func cliUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	manifestURL := fs.String("manifest", firstEnv("SMCPHUB_UPDATE_MANIFEST", "MCPHUB_UPDATE_MANIFEST"), "更新マニフェストの HTTPS URL (省略時は DTT-JP/mcphub Releases)")
	checkOnly := fs.Bool("check", false, "確認のみ（更新は適用しない）")
	yes := fs.Bool("yes", false, "確認プロンプトを省略して適用")
	pubKey := fs.String("pubkey", firstEnv("SMCPHUB_UPDATE_PUBKEY", "MCPHUB_UPDATE_PUBKEY"), "Ed25519 公開鍵 (hex、任意)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	selfPath, selfErr := executablePath()
	if !*checkOnly && selfErr == nil {
		if err := selfupdate.CheckWritable(selfPath); err != nil {
			return fmt.Errorf("書き込み権限がありません: %w\n`sudo shubctl update` で実行してください（または `sudo bash shub.sh update`）", err)
		}
	}
	effectivePub := strings.TrimSpace(*pubKey)
	if effectivePub == "" {
		effectivePub = selfupdate.DefaultPubKey
	}
	opts := selfupdate.Options{ExpectedPubKey: effectivePub, GitHubAPIBase: updateAPIBase, AllowLoopback: updateAllowLoopback}

	// 1. shubctl 本体の確認。
	selfRes, selfManifest, err := updateCheck(*manifestURL, "shubctl", Version, opts)
	if err != nil {
		return err
	}
	fmt.Printf("shubctl 現在: v%s / 最新: %s (%s)\n取得元: %s\n", selfRes.CurrentVersion, selfRes.LatestVersion, selfRes.Platform, selfRes.Source)
	if selfRes.UpdateAvailable && selfRes.AssetURL == "" {
		return fmt.Errorf("この環境 (%s) 向けの shubctl リリースファイルが見つかりません", selfRes.Platform)
	}

	// 2. 隣の smcphub を独立に確認する (shubctl が最新でも smcphub が古ければ更新する)。
	type sibling struct {
		path     string
		cur      string
		res      *selfupdate.CheckResult
		manifest *selfupdate.Manifest
	}
	var sib *sibling
	if runtime.GOOS == "linux" && selfErr == nil {
		p := filepath.Join(filepath.Dir(selfPath), "smcphub")
		if _, statErr := os.Stat(p); statErr == nil {
			cur := smcphubInstalledVersion(p)
			if cur == "" {
				// 版が読めない古い smcphub は shubctl と同じ版とみなす (従来動作)。
				cur = Version
			}
			sib = &sibling{path: p, cur: cur}
			if r, m, merr := updateCheck(*manifestURL, "smcphub", cur, opts); merr == nil {
				sib.res, sib.manifest = r, m
				fmt.Printf("smcphub 現在: v%s / 最新: %s\n", r.CurrentVersion, r.LatestVersion)
			} else {
				fmt.Fprintf(os.Stderr, "警告: smcphub の更新確認に失敗しました: %v\n", merr)
			}
		}
	}

	selfNeeds := selfRes.UpdateAvailable
	sibNeeds := sib != nil && sib.res != nil && sib.res.UpdateAvailable && sib.res.AssetURL != ""
	sibMissingAsset := sib != nil && sib.res != nil && sib.res.UpdateAvailable && sib.res.AssetURL == ""

	if !selfNeeds {
		fmt.Println("shubctl はすでに最新版です。")
	}
	if sib != nil && sib.res != nil && !sibNeeds {
		fmt.Println("smcphub はすでに最新版です。")
	}
	if sibMissingAsset {
		fmt.Fprintf(os.Stderr, "警告: この環境 (%s) 向けの smcphub リリースファイルが見つかりません\n", sib.res.Platform)
	}
	if !selfNeeds && !sibNeeds {
		return nil
	}
	if *checkOnly {
		if selfNeeds {
			fmt.Printf("更新があります: shubctl %s\n", selfRes.LatestVersion)
		}
		if sibNeeds {
			fmt.Printf("更新があります: smcphub %s\n", sib.res.LatestVersion)
		}
		return nil
	}
	if !*yes {
		if !stdinIsTTY() {
			return fmt.Errorf("非対話モードで適用するには --yes を付けて再実行してください (例: sudo shubctl update --yes)")
		}
		fmt.Print("更新を適用しますか？ [y/N]: ")
		ans, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		ans = strings.ToLower(strings.TrimSpace(ans))
		if ans != "y" && ans != "yes" {
			fmt.Println("中止しました。")
			return nil
		}
	}
	if effectivePub == "" {
		fmt.Fprintln(os.Stderr, "警告: Ed25519 公開鍵 (--pubkey / SMCPHUB_UPDATE_PUBKEY) が未指定のため、HTTPS と SHA-256 のみで検証します。")
	}
	if selfNeeds {
		if selfRes.Notes != "" {
			fmt.Printf("リリースノート: %s\n", selfRes.Notes)
		}
		if err := updateApply(selfManifest, Version, effectivePub, opts); err != nil {
			return err
		}
		fmt.Printf("shubctl を %s に更新しました。\n", selfRes.LatestVersion)
	}
	if sib == nil {
		return nil
	}
	if sibNeeds {
		if err := updateApplyToPath(sib.manifest, sib.path, opts); err != nil {
			fmt.Fprintf(os.Stderr, "警告: smcphub の更新に失敗しました: %v\n", err)
			return nil
		}
		fmt.Printf("smcphub を %s に更新しました。\n", sib.res.LatestVersion)
		writeSmcphubVersionFile(sib.res.LatestVersion)
		restartSmcphubIfActive()
		return nil
	}
	// smcphub は最新だった: VERSION の版ずれだけ実バージョンに合わせておく。
	if !sib.res.UpdateAvailable {
		writeSmcphubVersionFile(sib.res.LatestVersion)
	}
	return nil
}
