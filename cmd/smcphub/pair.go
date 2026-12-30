package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"mcphub/internal/hub"
)

// pairUsageText は mcphub pair の使い方。
func pairUsageText() string {
	return "使い方: smcphub [-config hub.toml] pair <8文字のコード>\n  例: smcphub -config /etc/smcphub/hub.toml pair ABCD-2345"
}

// readPairCodeArg は引数からコードを取り出す。引数省略時は TTY のときだけ対話入力する。
func readPairCodeArg(args []string, in *bufio.Reader, stdinTTY bool, out io.Writer) (string, error) {
	if len(args) > 1 {
		return "", errors.New(pairUsageText())
	}
	if len(args) == 1 {
		code := strings.TrimSpace(args[0])
		if code == "" {
			return "", errors.New(pairUsageText())
		}
		return code, nil
	}
	if !stdinTTY {
		return "", errors.New(pairUsageText())
	}
	fmt.Fprint(out, "ペアリングコード (端末に表示された英数字8文字、例: ABCD-2345): ")
	line, err := in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	code := strings.TrimSpace(line)
	if code == "" {
		return "", errors.New("コードが入力されていません")
	}
	return code, nil
}

// recoverGuideText は mcphub recover のあとの案内。
func recoverGuideText() string {
	return "全クライアント・端末・セッションを無効化しました。\n" +
		"新しい端末は『登録』(WebUI の登録 / hubctl pair <URL> <名前> / Windows エージェントの登録画面) で\n" +
		"英数字 8 文字コード (XXXX-XXXX) を発行し、このサーバーで `mcphub pair XXXX-XXXX` を実行して承認してください。\n" +
		"(1台目の Owner が居ない場合は、承認時に name=\"owner\" の管理者を自動作成します)"
}

// runPair はローカル CLI `mcphub pair <8文字>` の本体。
// 設定を読んでから data_dir が root 所有のときは data_dir の所有者へ権限を落とし (DB/WAL の所有者を壊さない)、
// DB を開いて共通の承認ロジック (ApprovePairingCode) を実行する。
func runPair(cfgPath string, args []string, in io.Reader, stdinTTY bool, out io.Writer) error {
	var c config
	if _, err := toml.DecodeFile(cfgPath, &c); err != nil {
		return fmt.Errorf("設定ファイル (%s) を読めません: %v", cfgPath, err)
	}
	code, err := readPairCodeArg(args, bufio.NewReader(in), stdinTTY, out)
	if err != nil {
		return err
	}
	if strings.TrimSpace(c.DataDir) == "" {
		return fmt.Errorf("設定ファイル (%s) に data_dir がありません", cfgPath)
	}
	// data_dir は既に存在している必要がある (root で新規作成して所有者を変えない)。
	if _, err := os.Stat(c.DataDir); err != nil {
		return errors.New(formatDBOpenError(cfgPath, c.DataDir, err))
	}
	if err := dropPrivilegesToDataDirOwner(c.DataDir); err != nil {
		return fmt.Errorf("data_dir の所有者に権限を降格できませんでした: %w", err)
	}
	h, err := hub.Open(filepath.Join(c.DataDir, "smcphub.db"))
	if err != nil {
		return errors.New(formatDBOpenError(cfgPath, c.DataDir, err))
	}
	defer h.Close()

	res, pe := h.ApprovePairingCode(code, "")
	if pe != nil {
		if pe.Hint != "" {
			return fmt.Errorf("%s (コード: %s / %s)", pe.Message, pe.Code, pe.Hint)
		}
		return fmt.Errorf("%s (コード: %s)", pe.Message, pe.Code)
	}
	fmt.Fprintf(out, "登録しました: %s（%s）\n", res.Name, res.Kind)
	if res.OwnerCreated {
		fmt.Fprintf(out, "1台目として管理者「owner」を作成し、Owner 権限を付与しました。\n")
	}
	return nil
}
