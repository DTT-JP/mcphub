//go:build !windows

package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// testRoots は Linux 上のテストで、Windows のドライブを一時フォルダに対応づける。
var testRoots = map[byte]string{}

func setTestRoot(drive byte, dir string) {
	testRoots[drive] = dir
}

func clearTestRoots() {
	testRoots = map[byte]string{}
}

func osPathOf(norm string) (string, error) {
	root, ok := testRoots[norm[0]]
	if !ok {
		return "", jobErr("not_found", "テストではこのドライブは使えません")
	}
	if len(norm) <= 3 {
		return root, nil
	}
	return filepath.Join(root, filepath.FromSlash(norm[3:])), nil
}

func winPathOf(osPath string) (string, error) {
	abs, err := filepath.Abs(osPath)
	if err != nil {
		return "", err
	}
	for drive, root := range testRoots {
		r, _ := filepath.Abs(root)
		if abs == r {
			return string(drive) + ":/", nil
		}
		if strings.HasPrefix(abs, r+string(filepath.Separator)) {
			rel := strings.TrimPrefix(abs, r+string(filepath.Separator))
			return string(drive) + ":/" + filepath.ToSlash(rel), nil
		}
	}
	return "", errors.New("テストのルートの外です")
}

// finalPathOf は開いているファイルの実パスを返す(Linux では /proc/self/fd がリンクを解決済みのパスを出す)。
func finalPathOf(f *os.File) (string, error) {
	if t, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd())); err == nil && filepath.IsAbs(t) {
		return strings.TrimSuffix(t, " (deleted)"), nil
	}
	p, err := filepath.EvalSymlinks(f.Name())
	if err != nil {
		return "", err
	}
	return filepath.Abs(p)
}
