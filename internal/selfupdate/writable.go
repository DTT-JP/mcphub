package selfupdate

import (
	"fmt"
	"os"
	"path/filepath"
)

// CheckWritable verifies that a temporary file can be created and removed in
// the directory containing targetPath before downloading an update.
func CheckWritable(targetPath string) error {
	dir := filepath.Dir(targetPath)
	f, err := os.CreateTemp(dir, ".mcphub-writecheck-*")
	if err != nil {
		return fmt.Errorf("selfupdate: directory not writable (%s): %w", dir, err)
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return nil
}
