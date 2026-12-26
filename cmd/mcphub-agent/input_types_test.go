package main

import (
	"encoding/binary"
	"testing"
	"unsafe"
)

// SendInput に渡す INPUT の形。amd64 で 40 バイトちょうどでないと
// ERROR_INVALID_PARAMETER になる (以前 [40]byte のせいで 48 バイトになっていた)。
func TestInputStructLayout(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("64bit (amd64) の配置だけを確かめる")
	}
	if got := unsafe.Sizeof(winINPUT{}); got != 40 {
		t.Fatalf("sizeof(INPUT) = %d, want 40", got)
	}
	if got := unsafe.Sizeof(winMOUSEINPUT{}); got != 32 {
		t.Fatalf("sizeof(MOUSEINPUT) = %d, want 32", got)
	}
	if got := unsafe.Sizeof(winKEYBDINPUT{}); got != 24 {
		t.Fatalf("sizeof(KEYBDINPUT) = %d, want 24", got)
	}

	// キーボード (VK_RETURN = 0x0D)
	k := keyInput(0x0D, 0)
	kb := (*[40]byte)(unsafe.Pointer(&k))
	if binary.LittleEndian.Uint32(kb[0:]) != inputKeyboard {
		t.Fatalf("type = %d, want %d", binary.LittleEndian.Uint32(kb[0:]), inputKeyboard)
	}
	if binary.LittleEndian.Uint16(kb[8:]) != 0x0D {
		t.Fatalf("wVk = %#x, want 0x0d", binary.LittleEndian.Uint16(kb[8:]))
	}
	if binary.LittleEndian.Uint16(kb[10:]) != 0 || binary.LittleEndian.Uint32(kb[12:]) != 0 {
		t.Fatalf("scan/flags が 0 でない: % x", kb[8:16])
	}
	if binary.LittleEndian.Uint64(kb[24:]) != 0 {
		t.Fatalf("dwExtraInfo が 0 でない: % x", kb[24:32])
	}

	// キーアップ (keyUp)
	ku := keyInput(0x0D, keyUp)
	kub := (*[40]byte)(unsafe.Pointer(&ku))
	if binary.LittleEndian.Uint32(kub[12:]) != keyUp {
		t.Fatalf("dwFlags = %#x, want %#x", binary.LittleEndian.Uint32(kub[12:]), keyUp)
	}

	// Unicode 文字入力 ('あ' = 0x3042)
	u := keyUnicodeInput(0x3042, keyUp)
	ub := (*[40]byte)(unsafe.Pointer(&u))
	if binary.LittleEndian.Uint16(ub[10:]) != 0x3042 {
		t.Fatalf("wScan = %#x, want 0x3042", binary.LittleEndian.Uint16(ub[10:]))
	}
	if binary.LittleEndian.Uint32(ub[12:]) != keyUnicode|keyUp {
		t.Fatalf("dwFlags = %#x, want %#x", binary.LittleEndian.Uint32(ub[12:]), keyUnicode|keyUp)
	}

	// マウス (左ボタン押下, dx=10, dy=20)
	m := mouseInput(mouseLeftDown, 10, 20, 0)
	mb := (*[40]byte)(unsafe.Pointer(&m))
	if binary.LittleEndian.Uint32(mb[0:]) != inputMouse {
		t.Fatalf("type = %d, want %d", binary.LittleEndian.Uint32(mb[0:]), inputMouse)
	}
	if int32(binary.LittleEndian.Uint32(mb[8:])) != 10 || int32(binary.LittleEndian.Uint32(mb[12:])) != 20 {
		t.Fatalf("dx,dy = %d,%d, want 10,20", int32(binary.LittleEndian.Uint32(mb[8:])), int32(binary.LittleEndian.Uint32(mb[12:])))
	}
	if binary.LittleEndian.Uint32(mb[20:]) != mouseLeftDown {
		t.Fatalf("mouse dwFlags = %#x, want %#x", binary.LittleEndian.Uint32(mb[20:]), mouseLeftDown)
	}
}
