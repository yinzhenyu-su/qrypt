package fs

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"github.com/yinzhenyu/qrypt/internal/cli/i18n"
	cliruntime "github.com/yinzhenyu/qrypt/internal/cli/runtime"
	"github.com/yinzhenyu/qrypt/pkg/control"
)

// asyncOperations is implemented by the Core-backed filesystem. In-process
// filesystems keep the synchronous path so existing command contracts and
// tests are unaffected.
type asyncOperations interface {
	RemoveAsync(ctx context.Context, path string) (control.OperationHandleView, error)
	CopyAsync(ctx context.Context, source, destination string, recursive, force bool) (control.OperationHandleView, error)
	OperationHandleWait(ctx context.Context, id string, timeout time.Duration) (control.OperationHandleWaitResult, error)
}

// operationHandleWaiter is the subset needed to observe a handle, kept separate
// so the wait helper can be tested without a full filesystem.
type operationHandleWaiter interface {
	OperationHandleWait(ctx context.Context, id string, timeout time.Duration) (control.OperationHandleWaitResult, error)
}

// printOperationHandle reports a detached long operation. JSON output prints the
// full handle so clients can persist the operation ID.
func printOperationHandle(cmd *cobra.Command, view control.OperationHandleView) error {
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		return cliruntime.WritePrettyJSON(cmd.OutOrStdout(), view)
	}
	fmt.Fprintln(cmd.OutOrStdout(), i18n.FromCommand(cmd).T("out.fs.operation.detached", view.OperationID, view.State))
	return nil
}

// waitOperationHandle waits for a long operation within the command timeout and
// maps the terminal state to the command's error contract. A timeout leaves the
// operation running in the Core and reports the operation ID so the caller can
// keep observing it.
func waitOperationHandle(cmd *cobra.Command, waiter operationHandleWaiter, id string, timeout time.Duration) (control.OperationHandleView, error) {
	tr := i18n.FromCommand(cmd)
	if timeout > 0 {
		fmt.Fprintln(cmd.ErrOrStderr(), tr.T("out.fs.operation.waiting", id, timeout.String()))
	}
	result, err := waiter.OperationHandleWait(context.Background(), id, timeout)
	if err != nil {
		return result.OperationHandleView, err
	}
	if result.TimedOut {
		return result.OperationHandleView, fmt.Errorf("%s", tr.T("err.fs.operation_timed_out", id, string(result.State)))
	}
	switch result.State {
	case control.OperationHandleSucceeded:
		return result.OperationHandleView, nil
	case control.OperationHandlePartialFail, control.OperationHandleFailed,
		control.OperationHandleCanceled, control.OperationHandleInterrupted:
		return result.OperationHandleView, fmt.Errorf("%s", tr.T("err.fs.operation_incomplete", id, string(result.State)))
	default:
		return result.OperationHandleView, nil
	}
}

// detachFlagUsage returns the shared i18n description for --detach.
func addDetachFlag(cmd *cobra.Command) {
	cmd.Flags().Bool("detach", false, "start the operation in the Core and print the operation ID instead of waiting")
}
