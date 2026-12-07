package crypt

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/yinzhenyu/qrypt/pkg/drive"
)

// Driver wraps a raw backend with rclone-compatible name and content crypto.
type Driver struct {
	raw          drive.Driver
	cp           Cipher
	contentDedup bool
	nonceCache   sync.Map
	hashCache    sync.Map
}

type DriverOptions struct {
	ContentDedup bool
}

// RemoteName returns the backend object name captured before filename
// decryption. Non-crypt entries fall back to their public name.
func RemoteName(entry drive.Entry) (string, bool) {
	return drive.EntryRemoteName(entry)
}

func NewDriver(raw drive.Driver, cp Cipher, opts DriverOptions) *Driver {
	return &Driver{raw: raw, cp: cp, contentDedup: opts.ContentDedup}
}

func (d *Driver) Encrypted() bool {
	return true
}

func (d *Driver) Capabilities() []drive.Capability {
	caps := []drive.Capability{
		drive.CapabilityForeignEntries,
		drive.CapabilityRemoteNameResolver,
	}
	if drive.HasCapability(d.raw, drive.CapabilityWriter) {
		caps = append(caps, drive.CapabilityWriter)
	}
	if drive.HasCapability(d.raw, drive.CapabilitySourceUploader) {
		caps = append(caps, drive.CapabilitySourceUploader)
	}
	if drive.HasCapability(d.raw, drive.CapabilityResumableUploader) {
		caps = append(caps, drive.CapabilityResumableUploader)
	}
	if drive.HasCapability(d.raw, drive.CapabilitySpace) {
		caps = append(caps, drive.CapabilitySpace)
	}
	// Offline capabilities stay visible through the wrapper: the
	// encrypted-parse-destination rejection is a Core policy, not a capability
	// strip, so an encrypted mount surfaces the encryption-specific error
	// rather than "offline download unsupported".
	for _, capability := range []drive.Capability{
		drive.CapabilityOfflineDownload,
		drive.CapabilityOfflineInspect,
		drive.CapabilityOfflineSelection,
		drive.CapabilityAcceleratedFetch,
		drive.CapabilityParallelRange,
		drive.CapabilityInternalParallelRead,
	} {
		if drive.HasCapability(d.raw, capability) {
			caps = append(caps, capability)
		}
	}
	return caps
}

// ReadPolicy forwards provider recommendations; admission belongs to the outer source.
func (d *Driver) ReadPolicy() drive.ReadPolicy {
	if p, ok := d.raw.(drive.ReadPolicyProvider); ok {
		return p.ReadPolicy()
	}
	return drive.DefaultReadPolicy()
}
func (d *Driver) ReadLimits() drive.ReadLimits {
	if p, ok := d.raw.(drive.ReadLimitProvider); ok {
		return p.ReadLimits()
	}
	return drive.ReadLimits{MaxInFlight: 32, Parallel: drive.HasCapability(d.raw, drive.CapabilityParallelRange) && !drive.HasCapability(d.raw, drive.CapabilityInternalParallelRead)}
}

func (d *Driver) Init(ctx context.Context) error { return d.raw.Init(ctx) }

func (d *Driver) Drop(ctx context.Context) error { return d.raw.Drop(ctx) }

// OfflineSourceKinds forwards the raw driver's reported source kinds, or nil
// when the raw driver does not report them, so callers defer to the provider's
// own error at creation time.
func (d *Driver) OfflineSourceKinds() []drive.OfflineSourceKind {
	reporter, ok := d.raw.(drive.OfflineSourceKindReporter)
	if !ok {
		return nil
	}
	return reporter.OfflineSourceKinds()
}

// CreateOfflineDownload forwards to the raw driver when it implements the
// optional offline contract; otherwise the wrapper reports ErrUnsupported and
// its Capabilities must not declare CapabilityOfflineDownload.
func (d *Driver) CreateOfflineDownload(ctx context.Context, req drive.OfflineDownloadRequest) (drive.OfflineDownload, error) {
	offline, ok := d.raw.(drive.OfflineDownloader)
	if !ok {
		return drive.OfflineDownload{}, drive.ErrUnsupported
	}
	return offline.CreateOfflineDownload(ctx, req)
}

// GetOfflineDownload forwards to the raw driver when it implements the optional
// offline contract.
func (d *Driver) GetOfflineDownload(ctx context.Context, id string) (drive.OfflineDownload, error) {
	offline, ok := d.raw.(drive.OfflineDownloader)
	if !ok {
		return drive.OfflineDownload{}, drive.ErrUnsupported
	}
	return offline.GetOfflineDownload(ctx, id)
}

// RestoreOfflineLayout forwards persisted output identity to a raw provider
// that can use it; a provider without the capability ignores it.
func (d *Driver) RestoreOfflineLayout(layout drive.OfflineLayout) {
	if restorer, ok := d.raw.(drive.OfflineLayoutRestorer); ok {
		restorer.RestoreOfflineLayout(layout)
	}
}

// CancelOfflineDownload forwards to the raw driver when it implements the
// optional offline contract.
func (d *Driver) CancelOfflineDownload(ctx context.Context, id string) error {
	offline, ok := d.raw.(drive.OfflineDownloader)
	if !ok {
		return drive.ErrUnsupported
	}
	return offline.CancelOfflineDownload(ctx, id)
}

func (d *Driver) Space(ctx context.Context) (drive.Space, error) {
	return d.raw.Space(ctx)
}

func (d *Driver) DebugSnapshot(ctx context.Context) (drive.DebugSnapshot, error) {
	snapshot, err := d.raw.DebugSnapshot(ctx)
	if err != nil {
		return drive.DebugSnapshot{}, err
	}
	if snapshot.Extra == nil {
		snapshot.Extra = map[string]any{}
	}
	snapshot.Extra["crypt"] = true
	snapshot.Extra["content_dedup"] = d.contentDedup
	return snapshot, nil
}

func (d *Driver) Metrics(ctx context.Context, since time.Time) ([]drive.MetricEvent, error) {
	return d.raw.Metrics(ctx, since)
}

func (d *Driver) ResolveRemoteName(ctx context.Context, plainName string) (drive.RemoteNameInfo, error) {
	return drive.RemoteNameInfo{
		PlainName:  plainName,
		RemoteName: d.cp.EncryptSegment(plainName),
	}, nil
}

func (d *Driver) ForeignEntries(ctx context.Context, parentID string) ([]drive.ForeignEntry, error) {
	entries, err := d.raw.List(ctx, parentID)
	if err != nil {
		return nil, err
	}
	candidates, foreign := d.decryptListEntries(entries)
	canonical := d.selectCanonicalCandidates(candidates)
	kept := make(map[string]struct{}, len(canonical))
	for _, candidate := range canonical {
		kept[candidate.rawName] = struct{}{}
	}
	for _, candidate := range candidates {
		if _, ok := kept[candidate.rawName]; ok {
			continue
		}
		foreign = append(foreign, drive.ForeignEntry{
			ID:         candidate.entry.ID,
			ParentID:   candidate.entry.ParentID,
			RemoteName: candidate.rawName,
			IsDir:      candidate.entry.IsDir,
			Size:       candidate.entry.Size,
			Reason:     "duplicate_plain_name",
		})
	}
	return foreign, nil
}

func (d *Driver) List(ctx context.Context, parentID string) ([]drive.Entry, error) {
	entries, err := d.raw.List(ctx, parentID)
	if err != nil {
		return nil, err
	}
	candidates, _ := d.decryptListEntries(entries)
	selected := d.selectCanonicalCandidates(candidates)
	out := make([]drive.Entry, 0, len(selected))
	for _, candidate := range selected {
		out = append(out, candidate.entry)
	}
	return out, nil
}

// cryptListCandidate is one backend object whose stored name decoded to a
// plain name; rawName is the name as stored by the provider.
type cryptListCandidate struct {
	entry   drive.Entry
	rawName string
}

// decryptListEntries decodes backend names into candidates and collects the
// objects whose names cannot be decoded (or decode to invalid plain names).
func (d *Driver) decryptListEntries(entries []drive.Entry) ([]cryptListCandidate, []drive.ForeignEntry) {
	candidates := make([]cryptListCandidate, 0, len(entries))
	foreign := make([]drive.ForeignEntry, 0)
	for i := range entries {
		entry := entries[i]
		rawName := entry.Name
		entry.Extra = drive.EntryExtraWrapper{RemoteName: rawName, Raw: entry.Extra}
		name, err := d.cp.DecryptSegment(rawName)
		if err != nil {
			foreign = append(foreign, drive.ForeignEntry{
				ID:         entry.ID,
				ParentID:   entry.ParentID,
				RemoteName: rawName,
				IsDir:      entry.IsDir,
				Size:       entry.Size,
				Reason:     "filename_decrypt_failed",
			})
			continue
		}
		if !validPlainName(name) {
			foreign = append(foreign, drive.ForeignEntry{
				ID:         entry.ID,
				ParentID:   entry.ParentID,
				RemoteName: rawName,
				IsDir:      entry.IsDir,
				Size:       entry.Size,
				Reason:     "invalid_plain_filename",
			})
			continue
		}
		entry.Name = strings.TrimSpace(name)
		if !entry.IsDir {
			if size, err := d.cp.DecryptedSize(entry.Size); err == nil {
				entry.Size = size
			}
		}
		candidates = append(candidates, cryptListCandidate{entry: entry, rawName: rawName})
	}
	return candidates, foreign
}

// selectCanonicalCandidates keeps one entry per plain name, in first-listing
// order. Two stored ciphertexts can decode to the same plain name: the exact
// one (stored name equals the deterministic encryption of the plain name) and
// cloud-renamed ones whose conflict suffix was stripped before decoding. Picking
// a canonical by a fixed rule - exact match first, then newest UpdatedAt, then
// raw-name order - makes resolve/list/stat deterministic; the losers stay
// reachable through ForeignEntries instead of appearing as duplicate nameless
// entries in the view.
func (d *Driver) selectCanonicalCandidates(candidates []cryptListCandidate) []cryptListCandidate {
	groups := make(map[string][]cryptListCandidate, len(candidates))
	order := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		name := candidate.entry.Name
		if _, ok := groups[name]; !ok {
			order = append(order, name)
		}
		groups[name] = append(groups[name], candidate)
	}
	selected := make([]cryptListCandidate, 0, len(order))
	for _, name := range order {
		selected = append(selected, d.canonicalCandidate(name, groups[name]))
	}
	return selected
}

func (d *Driver) canonicalCandidate(plain string, group []cryptListCandidate) cryptListCandidate {
	exact := d.cp.EncryptSegment(plain)
	best := group[0]
	for _, candidate := range group[1:] {
		candidateExact := candidate.rawName == exact
		bestExact := best.rawName == exact
		if candidateExact != bestExact {
			if candidateExact {
				best = candidate
			}
			continue
		}
		if !candidate.entry.UpdatedAt.Equal(best.entry.UpdatedAt) {
			if candidate.entry.UpdatedAt.After(best.entry.UpdatedAt) {
				best = candidate
			}
			continue
		}
		if candidate.rawName < best.rawName {
			best = candidate
		}
	}
	return best
}

func validPlainName(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" &&
		name != "." &&
		name != ".." &&
		utf8.ValidString(name) &&
		!strings.ContainsAny(name, "/\x00")
}

func (d *Driver) Read(ctx context.Context, entry drive.Entry, offset, size int64) (io.ReadCloser, error) {
	if offset < 0 || size < 0 {
		return nil, errors.New("crypt: read offset and size must be non-negative")
	}
	if offset == 0 && size == 0 {
		return d.readAll(ctx, entry)
	}
	nonce, err := d.fileNonce(ctx, entry)
	if err != nil {
		return nil, err
	}
	blockIndex := offset / BlockDataSize
	blockOffset := offset % BlockDataSize
	encOffset := int64(FileHeaderSize) + blockIndex*BlockSize
	encSize := int64(BlockSize)
	if size > 0 {
		plainNeeded := blockOffset + size
		blocks := (plainNeeded + BlockDataSize - 1) / BlockDataSize
		encSize = blocks * BlockSize
	}
	rawEntry := entry
	if entry.Size > 0 {
		encTotal := d.cp.EncryptedSize(entry.Size)
		// The raw driver reads ciphertext, so its size domain is the
		// encrypted size. Passing the plaintext size makes drivers that
		// clamp reads to entry.Size (Quark) truncate the final block.
		rawEntry.Size = encTotal
		if encOffset >= encTotal {
			return io.NopCloser(strings.NewReader("")), nil
		}
		if encOffset+encSize > encTotal {
			encSize = encTotal - encOffset
		}
	}
	rc, err := d.raw.Read(ctx, rawEntry, encOffset, encSize)
	if err != nil {
		return nil, err
	}
	reader := io.Reader(NewDecryptingReaderAtLimit(rc, d.cp, nonce, uint64(blockIndex), encSize))
	if blockOffset > 0 {
		reader = &discardPrefixReader{reader: reader, discard: blockOffset, closer: rc}
	}
	if size > 0 {
		reader = io.LimitReader(reader, size)
	}
	return struct {
		io.Reader
		io.Closer
	}{Reader: reader, Closer: rc}, nil
}

// ReadRaw returns the encrypted backend bytes for entry. It intentionally
// bypasses content decryption while still using the already-resolved entry.
func (d *Driver) ReadRaw(ctx context.Context, entry drive.Entry, offset, size int64) (io.ReadCloser, error) {
	if offset < 0 || size < 0 {
		return nil, errors.New("crypt: raw read offset and size must be non-negative")
	}
	if entry.Size > 0 {
		// Raw reads use ciphertext offsets, so the raw driver's size domain
		// is the encrypted size.
		entry.Size = d.cp.EncryptedSize(entry.Size)
	}
	return d.raw.Read(ctx, entry, offset, size)
}

func (d *Driver) readAll(ctx context.Context, entry drive.Entry) (io.ReadCloser, error) {
	if entry.Size > 0 {
		// The stream includes the header and per-block tags.
		entry.Size = d.cp.EncryptedSize(entry.Size)
	}
	rc, err := d.raw.Read(ctx, entry, 0, 0)
	if err != nil {
		return nil, err
	}
	header := make([]byte, FileHeaderSize)
	if _, err := io.ReadFull(rc, header); err != nil {
		rc.Close()
		return nil, fmt.Errorf("crypt: read header: %w", err)
	}
	if string(header[:FileMagicSize]) != FileMagic {
		rc.Close()
		return nil, errors.New("crypt: invalid rclone file header")
	}
	var nonce [FileNonceSize]byte
	copy(nonce[:], header[FileMagicSize:])
	d.nonceCache.Store(entry.ID, nonce)
	encRemaining := int64(-1)
	if entry.Size > int64(FileHeaderSize) {
		encRemaining = entry.Size - int64(FileHeaderSize)
	}
	reader := io.Reader(NewDecryptingReaderLimit(rc, d.cp, nonce, encRemaining))
	return struct {
		io.Reader
		io.Closer
	}{Reader: reader, Closer: rc}, nil
}

func (d *Driver) fileNonce(ctx context.Context, entry drive.Entry) ([FileNonceSize]byte, error) {
	if cached, ok := d.nonceCache.Load(entry.ID); ok {
		return cached.([FileNonceSize]byte), nil
	}
	rc, err := d.raw.Read(ctx, entry, 0, int64(FileHeaderSize))
	if err != nil {
		return [FileNonceSize]byte{}, err
	}
	defer rc.Close()
	header := make([]byte, FileHeaderSize)
	if _, err := io.ReadFull(rc, header); err != nil {
		return [FileNonceSize]byte{}, fmt.Errorf("crypt: read header: %w", err)
	}
	if string(header[:FileMagicSize]) != FileMagic {
		return [FileNonceSize]byte{}, errors.New("crypt: invalid rclone file header")
	}
	var nonce [FileNonceSize]byte
	copy(nonce[:], header[FileMagicSize:])
	d.nonceCache.Store(entry.ID, nonce)
	return nonce, nil
}

type discardPrefixReader struct {
	reader  io.Reader
	discard int64
	closer  io.Closer
	done    bool
}

func (r *discardPrefixReader) Read(p []byte) (int, error) {
	if !r.done {
		if _, err := io.CopyN(io.Discard, r.reader, r.discard); err != nil {
			return 0, err
		}
		r.done = true
	}
	return r.reader.Read(p)
}

func (d *Driver) Mkdir(ctx context.Context, parentID, name string) (drive.Entry, error) {
	encName := d.cp.EncryptSegment(name)
	entry, err := d.raw.Mkdir(ctx, parentID, encName)
	if err == nil {
		entry.Extra = drive.EntryExtraWrapper{RemoteName: encName, Raw: entry.Extra}
		entry.Name = name
	}
	return entry, err
}

func (d *Driver) Move(ctx context.Context, entry drive.Entry, dstParentID string) (drive.Entry, error) {
	moved, err := d.raw.Move(ctx, entry, dstParentID)
	if err != nil {
		return moved, err
	}
	// The backend only knows encrypted names: hand callers the plaintext name
	// (a move does not change it) and keep the backend name reachable through
	// Extra, exactly like List and PutSource do. Returning the backend's own
	// entry here used to leak the ciphertext name into the view, where it
	// surfaced as a file nobody could address.
	moved.Extra = drive.EntryExtraWrapper{RemoteName: moved.Name, Raw: moved.Extra}
	moved.Name = entry.Name
	return moved, nil
}

func (d *Driver) Rename(ctx context.Context, entry drive.Entry, newName string) (drive.Entry, error) {
	encName := d.cp.EncryptSegment(newName)
	renamed, err := d.raw.Rename(ctx, entry, encName)
	if err != nil {
		return renamed, err
	}
	if renamed.Name != "" && renamed.Name != encName {
		cleanupErr := d.rollbackProviderRename(ctx, renamed)
		message := fmt.Sprintf("crypt: provider stored the rename as %q instead of the requested %q", renamed.Name, encName)
		if cleanupErr != nil && !errors.Is(cleanupErr, drive.ErrNotFound) {
			message += fmt.Sprintf("; cleanup failed: %v", cleanupErr)
		}
		return drive.Entry{}, fmt.Errorf("%w: %s", drive.ErrConflict, message)
	}
	renamed.Extra = drive.EntryExtraWrapper{RemoteName: encName, Raw: renamed.Extra}
	renamed.Name = newName
	return renamed, nil
}

func (d *Driver) Remove(ctx context.Context, entry drive.Entry) error {
	return d.raw.Remove(ctx, entry)
}

func (d *Driver) ResolvePath(ctx context.Context, path string) (string, error) {
	if path == "" || path == "/" {
		return d.raw.ResolvePath(ctx, path)
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i, part := range parts {
		if part != "" {
			parts[i] = d.cp.EncryptSegment(part)
		}
	}
	return d.raw.ResolvePath(ctx, "/"+strings.Join(parts, "/"))
}

func (d *Driver) PutSource(ctx context.Context, req drive.UploadRequest) (drive.Entry, error) {
	source := req.Source
	nonce, err := d.nonceForSource(source)
	if err != nil {
		return drive.Entry{}, err
	}
	encName := d.cp.EncryptSegment(req.Name)
	encSource := newEncryptedReadOnlyFileSource(source, d.cp, nonce, nil)
	if d.contentDedup {
		if requiredHashes := d.raw.RequiredUploadHashes(); len(requiredHashes) > 0 {
			hashes, ok := d.cachedUploadHashes(source, requiredHashes)
			if !ok {
				var err error
				hashes, err = readSourceHashes(ctx, encSource, requiredHashes)
				if err != nil {
					return drive.Entry{}, err
				}
				d.storeUploadHashes(source, hashes)
			}
			encSource = newEncryptedReadOnlyFileSource(source, d.cp, nonce, hashes)
		}
	}
	rawReq := req
	rawReq.Name = encName
	rawReq.Source = encSource
	entry, err := d.raw.PutSource(ctx, rawReq)
	if err != nil {
		return entry, err
	}
	if entry.Name != "" && entry.Name != encName {
		// The provider renamed the stored object on conflict (for example
		// Quark stores "ciphertext (1)"). Accepting it would record a logical
		// name the backend does not use and a later list would surface a
		// duplicate plaintext name. Roll the object back and report a
		// conflict so the upload retries through the replacement path
		// (temporary upload name + verified rename) instead of diverging.
		cleanupErr := d.rollbackProviderRename(ctx, entry)
		message := fmt.Sprintf("crypt: provider stored %q instead of the requested %q", entry.Name, encName)
		if cleanupErr != nil && !errors.Is(cleanupErr, drive.ErrNotFound) {
			message += fmt.Sprintf("; cleanup failed: %v", cleanupErr)
		}
		return drive.Entry{}, fmt.Errorf("%w: %s", drive.ErrConflict, message)
	}
	d.nonceCache.Store(entry.ID, nonce)
	entry.Extra = drive.EntryExtraWrapper{RemoteName: encName, Raw: entry.Extra}
	entry.Name = req.Name
	entry.Size = source.Size()
	return entry, nil
}

// rollbackProviderRename removes an object the provider stored under a name we
// did not ask for. A failure only means a stray object remains visible to a
// later list; the caller still reports the conflict so no caller records the
// wrong name, and the removal is never retried blindly because the object may
// belong to another client.
func (d *Driver) rollbackProviderRename(ctx context.Context, entry drive.Entry) error {
	if entry.ID == "" {
		return nil
	}
	return d.raw.Remove(context.WithoutCancel(ctx), entry)
}

func (d *Driver) RequiredUploadHashes() []drive.HashAlgorithm {
	if d.contentDedup {
		return []drive.HashAlgorithm{drive.HashSHA256}
	}
	return nil
}

func (d *Driver) cachedUploadHashes(source drive.ReadOnlyFileSource, algorithms []drive.HashAlgorithm) (drive.SourceHashes, bool) {
	key, ok := contentDedupHashCacheKey(source)
	if !ok {
		return nil, false
	}
	value, ok := d.hashCache.Load(key)
	if !ok {
		return nil, false
	}
	hashes := value.(drive.SourceHashes)
	if !hasAllHashes(hashes, algorithms) {
		return nil, false
	}
	return cloneHashes(hashes), true
}

func (d *Driver) storeUploadHashes(source drive.ReadOnlyFileSource, hashes drive.SourceHashes) {
	if len(hashes) == 0 {
		return
	}
	key, ok := contentDedupHashCacheKey(source)
	if !ok {
		return
	}
	d.hashCache.Store(key, cloneHashes(hashes))
}

func contentDedupHashCacheKey(source drive.ReadOnlyFileSource) (string, bool) {
	sum, ok := drive.SourceHash(source, drive.HashSHA256)
	if !ok || len(sum) != sha256.Size {
		return "", false
	}
	return fmt.Sprintf("%d:%s", source.Size(), hex.EncodeToString(sum)), true
}

func hasAllHashes(hashes drive.SourceHashes, algorithms []drive.HashAlgorithm) bool {
	for _, algorithm := range algorithms {
		if _, ok := hashes[algorithm]; !ok {
			return false
		}
	}
	return true
}

func cloneHashes(hashes drive.SourceHashes) drive.SourceHashes {
	if len(hashes) == 0 {
		return nil
	}
	cloned := make(drive.SourceHashes, len(hashes))
	for algorithm, sum := range hashes {
		cloned[algorithm] = append([]byte(nil), sum...)
	}
	return cloned
}

func readSourceHashes(ctx context.Context, source drive.ReadOnlyFileSource, algorithms []drive.HashAlgorithm) (drive.SourceHashes, error) {
	if len(algorithms) == 0 {
		return nil, nil
	}
	hashes := make(drive.SourceHashes, len(algorithms))
	writers := make([]io.Writer, 0, len(algorithms))
	byAlgorithm := map[drive.HashAlgorithm]hash.Hash{}
	for _, algorithm := range algorithms {
		if _, ok := byAlgorithm[algorithm]; ok {
			continue
		}
		var h hash.Hash
		switch algorithm {
		case drive.HashMD5:
			h = md5.New()
		case drive.HashSHA1:
			h = sha1.New()
		case drive.HashSHA256:
			h = sha256.New()
		default:
			return nil, fmt.Errorf("crypt: unsupported upload hash algorithm %q", algorithm)
		}
		byAlgorithm[algorithm] = h
		writers = append(writers, h)
	}
	if len(writers) == 0 {
		return nil, nil
	}
	file, err := source.Open(ctx)
	if err != nil {
		return nil, fmt.Errorf("crypt: upload hash source open: %w", err)
	}
	written, copyErr := io.Copy(io.MultiWriter(writers...), file)
	closeErr := file.Close()
	if copyErr != nil {
		return nil, fmt.Errorf("crypt: upload hash source read: %w", copyErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("crypt: upload hash source close: %w", closeErr)
	}
	if written != source.Size() {
		return nil, fmt.Errorf("crypt: upload hash source size mismatch: read %d, expected %d", written, source.Size())
	}
	for algorithm, h := range byAlgorithm {
		hashes[algorithm] = h.Sum(nil)
	}
	return hashes, nil
}

func (d *Driver) nonceForSource(source drive.ReadOnlyFileSource) ([FileNonceSize]byte, error) {
	if !d.contentDedup {
		nonce, err := d.cp.GenerateRandomNonce()
		if err != nil {
			return [FileNonceSize]byte{}, fmt.Errorf("crypt: generate nonce: %w", err)
		}
		return nonce, nil
	}
	sumBytes, ok := drive.SourceHash(source, drive.HashSHA256)
	if !ok {
		return [FileNonceSize]byte{}, errors.New("crypt: content_dedup requires source SHA-256 metadata")
	}
	if len(sumBytes) != sha256.Size {
		return [FileNonceSize]byte{}, fmt.Errorf("crypt: source SHA-256 metadata has %d bytes, want %d", len(sumBytes), sha256.Size)
	}
	var sum [sha256.Size]byte
	copy(sum[:], sumBytes)
	nonce, err := d.cp.ContentDedupNonce(sum, source.Size())
	if err != nil {
		return [FileNonceSize]byte{}, fmt.Errorf("crypt: derive content_dedup nonce: %w", err)
	}
	return nonce, nil
}

var _ drive.Driver = (*Driver)(nil)

// RemoteHash delegates to the raw backend: the reported hash covers the
// encrypted bytes stored on the drive. The entry passed in carries the raw
// backend metadata in its Extra wrapper, which the backend needs to find the
// stored hash.
func (d *Driver) RemoteHash(ctx context.Context, entry drive.Entry) (drive.HashAlgorithm, string, error) {
	hasher, ok := d.raw.(drive.RemoteHasher)
	if !ok {
		return "", "", drive.ErrUnsupported
	}
	return hasher.RemoteHash(ctx, entry)
}

// RemoteHashInfo preserves the raw backend's provenance: the hash covers the
// encrypted bytes stored on the drive, so the wrapper adds no new trust.
func (d *Driver) RemoteHashInfo(ctx context.Context, entry drive.Entry) (drive.RemoteHashInfo, error) {
	return drive.RemoteHashInfoFor(ctx, d.raw, entry)
}

// EncryptedHash computes the backend content hash that plaintext would have
// after encryption with this driver's cipher, using the nonce stored in the
// remote file header. This lets a client verify "local plaintext matches the
// encrypted file on the drive" without downloading the ciphertext: it
// re-encrypts locally and compares with the remote hash.
func (d *Driver) EncryptedHash(ctx context.Context, entry drive.Entry, plain io.Reader, plainSize int64, algorithm drive.HashAlgorithm) (string, error) {
	nonce, err := d.fileNonce(ctx, entry)
	if err != nil {
		return "", err
	}
	var h hash.Hash
	switch algorithm {
	case drive.HashSHA1:
		h = sha1.New()
	case drive.HashMD5:
		h = md5.New()
	default:
		return "", fmt.Errorf("crypt: unsupported hash algorithm %q", algorithm)
	}
	reader := NewEncryptingReader(plain, d.cp, nonce, plainSize)
	if _, err := io.Copy(h, reader); err != nil {
		return "", fmt.Errorf("crypt: encrypting for hash: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
