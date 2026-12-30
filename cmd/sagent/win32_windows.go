//go:build windows

package main

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modUser32   = syscall.NewLazyDLL("user32.dll")
	modGdi32    = syscall.NewLazyDLL("gdi32.dll")
	modShell32  = syscall.NewLazyDLL("shell32.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")
	modDwmapi   = syscall.NewLazyDLL("dwmapi.dll")

	pGetWindowTextLengthW          = modUser32.NewProc("GetWindowTextLengthW")
	pGetWindowTextW                = modUser32.NewProc("GetWindowTextW")
	pIsIconic                      = modUser32.NewProc("IsIconic")
	pIsZoomed                      = modUser32.NewProc("IsZoomed")
	pIsWindow                      = modUser32.NewProc("IsWindow")
	pGetWindowRect                 = modUser32.NewProc("GetWindowRect")
	pGetForegroundWindow           = modUser32.NewProc("GetForegroundWindow")
	pSetForegroundWindow           = modUser32.NewProc("SetForegroundWindow")
	pBringWindowToTop              = modUser32.NewProc("BringWindowToTop")
	pAttachThreadInput             = modUser32.NewProc("AttachThreadInput")
	pShowWindow                    = modUser32.NewProc("ShowWindow")
	pSetWindowPos                  = modUser32.NewProc("SetWindowPos")
	pPostMessageW                  = modUser32.NewProc("PostMessageW")
	pSendInput                     = modUser32.NewProc("SendInput")
	pGetCursorPos                  = modUser32.NewProc("GetCursorPos")
	pSetCursorPos                  = modUser32.NewProc("SetCursorPos")
	pWindowFromPoint               = modUser32.NewProc("WindowFromPoint")
	pGetAncestor                   = modUser32.NewProc("GetAncestor")
	pGetDC                         = modUser32.NewProc("GetDC")
	pReleaseDC                     = modUser32.NewProc("ReleaseDC")
	pGetWindowDC                   = modUser32.NewProc("GetWindowDC")
	pPrintWindow                   = modUser32.NewProc("PrintWindow")
	pMonitorFromWindow             = modUser32.NewProc("MonitorFromWindow")
	pGetMonitorInfoW               = modUser32.NewProc("GetMonitorInfoW")
	pGetDpiForWindow               = modUser32.NewProc("GetDpiForWindow")
	pSetProcessDpiAwarenessContext = modUser32.NewProc("SetProcessDpiAwarenessContext")
	pSetProcessDPIAware            = modUser32.NewProc("SetProcessDPIAware")
	pGetSystemMetrics              = modUser32.NewProc("GetSystemMetrics")
	pRegisterClassExW              = modUser32.NewProc("RegisterClassExW")
	pCreateWindowExW               = modUser32.NewProc("CreateWindowExW")
	pDefWindowProcW                = modUser32.NewProc("DefWindowProcW")
	pDestroyWindow                 = modUser32.NewProc("DestroyWindow")
	pGetMessageW                   = modUser32.NewProc("GetMessageW")
	pIsDialogMessageW              = modUser32.NewProc("IsDialogMessageW")
	pTranslateMessage              = modUser32.NewProc("TranslateMessage")
	pDispatchMessageW              = modUser32.NewProc("DispatchMessageW")
	pPostQuitMessage               = modUser32.NewProc("PostQuitMessage")
	pSetTimer                      = modUser32.NewProc("SetTimer")
	pKillTimer                     = modUser32.NewProc("KillTimer")
	pLoadIconW                     = modUser32.NewProc("LoadIconW")
	pCreatePopupMenu               = modUser32.NewProc("CreatePopupMenu")
	pAppendMenuW                   = modUser32.NewProc("AppendMenuW")
	pTrackPopupMenu                = modUser32.NewProc("TrackPopupMenu")
	pMessageBoxW                   = modUser32.NewProc("MessageBoxW")
	pGetWindowThreadProcessId      = modUser32.NewProc("GetWindowThreadProcessId")
	pGetClassNameW                 = modUser32.NewProc("GetClassNameW")
	pGetWindowLongPtrW             = modUser32.NewProc("GetWindowLongPtrW")
	pGetLayeredWindowAttributes    = modUser32.NewProc("GetLayeredWindowAttributes")
	pIsChild                       = modUser32.NewProc("IsChild")
	pEnumWindows                   = modUser32.NewProc("EnumWindows")
	pIsWindowVisible               = modUser32.NewProc("IsWindowVisible")
	pEnumDisplayMonitors           = modUser32.NewProc("EnumDisplayMonitors")
	pDestroyMenu                   = modUser32.NewProc("DestroyMenu")
	pOpenClipboard                 = modUser32.NewProc("OpenClipboard")
	pCloseClipboard                = modUser32.NewProc("CloseClipboard")
	pEmptyClipboard                = modUser32.NewProc("EmptyClipboard")
	pSetClipboardData              = modUser32.NewProc("SetClipboardData")
	pGetClipboardData              = modUser32.NewProc("GetClipboardData")
	pIsClipboardFormatAvailable    = modUser32.NewProc("IsClipboardFormatAvailable")
	pMapVirtualKeyW                = modUser32.NewProc("MapVirtualKeyW")
	pCreateIconIndirect            = modUser32.NewProc("CreateIconIndirect")
	pDestroyIcon                   = modUser32.NewProc("DestroyIcon")
	pSetWindowTextW                = modUser32.NewProc("SetWindowTextW")
	pGetDlgItem                    = modUser32.NewProc("GetDlgItem")
	pSendMessageW                  = modUser32.NewProc("SendMessageW")
	pMoveWindow                    = modUser32.NewProc("MoveWindow")
	pGetClientRect                 = modUser32.NewProc("GetClientRect")
	pInvalidateRect                = modUser32.NewProc("InvalidateRect")
	pUpdateWindow                  = modUser32.NewProc("UpdateWindow")
	pEnableWindow                  = modUser32.NewProc("EnableWindow")
	pSetWindowLongPtrW             = modUser32.NewProc("SetWindowLongPtrW")
	pLoadCursorW                   = modUser32.NewProc("LoadCursorW")
	pGetDpiForSystem               = modUser32.NewProc("GetDpiForSystem")
	pGetSysColor                   = modUser32.NewProc("GetSysColor")
	pGetSysColorBrush              = modUser32.NewProc("GetSysColorBrush")

	pCreateCompatibleDC     = modGdi32.NewProc("CreateCompatibleDC")
	pDeleteDC               = modGdi32.NewProc("DeleteDC")
	pCreateCompatibleBitmap = modGdi32.NewProc("CreateCompatibleBitmap")
	pCreateDIBSection       = modGdi32.NewProc("CreateDIBSection")
	pCreateBitmap           = modGdi32.NewProc("CreateBitmap")
	pSelectObject           = modGdi32.NewProc("SelectObject")
	pBitBlt                 = modGdi32.NewProc("BitBlt")
	pGetDIBits              = modGdi32.NewProc("GetDIBits")
	pDeleteObject           = modGdi32.NewProc("DeleteObject")
	pCreateFontW            = modGdi32.NewProc("CreateFontW")
	pCreateSolidBrush       = modGdi32.NewProc("CreateSolidBrush")
	pCreatePen              = modGdi32.NewProc("CreatePen")
	pSetBkMode              = modGdi32.NewProc("SetBkMode")
	pSetTextColor           = modGdi32.NewProc("SetTextColor")
	pSetBkColor             = modGdi32.NewProc("SetBkColor")
	pEllipse                = modGdi32.NewProc("Ellipse")

	pShellNotifyIconW = modShell32.NewProc("Shell_NotifyIconW")
	pShellExecuteW    = modShell32.NewProc("ShellExecuteW")

	pGlobalMemoryStatusEx = modKernel32.NewProc("GlobalMemoryStatusEx")
	pGetSystemTimes       = modKernel32.NewProc("GetSystemTimes")
	pGetCurrentThreadId   = modKernel32.NewProc("GetCurrentThreadId")
	pGetModuleHandleW     = modKernel32.NewProc("GetModuleHandleW")
	pTerminateProcess     = modKernel32.NewProc("TerminateProcess")
	pGetProcessTimes      = modKernel32.NewProc("GetProcessTimes")
	pRegisterClipboardFmt = modUser32.NewProc("RegisterClipboardFormatW")
	pGlobalAlloc          = modKernel32.NewProc("GlobalAlloc")
	pGlobalLock           = modKernel32.NewProc("GlobalLock")
	pGlobalUnlock         = modKernel32.NewProc("GlobalUnlock")
	pGlobalFree           = modKernel32.NewProc("GlobalFree")
	pMulDiv               = modKernel32.NewProc("MulDiv")
	pAttachConsole        = modKernel32.NewProc("AttachConsole")
	pAllocConsole         = modKernel32.NewProc("AllocConsole")
	pGetFileType          = modKernel32.NewProc("GetFileType")
	pGetConsoleMode       = modKernel32.NewProc("GetConsoleMode")
	pOpenInputDesktop     = modUser32.NewProc("OpenInputDesktop")
	pGetUserObjectInfoW   = modUser32.NewProc("GetUserObjectInformationW")
	pCloseDesktop         = modUser32.NewProc("CloseDesktop")

	pDwmGetWindowAttribute = modDwmapi.NewProc("DwmGetWindowAttribute")
)

type wRECT struct{ Left, Top, Right, Bottom int32 }
type wPOINT struct{ X, Y int32 }

type winMonitorInfo struct {
	Size    uint32
	Monitor wRECT
	Work    wRECT
	Flags   uint32
}

type winMemoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

// unsafeSlice は Windows のポインタと長さからスライスを作る。
func unsafeSlice[T any](p uintptr, n int) []T {
	if p == 0 || n <= 0 {
		return nil
	}
	return unsafe.Slice((*T)(*(*unsafe.Pointer)(unsafe.Pointer(&p))), n)
}

// ptrAs は LazyProc.Call やウィンドウプロシージャが返したポインタを構造体ポインタにする。
func ptrAs[T any](p uintptr) *T {
	if p == 0 {
		return nil
	}
	return (*T)(*(*unsafe.Pointer)(unsafe.Pointer(&p)))
}

// utf16PtrToString は NUL 終端された UTF-16 へのポインタ (uintptr) を文字列にする。
func utf16PtrToString(ptr uintptr, max int) string {
	u := unsafeSlice[uint16](ptr, max)
	for i, c := range u {
		if c == 0 {
			return windows.UTF16ToString(u[:i])
		}
	}
	return windows.UTF16ToString(u)
}

func utf16Ptr(s string) *uint16 {
	p, err := windows.UTF16PtrFromString(s)
	if err != nil {
		return nil
	}
	return p
}
