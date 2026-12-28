//go:build windows

package durable

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

// moveFlags are the MoveFileEx flags for a rename.
//
// MOVEFILE_WRITE_THROUGH asks the call to return only once the rename is on
// disk. Microsoft documents that promise in so many words only for a move done
// as a copy and a delete; for a rename on one volume it is what the flag is
// believed to do, not what was measured. The content behind the name was
// flushed before, which is what keeps it from coming back zeroed either way.
// Without MOVEFILE_REPLACE_EXISTING the call fails when the name is taken,
// which is what CreateFile needs.
func moveFlags(replace bool) uint32 {
	flags := uint32(windows.MOVEFILE_WRITE_THROUGH)
	if replace {
		flags |= windows.MOVEFILE_REPLACE_EXISTING
	}
	return flags
}

// moveFileEx is the system call, here so a test can see the flags it gets. A
// test that swaps it must not run in parallel with any other test of this
// package, and none of them do.
var moveFileEx = windows.MoveFileEx

// move renames from to to. The paths go to MoveFileEx as they are, which is
// what os.Rename does too on a Windows that allows long paths.
func move(from, to string, replace bool) error {
	f, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	t, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	if err := moveFileEx(f, t, moveFlags(replace)); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

// syncDir has nothing to do here. MOVEFILE_WRITE_THROUGH already waited for
// the name, and Windows cannot flush a folder opened the way os.Open opens it.
func syncDir(string) error { return nil }

// Transient reports whether err is Windows refusing a file for a moment
// because another process has it open, rather than for a reason that a retry
// will not change.
//
// Two shapes reach us. Replacing a file somebody has open comes back as access
// denied, which surfaces as fs.ErrPermission. Opening a file while another
// process is in the middle of replacing it comes back as a sharing violation,
// which has no portable equivalent at all.
func Transient(err error) bool {
	return errors.Is(err, fs.ErrPermission) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
