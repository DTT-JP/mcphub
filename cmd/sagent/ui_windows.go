//go:build windows

package main

import (
	"fmt"
	"unsafe"
)

// ネイティブ Win32 の小さな画面 (ペアリング画面・状態ウィンドウ) で使う共通部品。
// すべて syscall 経由の呼び出しで、CGO も WebView2 も使わない。

const (
	wsOverlapped  = 0x00000000
	wsCaption     = 0x00C00000
	wsSysMenu     = 0x00080000
	wsMinimizeBox = 0x00020000
	wsVisible     = 0x10000000
	wsChild       = 0x40000000
	wsTabStop     = 0x00010000
	wsBorder      = 0x00800000
	wsExDlgModal  = 0x00000001
	wsExAppWindow = 0x00040000

	csHRedraw = 0x0002
	csVRedraw = 0x0001

	bsPushButton    = 0x00000000
	bsDefPushButton = 0x00000001
	bsDisable       = 0x00000004

	ssLeft      = 0x00000000
	ssCenter    = 0x00000001
	ssRight     = 0x00000002
	ssCenterImg = 0x00000200
	ssNoPrefix  = 0x00000080
	ssOwnerDraw = 0x0000000D

	wmCommand         = 0x0111
	wmTimer           = 0x0113
	wmPaint           = 0x000F
	wmClose           = 0x0010
	wmQueryEndSession = 0x0011
	wmEndSession      = 0x0016
	wmDestroy         = 0x0002
	wmSetFont         = 0x0030
	wmDrawItem        = 0x002B
	wmCtlColorStatic  = 0x0138
	wmCtlColorEdit    = 0x0133
	wmLButtonUp       = 0x0202
	wmLButtonDblClk   = 0x0203
	wmRButtonUp       = 0x0205
	wmApp             = 0x8000

	bnClicked = 0

	colorWindow     = 5
	colorWindowText = 8
	colorBtnFace    = 15
	colorGrayText   = 17

	swHide       = 0
	swShowNormal = 1
	swShow       = 5
	swRestore    = 9

	swpNoSize     = 0x0001
	swpNoMove     = 0x0002
	swpNoZOrder   = 0x0004
	swpShowWindow = 0x0040

	transparent = 1
	idcArrow    = 32512
)

// rgbColor は #RRGGBB を Windows の COLORREF (0x00BBGGRR) にする。
func rgbColor(r, g, b uint32) uint32 { return r | g<<8 | b<<16 }

func getSysColor(index int) uint32 {
	r, _, _ := pGetSysColor.Call(uintptr(index))
	return uint32(r)
}

func getSysColorBrush(index int) uintptr {
	r, _, _ := pGetSysColorBrush.Call(uintptr(index))
	return r
}

// windowDPI はウィンドウの DPI (96 が 100%)。
func windowDPI(hwnd uintptr) int {
	if r, _, _ := pGetDpiForWindow.Call(hwnd); r != 0 {
		return int(r)
	}
	if r, _, _ := pGetDpiForSystem.Call(); r != 0 {
		return int(r)
	}
	return 96
}

func systemDPI() int {
	if r, _, _ := pGetDpiForSystem.Call(); r != 0 {
		return int(r)
	}
	return 96
}

// dp は 96DPI 基準のピクセル数を今の DPI に換算する。
func dp(v int, dpi int) int { return v * dpi / 96 }

func createUIFont(dpi, pt int, bold bool, face string) uintptr {
	weight := uintptr(400) // FW_NORMAL
	if bold {
		weight = 600 // FW_SEMIBOLD (crisper on Yu Gothic UI than heavy 700)
	}
	if face == "Consolas" && bold {
		weight = 700 // FW_BOLD for monospace pairing code
	}
	// Exact 14-parameter Win32 CreateFontW signature:
	//   1: cHeight  2: cWidth  3: cEscapement  4: cOrientation  5: cWeight
	//   6: bItalic  7: bUnderline  8: bStrikeOut
	//   9: iCharSet (DEFAULT_CHARSET=1)
	//  10: iOutPrecision (OUT_DEFAULT_PRECIS=0)
	//  11: iClipPrecision (CLIP_DEFAULT_PRECIS=0)
	//  12: iQuality (CLEARTYPE_QUALITY=5)
	//  13: iPitchAndFamily (DEFAULT_PITCH|FF_DONTCARE=0)
	//  14: pszFaceName
	height, _, _ := pMulDiv.Call(uintptr(-pt), uintptr(dpi), 72)
	r, _, _ := pCreateFontW.Call(
		height, 0, 0, 0, weight,
		0, 0, 0,
		1, 0, 0, 5 /*CLEARTYPE_QUALITY*/, 0,
		uintptr(unsafe.Pointer(utf16Ptr(face))),
	)
	return r
}

// createControl は子コントロール (STATIC / BUTTON / EDIT) を作ってフォントを付ける。
func createControl(parent uintptr, className, text string, style uint32, x, y, w, h int, id int, font uintptr) uintptr {
	hwnd, _, _ := pCreateWindowExW.Call(0,
		uintptr(unsafe.Pointer(utf16Ptr(className))),
		uintptr(unsafe.Pointer(utf16Ptr(text))),
		uintptr(style),
		uintptr(x), uintptr(y), uintptr(w), uintptr(h),
		parent, uintptr(id), 0, 0)
	if hwnd != 0 && font != 0 {
		pSendMessageW.Call(hwnd, wmSetFont, font, 1)
	}
	return hwnd
}

func setControlText(hwnd uintptr, text string) {
	if hwnd == 0 {
		return
	}
	pSetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(utf16Ptr(text))))
}

func getControlText(hwnd uintptr) string {
	if hwnd == 0 {
		return ""
	}
	return windowTitle(hwnd)
}

func enableControl(hwnd uintptr, enabled bool) {
	if hwnd == 0 {
		return
	}
	v := uintptr(0)
	if enabled {
		v = 1
	}
	pEnableWindow.Call(hwnd, v)
}

// centerOnPrimary はウィンドウを主モニタの中央に置く (96DPI 基準の大きさを DPI 換算)。
func centerOnPrimary(hwnd uintptr, w96, h96 int) {
	dpi := systemDPI()
	w, h := dp(w96, dpi), dp(h96, dpi)
	sw := getSystemMetrics(0 /*SM_CXSCREEN*/)
	sh := getSystemMetrics(1 /*SM_CYSCREEN*/)
	x := (sw - w) / 2
	y := (sh - h) / 2
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	pSetWindowPos.Call(hwnd, 0, uintptr(x), uintptr(y), uintptr(w), uintptr(h), swpNoZOrder)
}

// drawColorDot は WM_DRAWITEM で丸いドットを描く。
func drawColorDot(hdc uintptr, rc wRECT, color uint32) {
	d := rc.Bottom - rc.Top
	if w := rc.Right - rc.Left; w < d {
		d = w
	}
	if d <= 0 {
		return
	}
	x := rc.Left + (rc.Right-rc.Left-d)/2
	y := rc.Top + (rc.Bottom-rc.Top-d)/2
	brush, _, _ := pCreateSolidBrush.Call(uintptr(color))
	if brush == 0 {
		return
	}
	old, _, _ := pSelectObject.Call(hdc, brush)
	pEllipse.Call(hdc, uintptr(x), uintptr(y), uintptr(x+d), uintptr(y+d))
	pSelectObject.Call(hdc, old)
	pDeleteObject.Call(brush)
}

// fileDialogNotFound 用の簡易メッセージ (デバッグログ).
func guiLog(format string, args ...any) {
	_ = fmt.Sprintf(format, args...)
}
