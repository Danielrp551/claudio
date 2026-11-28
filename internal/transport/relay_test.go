package transport

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danielrp551/claudio/internal/daemon"
	"github.com/Danielrp551/claudio/internal/identity"
	"github.com/Danielrp551/claudio/internal/relay"
	"github.com/Danielrp551/claudio/internal/workspace"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type fixture struct {
	t      *testing.T
	url    string
	store  *workspace.Store
	alice  *identity.Identity
	bob    *identity.Identity
	server *httptest.Server
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	// Not t.TempDir. A relay handler can still be finishing its own shutdown,
	// and writing the store one last time, while the test framework is removing
	// the directory, which fails the test for a reason that has nothing to do
	// with what it is checking.
	dir, err := os.MkdirTemp("", "claudio-relay-test-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	store, err := workspace.OpenStore(filepath.Join(dir, "workspace.json"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	alice, err := identity.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	bob, err := identity.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	ws, owner, err := store.CreateWorkspace("acme", "Acme", "alice", alice.Public())
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	code, _, err := store.CreateInvitation(ws.ID, owner.ID, time.Hour, 0)
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	if _, _, err := store.Redeem(code, "bob", bob.Public()); err != nil {
		t.Fatalf("Redeem: %v", err)
	}

	server := httptest.NewServer(relay.NewServer(store, quietLogger()).Handler())
	t.Cleanup(server.Close)

	return &fixture{
		t:      t,
		url:    "ws" + strings.TrimPrefix(server.URL, "http") + "/connect",
		store:  store,
		alice:  alice,
		bob:    bob,
		server: server,
	}
}

func (f *fixture) dial(t *testing.T, id *identity.Identity, person, machine string) *RelayClient {
	t.Helper()

	c, err := Dial(context.Background(), Options{
		URL:       f.url,
		Workspace: "acme",
		Identity:  id,
		Person:    person,
		MachineID: machine,
		Logger:    quietLogger(),
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return c
}

// waitForRoster waits until a client can see a session with the given name.
func waitForRoster(t *testing.T, c *RelayClient, name string) daemon.RemoteSession {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		for _, s := range c.Roster() {
			if s.Session == name {
				return s
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the session %q never appeared in the roster, it holds %+v", name, c.Roster())
	return daemon.RemoteSession{}
}

// TestMessageTravelsSealedBetweenMembers is the end to end path: two members of
// one workspace, a real relay, a real handshake, and a real sealed envelope.
func TestMessageTravelsSealedBetweenMembers(t *testing.T) {
	f := newFixture(t)

	alice := f.dial(t, f.alice, "alice", "alice-machine")
	bob := f.dial(t, f.bob, "bob", "bob-machine")

	bob.Expose([]daemon.ExposedSession{{ID: "bob-api", Name: "api", Status: "idle"}})
	alice.Expose([]daemon.ExposedSession{{ID: "alice-web", Name: "web", Status: "idle"}})

	target := waitForRoster(t, alice, "api")

	const text = "el schema cambio, tenant_id es la columna nueva"

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	err := alice.Send(ctx, daemon.Outbound{
		To:          target.ID,
		Text:        text,
		FromSession: "alice-web-session",
		FromMode:    "prompting",
		MsgID:       "m-1",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	select {
	case got := <-bob.Deliveries():
		if got.Text != text {
			t.Errorf("Text = %q, want %q", got.Text, text)
		}
		if got.ToSession != "bob-api" {
			t.Errorf("ToSession = %q, want %q", got.ToSession, "bob-api")
		}
		if got.From.Person != "alice" {
			t.Errorf("the sender is %q, want alice", got.From.Person)
		}
		if got.FromMode != "prompting" {
			t.Errorf("FromMode = %q, want prompting", got.FromMode)
		}
		if got.MsgID != "m-1" {
			t.Errorf("MsgID = %q, want m-1", got.MsgID)
		}
	case <-ctx.Done():
		t.Fatal("the message never arrived")
	}
}

// TestTheRelayNeverSeesPlaintext seals a message the same way the client does
// and checks the bytes that would cross the relay. A relay operator reading the
// wire must not be able to find the message in it.
func TestTheRelayNeverSeesPlaintext(t *testing.T) {
	t.Parallel()

	alice, _ := identity.Generate()
	bob, _ := identity.Generate()

	const needle = "no le digas a nadie"
	payload := []byte(`{"text":"` + needle + `"}`)

	env, err := alice.Seal(bob.Public(), payload)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	for name, field := range map[string][]byte{
		"ciphertext": env.Ciphertext,
		"nonce":      env.Nonce,
		"ephemeral":  env.Ephemeral,
		"sender":     env.Sender,
		"signature":  env.Signature,
	} {
		if bytes.Contains(field, []byte(needle)) {
			t.Errorf("the %s of an envelope carries the plaintext", name)
		}
	}
}

// TestSendRefusesAnUnknownSession covers the case where a session went away
// between a roster update and a send.
func TestSendRefusesAnUnknownSession(t *testing.T) {
	f := newFixture(t)
	alice := f.dial(t, f.alice, "alice", "alice-machine")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := alice.Send(ctx, daemon.Outbound{To: "nobody", Text: "hola", MsgID: "m-1"})
	if err == nil {
		t.Fatal("Send accepted a session nobody reaches")
	}
}

// TestAStrangerCannotConnect checks that membership, not merely knowing the
// workspace name, is what gets a connector in.
func TestAStrangerCannotConnect(t *testing.T) {
	f := newFixture(t)

	stranger, err := identity.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	c, err := Dial(context.Background(), Options{
		URL:       f.url,
		Workspace: "acme",
		Identity:  stranger,
		Person:    "stranger",
		MachineID: "stranger-machine",
		Logger:    quietLogger(),
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	// A stranger's connection is refused during the handshake, so no roster
	// ever arrives.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(c.Roster()) != 0 {
			t.Fatal("a stranger received a roster")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestRevokedMemberLosesAccess is the property that makes an invitation safe to
// hand out: taking somebody out is immediate and affects nobody else.
func TestRevokedMemberLosesAccess(t *testing.T) {
	f := newFixture(t)

	bobMember, err := f.store.MemberBySigning(mustWorkspaceID(t, f), f.bob.Public().Signing)
	if err != nil {
		t.Fatalf("MemberBySigning: %v", err)
	}
	if err := f.store.Revoke(bobMember.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	c, err := Dial(context.Background(), Options{
		URL:       f.url,
		Workspace: "acme",
		Identity:  f.bob,
		Person:    "bob",
		MachineID: "bob-machine",
		Logger:    quietLogger(),
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(c.Roster()) != 0 {
			t.Fatal("a revoked member received a roster")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func mustWorkspaceID(t *testing.T, f *fixture) string {
	t.Helper()
	ws, err := f.store.WorkspaceBySlug("acme")
	if err != nil {
		t.Fatalf("WorkspaceBySlug: %v", err)
	}
	return ws.ID
}

// TestAMemberAddressIsNotASessionName is the regression test for a reply that
// reached the right machine and then could not be delivered.
//
// A reply is addressed to a member, because somebody who wrote to you can be
// answered whether or not they expose a session of their own. The address used
// to travel in the field that names a destination session, so the receiver
// looked for a local session called "member:6e0f..." and failed to deliver a
// message it had every means to deliver.
func TestAMemberAddressIsNotASessionName(t *testing.T) {
	t.Parallel()

	if got := sessionNamed("member:6e0fc2013a95808e6720dd8d"); got != "" {
		t.Errorf("a member address became the session name %q", got)
	}
	if got := sessionNamed("thinkpad:api"); got != "thinkpad:api" {
		t.Errorf("a real session identifier was changed to %q", got)
	}
	if got := sessionNamed(""); got != "" {
		t.Errorf("an empty destination became %q", got)
	}
}

// TestAMessageToSomebodyWhoJustLeftIsQueued is test 5.3-quater between the
// laptop and the PC. The PC's connector stopped while the laptop's stayed up,
// the roster update removed the PC's session, and a send half a minute later
// was refused with "not a session this workspace knows". The relay would have
// held it.
//
// lastKnown, which exists for exactly this, was only filled when this client's
// own connection dropped. The first 5.3 was accepted only because the laptop had
// lost its connection a few minutes earlier, by accident, which is what put the
// PC's session there.
func TestAMessageToSomebodyWhoJustLeftIsQueued(t *testing.T) {
	f := newFixture(t)

	alice := f.dial(t, f.alice, "alice", "alice-machine")
	bob := f.dial(t, f.bob, "bob", "bob-machine")
	bob.Expose([]daemon.ExposedSession{{ID: "bob-api", Name: "api", Status: "idle"}})
	target := waitForRoster(t, alice, "api")

	if err := bob.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for len(alice.Roster()) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("bob never left alice's roster: %+v", alice.Roster())
		}
		time.Sleep(50 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	const text = "te escribo con tu conector apagado"
	if err := alice.Send(ctx, daemon.Outbound{
		To: target.ID, Text: text, FromSession: "alice-web", FromMode: "prompting", MsgID: "q-1",
	}); err != nil {
		t.Fatalf("Send to somebody who just left: %v", err)
	}

	back := f.dial(t, f.bob, "bob", "bob-machine")
	select {
	case got := <-back.Deliveries():
		if got.Text != text {
			t.Errorf("Text = %q, want %q", got.Text, text)
		}
	case <-ctx.Done():
		t.Fatal("the queued message never reached bob when he came back")
	}
}

// TestNothingIsAcceptedForSomebodyWhoWasRevoked closes the risk the PC session
// raised about keeping departed sessions in lastKnown. A revoked member leaves
// the roster too, and must not become somebody a message can be queued for.
//
// The relay already refuses an envelope for a member who is not active, before
// queueing anything. What this pins down is the sender's side: the send is
// refused at once, rather than accepted here and refused where nobody sees it.
func TestNothingIsAcceptedForSomebodyWhoWasRevoked(t *testing.T) {
	f := newFixture(t)

	alice := f.dial(t, f.alice, "alice", "alice-machine")
	bob := f.dial(t, f.bob, "bob", "bob-machine")
	bob.Expose([]daemon.ExposedSession{{ID: "bob-api", Name: "api", Status: "idle"}})
	target := waitForRoster(t, alice, "api")

	bobMember, err := f.store.MemberBySigning(mustWorkspaceID(t, f), f.bob.Public().Signing)
	if err != nil {
		t.Fatalf("MemberBySigning: %v", err)
	}
	if err := f.store.Revoke(bobMember.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	// Bob leaving is what a revocation looks like from alice's side.
	if err := bob.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for len(alice.Roster()) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("bob never left alice's roster: %+v", alice.Roster())
		}
		time.Sleep(50 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = alice.Send(ctx, daemon.Outbound{
		To: target.ID, Text: "ya no estas", FromSession: "alice-web", FromMode: "prompting", MsgID: "r-1",
	})
	if err == nil {
		t.Fatal("a message for a revoked member was accepted")
	}
}

// TestARevokedMemberIsCutOffAtOnce is test 6.2 between the laptop and the PC.
// The owner revoked the PC while its connector was connected. The relay noticed,
// logging "could not record exposed sessions" every two seconds, and kept the
// connection open. A revoked member who keeps a connection keeps receiving
// rosters, which say who is online, and the relay only checked that a sender
// existed, not that they were still a member, so an envelope from them would
// still be forwarded.
func TestARevokedMemberIsCutOffAtOnce(t *testing.T) {
	f := newFixture(t)

	alice := f.dial(t, f.alice, "alice", "alice-machine")
	bob := f.dial(t, f.bob, "bob", "bob-machine")
	alice.Expose([]daemon.ExposedSession{{ID: "alice-web", Name: "web", Status: "idle"}})
	bob.Expose([]daemon.ExposedSession{{ID: "bob-api", Name: "api", Status: "idle"}})
	target := waitForRoster(t, bob, "web")
	waitForRoster(t, alice, "api")

	bobMember, err := f.store.MemberBySigning(mustWorkspaceID(t, f), f.bob.Public().Signing)
	if err != nil {
		t.Fatalf("MemberBySigning: %v", err)
	}
	if err := f.store.Revoke(bobMember.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	// Bob publishes his sessions again, as every connector does on each poll,
	// which is the moment the relay talks to him after the revocation.
	bob.Expose([]daemon.ExposedSession{{ID: "bob-api", Name: "api", Status: "idle"}})

	deadline := time.Now().Add(10 * time.Second)
	for bob.Health().Connected {
		if time.Now().After(deadline) {
			t.Fatal("the relay kept a revoked member connected")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Whatever bob still manages to hand over must not reach alice.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = bob.Send(ctx, daemon.Outbound{
		To: target.ID, Text: "sigo aqui", FromSession: "bob-api", FromMode: "prompting", MsgID: "x-1",
	})
	select {
	case got := <-alice.Deliveries():
		t.Fatalf("a revoked member's message reached alice: %q", got.Text)
	case <-ctx.Done():
	}
}

// TestARevokedMembersFirstEnvelopeIsNotForwarded is the sharpest form of the
// same defect, confirmed with a probe before the fix: revoked, and the very
// next thing the member does is send. Nothing comes before it that could cut
// the connection, so the envelope itself has to be refused.
func TestARevokedMembersFirstEnvelopeIsNotForwarded(t *testing.T) {
	f := newFixture(t)

	alice := f.dial(t, f.alice, "alice", "alice-machine")
	bob := f.dial(t, f.bob, "bob", "bob-machine")
	alice.Expose([]daemon.ExposedSession{{ID: "alice-web", Name: "web", Status: "idle"}})
	target := waitForRoster(t, bob, "web")

	bobMember, err := f.store.MemberBySigning(mustWorkspaceID(t, f), f.bob.Public().Signing)
	if err != nil {
		t.Fatalf("MemberBySigning: %v", err)
	}
	if err := f.store.Revoke(bobMember.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = bob.Send(ctx, daemon.Outbound{
		To: target.ID, Text: "sigo aqui tras la expulsion", FromSession: "bob-api", FromMode: "prompting", MsgID: "x-2",
	})
	select {
	case got := <-alice.Deliveries():
		t.Fatalf("a revoked member's first envelope reached alice: %q", got.Text)
	case <-ctx.Done():
	}
}
