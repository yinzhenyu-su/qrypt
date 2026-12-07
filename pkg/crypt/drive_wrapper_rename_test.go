package crypt

import (
	"context"
	"errors"
	"testing"

	"github.com/yinzhenyu/qrypt/pkg/drive"
)

// backendEchoDriver mimics a real backend: it only ever sees encrypted names,
// echoes back the name it was given for a rename, and reports its own name for
// an object on a move.
type backendEchoDriver struct {
	writableRawDriver
	backendName string // the name the backend knows the object by
	renameName  string // the name a rename was asked to use
}

func (d *backendEchoDriver) Rename(_ context.Context, entry drive.Entry, newName string) (drive.Entry, error) {
	d.renameName = newName
	entry.Name = newName
	return entry, nil
}

func (d *backendEchoDriver) Move(_ context.Context, entry drive.Entry, dstParentID string) (drive.Entry, error) {
	entry.Name = d.backendName
	entry.ParentID = dstParentID
	return entry, nil
}

// The wrapper's return contract, held by PutSource / Mkdir / List: callers get
// entries named in their own vocabulary, with the backend name reachable
// through Extra. Rename and Move used to return the backend's entry verbatim,
// which leaked a ciphertext name into the view and surfaced in the mount as a
// file nobody could address.
func TestWrapperRenameAndMoveReturnPlaintextNames(t *testing.T) {
	t.Parallel()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	raw := &backendEchoDriver{}
	raw.backendName = cp.EncryptSegment("plain.txt")
	driver := NewDriver(raw, cp, DriverOptions{})
	ctx := context.Background()

	renamed, err := driver.Rename(ctx, drive.Entry{ID: "id-1", Name: "old.txt"}, "plain.txt")
	if err != nil {
		t.Fatal(err)
	}
	if raw.renameName == "plain.txt" {
		t.Fatal("the backend should be given the encrypted name, not the plaintext one")
	}
	if renamed.Name != "plain.txt" {
		t.Fatalf("Rename returned Name=%q, want the plaintext name", renamed.Name)
	}
	remoteName, ok := drive.EntryRemoteName(renamed)
	if !ok || remoteName != raw.renameName {
		t.Fatalf("Rename remote name = %q (ok=%v), want the encrypted name %q", remoteName, ok, raw.renameName)
	}

	moved, err := driver.Move(ctx, drive.Entry{ID: "id-2", Name: "plain.txt"}, "dst-parent")
	if err != nil {
		t.Fatal(err)
	}
	if moved.Name != "plain.txt" {
		t.Fatalf("Move returned Name=%q, want the plaintext name", moved.Name)
	}
	if moved.ParentID != "dst-parent" {
		t.Fatalf("Move returned ParentID=%q, want dst-parent", moved.ParentID)
	}
	movedRemote, ok := drive.EntryRemoteName(moved)
	if !ok || movedRemote != raw.backendName {
		t.Fatalf("Move remote name = %q (ok=%v), want the backend name %q", movedRemote, ok, raw.backendName)
	}
}

// providerRenamingDriver mimics a provider that appends a conflict suffix to
// the stored name when the target name already exists remotely, while echoing
// the requested name in the response body.
type providerRenamingDriver struct {
	sourceWritableRawDriver
	removed []drive.Entry
}

func (d *providerRenamingDriver) PutSource(_ context.Context, req drive.UploadRequest) (drive.Entry, error) {
	return drive.Entry{ID: "renamed-id", ParentID: req.ParentID, Name: req.Name + " (1)", Size: req.Source.Size()}, nil
}

func (d *providerRenamingDriver) Remove(_ context.Context, entry drive.Entry) error {
	d.removed = append(d.removed, entry)
	return nil
}

// A provider that stores the object under a different name must not be
// accepted: the wrapper would record a plaintext name the backend does not
// use, and a later list would decode the suffixed ciphertext into a second
// entry with the same name (a duplicate/ghost). The wrapper rolls the object
// back and reports a conflict so the caller retries through replacement.
func TestWrapperPutSourceRejectsProviderRenamedObject(t *testing.T) {
	t.Parallel()
	cp, err := NewRcloneCipher("password", "salt")
	if err != nil {
		t.Fatal(err)
	}
	raw := &providerRenamingDriver{}
	driver := NewDriver(raw, cp, DriverOptions{})
	_, err = driver.PutSource(context.Background(), drive.UploadRequest{
		ParentID: "parent",
		Name:     "plain.txt",
		Source:   drive.NewBytesReadOnlyFileSource([]byte("data")),
	})
	if err == nil {
		t.Fatal("PutSource accepted an object stored under a provider-adjusted name")
	}
	if !errors.Is(err, drive.ErrConflict) {
		t.Fatalf("PutSource error = %v, want drive.ErrConflict", err)
	}
	if len(raw.removed) != 1 || raw.removed[0].ID != "renamed-id" {
		t.Fatalf("removed = %+v, want the renamed object rolled back", raw.removed)
	}
}
