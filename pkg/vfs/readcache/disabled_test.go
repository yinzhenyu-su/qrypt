package readcache

import (
	"os"
	"testing"
)

// TestReadCacheDisabledStoreShortCircuits: a store constructed with
// max_size <= 0 must never write chunks, never report hits, and must be
// safe to flush/clear/close (the write queue and index are absent).
func TestReadCacheDisabledStoreShortCircuits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, err := NewStore(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if store.enabled() {
		t.Fatal("max_size=0 store reported enabled")
	}

	store.PutChunkAsync("fid", 64, 0, []byte("data"), testAccess)
	if err := store.PutChunk("fid", 64, 0, []byte("data"), testAccess); err != nil {
		t.Fatalf("PutChunk on disabled store: %v", err)
	}
	if err := store.PutLocalFile("fid", 64, t.TempDir()); err != nil {
		t.Fatalf("PutLocalFile on disabled store: %v", err)
	}
	if ok, err := store.HasChunk("fid", 0); err != nil || ok {
		t.Fatalf("HasChunk on disabled store = %v,%v want miss", ok, err)
	}
	if data, ok, err := store.GetChunk("fid", 0, testAccess); err != nil || ok || data != nil {
		t.Fatalf("GetChunk on disabled store = %v,%v want miss", ok, err)
	}
	if _, _, ok, err := store.GetChunkWithRange("fid", 0, 0, 4, testAccess); err != nil || ok {
		t.Fatalf("GetChunkWithRange on disabled store = %v,%v want miss", ok, err)
	}
	if err := store.FlushReadCache(); err != nil {
		t.Fatalf("FlushReadCache on disabled store: %v", err)
	}
	if err := store.ClearReadCache(); err != nil {
		t.Fatalf("ClearReadCache on disabled store: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close on disabled store: %v", err)
	}

	// No chunk data may land on disk.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Errorf("disabled read cache left file on disk: %s", entry.Name())
	}
}

// TestReadCacheDisabledClearReclaimsPreviousBatches: switching max_size to 0
// keeps batches written by the previously enabled cache (re-enabling the cache
// can still hit them), but an explicit ClearReadCache must reclaim them even
// though the disabled store loaded no index.
func TestReadCacheDisabledClearReclaimsPreviousBatches(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	enabled, err := NewStore(dir, 10<<20)
	if err != nil {
		t.Fatal(err)
	}
	storeFakeChunk(t, enabled, "fid", 0, []byte("cached-data"))
	if err := enabled.FlushReadCache(); err != nil {
		t.Fatalf("flush enabled store: %v", err)
	}
	if err := enabled.Close(); err != nil {
		t.Fatalf("close enabled store: %v", err)
	}
	before, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) == 0 {
		t.Fatal("enabled cache wrote no files; fixture cannot exercise reclaim")
	}

	disabled, err := NewStore(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if disabled.enabled() {
		t.Fatal("max_size=0 store reported enabled")
	}
	// Opening a disabled store must not silently delete warm cache files.
	kept, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != len(before) {
		t.Fatalf("opening disabled store changed cache files: before=%d after=%d", len(before), len(kept))
	}

	if err := disabled.ClearReadCache(); err != nil {
		t.Fatalf("ClearReadCache on disabled store: %v", err)
	}
	after, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read cache dir after clear: %v", err)
	}
	for _, entry := range after {
		t.Errorf("ClearReadCache on disabled store left file on disk: %s", entry.Name())
	}
	if err := disabled.Close(); err != nil {
		t.Fatalf("close disabled store: %v", err)
	}
}

func storeFakeChunk(t *testing.T, store *Store, fid string, index int64, data []byte) {
	t.Helper()
	if err := store.PutChunk(fid, int64(len(data)), index, data, testAccess); err != nil {
		t.Fatalf("PutChunk(%s, %d): %v", fid, index, err)
	}
}
