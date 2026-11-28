//go:build !windows

package workspace

// transientFileError is always false outside Windows. Renaming over an open
// file and opening a file that is being replaced are both allowed there, so a
// refusal means something a retry will not fix.
func transientFileError(error) bool { return false }
