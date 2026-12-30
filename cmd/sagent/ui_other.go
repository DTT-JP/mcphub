//go:build !windows

package main

import (
	"context"
	"fmt"
)

// Windows 以外 (テスト用ビルド) の UI フック。すべてコンソールで動く。

func stdoutUsable() bool             { return true }
func prepareStdout(_ bool) bool      { return true }
func showInfoDialog(_, text string)  { fmt.Println(text) }
func showErrorDialog(_, text string) { fmt.Println(text) }
func showBalloon(_, text string)     { fmt.Println(text) }
func cliPrint(text string, _ bool)   { fmt.Println(text) }

// runPairGUI は Windows だけのネイティブ画面。それ以外では扱わない (コンソールのまま)。
func runPairGUI(_ context.Context, _, _, _, _ string) (handled bool, exitCode int) {
	return false, 0
}
