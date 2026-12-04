package fs

import (
	"context"
	"io"
	"os"

	"github.com/yinzhenyu/qrypt/pkg/vfs"
)

func put(ctx context.Context, fs vfs.Writer, localPath, remotePath string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	return putReader(ctx, fs, f, remotePath)
}

// uploadCommitter publishes a completed chunk stream through the session
// commit route. Clients that only expose vfs.Writer fall back to Flush. It is
// checked separately from vfs.UploadWriter because in-process filesystems keep
// Flush as their commit step.
type uploadCommitter interface {
	UploadCommit(ctx context.Context, path string, wait bool) error
}

func putReader(ctx context.Context, fs vfs.Writer, reader io.Reader, remotePath string) error {
	if uploader, ok := fs.(vfs.UploadWriter); ok {
		if _, err := uploader.Upload(ctx, remotePath, 0, reader); err != nil {
			return err
		}
		if committer, ok := fs.(uploadCommitter); ok {
			return committer.UploadCommit(ctx, remotePath, false)
		}
		return fs.Flush(ctx, remotePath)
	}
	if err := fs.Create(ctx, remotePath); err != nil {
		return err
	}
	buf := make([]byte, 256*1024)
	var off int64
	for {
		n, readErr := reader.Read(buf)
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
	if err := fs.Flush(ctx, remotePath); err != nil {
		return err
	}
	return nil
}
