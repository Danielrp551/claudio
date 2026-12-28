//go:build !windows

package durable

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// move renames from to to. When the name must not be replaced, a hard link
// does the job, because unlike a rename it fails when the name is taken.
func move(from, to string, replace bool) error {
	if replace {
		return os.Rename(from, to)
	}

	err := os.Link(from, to)
	if err == nil {
		// The temporary name goes. If it cannot, it is a dot file with the
		// same content beside the real one, which harms nobody.
		_ = os.Remove(from)
		return nil
	}
	if errors.Is(err, fs.ErrExist) || !noLinks(err) {
		return err
	}

	// A file system without hard links. Looking first and renaming after leaves
	// a moment in which two first starts could both pass, which is the very case
	// the link is for. So this is the fallback, not the way.
	if _, serr := os.Lstat(to); serr == nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: fs.ErrExist}
	}
	return os.Rename(from, to)
}

// noLinks reports whether a link failed because the file system has no hard
// links at all.
func noLinks(err error) bool {
	return errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, errors.ErrUnsupported)
}

// syncDir flushes a folder, so the names in it reach the disk as well as the
// files they point at.
//
// Some file systems, network and user space ones among them, do not flush
// folders at all and say so. That is a limit of the place, not a failure of the
// write, so it is not reported.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("opening the folder: %w", err)
	}
	// Closing a folder opened only to flush it changes nothing either way.
	defer func() { _ = d.Close() }()

	if err := d.Sync(); err != nil && !cannotSyncFolders(err) {
		return fmt.Errorf("flushing the folder: %w", err)
	}
	return nil
}

func cannotSyncFolders(err error) bool {
	return errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, errors.ErrUnsupported)
}

// Transient is always false outside Windows. Renaming over an open file and
// opening a file that is being replaced are both allowed there, so a refusal
// means something a retry will not fix.
func Transient(error) bool { return false }
