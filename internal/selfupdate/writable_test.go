package selfupdate

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCheckWritable(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "mcphub")
	if err := CheckWritable(target); err != nil {
		t.Fatalf("expected writable temp dir to succeed, got %v", err)
	}

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		roDir := filepath.Join(dir, "readonly")
		if err := os.Mkdir(roDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })
		if err := CheckWritable(filepath.Join(roDir, "mcphub")); err == nil {
			t.Fatal("expected read-only directory to fail CheckWritable")
		}
	}
}
