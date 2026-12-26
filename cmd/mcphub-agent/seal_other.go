//go:build !windows

package main

import "errors"

// テストでは tokenStore の seal/open を差し替える。コマンド本体は Windows 用。
func dpapiSeal(data []byte) ([]byte, error) {
	return nil, errors.New("DPAPI は Windows 版だけで使えます")
}

func dpapiOpen(data []byte) ([]byte, error) {
	return nil, errors.New("DPAPI は Windows 版だけで使えます")
}
