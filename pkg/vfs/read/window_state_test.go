package read

import "testing"

func TestWindowShapeStatsCountsIntentWindows(t *testing.T) {
	state := &State{windows: newWindowState()}
	state.beginWindowLoad("a", &windowLoad{fid: "a", start: 0, end: 3, intent: ReadIntentInteractive, done: make(chan struct{})})
	state.beginWindowLoad("b", &windowLoad{fid: "b", start: 4, end: 5, intent: ReadIntentBulk, done: make(chan struct{})})
	state.beginWindowLoad("c", &windowLoad{fid: "c", start: 6, end: 6, intent: ReadIntentUnspecified, done: make(chan struct{})})

	interactiveLoads, interactiveChunks, bulkLoads, bulkChunks := state.WindowShapeStats()
	if interactiveLoads != 2 || interactiveChunks != 5 {
		t.Fatalf("interactive counters = %d loads / %d chunks, want 2/5", interactiveLoads, interactiveChunks)
	}
	if bulkLoads != 1 || bulkChunks != 2 {
		t.Fatalf("bulk counters = %d loads / %d chunks, want 1/2", bulkLoads, bulkChunks)
	}
}

// A per-chunk load whose range another in-flight window wholly covers must
// join that window instead of registering a second load for the same bytes.
func TestBeginWindowLoadJoinsCoveringWindow(t *testing.T) {
	state := &State{windows: newWindowState()}
	merged := &windowLoad{fid: "cache", start: 1, end: 2, streams: 2, progressive: true, intent: ReadIntentInteractive, done: make(chan struct{})}
	if got, joined := state.beginWindowLoad("merged", merged); joined || got != merged {
		t.Fatalf("first load: got %p joined=%v, want it registered", got, joined)
	}

	perChunk := &windowLoad{fid: "cache", start: 2, end: 2, streams: 1, progressive: true, intent: ReadIntentInteractive, done: make(chan struct{})}
	got, joined := state.beginWindowLoad("per-chunk", perChunk)
	if !joined || got != merged {
		t.Fatalf("covering load: got %p joined=%v, want the merged window %p", got, joined, merged)
	}
	if _, registered := state.windows.loads["per-chunk"]; registered {
		t.Fatal("duplicate load registered on top of a covering window")
	}

	// A disjoint range still registers its own load.
	other := &windowLoad{fid: "cache", start: 9, end: 9, progressive: true, intent: ReadIntentInteractive, done: make(chan struct{})}
	if got, joined := state.beginWindowLoad("other", other); joined || got != other {
		t.Fatalf("disjoint load: got %p joined=%v, want it registered", got, joined)
	}
}
