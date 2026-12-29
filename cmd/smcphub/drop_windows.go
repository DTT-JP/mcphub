//go:build windows

package main

// dropPrivilegesToDataDirOwner は Windows では何もしない (mcphub サーバーは Linux 用)。
func dropPrivilegesToDataDirOwner(string) error { return nil }
