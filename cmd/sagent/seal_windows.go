//go:build windows

package main

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// dpapiSeal は DPAPI (CRYPTPROTECT_LOCAL_MACHINE) で暗号化する。
// 注意: CRYPTPROTECT_LOCAL_MACHINE で保護したデータは同一 PC 上の任意ユーザーが復号できるため、
// 実質的なアクセス制限は、インストーラーとエージェント自身が token.dat に設定する
// ファイル ACL (Administrators/SYSTEM のみ) である (secretfile_windows.go)。
func dpapiSeal(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("空のデータは暗号化しません")
	}
	in := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil,
		windows.CRYPTPROTECT_LOCAL_MACHINE|windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	res := make([]byte, out.Size)
	copy(res, unsafe.Slice(out.Data, out.Size))
	return res, nil
}

func dpapiOpen(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("空のデータは復号しません")
	}
	in := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	res := make([]byte, out.Size)
	copy(res, unsafe.Slice(out.Data, out.Size))
	return res, nil
}
