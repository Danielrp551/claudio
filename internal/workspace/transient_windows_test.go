//go:build windows

package workspace

import (
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// holdExclusively opens path with no sharing at all, which is what a reader on
// Windows meets while another process is halfway through replacing the store,
// and lets go after d.
func holdExclusively(t *testing.T, path string, d time.Duration) <-chan struct{} {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("UTF16PtrFromString: %v", err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile: %v", err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(d)
		_ = windows.CloseHandle(h)
		close(released)
	}()
	return released
}

// TestOpenWaitsOutASharingViolation is the CI failure of PR 21, made
// deterministic. TestConcurrentWritersDoNotLoseEachOther failed on the Windows
// runner with "The process cannot access the file because it is being used by
// another process" while opening the store, and seven invitations out of eight
// survived. The rename side already retried that refusal. The read side did not,
// so a reader that arrived at the wrong millisecond gave up, and its write was
// lost with it.
func TestOpenWaitsOutASharingViolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.json")
	setup := newSharedStore(t, path)
	owner := mustIdentity(t)
	if _, _, err := setup.CreateWorkspace("acme", "Acme", "ana", owner.Public()); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}

	released := holdExclusively(t, path, 60*time.Millisecond)

	store, err := OpenStore(path)
	if err != nil {
		t.Fatalf("OpenStore gave up on a refusal that lasts milliseconds: %v", err)
	}
	if _, err := store.WorkspaceBySlug("acme"); err != nil {
		t.Errorf("the store opened but lost its contents: %v", err)
	}
	<-released
}

// TestRereadWaitsOutASharingViolation covers the same refusal on the reread
// every write does inside the file lock, which is the path the relay and the
// command line meet when an invitation is created while the relay runs.
func TestRereadWaitsOutASharingViolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.json")
	store := newSharedStore(t, path)
	owner := mustIdentity(t)
	ws, member, err := store.CreateWorkspace("acme", "Acme", "ana", owner.Public())
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}

	released := holdExclusively(t, path, 60*time.Millisecond)

	if _, _, err := store.CreateInvitation(ws.ID, member.ID, time.Hour, 1); err != nil {
		t.Fatalf("CreateInvitation gave up on a refusal that lasts milliseconds: %v", err)
	}
	<-released
}
