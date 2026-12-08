package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPrintSummaryRendersLatestRun covers both the dry-run and the executed
// summary shapes, including the entries filtered out of a dry run.
func TestPrintSummaryRendersLatestRun(t *testing.T) {
	var dry bytes.Buffer
	PrintSummary(&dry, Result{
		DryRun:      true,
		Source:      "local:/src",
		Destination: "vfs:loc:/dst",
		Summary:     Summary{Adds: 1, Skip: 1},
		Entries: []PlanEntry{
			{Action: ActionSkip, Path: "skipped.txt"},
			{Action: ActionAdd, Path: "added.txt", Bytes: 12, Reason: "new"},
		},
	})
	text := dry.String()
	if !strings.Contains(text, "would sync local:/src -> vfs:loc:/dst") {
		t.Fatalf("dry-run summary = %q", text)
	}
	if !strings.Contains(text, "[add] added.txt new (12 bytes)") {
		t.Fatalf("missing add entry: %q", text)
	}
	if strings.Contains(text, "skipped.txt") {
		t.Fatalf("dry run should not list skipped entries: %q", text)
	}

	var run bytes.Buffer
	PrintSummary(&run, Result{
		Source:      "local:/src",
		Destination: "vfs:loc:/dst",
		Summary:     Summary{Update: 1, Bytes: 7},
		Entries:     []PlanEntry{{Action: ActionUpdate, Path: "updated.txt", Bytes: 7}},
	})
	if got := run.String(); !strings.Contains(got, "synced local:/src -> vfs:loc:/dst") {
		t.Fatalf("executed summary = %q", got)
	}
	if !strings.Contains(run.String(), "bytes: 7") {
		t.Fatalf("executed summary should report bytes: %q", run.String())
	}
}

// TestSummaryAddFoldsEveryAction covers the summary counters used by resume
// and by the final report.
func TestSummaryAddFoldsEveryAction(t *testing.T) {
	var s Summary
	for _, entry := range []PlanEntry{
		{Action: ActionAdd, Bytes: 10},
		{Action: ActionUpdate, Bytes: 5},
		{Action: ActionDelete},
		{Action: ActionSkip},
		{Action: ActionConflict},
		{Action: Action("unknown")},
	} {
		s.Add(entry)
	}
	if s.Adds != 1 || s.Update != 1 || s.Delete != 1 || s.Skip != 1 || s.Conflict != 1 {
		t.Fatalf("summary counters = %+v", s)
	}
	if s.Bytes != 15 {
		t.Fatalf("summary bytes = %d, want 15", s.Bytes)
	}
}

// TestSessionKeyPathAndHasSession: the explicit work directory and the
// resume probe must agree with where newSession actually stores state.
func TestSessionKeyPathAndHasSession(t *testing.T) {
	useTestQryptHome(t)
	workDir := filepath.Join(t.TempDir(), "work")
	source := Target{Kind: TargetLocal, LocalPath: "/tmp/src"}
	destination := Target{Kind: TargetVFS, MountName: "loc", VFSPath: "/dst"}

	path := SessionKeyPath(workDir, source, destination)
	if want := filepath.Join(workDir, "sync", SessionKey(source, destination)); path != want {
		t.Fatalf("SessionKeyPath = %q, want %q", path, want)
	}
	if HasSession(workDir, source, destination) {
		t.Fatal("HasSession must be false before the session is created")
	}

	session, err := newSession(filepath.Join(workDir, "sync"), source, destination, SessionFlags{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !HasSession(workDir, source, destination) {
		session.Close()
		t.Fatal("HasSession must be true after the session is created")
	}
	session.Close()
}

// TestLoadSessionRejectsCorruptAndMismatchedPlans covers the resume guards
// that keep a session from being applied to the wrong pair.
func TestLoadSessionRejectsCorruptAndMismatchedPlans(t *testing.T) {
	useTestQryptHome(t)
	workDir := filepath.Join(t.TempDir(), "work")
	source := Target{Kind: TargetLocal, LocalPath: "/tmp/src"}
	destination := Target{Kind: TargetVFS, MountName: "loc", VFSPath: "/dst"}

	dir := filepath.Join(workDir, SessionKey(source, destination))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.jsonl"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(dir, "plan.json")
	if err := os.WriteFile(planPath, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadSession(workDir, source, destination); err == nil || !strings.Contains(err.Error(), "parse sync plan") {
		t.Fatalf("loadSession on a corrupt plan error = %v", err)
	}

	other := Target{Kind: TargetLocal, LocalPath: "/tmp/other"}
	plan, err := json.Marshal(SessionPlan{Version: 1, Source: TargetDescriptor(other), Destination: TargetDescriptor(destination)})
	if err != nil {
		t.Fatal(err)
	}
	corrupt := string(plan)
	if err := os.WriteFile(planPath, []byte(corrupt), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadSession(workDir, source, destination); err == nil || !strings.Contains(err.Error(), "belongs to") {
		t.Fatalf("loadSession on a mismatched plan error = %v", err)
	}
}

// TestSnapshotFileCount: directories are not files.
func TestSnapshotFileCount(t *testing.T) {
	snap := Snapshot{
		"a.txt": {RelPath: "a.txt"},
		"dir":   {RelPath: "dir", IsDir: true},
		"b.txt": {RelPath: "b.txt"},
	}
	if got := snap.FileCount(); got != 2 {
		t.Fatalf("FileCount = %d, want 2", got)
	}
}

// TestResumeWithoutSession: resuming a pair that never ran reports ErrNoSession
// before touching either filesystem.
func TestResumeWithoutSession(t *testing.T) {
	workDir := filepath.Join(t.TempDir(), "work")
	req := Request{
		WorkDir:     workDir,
		Source:      Target{Kind: TargetLocal, LocalPath: "/tmp/none", Raw: "/tmp/none"},
		Destination: Target{Kind: TargetVFS, MountName: "loc", VFSPath: "/dst", Raw: "loc:/dst"},
	}
	if _, err := resume(context.Background(), nil, nil, req); !errors.Is(err, ErrNoSession) {
		t.Fatalf("resume error = %v, want ErrNoSession", err)
	}
}
