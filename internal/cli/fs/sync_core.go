package fs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	cliruntime "github.com/yinzhenyu/qrypt/internal/cli/runtime"
	"github.com/yinzhenyu/qrypt/pkg/control"
	"github.com/yinzhenyu/qrypt/pkg/fsclient"
	syncer "github.com/yinzhenyu/qrypt/pkg/syncer"
)

// syncWaitWindow is the maximum single /wait window; Core caps it at five
// minutes, so a longer sync is followed with repeated waits.
const syncWaitWindow = 5 * time.Minute

// runCoreSync executes a VFS↔VFS sync inside the resident Core. It reports
// handled=false when the pair is not eligible, so callers keep the local
// executor path.
func runCoreSync(rt cliruntime.Runtime, cmd *cobra.Command, ctx context.Context, fs *fsclient.FS, source, destination string, req syncer.Request) (bool, error) {
	coreReq := control.SyncOperationRequest{
		Source:      source,
		Destination: destination,
		Delete:      req.Delete,
		Hash:        req.Hash,
		Resume:      req.Resume,
		DryRun:      req.DryRun,
		Compare:     req.CompareMode,
		Conflict:    req.Conflict,
	}
	if req.DryRun {
		data, err := fs.SyncDryRun(ctx, coreReq)
		if err != nil {
			return true, err
		}
		var result syncer.Result
		if err := json.Unmarshal(data, &result); err != nil {
			return true, fmt.Errorf("decode sync plan: %w", err)
		}
		return true, FinishSync(rt, cmd, result, req.Conflict)
	}
	detach, _ := cmd.Flags().GetBool("detach")
	view, err := fs.SyncOperation(ctx, coreReq)
	if err != nil {
		return true, err
	}
	if detach {
		return true, printOperationHandle(cmd, view)
	}
	final, err := waitCoreSync(ctx, fs, view.OperationID)
	if err != nil {
		return true, err
	}
	if final.State == control.OperationHandleCanceled {
		return true, rt.ExitError(cliruntime.ExitPartial, fmt.Errorf("sync was canceled"))
	}
	if final.State == control.OperationHandleFailed || final.State == control.OperationHandleInterrupted {
		message := string(final.State)
		if final.Error != nil {
			message = final.Error.Code + ": " + final.Error.Message
		}
		return true, fmt.Errorf("sync %s", message)
	}
	if final.Result == nil || len(final.Result.Data) == 0 {
		return true, errors.New("sync finished without a result")
	}
	var result syncer.Result
	if err := json.Unmarshal(final.Result.Data, &result); err != nil {
		return true, fmt.Errorf("decode sync result: %w", err)
	}
	return true, FinishSync(rt, cmd, result, req.Conflict)
}

// waitCoreSync follows a long sync operation with repeated bounded waits.
func waitCoreSync(ctx context.Context, fs *fsclient.FS, id string) (control.OperationHandleView, error) {
	for {
		out, err := fs.OperationHandleWait(ctx, id, syncWaitWindow)
		if err != nil {
			return control.OperationHandleView{}, err
		}
		if !out.TimedOut {
			return out.OperationHandleView, nil
		}
		if err := ctx.Err(); err != nil {
			return control.OperationHandleView{}, err
		}
	}
}
