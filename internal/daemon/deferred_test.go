package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danielrp551/claudio/internal/ccpeer"
)

// startedSession is a stand in for a Claude Code session: a record in the
// registry and an inbox listening behind it.
type startedSession struct {
	inbox *ccpeer.Inbox
}

func startSession(t *testing.T, platform ccpeer.LocalEndpoint, reg *ccpeer.Registry, name string) *startedSession {
	t.Helper()
	inboxPath, err := platform.NewInboxPath()
	if err != nil {
		t.Fatalf("NewInboxPath: %v", err)
	}
	inbox, err := ccpeer.Listen(platform, inboxPath, "", quietLogger())
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = inbox.Close() })

	pub, err := reg.Publish(name, inboxPath)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	t.Cleanup(func() { reg.Withdraw(pub) })
	inbox.SetToken(pub.Token)
	return &startedSession{inbox: inbox}
}

func (s *startedSession) await(t *testing.T, want string, within time.Duration) {
	t.Helper()
	select {
	case got := <-s.inbox.Frames():
		env, err := ccpeer.ParseEnvelope(got.Message.Content)
		if err != nil {
			t.Fatalf("ParseEnvelope: %v", err)
		}
		if !strings.Contains(env.Text, want) {
			t.Errorf("the message that arrived does not carry %q:\n%s", want, env.Text)
		}
	case <-time.After(within):
		t.Fatalf("%q never arrived", want)
	}
}

// runDaemon starts a daemon that shares every local session as machine "pc".
func runDaemon(t *testing.T, platform ccpeer.LocalEndpoint, sessions string, transport *Loopback, poll time.Duration) {
	t.Helper()
	d, err := New(Options{
		Platform:     platform,
		SessionsDirs: []string{sessions},
		StatePath:    filepath.Join(t.TempDir(), "ghosts.json"),
		Executable:   claudioBinary,
		GhostArgs:    []string{"ghost"},
		Workspace:    "casa",
		MachineID:    "pc",
		Exposes:      func(string) bool { return true },
		Transport:    transport,
		Logger:       quietLogger(),
		PollInterval: poll,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("the daemon did not stop")
		}
	})
}

// TestAMessageWaitingAtTheRelayIsDeliveredAtStartup is the failure of test 5.3
// between the laptop and the PC. A message sent while the PC's connector was
// stopped waited at the relay, which handed it over in the same millisecond the
// connector came up. The connector had not yet built the index that turns
// "pc:claude-code-14" into the local session claude-code-14, nor started the
// peer whose endpoint is the reply address. It logged "no such session" and the
// message was gone, while the sender had been told it was accepted.
func TestAMessageWaitingAtTheRelayIsDeliveredAtStartup(t *testing.T) {
	platform := ccpeer.Platform()
	if !platform.Verified() {
		t.Skipf("%s is not a verified platform", platform.GOOS())
	}
	sessions := t.TempDir()
	reg, err := ccpeer.NewRegistry(platform, sessions)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	session := startSession(t, platform, reg, "claude-code-14")

	remote := RemoteSession{ID: "laptop:herramientas-06", Person: "Danielrp551", Machine: "laptop", Session: "herramientas-06", Status: "idle"}
	transport := NewLoopback([]RemoteSession{remote}, nil)

	// Waiting before the daemon exists, as it was at the relay.
	transport.deliveries <- Delivery{
		From: remote, ToSession: "pc:claude-code-14", FromMode: "prompting",
		MsgID: "5-3", Text: "mandado con tu conector apagado",
	}

	runDaemon(t, platform, sessions, transport, 200*time.Millisecond)
	session.await(t, "mandado con tu conector apagado", 30*time.Second)
}

// TestAMessageForASessionNotRunningYetWaitsForIt covers the other way the same
// message could be lost: it is addressed to a session that is shared but not
// running at that moment. It waits and arrives once the session starts.
func TestAMessageForASessionNotRunningYetWaitsForIt(t *testing.T) {
	platform := ccpeer.Platform()
	if !platform.Verified() {
		t.Skipf("%s is not a verified platform", platform.GOOS())
	}
	sessions := t.TempDir()
	reg, err := ccpeer.NewRegistry(platform, sessions)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	remote := RemoteSession{ID: "laptop:herramientas-06", Person: "Danielrp551", Machine: "laptop", Session: "herramientas-06", Status: "idle"}
	transport := NewLoopback([]RemoteSession{remote}, nil)
	runDaemon(t, platform, sessions, transport, 200*time.Millisecond)

	transport.deliveries <- Delivery{
		From: remote, ToSession: "pc:tarde", FromMode: "prompting",
		MsgID: "tarde-1", Text: "te escribi antes de que abrieras",
	}
	time.Sleep(time.Second)

	session := startSession(t, platform, reg, "tarde")
	session.await(t, "te escribi antes de que abrieras", 30*time.Second)
}
