//go:build !windows

package durable

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestATakenNameSaysItExists(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, p := range []string{from, to} {
		if err := WriteFile(p, []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := move(from, to, false); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("got %v, want an error matching fs.ErrExist", err)
	}
	if _, err := os.Stat(from); err != nil {
		t.Fatalf("a refused create removed its source: %v", err)
	}
}

func TestACreatingMoveLeavesNoSecondName(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, ".a.tmp-1"), filepath.Join(dir, "a")
	if err := WriteFile(from, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := move(from, to, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(from); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the temporary name is still there: %v", err)
	}
}

func TestAFolderThatCannotBeFlushedIsNotAFailure(t *testing.T) {
	for _, err := range []error{syscall.EINVAL, syscall.ENOTSUP, syscall.EOPNOTSUPP, errors.ErrUnsupported} {
		if !cannotSyncFolders(&os.PathError{Op: "sync", Path: "d", Err: err}) {
			t.Errorf("%v is reported as a failure to flush a folder", err)
		}
	}
	if cannotSyncFolders(syscall.EIO) {
		t.Error("an input and output error is taken for a folder that cannot be flushed")
	}
}

func TestTransientIsAlwaysFalseHere(t *testing.T) {
	if Transient(syscall.EACCES) {
		t.Fatal("a refusal is treated as momentary outside Windows")
	}
}
