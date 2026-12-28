package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCheckDataDirWritableExistingDir(t *testing.T) {
	dir := t.TempDir()
	if err := checkDataDirWritable(dir); err != nil {
		t.Fatalf("expected writable dir to pass, got %v", err)
	}
}

// 起動時は os.MkdirAll(c.DataDir, 0o700) で作られるので、まだ無い data_dir でも
// 既存の親に書ければ doctor は通す (Codex P2: PR #45)。
func TestCheckDataDirWritableMissingDirWithWritableParent(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "nested", "data_dir")
	if err := checkDataDirWritable(dir); err != nil {
		t.Fatalf("expected missing data_dir with writable parent to pass, got %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("checkDataDirWritable must not create %s", dir)
	}
}

func TestCheckDataDirWritableAncestorIsFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "notdir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkDataDirWritable(filepath.Join(file, "sub")); err == nil {
		t.Fatal("expected an error when an ancestor is a regular file")
	}
}

func TestCheckDataDirWritableReadOnlyParent(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("read-only directory permission check requires non-root POSIX")
	}
	parent := t.TempDir()
	ro := filepath.Join(parent, "readonly")
	if err := os.Mkdir(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
	if err := checkDataDirWritable(filepath.Join(ro, "data_dir")); err == nil {
		t.Fatal("expected an error when the nearest existing parent is read-only")
	}
}
