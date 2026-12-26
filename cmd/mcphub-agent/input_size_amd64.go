//go:build amd64

package main

import "unsafe"

// sizeof(INPUT) は Windows amd64 で 40 バイト、MOUSEINPUT は 32、KEYBDINPUT は 24。
// 違っていたらコンパイルエラーにして、SendInput の ERROR_INVALID_PARAMETER を防ぐ。
var _ [40 - int(unsafe.Sizeof(winINPUT{}))]byte
var _ [int(unsafe.Sizeof(winINPUT{})) - 40]byte
var _ [32 - int(unsafe.Sizeof(winMOUSEINPUT{}))]byte
var _ [int(unsafe.Sizeof(winMOUSEINPUT{})) - 32]byte
var _ [24 - int(unsafe.Sizeof(winKEYBDINPUT{}))]byte
var _ [int(unsafe.Sizeof(winKEYBDINPUT{})) - 24]byte
