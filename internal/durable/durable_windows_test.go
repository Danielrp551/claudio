//go:build windows

package durable

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// Without write through, the rename can still be in the cache when the power
// goes, and the name comes back pointing at the old file or at nothing.
func TestEveryRenameWritesThrough(t *testing.T) {
	for _, replace := range []bool{true, false} {
		if moveFlags(replace)&windows.MOVEFILE_WRITE_THROUGH == 0 {
			t.Errorf("moveFlags(%v) does not write through", replace)
		}
	}
}

func TestOnlyAReplacingRenameReplaces(t *testing.T) {
	if moveFlags(true)&windows.MOVEFILE_REPLACE_EXISTING == 0 {
		t.Error("a write that replaces is not allowed to replace")
	}
	if moveFlags(false)&windows.MOVEFILE_REPLACE_EXISTING != 0 {
		t.Error("creating a file may replace one that is there")
	}
}

func TestTransientRecognisesWhatWindowsSaysForAMoment(t *testing.T) {
	for _, err := range []error{
		windows.ERROR_SHARING_VIOLATION,
		windows.ERROR_LOCK_VIOLATION,
		windows.ERROR_ACCESS_DENIED,
		&os.LinkError{Op: "rename", Old: "a", New: "b", Err: windows.ERROR_ACCESS_DENIED},
		fmt.Errorf("wrapped: %w", &os.PathError{Op: "open", Path: "a", Err: windows.ERROR_SHARING_VIOLATION}),
	} {
		if !Transient(err) {
			t.Errorf("Transient(%v) is false", err)
		}
	}
	for _, err := range []error{
		windows.ERROR_FILE_NOT_FOUND,
		windows.ERROR_ALREADY_EXISTS,
		errors.New("something else"),
	} {
		if Transient(err) {
			t.Errorf("Transient(%v) is true", err)
		}
	}
}

func TestATakenNameSaysItExists(t *testing.T) {
	dir := t.TempDir()
	from, to := dir+`\a`, dir+`\b`
	for _, p := range []string{from, to} {
		if err := WriteFile(p, []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := move(from, to, false); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("got %v, want an error matching fs.ErrExist", err)
	}
}

// The flags have to reach the system call, not only be computed. Not parallel:
// it swaps the call for the length of the test.
func TestTheFlagsReachTheCall(t *testing.T) {
	var got []uint32
	orig := moveFileEx
	moveFileEx = func(from, to *uint16, flags uint32) error {
		got = append(got, flags)
		return orig(from, to, flags)
	}
	t.Cleanup(func() { moveFileEx = orig })

	dir := t.TempDir()
	if err := WriteFile(dir+`\a`, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CreateFile(dir+`\b`, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A refusal for a moment is retried, so there may be more than two calls,
	// but the first is the replacing write and the last the creating one.
	if len(got) < 2 || got[0] != moveFlags(true) || got[len(got)-1] != moveFlags(false) {
		t.Fatalf("the call got flags %#x, want %#x first and %#x last", got, moveFlags(true), moveFlags(false))
	}
}
