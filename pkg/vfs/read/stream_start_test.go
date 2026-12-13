package read

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"

	"github.com/yinzhenyu/qrypt/pkg/drive"
	"github.com/yinzhenyu/qrypt/pkg/vfs/vfstypes"
)

// sizeCaptureHost records the size of every driver read so a test can tell a
// bounded first window from the full policy window that follows it.
type sizeCaptureHost struct {
	entry drive.Entry
	data  []byte
	mu    sync.Mutex
	sizes []int64
}

func (h *sizeCaptureHost) Resolve(context.Context, string) (drive.Entry, error) {
	return h.entry, nil
}

func (*sizeCaptureHost) PendingUpload(string) (vfstypes.PendingUpload, bool, error) {
	return vfstypes.PendingUpload{}, false, nil
}

func (*sizeCaptureHost) ReadCacheKey(drive.Entry) string { return "" }

func (h *sizeCaptureHost) DriverRead(_ context.Context, _ drive.Entry, offset, size int64) (io.ReadCloser, error) {
	h.mu.Lock()
	h.sizes = append(h.sizes, size)
	h.mu.Unlock()
	end := min(offset+size, int64(len(h.data)))
	if offset > end {
		offset = end
	}
	return io.NopCloser(bytes.NewReader(h.data[offset:end])), nil
}

func (h *sizeCaptureHost) readSizes() []int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]int64(nil), h.sizes...)
}

func TestReadStreamFirstWindowIsOneChunk(t *testing.T) {
	data := make([]byte, 4*int(ChunkSize)+777)
	for i := range data {
		data[i] = byte(i % 251)
	}
	host := &sizeCaptureHost{
		entry: drive.Entry{ID: "id", Size: int64(len(data))},
		data:  data,
	}
	reader := newTestReader(testReaderDeps{Host: host, State: NewState(nil)})
	ctx := WithReadIntent(context.Background(), ReadIntentBulk)
	rc, err := reader.ReadStream(ctx, "/file.mkv")
	if err != nil {
		t.Fatalf("ReadStream: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("stream content mismatch: got %d bytes, want %d", len(got), len(data))
	}
	sizes := host.readSizes()
	if len(sizes) == 0 {
		t.Fatal("driver was never read")
	}
	// The first read bounds time-to-first-byte: waiting for the full policy
	// window would make the first frame wait window/bandwidth.
	if sizes[0] > int64(ChunkSize) {
		t.Fatalf("first read size = %d, want <= %d", sizes[0], ChunkSize)
	}
	// Later windows must still use the plan, or throughput would collapse.
	widest := sizes[0]
	for _, size := range sizes[1:] {
		widest = max(widest, size)
	}
	if widest <= int64(ChunkSize) {
		t.Fatalf("later reads stayed bounded: sizes = %v", sizes)
	}
}
