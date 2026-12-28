//go:build !windows

package main

import "os"

// Windows 以外 (Linux テスト・ビルド) 向けのスタブ。ファイル ACL の制限は不要。
func restrictSecretFile(string) error { return nil }
func hardenStateFiles(string)         {}

func writeSecretFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0o644)
}
