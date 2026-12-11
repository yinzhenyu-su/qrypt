package read

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/drive"
)

func TestBulkReadSkipsDurableCache(t *testing.T) {
	cache := &recordingCache{}
	host := &planCaptureHost{
		entry:    drive.Entry{ID: "id", Size: 1, ModTime: time.Now()},
		data:     []byte("x"),
		cacheKey: "cache",
	}
	reader := newTestReader(testReaderDeps{Host: host, State: NewState(cache)})

	rc, err := reader.Read(WithReadIntent(context.Background(), ReadIntentBulk), "/file", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(rc); err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if cache.putCount() != 0 {
		t.Fatalf("durable cache puts = %d, want 0", cache.putCount())
	}
	if _, ok := reader.hotChunk("cache", 0); !ok {
		t.Fatal("hot chunk was not retained for the current read")
	}
}

func TestInteractiveReadWritesDurableCache(t *testing.T) {
	cache := &recordingCache{}
	host := &planCaptureHost{
		entry:    drive.Entry{ID: "id", Size: 1, ModTime: time.Now()},
		data:     []byte("x"),
		cacheKey: "cache",
	}
	reader := newTestReader(testReaderDeps{Host: host, State: NewState(cache)})

	rc, err := reader.Read(WithReadIntent(context.Background(), ReadIntentInteractive), "/file", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(rc); err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if cache.putCount() == 0 {
		t.Fatal("interactive read did not write the durable cache")
	}
}

func TestReadStreamBulkSkipsDurableCache(t *testing.T) {
	cache := &recordingCache{}
	host := &planCaptureHost{
		entry:    drive.Entry{ID: "id", Size: 1, ModTime: time.Now()},
		data:     []byte("x"),
		cacheKey: "cache",
	}
	reader := newTestReader(testReaderDeps{Host: host, State: NewState(cache)})

	rc, err := reader.ReadStream(WithReadIntent(context.Background(), ReadIntentBulk), "/file")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rc.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if cache.putCount() != 0 {
		t.Fatalf("durable cache puts = %d, want 0", cache.putCount())
	}
}

func TestReadStreamInteractiveWritesDurableCache(t *testing.T) {
	cache := &recordingCache{}
	host := &planCaptureHost{
		entry:    drive.Entry{ID: "id", Size: 1, ModTime: time.Now()},
		data:     []byte("x"),
		cacheKey: "cache",
	}
	reader := newTestReader(testReaderDeps{Host: host, State: NewState(cache)})

	rc, err := reader.ReadStream(WithReadIntent(context.Background(), ReadIntentInteractive), "/file")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rc.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if cache.putCount() == 0 {
		t.Fatal("interactive stream did not write the durable cache")
	}
}

func TestStoreChunkHonorsCacheWritePlan(t *testing.T) {
	cache := &recordingCache{}
	reader := newTestReader(testReaderDeps{Host: stubHost{}, State: NewState(cache)})
	backend := reader.newBackend()

	ctx := WithReadPlan(context.Background(), ReadPlan{Intent: ReadIntentBulk})
	backend.StoreChunk(ctx, "cache-key", drive.Entry{ID: "id"}, 0, []byte("chunk"))
	if cache.putCount() != 0 {
		t.Fatalf("durable cache puts = %d, want 0", cache.putCount())
	}
	if _, ok := reader.hotChunk("cache-key", 0); !ok {
		t.Fatal("hot chunk missing after a no-durable write")
	}

	backend.StoreChunk(context.Background(), "cache-key", drive.Entry{ID: "id"}, 1, []byte("chunk"))
	if cache.putCount() != 1 {
		t.Fatalf("durable cache puts = %d, want 1", cache.putCount())
	}
}

func TestReadStreamDoesNotRetainHotChunksWhenDurableCacheCoversIt(t *testing.T) {
	cache := &recordingCache{}
	host := &planCaptureHost{
		entry:    drive.Entry{ID: "id", Size: 1, ModTime: time.Now()},
		data:     []byte("x"),
		cacheKey: "cache",
	}
	reader := newTestReader(testReaderDeps{Host: host, State: NewState(cache)})

	rc, err := reader.ReadStream(WithReadIntent(context.Background(), ReadIntentInteractive), "/file")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rc.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if cache.putCount() == 0 {
		t.Fatal("stream did not write the durable cache")
	}
	if _, ok := reader.hotChunk("cache", 0); ok {
		t.Fatal("stream retained a hot chunk the durable cache already covers")
	}
}

func TestReadStreamKeepsHotChunksWithoutDurableCache(t *testing.T) {
	host := &planCaptureHost{
		entry:    drive.Entry{ID: "id", Size: 1, ModTime: time.Now()},
		data:     []byte("x"),
		cacheKey: "cache",
	}
	reader := newTestReader(testReaderDeps{Host: host, State: NewState(nil)})

	rc, err := reader.ReadStream(context.Background(), "/file")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rc.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := reader.hotChunk("cache", 0); !ok {
		t.Fatal("stream without a durable cache dropped the only reusable chunk copy")
	}
}

func TestReadStreamAtStartsAtOffset(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), ChunkSize/8)
	offset := int64(ChunkSize/2 + 7)
	host := &planCaptureHost{
		entry:    drive.Entry{ID: "id", Size: int64(len(data)), ModTime: time.Now()},
		data:     data,
		cacheKey: "cache",
	}
	reader := newTestReader(testReaderDeps{Host: host, State: NewState(nil)})

	rc, err := reader.ReadStreamAt(WithReadIntent(context.Background(), ReadIntentBulk), "/file", offset)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data[offset:]) {
		t.Fatalf("ReadStreamAt body mismatch: got %d bytes, want %d", len(got), int64(len(data))-offset)
	}
}

func TestReadStreamAtRejectsNegativeOffset(t *testing.T) {
	reader := newTestReader(testReaderDeps{Host: &planCaptureHost{}, State: NewState(nil)})
	if _, err := reader.ReadStreamAt(context.Background(), "/file", -1); err == nil {
		t.Fatal("ReadStreamAt accepted a negative offset")
	}
}
