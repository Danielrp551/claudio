package durable

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWriteFileWritesAndReplaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")

	if err := WriteFile(path, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "second" {
		t.Fatalf("read %q, want the second write", got)
	}
	assertNoTemporaries(t, filepath.Dir(path))
}

func TestWriteFileTightensAnExistingFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no mode bits beyond read only")
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("mode %o, want 600", mode)
	}
}

// The order is the whole point: the content must be on disk before the name
// moves to it, and the folder flushed after the move.
func TestTheStepsHappenInOrder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "held.json")

	var got []string
	s := recording(&got)
	if err := s.write(path, []byte("x"), 0o600, true); err != nil {
		t.Fatal(err)
	}
	want := []string{"sync", "move replace", "syncDir " + dir}
	if strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Fatalf("steps were %q, want %q", got, want)
	}
}

func TestCreateFileAsksForNoReplacing(t *testing.T) {
	dir := t.TempDir()
	var got []string
	s := recording(&got)
	if err := s.write(filepath.Join(dir, "identity.json"), []byte("x"), 0o600, false); err != nil {
		t.Fatal(err)
	}
	if got[1] != "move create" {
		t.Fatalf("steps were %q, want a move that does not replace", got)
	}
}

func TestAFailedFlushLeavesTheOldFileAndNoTemporary(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "waiting.json")
	if err := WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	boom := errors.New("the disk said no")
	s := system
	s.sync = func(*os.File) error { return boom }
	if err := s.write(path, []byte("new"), 0o600, true); !errors.Is(err, boom) {
		t.Fatalf("got %v, want the flush failure", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "old" {
		t.Fatalf("read %q after a failed write, want the old content", got)
	}
	assertNoTemporaries(t, dir)
}

func TestAFailedMoveLeavesNoTemporary(t *testing.T) {
	dir := t.TempDir()
	boom := errors.New("no rename today")
	s := system
	s.move = func(string, string, bool) error { return boom }
	if err := s.write(filepath.Join(dir, "ghosts.json"), []byte("x"), 0o600, true); !errors.Is(err, boom) {
		t.Fatalf("got %v, want the move failure", err)
	}
	assertNoTemporaries(t, dir)
}

// A folder that cannot be flushed after the rename must not read as a failed
// write, or a caller writes again and a queued message is there twice.
func TestAFolderThatCannotBeFlushedStillCountsAsWritten(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "held.json")
	s := system
	s.syncDir = func(string) error { return errors.New("not today") }

	err := s.write(path, []byte("x"), 0o600, true)
	if err == nil || !errors.Is(err, ErrNotFlushed) {
		t.Fatalf("got %v, want ErrNotFlushed", err)
	}
	if !Written(err) {
		t.Fatal("Written says no for a file that is in place")
	}
	if got, _ := os.ReadFile(path); string(got) != "x" {
		t.Fatalf("read %q, want the file in place", got)
	}
}

func TestWrittenSaysNoToARealFailure(t *testing.T) {
	if Written(errors.New("disk full")) {
		t.Fatal("Written says yes to a failure")
	}
	if !Written(nil) {
		t.Fatal("Written says no to success")
	}
}

func TestCreateFileNeverReplaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity.json")
	if err := CreateFile(path, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := CreateFile(path, []byte("theirs"), 0o600)
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("got %v, want an error matching fs.ErrExist", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "mine" {
		t.Fatalf("read %q, want the first identity kept", got)
	}
	assertNoTemporaries(t, filepath.Dir(path))
}

// Two first starts at the same moment must agree on one identity.
func TestCreatorsRacingLeaveOneWinner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity.json")
	const n = 8

	var wg sync.WaitGroup
	wins := make(chan string, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := fmt.Sprintf("creator %d", i)
			if err := CreateFile(path, []byte(body), 0o600); err == nil {
				wins <- body
			} else if !errors.Is(err, fs.ErrExist) {
				t.Errorf("creator %d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	close(wins)

	var won []string
	for w := range wins {
		won = append(won, w)
	}
	if len(won) != 1 {
		t.Fatalf("%d creators won, want exactly one: %q", len(won), won)
	}
	if got, _ := os.ReadFile(path); string(got) != won[0] {
		t.Fatalf("the file holds %q, but %q is the one that won", got, won[0])
	}
}

// Many writers and readers at once. A reader may be refused for a moment on
// Windows, or find the name missing for an instant while it moves, but must
// never read a mixture or an empty file.
func TestReadersNeverSeeAPartialFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	bodies := make([][]byte, 4)
	for i := range bodies {
		bodies[i] = bytes.Repeat([]byte{byte('a' + i)}, 64<<10)
	}
	if err := WriteFile(path, bodies[0], 0o600); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if err := WriteFile(path, bodies[i], 0o600); err != nil {
					t.Errorf("writer %d: %v", i, err)
					return
				}
			}
		}()
	}

	var readers sync.WaitGroup
	var reads atomic.Int64
	readers.Add(1)
	go func() {
		defer readers.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			var got []byte
			err := Retry(func() error {
				var err error
				got, err = os.ReadFile(path)
				return err
			})
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				t.Errorf("reading: %v", err)
				return
			}
			if !isOneOf(got, bodies) {
				t.Errorf("read %d bytes that are none of the written contents", len(got))
				return
			}
			reads.Add(1)
		}
	}()

	wg.Wait()
	close(stop)
	readers.Wait()
	if reads.Load() == 0 {
		t.Fatal("the reader never read while the writers wrote, so this proved nothing")
	}
	assertNoTemporaries(t, filepath.Dir(path))
}

func TestMkdirAllFlushesEveryParentOfANewFolder(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a", "b")

	var got []string
	s := recording(&got)
	if err := s.mkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	want := []string{"syncDir " + filepath.Join(root, "a"), "syncDir " + root}
	if strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Fatalf("flushed %q, want %q", got, want)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("the folder is not there: %v", err)
	}

	got = got[:0]
	if err := s.mkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("flushed %q for folders that were already there", got)
	}
}

func TestSetAsideKeepsTheDamagedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "waiting.json")
	damaged := make([]byte, 840)
	if err := WriteFile(path, damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 26, 17, 4, 10, 0, time.UTC)

	aside, err := SetAside(path, at)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Base(aside), "waiting.json.damaged-20261226T170410") {
		t.Fatalf("set aside as %s, want a name that says when", aside)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the damaged file is still in the way: %v", err)
	}
	if got, _ := os.ReadFile(aside); !bytes.Equal(got, damaged) {
		t.Fatal("what was set aside is not the damaged file")
	}

	// A second one found in the same instant must not go over the first.
	second := bytes.Repeat([]byte{1}, 10)
	if err := WriteFile(path, second, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SetAside(path, at); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("got %v, want an error matching fs.ErrExist", err)
	}
	if got, _ := os.ReadFile(aside); !bytes.Equal(got, damaged) {
		t.Fatal("the first damaged file set aside was replaced")
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, second) {
		t.Fatal("the second damaged file is gone")
	}
}

// A program with a log hears about a folder that could not be flushed, even
// though the caller carries on as if written.
func TestANotFlushedFolderIsReported(t *testing.T) {
	var heard []error
	ReportNotFlushed(func(err error) { heard = append(heard, err) })
	t.Cleanup(func() { ReportNotFlushed(nil) })

	s := system
	s.syncDir = func(string) error { return errors.New("input and output error") }
	if err := s.write(filepath.Join(t.TempDir(), "held.json"), []byte("x"), 0o600, true); !Written(err) {
		t.Fatalf("got %v, want it written", err)
	}
	if len(heard) != 1 || !errors.Is(heard[0], ErrNotFlushed) {
		t.Fatalf("the reporter heard %v, want one ErrNotFlushed", heard)
	}
}

func TestDamageSaysWhatHappened(t *testing.T) {
	for _, tc := range []struct {
		raw  []byte
		want string
	}{
		{nil, "empty"},
		{make([]byte, 2205), "2205 bytes and every one of them is zero"},
		{make([]byte, 2205), "power cut"},
		{[]byte("{not json"), "not what this program writes"},
		{append([]byte(`{"items":[`), make([]byte, 300)...), "last 300 of 310 bytes are zero"},
	} {
		if got := Damage(tc.raw); !strings.Contains(got, tc.want) {
			t.Errorf("Damage(%d bytes) = %q, want it to say %q", len(tc.raw), got, tc.want)
		}
	}
}

func recording(got *[]string) steps {
	var mu sync.Mutex
	note := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		*got = append(*got, s)
	}
	return steps{
		sync: func(f *os.File) error {
			note("sync")
			return f.Sync()
		},
		move: func(from, to string, replace bool) error {
			if replace {
				note("move replace")
			} else {
				note("move create")
			}
			return move(from, to, replace)
		},
		syncDir: func(dir string) error {
			note("syncDir " + dir)
			return syncDir(dir)
		},
	}
}

func isOneOf(got []byte, bodies [][]byte) bool {
	for _, b := range bodies {
		if bytes.Equal(got, b) {
			return true
		}
	}
	return false
}

func assertNoTemporaries(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("a temporary file was left behind: %s", e.Name())
		}
	}
}

// Outside Windows the move is a link and an unlink. An unlink that fails
// leaves the damaged file in the way, and that must not be called set aside.
func TestASetAsideThatLeavesTheFileInTheWayIsAFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "held.json")
	if err := WriteFile(path, make([]byte, 64), 0o600); err != nil {
		t.Fatal(err)
	}
	s := system
	s.move = func(from, to string, _ bool) error {
		// A copy made, the original left where it was.
		raw, err := os.ReadFile(from)
		if err != nil {
			return err
		}
		return WriteFile(to, raw, 0o600)
	}
	if _, err := s.setAside(path, time.Now()); err == nil || !strings.Contains(err.Error(), "still in the way") {
		t.Fatalf("got %v, want a failure saying the file is still in the way", err)
	}
}
