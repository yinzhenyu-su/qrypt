package core

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/yinzhenyu/qrypt/pkg/vfs"
)

// streamFakeFS embeds a nil BuiltFileSystem so it only has to implement the
// methods the streaming read path actually reaches.
type streamFakeFS struct {
	BuiltFileSystem
	readCalls      int
	streamCalls    int
	streamAtCalls  int
	rawCalls       int
	streamIntent   vfs.ReadIntent
	streamAtIntent vfs.ReadIntent
	capabilities   []vfs.Capability
	streamErr      error
}

func (f *streamFakeFS) Read(context.Context, string, int64, int64) (io.ReadCloser, error) {
	f.readCalls++
	return io.NopCloser(strings.NewReader("buffered")), nil
}

func (f *streamFakeFS) ReadStream(ctx context.Context, _ string) (io.ReadCloser, error) {
	f.streamCalls++
	f.streamIntent = vfs.ReadIntentFromContext(ctx)
	if f.streamErr != nil {
		return nil, f.streamErr
	}
	return io.NopCloser(strings.NewReader("streamed")), nil
}

func (f *streamFakeFS) ReadStreamAt(ctx context.Context, _ string, _ int64) (io.ReadCloser, error) {
	f.streamAtCalls++
	f.streamAtIntent = vfs.ReadIntentFromContext(ctx)
	if f.streamErr != nil {
		return nil, f.streamErr
	}
	return io.NopCloser(strings.NewReader("streamed-at")), nil
}

func (f *streamFakeFS) ReadRaw(context.Context, string, int64, int64) (io.ReadCloser, error) {
	f.rawCalls++
	return io.NopCloser(strings.NewReader("raw")), nil
}

func (f *streamFakeFS) Capabilities() []vfs.Capability { return f.capabilities }

func newStreamTestService(fs *streamFakeFS) coreFSService {
	return coreFSService{core: &Core{fs: fs}}
}

func readAllString(t *testing.T, rc io.ReadCloser) string {
	t.Helper()
	body, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestReadStreamUsesSequentialStreamForUnboundedRead(t *testing.T) {
	fs := &streamFakeFS{capabilities: []vfs.Capability{vfs.CapabilityStreamRead}}
	svc := newStreamTestService(fs)

	rc, err := svc.ReadStream(context.Background(), "/file", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAllString(t, rc); got != "streamed" {
		t.Fatalf("body = %q, want streamed", got)
	}
	if fs.streamCalls != 1 || fs.readCalls != 0 {
		t.Fatalf("stream calls = %d, buffered calls = %d; want 1, 0", fs.streamCalls, fs.readCalls)
	}
}

func TestReadStreamUsesOffsetStream(t *testing.T) {
	fs := &streamFakeFS{capabilities: []vfs.Capability{vfs.CapabilityStreamRead}}
	svc := newStreamTestService(fs)

	rc, err := svc.ReadStream(context.Background(), "/file", 4096, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAllString(t, rc); got != "streamed-at" {
		t.Fatalf("body = %q, want streamed-at", got)
	}
	if fs.streamAtCalls != 1 || fs.readCalls != 0 {
		t.Fatalf("stream-at calls = %d, buffered calls = %d; want 1, 0", fs.streamAtCalls, fs.readCalls)
	}
}

func TestReadStreamUsesBufferedReadForSmallRange(t *testing.T) {
	fs := &streamFakeFS{capabilities: []vfs.Capability{vfs.CapabilityStreamRead}}
	svc := newStreamTestService(fs)

	rc, err := svc.ReadStream(context.Background(), "/file", 0, 1<<20, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAllString(t, rc); got != "buffered" {
		t.Fatalf("body = %q, want buffered", got)
	}
	if fs.readCalls != 1 || fs.streamCalls != 0 {
		t.Fatalf("buffered calls = %d, stream calls = %d; want 1, 0", fs.readCalls, fs.streamCalls)
	}
}

func TestReadStreamUsesStreamingForLargeBoundedRange(t *testing.T) {
	fs := &streamFakeFS{capabilities: []vfs.Capability{vfs.CapabilityStreamRead}}
	svc := newStreamTestService(fs)

	rc, err := svc.ReadStream(context.Background(), "/file", 0, streamReadThreshold, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAllString(t, rc); got != "streamed" {
		t.Fatalf("body = %q, want streamed", got)
	}
	if fs.streamCalls != 1 || fs.readCalls != 0 {
		t.Fatalf("stream calls = %d, buffered calls = %d; want 1, 0", fs.streamCalls, fs.readCalls)
	}
}

func TestReadStreamFallsBackWithoutCapability(t *testing.T) {
	fs := &streamFakeFS{}
	svc := newStreamTestService(fs)

	rc, err := svc.ReadStream(context.Background(), "/file", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAllString(t, rc); got != "buffered" {
		t.Fatalf("body = %q, want buffered", got)
	}
	if fs.readCalls != 1 {
		t.Fatalf("buffered calls = %d, want 1", fs.readCalls)
	}
}

func TestReadStreamFallsBackWhenStreamFails(t *testing.T) {
	fs := &streamFakeFS{
		capabilities: []vfs.Capability{vfs.CapabilityStreamRead},
		streamErr:    errors.New("stream unavailable"),
	}
	svc := newStreamTestService(fs)

	rc, err := svc.ReadStream(context.Background(), "/file", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAllString(t, rc); got != "buffered" {
		t.Fatalf("body = %q, want buffered", got)
	}
	if fs.readCalls != 1 {
		t.Fatalf("buffered calls = %d, want 1", fs.readCalls)
	}
}

func TestReadStreamRawUsesReadRaw(t *testing.T) {
	fs := &streamFakeFS{capabilities: []vfs.Capability{vfs.CapabilityStreamRead}}
	svc := newStreamTestService(fs)

	rc, err := svc.ReadStream(context.Background(), "/file", 0, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAllString(t, rc); got != "raw" {
		t.Fatalf("body = %q, want raw", got)
	}
	if fs.rawCalls != 1 {
		t.Fatalf("raw calls = %d, want 1", fs.rawCalls)
	}
}

func TestReadStreamUsesBulkIntentForDownload(t *testing.T) {
	fs := &streamFakeFS{capabilities: []vfs.Capability{vfs.CapabilityStreamRead}}
	svc := newStreamTestService(fs)

	rc, err := svc.ReadStream(context.Background(), "/file", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = readAllString(t, rc)
	if fs.streamIntent != vfs.ReadIntentBulk {
		t.Fatalf("stream intent = %v, want bulk", fs.streamIntent)
	}
}

func TestReadStreamAtUsesBulkIntentForRangeDownload(t *testing.T) {
	fs := &streamFakeFS{capabilities: []vfs.Capability{vfs.CapabilityStreamRead}}
	svc := newStreamTestService(fs)

	rc, err := svc.ReadStream(context.Background(), "/file", 4096, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = readAllString(t, rc)
	if fs.streamAtIntent != vfs.ReadIntentBulk {
		t.Fatalf("stream-at intent = %v, want bulk", fs.streamAtIntent)
	}
}
