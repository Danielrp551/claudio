// Package durable writes the files claudio keeps, so that a power cut leaves
// either the old content or the new one, and never a file of the right size
// that holds nothing.
//
// # Why this exists
//
// Writing a temporary file and renaming it over the old one keeps a reader from
// ever seeing half a file. That is all it does. The bytes can still be in the
// operating system's cache when the power goes, and NTFS then comes back with
// the new name and the new size, because its journal had those, and zero bytes
// where the data should be. That happened to a relay's store and to a
// connector's files six times on one laptop.
//
// The fix is the boring one. The file is flushed before the rename, and the
// rename is made to reach the disk too: on Windows by asking MoveFileEx to
// write through, elsewhere by flushing the folder that holds the name.
//
// Everything claudio keeps goes through here. A lint rule keeps it that way,
// because no test can see a missing flush without pulling the plug.
package durable

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

// ErrNotFlushed means the file was written, flushed and renamed, but the folder
// that holds its name could not be flushed afterwards.
//
// The new content is in place and a reader sees it. What is not certain is
// that, after a power cut, the name would not point at the previous version
// again. Callers treat this as written, because treating it as a failure would
// make them do the write a second time, and for a queue of messages a second
// time is a duplicate. Written says which errors these are.
var ErrNotFlushed = errors.New("durable: written, but the folder holding it could not be flushed to disk")

// Written reports whether err leaves the file written: no error, or one that
// only says the folder could not be flushed.
func Written(err error) bool {
	return err == nil || errors.Is(err, ErrNotFlushed)
}

// reporter receives every ErrNotFlushed as it happens, so a program with a log
// can say it even where the caller, rightly, carries on as if written. It is
// rare and worth seeing: a folder that refuses a flush for a reason other than
// not supporting one can be a disk that is failing.
var reporter atomic.Pointer[func(error)]

// ReportNotFlushed sets the function that hears about every ErrNotFlushed. A
// long running program calls it once, with its logger, at start.
func ReportNotFlushed(report func(error)) {
	reporter.Store(&report)
}

func notFlushed(path string, err error) error {
	wrapped := fmt.Errorf("%w: %s: %w", ErrNotFlushed, path, err)
	if r := reporter.Load(); r != nil && *r != nil {
		(*r)(wrapped)
	}
	return wrapped
}

// steps are the operations a write is made of, so a test can watch their order
// or make one of them fail without a global to swap out from under other tests.
type steps struct {
	sync    func(*os.File) error
	move    func(from, to string, replace bool) error
	syncDir func(dir string) error
}

// system is the real thing.
var system = steps{
	sync:    (*os.File).Sync,
	move:    move,
	syncDir: syncDir,
}

// WriteFile replaces the file at path with data, and returns once both the
// bytes and the name are on disk.
func WriteFile(path string, data []byte, perm fs.FileMode) error {
	return system.write(path, data, perm, true)
}

// CreateFile writes the file at path only if there is none, and returns an
// error matching fs.ErrExist if there is. It is for a file that must never be
// replaced once it exists, such as an identity: two programs creating one at
// the same moment end up agreeing on whichever landed first, and the other one
// reads it instead of keeping its own.
func CreateFile(path string, data []byte, perm fs.FileMode) error {
	return system.write(path, data, perm, false)
}

func (s steps) write(path string, data []byte, perm fs.FileMode, replace bool) error {
	dir := filepath.Dir(path)

	// A dot in front and the temporary marker at the end, so a folder another
	// program scans for its own files, as Claude Code does with *.json in its
	// sessions folder, never mistakes this for one of them.
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("durable: creating a temporary file beside %s: %w", path, err)
	}
	tmp := f.Name()

	if err := s.fill(f, data, perm); err != nil {
		_ = f.Close()
		os.Remove(tmp)
		return fmt.Errorf("durable: writing %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("durable: closing the temporary file for %s: %w", path, err)
	}

	// Only the rename is retried. The bytes are already on disk, and doing that
	// again would cost a flush for nothing.
	if err := Retry(func() error { return s.move(tmp, path, replace) }); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("durable: installing %s: %w", path, err)
	}

	// From here on the file is in place, so nothing is removed whatever happens.
	if err := s.syncDir(dir); err != nil {
		return notFlushed(path, err)
	}
	return nil
}

// fill writes the content, sets the permissions on the open file so the flush
// covers them too, and flushes.
func (s steps) fill(f *os.File, data []byte, perm fs.FileMode) error {
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Chmod(perm); err != nil {
		return err
	}
	return s.sync(f)
}

// MkdirAll creates dir and every missing folder above it, and flushes the
// folders that hold their names.
//
// A folder created on the first start is as easy to lose to a power cut as a
// file: its name lives in its parent, and the parent is a file the operating
// system writes back when it likes. Losing it takes everything written into it
// along.
//
// On Windows there is no folder to flush, and this creates the folders and
// nothing more. What keeps them there is the next write into them: its rename
// asks NTFS to write through, which commits its journal, and the journal holds
// the folders created before it. That is reasoned from how NTFS journals
// metadata, not measured.
func MkdirAll(dir string, perm fs.FileMode) error {
	return system.mkdirAll(dir, perm)
}

func (s steps) mkdirAll(dir string, perm fs.FileMode) error {
	dir = filepath.Clean(dir)

	// The folders that are not there yet, from dir upwards.
	var missing []string
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(d); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		missing = append(missing, d)
		if filepath.Dir(d) == d {
			break
		}
	}

	if err := os.MkdirAll(dir, perm); err != nil {
		return err
	}
	for _, d := range missing {
		parent := filepath.Dir(d)
		if err := s.syncDir(parent); err != nil {
			return notFlushed(parent, err)
		}
	}
	return nil
}

// SetAside moves a damaged file out of the way, under a name that says when it
// was found, and returns that name. Nothing is deleted: what was in it may still
// be worth looking at, and that is for a person to decide.
func SetAside(path string, now time.Time) (string, error) {
	return system.setAside(path, now)
}

func (s steps) setAside(path string, now time.Time) (string, error) {
	aside := path + ".damaged-" + now.UTC().Format("20060102T150405.000000000Z")
	if err := Retry(func() error { return s.move(path, aside, false) }); err != nil {
		return "", fmt.Errorf("durable: setting %s aside: %w", path, err)
	}
	// Outside Windows the move is a link and an unlink, and a failed unlink
	// leaves the damaged file where it was, with a copy beside it. That is not
	// set aside: the next write would go over the one in the way.
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("durable: setting %s aside: a copy was made at %s, but it is still in the way", path, aside)
	}
	// Best effort. The damaged file is out of the way either way, and a power
	// cut that brought its old name back would only mean seeing it again.
	_ = s.syncDir(filepath.Dir(path))
	return aside, nil
}

// Damage says in words what is wrong with the content of a file that did not
// parse, for an error message a person can act on.
func Damage(raw []byte) string {
	if len(raw) == 0 {
		return "it is empty"
	}
	zeros := 0
	for i := len(raw) - 1; i >= 0 && raw[i] == 0; i-- {
		zeros++
	}
	switch {
	case zeros == len(raw):
		return fmt.Sprintf("it holds %d bytes and every one of them is zero, "+
			"which is what a power cut leaves of a file whose content had not reached the disk yet", len(raw))
	case zeros > 0:
		// Nothing this program writes ends in a zero byte, so a tail of them is
		// the same damage, caught with part of the content already on disk.
		return fmt.Sprintf("its last %d of %d bytes are zero, "+
			"which is what a power cut leaves of a file whose content had only partly reached the disk", zeros, len(raw))
	default:
		return "its content is not what this program writes"
	}
}

// Retry runs op again, for a little over a second, while Windows refuses a file
// for a moment because another process has it open. Any other error, and every
// error elsewhere, is returned at once.
//
// Windows refuses to replace a file while somebody else has it open, and a
// reader halfway through opening it is enough. Treating that as final would
// lose a write for a reason that has nothing to do with what was being written.
// Readers need the same patience from the other side, so this is exported for
// them as well.
func Retry(op func() error) error {
	var err error
	for attempt := range 25 {
		if err = op(); err == nil || !Transient(err) {
			return err
		}
		// Short and growing. The holder is closing a file, not doing work.
		time.Sleep(time.Duration(attempt+1) * 4 * time.Millisecond)
	}
	return err
}
