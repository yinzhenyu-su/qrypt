//go:build !windows

package control

import (
	"os"
	"syscall"
	"time"
)

// operationCrashPoint kills the current process at a named test crash point
// when the fault-injection harness enables it. Production builds never set the
// environment, so this is a no-op outside the opt-in harness.
func operationCrashPoint(point string) {
	if os.Getenv("QRYPT_TEST_CRASH_HARNESS") != "1" {
		return
	}
	if os.Getenv("QRYPT_TEST_CRASH_AT") != point {
		return
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	// SIGKILL delivery is asynchronous: keep the handler from writing a
	// response (or recording a result) after the request to die.
	for {
		time.Sleep(time.Second)
	}
}
