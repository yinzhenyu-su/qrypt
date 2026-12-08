//go:build !windows

package util

import (
	"os"
	"path/filepath"
)

// SyncDir flushes the directory entry itself so a rename inside dir survives a
// crash. Callers flush file contents themselves before renaming.
func SyncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func syncParentDirectory(path string) error { return SyncDir(filepath.Dir(path)) }
