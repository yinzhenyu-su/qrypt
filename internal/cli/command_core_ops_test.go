package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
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
