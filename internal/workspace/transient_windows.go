//go:build windows

package workspace

import (
	"errors"
	"io/fs"

	"golang.org/x/sys/windows"
)

// transientFileError reports whether err is Windows refusing a file for a
// moment because another process has it open, rather than for a reason that a
// retry will not change.
//
// Two shapes reach us. Replacing a file somebody has open comes back as access
// denied, which surfaces as fs.ErrPermission. Opening a file while another
// process is in the middle of replacing it comes back as a sharing violation,
// which has no portable equivalent at all.
func transientFileError(err error) bool {
	return errors.Is(err, fs.ErrPermission) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
