package identity

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Two commands starting at the same moment on a machine with no identity yet
// must end up with one identity between them. Replacing the file would leave
// one of them using a key the relay was never told about.
func TestFirstStartsAtOnceAgreeOnOneIdentity(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "claudio", "identity.json")

	const n = 8
	prints := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := LoadOrCreate(path)
			if err != nil {
				t.Errorf("LoadOrCreate %d: %v", i, err)
				return
			}
			prints[i] = id.Fingerprint()
		}()
	}
	wg.Wait()

	for i, p := range prints {
		if p != prints[0] {
			t.Fatalf("start %d got identity %s, start 0 got %s", i, p, prints[0])
		}
	}
	again, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	if again.Fingerprint() != prints[0] {
		t.Fatal("the identity on disk is not the one the starts agreed on")
	}
}

// An identity a power cut zeroed is gone, and the message has to say so. What
// it must never do is make a new one in its place, which would turn this
// machine into a stranger with no explanation.
func TestADamagedIdentityIsNotReplaced(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "identity.json")
	zeros := make([]byte, 161)
	if err := os.WriteFile(path, zeros, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := LoadOrCreate(path)
	if err == nil {
		t.Fatal("a zeroed identity loaded")
	}
	for _, want := range []string{path, "every one of them is zero", "no new identity was made", "new invitation"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say %q: %v", want, err)
		}
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, zeros) {
		t.Error("loading a damaged identity changed the file")
	}
}

// A link that points at nothing reads as missing and creates as taken. That
// used to send LoadOrCreate round in circles until the stack ran out.
func TestALinkToNothingIsAnErrorNotALoop(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "identity.json")
	if err := os.Symlink(filepath.Join(dir, "nowhere.json"), path); err != nil {
		t.Skipf("this system will not make a link here: %v", err)
	}

	// Bounded, because the failure this guards against is going round for
	// ever, which as a test would be a hang rather than a failure.
	done := make(chan error, 1)
	go func() {
		_, err := LoadOrCreate(path)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "points at nothing") {
			t.Fatalf("got %v, want an error saying the link points at nothing", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("LoadOrCreate did not return on a link to nothing")
	}
}

// A configuration folder that is a link to nothing fails to be created with an
// error that matches fs.ErrExist. That must not be taken for another command
// having created the identity.
func TestAFolderLinkToNothingIsAnErrorNotALoop(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	folder := filepath.Join(dir, "claudio")
	if err := os.Symlink(filepath.Join(dir, "gone"), folder); err != nil {
		t.Skipf("this system will not make a link here: %v", err)
	}

	_, err := LoadOrCreate(filepath.Join(folder, "identity.json"))
	if err == nil {
		t.Fatal("an identity was created through a link to nothing")
	}
	if strings.Contains(err.Error(), "already there") {
		t.Fatalf("a folder that cannot be made was taken for a race: %v", err)
	}
}

// Save itself must not call a folder it could not make "already there": that
// is the race signal, and taking it would reread instead of failing.
func TestAFolderThatCannotBeMadeIsNotTaken(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	folder := filepath.Join(dir, "claudio")
	if err := os.Symlink(filepath.Join(dir, "gone"), folder); err != nil {
		t.Skipf("this system will not make a link here: %v", err)
	}
	id, err := Generate()
	if err != nil {
		t.Fatal(err)
	}

	err = id.Save(filepath.Join(folder, "identity.json"))
	if err == nil {
		t.Fatal("saved through a link to nothing")
	}
	if errors.Is(err, errTaken) || errors.Is(err, fs.ErrExist) {
		t.Fatalf("a folder that cannot be made reads as an identity already there: %v", err)
	}
	if !strings.Contains(err.Error(), "creating the key directory") {
		t.Fatalf("the error does not say it is the folder: %v", err)
	}
}
