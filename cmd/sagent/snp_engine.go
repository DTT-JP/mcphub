// SNP standard-operation engine for sagent (std.node.*, std.shell.exec,
// std.fs.*, std.desktop.*, std.input.*, std.clipboard.*).
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"mcphub/internal/snp"
)

type execCmd = exec.Cmd

// snpExecute runs one SNP operation. It returns the result.output object and a
// typed SNP error on failure.
func (a *Agent) snpExecute(ctx context.Context, s *snpSession, job snp.Job, em *snpEmitter) (map[string]any, *snp.EngineError) {
	switch job.Operation {
	case "std.node.ping":
		return map[string]any{"time": time.Now().UTC().Format(time.RFC3339)}, nil
	case "std.node.info":
		return a.snpNodeInfo(s), nil
	case "std.shell.exec":
		return a.snpShellExec(ctx, job.Args, em)
	case "std.fs.list":
		return snpFSList(job.Args)
	case "std.fs.stat":
		return snpFSStat(job.Args)
	case "std.fs.read":
		return a.snpFSRead(ctx, s, job, em)
	case "std.fs.write":
		return a.snpFSWrite(ctx, s, job)
	case "std.fs.mkdir":
		return snpFSMkdir(job.Args)
	case "std.fs.move":
		return snpFSMove(job.Args)
	case "std.fs.delete":
		return snpFSDelete(job.Args)
	case "std.desktop.monitors":
		return s.desktop.Monitors()
	case "std.desktop.windows":
		return s.desktop.Windows()
	case "std.desktop.screenshot":
		return a.snpScreenshot(ctx, s, job, em)
	case "std.desktop.elements":
		return s.desktop.Elements(argsOf(job.Args))
	case "std.desktop.window":
		return s.desktop.Window(argsOf(job.Args))
	case "std.input.send", "std.input.send_screen":
		actor := job.Actor
		overlayReq := actor != nil && actor.Overlay
		label := "AI"
		if actor != nil && strings.TrimSpace(actor.Label) != "" {
			label = strings.TrimSpace(actor.Label)
		}
		return s.desktop.Input(ctx, argsOf(job.Args), job.Operation == "std.input.send_screen", overlayReq, s.overlayAvailable(), label)
	case "std.clipboard.get":
		return s.desktop.ClipboardGet()
	case "std.clipboard.set":
		return s.desktop.ClipboardSet(argsOf(job.Args))
	}
	return nil, snp.NewError("OPS709", "operation not implemented: "+job.Operation)
}

func argsOf(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func sStr(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func sBool(m map[string]any, k string) bool {
	b, _ := m[k].(bool)
	return b
}

func sNum(m map[string]any, k string) (float64, bool) {
	return numValue(m[k])
}

func (a *Agent) snpNodeInfo(s *snpSession) map[string]any {
	elevated := snpIsElevated()
	defCharset := "utf-8"
	if runtime.GOOS == "windows" {
		defCharset = "windows-31j"
	}
	tz := ""
	if loc, err := time.LoadLocation("Local"); err == nil {
		tz = loc.String()
	}
	info := map[string]any{
		"os": runtime.GOOS, "arch": runtime.GOARCH, "hostname": hostnameOr("node"), "timezone": tz,
		"software": snpSoftware, "elevated": elevated,
		"default_charset":    defCharset,
		"supported_charsets": []string{"utf-8", "windows-31j", "shift_jis", "euc-jp", "iso-2022-jp", "utf-16le", "utf-16be", "iso-8859-1", "ascii"},
		"features":           map[string]bool{"std.input.overlay": s.overlayAvailable()},
		"limits": map[string]any{
			"screenshot_max_bytes": 20 << 20, "content_max_bytes": 1 << 30, "chunk_max_bytes": 8 << 20, "frame_max_bytes": 8 << 20,
		},
	}
	if b, ok := a.backend.(interface{ CaptureBackends() []string }); ok {
		info["capture_backends"] = b.CaptureBackends()
	}
	return info
}

// snpShellExecLegacyWin routes auto/cmd shell jobs without env/stdin/args
// through the legacy Windows backend Command (cmd.exe /D /S /C, explorer
// token de-escalation for elevated=false, Job Object process-tree kill).
func (a *Agent) snpShellExecLegacyWin(ctx context.Context, command, cwd string, elevated bool, em *snpEmitter) (map[string]any, *snp.EngineError) {
	code, err := a.backend.Command(ctx, CommandReq{Command: command, Cwd: cwd, Elevated: elevated}, func(stream string, data []byte) {
		if stream == "stdout" || stream == "stderr" {
			em.output(stream, data)
		}
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, snp.NewError("JOB505", "cancelled")
		}
		return nil, jobErrToSNP(err)
	}
	out := map[string]any{"exit_code": code, "shell_used": "cmd"}
	if code != 0 {
		return out, snp.NewError("OPS708", "command exited non-zero")
	}
	return out, nil
}

// ---- std.shell.exec ----

func (a *Agent) snpShellExec(ctx context.Context, args map[string]any, em *snpEmitter) (map[string]any, *snp.EngineError) {
	command := sStr(args, "command")
	if command == "" || len(command) > 32768 {
		return nil, snp.NewError("TRN101", "command is required (max 32 KiB)")
	}
	shell := strings.ToLower(sStr(args, "shell"))
	if shell == "" {
		shell = "auto"
	}
	argList, hasArgs := args["args"].([]any)
	if hasArgs && shell != "direct" {
		return nil, snp.NewError("TRN101", "args[] is only valid with shell=direct")
	}
	cwd := sStr(args, "cwd")
	if len(cwd) > 4096 {
		return nil, snp.NewError("TRN101", "cwd exceeds 4 KiB")
	}
	if cwd != "" {
		if !filepath.IsAbs(cwd) {
			return nil, snp.NewError("OPS701", "cwd must be an absolute native path")
		}
		if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
			return nil, snp.NewError("OPS717", "cwd does not exist or is not a directory")
		}
	}
	elevated := sBool(args, "elevated")
	if elevated && !snpIsElevated() {
		return nil, snp.NewError("OPS707", "elevation requested but the Node is not elevated")
	}
	if !elevated && snpIsElevated() {
		// De-escalation is not available in this build on POSIX root; fail closed.
		if runtime.GOOS != "windows" && os.Geteuid() == 0 {
			return nil, snp.NewError("OPS707", "cannot de-escalate from root")
		}
	}
	usedShell := shell
	if shell == "auto" {
		if runtime.GOOS == "windows" {
			usedShell = "cmd"
		} else {
			usedShell = "sh"
		}
	}
	_, hasEnv := args["env"].(map[string]any)
	var stdinData []byte
	if sb64 := sStr(args, "stdin_base64"); sb64 != "" {
		if d, err := base64.StdEncoding.DecodeString(sb64); err == nil {
			stdinData = d
		}
	} else if st := sStr(args, "stdin"); st != "" {
		stdinData = []byte(st)
	}
	// Windows auto/cmd without args/env/stdin keeps full legacy parity:
	// cmd.exe /D /S /C, de-escalation via the explorer token, Job Object kill.
	if runtime.GOOS == "windows" && (shell == "auto" || shell == "cmd") && len(argList) == 0 && len(stdinData) == 0 && !hasEnv {
		return a.snpShellExecLegacyWin(ctx, command, cwd, elevated, em)
	}
	if runtime.GOOS == "windows" && !elevated && snpIsElevated() {
		// This generic path cannot drop privileges; fail closed (SNP OPS707).
		return nil, snp.NewError("OPS707", "cannot de-escalate on Windows for this shell/env combination")
	}
	var cmd *exec.Cmd
	switch shell {
	case "direct":
		if len(argList) > 0 {
			sa := make([]string, 0, len(argList))
			for _, v := range argList {
				if s, ok := v.(string); ok {
					sa = append(sa, s)
				}
			}
			cmd = exec.Command(command, sa...)
			em.add(snp.JobEvent{Type: "log", Message: "shell_used=direct"})
		} else {
			cmd = exec.Command(command)
		}
	case "auto", "cmd":
		if runtime.GOOS == "windows" {
			cmd = exec.Command("cmd", "/C", command)
			em.add(snp.JobEvent{Type: "log", Message: "shell_used=cmd"})
		} else {
			cmd = exec.Command("sh", "-c", command)
			em.add(snp.JobEvent{Type: "log", Message: "shell_used=sh"})
		}
	case "powershell", "pwsh", "sh", "bash":
		exe := shell
		if exe == "sh" || exe == "bash" {
			cmd = exec.Command(exe, "-c", command)
		} else {
			cmd = exec.Command(exe, "-NoProfile", "-Command", command)
		}
	default:
		return nil, snp.NewError("OPS718", "unsupported shell: "+shell)
	}
	cmd.SysProcAttr = shellSysProcAttr()
	if cwd != "" {
		cmd.Dir = cwd
	}
	// env: add on top of inherited; null unsets.
	if envMap, ok := args["env"].(map[string]any); ok {
		merged := map[string]string{}
		for _, kv := range os.Environ() {
			if k, v, ok := strings.Cut(kv, "="); ok {
				merged[k] = v
			}
		}
		for k, v := range envMap {
			if v == nil {
				delete(merged, k)
			} else if s, ok := v.(string); ok {
				merged[k] = s
			}
		}
		env := make([]string, 0, len(merged))
		for k, v := range merged {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	if len(stdinData) > 0 {
		cmd.Stdin = bytes.NewReader(stdinData)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &snpStreamWriter{em: em, stream: "stdout"}
	cmd.Stderr = &snpStreamWriter{em: em, stream: "stderr"}
	if err := cmd.Start(); err != nil {
		return nil, snp.NewError("OPS717", "failed to start process: "+err.Error())
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-ctx.Done():
		killProcessTree(cmd)
		<-done
		return nil, snp.NewError("JOB505", "cancelled")
	case err := <-done:
		_ = outBuf
		_ = errBuf
		if err == nil {
			return map[string]any{"exit_code": 0, "shell_used": usedShell}, nil
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code := ee.ExitCode()
			out := map[string]any{"exit_code": code, "shell_used": usedShell, "signal": ""}
			if code != 0 {
				return out, snp.NewError("OPS708", "command exited non-zero")
			}
			return out, nil
		}
		return nil, snp.NewError("OPS717", err.Error())
	}
}

type snpStreamWriter struct {
	em     *snpEmitter
	stream string
}

func (w *snpStreamWriter) Write(p []byte) (int, error) {
	w.em.output(w.stream, p)
	return len(p), nil
}

// ---- std.fs.* ----

type fsPath struct{ native string }

// validateWindowsFSAlias validates a Windows path using the legacy strict rules
// (drive letter, reserved names, ADS, trailing dots/spaces, wildcards, ..).
// It returns the normalized "C:/a/b" form or an SNP OPS701 error.
func validateWindowsFSAlias(p string) (string, *snp.EngineError) {
	norm, err := ValidatePath(strings.ReplaceAll(p, `\`, "/"))
	if err != nil {
		return "", snp.NewError("OPS701", err.Error())
	}
	return norm, nil
}

// verifyRealPathWindows opens the existing target and checks that its final OS
// path matches the requested path (blocks symlink/junction/short-name escapes).
func verifyRealPathWindows(norm string) *snp.EngineError {
	if runtime.GOOS != "windows" {
		return nil
	}
	osP, err := osPathOf(norm)
	if err != nil {
		return snp.NewError("OPS701", err.Error())
	}
	f, err := os.Open(osP)
	if err != nil {
		return snpOSError(err)
	}
	defer f.Close()
	fp, err := finalPathOf(f)
	if err != nil {
		return snp.NewError("OPS701", "cannot verify the real path")
	}
	w, err := winPathOf(fp)
	if err != nil || !EqualFoldPath(norm, w) {
		return snp.NewError("OPS701", "real path differs from the requested path (link/junction/short name)")
	}
	return nil
}

// verifyParentWindows checks the parent directory's real path when it exists.
func verifyParentWindows(norm string) *snp.EngineError {
	if runtime.GOOS != "windows" {
		return nil
	}
	parent := ParentPath(norm)
	if parent == "" {
		return nil
	}
	osP, err := osPathOf(parent)
	if err != nil {
		return nil
	}
	if _, statErr := os.Stat(osP); statErr != nil {
		return nil
	}
	return verifyRealPathWindows(parent)
}

func snpResolvePath(args map[string]any) (fsPath, *snp.EngineError) {
	mode := sStr(args, "path_mode")
	if mode == "" {
		mode = "posix"
	}
	switch mode {
	case "posix":
		mount := sStr(args, "mount")
		rel := sStr(args, "path")
		if mount == "" {
			mount = "/"
		}
		if strings.Contains(rel, "..") || strings.ContainsAny(rel, "\x00") {
			return fsPath{}, snp.NewError("OPS701", "path traversal rejected")
		}
		rel = strings.TrimLeft(rel, "/")
		if strings.HasPrefix(rel, ":") || strings.Contains(rel, ":") && runtime.GOOS == "windows" {
			return fsPath{}, snp.NewError("OPS701", "ambiguous path")
		}
		base := mountRoot(mount)
		native := filepath.Join(base, filepath.FromSlash(rel))
		if !pathWithin(base, native) {
			return fsPath{}, snp.NewError("OPS701", "path escapes the mount")
		}
		if runtime.GOOS == "windows" {
			norm, e := validateWindowsFSAlias(native)
			if e != nil {
				return fsPath{}, e
			}
			native = norm
		}
		return fsPath{native: native}, nil
	case "native":
		p := sStr(args, "path")
		if runtime.GOOS == "windows" {
			norm, e := validateWindowsFSAlias(p)
			if e != nil {
				return fsPath{}, e
			}
			return fsPath{native: norm}, nil
		}
		if !filepath.IsAbs(p) || strings.Contains(p, "..") || strings.ContainsAny(p, "\x00") {
			return fsPath{}, snp.NewError("OPS701", "native path must be absolute without traversal")
		}
		return fsPath{native: filepath.Clean(p)}, nil
	}
	return fsPath{}, snp.NewError("OPS701", "invalid path_mode")
}

func pathWithin(base, p string) bool {
	b := filepath.Clean(base)
	c := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		b, c = strings.ToLower(b), strings.ToLower(c)
	}
	rel, err := filepath.Rel(b, c)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel))
}

func snpFSList(args map[string]any) (map[string]any, *snp.EngineError) {
	p, e := snpResolvePath(args)
	if e != nil {
		return nil, e
	}
	if e := verifyRealPathWindows(p.native); e != nil {
		return nil, e
	}
	ents, err := os.ReadDir(p.native)
	if err != nil {
		return nil, snpOSError(err)
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].Name() < ents[j].Name() })
	cursor := sStr(args, "cursor")
	start := 0
	if cursor != "" {
		n, cerr := strconv.Atoi(strings.TrimPrefix(cursor, "c"))
		if cerr != nil || n < 0 {
			return nil, snp.NewError("OPS718", "invalid cursor")
		}
		start = n
	}
	const page = 2000
	out := []map[string]any{}
	truncated := false
	next := ""
	for i := start; i < len(ents); i++ {
		if len(out) >= page {
			truncated = true
			next = "c" + strconv.Itoa(i)
			break
		}
		info, _ := ents[i].Info()
		kind := "file"
		if ents[i].IsDir() {
			kind = "directory"
		} else if ents[i].Type()&os.ModeSymlink != 0 {
			kind = "symlink"
		}
		ent := map[string]any{"name": ents[i].Name(), "kind": kind}
		if info != nil {
			ent["size"] = info.Size()
			ent["modified_at"] = info.ModTime().UTC().Format(time.RFC3339)
		}
		out = append(out, ent)
	}
	res := map[string]any{"entries": out, "truncated": truncated}
	if truncated {
		res["next_cursor"] = next
	}
	return res, nil
}

func snpFSStat(args map[string]any) (map[string]any, *snp.EngineError) {
	p, e := snpResolvePath(args)
	if e != nil {
		return nil, e
	}
	if runtime.GOOS == "windows" {
		if _, statErr := os.Lstat(p.native); statErr == nil {
			if verr := verifyRealPathWindows(p.native); verr != nil {
				return nil, verr
			}
		} else if os.IsNotExist(statErr) {
			return map[string]any{"exists": false}, nil
		}
	}
	st, err := os.Lstat(p.native)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{"exists": false}, nil
		}
		return nil, snpOSError(err)
	}
	kind := "other"
	switch {
	case st.Mode()&os.ModeSymlink != 0:
		kind = "symlink"
	case st.IsDir():
		kind = "directory"
	case st.Mode().IsRegular():
		kind = "file"
	}
	out := map[string]any{"exists": true, "kind": kind, "size": st.Size(), "modified_at": st.ModTime().UTC().Format(time.RFC3339)}
	if kind == "file" {
		sha, err := fileSHA256(p.native)
		if err != nil {
			return nil, snpOSError(err)
		}
		out["sha256"] = "sha256:" + sha
	}
	return out, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (a *Agent) snpFSRead(ctx context.Context, s *snpSession, job snp.Job, em *snpEmitter) (map[string]any, *snp.EngineError) {
	args := job.Args
	p, e := snpResolvePath(args)
	if e != nil {
		return nil, e
	}
	if runtime.GOOS == "windows" {
		if verr := verifyRealPathWindows(p.native); verr != nil {
			return nil, verr
		}
	}
	st, err := os.Stat(p.native)
	if err != nil {
		return nil, snpOSError(err)
	}
	if st.IsDir() {
		return nil, snp.NewError("OPS718", "std.fs.read on a directory")
	}
	wholeSHA, err := fileSHA256(p.native)
	if err != nil {
		return nil, snpOSError(err)
	}
	size := st.Size()
	if size > 1<<30 {
		return nil, snp.NewError("OPS719", "file exceeds content_max_bytes")
	}
	offset := int64(0)
	if v, ok := sNum(args, "offset"); ok && v > 0 {
		offset = int64(v)
	}
	sliceSize := size - offset
	if sliceSize < 0 {
		sliceSize = 0
	}
	eof := true
	if v, ok := sNum(args, "length"); ok && v >= 1 && int64(v) < sliceSize {
		sliceSize = int64(v)
		eof = false
	}
	truncated := false
	if v, ok := sNum(args, "max_bytes"); ok && v >= 1 && int64(v) < sliceSize {
		sliceSize = int64(v)
		truncated = true
		eof = false
	}
	out := map[string]any{
		"size": size, "sha256": "sha256:" + wholeSHA,
		"slice_offset": offset, "slice_size": sliceSize, "eof": eof,
	}
	if truncated {
		out["truncated"] = true
	}
	content, hasContent := args["content"].(map[string]any)
	if !hasContent {
		return out, nil
	}
	// Upload the slice to the Server via PUT /content.
	f, err := os.Open(p.native)
	if err != nil {
		return nil, snpOSError(err)
	}
	defer f.Close()
	data := make([]byte, sliceSize)
	if sliceSize > 0 {
		if _, err := f.ReadAt(data, offset); err != nil && err != io.EOF {
			return nil, snpOSError(err)
		}
	}
	sliceSHA := "sha256:" + sha256Hex(data)
	out["slice_sha256"] = sliceSHA
	_ = content
	if err := s.putContent(ctx, job.ID, data, "application/octet-stream"); err != nil {
		return nil, snp.NewError("DAT606", "content upload failed: "+err.Error())
	}
	// Extra compatibility field: legacy bridge normalizes sha keys.
	out["content_size"] = sliceSize
	out["content_sha256"] = sliceSHA
	return out, nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (a *Agent) snpFSWrite(ctx context.Context, s *snpSession, job snp.Job) (map[string]any, *snp.EngineError) {
	args := job.Args
	p, e := snpResolvePath(args)
	if e != nil {
		return nil, e
	}
	content, ok := args["content"].(map[string]any)
	if !ok {
		return nil, snp.NewError("TRN101", "content is required")
	}
	size := int64(0)
	if v, ok := sNum(content, "size"); ok {
		size = int64(v)
	}
	wantSHA := strings.ToLower(strings.TrimSpace(sStr(content, "sha256")))
	if wantSHA != "" && !strings.HasPrefix(wantSHA, "sha256:") {
		wantSHA = "sha256:" + wantSHA
	}
	ifMode := sStr(args, "if_mode")
	if ifMode == "" {
		if sStr(args, "if_match") != "" {
			ifMode = "if_match"
		} else {
			ifMode = "create_only"
		}
	}
	if verr := verifyParentWindows(p.native); verr != nil {
		return nil, verr
	}
	// Pre-check the target condition before downloading.
	var existingSHA string
	_, statErr := os.Lstat(p.native)
	exists := statErr == nil
	if exists {
		if verr := verifyRealPathWindows(p.native); verr != nil {
			return nil, verr
		}
		if st, serr := os.Stat(p.native); serr == nil && st.IsDir() {
			return nil, snp.NewError("OPS714", "a directory exists at the target path")
		}
	}
	switch ifMode {
	case "create_only":
		if exists {
			return nil, snp.NewError("OPS714", "target already exists")
		}
	case "if_match":
		wantMatch := strings.ToLower(strings.TrimSpace(sStr(args, "if_match")))
		if wantMatch != "" && !strings.HasPrefix(wantMatch, "sha256:") {
			wantMatch = "sha256:" + wantMatch
		}
		if !exists {
			return nil, snp.NewError("DAT603", "target does not exist in if_match mode")
		}
		var err error
		existingSHA, err = fileSHA256(p.native)
		if err != nil {
			return nil, snpOSError(err)
		}
		if "sha256:"+existingSHA != wantMatch {
			return nil, snp.NewError("DAT603", "if_match sha256 mismatch")
		}
	case "overwrite":
	default:
		return nil, snp.NewError("TRN101", "invalid if_mode")
	}
	data, err := s.getContentFull(ctx, job.ID, size)
	if err != nil {
		if ae, ok := err.(*snpAPIError); ok {
			return nil, snp.NewError(ae.Obj.Code, ae.Obj.Detail)
		}
		return nil, snp.NewError("DAT606", "content download failed: "+err.Error())
	}
	gotSHA := "sha256:" + sha256Hex(data)
	if wantSHA != "" && wantSHA != gotSHA {
		return nil, snp.NewError("DAT601", "downloaded content sha256 mismatch")
	}
	if int64(len(data)) != size {
		return nil, snp.NewError("DAT601", "downloaded content size mismatch")
	}
	if err := os.MkdirAll(filepath.Dir(p.native), 0o755); err != nil {
		return nil, snpOSError(err)
	}
	tmp := p.native + ".sagent-tmp-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	tf, werr := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if werr == nil {
		_, werr = tf.Write(data)
		if werr == nil {
			werr = tf.Sync()
		}
		if cerr := tf.Close(); werr == nil {
			werr = cerr
		}
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return nil, snpOSError(werr)
	}
	defer os.Remove(tmp)
	if ifMode == "create_only" {
		// atomic create-only
		if err := os.Link(tmp, p.native); err != nil {
			if os.IsExist(err) {
				return nil, snp.NewError("OPS714", "target already exists")
			}
			// fallback: O_EXCL open
			f, oerr := os.OpenFile(p.native, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if oerr != nil {
				if os.IsExist(oerr) {
					return nil, snp.NewError("OPS714", "target already exists")
				}
				return nil, snpOSError(oerr)
			}
			_, _ = f.Write(data)
			_ = f.Close()
		}
		return map[string]any{"size": len(data), "sha256": gotSHA, "created": true}, nil
	}
	if err := os.Rename(tmp, p.native); err != nil {
		return nil, snpOSError(err)
	}
	return map[string]any{"size": len(data), "sha256": gotSHA, "created": !exists}, nil
}

func snpFSMkdir(args map[string]any) (map[string]any, *snp.EngineError) {
	p, e := snpResolvePath(args)
	if e != nil {
		return nil, e
	}
	parents := sBool(args, "parents")
	if st, err := os.Stat(p.native); err == nil {
		if st.IsDir() {
			if parents {
				return map[string]any{"created": false}, nil
			}
			return nil, snp.NewError("OPS714", "directory already exists")
		}
		return nil, snp.NewError("OPS714", "a file exists at the target path")
	}
	if parents {
		if err := os.MkdirAll(p.native, 0o755); err != nil {
			return nil, snpOSError(err)
		}
		return map[string]any{"created": true}, nil
	}
	if _, err := os.Stat(filepath.Dir(p.native)); err != nil {
		return nil, snp.NewError("OPS716", "parent directory does not exist")
	}
	if err := os.Mkdir(p.native, 0o755); err != nil {
		return nil, snpOSError(err)
	}
	return map[string]any{"created": true}, nil
}

func snpFSMove(args map[string]any) (map[string]any, *snp.EngineError) {
	srcA := map[string]any{}
	dstA := map[string]any{}
	if m, ok := args["src"].(map[string]any); ok {
		srcA = m
	}
	if m, ok := args["dst"].(map[string]any); ok {
		dstA = m
	}
	src, e := snpResolvePath(srcA)
	if e != nil {
		return nil, e
	}
	dst, e := snpResolvePath(dstA)
	if e != nil {
		return nil, e
	}
	if verr := verifyParentWindows(src.native); verr != nil {
		return nil, verr
	}
	if verr := verifyParentWindows(dst.native); verr != nil {
		return nil, verr
	}
	if _, err := os.Lstat(src.native); err != nil {
		if os.IsNotExist(err) {
			return nil, snp.NewError("OPS716", "source does not exist")
		}
		return nil, snpOSError(err)
	}
	if pathWithin(src.native, dst.native) && filepath.Clean(src.native) != filepath.Clean(dst.native) {
		return nil, snp.NewError("OPS701", "dst is inside src")
	}
	ifMode := sStr(args, "if_mode")
	if ifMode == "" {
		ifMode = "create_only"
	}
	if st, err := os.Lstat(dst.native); err == nil {
		if ifMode != "overwrite" || st.IsDir() {
			return nil, snp.NewError("OPS714", "destination exists")
		}
	}
	if err := os.Rename(src.native, dst.native); err != nil {
		if isCrossDevice(err) {
			return nil, snp.NewError("OPS718", "cross-mount/volume move is not supported")
		}
		return nil, snpOSError(err)
	}
	return map[string]any{"moved": true}, nil
}

func snpFSDelete(args map[string]any) (map[string]any, *snp.EngineError) {
	p, e := snpResolvePath(args)
	if e != nil {
		return nil, e
	}
	if verr := verifyParentWindows(p.native); verr != nil {
		return nil, verr
	}
	st, err := os.Lstat(p.native)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, snp.NewError("OPS716", "target does not exist")
		}
		return nil, snpOSError(err)
	}
	if isRootPath(p.native) {
		return nil, snp.NewError("OPS711", "refusing to delete a root")
	}
	if st.IsDir() {
		ents, err := os.ReadDir(p.native)
		if err != nil {
			return nil, snpOSError(err)
		}
		if len(ents) > 0 {
			return nil, snp.NewError("OPS710", "directory is not empty")
		}
	}
	if err := os.Remove(p.native); err != nil {
		return nil, snpOSError(err)
	}
	return map[string]any{"deleted": true}, nil
}

func isRootPath(p string) bool {
	c := filepath.Clean(p)
	if c == "/" || c == "." || c == `\` {
		return true
	}
	if runtime.GOOS == "windows" {
		if len(c) == 3 && c[1] == ':' && (c[2] == '\\' || c[2] == '/') {
			return true
		}
	}
	return false
}

func isCrossDevice(err error) bool {
	var le *os.LinkError
	if errors.As(err, &le) {
		return strings.Contains(le.Err.Error(), "cross-device")
	}
	return strings.Contains(err.Error(), "cross-device")
}

func snpOSError(err error) *snp.EngineError {
	if err == nil {
		return nil
	}
	if os.IsNotExist(err) {
		return snp.NewError("OPS716", "target not found")
	}
	if os.IsPermission(err) {
		return snp.NewError("OPS715", "access denied")
	}
	return snp.NewError("DAT606", err.Error())
}

// ---- std.desktop.screenshot ----

func (a *Agent) snpScreenshot(ctx context.Context, s *snpSession, job snp.Job, em *snpEmitter) (map[string]any, *snp.EngineError) {
	args := job.Args
	live := sBool(args, "live")
	req := shotReq{
		WindowID: sStr(args, "window_id"), Screen: sStr(args, "screen"),
		Format: strings.ToLower(sStr(args, "format")), CaptureMode: strings.ToLower(sStr(args, "capture_mode")),
	}
	if req.Format == "" {
		req.Format = "png"
	}
	if v, ok := sNum(args, "quality"); ok {
		req.Quality = int(v)
	}
	if v, ok := sNum(args, "max_width"); ok {
		req.MaxWidth = int(v)
	}
	if v, ok := sNum(args, "max_bytes"); ok {
		if v < 1024 {
			return nil, snp.NewError("TRN101", "max_bytes must be >= 1024")
		}
		req.MaxBytes = int64(v)
	}
	if live {
		fps, maxFrames := parseLiveOptions(args)
		// discovery / heartbeat で広告された上限 (limits.live_rate_limit_per_sec) を
		// 超えないようにする。
		if cap := s.liveRateLimit(); cap > 0 && fps > cap {
			fps = cap
		}
		if fps < liveMinFPS {
			fps = liveMinFPS
		}
		if fps > liveMaxFPS {
			fps = liveMaxFPS
		}
		return a.snpLiveStream(ctx, s, job, req, fps, maxFrames, em)
	}
	shot, serr := s.desktop.Screenshot(ctx, req)
	if serr != nil {
		return nil, serr
	}
	if err := s.putContent(ctx, job.ID, shot.Image, shot.MimeType); err != nil {
		return nil, snp.NewError("DAT606", "screenshot upload failed: "+err.Error())
	}
	out := map[string]any{
		"capture_id": shot.CaptureID, "width": shot.Width, "height": shot.Height,
		"rect": shot.Rect, "mime_type": shot.MimeType, "size": len(shot.Image),
		"sha256": "sha256:" + sha256Hex(shot.Image), "actual_capture_mode": shot.ActualCaptureMode,
		"coord_space": shot.CoordSpace,
	}
	if shot.WindowTitle != "" {
		out["window_title"] = shot.WindowTitle
	}
	if shot.App != "" {
		out["app"] = shot.App
	}
	if shot.CaptureFallbackReason != "" {
		out["capture_fallback_reason"] = shot.CaptureFallbackReason
	}
	return out, nil
}

// liveMinFPS / liveMaxFPS bound the requested live frame rate. v0.3.0-Suzume.7
// raises the ceiling to 60 fps (1..60); out-of-range requests are clamped
// instead of failing the job.
const (
	liveMinFPS     = 1
	liveMaxFPS     = 60
	liveDefaultFPS = 5
)

// Live pipeline tuning (v0.3.0-Suzume.7).
const (
	// liveMaxInFlight は同時に送る POST /live の上限。撮影と送信をパイプライン化し
	// RTT に縛られないようにするが、詰まったときに備えて小さく抑える。
	liveMaxInFlight = 3
)

// liveStaticKeepalive は画素が前回と同一 (静止画面) のときに送信を間引く間隔。
// Hub の待機リクエスト (liveNextFrameWait 3s) より十分短くして視聴を切らさない。
// テストで差し替えられるよう var。
var liveStaticKeepalive = 500 * time.Millisecond

// parseLiveOptions reads live_options.fps / live_options.max_frames and clamps
// them into the supported range. max_frames 0 means unlimited (the Hub always
// sends a positive cap so a dead viewer cannot leave a job streaming forever).
func parseLiveOptions(args map[string]any) (fps, maxFrames int) {
	fps = liveDefaultFPS
	if lo, ok := args["live_options"].(map[string]any); ok {
		if v, ok := sNum(lo, "fps"); ok {
			fps = min(max(int(v), liveMinFPS), liveMaxFPS)
		}
		if v, ok := sNum(lo, "max_frames"); ok {
			maxFrames = int(v)
			if maxFrames < 1 {
				maxFrames = 1
			}
		}
	}
	return fps, maxFrames
}

// snpLiveStream streams frames of one capture request in a single job until
// maxFrames (0 = unlimited), cancellation, or a hub error.
//
// v0.3.0-Suzume.7: 撮影と送信をパイプライン化した。
//   - 撮影ループは fps の間隔で撮り、未送信フレームは最新 1 枚だけを保持する
//     (送信が詰まっている間に新しいフレームが撮れたら古い未送信分は捨てる)。
//   - 送信は小さな in-flight 上限 (liveMaxInFlight) で並行実行し、RTT に縛られず
//     に 60 fps を狙えるようにした。seq は送信開始順に単調増加で割り当てる。
//   - Hub が 429 (レート制限) を返したら Retry-After 秒以上待ち、待機中のフレームは
//     落とす (frame-drop、seq は実際に送ったフレームで単調なまま)。410 (ジョブ終了)
//     なら即座に止まる。
//   - 画素 (エンコード結果) が前回送信と同一なら静止画面とみなし、送信を
//     liveStaticKeepalive 間隔に間引く (再縮小・再エンコードは screen 側の
//     キャッシュが省く)。視聴者は Hub の最新フレームを変わらず受け取れる。
//   - ctx 終了 (Hub からのキャンセル / タイムアウト) は撮影中でも拾って cancelled
//     で抜ける。
func (a *Agent) snpLiveStream(ctx context.Context, s *snpSession, job snp.Job, req shotReq, fps, maxFrames int, em *snpEmitter) (map[string]any, *snp.EngineError) {
	if fps < liveMinFPS {
		fps = liveMinFPS
	}
	if fps > liveMaxFPS {
		fps = liveMaxFPS
	}
	interval := time.Second / time.Duration(fps)
	s.c.mu.Lock()
	e2eeLive := s.c.mode == "e2ee" && s.c.peerE2EE != nil
	s.c.mu.Unlock()

	// runCtx はこのストリームの全 POST に使う。終了時 (410/エラー) に cancel して
	// 残りの in-flight リクエストを打ち切る。
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type liveSendResult struct {
		seq    int
		status int
		retry  time.Duration
		err    error
		apiErr *snpAPIError
	}
	// 結果の受け口は in-flight 上限より大きくとる (終了後も残りの goroutine が
	// ブロックせずに抜けられる)。
	results := make(chan liveSendResult, liveMaxInFlight+2)

	type liveFrame struct {
		seq  int
		body []byte
		hdr  map[string]string
		opts snpDoOpts
	}

	var (
		framesSent  int        // 204 を受け取ったフレーム数
		launched    int        // 送信を開始したフレーム数 (seq の割当元)
		inFlight    int        // 送信待ちのリクエスト数
		pending     *liveFrame // 未送信の最新フレーム (1 枚だけ)
		lastSentSeq int        // 204 を得たフレームの最大 seq
		lastImage   []byte     // 最後に送信したフレームの画素 (エンコード結果)
		lastSendAt  time.Time  // 最後に送信を開始した時刻 (静止 keepalive 用)
		retryUntil  time.Time  // 429 の Retry-After 待ちの終了時刻
		stopped     string
		stopErr     *snp.EngineError
	)
	nextAt := time.Now()

	buildMetaJSON := func(shot *shotOut) ([]byte, snp.LiveFrameMeta) {
		meta := snp.LiveFrameMeta{
			CaptureID: shot.CaptureID, Width: shot.Width, Height: shot.Height, Rect: shot.Rect,
			WindowTitle: shot.WindowTitle, App: shot.App, MimeType: shot.MimeType,
			ActualCaptureMode: shot.ActualCaptureMode, CaptureFallbackReason: shot.CaptureFallbackReason,
			CoordSpace: shot.CoordSpace,
		}
		if e2eeLive {
			// E2EE live frames omit Node-Frame-Meta: 4B BE len + meta JSON + image.
			for i := 0; i < 8; i++ {
				b, _ := json.Marshal(meta)
				if len(b) <= 16384 {
					return b, meta
				}
				if len(meta.WindowTitle) > 0 {
					meta.WindowTitle = trimUTF8Half(meta.WindowTitle)
					continue
				}
				meta.App = ""
			}
			b, _ := json.Marshal(meta)
			return b, meta
		}
		return nil, meta
	}

	makeFrame := func(shot *shotOut) *liveFrame {
		meta := snp.LiveFrameMeta{
			CaptureID: shot.CaptureID, Width: shot.Width, Height: shot.Height, Rect: shot.Rect,
			WindowTitle: shot.WindowTitle, App: shot.App, MimeType: shot.MimeType,
			ActualCaptureMode: shot.ActualCaptureMode, CaptureFallbackReason: shot.CaptureFallbackReason,
			CoordSpace: shot.CoordSpace,
		}
		f := &liveFrame{hdr: map[string]string{}}
		if e2eeLive {
			metaJSON, fullMeta := buildMetaJSON(shot)
			meta = fullMeta
			_ = meta
			body := make([]byte, 4+len(metaJSON)+len(shot.Image))
			body[0] = byte(len(metaJSON) >> 24)
			body[1] = byte(len(metaJSON) >> 16)
			body[2] = byte(len(metaJSON) >> 8)
			body[3] = byte(len(metaJSON))
			copy(body[4:], metaJSON)
			copy(body[4+len(metaJSON):], shot.Image)
			f.body = body
			f.hdr["Content-Type"] = "application/x-suzume-live-frame"
			f.opts.e2eeType = "application/x-suzume-live-frame"
		} else {
			f.body = shot.Image
			f.hdr["Content-Type"] = shot.MimeType
			f.hdr["Node-Frame-Meta"] = snpFrameMetaHeader(meta)
		}
		return f
	}

	// dispatch sends pending frames while the in-flight slot and the retry
	// window allow it. seq is assigned in dispatch order so frames are sent
	// with monotonically increasing Node-Frame-Seq values.
	dispatch := func() {
		if time.Now().Before(retryUntil) {
			return
		}
		for pending != nil && inFlight < liveMaxInFlight {
			if maxFrames > 0 && framesSent+inFlight >= maxFrames {
				pending = nil // 予算切れ: 未送信フレームは捨てる
				return
			}
			f := pending
			pending = nil
			launched++
			f.seq = launched
			f.hdr["Node-Frame-Seq"] = strconv.Itoa(f.seq)
			inFlight++
			lastSendAt = time.Now()
			go func(f *liveFrame) {
				res, err := s.c.do(runCtx, "POST", "/node/v0/jobs/"+job.ID+"/live", f.body, f.hdr, f.opts)
				sr := liveSendResult{seq: f.seq}
				if err != nil {
					sr.err = err
				} else {
					sr.status = res.Status
					switch res.Status {
					case 204, 410:
					case 429:
						sr.retry = liveRetryAfter(res.Header.Get("Retry-After"))
					default:
						sr.apiErr = snpErrOf(res)
					}
				}
				results <- sr
			}(f)
		}
	}

	// processResult applies one completed send. It returns false when the
	// stream must stop.
	processResult := func(sr liveSendResult) bool {
		inFlight--
		if sr.err != nil {
			if ctx.Err() != nil {
				stopped = "cancelled"
				return false
			}
			stopped = "error"
			stopErr = snp.NewError("SYS803", sr.err.Error())
			return false
		}
		switch sr.status {
		case 204:
			framesSent++
			if sr.seq > lastSentSeq {
				lastSentSeq = sr.seq
			}
		case 410:
			stopped = "live_gone"
			cancel()
			return false
		case 429:
			// Retry-After 秒以上待ってから次を送る。待機中のフレームは落とす
			// (frame-drop。貯めて後から送り直さない)。
			pending = nil
			if sr.retry > 0 {
				if until := time.Now().Add(sr.retry); until.After(retryUntil) {
					retryUntil = until
				}
			}
		default:
			stopped = "error"
			if sr.apiErr != nil {
				stopErr = snp.NewError(sr.apiErr.Obj.Code, sr.apiErr.Obj.Detail)
			} else {
				stopErr = snp.NewError("SYS803", "unexpected live response")
			}
			cancel()
			return false
		}
		return true
	}

	for stopped == "" {
		// 1) 完了した送信を処理する。
		for {
			select {
			case sr := <-results:
				if !processResult(sr) {
					break
				}
				continue
			default:
			}
			break
		}
		if stopped != "" {
			break
		}
		// 2) 送れるものがあれば送る。
		dispatch()
		// 3) max_frames に達して残りが無ければ正常終了。
		if maxFrames > 0 && framesSent >= maxFrames && inFlight == 0 && pending == nil {
			stopped = "max_frames"
			break
		}

		now := time.Now()
		inRetry := now.Before(retryUntil)
		budget := maxFrames <= 0 || framesSent+inFlight < maxFrames
		captureWindow := ctx.Err() == nil && !em.cancelRequested() && budget && !inRetry

		// 4) 撮影時刻なら撮る (撮影と送信は並行: in-flight の応答は select で拾う)。
		if captureWindow && !now.Before(nextAt) {
			shot, serr := s.desktop.Screenshot(ctx, req)
			if serr != nil {
				if ctx.Err() != nil {
					stopped = "cancelled"
				} else {
					stopped = "error"
					stopErr = serr
				}
				break
			}
			nextAt = nextAt.Add(interval)
			if n2 := time.Now(); nextAt.Before(n2) {
				nextAt = n2
			}
			// 静止画面: 前回送ったフレームと画素が同一なら、keepalive 間隔まで送信を
			// 間引く (再縮小・エンコードは screen 側のキャッシュが省いている)。
			static := lastImage != nil && bytes.Equal(shot.Image, lastImage)
			if static && time.Since(lastSendAt) < liveStaticKeepalive {
				continue
			}
			lastImage = shot.Image
			// 送信が詰まっていたら未送信の古いフレームは新しいものに差し替える
			// (最新フレーム優先)。
			pending = makeFrame(shot)
			dispatch()
			continue
		}

		// 5) 次のイベント (送信結果 / 次の撮影時刻 / Retry-After 明け / ctx) を待つ。
		var (
			timer   *time.Timer
			timerCh <-chan time.Time
		)
		if captureWindow {
			if d := time.Until(nextAt); d > 0 {
				timer = time.NewTimer(d)
				timerCh = timer.C
			}
		} else if inRetry {
			if d := time.Until(retryUntil); d > 0 {
				timer = time.NewTimer(d)
				timerCh = timer.C
			}
		}
		select {
		case sr := <-results:
			processResult(sr)
		case <-timerCh:
		case <-ctx.Done():
			stopped = "cancelled"
		}
		if timer != nil {
			timer.Stop()
		}
	}
	// 残りの in-flight リクエストを打ち切る (結果は受け口のバッファに収まり、
	// goroutine はブロックせずに抜ける)。
	cancel()
	out := map[string]any{"live": true, "frames_sent": framesSent, "last_frame_seq": lastSentSeq, "stopped_reason": stopped}
	if stopped == "cancelled" {
		return out, snp.NewError("JOB505", "cancelled")
	}
	if stopErr != nil {
		return out, stopErr
	}
	return out, nil
}

// liveRetryAfter parses a Retry-After header (whole seconds). 0 means "retry
// immediately" (Retry-After: 0): the frame is dropped and the next scheduled
// frame is sent without waiting.
func liveRetryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return 0
	}
	if n > 60 {
		n = 60
	}
	return time.Duration(n) * time.Second
}

func trimUTF8Half(s string) string {
	if len(s) == 0 {
		return s
	}
	cut := len(s) / 2
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func snpFrameMetaHeader(meta snp.LiveFrameMeta) string {
	// Fit within the 16 KiB plaintext Node-Frame-Meta cap by trimming title/app.
	for i := 0; i < 8; i++ {
		b, _ := json.Marshal(meta)
		enc := b64url(b)
		if len(enc) <= 16000 {
			return enc
		}
		if len(meta.WindowTitle) > 0 {
			meta.WindowTitle = meta.WindowTitle[:len(meta.WindowTitle)/2]
			continue
		}
		meta.App = ""
	}
	b, _ := json.Marshal(meta)
	return b64url(b)
}

func (e *snpEmitter) cancelRequested() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cancel
}
