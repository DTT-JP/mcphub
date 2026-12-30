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
//	shubctl snp pending [--json]              GET    /api/admin/snp/pairings
//	shubctl snp approve <pairing_id> <code>   POST   /api/admin/snp/pairings/{id}/approve
//	shubctl snp deny <pairing_id>             POST   /api/admin/snp/pairings/{id}/deny
//	shubctl snp nodes [--json]                GET    /api/admin/snp/nodes
//	shubctl snp revoke <node_id>              DELETE /api/admin/snp/nodes/{id}

const snpUsage = "使い方: hubctl snp <pending | approve <pairing_id> <code> | deny <pairing_id> | nodes | revoke <node_id>> [--json]"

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

func fmtUnixTime(sec int64) string {
	if sec <= 0 {
		return "-"
	}
	return time.Unix(sec, 0).Format("2006-01-02 15:04")
}

func snpAPIErr(err error, id string) error {
	switch statusOf(err) {
	case 404:
		return fmt.Errorf("SNP の対象が見つかりません (%s)。\n  `hubctl snp pending` / `hubctl snp nodes` で一覧を確認してください", id)
	case 410:
		return fmt.Errorf("SNP のペアリング %s は期限切れまたは破棄済みです（端末側で新しいコードを発行してください）", id)
	}
	return err
}

func cliSNP(s *state, args []string) error {
	wantJSON, args := extractJSONFlag(args)
	if len(args) == 0 {
		return errors.New(snpUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "pending", "pairings", "list":
		if len(rest) != 0 {
			return errors.New("使い方: hubctl snp pending [--json]")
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
		fmt.Println("\n  承認: hubctl snp approve <pairing_id> <確認コード>    拒否: hubctl snp deny <pairing_id>")
		return nil

	case "approve":
		if len(rest) != 2 {
			return errors.New("使い方: hubctl snp approve <pairing_id> <確認コード>")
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
			return errors.New("使い方: hubctl snp deny <pairing_id>")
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
			return errors.New("使い方: hubctl snp nodes [--json]")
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
		fmt.Println("\n  失効: hubctl snp revoke <node_id>")
		return nil

	case "revoke":
		if len(rest) != 1 {
			return errors.New("使い方: hubctl snp revoke <node_id>")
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
	}
	return fmt.Errorf("不明な snp サブコマンドです: %s\n  %s", sub, snpUsage)
}
