package core

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/control"
	"github.com/yinzhenyu/qrypt/pkg/task"
)

// operationHandlePollInterval is how often a watcher refreshes a handle from
// the task journal. It is a projection refresh, not the source of truth: the
// journal remains authoritative after a restart.
const operationHandlePollInterval = 250 * time.Millisecond

// coreOperationHandleService executes long operations inside the resident
// Core and projects their task state onto the durable handle.
type coreOperationHandleService struct {
	core *Core
	ctx  context.Context // control server lifetime; watchers stop with it

	syncMu      sync.Mutex
	syncCancels map[string]context.CancelFunc
}

func (c *Core) operationHandleStore() (*control.OperationHandleStore, error) {
	if c.opHandleStore != nil {
		return c.opHandleStore, nil
	}
	if c.runtimeLayout.StateDir == "" {
		return nil, nil
	}
	store, err := control.OpenOperationHandleStore(filepath.Join(c.runtimeLayout.StateDir, "operations-handles"))
	if err != nil {
		return nil, err
	}
	c.opHandleStore = store
	return store, nil
}

// longOperationTaskRequest maps a control-plane long-operation request onto the
// existing task creation path. Only recursive remove and copy are represented
// as async handles today; anything else is rejected by the caller.
func longOperationTaskRequest(req control.LongOperationRequest) (task.Request, error) {
	switch req.Kind {
	case "remove":
		return task.Request{
			Type:  task.TypeDeleteBatch,
			Items: []task.Item{{Path: req.Path}},
			Options: task.Options{
				Recursive: req.Recursive,
			},
		}, nil
	case "copy":
		return task.Request{
			Type: task.TypeCopy,
			Items: []task.Item{{
				SourcePath: req.Path,
				DestPath:   req.Destination,
			}},
			Options: task.Options{
				Recursive: req.Recursive,
				Overwrite: req.Overwrite,
			},
		}, nil
	default:
		return task.Request{}, fmt.Errorf("core: unsupported long operation kind %q", req.Kind)
	}
}

func (s *coreOperationHandleService) StartOperation(ctx context.Context, store *control.OperationHandleStore, handle *control.OperationHandle, req control.LongOperationRequest) error {
	if handle == nil {
		return errors.New("core: nil operation handle")
	}
	if req.Kind == operationKindSync {
		return s.startSyncOperation(store, handle, req)
	}
	taskReq, err := longOperationTaskRequest(req)
	if err != nil {
		return err
	}
	created, err := s.core.CreateTask(ctx, taskReq)
	if err != nil {
		return err
	}
	handle.State = control.OperationHandleRunning
	handle.TaskIDs = []string{created.ID}
	started := time.Now().UTC()
	handle.StartedAt = &started
	handle.Progress = progressFromTasks([]task.Task{created})
	if err := store.Update(handle); err != nil {
		// The task is already submitted; cancel it so unobservable work does
		// not keep running behind a handle the caller was never told about.
		if manager, mgrErr := s.core.taskManager(); mgrErr == nil {
			_ = manager.CancelTask(context.Background(), created.ID)
		}
		return err
	}
	s.core.watchOperationHandle(s.ctx, store, handle.OperationID)
	return nil
}

func (s *coreOperationHandleService) CancelOperation(ctx context.Context, store *control.OperationHandleStore, handle *control.OperationHandle) error {
	if handle == nil {
		return control.ErrOperationNotFound
	}
	if handle.State.Terminal() || handle.State == control.OperationHandleInterrupted {
		return nil
	}
	if handle.State != control.OperationHandleCanceling {
		handle.State = control.OperationHandleCanceling
		handle.Error = nil
		if err := store.Update(handle); err != nil {
			return err
		}
	}
	if handle.Kind == operationKindSync {
		s.cancelSyncOperation(handle.OperationID)
		return nil
	}
	manager, err := s.core.taskManager()
	if err != nil {
		return err
	}
	for _, taskID := range handle.TaskIDs {
		if err := manager.CancelTask(ctx, taskID); err != nil && !errors.Is(err, task.ErrNotFound) {
			return err
		}
	}
	s.core.watchOperationHandle(s.ctx, store, handle.OperationID)
	return nil
}

func (s *coreOperationHandleService) RecoverOperations(ctx context.Context, store *control.OperationHandleStore) error {
	if store == nil {
		return nil
	}
	pending, err := store.Pending()
	if err != nil {
		return err
	}
	for _, handle := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.recoverHandle(ctx, store, handle); err != nil {
			return err
		}
	}
	return nil
}

func (s *coreOperationHandleService) recoverHandle(ctx context.Context, store *control.OperationHandleStore, handle *control.OperationHandle) error {
	if handle.Kind == operationKindSync {
		return s.recoverSyncHandle(store, handle)
	}
	if len(handle.TaskIDs) == 0 {
		markHandleInterrupted(handle, "operation_interrupted", "the operation has no recorded task to resume")
		return store.Update(handle)
	}
	tasks, missing, err := s.core.operationHandleTasks(ctx, handle.TaskIDs)
	if err != nil {
		return err
	}
	if missing {
		markHandleInterrupted(handle, "details_expired", "the task journal no longer holds the work for this operation")
		return store.Update(handle)
	}
	handle.Progress = progressFromTasks(tasks)
	if allTaskStatesTerminal(tasks) {
		finalizeHandle(handle, tasks)
		return store.Update(handle)
	}
	// Reattach to work that is still runnable. A handle that was canceling
	// stays canceling; the watcher settles it once cancellation lands.
	if handle.State != control.OperationHandleCanceling {
		handle.State = control.OperationHandleRunning
		if handle.StartedAt == nil {
			started := time.Now().UTC()
			handle.StartedAt = &started
		}
	}
	if err := store.Update(handle); err != nil {
		return err
	}
	s.core.watchOperationHandle(ctx, store, handle.OperationID)
	return nil
}

func (c *Core) operationHandleTasks(ctx context.Context, ids []string) ([]task.Task, bool, error) {
	manager, err := c.taskManager()
	if err != nil {
		return nil, false, err
	}
	out := make([]task.Task, 0, len(ids))
	for _, id := range ids {
		item, err := manager.GetTask(ctx, id)
		if errors.Is(err, task.ErrNotFound) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		out = append(out, item)
	}
	return out, false, nil
}

func (c *Core) watchOperationHandle(ctx context.Context, store *control.OperationHandleStore, id string) {
	if ctx == nil || store == nil || id == "" {
		return
	}
	go func() {
		ticker := time.NewTicker(operationHandlePollInterval)
		defer ticker.Stop()
		for {
			done, err := c.refreshOperationHandle(ctx, store, id)
			if err != nil || done {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// refreshOperationHandle projects the current task state onto the handle and
// reports whether the handle reached a state the watcher can stop on.
func (c *Core) refreshOperationHandle(ctx context.Context, store *control.OperationHandleStore, id string) (bool, error) {
	handle, err := store.Load(id)
	if err != nil || handle == nil {
		return true, err
	}
	if handle.State.Terminal() || handle.State == control.OperationHandleInterrupted {
		return true, nil
	}
	if len(handle.TaskIDs) == 0 {
		markHandleInterrupted(handle, "operation_interrupted", "the operation has no recorded task to resume")
		return true, store.Update(handle)
	}
	tasks, missing, err := c.operationHandleTasks(ctx, handle.TaskIDs)
	if err != nil {
		return false, err
	}
	if missing {
		markHandleInterrupted(handle, "details_expired", "the task journal no longer holds the work for this operation")
		return true, store.Update(handle)
	}
	progress := progressFromTasks(tasks)
	changed := progress != handle.Progress
	if allTaskStatesTerminal(tasks) {
		finalizeHandle(handle, tasks)
		handle.Progress = progress
		return true, store.Update(handle)
	}
	if handle.State == control.OperationHandleQueued {
		handle.State = control.OperationHandleRunning
		if handle.StartedAt == nil {
			started := time.Now().UTC()
			handle.StartedAt = &started
		}
		changed = true
	}
	if !changed {
		return false, nil
	}
	handle.Progress = progress
	return false, store.Update(handle)
}

func markHandleInterrupted(handle *control.OperationHandle, code, message string) {
	handle.State = control.OperationHandleInterrupted
	handle.Error = &control.OperationHandleError{Code: code, Message: message}
	handle.Result = &control.OperationHandleResult{Status: string(control.OperationHandleInterrupted), Code: code, Message: message}
}

func progressFromTasks(tasks []task.Task) control.OperationProgress {
	var progress control.OperationProgress
	for _, item := range tasks {
		progress.ItemsTotal += int(item.Progress.ItemsTotal)
		progress.ItemsDone += int(item.Progress.ItemsDone)
		progress.ItemsFailed += int(item.Progress.ItemsFailed)
		total := item.Progress.TransferBytesTotal
		if total == 0 {
			total = item.Progress.SourceBytesTotal
		}
		done := item.Progress.TransferBytesDone
		if done == 0 {
			done = item.Progress.SourceBytesDone
		}
		progress.BytesTotal += total
		progress.BytesDone += done
		if progress.CurrentPath == "" {
			if item.Progress.CurrentPath != "" {
				progress.CurrentPath = item.Progress.CurrentPath
			} else {
				progress.CurrentPath = item.Path
			}
		}
		if progress.Phase == "" && item.Progress.Phase != "" {
			progress.Phase = string(item.Progress.Phase)
		}
	}
	if progress.ItemsTotal == 0 && progress.BytesTotal == 0 {
		// Empty batches are still terminal work; avoid a synthetic "0/0".
		progress.ItemsTotal = 0
	}
	return progress
}

func allTaskStatesTerminal(tasks []task.Task) bool {
	if len(tasks) == 0 {
		return false
	}
	for _, item := range tasks {
		if !taskStateTerminal(item.State) {
			return false
		}
	}
	return true
}

func taskStateTerminal(state task.State) bool {
	switch state {
	case task.StateSucceeded, task.StatePartialFailed, task.StateFailed, task.StateCanceled:
		return true
	}
	return false
}

func finalizeHandle(handle *control.OperationHandle, tasks []task.Task) {
	var succeeded, failed, partial, canceled int
	for _, item := range tasks {
		switch item.State {
		case task.StateSucceeded:
			succeeded++
		case task.StatePartialFailed:
			partial++
			failed++
		case task.StateFailed:
			failed++
		case task.StateCanceled:
			canceled++
		default:
			failed++
		}
	}
	state := control.OperationHandleSucceeded
	if handle.State == control.OperationHandleCanceling && canceled > 0 {
		state = control.OperationHandleCanceled
	}
	if failed > 0 {
		if succeeded == 0 && canceled == 0 && partial == 0 {
			state = control.OperationHandleFailed
		} else {
			state = control.OperationHandlePartialFail
		}
	}
	if canceled > 0 && failed == 0 && succeeded == 0 {
		state = control.OperationHandleCanceled
	}
	status := string(state)
	handle.State = state
	handle.Result = &control.OperationHandleResult{
		Status:    status,
		Succeeded: succeeded,
		Failed:    failed,
		Canceled:  canceled,
	}
	if state == control.OperationHandleFailed {
		handle.Result.Code = "operation_failed"
		handle.Result.Message = "the operation did not complete"
	}
	if state == control.OperationHandlePartialFail {
		handle.Result.Code = "operation_partial"
		handle.Result.Message = "the operation completed with failures"
	}
}
