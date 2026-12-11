package read

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/drive"
)

// A streamed file whose length is not a whole number of windows ends with a
// refill shorter than the window it asked for. The reader must return exactly
// the file bytes and treat that short read as the end of the stream.
func TestStreamTailRefillReturnsExactBytes(t *testing.T) {
	const size = 3*ChunkSize + 777
	host := &stagedHost{
		entry:    drive.Entry{ID: "0/tail.bin", Name: "tail.bin", Size: size, ModTime: time.Unix(1700000000, 0)},
		data:     stagedContent(size),
		cacheKey: "tail-cache",
		changed:  make(chan struct{}, 1),
	}
	state := NewState(nil)
	t.Cleanup(func() { _ = state.Close() })
	reader := newTestReader(testReaderDeps{Host: host, State: state, Profile: drive.DefaultReadPolicy()})

	rc, err := reader.ReadStream(WithReadIntent(context.Background(), ReadIntentInteractive), "/tail.bin")
	if err != nil {
		t.Fatalf("ReadStream: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if !bytes.Equal(got, host.data) {
		t.Fatalf("streamed %d bytes, want %d matching the staged content", len(got), size)
	}
}
