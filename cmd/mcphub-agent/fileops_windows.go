//go:build windows

package main

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Microsoft Learn: FILE_INFO_BY_HANDLE_CLASS / FILE_DISPOSITION_INFO_EX / FILE_RENAME_INFO
const (
	fileDispositionInfo   uint32 = 4
	fileDispositionInfoEx uint32 = 21
	fileRenameInfo        uint32 = 3
	fileRenameInfoEx      uint32 = 22

	fileDispositionDelete         uint32 = 0x00000001
	fileDispositionPosixSemantics uint32 = 0x00000002

	fileRenameFlagReplaceIfExists uint32 = 0x00000001
	fileRenameFlagPosixSemantics  uint32 = 0x00000002
)

var (
	fileopsKernel32             = windows.NewLazySystemDLL("kernel32.dll")
	pSetFileInformationByHandle = fileopsKernel32.NewProc("SetFileInformationByHandle")
)

type fileDispositionInfoStruct struct {
	DeleteFile uint8
}

type fileDispositionInfoExStruct struct {
	Flags uint32
}

// deleteByHandle は検証済みハンドルに対して直接削除フラグを設定する（パス名ベースの TOCTOU 排除）。
// Windows 10 RS1+ では FileDispositionInfoEx (POSIX セマンティクス) を優先し、
// 非対応 FS / 古い OS で ERROR_INVALID_PARAMETER または ERROR_NOT_SUPPORTED が返った場合のみ
// FileDispositionInfo へフォールバックする（パス名での os.Remove は絶対に行わない）。
func deleteByHandle(handle windows.Handle) error {
	ex := fileDispositionInfoExStruct{
		Flags: fileDispositionDelete | fileDispositionPosixSemantics,
	}
	r, _, err := pSetFileInformationByHandle.Call(
		uintptr(handle),
		uintptr(fileDispositionInfoEx),
		uintptr(unsafe.Pointer(&ex)),
		unsafe.Sizeof(ex),
	)
	if r != 0 {
		return nil
	}
	if err == windows.ERROR_INVALID_PARAMETER || err == windows.ERROR_NOT_SUPPORTED || err == syscall.EINVAL {
		basic := fileDispositionInfoStruct{DeleteFile: 1}
		r2, _, err2 := pSetFileInformationByHandle.Call(
			uintptr(handle),
			uintptr(fileDispositionInfo),
			uintptr(unsafe.Pointer(&basic)),
			unsafe.Sizeof(basic),
		)
		if r2 != 0 {
			return nil
		}
		return err2
	}
	return err
}

// openForDeleteHandle は DELETE 権限＋FILE_FLAG_OPEN_REPARSE_POINT で対象を開く。
func openForDeleteHandle(osPath string) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(osPath)
	if err != nil {
		return windows.InvalidHandle, err
	}
	const deleteAccess = windows.DELETE | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE
	h, err := windows.CreateFile(
		p,
		deleteAccess,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return h, nil
}

// deleteFileByVerifiedPath は対象を FILE_FLAG_OPEN_REPARSE_POINT で開き、
// 同一ハンドル上で再解析ポイント（シンボリックリンク/ジャンクション）でないことを検証してから
// SetFileInformationByHandle で削除する。
func deleteFileByVerifiedPath(osPath string) error {
	h, err := openForDeleteHandle(osPath)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return jobErr("symlink_forbidden", "シンボリックリンクやジャンクションは削除しません")
	}
	return deleteByHandle(h)
}

// renameByHandle は開いているファイルハンドルを parentDir 内の newBaseName へ原子的にリネームする。
// Microsoft Learn FILE_RENAME_INFO (amd64 レイアウト):
//   offset 0:  union { ReplaceIfExists(BYTE); Flags(DWORD) } (4 bytes)
//   offset 4:  padding (4 bytes)
//   offset 8:  HANDLE RootDirectory (8 bytes)
//   offset 16: DWORD FileNameLength (in bytes, excluding NUL) (4 bytes)
//   offset 20: WCHAR FileName[1] ...
func renameByHandle(handle, parentDir windows.Handle, newBaseName string) error {
	name16, err := windows.UTF16FromString(newBaseName)
	if err != nil {
		return err
	}
	nameBytes := uint32((len(name16) - 1) * 2) // exclude trailing NUL
	const headerSize = 20
	bufSize := headerSize + len(name16)*2
	buf := make([]byte, bufSize)
	*(*uint32)(unsafe.Pointer(&buf[0])) = fileRenameFlagReplaceIfExists | fileRenameFlagPosixSemantics
	*(*uintptr)(unsafe.Pointer(&buf[8])) = uintptr(parentDir)
	*(*uint32)(unsafe.Pointer(&buf[16])) = nameBytes
	for i, u := range name16 {
		*(*uint16)(unsafe.Pointer(&buf[headerSize+i*2])) = u
	}
	r, _, callErr := pSetFileInformationByHandle.Call(
		uintptr(handle),
		uintptr(fileRenameInfoEx),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if r != 0 {
		return nil
	}
	if callErr == windows.ERROR_INVALID_PARAMETER || callErr == windows.ERROR_NOT_SUPPORTED || callErr == syscall.EINVAL {
		*(*uint32)(unsafe.Pointer(&buf[0])) = 1 // ReplaceIfExists = TRUE
		r2, _, err2 := pSetFileInformationByHandle.Call(
			uintptr(handle),
			uintptr(fileRenameInfo),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
		)
		if r2 != 0 {
			return nil
		}
		return err2
	}
	return callErr
}
