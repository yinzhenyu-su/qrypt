//go:build windows

package control

// operationCrashPoint is a no-op on Windows: the crash harness is
// unix-only because it re-execs the test binary and requires SIGKILL.
func operationCrashPoint(string) {}
