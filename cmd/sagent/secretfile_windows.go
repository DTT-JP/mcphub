//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"golang.org/x/sys/windows"
)

// secretFileSDDL is a protected DACL that grants full control only to
// NT AUTHORITY\SYSTEM and BUILTIN\Administrators — the same ACEs that
// install.ps1 applies to token.dat / config.json / agent.log.
const secretFileSDDL = "D:P(A;;FA;;;SY)(A;;FA;;;BA)"

// restrictSecretFile replaces path's DACL with an explicit Administrators /
// SYSTEM only DACL and blocks inheritance.
//
// The install directory itself grants Users:(RX) so that the Start Menu
// shortcut, update.ps1 and hubctl.exe work for standard users. Files created
// in that directory later (token.dat, config.json, agent.log) would otherwise
// inherit Users:(RX), and token.dat is only DPAPI LOCAL_MACHINE protected, so
// any local user who can read it can also decrypt the device token. install.ps1
// cannot restrict files that do not exist yet, so the agent applies the same
// restriction itself whenever it creates or touches those files.
//
// Non-elevated processes are left alone: a standard user who created files in
// a -NoAcl / custom folder must still be able to read them.
func restrictSecretFile(path string) error {
	if !isProcessElevated() {
		return nil
	}
	sd, err := windows.SecurityDescriptorFromString(secretFileSDDL)
	if err != nil {
		return fmt.Errorf("セキュリティ記述子を作れません: %w", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("DACL を取得できません: %w", err)
	}
	err = windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil,
	)
	runtime.KeepAlive(sd)
	if err != nil {
		return fmt.Errorf("ACL を設定できません: %w", err)
	}
	return nil
}

func restrictSecretFileIfExists(path string) error {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return restrictSecretFile(path)
}

// hardenStateFiles re-applies the restrictive ACL to state files that older
// versions created with inherited Users read access. It is a no-op unless the
// process is elevated (see restrictSecretFile), and errors are ignored because
// a later installer run or elevated start retries the same restriction.
// snp_state.json holds the node signing key and E2EE key (plain PKCS#8 base64)
// so it must be protected like token.dat.
func hardenStateFiles(dir string) {
	for _, name := range []string{"token.dat", "config.json", "snp_state.json", "agent.log"} {
		_ = restrictSecretFileIfExists(filepath.Join(dir, name))
	}
}

// writeSecretFile atomically writes data to path via a temp file in the same
// directory. The empty temp file is restricted before any content is written,
// so the secret never exists with inherited Users read access. All handles to
// the temp file are closed before SetNamedSecurityInfo runs to avoid sharing
// violations.
func writeSecretFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".config-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if err := restrictSecretFile(tmpName); err != nil {
		return err
	}
	f, err := os.OpenFile(tmpName, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	ok = true
	return nil
}
