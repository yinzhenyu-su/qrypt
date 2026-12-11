package read

import (
	"bytes"
	"testing"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/drive"
)

// newExactStagedReader builds a mount-style reader with the cache-disabled
// exact-range seek path enabled, like a mount configured with read_cache
// max_size = 0.
func newExactStagedReader(t *testing.T, size int) *stagedReader {
	t.Helper()
	host := &stagedHost{
		entry:    drive.Entry{ID: "0/file.bin", Name: "file.bin", Size: int64(size), ModTime: time.Unix(1700000000, 0)},
		data:     stagedContent(size),
		cacheKey: "cache",
		changed:  make(chan struct{}, 1),
	}
	state := NewState(nil)
	reader := newTestReader(testReaderDeps{Host: host, State: state, Profile: drive.DefaultReadPolicy(), ExactSeekReads: true})
	t.Cleanup(func() { _ = state.Close() })
	return &stagedReader{reader: reader, state: state, host: host}
}

// Without a durable read cache, a seek must fetch exactly the requested
// bytes instead of paying a chunk-aligned window it can never reuse.
func TestDirectRangeSeekFetchesExactRange(t *testing.T) {
	r := newExactStagedReader(t, 8<<20)
	offset := int64(ChunkSize) + 1000
	got := r.read(t, sessionContext(1, 1), offset, 64<<10)
	if !bytes.Equal(got, r.host.data[offset:offset+64<<10]) {
		t.Fatal("seek returned wrong bytes")
	}
	calls := r.host.recorded()
	if len(calls) != 1 {
		t.Fatalf("ranges = %d (%+v), want exactly one exact-range read", len(calls), calls)
	}
	if calls[0].Offset != offset || calls[0].Size != 64<<10 {
		t.Fatalf("range = offset %d size %d, want exact offset %d size %d", calls[0].Offset, calls[0].Size, offset, 64<<10)
	}
}

// A read that starts near EOF must clamp the exact range to the file size.
func TestDirectRangeSeekClampsTailRequest(t *testing.T) {
	size := 4 << 20
	r := newExactStagedReader(t, size)
	offset := int64(size) - 1000
	got := r.read(t, sessionContext(1, 1), offset, 64<<10)
	if !bytes.Equal(got, r.host.data[offset:size]) {
		t.Fatal("tail seek returned wrong bytes")
	}
	calls := r.host.recorded()
	if len(calls) != 1 || calls[0].Size != 1000 {
		t.Fatalf("ranges = %+v, want one 1000-byte exact range", calls)
	}
}

// A kernel splits one seek into page-sized adjacent requests. The follow-ups
// must stay exact for a bounded chain instead of paying a chunk window each.
func TestDirectRangeFollowUpsStayExact(t *testing.T) {
	r := newExactStagedReader(t, 8<<20)
	offset := int64(ChunkSize) + 1000
	r.read(t, sessionContext(1, 1), offset, 64<<10)
	r.read(t, sessionContext(1, 2), offset+64<<10, 64<<10)
	calls := r.host.recorded()
	if len(calls) != 2 {
		t.Fatalf("ranges = %d (%+v), want the seek and its follow-up", len(calls), calls)
	}
	if calls[1].Offset != offset+64<<10 || calls[1].Size != 64<<10 {
		t.Fatalf("follow-up range = %+v, want exact contiguous range", calls[1])
	}
}

// The chain is bounded: a longer sequential run returns to the window path so
// prefetch can take over.
func TestDirectRangeReturnsToWindowPathAfterChain(t *testing.T) {
	r := newExactStagedReader(t, 8<<20)
	offset := int64(ChunkSize) + 1000
	r.read(t, sessionContext(1, 1), offset, 64<<10)
	for i := uint64(2); i <= maxDirectFollowUps+2; i++ {
		r.read(t, sessionContext(1, i), offset+int64(i-1)*64<<10, 64<<10)
	}
	calls := r.host.recorded()
	var windowed int
	for _, call := range calls {
		if call.Size > 64<<10 {
			windowed++
		}
	}
	if windowed == 0 {
		t.Fatalf("ranges = %+v, want the chain to return to a window read", calls)
	}
}

// The exact-range path is opt-in: without it the seek keeps the merged
// aligned window (covered by TestStageSmallSeekMergesCrossChunkWindow).
func TestDirectRangeRequiresOptIn(t *testing.T) {
	r := newStagedReader(t, 8<<20)
	offset := int64(ChunkSize) + 1000
	r.read(t, sessionContext(1, 1), offset, 64<<10)
	calls := r.host.recorded()
	if len(calls) != 1 || calls[0].Offset != ChunkSize || calls[0].Size != 2*ChunkSize {
		t.Fatalf("ranges = %+v, want the aligned merged window when the path is off", calls)
	}
}

// The kernel splits a small probe into two adjacent page-sized reads. The
// first fetch keeps one extra page, so the follow-up costs no second request.
func TestDirectRangeBuffersAdjacentPage(t *testing.T) {
	r := newExactStagedReader(t, 8<<20)
	offset := int64(ChunkSize) + 1000
	first := r.read(t, sessionContext(1, 1), offset, 16<<10)
	second := r.read(t, sessionContext(1, 2), offset+16<<10, 16<<10)
	if !bytes.Equal(first, r.host.data[offset:offset+16<<10]) {
		t.Fatal("first page returned wrong bytes")
	}
	if !bytes.Equal(second, r.host.data[offset+16<<10:offset+32<<10]) {
		t.Fatal("buffered follow-up returned wrong bytes")
	}
	calls := r.host.recorded()
	if len(calls) != 1 {
		t.Fatalf("ranges = %d (%+v), want one fetch covering both pages", len(calls), calls)
	}
	if calls[0].Offset != offset || calls[0].Size != 32<<10 {
		t.Fatalf("range = offset %d size %d, want offset %d size %d", calls[0].Offset, calls[0].Size, offset, 32<<10)
	}
}
