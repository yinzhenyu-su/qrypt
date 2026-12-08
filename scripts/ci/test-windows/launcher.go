// Command test-windows-launcher runs a Windows test binary with an absolute
// argv[0].
//
// A few tests re-exec os.Args[0] to probe process-wide state (pkg/logging's
// stderr probe, pkg/control's mutation crash helper). WSL interop reduces
// argv[0] of the executables it starts to the base name and replaces the child
// PATH with the Windows one, so neither the bare name nor PATH finds the
// binary. scripts/ci/test-windows.sh therefore starts every test binary
// through this launcher, which execs the absolute path it is given.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: test-windows-launcher <exe> [args...]")
		os.Exit(2)
	}
	cmd := exec.Command(os.Args[1], os.Args[2:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "test-windows-launcher:", err)
		os.Exit(1)
	}
}
