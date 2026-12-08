//go:build windows

package util

// SyncDir is a no-op on Windows: FlushFileBuffers rejects directory handles
// with ERROR_ACCESS_DENIED, and NTFS journals directory metadata itself.
// Atomic renames on Windows rely on MOVEFILE_WRITE_THROUGH instead.
func SyncDir(string) error { return nil }

func syncParentDirectory(string) error { return nil }
