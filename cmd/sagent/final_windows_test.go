//go:build windows

package main

// Windows ではテスト用のルート対応づけを使わない(実ドライブを使うテストはスキップする)。
func setTestRoot(drive byte, dir string) {}

func clearTestRoots() {}
