package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danielrp551/claudio/internal/ccpeer"
)

// startWith runs a daemon with the options a test cares about and the usual
// defaults for the rest. It returns a function that stops it and waits.
func startWith(t *testing.T, opts Options) (stop func()) {
	t.Helper()
	if opts.Platform == nil {
		opts.Platform = ccpeer.Platform()
	}
	if opts.StatePath == "" {
		opts.StatePath = filepath.Join(t.TempDir(), "ghosts.json")
	}
	opts.Executable = claudioBinary
	opts.GhostArgs = []string{"ghost"}
	if opts.Workspace == "" {
		opts.Workspace = "casa"
	}
	if opts.MachineID == "" {
		opts.MachineID = "pc"
	}
	if opts.Exposes == nil {
		opts.Exposes = func(string) bool { return true }
	}
	opts.Logger = quietLogger()
	if opts.PollInterval == 0 {
		opts.PollInterval = 100 * time.Millisecond
	}

	d, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	var once sync.Once
	stop = func() {
		once.Do(func() {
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
	t.Cleanup(stop)
	return stop
}

// writeFrom writes a frame to a native peer as the local session from would,
// which is what Claude Code does when its model calls SendMessage.
func writeFrom(t *testing.T, platform ccpeer.LocalEndpoint, reg *ccpeer.Registry, peer ccpeer.Record, from, text string) string {
	t.Helper()
	frame, err := ccpeer.NewFrame(ccpeer.FrameOptions{
		Text: text, FromAddress: ccpeer.ReplyAddress(`\\.\pipe\unused`), FromName: from, FromMode: "prompting",
	})
	if err != nil {
		t.Fatalf("NewFrame: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := ccpeer.NewClient(platform, reg, quietLogger()).Deliver(ctx, peer, frame); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	return frame.MsgID
}

func verifiedPlatform(t *testing.T) ccpeer.LocalEndpoint {
	t.Helper()
	platform := ccpeer.Platform()
	if !platform.Verified() {
		t.Skipf("%s is not a verified platform", platform.GOOS())
	}
	return platform
}

var laptop = RemoteSession{
	ID: "laptop:herramientas-06", Person: "Danielrp551", Machine: "laptop", Session: "herramientas-06", Status: "idle",
}

// TestAPeerOutlivesAShortAbsence is issue 27. Every time the relay restarted for
// a few seconds, the peers for remote sessions were released and published
// again on new endpoints, so the reply address of every message they had
// carried pointed at nothing.
func TestAPeerOutlivesAShortAbsence(t *testing.T) {
	platform := verifiedPlatform(t)
	sessions := t.TempDir()
	reg, err := ccpeer.NewRegistry(platform, sessions)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	transport := NewLoopback([]RemoteSession{laptop}, nil)
	startWith(t, Options{SessionsDirs: []string{sessions}, Transport: transport, PeerGrace: 1500 * time.Millisecond})

	name := PeerName("casa", laptop, false)
	before := waitForRecord(t, reg, name, 30*time.Second)

	transport.SetRoster(nil)
	time.Sleep(700 * time.Millisecond)
	during, err := reg.Find(name)
	if err != nil {
		t.Fatalf("the peer was released during a short absence: %v", err)
	}
	if during.MessagingSocketPath != before.MessagingSocketPath {
		t.Errorf("the peer moved to a new endpoint during a short absence, %q became %q",
			before.MessagingSocketPath, during.MessagingSocketPath)
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := reg.Find(name); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the peer was never released after the grace period")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestAnOutgoingMessageWaitsForTheRelay is the other half of issue 27. A native
// peer accepts a frame without knowing whether the relay is there, so a message
// written while it is away was logged and dropped.
func TestAnOutgoingMessageWaitsForTheRelay(t *testing.T) {
	platform := verifiedPlatform(t)
	sessions := t.TempDir()
	reg, err := ccpeer.NewRegistry(platform, sessions)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	var refusals atomic.Int32
	sent := make(chan Outbound, 4)
	transport := NewLoopback([]RemoteSession{laptop}, func(msg Outbound) string {
		sent <- msg
		return ""
	})
	transport.Refuse = func(Outbound) error {
		if refusals.Add(1) <= 3 {
			return errors.New("transport: not connected to the relay")
		}
		return nil
	}
	startWith(t, Options{SessionsDirs: []string{sessions}, Transport: transport})

	peer := waitForRecord(t, reg, PeerName("casa", laptop, false), 30*time.Second)
	id := writeFrom(t, platform, reg, peer, "claude-code-14", "escrito con el relay caido")

	select {
	case got := <-sent:
		if got.MsgID != id || !strings.Contains(got.Text, "escrito con el relay caido") {
			t.Errorf("a different message went out: %+v", got)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a message written while the relay was away was never sent")
	}
}

// TestASenderIsToldAtOnceWhenAMessageCannotBeDelivered is issue 31 on the
// sending machine. A destination that will never be reachable was a line in a
// log, and the session that wrote the message believed it had arrived.
func TestASenderIsToldAtOnceWhenAMessageCannotBeDelivered(t *testing.T) {
	platform := verifiedPlatform(t)
	sessions := t.TempDir()
	reg, err := ccpeer.NewRegistry(platform, sessions)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	session := startSession(t, platform, reg, "herramientas-06")

	transport := NewLoopback([]RemoteSession{laptop}, nil)
	transport.Refuse = func(Outbound) error {
		return fmt.Errorf("transport: pc is no longer a member of this workspace: %w", ErrUndeliverable)
	}
	startWith(t, Options{SessionsDirs: []string{sessions}, Transport: transport})

	peer := waitForRecord(t, reg, PeerName("casa", laptop, false), 30*time.Second)
	id := writeFrom(t, platform, reg, peer, "herramientas-06", "hola")

	session.await(t, id, 30*time.Second)
}

// TestAGivenUpMessageTellsItsSender is issue 31 on the receiving machine. A
// message that waited too long was given up on in a log line on the machine
// that could not deliver it, and the sender never heard.
func TestAGivenUpMessageTellsItsSender(t *testing.T) {
	verifiedPlatform(t)
	sessions := t.TempDir()

	notices := make(chan Outbound, 4)
	transport := NewLoopback([]RemoteSession{laptop}, func(msg Outbound) string {
		notices <- msg
		return ""
	})
	startWith(t, Options{SessionsDirs: []string{sessions}, Transport: transport, WaitFor: 300 * time.Millisecond})

	transport.deliveries <- Delivery{
		From: laptop, ReplyTo: "member:laptop", ToSession: "pc:nadie", FromMode: "prompting",
		MsgID: "perdido-1", Text: "para una sesion que nunca abre",
	}
	// A notice that cannot be delivered either must not produce a notice.
	transport.deliveries <- Delivery{
		From: laptop, ReplyTo: "member:laptop", ToSession: "pc:nadie", FromMode: "prompting",
		MsgID: "aviso-1", Text: "aviso", Kind: KindUndeliverable,
	}

	select {
	case got := <-notices:
		if got.Kind != KindUndeliverable || got.To != "member:laptop" || got.ToSession != "herramientas-06" {
			t.Errorf("the notice is not addressed back to the sending session: %+v", got)
		}
		if !strings.Contains(got.Text, "perdido-1") {
			t.Errorf("the notice does not name the message it is about: %q", got.Text)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the sender was never told")
	}
	select {
	case got := <-notices:
		t.Errorf("a notice about a notice was sent: %+v", got)
	case <-time.After(time.Second):
	}
}

// TestWaitingMessagesSurviveARestart is issue 30. The queue lived in memory, so
// a connector that fell over again while messages waited lost them, which is
// the scenario of test 5.3 on an unstable machine.
func TestWaitingMessagesSurviveARestart(t *testing.T) {
	platform := verifiedPlatform(t)
	sessions := t.TempDir()
	reg, err := ccpeer.NewRegistry(platform, sessions)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	waiting := filepath.Join(t.TempDir(), "waiting.json")
	state := filepath.Join(t.TempDir(), "ghosts.json")

	first := NewLoopback([]RemoteSession{laptop}, nil)
	stop := startWith(t, Options{SessionsDirs: []string{sessions}, Transport: first, WaitingPath: waiting, StatePath: state})
	first.deliveries <- Delivery{
		From: laptop, ReplyTo: "member:laptop", ToSession: "pc:tarde", FromMode: "prompting",
		MsgID: "sobrevive-1", Text: "sobrevivi al reinicio",
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		raw, _ := os.ReadFile(waiting)
		if strings.Contains(string(raw), "sobrevive-1") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the waiting message was never written to disk")
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()

	session := startSession(t, platform, reg, "tarde")
	second := NewLoopback([]RemoteSession{laptop}, nil)
	startWith(t, Options{SessionsDirs: []string{sessions}, Transport: second, WaitingPath: waiting, StatePath: state})

	session.await(t, "sobrevivi al reinicio", 30*time.Second)
}
