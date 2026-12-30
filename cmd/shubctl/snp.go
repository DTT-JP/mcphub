package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"mcphub/internal/snp"
)

// ---- Suzume Node Protocol v0.2 管理コマンド (shubctl snp ...) ----
//
//	shubctl snp pending [--json]                         GET    /api/admin/snp/pairings
//	shubctl snp approve <pairing_id> <code>              POST   /api/admin/snp/pairings/{id}/approve
//	shubctl snp deny <pairing_id>                        POST   /api/admin/snp/pairings/{id}/deny
//	shubctl snp nodes [--json]                           GET    /api/admin/snp/nodes
//	shubctl snp revoke <node_id>                         DELETE /api/admin/snp/nodes/{id}
//	shubctl snp ops <node_id> [--json]                   GET    /api/admin/snp/nodes/{id}/manifest
//	shubctl snp approve-ops <node_id> (--all | <op>...)  PUT    /api/admin/snp/nodes/{id}/manifest/operations/{op}

const snpUsage = "使い方: shubctl snp <pending | approve <pairing_id> <code> | deny <pairing_id> | nodes | revoke <node_id> | ops <node_id> | approve-ops <node_id> (--all | <op>...)> [--json]\n  `shubctl snp --help` で詳しい説明を表示します。"

// isSNPHelpArg reports whether arg asks for help on the snp command.
func isSNPHelpArg(arg string) bool {
	switch strings.TrimSpace(arg) {
	case "help", "-h", "--help", "-help", "?":
		return true
	}
	return false
}

// snpHelpText is the dedicated `shubctl snp` help. It needs no client.json and
// is printed before load() is called.
func snpHelpText() string {
	return strings.Join([]string{
		"shubctl snp — Suzume Node Protocol (SNP v0.2) 端末の登録・マニフェスト管理",
		"",
		"  使い方: shubctl snp <サブコマンド> [引数] [--json]",
		"  ※ `shubctl snp --help` / `shubctl help snp` は client.json が無くても表示できます。",
		"",
		"■ サブコマンド一覧 (7)",
		"  snp pending [--json]",
		"      承認待ちの SNP ペアリングを一覧表示 (pairing_id・確認コード XXXX-XXXX・状態・残り)",
		"  snp approve <pairing_id> <確認コード>",
		"      sagent のペアリング画面に表示された pairing_id と確認コードを承認",
		"      (確認コードは小文字・ハイフン・空白・Crockford の I/L→1・O→0 を正規化)",
		"  snp deny <pairing_id>",
		"      承認待ちの SNP ペアリングを拒否",
		"  snp nodes [--json]",
		"      SNP 端末の一覧 (node_id・名前・状態・版・最終通信)",
		"  snp revoke <node_id>",
		"      SNP 端末を失効させる (端末は再登録が必要)",
		"  snp ops <node_id> [--json]",
		"      端末のマニフェスト操作一覧 (操作名・status: approved / pending / denied など)",
		"      標準の std.* 19 操作は持ち主承認済みの端末で自動承認されます。",
		"      dev.* / x.* は手動承認 (snp approve-ops) が必要です。",
		"  snp approve-ops <node_id> (--all | <op>...)",
		"      マニフェスト操作を承認する: --all で全操作、または操作名を並べて指定",
		"      例: shubctl snp approve-ops n_xxxx std.shell.exec",
		"          shubctl snp approve-ops n_xxxx --all",
		"",
		"■ よく使う流れ",
		"  1. shubctl snp pending                    … pairing_id と確認コードを確認",
		"  2. shubctl snp approve p_xxx ABCD-2345    … 端末登録を承認 (sagent が node_id を受領)",
		"  3. shubctl snp ops n_xxx                  … マニフェスト操作の承認状態を確認",
		"  4. shubctl snp approve-ops n_xxx --all    … 未承認の操作をまとめて承認",
		"",
		"■ メモ",
		"  ・旧 /api/v1 のペアリングとは別です。sagent.exe の登録は snp サブコマンドで承認します。",
		"  ・--json を付けると Hub の応答 JSON をそのまま出力します。",
		"  ・409 エラーは「端末の鍵公開待ち (awaiting_reveal)」か「既に承認・拒否・破棄済み」です。",
		"    `shubctl snp pending` で状態を確認してください。",
	}, "\n")
}

// snpSubHelp returns the usage line for one snp subcommand ("" when unknown).
func snpSubHelp(sub string) string {
	switch sub {
	case "pending", "pairings", "list":
		return "使い方: shubctl snp pending [--json]\n  承認待ちの SNP ペアリングを一覧表示します。"
	case "approve":
		return "使い方: shubctl snp approve <pairing_id> <確認コード>\n  例: shubctl snp approve p_abc123 ABCD-2345\n  確認コードは小文字・ハイフン・空白・Crockford (I/L→1, O→0) を正規化します。"
	case "deny":
		return "使い方: shubctl snp deny <pairing_id>\n  承認待ちの SNP ペアリングを拒否します。"
	case "nodes":
		return "使い方: shubctl snp nodes [--json]\n  SNP 端末の一覧 (node_id・名前・状態・版・最終通信) を表示します。"
	case "revoke":
		return "使い方: shubctl snp revoke <node_id>\n  SNP 端末を失効させます (端末は再登録が必要)。"
	case "ops":
		return "使い方: shubctl snp ops <node_id> [--json]\n  端末のマニフェスト操作一覧 (操作名・status) を表示します。"
	case "approve-ops":
		return "使い方: shubctl snp approve-ops <node_id> (--all | <op>...)\n  マニフェスト操作を承認します。例: shubctl snp approve-ops n_xxxx --all"
	}
	return ""
}

type snpPairingItem struct {
	PairingID        string   `json:"pairing_id"`
	Name             string   `json:"name"`
	Platform         string   `json:"platform"`
	Software         string   `json:"software"`
	Host             string   `json:"host"`
	State            string   `json:"state"`
	Attempts         int      `json:"attempts"`
	ExpiresAt        int64    `json:"expires_at"`
	ExpiresIn        int64    `json:"expires_in"`
	ConfirmationCode string   `json:"confirmation_code"`
	Tags             []string `json:"tags"`
}

type snpNodeItem struct {
	NodeID       string          `json:"node_id"`
	Name         string          `json:"name"`
	Platform     string          `json:"platform"`
	Software     string          `json:"software"`
	Host         string          `json:"host"`
	KeyID        string          `json:"keyid"`
	Status       string          `json:"status"`
	CreatedAt    int64           `json:"created_at"`
	RevokedAt    int64           `json:"revoked_at"`
	LastSeenAt   int64           `json:"last_seen_at"`
	Stopped      bool            `json:"stopped"`
	Elevated     bool            `json:"elevated"`
	Features     map[string]bool `json:"features"`
	ManifestHash string          `json:"manifest_hash"`
}

type snpManifestOpItem struct {
	Name   string `json:"name"`
	Hash   string `json:"hash"`
	Status string `json:"status"`
}

func fmtUnixTime(sec int64) string {
	if sec <= 0 {
		return "-"
	}
	return time.Unix(sec, 0).Format("2006-01-02 15:04")
}

func snpAPIErr(err error, id string) error {
	switch statusOf(err) {
	case 404:
		return fmt.Errorf("SNP の対象が見つかりません (%s)。\n  `shubctl snp pending` / `shubctl snp nodes` で一覧を確認してください", id)
	case 409:
		return fmt.Errorf("SNP のペアリング %s は端末の鍵公開待ち、または既に処理済み（承認済み・拒否済み・破棄済み）です。\n  `shubctl snp pending` で状態を確認してください（状態が awaiting_reveal のときは、端末側でペアリング画面を開いたまま鍵公開が届くのを待ちます）\n  詳細: %v", id, err)
	case 410:
		return fmt.Errorf("SNP のペアリング %s は期限切れまたは破棄済みです（端末側で新しいコードを発行してください）", id)
	}
	return err
}

func cliSNP(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) == 0 || isSNPHelpArg(args[0]) {
		fmt.Println(snpHelpText())
		return nil
	}
	sub, rest := args[0], args[1:]
	if len(rest) > 0 && isSNPHelpArg(rest[0]) {
		if h := snpSubHelp(sub); h != "" {
			fmt.Println(h)
			return nil
		}
	}
	switch sub {
	case "pending", "pairings", "list":
		if len(rest) != 0 {
			return errors.New("使い方: shubctl snp pending [--json]")
		}
		b, _, err := s.api("GET", "/api/admin/snp/pairings", nil)
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out struct {
			Items []snpPairingItem `json:"items"`
		}
		if json.Unmarshal(b, &out) != nil {
			return printRawJSON(b)
		}
		if len(out.Items) == 0 {
			fmt.Println("承認待ちの SNP ペアリングはありません。")
			return nil
		}
		rows := make([][]string, len(out.Items))
		for i, it := range out.Items {
			left := "-"
			if it.ExpiresIn > 0 {
				left = fmt.Sprintf("%d分", (it.ExpiresIn+59)/60)
			}
			rows[i] = []string{it.PairingID, orDash(it.Name), orDash(it.State), orDash(it.ConfirmationCode), orDash(it.Platform), left}
		}
		fmt.Printf("SNP ペアリング待ち — %d 件\n", len(out.Items))
		printTable([]string{"pairing_id", "名前", "状態", "確認コード", "プラットフォーム", "残り"}, rows)
		fmt.Println("\n  承認: shubctl snp approve <pairing_id> <確認コード>    拒否: shubctl snp deny <pairing_id>")
		return nil

	case "approve":
		if len(rest) != 2 {
			return errors.New("使い方: shubctl snp approve <pairing_id> <確認コード>")
		}
		id := rest[0]
		normalized := snp.NormalizeConfirmationCode(rest[1])
		if len(normalized) != 8 {
			return fmt.Errorf("確認コードは 8 文字（例: ABCD-2345）で入力してください: %q", rest[1])
		}
		code := snp.FormatConfirmationCode(normalized)
		if _, _, err := s.api("POST", "/api/admin/snp/pairings/"+url.PathEscape(id)+"/approve", map[string]string{"code": code}); err != nil {
			return snpAPIErr(err, id)
		}
		if wantJSON {
			return printRawJSON([]byte(`{"approved":"` + id + `","code":"` + code + `"}`))
		}
		fmt.Printf("SNP の端末登録を承認しました: pairing_id=%s  確認コード=%s\n  端末が結果を受け取ると登録が完了します (node_id が発行されます)。\n", id, code)
		return nil

	case "deny":
		if len(rest) != 1 {
			return errors.New("使い方: shubctl snp deny <pairing_id>")
		}
		id := rest[0]
		if _, _, err := s.api("POST", "/api/admin/snp/pairings/"+url.PathEscape(id)+"/deny", nil); err != nil {
			return snpAPIErr(err, id)
		}
		if wantJSON {
			return printRawJSON([]byte(`{"denied":"` + id + `"}`))
		}
		fmt.Printf("SNP の端末登録を拒否しました: pairing_id=%s\n", id)
		return nil

	case "nodes":
		if len(rest) != 0 {
			return errors.New("使い方: shubctl snp nodes [--json]")
		}
		b, _, err := s.api("GET", "/api/admin/snp/nodes", nil)
		if err != nil {
			return err
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out struct {
			Items []snpNodeItem `json:"items"`
		}
		if json.Unmarshal(b, &out) != nil {
			return printRawJSON(b)
		}
		if len(out.Items) == 0 {
			fmt.Println("SNP 端末はまだ登録されていません。")
			return nil
		}
		rows := make([][]string, len(out.Items))
		for i, it := range out.Items {
			state := it.Status
			if it.Stopped {
				state += " (停止)"
			}
			rows[i] = []string{it.NodeID, orDash(it.Name), orDash(state), strings.TrimPrefix(orDash(it.Software), "sagent/"), orDash(it.Platform), fmtUnixTime(it.LastSeenAt)}
		}
		fmt.Printf("SNP 端末 — %d 件\n", len(out.Items))
		printTable([]string{"node_id", "名前", "状態", "ソフトウェア", "プラットフォーム", "最終通信"}, rows)
		fmt.Println("\n  失効: shubctl snp revoke <node_id>    操作一覧: shubctl snp ops <node_id>")
		return nil

	case "revoke":
		if len(rest) != 1 {
			return errors.New("使い方: shubctl snp revoke <node_id>")
		}
		id := rest[0]
		if _, _, err := s.api("DELETE", "/api/admin/snp/nodes/"+url.PathEscape(id), nil); err != nil {
			return snpAPIErr(err, id)
		}
		if wantJSON {
			return printRawJSON([]byte(`{"revoked":"` + id + `"}`))
		}
		fmt.Printf("SNP 端末を失効させました: node_id=%s\n", id)
		return nil

	case "ops":
		if len(rest) != 1 {
			return errors.New("使い方: shubctl snp ops <node_id> [--json]")
		}
		id := rest[0]
		b, _, err := s.api("GET", "/api/admin/snp/nodes/"+url.PathEscape(id)+"/manifest", nil)
		if err != nil {
			return snpAPIErr(err, id)
		}
		if wantJSON {
			return printRawJSON(b)
		}
		var out struct {
			NodeID       string              `json:"node_id"`
			Name         string              `json:"name"`
			ManifestHash string              `json:"manifest_hash"`
			Operations   []snpManifestOpItem `json:"operations"`
			Docs         []struct {
				ID     string `json:"id"`
				Hash   string `json:"hash"`
				Status string `json:"status"`
			} `json:"docs"`
		}
		if json.Unmarshal(b, &out) != nil {
			return printRawJSON(b)
		}
		if len(out.Operations) == 0 {
			fmt.Printf("SNP 端末 %s のマニフェスト操作はまだ登録されていません。\n", id)
			return nil
		}
		rows := make([][]string, len(out.Operations))
		for i, op := range out.Operations {
			rows[i] = []string{op.Name, orDash(op.Status)}
		}
		name := out.Name
		if name == "" {
			name = id
		}
		fmt.Printf("SNP マニフェスト操作 — %s (%s) %d 件\n", name, id, len(out.Operations))
		printTable([]string{"操作", "状態"}, rows)
		if len(out.Docs) > 0 {
			fmt.Printf("\n  ドキュメント — %d 件\n", len(out.Docs))
		}
		fmt.Println("\n  承認: shubctl snp approve-ops <node_id> (--all | <op>...)")
		return nil

	case "approve-ops", "approve-op":
		if len(rest) < 2 {
			return errors.New("使い方: shubctl snp approve-ops <node_id> (--all | <op>...)")
		}
		id := rest[0]
		var wantAll bool
		var ops []string
		for _, a := range rest[1:] {
			if a == "--all" || a == "all" {
				wantAll = true
			} else {
				ops = append(ops, a)
			}
		}
		if wantAll && len(ops) > 0 {
			return errors.New("--all と個別の操作名は同時に指定できません")
		}
		if wantAll {
			b, _, err := s.api("GET", "/api/admin/snp/nodes/"+url.PathEscape(id)+"/manifest", nil)
			if err != nil {
				return snpAPIErr(err, id)
			}
			var out struct {
				Operations []snpManifestOpItem `json:"operations"`
			}
			if json.Unmarshal(b, &out) != nil {
				return errors.New("マニフェスト一覧の応答を読めません")
			}
			for _, op := range out.Operations {
				ops = append(ops, op.Name)
			}
			if len(ops) == 0 {
				fmt.Printf("SNP 端末 %s のマニフェスト操作はありません。\n", id)
				return nil
			}
		}
		approved := make([]string, 0, len(ops))
		for _, op := range ops {
			if _, _, err := s.api("PUT", "/api/admin/snp/nodes/"+url.PathEscape(id)+"/manifest/operations/"+url.PathEscape(op), map[string]string{"status": "approved"}); err != nil {
				return snpAPIErr(err, id+"/"+op)
			}
			approved = append(approved, op)
		}
		if wantJSON {
			b, _ := json.Marshal(map[string]any{"node_id": id, "approved": approved})
			return printRawJSON(b)
		}
		fmt.Printf("SNP マニフェスト操作を承認しました: node_id=%s (%d 件)\n", id, len(approved))
		for _, op := range approved {
			fmt.Println("  - " + op)
		}
		return nil
	}
	return fmt.Errorf("不明な snp サブコマンドです: %s\n  %s", sub, snpUsage)
}
