//go:build windows

package main

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// -H=windowsgui で作った exe には最初コンソールが付いていない。
// -version / -unpair / -console では、標準出力がパイプ等にリダイレクトされていれば
// そのまま書き、そうでなければ親のコンソール (cmd / PowerShell) に AttachConsole し、
// ダメなら (force=true のときだけ) 新しいコンソールを開く。

const (
	fileTypeDisk  = 1
	fileTypeChar  = 2
	fileTypePipe  = 3
	attachParent  = ^uintptr(0) // (DWORD)-1
)

// stdoutUsable は標準出力がリダイレクト先またはコンソールに繋がっているかを返す。
func stdoutUsable() bool {
	h, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE)
	if err != nil || h == 0 || h == windows.InvalidHandle {
		return false
	}
	r, _, _ := pGetFileType.Call(uintptr(h))
	switch r {
	case fileTypeDisk, fileTypePipe:
		return true
	case fileTypeChar:
		var mode uint32
		if ok, _, _ := pGetConsoleMode.Call(uintptr(h), uintptr(unsafe.Pointer(&mode))); ok != 0 {
			return true
		}
		return false
	}
	return false
}

func rebindStdHandles() {
	if f, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0); err == nil {
		os.Stdout = f
		os.Stderr = f
	}
	if f, err := os.OpenFile("CONIN$", os.O_RDONLY, 0); err == nil {
		os.Stdin = f
	}
}

// prepareStdout は標準出力を使えるようにする。使えれば true。
// force=true なら親コンソールが無いとき新しいコンソールを開く (-console)。
func prepareStdout(force bool) bool {
	if stdoutUsable() {
		return true
	}
	if r, _, _ := pAttachConsole.Call(attachParent); r != 0 {
		rebindStdHandles()
		if stdoutUsable() {
			return true
		}
	}
	if force {
		if r, _, _ := pAllocConsole.Call(); r != 0 {
			rebindStdHandles()
			return stdoutUsable()
		}
	}
	return false
}

func messageBox(flags uint32, title, text string) {
	pMessageBoxW.Call(0,
		uintptr(unsafe.Pointer(utf16Ptr(text))),
		uintptr(unsafe.Pointer(utf16Ptr(title))),
		uintptr(flags))
}

// showInfoDialog は情報ダイアログを出す (コンソールが無い GUI 起動のとき)。
func showInfoDialog(title, text string) { messageBox(0x00000040 /*MB_ICONINFORMATION*/, title, text) }

// showErrorDialog はエラーダイアログを出す。
func showErrorDialog(title, text string) { messageBox(0x00000010 /*MB_ICONERROR*/, title, text) }

// cliPrint はコンソールに書く。コンソールに繋がっていなければダイアログで見せる。
func cliPrint(text string, forceConsole bool) {
	if prepareStdout(forceConsole) {
		os.Stdout.WriteString(text + "\r\n")
		return
	}
	showInfoDialog("MCP Hub Agent", text)
}
