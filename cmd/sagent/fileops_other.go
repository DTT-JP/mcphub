//go:build !windows

package main

import (
	"os"
)

func deleteFileByVerifiedPath(osPath string) error {
	return os.Remove(osPath)
}
