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

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unsafe"
)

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

	mouseMove        = 0x0001
	mouseLeftDown    = 0x0002
	mouseLeftUp      = 0x0004
	mouseRightDown   = 0x0008
	mouseRightUp     = 0x0010
	mouseMiddleDown  = 0x0020
	mouseMiddleUp    = 0x0040
	mouseWheel       = 0x0800
	mouseHWheel      = 0x01000
	mouseVirtualDesk = 0x4000 // MOUSEEVENTF_VIRTUALDESK
	mouseAbsolute    = 0x8000 // MOUSEEVENTF_ABSOLUTE

	keyUnicode = 0x0004
	keyUp      = 0x0002

	vkShift   = 0x10
	vkControl = 0x11
)

// vkScanCode は仮想キー → スキャンコードの変換。Windows 版で MapVirtualKeyW を差し込む。
// Linux 上のテストでは nil のままで scan = 0。
var vkScanCode func(uint16) uint16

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
	scan := uint16(0)
	if vkScanCode != nil {
		scan = vkScanCode(vk)
	}
	*ki = winKEYBDINPUT{Vk: vk, Scan: scan, Flags: flags}
	return in
}

func keyUnicodeInput(unit uint16, flags uint32) winINPUT {
	var in winINPUT
	in.Type = inputKeyboard
	ki := (*winKEYBDINPUT)(unsafe.Pointer(&in.Data[0]))
	*ki = winKEYBDINPUT{Scan: unit, Flags: keyUnicode | flags}
	return in
}

// ---- 仮想デスクトップの絶対座標 ----
//
// SendInput の MOUSEEVENTF_MOVE は MOUSEEVENTF_ABSOLUTE を付けないと
// 「今の位置から (dx, dy) だけ動かす」相対移動になる。v0.1.4 までは
// SetCursorPos(x, y) のあとに MOUSEEVENTF_MOVE を (x, y) 付きで送っていたため、
// クリックのたびにカーソルが (+x, +y) 吹き飛んでいた (画面右下 1920×1080 など)。
//
// MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK のときは、仮想デスクトップ全体
// (SM_XVIRTUALSCREEN, SM_YVIRTUALSCREEN, SM_CXVIRTUALSCREEN, SM_CYVIRTUALSCREEN) を
// 0..65535 に正規化した座標で指定する。マルチモニタでは仮想デスクトップが
// 負の座標から始まることもある。

// virtualDeskRect は仮想デスクトップ全体の範囲 (ピクセル)。
type virtualDeskRect struct {
	X, Y, W, H int
}

// normalizeAxis は 1 軸ぶんの画面座標を 0..65535 に正規化する。
// span (仮想デスクトップの幅/高さ) が 1 以下なら 0。
func normalizeAxis(pos, origin, span int) int32 {
	if span <= 1 {
		return 0
	}
	dx := int64(pos - origin)
	max := int64(span - 1)
	if dx < 0 {
		dx = 0
	}
	if dx > max {
		dx = max
	}
	// 0..(span-1) を 0..65535 へ四捨五入で対応づける
	n := (dx*65535 + max/2) / max
	if n < 0 {
		n = 0
	}
	if n > 65535 {
		n = 65535
	}
	return int32(n)
}

// normalizeVirtualDesk は画面座標 (x, y) を仮想デスクトップの絶対座標 [0, 65535] にする。
func normalizeVirtualDesk(x, y int, vd virtualDeskRect) (int32, int32) {
	return normalizeAxis(x, vd.X, vd.W), normalizeAxis(y, vd.Y, vd.H)
}

// absMouseInput は絶対座標付きのマウス入力 (MOVE|ABSOLUTE|VIRTUALDESK + ボタン/ホイール) を作る。
func absMouseInput(buttonFlags uint32, nx, ny int32, data uint32) winINPUT {
	flags := buttonFlags | mouseMove | mouseAbsolute | mouseVirtualDesk
	return mouseInput(flags, nx, ny, data)
}

// ---- type_keys: ASCII 文字 → 仮想キー (+ Shift) ----

// keyStroke は type_keys の 1 文字ぶん (仮想キーと Shift の要否)。
type keyStroke struct {
	Vk    uint16
	Shift bool
}

// charKeyTable は US 配列の記号・空白・改行・タブの対応表。
var charKeyTable = map[rune]keyStroke{
	' ':  {Vk: 0x20},
	'\n': {Vk: 0x0D},
	'\t': {Vk: 0x09},
	'-':  {Vk: 0xBD},
	'=':  {Vk: 0xBB},
	'[':  {Vk: 0xDB},
	']':  {Vk: 0xDD},
	'\\': {Vk: 0xDC},
	';':  {Vk: 0xBA},
	'\'': {Vk: 0xDE},
	',':  {Vk: 0xBC},
	'.':  {Vk: 0xBE},
	'/':  {Vk: 0xBF},
	'`':  {Vk: 0xC0},
	// Shift を押す記号
	'!': {Vk: 0x31, Shift: true},
	'@': {Vk: 0x32, Shift: true},
	'#': {Vk: 0x33, Shift: true},
	'$': {Vk: 0x34, Shift: true},
	'%': {Vk: 0x35, Shift: true},
	'^': {Vk: 0x36, Shift: true},
	'&': {Vk: 0x37, Shift: true},
	'*': {Vk: 0x38, Shift: true},
	'(': {Vk: 0x39, Shift: true},
	')': {Vk: 0x30, Shift: true},
	'_': {Vk: 0xBD, Shift: true},
	'+': {Vk: 0xBB, Shift: true},
	'{': {Vk: 0xDB, Shift: true},
	'}': {Vk: 0xDD, Shift: true},
	'|': {Vk: 0xDC, Shift: true},
	':': {Vk: 0xBA, Shift: true},
	'"': {Vk: 0xDE, Shift: true},
	'<': {Vk: 0xBC, Shift: true},
	'>': {Vk: 0xBE, Shift: true},
	'?': {Vk: 0xBF, Shift: true},
	'~': {Vk: 0xC0, Shift: true},
}

// charToKeyStroke は 1 文字を仮想キー (+ Shift) に変換する。
// 対象は ASCII の印字可能文字 (0x20..0x7E) と改行・タブ。それ以外は ok=false。
func charToKeyStroke(r rune) (keyStroke, bool) {
	switch {
	case r >= 'a' && r <= 'z':
		return keyStroke{Vk: uint16(r - 'a' + 'A')}, true
	case r >= 'A' && r <= 'Z':
		return keyStroke{Vk: uint16(r), Shift: true}, true
	case r >= '0' && r <= '9':
		return keyStroke{Vk: uint16(r)}, true
	}
	if ks, ok := charKeyTable[r]; ok {
		return ks, true
	}
	return keyStroke{}, false
}

// validateTypeKeysText は type_keys の text を確かめる (空・長すぎ・使えない文字)。
func validateTypeKeysText(text string) *jobError {
	if text == "" {
		return jobErr("bad_args", "type_keys には text が必要です")
	}
	if len(text) > 4096 {
		return jobErr("bad_args", "type_keys の text が長すぎます (最大 4096 文字)")
	}
	for _, r := range text {
		if _, ok := charToKeyStroke(r); !ok {
			return jobErr("bad_args", fmt.Sprintf("type_keys で使えない文字です: %q (ASCII の印字可能文字だけ)", r))
		}
	}
	return nil
}

// typeKeysDelayMs は delay_ms を 0..200ms に丸める (nil なら 15ms)。
func typeKeysDelayMs(v *int) int {
	if v == nil {
		return 15
	}
	d := *v
	if d < 0 {
		return 0
	}
	if d > 200 {
		return 200
	}
	return d
}

// typeKeyDownInputs は 1 文字の押下側 (必要なら Shift 押下 → キー押下)。
func typeKeyDownInputs(ks keyStroke) []winINPUT {
	var list []winINPUT
	if ks.Shift {
		list = append(list, keyInput(vkShift, 0))
	}
	list = append(list, keyInput(ks.Vk, 0))
	return list
}

// typeKeyUpInputs は 1 文字の離し側 (キー離し → 必要なら Shift 離し)。
func typeKeyUpInputs(ks keyStroke) []winINPUT {
	var list []winINPUT
	list = append(list, keyInput(ks.Vk, keyUp))
	if ks.Shift {
		list = append(list, keyInput(vkShift, keyUp))
	}
	return list
}

// typeKeyInputs は 1 文字ぶんの入力列 (押下側 + 離し側) を返す。
func typeKeyInputs(ks keyStroke) []winINPUT {
	out := typeKeyDownInputs(ks)
	return append(out, typeKeyUpInputs(ks)...)
}

// ---- クリップボードの文字列の扱い (共通) ----

var errClipboardNul = errors.New("text に NUL 文字は使えません")

// sanitizePasteText はクリップボードに入れる文字列を確かめる。
func validatePasteText(text string) *jobError {
	if text == "" {
		return jobErr("bad_args", "paste には text が必要です")
	}
	if len(text) > 1<<20 {
		return jobErr("bad_args", "paste の text が長すぎます")
	}
	if strings.ContainsRune(text, 0) {
		return jobErr("bad_args", errClipboardNul.Error())
	}
	return nil
}

// clampTypeKeysDelay はテストしやすいよう time.Duration で返す。
func clampTypeKeysDelay(v *int) time.Duration {
	return time.Duration(typeKeysDelayMs(v)) * time.Millisecond
}
