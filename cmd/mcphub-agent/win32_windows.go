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

	pCreateCompatibleDC     = modGdi32.NewProc("CreateCompatibleDC")
	pDeleteDC               = modGdi32.NewProc("DeleteDC")
	pCreateCompatibleBitmap = modGdi32.NewProc("CreateCompatibleBitmap")
	pSelectObject           = modGdi32.NewProc("SelectObject")
	pBitBlt                 = modGdi32.NewProc("BitBlt")
	pGetDIBits              = modGdi32.NewProc("GetDIBits")
	pDeleteObject           = modGdi32.NewProc("DeleteObject")

	pShellNotifyIconW = modShell32.NewProc("Shell_NotifyIconW")

	pGlobalMemoryStatusEx = modKernel32.NewProc("GlobalMemoryStatusEx")
	pGetSystemTimes       = modKernel32.NewProc("GetSystemTimes")
	pGetCurrentThreadId   = modKernel32.NewProc("GetCurrentThreadId")
	pGetModuleHandleW     = modKernel32.NewProc("GetModuleHandleW")
	pTerminateProcess     = modKernel32.NewProc("TerminateProcess")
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

func utf16Ptr(s string) *uint16 {
	p, err := windows.UTF16PtrFromString(s)
	if err != nil {
		return nil
	}
	return p
}
