package daemon

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// zeroed writes a file the way a power cut leaves one: the right size, and
// nothing in it.
func zeroed(t *testing.T, path string, size int) []byte {
	t.Helper()
	zeros := make([]byte, size)
	if err := os.WriteFile(path, zeros, 0o600); err != nil {
		t.Fatal(err)
	}
	return zeros
}

// asideOf finds the one file a damaged path was moved to.
func asideOf(t *testing.T, path string) string {
	t.Helper()
	matches, err := filepath.Glob(path + ".damaged-*")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("found %d set aside copies of %s, want one: %v", len(matches), path, matches)
	}
	return matches[0]
}

func assertGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s is still in the way: %v", path, err)
	}
}

// Starting empty is right. Writing over the damaged file on the first message
// held is not: whatever it held would be gone for good.
func TestADamagedHeldFileIsSetAsideNotWrittenOver(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "held.json")
	zeros := zeroed(t, path, 840)

	h, err := newHeldStore(path)
	if err != nil {
		t.Fatalf("newHeldStore: %v", err)
	}
	if h.setAside == "" || !strings.Contains(h.damage, "zero") {
		t.Fatalf("the damage was not noted: aside %q, damage %q", h.setAside, h.damage)
	}
	assertGone(t, path)

	if _, err := h.Add(Delivery{ToSession: "api", Text: "hello"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if got, _ := os.ReadFile(h.setAside); !bytes.Equal(got, zeros) {
		t.Error("the set aside file changed")
	}
	if items, _ := h.List(); len(items) != 1 {
		t.Errorf("%d held after one Add, want one", len(items))
	}
}

func TestADamagedGhostIndexIsSetAside(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ghosts.json")
	zeros := zeroed(t, path, 378)

	idx, err := newOrphanIndex(path)
	if err != nil {
		t.Fatalf("newOrphanIndex: %v", err)
	}
	if idx.setAside == "" {
		t.Fatal("a damaged index was not set aside")
	}
	assertGone(t, path)

	if err := idx.Track(4242, "ws-acme", t.TempDir()); err != nil {
		t.Fatalf("Track: %v", err)
	}
	if got, _ := os.ReadFile(idx.setAside); !bytes.Equal(got, zeros) {
		t.Error("the set aside index changed")
	}
}

// The connector says what it set aside in status and in pending, because
// "nothing is waiting for your approval" means something else when the file of
// held messages was lost.
func TestTheConnectorSaysWhatItSetAside(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	held := filepath.Join(dir, "held.json")
	state := filepath.Join(dir, "ghosts.json")
	zeroed(t, held, 840)
	zeroed(t, state, 378)

	d, err := New(Options{
		SessionsDirs: []string{t.TempDir()},
		StatePath:    state,
		HeldPath:     held,
		Executable:   "claudio",
		Workspace:    "acme",
		Transport:    NewLoopback(nil, nil),
		Logger:       quietLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	got := d.Snapshot().SetAside
	if len(got) != 2 {
		t.Fatalf("status lists %d set aside files, want two: %q", len(got), got)
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{"held for approval", "records to clean up", asideOf(t, held), asideOf(t, state)} {
		if !strings.Contains(joined, want) {
			t.Errorf("status does not say %q: %q", want, got)
		}
	}

	resp := d.handleControl(context.Background(), ControlRequest{Op: ControlPending})
	if !resp.OK || len(resp.SetAside) != 2 {
		t.Errorf("pending says ok=%v and lists %d set aside files, want two", resp.OK, len(resp.SetAside))
	}
}

// The messages a previous run left waiting were accepted from their senders.
// A damaged file of them is moved aside before the next save writes over it.
func TestADamagedWaitingFileIsSetAside(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	waiting := filepath.Join(dir, "waiting.json")
	zeros := zeroed(t, waiting, 512)

	d, err := New(Options{
		SessionsDirs: []string{t.TempDir()},
		StatePath:    filepath.Join(dir, "ghosts.json"),
		WaitingPath:  waiting,
		Executable:   "claudio",
		Workspace:    "acme",
		Transport:    NewLoopback(nil, nil),
		Logger:       quietLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d.loadWaiting()

	aside := asideOf(t, waiting)
	if got, _ := os.ReadFile(aside); !bytes.Equal(got, zeros) {
		t.Error("the set aside file is not the damaged one")
	}
	if got := d.Snapshot().SetAside; len(got) != 1 || !strings.Contains(got[0], "left waiting") {
		t.Errorf("status lists %q, want the waiting messages", got)
	}

	d.waitMu.Lock()
	d.saveWaitingLocked()
	d.waitMu.Unlock()
	if got, _ := os.ReadFile(aside); !bytes.Equal(got, zeros) {
		t.Error("saving the queue changed the set aside file")
	}
}

// A file of waiting messages this run cannot read is left alone on every
// platform. A folder in its place is the portable way to make it unreadable.
func TestAWaitingPathThatCannotBeReadIsLeftAlone(t *testing.T) {
	t.Parallel()
	waiting := filepath.Join(t.TempDir(), "waiting.json")
	if err := os.Mkdir(waiting, 0o700); err != nil {
		t.Fatal(err)
	}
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
	d.loadWaiting()

	if got := d.Snapshot().SetAside; len(got) != 1 || !strings.Contains(got[0], "left as it is") {
		t.Fatalf("status says %q, want that the file is left alone", got)
	}
	if strings.Contains(d.Snapshot().SetAside[0], "..") {
		t.Errorf("the status line has a doubled full stop: %q", d.Snapshot().SetAside[0])
	}

	// Messages that wait meanwhile are not written over it, and are kept in a
	// file of their own on the way out.
	d.waitMu.Lock()
	d.outbound = append(d.outbound, waitingOutbound{})
	d.saveWaitingLocked()
	d.waitMu.Unlock()
	if info, err := os.Stat(waiting); err != nil || !info.IsDir() {
		t.Fatalf("the path this run could not use was changed: %v", err)
	}

	d.keepQueueOfThisRun()
	kept, err := filepath.Glob(waiting + ".run-*")
	if err != nil || len(kept) != 1 {
		t.Fatalf("found %v kept files (%v), want one", kept, err)
	}
	raw, err := os.ReadFile(kept[0])
	if err != nil || !strings.Contains(string(raw), `"outbound"`) {
		t.Fatalf("the kept file does not hold the queue: %v", err)
	}
}
