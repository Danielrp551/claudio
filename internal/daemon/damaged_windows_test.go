//go:build windows

package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// holdOpen opens path the way an antivirus or a backup program can, sharing
// only what share allows, and returns the function that lets go.
func holdOpen(t *testing.T, path string, share uint32) func() {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, share, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile: %v", err)
	}
	var once bool
	release := func() {
		if !once {
			once = true
			_ = windows.CloseHandle(h)
		}
	}
	t.Cleanup(release)
	return release
}

func waitingDaemon(t *testing.T, waiting string) *Daemon {
	t.Helper()
	d, err := New(Options{
		SessionsDirs: []string{t.TempDir()},
		StatePath:    filepath.Join(t.TempDir(), "ghosts.json"),
		WaitingPath:  waiting,
		Executable:   "claudio",
		Workspace:    "acme",
		Transport:    NewLoopback(nil, nil),
		Logger:       quietLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d
}

// A damaged file of waiting messages that cannot be moved aside, because
// another program holds it, must still not be written over by the next save.
func TestADamagedWaitingFileThatCannotMoveIsNotWrittenOver(t *testing.T) {
	t.Parallel()
	waiting := filepath.Join(t.TempDir(), "waiting.json")
	zeros := zeroed(t, waiting, 512)
	release := holdOpen(t, waiting, windows.FILE_SHARE_READ)

	d := waitingDaemon(t, waiting)
	d.loadWaiting()
	// The other program lets go before the next save, which could then
	// replace the file: it must not.
	release()
	assertLeftAlone(t, d, waiting, zeros)
}

// A file of waiting messages this run cannot even read may hold good
// messages. Saving the queue later would replace them.
func TestAWaitingFileThatCannotBeReadIsNotWrittenOver(t *testing.T) {
	t.Parallel()
	waiting := filepath.Join(t.TempDir(), "waiting.json")
	good := []byte(`{"inbound":[],"outbound":[]}`)
	if err := os.WriteFile(waiting, good, 0o600); err != nil {
		t.Fatal(err)
	}
	release := holdOpen(t, waiting, 0)

	d := waitingDaemon(t, waiting)
	start := time.Now()
	d.loadWaiting()
	if time.Since(start) < time.Second {
		t.Fatal("the read gave up without waiting out the refusal first")
	}
	release()
	assertLeftAlone(t, d, waiting, good)
}

func assertLeftAlone(t *testing.T, d *Daemon, waiting string, want []byte) {
	t.Helper()
	if got := d.Snapshot().SetAside; len(got) != 1 || !strings.Contains(got[0], "left as it is") {
		t.Fatalf("status says %q, want that the file is left alone", got)
	}

	d.waitMu.Lock()
	d.outbound = append(d.outbound, waitingOutbound{})
	d.saveWaitingLocked()
	d.waitMu.Unlock()

	got, err := os.ReadFile(waiting)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("saving the queue wrote over a file this run could not use")
	}
}

// A damaged file of held messages that another program holds cannot be moved
// aside. The connector must refuse to start rather than write over it, and say
// what to do.
func TestADamagedHeldFileThatCannotMoveStopsTheStart(t *testing.T) {
	t.Parallel()
	held := filepath.Join(t.TempDir(), "held.json")
	zeros := zeroed(t, held, 840)
	release := holdOpen(t, held, windows.FILE_SHARE_READ)

	_, err := New(Options{
		SessionsDirs: []string{t.TempDir()},
		StatePath:    filepath.Join(t.TempDir(), "ghosts.json"),
		HeldPath:     held,
		Executable:   "claudio",
		Workspace:    "acme",
		Transport:    NewLoopback(nil, nil),
		Logger:       quietLogger(),
	})
	if err == nil || !strings.Contains(err.Error(), "does not start") {
		t.Fatalf("got %v, want a refusal to start that says why", err)
	}
	release()
	if got, _ := os.ReadFile(held); !bytes.Equal(got, zeros) {
		t.Fatal("the damaged held file was changed")
	}
}

// A damaged ghost index set aside just before the start fails is said in the
// error, because the next start finds no index and has nothing to report.
func TestAGhostIndexSetAsideBeforeAFailedStartIsSaid(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "ghosts.json")
	held := filepath.Join(dir, "held.json")
	zeroed(t, state, 378)
	zeroed(t, held, 840)
	holdOpen(t, held, windows.FILE_SHARE_READ)

	_, err := New(Options{
		SessionsDirs: []string{t.TempDir()},
		StatePath:    state,
		HeldPath:     held,
		Executable:   "claudio",
		Workspace:    "acme",
		Transport:    NewLoopback(nil, nil),
		Logger:       quietLogger(),
	})
	if err == nil {
		t.Fatal("the start did not fail")
	}
	if aside := asideOf(t, state); !strings.Contains(err.Error(), aside) {
		t.Fatalf("the error does not say where the index went (%s): %v", aside, err)
	}
}
