package crypt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/drive"
)

type recordingRawDriver struct {
	drive.UnsupportedOperations
	data            []byte
	reads           []rawRead
	entries         []drive.Entry
	RemoteHashAlg   drive.HashAlgorithm
	RemoteHashValue string
}

type rawRead struct {
	offset int64
	size   int64
}

func (d *recordingRawDriver) Init(context.Context) error { return nil }
func (d *recordingRawDriver) Drop(context.Context) error { return nil }
func (d *recordingRawDriver) List(context.Context, string) ([]drive.Entry, error) {
	return append([]drive.Entry(nil), d.entries...), nil
}

func (d *recordingRawDriver) Read(_ context.Context, _ drive.Entry, offset, size int64) (io.ReadCloser, error) {
	d.reads = append(d.reads, rawRead{offset: offset, size: size})
	if offset >= int64(len(d.data)) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	end := int64(len(d.data))
	if size > 0 && offset+size < end {
		end = offset + size
	}
	return io.NopCloser(bytes.NewReader(d.data[offset:end])), nil
}

func (d *recordingRawDriver) Space(context.Context) (drive.Space, error) {
	return drive.Space{}, drive.ErrSpaceUnsupported
}

// RemoteHash implements drive.RemoteHasher when RemoteHashValue is non-empty.
func (d *recordingRawDriver) RemoteHash(context.Context, drive.Entry) (drive.HashAlgorithm, string, error) {
	if d.RemoteHashValue == "" {
		return "", "", drive.ErrUnsupported
	}
	return d.RemoteHashAlg, d.RemoteHashValue, nil
}

func (d *recordingRawDriver) DebugSnapshot(context.Context) (drive.DebugSnapshot, error) {
	return drive.DebugSnapshot{Driver: "raw", Health: "ok"}, nil
}
func (d *recordingRawDriver) Capabilities() []drive.Capability { return nil }
func (d *recordingRawDriver) Metrics(context.Context, time.Time) ([]drive.MetricEvent, error) {
	return nil, nil
}

type writableRawDriver struct {
	recordingRawDriver
}

func (d *writableRawDriver) Mkdir(context.Context, string, string) (drive.Entry, error) {
	return drive.Entry{}, nil
}
func (d *writableRawDriver) Move(context.Context, drive.Entry, string) (drive.Entry, error) {
	return drive.Entry{}, nil
}
func (d *writableRawDriver) Rename(context.Context, drive.Entry, string) (drive.Entry, error) {
	return drive.Entry{}, nil
}
func (d *writableRawDriver) Remove(context.Context, drive.Entry) error { return nil }
func (d *writableRawDriver) Capabilities() []drive.Capability {
	return []drive.Capability{drive.CapabilityWriter}
}

type sourceWritableRawDriver struct {
	writableRawDriver
	putSourceName string
	putSourceSize int64
	putSourceData []byte
}

func (d *sourceWritableRawDriver) PutSource(ctx context.Context, req drive.UploadRequest) (drive.Entry, error) {
	parentID, name, source := req.ParentID, req.Name, req.Source
	d.putSourceName = name
	d.putSourceSize = source.Size()
	f, err := source.Open(ctx)
	if err != nil {
		return drive.Entry{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return drive.Entry{}, err
	}
	if len(data) > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, int64(len(data)-1)); err != nil {
			return drive.Entry{}, err
		}
		if last[0] != data[len(data)-1] {
			return drive.Entry{}, io.ErrUnexpectedEOF
		}
		if _, err := f.Seek(int64(FileHeaderSize), io.SeekStart); err != nil {
			return drive.Entry{}, err
		}
	}
	d.putSourceData = data
	return drive.Entry{ID: "uploaded", ParentID: parentID, Name: name, Size: source.Size()}, nil
}
func (d *sourceWritableRawDriver) Capabilities() []drive.Capability {
	return []drive.Capability{drive.CapabilitySourceUploader, drive.CapabilityWriter}
}

type resumableRawDriver struct {
	sourceWritableRawDriver
}

func (d *resumableRawDriver) Capabilities() []drive.Capability {
	return []drive.Capability{
		drive.CapabilityResumableUploader,
		drive.CapabilitySourceUploader,
		drive.CapabilityWriter,
	}
}

// offlineRawDriver implements the optional offline contract and declares every
// offline capability, so the crypt wrapper's preservation can be asserted.
type offlineRawDriver struct {
	recordingRawDriver
}

func (d *offlineRawDriver) Capabilities() []drive.Capability {
	return []drive.Capability{
		drive.CapabilityOfflineDownload,
		drive.CapabilityOfflineInspect,
		drive.CapabilityOfflineSelection,
		drive.CapabilityAcceleratedFetch,
	}
}

func (d *offlineRawDriver) OfflineSourceKinds() []drive.OfflineSourceKind {
	return []drive.OfflineSourceKind{drive.OfflineSourceMagnet}
}

func (d *offlineRawDriver) CreateOfflineDownload(context.Context, drive.OfflineDownloadRequest) (drive.OfflineDownload, error) {
	return drive.OfflineDownload{ID: "raw-task", State: drive.OfflineStateQueued}, nil
}

func (d *offlineRawDriver) GetOfflineDownload(context.Context, string) (drive.OfflineDownload, error) {
	return drive.OfflineDownload{ID: "raw-task", State: drive.OfflineStateRunning}, nil
}

func (d *offlineRawDriver) CancelOfflineDownload(context.Context, string) error { return nil }

type hashRequiringRawDriver struct {
	sourceWritableRawDriver
}

func (d *hashRequiringRawDriver) RequiredUploadHashes() []drive.HashAlgorithm {
	return []drive.HashAlgorithm{drive.HashMD5, drive.HashSHA1}
}

// windowedHashDriver streams the source in the read window sizes the real
// upload path uses, instead of io.ReadAll's growing buffer: io.Copy (the
// wrapper's hash pass) and the HTTP request body both read ~32 KiB, and a
// driver's own scan can go as low as one block.
type windowedHashDriver struct {
	hashRequiringRawDriver
	window   int
	streamed int64
}

func (d *windowedHashDriver) PutSource(ctx context.Context, req drive.UploadRequest) (drive.Entry, error) {
	f, err := req.Source.Open(ctx)
	if err != nil {
		return drive.Entry{}, err
	}
	defer f.Close()
	buf := make([]byte, d.window)
	var total int64
	for {
		n, err := f.Read(buf)
		total += int64(n)
		if err == io.EOF {
			break
		}
		if err != nil {
			return drive.Entry{}, err
		}
	}
	d.streamed = total
	return drive.Entry{ID: "uploaded", ParentID: req.ParentID, Name: req.Name, Size: req.Source.Size()}, nil
}

type bytesReadOnlyFileSource struct {
	data []byte
}

type bytesReadOnlyFile struct {
	*bytes.Reader
}

func newBytesReadOnlyFileSource(data []byte) bytesReadOnlyFileSource {
	return bytesReadOnlyFileSource{data: append([]byte(nil), data...)}
}

func (s bytesReadOnlyFileSource) Size() int64 {
	return int64(len(s.data))
}

func (s bytesReadOnlyFileSource) Open(context.Context) (drive.ReadOnlyFile, error) {
	return bytesReadOnlyFile{Reader: bytes.NewReader(s.data)}, nil
}

func (f bytesReadOnlyFile) Close() error {
	return nil
}

type countingSHA256Source struct {
	source    drive.ReadOnlyFileSource
	opens     int
	bytesRead int64
}

func newCountingSHA256Source(data []byte) *countingSHA256Source {
	return &countingSHA256Source{source: drive.NewBytesReadOnlyFileSource(data)}
}

func (s *countingSHA256Source) Size() int64 {
	return s.source.Size()
}

func (s *countingSHA256Source) Open(ctx context.Context) (drive.ReadOnlyFile, error) {
	s.opens++
	f, err := s.source.Open(ctx)
	if err != nil {
		return nil, err
	}
	return &countingReadOnlyFile{ReadOnlyFile: f, source: s}, nil
}

func (s *countingSHA256Source) Hash(algorithm drive.HashAlgorithm) ([]byte, bool) {
	return drive.SourceHash(s.source, algorithm)
}

// countingReadOnlyFile counts the plaintext bytes readers pull through the
// source, which is the layer the encrypted-block memo pays off at: the
// ciphertext handed to a backend is the same either way, only the plaintext the
// cipher had to read changes.
type countingReadOnlyFile struct {
	drive.ReadOnlyFile
	source *countingSHA256Source
}

func (f *countingReadOnlyFile) Read(p []byte) (int, error) {
	n, err := f.ReadOnlyFile.Read(p)
	f.source.bytesRead += int64(n)
	return n, err
}

func (f *countingReadOnlyFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.ReadOnlyFile.ReadAt(p, off)
	f.source.bytesRead += int64(n)
	return n, err
}

func TestDriverCapabilitiesFollowRawRuntimeCapabilities(t *testing.T) {
	t.Parallel()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	readOnly := NewDriver(&recordingRawDriver{}, cp, DriverOptions{})
	if drive.HasCapability(readOnly, drive.CapabilityWriter) {
		t.Fatal("crypt wrapper over read-only raw should not report writer capability")
	}
	if drive.HasCapability(readOnly, drive.CapabilitySourceUploader) {
		t.Fatal("crypt wrapper over read-only raw should not report source uploader capability")
	}
	if !drive.HasCapability(readOnly, drive.CapabilityRemoteNameResolver) {
		t.Fatal("crypt wrapper should report remote-name resolution")
	}
	if !drive.HasCapability(readOnly, drive.CapabilityForeignEntries) {
		t.Fatal("crypt wrapper should report foreign-entry listing")
	}

	writable := NewDriver(&writableRawDriver{}, cp, DriverOptions{})
	if !drive.HasCapability(writable, drive.CapabilityWriter) {
		t.Fatal("crypt wrapper over writable raw should report writer capability")
	}
	if drive.HasCapability(writable, drive.CapabilitySourceUploader) {
		t.Fatal("crypt wrapper over writable-only raw should not report source uploader capability")
	}
	sourceWritable := NewDriver(&sourceWritableRawDriver{}, cp, DriverOptions{})
	if !drive.HasCapability(sourceWritable, drive.CapabilitySourceUploader) {
		t.Fatal("crypt wrapper over source uploader raw should report source uploader capability")
	}
	if drive.HasCapability(sourceWritable, drive.CapabilityResumableUploader) {
		t.Fatal("crypt wrapper over source uploader raw should not report resumable uploader capability")
	}
	resumable := NewDriver(&resumableRawDriver{}, cp, DriverOptions{})
	if !drive.HasCapability(resumable, drive.CapabilityResumableUploader) {
		t.Fatal("crypt wrapper over resumable raw should report resumable uploader capability")
	}
}

// TestDriverPreservesOfflineCapabilitiesAndContract: the crypt wrapper must keep
// offline capabilities visible (so an encrypted parse destination surfaces the
// encryption error, not "unsupported"), forward the optional contract when the
// raw driver implements it, and report ErrUnsupported otherwise.
func TestDriverPreservesOfflineCapabilitiesAndContract(t *testing.T) {
	t.Parallel()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}

	plain := NewDriver(&recordingRawDriver{}, cp, DriverOptions{})
	for _, capability := range []drive.Capability{
		drive.CapabilityOfflineDownload,
		drive.CapabilityOfflineInspect,
		drive.CapabilityOfflineSelection,
		drive.CapabilityAcceleratedFetch,
	} {
		if drive.HasCapability(plain, capability) {
			t.Fatalf("crypt wrapper over non-offline raw must not report %q", capability)
		}
	}
	plainOffline, ok := any(plain).(drive.OfflineDownloader)
	if !ok {
		t.Fatal("crypt wrapper must always satisfy OfflineDownloader and report ErrUnsupported when unsupported")
	}
	if _, err := plainOffline.GetOfflineDownload(context.Background(), "t"); !errors.Is(err, drive.ErrUnsupported) {
		t.Fatalf("unsupported raw offline lookup err = %v, want ErrUnsupported", err)
	}

	wrapped := NewDriver(&offlineRawDriver{}, cp, DriverOptions{})
	for _, capability := range []drive.Capability{
		drive.CapabilityOfflineDownload,
		drive.CapabilityOfflineInspect,
		drive.CapabilityOfflineSelection,
		drive.CapabilityAcceleratedFetch,
	} {
		if !drive.HasCapability(wrapped, capability) {
			t.Fatalf("crypt wrapper must preserve %q", capability)
		}
	}
	if got := drive.OfflineSourceKinds(wrapped); len(got) != 1 || got[0] != drive.OfflineSourceMagnet {
		t.Fatalf("wrapped source kinds = %v, want [magnet]", got)
	}
	offline, ok := any(wrapped).(drive.OfflineDownloader)
	if !ok {
		t.Fatal("crypt wrapper must satisfy OfflineDownloader when the raw driver does")
	}
	got, err := offline.GetOfflineDownload(context.Background(), "raw-task")
	if err != nil {
		t.Fatalf("GetOfflineDownload: %v", err)
	}
	if got.State != drive.OfflineStateRunning {
		t.Fatalf("state = %q, want running", got.State)
	}
	if err := offline.CancelOfflineDownload(context.Background(), "raw-task"); err != nil {
		t.Fatalf("CancelOfflineDownload: %v", err)
	}
}

func TestDriverDebugSnapshotReportsContentDedup(t *testing.T) {
	t.Parallel()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	drv := NewDriver(&recordingRawDriver{}, cp, DriverOptions{ContentDedup: true})
	snapshot, err := drv.DebugSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Extra["crypt"] != true {
		t.Fatalf("crypt extra = %+v, want crypt=true", snapshot.Extra)
	}
	if snapshot.Extra["content_dedup"] != true {
		t.Fatalf("content_dedup extra = %+v, want content_dedup=true", snapshot.Extra)
	}
}

func TestDriverReadUsesEncryptedRange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	plain := make([]byte, BlockDataSize*3)
	for i := range plain {
		plain[i] = byte(i % 251)
	}
	var nonce [FileNonceSize]byte
	copy(nonce[:], []byte("range-read-test-nonce-01"))
	encrypted, err := io.ReadAll(NewEncryptingReader(bytes.NewReader(plain), cp, nonce, int64(len(plain))))
	if err != nil {
		t.Fatal(err)
	}
	raw := &recordingRawDriver{data: encrypted}
	drv := NewDriver(raw, cp, DriverOptions{})

	offset := int64(BlockDataSize + 123)
	size := int64(2000)
	rc, err := drv.Read(ctx, drive.Entry{ID: "file", Size: int64(len(plain))}, offset, size)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()

	if !bytes.Equal(got, plain[offset:offset+size]) {
		t.Fatal("range read returned wrong plaintext")
	}
	if len(raw.reads) != 2 {
		t.Fatalf("raw reads = %+v, want header read and range read", raw.reads)
	}
	if raw.reads[0] != (rawRead{offset: 0, size: int64(FileHeaderSize)}) {
		t.Fatalf("header raw read = %+v", raw.reads[0])
	}
	wantOffset := int64(FileHeaderSize + BlockSize)
	if raw.reads[1].offset != wantOffset {
		t.Fatalf("range raw offset = %d, want %d", raw.reads[1].offset, wantOffset)
	}
	if raw.reads[1].size != BlockSize {
		t.Fatalf("range raw size = %d, want %d", raw.reads[1].size, BlockSize)
	}
	budget := 1
	source, err := drive.NewReadSource(drv, &drive.ReadOverride{MaxInFlight: &budget})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	content, err := source.Fetch(bounded, drive.Entry{ID: "file", Size: int64(len(plain))}, drive.RangePlan{Offset: offset, Size: size, Streams: 1})
	if err != nil || !bytes.Equal(content, plain[offset:offset+size]) {
		t.Fatalf("encrypted source budget one: bytes=%d error=%v", len(content), err)
	}

}

func TestDriverReadPassesEncryptedSizeToRawDriver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	plain := make([]byte, BlockDataSize*3+123)
	for i := range plain {
		plain[i] = byte(i % 251)
	}
	var nonce [FileNonceSize]byte
	copy(nonce[:], []byte("encrypted-size-test-01"))
	encrypted, err := io.ReadAll(NewEncryptingReader(bytes.NewReader(plain), cp, nonce, int64(len(plain))))
	if err != nil {
		t.Fatal(err)
	}
	raw := &clampingRawDriver{recordingRawDriver: recordingRawDriver{data: encrypted}}
	drv := NewDriver(raw, cp, DriverOptions{})

	offset := int64(len(plain) - 123)
	rc, err := drv.Read(ctx, drive.Entry{ID: "file", Size: int64(len(plain))}, offset, 123)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()
	if !bytes.Equal(got, plain[offset:]) {
		t.Fatal("partial final block returned wrong plaintext")
	}
	if want := cp.EncryptedSize(int64(len(plain))); raw.seenSize != want {
		t.Fatalf("raw driver entry size = %d, want encrypted size %d", raw.seenSize, want)
	}
}

// clampingRawDriver mimics providers such as Quark that clamp a read to the
// entry size they were given. The crypt wrapper must hand it the encrypted
// size, not the plaintext size, or the final block is truncated.
type clampingRawDriver struct {
	recordingRawDriver
	seenSize int64
}

func (d *clampingRawDriver) Read(ctx context.Context, entry drive.Entry, offset, size int64) (io.ReadCloser, error) {
	d.seenSize = entry.Size
	if entry.Size > 0 {
		if offset >= entry.Size {
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		if size > entry.Size-offset {
			size = entry.Size - offset
		}
	}
	return d.recordingRawDriver.Read(ctx, entry, offset, size)
}

func TestDriverForwardsReadPolicyAndLimits(t *testing.T) {
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	p := drive.DefaultReadPolicy()
	p.Bulk.Streams = 6
	p.MaxInFlight = 8
	p.Bulk.PartBytes = 4 << 20
	p.Interactive.PrefetchWindowBytes = 8 << 20
	p.Interactive.PrefetchDepth = 2
	raw := &profiledRawDriver{profile: p, capabilities: []drive.Capability{drive.CapabilityParallelRange}, maxParallel: 2}
	d := NewDriver(raw, cp, DriverOptions{})
	if d.ReadPolicy() != p {
		t.Fatal("recommendation changed through encryption")
	}
	resolved, err := drive.ResolveReadPolicy(d, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Effective.MaxInFlight != 2 || resolved.Effective.Bulk.Streams != 2 || resolved.Effective.Interactive != p.Interactive {
		t.Fatalf("policy=%+v", resolved)
	}
}

type profiledRawDriver struct {
	recordingRawDriver
	profile      drive.ReadPolicy
	capabilities []drive.Capability
	maxParallel  int
}

func (d *profiledRawDriver) Capabilities() []drive.Capability { return d.capabilities }
func (d *profiledRawDriver) ReadPolicy() drive.ReadPolicy     { return d.profile }
func (d *profiledRawDriver) ReadLimits() drive.ReadLimits {
	return drive.ReadLimits{MaxInFlight: d.maxParallel, Parallel: true}
}

func TestDriverForeignEntriesReportsUndecryptableNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	raw := &recordingRawDriver{entries: []drive.Entry{
		{ID: "encrypted", ParentID: "root", Name: cp.EncryptSegment("secret.txt"), Size: 42},
		{ID: "plain", ParentID: "root", Name: "plain.txt", Size: 7},
	}}
	drv := NewDriver(raw, cp, DriverOptions{})

	foreign, err := drv.ForeignEntries(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if len(foreign) != 1 {
		t.Fatalf("foreign entries = %+v, want one", foreign)
	}
	if foreign[0].ID != "plain" || foreign[0].RemoteName != "plain.txt" || foreign[0].Reason != "filename_decrypt_failed" {
		t.Fatalf("unexpected foreign entry: %+v", foreign[0])
	}
}

func TestDriverListSkipsInvalidPlainFilenames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	raw := &recordingRawDriver{entries: []drive.Entry{
		{ID: "ok", ParentID: "root", Name: cp.EncryptSegment("secret.txt"), Size: 42},
		{ID: "slash", ParentID: "root", Name: cp.EncryptSegment("bad/name"), Size: 7},
		{ID: "dot", ParentID: "root", Name: cp.EncryptSegment("."), Size: 8},
		{ID: "empty", ParentID: "root", Name: cp.EncryptSegment("   "), Size: 9},
	}}
	drv := NewDriver(raw, cp, DriverOptions{})

	entries, err := drv.List(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("list entries = %+v, want only valid entry", entries)
	}
	if entries[0].ID != "ok" || entries[0].Name != "secret.txt" {
		t.Fatalf("unexpected list entry: %+v", entries[0])
	}

	foreign, err := drv.ForeignEntries(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if len(foreign) != 3 {
		t.Fatalf("foreign entries = %+v, want three invalid entries", foreign)
	}
	for _, entry := range foreign {
		if entry.Reason != "invalid_plain_filename" {
			t.Fatalf("foreign reason = %q, want invalid_plain_filename: %+v", entry.Reason, entry)
		}
	}
}

func TestEncryptedReadOnlyFileSourceMatchesEncryptingReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	plain := make([]byte, BlockDataSize*2+123)
	for i := range plain {
		plain[i] = byte(i % 251)
	}
	var nonce [FileNonceSize]byte
	copy(nonce[:], []byte("source-encrypt-nonce-01"))
	source := newEncryptedReadOnlyFileSource(newBytesReadOnlyFileSource(plain), cp, nonce, nil)
	want, err := io.ReadAll(NewEncryptingReader(bytes.NewReader(plain), cp, nonce, int64(len(plain))))
	if err != nil {
		t.Fatal(err)
	}
	if source.Size() != int64(len(want)) {
		t.Fatalf("source size = %d, want %d", source.Size(), len(want))
	}

	f, err := source.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	all, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(all, want) {
		t.Fatal("sequential encrypted source output differs from EncryptingReader")
	}
	if _, err := f.Seek(int64(FileHeaderSize+17), io.SeekStart); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 300)
	n, err := f.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf[:n], want[FileHeaderSize+17:FileHeaderSize+17+n]) {
		t.Fatal("seek/read returned wrong encrypted bytes")
	}
	readAt := make([]byte, BlockSize+100)
	off := int64(FileHeaderSize + BlockSize - 50)
	n, err = f.ReadAt(readAt, off)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readAt[:n], want[off:off+int64(n)]) {
		t.Fatal("ReadAt across encrypted block boundary returned wrong bytes")
	}
}

func TestDriverPutSourcePassesEncryptedSourceToRawSourceUploader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	raw := &sourceWritableRawDriver{}
	drv := NewDriver(raw, cp, DriverOptions{})
	plain := []byte("plain source payload")

	entry, err := drv.PutSource(ctx, drive.UploadRequest{
		ParentID: "parent",
		Name:     "secret.txt",
		Source:   newBytesReadOnlyFileSource(plain),
	})
	if err != nil {
		t.Fatal(err)
	}
	if entry.ID != "uploaded" || entry.ParentID != "parent" || entry.Name != "secret.txt" || entry.Size != int64(len(plain)) {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	if raw.putSourceName == "secret.txt" {
		t.Fatal("raw source uploader received plaintext name")
	}
	if raw.putSourceName != cp.EncryptSegment("secret.txt") {
		t.Fatalf("raw source uploader name = %q, want encrypted name", raw.putSourceName)
	}
	if raw.putSourceSize != cp.EncryptedSize(int64(len(plain))) {
		t.Fatalf("raw source size = %d, want %d", raw.putSourceSize, cp.EncryptedSize(int64(len(plain))))
	}
	if bytes.Contains(raw.putSourceData, plain) {
		t.Fatal("raw source uploader received plaintext bytes")
	}
	if len(raw.putSourceData) < FileHeaderSize || string(raw.putSourceData[:FileMagicSize]) != FileMagic {
		t.Fatal("raw source uploader received invalid encrypted file header")
	}
	var nonce [FileNonceSize]byte
	copy(nonce[:], raw.putSourceData[FileMagicSize:FileHeaderSize])
	decrypted, err := io.ReadAll(NewDecryptingReader(bytes.NewReader(raw.putSourceData[FileHeaderSize:]), cp, nonce))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decrypted, plain) {
		t.Fatal("raw encrypted source does not decrypt to original plaintext")
	}
}

func TestDriverPutSourceContentDedupProducesStableEncryptedSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("same plaintext should encrypt deterministically with content_dedup")

	rawA := &sourceWritableRawDriver{}
	drvA := NewDriver(rawA, cp, DriverOptions{ContentDedup: true})
	if _, err := drvA.PutSource(ctx, drive.UploadRequest{
		ParentID: "parent",
		Name:     "same-a.txt",
		Source:   drive.NewBytesReadOnlyFileSource(plain),
	}); err != nil {
		t.Fatal(err)
	}
	rawB := &sourceWritableRawDriver{}
	drvB := NewDriver(rawB, cp, DriverOptions{ContentDedup: true})
	if _, err := drvB.PutSource(ctx, drive.UploadRequest{
		ParentID: "parent",
		Name:     "same-b.txt",
		Source:   drive.NewBytesReadOnlyFileSource(plain),
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rawA.putSourceData, rawB.putSourceData) {
		t.Fatal("content_dedup encrypted bytes differ for identical plaintext")
	}
}

func TestDriverPutSourceContentDedupDoesNotOpenSourceForHash(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	raw := &sourceWritableRawDriver{}
	drv := NewDriver(raw, cp, DriverOptions{ContentDedup: true})
	source := newCountingSHA256Source([]byte("metadata hash avoids an extra source read"))

	if _, err := drv.PutSource(ctx, drive.UploadRequest{
		ParentID: "parent",
		Name:     "dedup.txt",
		Source:   source,
	}); err != nil {
		t.Fatal(err)
	}
	if source.opens != 1 {
		t.Fatalf("source opens = %d, want exactly one raw uploader read", source.opens)
	}
}

// TestDriverPutSourceReadsEachPlaintextBlockOncePerPass pins the read cost of
// an encrypted upload end to end: the wrapper's hash pass and the backend's
// stream pass each read every plaintext block once, however small the read
// windows are. Consumers read ~32 KiB (io.Copy here, the HTTP request body in
// the real backends), so without the encrypted-block memo every window re-read
// and re-encrypted its whole 64 KiB block - the live quark path measured 3x per
// pass, 6x for the upload.
func TestDriverPutSourceReadsEachPlaintextBlockOncePerPass(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	// Multi-block so block-boundary reads are exercised, small enough for the
	// race layer to run alongside every other package's tests.
	plain := testPlaintext(BlockDataSize*4 + 123)
	for _, window := range []int{4 << 10, 32 << 10} {
		raw := &windowedHashDriver{window: window}
		drv := NewDriver(raw, cp, DriverOptions{ContentDedup: true})
		source := newCountingSHA256Source(plain)
		if _, err := drv.PutSource(ctx, drive.UploadRequest{
			ParentID: "parent",
			Name:     "amplification.bin",
			Source:   source,
		}); err != nil {
			t.Fatal(err)
		}
		if source.opens != 2 {
			t.Fatalf("window %d: source opens = %d, want 2 (prehash + raw upload)", window, source.opens)
		}
		blocks := int64((len(plain) + BlockDataSize - 1) / BlockDataSize)
		wantEncrypted := int64(len(plain)) + int64(FileHeaderSize) + blocks*int64(BlockHeaderSize)
		if raw.streamed != wantEncrypted {
			t.Fatalf("window %d: raw driver streamed %d encrypted bytes, want %d", window, raw.streamed, wantEncrypted)
		}
		t.Logf("window=%d plaintext reads=%d for a %d byte source", window, source.bytesRead, len(plain))
		// One pass per source open, plus one block of slack for a read that
		// reaches into the next block. Six times the source size is what the
		// unmemoized block read costs at these windows.
		limit := 2*int64(len(plain)) + 2*int64(BlockDataSize)
		if source.bytesRead > limit {
			t.Fatalf("window %d: read %d plaintext bytes for a %d byte source (limit %d)", window, source.bytesRead, len(plain), limit)
		}
	}
}

func TestDriverPutSourceContentDedupCachesEncryptedUploadHashes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	raw := &hashRequiringRawDriver{}
	drv := NewDriver(raw, cp, DriverOptions{ContentDedup: true})
	plain := []byte("same content should reuse encrypted upload hashes")
	first := newCountingSHA256Source(plain)
	if _, err := drv.PutSource(ctx, drive.UploadRequest{
		ParentID: "parent",
		Name:     "first.txt",
		Source:   first,
	}); err != nil {
		t.Fatal(err)
	}
	if first.opens != 2 {
		t.Fatalf("first source opens = %d, want 2 (prehash + raw upload)", first.opens)
	}
	second := newCountingSHA256Source(plain)
	if _, err := drv.PutSource(ctx, drive.UploadRequest{
		ParentID: "parent",
		Name:     "second.txt",
		Source:   second,
	}); err != nil {
		t.Fatal(err)
	}
	if second.opens != 1 {
		t.Fatalf("second source opens = %d, want 1 (cached prehash + raw upload)", second.opens)
	}
}

func TestDriverPutSourceDefaultUsesRandomNonce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("same plaintext should use random nonce by default")

	rawA := &sourceWritableRawDriver{}
	drvA := NewDriver(rawA, cp, DriverOptions{})
	if _, err := drvA.PutSource(ctx, drive.UploadRequest{
		ParentID: "parent",
		Name:     "same-a.txt",
		Source:   drive.NewBytesReadOnlyFileSource(plain),
	}); err != nil {
		t.Fatal(err)
	}
	rawB := &sourceWritableRawDriver{}
	drvB := NewDriver(rawB, cp, DriverOptions{})
	if _, err := drvB.PutSource(ctx, drive.UploadRequest{
		ParentID: "parent",
		Name:     "same-b.txt",
		Source:   drive.NewBytesReadOnlyFileSource(plain),
	}); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(rawA.putSourceData, rawB.putSourceData) {
		t.Fatal("default encrypted bytes should differ for identical plaintext")
	}
}

func TestDriverPutSourceContentDedupRequiresSHA256Metadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	raw := &sourceWritableRawDriver{}
	drv := NewDriver(raw, cp, DriverOptions{ContentDedup: true})

	_, err = drv.PutSource(ctx, drive.UploadRequest{
		ParentID: "parent",
		Name:     "missing-hash.txt",
		Source:   newBytesReadOnlyFileSource([]byte("plain")),
	})
	if err == nil {
		t.Fatal("expected content_dedup to require SHA-256 metadata")
	}
	if raw.putSourceData != nil {
		t.Fatal("raw uploader should not be called when SHA-256 metadata is missing")
	}
}

// TestDriverListCollapsesDuplicatePlainNames pins the canonical rule for two
// stored ciphertexts that decode to one plain name: the exact encryption wins
// over a cloud-renamed variant, and the loser is exposed as a foreign entry
// instead of surfacing as a second nameless duplicate in the view.
func TestDriverListCollapsesDuplicatePlainNames(t *testing.T) {
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	exact := cp.EncryptSegment("dup.txt")
	raw := &recordingRawDriver{entries: []drive.Entry{
		{ID: "canonical", ParentID: "parent", Name: exact, Size: 4, UpdatedAt: base},
		{ID: "renamed", ParentID: "parent", Name: exact + " (1)", Size: 4, UpdatedAt: base.Add(time.Hour)},
	}}
	driver := NewDriver(raw, cp, DriverOptions{})

	entries, err := driver.List(context.Background(), "parent")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].ID != "canonical" || entries[0].Name != "dup.txt" {
		t.Fatalf("List = %+v, want the exact-stored canonical entry", entries)
	}

	foreign, err := driver.ForeignEntries(context.Background(), "parent")
	if err != nil {
		t.Fatal(err)
	}
	if len(foreign) != 1 || foreign[0].ID != "renamed" || foreign[0].Reason != "duplicate_plain_name" {
		t.Fatalf("ForeignEntries = %+v, want the renamed object reported", foreign)
	}
}

// TestDriverListPrefersNewestRenamedVariant: without an exact-stored object the
// newest cloud rename wins, making the choice deterministic among suffixed
// variants.
func TestDriverListPrefersNewestRenamedVariant(t *testing.T) {
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	exact := cp.EncryptSegment("dup.txt")
	raw := &recordingRawDriver{entries: []drive.Entry{
		{ID: "older", ParentID: "parent", Name: exact + " (1)", Size: 4, UpdatedAt: base},
		{ID: "newer", ParentID: "parent", Name: exact + " (2)", Size: 4, UpdatedAt: base.Add(time.Hour)},
	}}
	driver := NewDriver(raw, cp, DriverOptions{})

	entries, err := driver.List(context.Background(), "parent")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].ID != "newer" {
		t.Fatalf("List = %+v, want the newest renamed variant", entries)
	}
}
