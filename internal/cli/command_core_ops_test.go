package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/control"
)

type opsListOutput struct {
	Operations []struct {
		OperationID string `json:"operation_id"`
		Kind        string `json:"kind"`
		Path        string `json:"path"`
		State       string `json:"state"`
	} `json:"operations"`
	Pending int `json:"pending"`
}

func TestCoreOpsListAndShow(t *testing.T) {
	base, err := os.MkdirTemp("", "qrypt-core-ops-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	configPath, _ := writeCoreServeTestConfig(t, base)

	if _, err := executeRoot(t, "fs", "mkdir", "/local/ops-dir", "--config", configPath); err != nil {
		t.Fatalf("fs mkdir: %v", err)
	}

	listOut, err := executeRoot(t, "core", "ops", "list", "--json", "--config", configPath)
	if err != nil {
		t.Fatalf("core ops list: %v", err)
	}
	var list opsListOutput
	if err := json.Unmarshal([]byte(listOut), &list); err != nil {
		t.Fatalf("decode ops list: %v output=%s", err, listOut)
	}
	if len(list.Operations) == 0 {
		t.Fatalf("ops list is empty: %s", listOut)
	}
	var mkdir *struct {
		OperationID string `json:"operation_id"`
		Kind        string `json:"kind"`
		Path        string `json:"path"`
		State       string `json:"state"`
	}
	for i := range list.Operations {
		if list.Operations[i].Kind == "mkdir" && list.Operations[i].Path == "/local/ops-dir" {
			mkdir = &list.Operations[i]
			break
		}
	}
	if mkdir == nil {
		t.Fatalf("mkdir operation missing from list: %s", listOut)
	}
	if mkdir.State != "completed" {
		t.Fatalf("mkdir operation state = %q, want completed", mkdir.State)
	}

	showOut, err := executeRoot(t, "core", "ops", "show", mkdir.OperationID, "--json", "--config", configPath)
	if err != nil {
		t.Fatalf("core ops show: %v", err)
	}
	if !strings.Contains(showOut, mkdir.OperationID) || !strings.Contains(showOut, `"state": "completed"`) {
		t.Fatalf("ops show does not return the record: %s", showOut)
	}
	if _, err := executeRoot(t, "core", "ops", "show", "no-such-operation", "--json", "--config", configPath); err == nil {
		t.Fatal("ops show of an unknown ID unexpectedly succeeded")
	}

	statusOut, err := executeRoot(t, "core", "status", "--json", "--config", configPath)
	if err != nil {
		t.Fatalf("core status: %v", err)
	}
	if !strings.Contains(statusOut, `"operations_pending": 0`) {
		t.Fatalf("core status does not report the pending operation count: %s", statusOut)
	}
}

type opsReconcileOutput struct {
	DryRun     bool `json:"dry_run"`
	Applied    int  `json:"applied"`
	Forgotten  int  `json:"forgotten"`
	Unresolved int  `json:"unresolved"`
	Entries    []struct {
		OperationID string `json:"operation_id"`
		Outcome     string `json:"outcome"`
		State       string `json:"state"`
	} `json:"entries"`
}

func writeOperationRecordFixture(t *testing.T, workDir string, rec control.OperationRecord) {
	t.Helper()
	dir := filepath.Join(workDir, "state", "operations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, rec.OperationID+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readOperationStateFixture(t *testing.T, workDir, id string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(workDir, "state", "operations", id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var rec control.OperationRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	return rec.State
}

func TestCoreOpsReconcile(t *testing.T) {
	base, err := os.MkdirTemp("", "qrypt-core-reconcile-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	configPath, workDir := writeCoreServeTestConfig(t, base)

	// Create the target on the remote so the crafted record's postcondition
	// holds; this also starts the Core before the records are written.
	if _, err := executeRoot(t, "fs", "mkdir", "/local/recon-dir", "--config", configPath); err != nil {
		t.Fatalf("fs mkdir: %v", err)
	}

	now := time.Now().UTC()
	applied := control.OperationRecord{
		Schema:         1,
		OperationID:    "op-recon-applied",
		Fingerprint:    "sha256:op-recon-applied",
		Mount:          "local",
		Path:           "/local/recon-dir",
		Kind:           "mkdir",
		Intent:         json.RawMessage(`{"kind":"mkdir","path":"/local/recon-dir"}`),
		State:          "reconciliation_required",
		AttemptStarted: true,
		CreatedAt:      now,
		StartedAt:      now,
	}
	unobservable := control.OperationRecord{
		Schema:         1,
		OperationID:    "op-recon-flush",
		Fingerprint:    "sha256:op-recon-flush",
		Mount:          "local",
		Path:           "/local/recon-put",
		Kind:           "flush",
		Intent:         json.RawMessage(`{"kind":"flush","path":"/local/recon-put"}`),
		State:          "reconciliation_required",
		AttemptStarted: true,
		CreatedAt:      now,
		StartedAt:      now,
	}
	writeOperationRecordFixture(t, workDir, applied)
	writeOperationRecordFixture(t, workDir, unobservable)

	dryOut, err := executeRoot(t, "core", "ops", "reconcile", "--json", "--config", configPath)
	if err != nil {
		t.Fatalf("core ops reconcile dry run: %v", err)
	}
	var dry opsReconcileOutput
	if err := json.Unmarshal([]byte(dryOut), &dry); err != nil {
		t.Fatalf("decode dry-run report: %v output=%s", err, dryOut)
	}
	if !dry.DryRun || dry.Applied != 0 || dry.Unresolved != 1 {
		t.Fatalf("dry-run report = %+v, want dry_run applied=0 unresolved=1", dry)
	}
	if state := readOperationStateFixture(t, workDir, applied.OperationID); state != "reconciliation_required" {
		t.Fatalf("dry run changed record state to %q", state)
	}

	statusOut, err := executeRoot(t, "core", "status", "--json", "--config", configPath)
	if err != nil {
		t.Fatalf("core status: %v", err)
	}
	if !strings.Contains(statusOut, `"operations_pending": 2`) {
		t.Fatalf("core status pending count is not 2: %s", statusOut)
	}
	pendingOut, err := executeRoot(t, "core", "ops", "list", "--state", "pending", "--json", "--config", configPath)
	if err != nil {
		t.Fatalf("core ops list --state pending: %v", err)
	}
	var pending opsListOutput
	if err := json.Unmarshal([]byte(pendingOut), &pending); err != nil {
		t.Fatalf("decode pending list: %v output=%s", err, pendingOut)
	}
	if len(pending.Operations) != 2 {
		t.Fatalf("pending list length = %d, want 2: %s", len(pending.Operations), pendingOut)
	}

	applyOut, err := executeRoot(t, "core", "ops", "reconcile", "--apply", "--json", "--config", configPath)
	if err != nil {
		t.Fatalf("core ops reconcile --apply: %v", err)
	}
	var appliedReport opsReconcileOutput
	if err := json.Unmarshal([]byte(applyOut), &appliedReport); err != nil {
		t.Fatalf("decode apply report: %v output=%s", err, applyOut)
	}
	if appliedReport.Applied != 1 || appliedReport.Unresolved != 1 {
		t.Fatalf("apply report = %+v, want applied=1 unresolved=1", appliedReport)
	}
	if state := readOperationStateFixture(t, workDir, applied.OperationID); state != "completed" {
		t.Fatalf("applied record state = %q, want completed", state)
	}
	if state := readOperationStateFixture(t, workDir, unobservable.OperationID); state != "reconciliation_required" {
		t.Fatalf("unobservable record state = %q, want reconciliation_required", state)
	}

	forgetOut, err := executeRoot(t, "core", "ops", "reconcile", "--apply", "--forget", unobservable.OperationID, "--reason", "operator accepted the risk", "--json", "--config", configPath)
	if err != nil {
		t.Fatalf("core ops reconcile --forget: %v", err)
	}
	var forgetReport opsReconcileOutput
	if err := json.Unmarshal([]byte(forgetOut), &forgetReport); err != nil {
		t.Fatalf("decode forget report: %v output=%s", err, forgetOut)
	}
	if forgetReport.Forgotten != 1 || forgetReport.Unresolved != 0 {
		t.Fatalf("forget report = %+v, want forgotten=1 unresolved=0", forgetReport)
	}
	if state := readOperationStateFixture(t, workDir, unobservable.OperationID); state != "abandoned" {
		t.Fatalf("forgotten record state = %q, want abandoned", state)
	}
	showOut, err := executeRoot(t, "core", "ops", "show", unobservable.OperationID, "--json", "--config", configPath)
	if err != nil {
		t.Fatalf("core ops show forgotten record: %v", err)
	}
	if !strings.Contains(showOut, `"state": "abandoned"`) {
		t.Fatalf("ops show does not report abandoned state: %s", showOut)
	}
	if _, err := executeRoot(t, "core", "ops", "reconcile", "--forget", unobservable.OperationID, "--config", configPath); err == nil {
		t.Fatal("--forget without --apply unexpectedly succeeded")
	}
	nothingOut, err := executeRoot(t, "core", "ops", "reconcile", "--config", configPath)
	if err != nil {
		t.Fatalf("core ops reconcile with nothing pending: %v", err)
	}
	if !strings.Contains(nothingOut, "nothing to reconcile") {
		t.Fatalf("empty reconcile output = %q, want nothing to reconcile", nothingOut)
	}

	statusOut, err = executeRoot(t, "core", "status", "--json", "--config", configPath)
	if err != nil {
		t.Fatalf("core status after reconcile: %v", err)
	}
	if !strings.Contains(statusOut, `"operations_pending": 0`) {
		t.Fatalf("core status pending count is not 0 after reconcile: %s", statusOut)
	}
}
