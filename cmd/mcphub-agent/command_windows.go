//go:build windows

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modAdvapi32              = syscall.NewLazyDLL("advapi32.dll")
	pCreateProcessWithTokenW = modAdvapi32.NewProc("CreateProcessWithTokenW")
	pResumeThread            = modKernel32.NewProc("ResumeThread")
	pProcessIdToSessionId    = modKernel32.NewProc("ProcessIdToSessionId")
)

// processElevated は、このエージェント自身が管理者権限(昇格済み)で動いているかを返す。
func processElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// Command はコマンドを cmd.exe /D /S /C で実行する。
//   - elevated=false かつ エージェントが通常権限: そのまま(同じ通常権限のトークンで)起動する。
//   - elevated=false かつ エージェントが管理者権限: サインイン中のシェル(explorer.exe)のトークンを複製して通常権限で起動する。
//     取れなければ昇格せず失敗 (elevation_failed)。
//   - elevated=true: エージェント自身の管理者トークンで起動する。エージェントが通常権限なら失敗 (elevation_failed)。
//
// どれも「通常権限の要求で管理者権限に上げる」ことはしない。
// どちらも Job Object に入れて、終了・タイムアウト・中止のときに子プロセスごと止める。
func (winBackend) Command(ctx context.Context, req CommandReq, emit func(string, []byte)) (int, error) {
	comspec, _ := windows.Getenv("COMSPEC")
	if comspec == "" {
		root, _ := windows.Getenv("SystemRoot")
		comspec = filepath.Join(root, "System32", "cmd.exe")
	}
	if _, err := os.Stat(comspec); err != nil {
		comspec = `C:\Windows\System32\cmd.exe`
	}
	cmdLineUTF16, err := windows.UTF16FromString(`"` + comspec + `" /D /S /C "` + req.Command + `"`)
	if err != nil {
		return -1, jobErr("bad_args", "コマンドが長すぎるか文字が不正です")
	}
	appUTF16, _ := windows.UTF16PtrFromString(comspec)
	var cwdUTF16 *uint16
	if req.Cwd != "" {
		cwdUTF16, _ = windows.UTF16PtrFromString(filepath.FromSlash(strings.ReplaceAll(req.Cwd, "/", `\`)))
	}

	// パイプ(stdout / stderr)と stdin(NUL)
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), InheritHandle: 1}
	var outR, outW, errR, errW windows.Handle
	if err := windows.CreatePipe(&outR, &outW, &sa, 0); err != nil {
		return -1, jobErr("io_error", "パイプを作れません")
	}
	if err := windows.CreatePipe(&errR, &errW, &sa, 0); err != nil {
		windows.CloseHandle(outR)
		windows.CloseHandle(outW)
		return -1, jobErr("io_error", "パイプを作れません")
	}
	nul, err := windows.Open("NUL", windows.O_RDONLY, 0)
	if err != nil {
		windows.CloseHandle(outR)
		windows.CloseHandle(outW)
		windows.CloseHandle(errR)
		windows.CloseHandle(errW)
		return -1, jobErr("io_error", "NUL を開けません")
	}
	// 読み取り側は子に継承させない
	windows.SetHandleInformation(outR, windows.HANDLE_FLAG_INHERIT, 0)
	windows.SetHandleInformation(errR, windows.HANDLE_FLAG_INHERIT, 0)

	si := windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{})), Flags: windows.STARTF_USESTDHANDLES,
		StdInput: nul, StdOutput: outW, StdErr: errW}
	var pi windows.ProcessInformation
	const flags = windows.CREATE_NO_WINDOW | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_SUSPENDED | windows.CREATE_NEW_PROCESS_GROUP

	closeChildEnds := func() {
		windows.CloseHandle(outW)
		windows.CloseHandle(errW)
		windows.CloseHandle(nul)
	}

	launchFail := func(code, msg string) (int, error) {
		closeChildEnds()
		windows.CloseHandle(outR)
		windows.CloseHandle(errR)
		return -1, jobErr(code, msg)
	}
	agentElevated := processElevated()
	switch {
	case req.Elevated && !agentElevated:
		// エージェント自体が通常権限なので、管理者権限では起動できない (昇格はしない)
		return launchFail("elevation_failed", "PC側のエージェントが管理者権限で動いていないため、管理者権限では実行できません")
	case req.Elevated || !agentElevated:
		// エージェント自身のトークンでそのまま起動する。
		//   - elevated=true: エージェントは昇格済み → 管理者権限の子プロセスになる
		//   - elevated=false で エージェントが通常権限 → 同じ通常権限の子プロセスになる
		//     (explorer.exe のトークン複製 + CreateProcessWithTokenW は通常権限では特権が足りず失敗するため使わない)
		if err := windows.CreateProcess(appUTF16, &cmdLineUTF16[0], nil, nil, true, flags, nil, cwdUTF16, &si, &pi); err != nil {
			if req.Elevated {
				return launchFail("command_failed", "管理者権限で起動できませんでした")
			}
			return launchFail("command_failed", "コマンドを起動できませんでした")
		}
	default:
		// エージェントが管理者権限で動いていて elevated=false → explorer.exe のトークンを複製して通常権限で起動
		tok, err := shellToken()
		if err != nil {
			return launchFail("elevation_failed", "通常権限のトークンを取得できませんでした(昇格はしません)")
		}
		defer tok.Close()
		r, _, _ := pCreateProcessWithTokenW.Call(uintptr(tok), 1 /*LOGON_WITH_PROFILE*/, uintptr(unsafe.Pointer(appUTF16)),
			uintptr(unsafe.Pointer(&cmdLineUTF16[0])), uintptr(flags), 0, uintptr(unsafe.Pointer(cwdUTF16)),
			uintptr(unsafe.Pointer(&si)), uintptr(unsafe.Pointer(&pi)))
		if r == 0 {
			return launchFail("elevation_failed", "通常権限で起動できませんでした(昇格はしません)")
		}
	}
	closeChildEnds()

	// Job Object: プロセスツリーごと止められるようにする
	job, jerr := windows.CreateJobObject(nil, nil)
	if jerr == nil {
		var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
		if err := windows.AssignProcessToJobObject(job, pi.Process); err != nil {
			windows.CloseHandle(job)
			job = 0
		}
	}
	pResumeThread.Call(uintptr(pi.Thread))
	windows.CloseHandle(pi.Thread)

	// 出力の読み取り
	var wg sync.WaitGroup
	wg.Add(2)
	go pumpPipe(outR, "stdout", emit, &wg)
	go pumpPipe(errR, "stderr", emit, &wg)

	waitCh := make(chan struct{})
	go func() {
		windows.WaitForSingleObject(pi.Process, windows.INFINITE)
		close(waitCh)
	}()
	cancelled := false
	select {
	case <-waitCh:
	case <-ctx.Done():
		cancelled = true
		if job != 0 {
			windows.TerminateJobObject(job, 1)
		} else {
			windows.TerminateProcess(pi.Process, 1)
		}
		windows.WaitForSingleObject(pi.Process, 5000)
	}
	// パイプが閉じるのを待つ(最大3秒)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	var code uint32
	windows.GetExitCodeProcess(pi.Process, &code)
	windows.CloseHandle(pi.Process)
	if job != 0 {
		windows.CloseHandle(job) // KILL_ON_JOB_CLOSE で残った子も止まる
	}
	if cancelled {
		return -1, ctx.Err()
	}
	return int(code), nil
}

// pumpPipe は子の出力を少しずつまとめて送る。
func pumpPipe(h windows.Handle, stream string, emit func(string, []byte), wg *sync.WaitGroup) {
	defer wg.Done()
	f := os.NewFile(uintptr(h), stream)
	defer f.Close()
	chunks := make(chan []byte, 32)
	go func() {
		defer close(chunks)
		buf := make([]byte, 16*1024)
		for {
			n, err := f.Read(buf)
			if n > 0 {
				b := make([]byte, n)
				copy(b, buf[:n])
				chunks <- b
			}
			if err != nil {
				return
			}
		}
	}()
	var pending []byte
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case b, ok := <-chunks:
			if !ok {
				if len(pending) > 0 {
					emit(stream, pending)
				}
				return
			}
			pending = append(pending, b...)
			if len(pending) >= 32*1024 {
				emit(stream, pending)
				pending = nil
			}
		case <-ticker.C:
			if len(pending) > 0 {
				emit(stream, pending)
				pending = nil
			}
		}
	}
}

// shellToken はサインイン中のシェル(explorer.exe)のトークンを複製して返す。
// 管理者プロセスから通常権限の子プロセスを起動するために使う。
func shellToken() (windows.Token, error) {
	pid, err := explorerPID()
	if err != nil {
		return 0, err
	}
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(proc)
	var tok windows.Token
	if err := windows.OpenProcessToken(proc, windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY, &tok); err != nil {
		return 0, err
	}
	defer tok.Close()
	var dup windows.Token
	if err := windows.DuplicateTokenEx(tok, windows.MAXIMUM_ALLOWED, nil, windows.SecurityImpersonation, windows.TokenPrimary, &dup); err != nil {
		return 0, err
	}
	return dup, nil
}

// explorerPID は同じセッションで動いている explorer.exe の PID を返す。
func explorerPID() (uint32, error) {
	var mySession uint32
	myPid := uint32(os.Getpid())
	pProcessIdToSessionId.Call(uintptr(myPid), uintptr(unsafe.Pointer(&mySession)))
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, fmt.Errorf("snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		name := windows.UTF16ToString(e.ExeFile[:])
		if !strings.EqualFold(name, "explorer.exe") {
			continue
		}
		var sess uint32
		pProcessIdToSessionId.Call(uintptr(e.ProcessID), uintptr(unsafe.Pointer(&sess)))
		if sess == mySession {
			return e.ProcessID, nil
		}
	}
	return 0, fmt.Errorf("explorer.exe が見つかりません")
}
