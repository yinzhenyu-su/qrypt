package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/drive"
	"github.com/yinzhenyu/qrypt/pkg/vfs"
)

// FSEntry is the transport view of one path served by the Core filesystem.
// Only fields that the CLI prints or matches on are carried; backend-private
// data (drive.Entry.Extra) is intentionally left behind.
type FSEntry struct {
	ID       string    `json:"id,omitempty"`
	ParentID string    `json:"parent_id,omitempty"`
	Name     string    `json:"name"`
	Path     string    `json:"path,omitempty"`
	IsDir    bool      `json:"is_dir"`
	Size     int64     `json:"size"`
	ModTime  time.Time `json:"mod_time,omitempty"`
	// RemoteName carries the backend name when it differs from Name (encrypted
	// mounts). It is only serialized for the list/stat responses; writes never
	// send it because the owner resolves the path itself.
	RemoteName string `json:"remote_name,omitempty"`
}

// FSCopyRequest is a direct backend-to-backend copy request.
type FSCopyRequest struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Recursive   bool   `json:"recursive"`
	Force       bool   `json:"force"`
}

// FSService is the minimal data plane over the command endpoint: the subset of
// vfs.FileSystem that lets the CLI list, stat, upload and rename through the
// single owner Core instead of opening its own VFS. It stays separate from the
// diagnostic surfaces so a read-only inspector never gains write authority.
type FSService interface {
	Stat(ctx context.Context, path string) (FSEntry, error)
	List(ctx context.Context, path string) ([]FSEntry, error)
	// ReadStream streams file bytes so large files never have to be buffered
	// by the server or the client. raw requests backend bytes without
	// decryption or read-cache transforms.
	ReadStream(ctx context.Context, path string, offset, size int64, raw bool) (io.ReadCloser, error)
	Create(ctx context.Context, path string) error
	WriteAt(ctx context.Context, path string, offset int64, data []byte) (int, error)
	Flush(ctx context.Context, path string) error
	Mkdir(ctx context.Context, path string) (FSEntry, error)
	// SetModTime stamps a file's mtime so cross-side sync plans converge
	// without re-uploading a file whose destination mtime is the upload time.
	SetModTime(ctx context.Context, path string, modTime time.Time) error
	Remove(ctx context.Context, path string, dir bool) error
	Rename(ctx context.Context, source, destination string) error
	Truncate(ctx context.Context, path string, size int64) error
	// WaitPath blocks until this path has no pending upload/delete work, so a
	// client can keep the "wait for the upload to finish" contract without
	// waiting for the whole shared runtime to go idle.
	WaitPath(ctx context.Context, path string, timeout time.Duration) error
	// WaitIdle blocks until the whole owner filesystem has no pending uploads
	// or active tasks; it preserves the legacy "wait for everything" contract.
	WaitIdle(ctx context.Context, timeout time.Duration) error
	// InvalidateList drops persisted and in-memory listings for path so the
	// next list reflects the backend (used by `fs list --refresh`).
	InvalidateList(ctx context.Context, path string) error
	// Space reports aggregate capacity for the owner filesystem.
	Space(ctx context.Context) (FSSpace, error)
	// MountSpaces reports per-mount capacity breakdown.
	MountSpaces(ctx context.Context) ([]FSMountSpace, error)
	// PendingUploads lists uploads staged but not yet committed.
	PendingUploads(ctx context.Context) ([]vfs.PendingUpload, error)
	// Copy runs a direct backend-to-backend copy and returns the driver_copy
	// result document.
	Copy(ctx context.Context, req FSCopyRequest) (json.RawMessage, error)
	// Resolve reports the backend identity (remote name) of one namespace path
	// for diagnostics-style clients such as `fs list --remote-names`.
	Resolve(ctx context.Context, path string) (FSResolveResult, error)
}

// FSResolveResult is the backend identity of one namespace path.
type FSResolveResult struct {
	Path       string `json:"path"`
	PlainName  string `json:"plain_name,omitempty"`
	RemoteName string `json:"remote_name,omitempty"`
	IsDir      bool   `json:"is_dir,omitempty"`
}

// FSSpace is the transport view of drive.Space.
type FSSpace struct {
	Total int64 `json:"total"`
	Free  int64 `json:"free"`
}

// FSMountSpace is one mount's capacity breakdown.
type FSMountSpace struct {
	Name  string `json:"name"`
	Total int64  `json:"total"`
	Free  int64  `json:"free"`
	Error string `json:"error,omitempty"`
}

// SetFSService installs the data-plane service before Start.
func (s *CommandServer) SetFSService(service FSService) {
	s.fs = service
}

// SetOperationStore installs the durable operation record store before Start.
// Without it the command server keeps the legacy in-memory replay only.
func (s *CommandServer) SetOperationStore(store *OperationStore) {
	s.opStore = store
}

func (s *CommandServer) handleFS(w http.ResponseWriter, r *http.Request) {
	if s.fs == nil {
		writeUnavailable(w, "filesystem service unavailable")
		return
	}
	op := strings.TrimPrefix(r.URL.Path, "/v1/fs/")
	if isRetiredFSOperation(op) {
		writeErrorEnvelope(w, http.StatusGone, CodeEndpointRetired,
			fmt.Sprintf("fs %s was replaced by the upload session; restart the client", op), false,
			map[string]any{"replacement": "/v1/fs/upload"})
		return
	}
	// A long operation is durable through its handle, not through the
	// per-call write-operation record: replay belongs to the handle store so
	// the second request can answer "already accepted/running".
	if asyncRequested(r) && (op == "remove" || op == "copy") {
		s.handleFSOperation(w, r, op)
		return
	}
	if isFSMutation(op) {
		s.handleFSMutation(w, r, op)
		return
	}
	s.handleFSOperation(w, r, op)
}

// FSUploadStatus is the resume view of one upload session: the accepted size,
// its mtime and whether an upload is still pending. Clients resume a chunk at
// Size instead of restarting the file.
type FSUploadStatus struct {
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time,omitempty"`
	IsDir   bool      `json:"is_dir,omitempty"`
	Pending bool      `json:"pending"`
}

// FSUploadResult is the outcome of one commit.
type FSUploadResult struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Pending bool   `json:"pending"`
}

// uploadOffsetMismatchError reports a chunk offset that does not equal the
// bytes already accepted, so the caller can resume from Accepted.
type uploadOffsetMismatchError struct {
	offset   int64
	accepted int64
}

func (e *uploadOffsetMismatchError) Error() string {
	return fmt.Sprintf("upload offset %d does not match the accepted size %d", e.offset, e.accepted)
}

// handleFSUpload accepts one chunk of a resumable upload. Publication only
// happens on the commit endpoint; a chunk that succeeds is durable but not
// visible as a complete file.
func (s *CommandServer) handleFSUpload(w http.ResponseWriter, r *http.Request) {
	if s.fs == nil {
		writeUnavailable(w, "filesystem service unavailable")
		return
	}
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	path, err := fsQueryPath(r)
	if err != nil {
		writeBadRequest(w, err.Error())
		return
	}
	rawOffset := strings.TrimSpace(r.URL.Query().Get("offset"))
	if rawOffset == "" {
		writeBadRequest(w, "missing offset")
		return
	}
	offset, err := strconv.ParseInt(rawOffset, 10, 64)
	if err != nil || offset < 0 {
		writeBadRequest(w, "offset must be a non-negative integer")
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, MaxWriteBytes+1))
	if err != nil {
		writeBadRequest(w, err.Error())
		return
	}
	if len(data) > MaxWriteBytes {
		writeBadRequest(w, fmt.Sprintf("upload chunk exceeds %d bytes", MaxWriteBytes))
		return
	}
	sum := sha256.Sum256(data)
	intent := &mutationIntent{
		Kind:          "upload",
		Mount:         mutationMount(path),
		Path:          path,
		Offset:        &offset,
		Length:        int64(len(data)),
		ContentSHA256: hex.EncodeToString(sum[:]),
	}
	s.handleDurableMutation(w, r, "upload", intent, data, func(recorder *bufferedResponseWriter) {
		accepted, err := s.acceptUploadChunk(r.Context(), path, offset, data)
		if err != nil {
			var mismatch *uploadOffsetMismatchError
			if errors.As(err, &mismatch) {
				writeErrorEnvelope(recorder, http.StatusConflict, CodeUploadOffsetMismatch, err.Error(), false, map[string]any{
					"offset":   mismatch.offset,
					"accepted": mismatch.accepted,
				})
				return
			}
			writeFSError(recorder, err)
			return
		}
		writeJSON(recorder, map[string]any{"path": path, "offset": accepted, "accepted": accepted})
	})
}

// acceptUploadChunk writes one chunk at an explicit offset. Offset zero
// creates or restarts the path; every other offset must equal the accepted
// size, so a resumed upload cannot leave a gap or interleave with a second
// writer unnoticed.
func (s *CommandServer) acceptUploadChunk(ctx context.Context, path string, offset int64, data []byte) (int64, error) {
	accepted := int64(0)
	if offset == 0 {
		if err := s.fs.Create(ctx, path); err != nil {
			return 0, err
		}
	} else {
		entry, err := s.fs.Stat(ctx, path)
		if errors.Is(err, drive.ErrNotFound) {
			return 0, &uploadOffsetMismatchError{offset: offset, accepted: 0}
		}
		if err != nil {
			return 0, err
		}
		if entry.IsDir {
			return 0, fmt.Errorf("%w: %s is a directory", drive.ErrInvalidInput, path)
		}
		if entry.Size != offset {
			return 0, &uploadOffsetMismatchError{offset: offset, accepted: entry.Size}
		}
		accepted = entry.Size
	}
	written, err := s.fs.WriteAt(ctx, path, offset, data)
	if err != nil {
		return 0, err
	}
	return accepted + int64(written), nil
}

// handleFSUploadCommit publishes the accumulated bytes. Commit is idempotent:
// flushing an already published path is a no-op, so a retry after a lost
// response cannot create a second upload.
func (s *CommandServer) handleFSUploadCommit(w http.ResponseWriter, r *http.Request) {
	if s.fs == nil {
		writeUnavailable(w, "filesystem service unavailable")
		return
	}
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	path, err := fsQueryPath(r)
	if err != nil {
		writeBadRequest(w, err.Error())
		return
	}
	wait := false
	if raw := strings.TrimSpace(r.URL.Query().Get("wait")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeBadRequest(w, "wait must be a boolean")
			return
		}
		wait = parsed
	}
	if err := s.fs.Flush(r.Context(), path); err != nil {
		writeFSError(w, err)
		return
	}
	if wait {
		if err := s.fs.WaitPath(r.Context(), path, 30*time.Second); err != nil {
			writeFSError(w, err)
			return
		}
	}
	entry, err := s.fs.Stat(r.Context(), path)
	if err != nil {
		writeFSError(w, err)
		return
	}
	writeJSON(w, FSUploadResult{Path: path, Size: entry.Size, Pending: s.uploadPending(r.Context(), path)})
}

// handleFSUploadStatus supports resume by reporting the accepted size.
func (s *CommandServer) handleFSUploadStatus(w http.ResponseWriter, r *http.Request) {
	if s.fs == nil {
		writeUnavailable(w, "filesystem service unavailable")
		return
	}
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	path, err := fsQueryPath(r)
	if err != nil {
		writeBadRequest(w, err.Error())
		return
	}
	entry, err := s.fs.Stat(r.Context(), path)
	if err != nil {
		writeFSError(w, err)
		return
	}
	writeJSON(w, FSUploadStatus{
		Path:    path,
		Size:    entry.Size,
		ModTime: entry.ModTime,
		IsDir:   entry.IsDir,
		Pending: s.uploadPending(r.Context(), path),
	})
}

// uploadPending reports whether the path still has staged upload work. It is
// best-effort: a failed listing must not turn a successful chunk or commit
// into an error, so the caller simply reports no known pending work.
func (s *CommandServer) uploadPending(ctx context.Context, path string) bool {
	uploads, err := s.fs.PendingUploads(ctx)
	if err != nil {
		return false
	}
	for _, upload := range uploads {
		if upload.Path == path {
			return true
		}
	}
	return false
}

// isRetiredFSOperation reports routes that the upload session replaced. They
// answer 410 for one minor so old clients fail with a clear restart message
// instead of silently retrying a removed write path.
func isRetiredFSOperation(op string) bool {
	switch op {
	case "create", "write", "flush":
		return true
	}
	return false
}

// isFSMutation reports whether op writes through the owner filesystem and thus
// takes an optional idempotency key.
func isFSMutation(op string) bool {
	switch op {
	case "mkdir", "setmodtime", "remove", "rename", "truncate", "copy":
		return true
	}
	return false
}

func (s *CommandServer) handleFSOperation(w http.ResponseWriter, r *http.Request, op string) {
	switch op {
	case "stat":
		s.handleFSStat(w, r)
	case "list":
		s.handleFSList(w, r)
	case "read":
		s.handleFSRead(w, r)
	case "remove":
		s.handleFSRemove(w, r)
	case "mkdir":
		s.handleFSMkdir(w, r)
	case "setmodtime":
		s.handleFSSetModTime(w, r)
	case "rename":
		s.handleFSRename(w, r)
	case "truncate":
		s.handleFSTruncate(w, r)
	case "invalidate":
		s.handleFSInvalidate(w, r)
	case "copy":
		s.handleFSCopy(w, r)
	case "space":
		s.handleFSSpace(w, r)
	case "spaces":
		s.handleFSMountSpaces(w, r)
	case "pending":
		s.handleFSPendingUploads(w, r)
	case "wait":
		s.handleFSWait(w, r)
	case "idle":
		s.handleFSIdle(w, r)
	case "resolve":
		s.handleFSResolve(w, r)
	default:
		writeNotFound(w, "unknown filesystem operation")
	}
}

func fsQueryPath(r *http.Request) (string, error) {
	value := r.URL.Query().Get("path")
	if value == "" {
		return "", errors.New("missing path")
	}
	if decoded, err := url.PathUnescape(value); err == nil {
		value = decoded
	}
	return value, nil
}

func (s *CommandServer) handleFSStat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	path, err := fsQueryPath(r)
	if err != nil {
		writeBadRequest(w, err.Error())
		return
	}
	entry, err := s.fs.Stat(r.Context(), path)
	if err != nil {
		writeFSError(w, err)
		return
	}
	writeJSON(w, entry)
}

func (s *CommandServer) handleFSCopy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	var req FSCopyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeBadRequest(w, err.Error())
		return
	}
	if asyncRequested(r) {
		if !req.Recursive {
			writeErrorEnvelope(w, http.StatusBadRequest, CodeAsyncRequiresRecursive, "async copy requires recursive=true", false, nil)
			return
		}
		handle, replayed, err := s.startLongOperation(r.Context(), r, LongOperationRequest{
			Kind:        "copy",
			Path:        req.Source,
			Destination: req.Destination,
			Recursive:   true,
			Overwrite:   req.Force,
		})
		if err != nil {
			writeLongOperationError(w, err)
			return
		}
		writeLongOperationStarted(w, handle, replayed)
		return
	}
	result, err := s.fs.Copy(r.Context(), req)
	if err != nil {
		writeFSError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(result)
}

func (s *CommandServer) handleFSList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	path, err := fsQueryPath(r)
	if err != nil {
		writeBadRequest(w, err.Error())
		return
	}
	entries, err := s.fs.List(r.Context(), path)
	if err != nil {
		writeFSError(w, err)
		return
	}
	if entries == nil {
		entries = []FSEntry{}
	}
	writeJSON(w, map[string]any{"path": path, "entries": entries})
}

func (s *CommandServer) handleFSRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	path, err := fsQueryPath(r)
	if err != nil {
		writeBadRequest(w, err.Error())
		return
	}
	offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	size, _ := strconv.ParseInt(r.URL.Query().Get("size"), 10, 64)
	raw := r.URL.Query().Get("raw") == "1"
	stream, err := s.fs.ReadStream(r.Context(), path, offset, size, raw)
	if err != nil {
		writeFSError(w, err)
		return
	}
	defer stream.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = io.Copy(w, stream)
}

type fsPathRequest struct {
	Path string `json:"path"`
}

type fsRemoveRequest struct {
	Path string `json:"path"`
	Dir  bool   `json:"dir,omitempty"`
}

type fsRenameRequest struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
}

type fsTruncateRequest struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type fsSetModTimeRequest struct {
	Path    string    `json:"path"`
	ModTime time.Time `json:"mod_time"`
}

func (s *CommandServer) handleFSSetModTime(w http.ResponseWriter, r *http.Request) {
	var req fsSetModTimeRequest
	if !writeFSRequest(w, r, &req) {
		return
	}
	if req.Path == "" || req.ModTime.IsZero() {
		writeBadRequest(w, "path and mod_time are required")
		return
	}
	if err := s.fs.SetModTime(r.Context(), req.Path, req.ModTime); err != nil {
		writeFSError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func writeFSRequest(w http.ResponseWriter, r *http.Request, value any) bool {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return false
	}
	if err := json.NewDecoder(r.Body).Decode(value); err != nil {
		writeBadRequest(w, "invalid request: "+err.Error())
		return false
	}
	return true
}

func (s *CommandServer) handleFSRemove(w http.ResponseWriter, r *http.Request) {
	var req fsRemoveRequest
	if !writeFSRequest(w, r, &req) {
		return
	}
	if req.Path == "" {
		writeBadRequest(w, "missing path")
		return
	}
	if asyncRequested(r) {
		if !req.Dir {
			writeErrorEnvelope(w, http.StatusBadRequest, CodeAsyncRequiresRecursive, "async remove requires recursive=true", false, nil)
			return
		}
		handle, replayed, err := s.startLongOperation(r.Context(), r, LongOperationRequest{Kind: "remove", Path: req.Path, Recursive: true})
		if err != nil {
			writeLongOperationError(w, err)
			return
		}
		writeLongOperationStarted(w, handle, replayed)
		return
	}
	if err := s.fs.Remove(r.Context(), req.Path, req.Dir); err != nil {
		writeFSError(w, err)
		return
	}
	writeJSON(w, map[string]any{"path": req.Path, "ok": true})
}

func (s *CommandServer) handleFSRename(w http.ResponseWriter, r *http.Request) {
	var req fsRenameRequest
	if !writeFSRequest(w, r, &req) {
		return
	}
	if req.Source == "" || req.Destination == "" {
		writeBadRequest(w, "missing source or destination")
		return
	}
	if err := s.fs.Rename(r.Context(), req.Source, req.Destination); err != nil {
		writeFSError(w, err)
		return
	}
	writeJSON(w, map[string]any{"source": req.Source, "destination": req.Destination, "ok": true})
}

func (s *CommandServer) handleFSTruncate(w http.ResponseWriter, r *http.Request) {
	var req fsTruncateRequest
	if !writeFSRequest(w, r, &req) {
		return
	}
	if req.Path == "" {
		writeBadRequest(w, "missing path")
		return
	}
	if err := s.fs.Truncate(r.Context(), req.Path, req.Size); err != nil {
		writeFSError(w, err)
		return
	}
	writeJSON(w, map[string]any{"path": req.Path, "ok": true})
}

func (s *CommandServer) handleFSMkdir(w http.ResponseWriter, r *http.Request) {
	var req fsPathRequest
	if !writeFSRequest(w, r, &req) {
		return
	}
	if req.Path == "" {
		writeBadRequest(w, "missing path")
		return
	}
	entry, err := s.fs.Mkdir(r.Context(), req.Path)
	if err != nil {
		writeFSError(w, err)
		return
	}
	writeJSON(w, entry)
}

func (s *CommandServer) handleFSInvalidate(w http.ResponseWriter, r *http.Request) {
	var req fsPathRequest
	if !writeFSRequest(w, r, &req) {
		return
	}
	if req.Path == "" {
		writeBadRequest(w, "missing path")
		return
	}
	if err := s.fs.InvalidateList(r.Context(), req.Path); err != nil {
		writeFSError(w, err)
		return
	}
	writeJSON(w, map[string]any{"invalidated": req.Path})
}

func (s *CommandServer) handleFSWait(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path      string `json:"path"`
		TimeoutMS int64  `json:"timeout_ms"`
	}
	if !writeFSRequest(w, r, &req) {
		return
	}
	if req.Path == "" {
		writeBadRequest(w, "missing path")
		return
	}
	timeout := time.Duration(req.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if err := s.fs.WaitPath(r.Context(), req.Path, timeout); err != nil {
		writeFSError(w, err)
		return
	}
	writeJSON(w, map[string]any{"path": req.Path, "settled": true})
}

func (s *CommandServer) handleFSResolve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	if s.fs == nil {
		writeUnavailable(w, "fs service unavailable")
		return
	}
	path, err := fsQueryPath(r)
	if err != nil {
		writeBadRequest(w, err.Error())
		return
	}
	info, err := s.fs.Resolve(r.Context(), path)
	if err != nil {
		writeFSError(w, err)
		return
	}
	writeJSON(w, info)
}

func (s *CommandServer) handleFSIdle(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TimeoutMS int64 `json:"timeout_ms"`
	}
	if !writeFSRequest(w, r, &req) {
		return
	}
	if err := s.fs.WaitIdle(r.Context(), time.Duration(req.TimeoutMS)*time.Millisecond); err != nil {
		writeFSError(w, err)
		return
	}
	writeJSON(w, map[string]any{"idle": true})
}

func (s *CommandServer) handleFSSpace(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	space, err := s.fs.Space(r.Context())
	if err != nil {
		writeFSError(w, err)
		return
	}
	writeJSON(w, space)
}

func (s *CommandServer) handleFSMountSpaces(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	mounts, err := s.fs.MountSpaces(r.Context())
	if err != nil {
		writeFSError(w, err)
		return
	}
	if mounts == nil {
		mounts = []FSMountSpace{}
	}
	writeJSON(w, map[string]any{"mounts": mounts})
}

func (s *CommandServer) handleFSPendingUploads(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	pending, err := s.fs.PendingUploads(r.Context())
	if err != nil {
		writeFSError(w, err)
		return
	}
	if pending == nil {
		pending = []vfs.PendingUpload{}
	}
	writeJSON(w, map[string]any{"pending": pending})
}

// --- client side -----------------------------------------------------------

// FSStat returns metadata for one Core path.
func (c *Client) FSStat(ctx context.Context, path string) (FSEntry, error) {
	body, err := c.Get(ctx, "/v1/fs/stat?path="+url.QueryEscape(path))
	if err != nil {
		return FSEntry{}, err
	}
	var entry FSEntry
	if err := json.Unmarshal(body, &entry); err != nil {
		return FSEntry{}, fmt.Errorf("control: decode fs stat: %w", err)
	}
	return entry, nil
}

// FSList lists one Core directory.
func (c *Client) FSList(ctx context.Context, path string) ([]FSEntry, error) {
	body, err := c.Get(ctx, "/v1/fs/list?path="+url.QueryEscape(path))
	if err != nil {
		return nil, err
	}
	var result struct {
		Entries []FSEntry `json:"entries"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("control: decode fs list: %w", err)
	}
	return result.Entries, nil
}

// FSReadStream opens a streaming read of a Core file range. A size of zero
// means "until EOF"; raw requests backend bytes without decryption.
func (c *Client) FSReadStream(ctx context.Context, path string, offset, size int64, raw bool) (io.ReadCloser, error) {
	query := url.Values{}
	query.Set("path", path)
	query.Set("offset", strconv.FormatInt(offset, 10))
	query.Set("size", strconv.FormatInt(size, 10))
	if raw {
		query.Set("raw", "1")
	}
	return c.OpenStream(ctx, "/v1/fs/read?"+query.Encode())
}

// FSRead reads a bounded range of a Core file into memory.
func (c *Client) FSRead(ctx context.Context, path string, offset, size int64) ([]byte, error) {
	stream, err := c.FSReadStream(ctx, path, offset, size, false)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	return io.ReadAll(stream)
}

// FSSpace reports aggregate capacity of the Core filesystem.
func (c *Client) FSSpace(ctx context.Context) (FSSpace, error) {
	body, err := c.Get(ctx, "/v1/fs/space")
	if err != nil {
		return FSSpace{}, err
	}
	var space FSSpace
	if err := json.Unmarshal(body, &space); err != nil {
		return FSSpace{}, fmt.Errorf("control: decode fs space: %w", err)
	}
	return space, nil
}

// FSMountSpaces reports per-mount capacity breakdown.
func (c *Client) FSMountSpaces(ctx context.Context) ([]FSMountSpace, error) {
	body, err := c.Get(ctx, "/v1/fs/spaces")
	if err != nil {
		return nil, err
	}
	var payload struct {
		Mounts []FSMountSpace `json:"mounts"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("control: decode fs spaces: %w", err)
	}
	return payload.Mounts, nil
}

// FSPendingUploads lists uploads staged but not yet committed.
func (c *Client) FSPendingUploads(ctx context.Context) ([]vfs.PendingUpload, error) {
	body, err := c.Get(ctx, "/v1/fs/pending")
	if err != nil {
		return nil, err
	}
	var payload struct {
		Pending []vfs.PendingUpload `json:"pending"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("control: decode fs pending: %w", err)
	}
	return payload.Pending, nil
}

// FSCopy runs a direct backend-to-backend copy on the Core and returns the
// driver_copy result document.
func (c *Client) FSCopy(ctx context.Context, req FSCopyRequest) (json.RawMessage, error) {
	return c.PostJSON(ctx, "/v1/fs/copy", req)
}

// FSUploadChunk sends one resumable-upload chunk and returns the accepted
// byte count. The caller supplies a stable operation id through the context so
// a retried chunk replays instead of writing twice.
func (c *Client) FSUploadChunk(ctx context.Context, path string, offset int64, data []byte) (int64, error) {
	body, err := c.PostBytes(ctx, "/v1/fs/upload?path="+url.QueryEscape(path)+"&offset="+strconv.FormatInt(offset, 10), data)
	if err != nil {
		return 0, err
	}
	var result struct {
		Accepted int64 `json:"accepted"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return 0, fmt.Errorf("control: decode fs upload: %w", err)
	}
	return result.Accepted, nil
}

// FSUploadCommit publishes an upload and optionally waits for the resulting
// remote work to settle.
func (c *Client) FSUploadCommit(ctx context.Context, path string, wait bool) (FSUploadResult, error) {
	body, err := c.PostJSON(ctx, "/v1/fs/upload/commit?path="+url.QueryEscape(path)+"&wait="+strconv.FormatBool(wait), struct{}{})
	if err != nil {
		return FSUploadResult{}, err
	}
	var result FSUploadResult
	if err := json.Unmarshal(body, &result); err != nil {
		return FSUploadResult{}, fmt.Errorf("control: decode fs upload commit: %w", err)
	}
	return result, nil
}

// FSUploadStatus reports the accepted size for resuming an interrupted upload.
func (c *Client) FSUploadStatus(ctx context.Context, path string) (FSUploadStatus, error) {
	body, err := c.Get(ctx, "/v1/fs/upload/status?path="+url.QueryEscape(path))
	if err != nil {
		return FSUploadStatus{}, err
	}
	var status FSUploadStatus
	if err := json.Unmarshal(body, &status); err != nil {
		return FSUploadStatus{}, fmt.Errorf("control: decode fs upload status: %w", err)
	}
	return status, nil
}

// FSMkdir creates a directory on the Core.
func (c *Client) FSMkdir(ctx context.Context, path string) (FSEntry, error) {
	body, err := c.PostJSON(ctx, "/v1/fs/mkdir", fsPathRequest{Path: path})
	if err != nil {
		return FSEntry{}, err
	}
	var entry FSEntry
	if err := json.Unmarshal(body, &entry); err != nil {
		return FSEntry{}, fmt.Errorf("control: decode fs mkdir: %w", err)
	}
	return entry, nil
}

// FSRemove removes a file or directory on the Core.
func (c *Client) FSRemove(ctx context.Context, path string, dir bool) error {
	return c.fsPost(ctx, "/v1/fs/remove", fsRemoveRequest{Path: path, Dir: dir})
}

// FSRename renames a path on the Core.
func (c *Client) FSRename(ctx context.Context, source, destination string) error {
	return c.fsPost(ctx, "/v1/fs/rename", fsRenameRequest{Source: source, Destination: destination})
}

// FSTruncate resizes a file on the Core.
func (c *Client) FSTruncate(ctx context.Context, path string, size int64) error {
	return c.fsPost(ctx, "/v1/fs/truncate", fsTruncateRequest{Path: path, Size: size})
}

// FSSetModTime stamps a file's mtime through the owner data plane.
func (c *Client) FSSetModTime(ctx context.Context, path string, modTime time.Time) error {
	return c.fsPost(ctx, "/v1/fs/setmodtime", fsSetModTimeRequest{Path: path, ModTime: modTime})
}

// FSWaitPath waits until the Core reports no pending work for path.
// FSInvalidateList drops cached directory listings for path.
func (c *Client) FSInvalidateList(ctx context.Context, path string) error {
	_, err := c.PostJSON(ctx, "/v1/fs/invalidate", fsPathRequest{Path: path})
	return err
}

func (c *Client) FSWaitPath(ctx context.Context, path string, timeout time.Duration) error {
	return c.fsPost(ctx, "/v1/fs/wait", map[string]any{"path": path, "timeout_ms": timeout.Milliseconds()})
}

// FSWaitIdle waits until the whole owner filesystem settles.
func (c *Client) FSWaitIdle(ctx context.Context, timeout time.Duration) error {
	return c.fsPost(ctx, "/v1/fs/idle", map[string]any{"timeout_ms": timeout.Milliseconds()})
}

func (c *Client) fsPost(ctx context.Context, path string, value any) error {
	_, err := c.PostJSON(ctx, path, value)
	return err
}

// PostBytes sends a raw body to a mutable control endpoint.
func (c *Client) PostBytes(ctx context.Context, path string, data []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url(path), strings.NewReader(string(data)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if id := operationID(ctx); id != "" {
		req.Header.Set(OperationIDHeader, id)
	}
	return c.do(req, path)
}

// FSRemoveAsync starts a recursive remove as a long operation and returns its
// durable handle. The caller supplies a stable operation id through the context
// to make retries replay the same handle.
func (c *Client) FSRemoveAsync(ctx context.Context, path string) (OperationHandleView, error) {
	var out OperationHandleView
	body, err := c.PostJSON(ctx, "/v1/fs/remove?async=true", fsRemoveRequest{Path: path, Dir: true})
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("control: decode operation handle: %w", err)
	}
	return out, nil
}

// FSCopyAsync starts a recursive copy as a long operation and returns its
// durable handle.
func (c *Client) FSCopyAsync(ctx context.Context, req FSCopyRequest) (OperationHandleView, error) {
	var out OperationHandleView
	body, err := c.PostJSON(ctx, "/v1/fs/copy?async=true", req)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("control: decode operation handle: %w", err)
	}
	return out, nil
}
