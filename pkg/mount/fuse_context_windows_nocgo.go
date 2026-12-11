//go:build windows && !cgo

package mount

// fuseCallerContext returns zero caller credentials on the Windows no-cgo
// host. There is no WinFsp mount there, so the underlying cgofuse stub calls a
// nil function pointer and relies on the Go runtime converting the resulting
// fault into a recoverable panic. On Windows that fault path is dispatched
// below the goroutine stack and is exactly the case golang/go#82977 documents
// as corrupting the Go heap; Go 1.27.5 turns it into a fatal error instead.
// Skipping the call removes the recover from the hot stat path entirely.
func fuseCallerContext() (uid uint32, gid uint32) {
	return 0, 0
}
