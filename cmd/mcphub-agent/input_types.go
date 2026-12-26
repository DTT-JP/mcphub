// Windows の sendinput に渡す INPUT / MOUSEINPUT / KEYBDINPUT のメモリ配置。
// Windows 固有の呼び出し(SendInput)は screen_windows.go にあるが、構造体の形は
// どの OS ビルドでも同じにして、レイアウトをテストで確かめられるようにしている。
//
// Windows x64 の INPUT は 40 バイト:
//
//	offset 0  : DWORD type (4)
//	offset 4  : パディング (4)
//	offset 8  : 共用体 MOUSEINPUT(32) / KEYBDINPUT(24) / HARDWAREINPUT(8) → 32 バイト
//
// 以前は共用体の部分を [40]byte にしていたため sizeof が 48 になり、
// SendInput が ERROR_INVALID_PARAMETER (「The parameter is incorrect.」) で失敗していた。
package main

import "unsafe"

type winMOUSEINPUT struct {
	Dx        int32   // 0
	Dy        int32   // 4
	MouseData uint32  // 8
	Flags     uint32  // 12
	Time      uint32  // 16
	_         uint32  // 20 (64bit でのパディング)
	ExtraInfo uintptr // 24
}

type winKEYBDINPUT struct {
	Vk        uint16  // 0
	Scan      uint16  // 2
	Flags     uint32  // 4
	Time      uint32  // 8
	_         uint32  // 12 (64bit でのパディング)
	ExtraInfo uintptr // 16
}

// winINPUT の Data は 32 バイトちょうど (WININPUT 全体で 40 バイト)。
type winINPUT struct {
	Type uint32
	_    uint32
	Data [32]byte
}

const (
	inputMouse    = 0
	inputKeyboard = 1

	mouseMove       = 0x0001
	mouseLeftDown   = 0x0002
	mouseLeftUp     = 0x0004
	mouseRightDown  = 0x0008
	mouseRightUp    = 0x0010
	mouseMiddleDown = 0x0020
	mouseMiddleUp   = 0x0040
	mouseWheel      = 0x0800
	mouseHWheel     = 0x01000

	keyUnicode = 0x0004
	keyUp      = 0x0002
)

func mouseInput(flags uint32, dx, dy int32, data uint32) winINPUT {
	var in winINPUT
	in.Type = inputMouse
	mi := (*winMOUSEINPUT)(unsafe.Pointer(&in.Data[0]))
	*mi = winMOUSEINPUT{Dx: dx, Dy: dy, MouseData: data, Flags: flags}
	return in
}

func keyInput(vk uint16, flags uint32) winINPUT {
	var in winINPUT
	in.Type = inputKeyboard
	ki := (*winKEYBDINPUT)(unsafe.Pointer(&in.Data[0]))
	*ki = winKEYBDINPUT{Vk: vk, Scan: 0, Flags: flags}
	return in
}

func keyUnicodeInput(unit uint16, flags uint32) winINPUT {
	var in winINPUT
	in.Type = inputKeyboard
	ki := (*winKEYBDINPUT)(unsafe.Pointer(&in.Data[0]))
	*ki = winKEYBDINPUT{Scan: unit, Flags: keyUnicode | flags}
	return in
}
