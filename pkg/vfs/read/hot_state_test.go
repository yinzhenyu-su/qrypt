package read

import "testing"

// The hot chunk cache is the largest in-memory read buffer a mount keeps per
// VFS instance. Keep its budget small enough that sustained or random reads
// do not grow resident memory with the amount of data read.
func TestHotChunkBudgetStaysSmall(t *testing.T) {
	if budget := int64(HotChunkLimit) * ChunkSize; budget > 16<<20 {
		t.Fatalf("hot chunk budget = %d bytes, want <= 16 MiB", budget)
	}
}

func TestHotChunkCacheEvictsBeyondLimit(t *testing.T) {
	state := NewState(nil)
	total := int64(HotChunkLimit) + 8
	for i := int64(0); i < total; i++ {
		state.putHotChunk("file", i, []byte("chunk"))
	}

	state.fastPath.hot.mu.Lock()
	size := len(state.fastPath.hot.chunks)
	state.fastPath.hot.mu.Unlock()
	if size != HotChunkLimit {
		t.Fatalf("hot chunks = %d, want %d", size, HotChunkLimit)
	}
	if _, ok := state.hotChunk("file", 0); ok {
		t.Fatal("oldest hot chunk should be evicted")
	}
	if _, ok := state.hotChunk("file", total-1); !ok {
		t.Fatal("newest hot chunk should be retained")
	}
}
