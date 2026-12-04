package sync

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/yinzhenyu/qrypt/pkg/util"
	"github.com/yinzhenyu/qrypt/pkg/vfs"
)

// uploadCommitter publishes a completed chunk stream. Clients backed by the
// Core data plane implement it through the upload commit route; in-process
// filesystems keep Flush as their commit step.
type uploadCommitter interface {
	UploadCommit(ctx context.Context, path string, wait bool) error
}

// tryUpload streams through the upload session when the filesystem exposes it.
// It reports handled=false so callers keep the create/write/flush fallback for
// drivers and test doubles that only implement vfs.Writer.
func tryUpload(ctx context.Context, fs any, reader io.Reader, remotePath string) (handled bool, err error) {
	uploader, ok := fs.(vfs.UploadWriter)
	if !ok {
		return false, nil
	}
	if _, err := uploader.Upload(ctx, remotePath, 0, reader); err != nil {
		return true, err
	}
	if committer, ok := fs.(uploadCommitter); ok {
		return true, committer.UploadCommit(ctx, remotePath, false)
	}
	writer, ok := fs.(vfs.Writer)
	if !ok {
		return true, fmt.Errorf("sync: filesystem supports upload sessions but not flush")
	}
	return true, writer.Flush(ctx, remotePath)
}

// PutFile uploads a local file into the VFS (upload session, or create/stream/flush
// fallback for filesystems without one).
func PutFile(ctx context.Context, fs vfs.Writer, localPath, remotePath string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	if handled, err := tryUpload(ctx, fs, f, remotePath); handled {
		return err
	}
	if err := fs.Create(ctx, remotePath); err != nil {
		return err
	}
	buf := make([]byte, 256*1024)
	var off int64
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			written, err := fs.WriteAt(ctx, remotePath, buf[:n], off)
			if err != nil {
				return err
			}
			off += int64(written)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	return fs.Flush(ctx, remotePath)
}

// GetFile downloads a VFS file to a local path with an atomic replace. It
// prefers the streaming surface (bounded memory) and falls back to Read for
// filesystems that only buffer whole files.
func GetFile(ctx context.Context, fs vfs.Reader, remotePath, localPath string) error {
	return util.WriteAtomic(localPath, ".qrypt-sync-*", 0o644, true, func(out *os.File) error {
		var rc io.ReadCloser
		var err error
		if streamer, ok := fs.(vfs.StreamReader); ok {
			rc, err = streamer.ReadStream(ctx, remotePath)
		} else {
			rc, err = fs.Read(ctx, remotePath, 0, 0)
		}
		if err != nil {
			return err
		}
		defer rc.Close()
		_, err = io.Copy(out, rc)
		return err
	})
}
