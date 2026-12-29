//go:build windows

package main

import (
	"encoding/base64"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// osPathOf は検証済みの "C:/a/b" を Windows のパスへ。
func osPathOf(norm string) (string, error) {
	return strings.ReplaceAll(norm, "/", `\`), nil
}

// winPathOf は GetFinalPathNameByHandle が返す "\\?\C:\a\b" などを比較用の "C:/a/b" にする。
func winPathOf(osPath string) (string, error) {
	p := osPath
	if strings.HasPrefix(p, `\\?\UNC\`) {
		return "", jobErr("path_mismatch", "ネットワークパスは使えません")
	}
	p = strings.TrimPrefix(p, `\\?\`)
	return strings.ReplaceAll(p, `\`, "/"), nil
}

// finalPathOf は開いているハンドルの実パスを返す。シンボリックリンク・ジャンクション・
// 8.3形式の短縮名はすべて解決された長い名前になる。
func finalPathOf(f *os.File) (string, error) {
	h := windows.Handle(f.Fd())
	buf := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0 /*FILE_NAME_NORMALIZED*/)
		if err != nil {
			return "", err
		}
		if int(n) < len(buf) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		if n > 32768 {
			return "", jobErr("path_mismatch", "パスが長すぎます")
		}
		buf = make([]uint16, n+1)
	}
}
