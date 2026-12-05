package fs

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/yinzhenyu/qrypt/pkg/control"
)

type fakeHandleWaiter struct {
	result control.OperationHandleWaitResult
	err    error
}

func (f fakeHandleWaiter) OperationHandleWait(ctx context.Context, id string, timeout time.Duration) (control.OperationHandleWaitResult, error) {
	return f.result, f.err
}

func newTestOperationCommand() (*cobra.Command, *bytes.Buffer) {
	cmd := &cobra.Command{Use: "rm"}
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.Flags().Bool("json", false, "")
	return cmd, &out
}

func TestWaitOperationHandleTerminalSucceeded(t *testing.T) {
	cmd, out := newTestOperationCommand()
	waiter := fakeHandleWaiter{result: control.OperationHandleWaitResult{
		OperationHandleView: control.OperationHandleView{OperationID: "op-1", State: control.OperationHandleSucceeded},
	}}
	view, err := waitOperationHandle(cmd, waiter, "op-1", time.Second)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if view.OperationID != "op-1" {
		t.Fatalf("view = %+v", view)
	}
	if !strings.Contains(out.String(), "waiting for operation op-1") {
		t.Fatalf("missing progress hint: %q", out.String())
	}
}

func TestWaitOperationHandleTimeoutAndIncomplete(t *testing.T) {
	cases := []struct {
		name   string
		result control.OperationHandleWaitResult
		want   string
	}{
		{
			name: "timed out keeps running",
			result: control.OperationHandleWaitResult{
				OperationHandleView: control.OperationHandleView{OperationID: "op-2", State: control.OperationHandleRunning},
				TimedOut:            true,
			},
			want: "still running",
		},
		{
			name: "partial failure",
			result: control.OperationHandleWaitResult{
				OperationHandleView: control.OperationHandleView{OperationID: "op-3", State: control.OperationHandlePartialFail},
			},
			want: "finished as partial_failed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, _ := newTestOperationCommand()
			_, err := waitOperationHandle(cmd, fakeHandleWaiter{result: tc.result}, tc.result.OperationID, time.Second)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestPrintOperationHandle(t *testing.T) {
	cmd, out := newTestOperationCommand()
	if err := printOperationHandle(cmd, control.OperationHandleView{OperationID: "op-4", State: control.OperationHandleRunning}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "operation op-4 started (state running)") {
		t.Fatalf("plain output = %q", out.String())
	}

	cmd, out = newTestOperationCommand()
	_ = cmd.Flags().Set("json", "true")
	if err := printOperationHandle(cmd, control.OperationHandleView{OperationID: "op-5", State: control.OperationHandleQueued}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"operation_id": "op-5"`) {
		t.Fatalf("json output = %q", out.String())
	}
}
