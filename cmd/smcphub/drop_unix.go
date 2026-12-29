//go:build !windows

package main

import (
	"os"
	"syscall"
)

// dropPrivilegesToDataDirOwner は root で実行されたとき、data_dir の所有者 (uid/gid) に権限を落とす。
// root のまま DB を開くと mcphub.db / -wal / -shm が root 所有で作られ、サービス (mcphub ユーザー) が
// 開けなくなるため。root でなければ何もしない。
func dropPrivilegesToDataDirOwner(dataDir string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	fi, err := os.Stat(dataDir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	uid, gid := int(st.Uid), int(st.Gid)
	if uid == 0 {
		return nil // data_dir が root 所有なら落とさない
	}
	if err := syscall.Setgroups([]int{gid}); err != nil {
		return err
	}
	if err := syscall.Setgid(gid); err != nil {
		return err
	}
	return syscall.Setuid(uid)
}
