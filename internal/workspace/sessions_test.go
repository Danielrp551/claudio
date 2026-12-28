package workspace

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// sessionsFixture is a store on disk with one active member, which is all
// ReplaceSessions needs.
type sessionsFixture struct {
	path   string
	store  *Store
	member string
}

func newSessionsFixture(t *testing.T) *sessionsFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "workspace.json")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	_, owner, err := s.CreateWorkspace("acme", "Acme", "ana", newIdentity(t))
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	return &sessionsFixture{path: path, store: s, member: owner.ID}
}

func (f *sessionsFixture) replace(t *testing.T, member string, m Machine, sessions ...Session) {
	t.Helper()
	if err := f.store.ReplaceSessions(member, m, sessions); err != nil {
		t.Fatalf("ReplaceSessions: %v", err)
	}
}

// wrote reports whether a ReplaceSessions call rewrote the store.
//
// Every write renames a new file into place, so the file is a different one
// afterwards. That does not depend on the clock, as comparing the bytes would:
// two writes inside one tick of a coarse clock store the same LastSeen.
func (f *sessionsFixture) wrote(t *testing.T, member string, m Machine, sessions ...Session) bool {
	t.Helper()
	before, err := os.Stat(f.path)
	if err != nil {
		t.Fatal(err)
	}
	// On Windows the identity of the file is read lazily, on the first
	// comparison. Taken after the rename, it would be the new file's, so it is
	// taken now, and a failure to take it is a failure of the test rather than
	// a silent "no write".
	if !os.SameFile(before, before) {
		t.Fatal("the identity of the store file could not be read")
	}

	f.replace(t, member, m, sessions...)
	after, err := os.Stat(f.path)
	if err != nil {
		t.Fatal(err)
	}
	return !os.SameFile(before, after)
}

func laptop() Machine {
	return Machine{ID: "m1", Hostname: "laptop", OS: "windows", ConnectorVersion: "v1"}
}

func session(name, status string) Session {
	return Session{ID: "m1:" + name, Name: name, Status: status, CWD: `C:\src`, Profile: "work"}
}

// The report every connector sends every two seconds, with nothing new in it,
// used to rewrite the whole store each time for a time stamp nobody reads.
func TestTheSameSessionsDoNotRewriteTheStore(t *testing.T) {
	t.Parallel()
	f := newSessionsFixture(t)
	f.replace(t, f.member, laptop(), session("api", "idle"), session("web", "busy"))

	if f.wrote(t, f.member, laptop(), session("api", "idle"), session("web", "busy")) {
		t.Error("the same machine and sessions rewrote the store")
	}
	// Order is not a change: the registry lists sessions in no fixed order.
	if f.wrote(t, f.member, laptop(), session("web", "busy"), session("api", "idle")) {
		t.Error("the same sessions in another order rewrote the store")
	}
}

func TestNothingIsTouchedInMemoryWhenNothingChanged(t *testing.T) {
	t.Parallel()
	f := newSessionsFixture(t)
	f.replace(t, f.member, laptop(), session("api", "idle"))
	before := f.store.Machines["m1"].LastSeen

	// Longer than the coarsest clock tick, so a write in memory would show.
	time.Sleep(20 * time.Millisecond)
	f.replace(t, f.member, laptop(), session("api", "idle"))
	if got := f.store.Machines["m1"].LastSeen; !got.Equal(before) {
		t.Errorf("LastSeen moved in memory from %v to %v without a write", before, got)
	}
}

// Every field but LastSeen is a change. Walking the fields by reflection means
// one added later is covered without anybody remembering this test.
func TestEveryFieldOfAMachineIsAChange(t *testing.T) {
	t.Parallel()
	typ := reflect.TypeFor[Machine]()
	for i := range typ.NumField() {
		field := typ.Field(i)
		// The store sets MemberID itself, LastSeen is the one field left out on
		// purpose, and another ID is another machine, covered below.
		if field.Name == "MemberID" || field.Name == "LastSeen" || field.Name == "ID" {
			continue
		}
		t.Run(field.Name, func(t *testing.T) {
			t.Parallel()
			f := newSessionsFixture(t)
			f.replace(t, f.member, laptop(), session("api", "idle"))

			m := laptop()
			v := reflect.ValueOf(&m).Elem().Field(i)
			if v.Kind() != reflect.String {
				t.Fatalf("field %s is a %s, and this test only knows how to change strings", field.Name, v.Kind())
			}
			v.SetString(v.String() + "-changed")
			if !f.wrote(t, f.member, m, session("api", "idle")) {
				t.Errorf("a different %s did not rewrite the store", field.Name)
			}
		})
	}
}

func TestEveryFieldOfASessionIsAChange(t *testing.T) {
	t.Parallel()
	typ := reflect.TypeFor[Session]()
	for i := range typ.NumField() {
		field := typ.Field(i)
		switch field.Name {
		case "MachineID", "MemberID", "LastSeen", "ID":
			// Set by the store, left out on purpose, and covered below.
			continue
		}
		t.Run(field.Name, func(t *testing.T) {
			t.Parallel()
			f := newSessionsFixture(t)
			f.replace(t, f.member, laptop(), session("api", "idle"))

			s := session("api", "idle")
			v := reflect.ValueOf(&s).Elem().Field(i)
			if v.Kind() != reflect.String {
				t.Fatalf("field %s is a %s, and this test only knows how to change strings", field.Name, v.Kind())
			}
			v.SetString(v.String() + "-changed")
			if !f.wrote(t, f.member, laptop(), s) {
				t.Errorf("a different %s did not rewrite the store", field.Name)
			}
		})
	}
}

func TestWhatCountsAsAChange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		then func(t *testing.T, f *sessionsFixture) bool
	}{
		{"a session added", func(t *testing.T, f *sessionsFixture) bool {
			return f.wrote(t, f.member, laptop(), session("api", "idle"), session("db", "idle"))
		}},
		{"a session gone", func(t *testing.T, f *sessionsFixture) bool {
			return f.wrote(t, f.member, laptop())
		}},
		{"a session without an identifier", func(t *testing.T, f *sessionsFixture) bool {
			s := session("api", "idle")
			s.ID = ""
			return f.wrote(t, f.member, laptop(), s)
		}},
		{"a machine without an identifier", func(t *testing.T, f *sessionsFixture) bool {
			m := laptop()
			m.ID = ""
			return f.wrote(t, f.member, m, session("api", "idle"))
		}},
		{"another machine", func(t *testing.T, f *sessionsFixture) bool {
			m := laptop()
			m.ID = "m2"
			return f.wrote(t, f.member, m, session("api", "idle"))
		}},
		{"the same machine identifier for another member", func(t *testing.T, f *sessionsFixture) bool {
			other := f.addMember(t)
			return f.wrote(t, other, laptop(), session("api", "idle"))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newSessionsFixture(t)
			f.replace(t, f.member, laptop(), session("api", "idle"))
			if !tt.then(t, f) {
				t.Errorf("%s did not rewrite the store", tt.name)
			}
		})
	}
}

// A session reported by one machine that the store has under another moves.
// That is a change even when nothing else about it is.
func TestASessionThatMovesMachineIsAChange(t *testing.T) {
	t.Parallel()
	f := newSessionsFixture(t)
	f.replace(t, f.member, laptop(), session("api", "idle"))

	// The other machine holds one session of its own, so the move does not
	// show up as a different number of sessions.
	other := laptop()
	other.ID = "m2"
	f.replace(t, f.member, other, session("web", "idle"))
	if !f.wrote(t, f.member, other, session("api", "idle")) {
		t.Fatal("a session moving to another machine did not rewrite the store")
	}
	if got := f.store.Sessions["m1:api"].MachineID; got != "m2" {
		t.Errorf("the session is under %s, want m2", got)
	}
	if _, ok := f.store.Sessions["m1:web"]; ok {
		t.Error("the session the other machine no longer reports is still there")
	}
}

// Two sessions sharing an identifier keep the last, as before, and reporting
// the same pair again is not a change.
func TestTheLastOfTwoSessionsWithOneIdentifierWins(t *testing.T) {
	t.Parallel()
	f := newSessionsFixture(t)
	f.replace(t, f.member, laptop(), session("api", "idle"), session("api", "busy"))
	if got := f.store.Sessions["m1:api"].Status; got != "busy" {
		t.Fatalf("status %q, want the last one reported", got)
	}
	if f.wrote(t, f.member, laptop(), session("api", "idle"), session("api", "busy")) {
		t.Error("the same pair reported again rewrote the store")
	}
}

// The comparison is made against the file, not against what this process last
// saw. An invitation the command line wrote while the relay held the store must
// survive a report that changes nothing, and be redeemable through the relay.
func TestAnUnchangedReportKeepsWhatAnotherProcessWrote(t *testing.T) {
	t.Parallel()
	f := newSessionsFixture(t)
	f.replace(t, f.member, laptop(), session("api", "idle"))
	ws, err := f.store.WorkspaceBySlug("acme")
	if err != nil {
		t.Fatalf("WorkspaceBySlug: %v", err)
	}

	cli := newSharedStore(t, f.path)
	code, _, err := cli.CreateInvitation(ws.ID, f.member, time.Hour, 1)
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}

	f.replace(t, f.member, laptop(), session("api", "idle"))
	if _, _, err := f.store.Redeem(code, "luis", newIdentity(t)); err != nil {
		t.Fatalf("the invitation written by the other process is gone: %v", err)
	}
}

func (f *sessionsFixture) addMember(t *testing.T) string {
	t.Helper()
	ws, err := f.store.WorkspaceBySlug("acme")
	if err != nil {
		t.Fatalf("WorkspaceBySlug: %v", err)
	}
	code, _, err := f.store.CreateInvitation(ws.ID, f.member, time.Hour, 1)
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	m, _, err := f.store.Redeem(code, "luis", newIdentity(t))
	if err != nil {
		t.Fatalf("Redeem: %v", err)
	}
	return m.ID
}

// A relay that started empty on a damaged store would answer every member
// with "not known here". It must refuse, say why, and leave the file alone.
func TestADamagedStoreIsRefusedWithAReason(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "workspace.json")
	zeros := make([]byte, 2205)
	if err := os.WriteFile(path, zeros, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := OpenStore(path)
	if err == nil {
		t.Fatal("a store full of zeros opened")
	}
	for _, want := range []string{path, "every one of them is zero", "Nothing was changed", "new invitation"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say %q: %v", want, err)
		}
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, zeros) {
		t.Error("opening a damaged store changed the file")
	}
}

// The comparison has to be against the file, reread inside the lock, and not
// against what this process last saw. Another process drops the machine; the
// relay's next report, the same as the last one, must write it back.
func TestTheComparisonIsAgainstTheFileNotMemory(t *testing.T) {
	t.Parallel()
	f := newSessionsFixture(t)
	f.replace(t, f.member, laptop(), session("api", "idle"))

	cli := newSharedStore(t, f.path)
	if err := cli.DropMachine("m1"); err != nil {
		t.Fatalf("DropMachine: %v", err)
	}
	if !f.wrote(t, f.member, laptop(), session("api", "idle")) {
		t.Fatal("a report matching memory, but not the file, did not write")
	}
	again := newSharedStore(t, f.path)
	if _, ok := again.Machines["m1"]; !ok {
		t.Fatal("the machine the other process dropped is not back on disk")
	}
}

// A store file that disappears while the relay runs comes back on the next
// report, as it did when every report wrote, rather than staying away until
// the next change.
func TestAStoreThatDisappearedIsWrittenBack(t *testing.T) {
	t.Parallel()
	f := newSessionsFixture(t)
	f.replace(t, f.member, laptop(), session("api", "idle"))
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}

	f.replace(t, f.member, laptop(), session("api", "idle"))
	again := newSharedStore(t, f.path)
	if _, err := again.WorkspaceBySlug("acme"); err != nil {
		t.Fatalf("the store did not come back whole: %v", err)
	}
}

// The reread inside every write meets a damaged file too, and must say the
// same as opening one.
func TestADamagedStoreFoundOnRereadIsExplained(t *testing.T) {
	t.Parallel()
	f := newSessionsFixture(t)
	if err := os.WriteFile(f.path, make([]byte, 1828), 0o600); err != nil {
		t.Fatal(err)
	}
	err := f.store.ReplaceSessions(f.member, laptop(), []Session{session("api", "idle")})
	if err == nil || !strings.Contains(err.Error(), "every one of them is zero") {
		t.Fatalf("got %v, want the damage explained", err)
	}
}
