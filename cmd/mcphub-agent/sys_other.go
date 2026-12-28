//go:build !windows

package main

import (
	"context"
	"log"
)

func defaultSysInfo() (cpu float64, memUsed, memTotal int64) { return 0, 0, 0 }

// !windows はテスト用のビルド。本物のバックエンドは Windows にしかない。
func newBackend(_ *log.Logger) Backend { return stubBackend{} }

type stubBackend struct{}

func (stubBackend) Windows() ([]Window, error) {
	return nil, jobErr("unsupported", "この機能は Windows 版だけで動きます")
}
func (stubBackend) WindowRect(string) (Rect, bool)     { return Rect{}, false }
func (stubBackend) WindowMeta(string) (string, string) { return "", "" }
func (stubBackend) Capture(string, int64, CaptureOpts) ([]byte, string, Rect, error) {
	return nil, "", Rect{}, jobErr("unsupported", "この機能は Windows 版だけで動きます")
}
func (stubBackend) Input(InputOp, Rect) error {
	return jobErr("unsupported", "この機能は Windows 版だけで動きます")
}
func (stubBackend) WindowState(WindowStateOp) error {
	return jobErr("unsupported", "この機能は Windows 版だけで動きます")
}
func (stubBackend) Obscured(string, Point) bool { return false }
func (stubBackend) SecureDesktop() bool         { return false }
func (stubBackend) Command(ctx context.Context, _ CommandReq, _ func(string, []byte)) (int, error) {
	return -1, jobErr("unsupported", "この機能は Windows 版だけで動きます")
}

// startTray は Windows だけ。それ以外では何もしない。
func startTray(_ *Agent, _ trayInfo, _ func()) func() { return nil }
