package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Danielrp551/claudio/internal/ccpeer"
)

// The rule this file implements: a message somebody was told was accepted is
// never dropped in silence. It is delivered, or it waits and is retried, or it
// is given up on and its sender is told. Every way of losing one that the two
// machine tests found was a variation on skipping that last step.
const (
	// DefaultWaitFor bounds how long a message waits. The reasons it waits are
	// short in practice: a connector still starting, a session not opened yet,
	// a relay restarting.
	DefaultWaitFor = 10 * time.Minute

	// DefaultPeerGrace is how long a native peer outlives its session leaving
	// the roster. Long enough to cover a relay restarting or a laptop changing
	// network, short enough that a peer for somebody who left does not linger.
	DefaultPeerGrace = 5 * time.Minute

	// waitLimit bounds each direction. Beyond it the oldest is given up on.
	waitLimit = 100
)

// waitingInbound is a message from a remote session that could not be put into
// a local inbox yet.
type waitingInbound struct {
	Msg    Delivery  `json:"msg"`
	Since  time.Time `json:"since"`
	Reason string    `json:"reason"`
}

// waitingOutbound is a message from a local session that the transport could
// not take yet, usually because the relay is away.
type waitingOutbound struct {
	Msg Outbound `json:"msg"`
	// Peer is the native peer the local session wrote to. A notice about this
	// message comes back through it, so it reads as part of that conversation.
	Peer   string    `json:"peer"`
	Since  time.Time `json:"since"`
	Reason string    `json:"reason"`
}

// vanishedPeer is a remote session that left the roster while its peer runs.
type vanishedPeer struct {
	id    string
	since time.Time
}

type waitingFile struct {
	Inbound  []waitingInbound  `json:"inbound"`
	Outbound []waitingOutbound `json:"outbound"`
}

// waitInbound keeps a message that could not be delivered yet.
//
// Dropping it was the failure of test 5.3 between two machines: a message that
// waited at the relay arrived the moment the connector came back, before it
// knew which local session the address meant, and vanished while its sender
// had been told it was accepted.
func (d *Daemon) waitInbound(ctx context.Context, msg Delivery, err error) {
	var dropped []waitingInbound

	d.waitMu.Lock()
	if len(d.inbound) >= waitLimit {
		dropped = append(dropped, d.inbound[0])
		d.inbound = d.inbound[1:]
	}
	d.inbound = append(d.inbound, waitingInbound{Msg: msg, Since: time.Now(), Reason: err.Error()})
	d.saveWaitingLocked()
	d.waitMu.Unlock()

	d.log.Warn("an incoming message is waiting to be delivered",
		"from", msg.From.ID, "to", msg.ToSession, "msg_id", msg.MsgID, "reason", err)
	for _, w := range dropped {
		d.giveUpInbound(ctx, w, "too many messages were waiting on that machine")
	}
}

// waitOutbound keeps a message the transport could not take yet.
//
// A native peer accepts a frame before anything is known about the relay, so a
// local session is told its message was sent even when the relay is away. That
// message used to be logged and dropped.
func (d *Daemon) waitOutbound(ctx context.Context, sup *supervisor, msg Outbound, peer string, err error) {
	var dropped []waitingOutbound

	d.waitMu.Lock()
	if len(d.outbound) >= waitLimit {
		dropped = append(dropped, d.outbound[0])
		d.outbound = d.outbound[1:]
	}
	d.outbound = append(d.outbound, waitingOutbound{Msg: msg, Peer: peer, Since: time.Now(), Reason: err.Error()})
	d.saveWaitingLocked()
	d.waitMu.Unlock()

	d.log.Warn("an outgoing message is waiting to be sent",
		"to", msg.To, "msg_id", msg.MsgID, "reason", err)
	for _, w := range dropped {
		d.notifySender(ctx, sup, w.Peer, w.Msg, "too many messages were waiting to be sent")
	}
}

// retryWaiting tries every waiting message again, oldest first, in both
// directions.
func (d *Daemon) retryWaiting(ctx context.Context, sup *supervisor) {
	d.waitMu.Lock()
	in, out := d.inbound, d.outbound
	d.inbound, d.outbound = nil, nil
	d.waitMu.Unlock()

	if len(in) == 0 && len(out) == 0 {
		return
	}

	var keepIn []waitingInbound
	for _, w := range in {
		err := d.deliver(ctx, sup, w.Msg, false)
		switch {
		case err == nil:
			d.noteTraffic(w.Msg)
			d.log.Info("a message that was waiting has been delivered",
				"to", w.Msg.ToSession, "msg_id", w.Msg.MsgID,
				"waited", time.Since(w.Since).Round(time.Millisecond))
		case time.Since(w.Since) > d.opts.WaitFor:
			d.giveUpInbound(ctx, w, err.Error())
		default:
			w.Reason = err.Error()
			keepIn = append(keepIn, w)
		}
	}

	var keepOut []waitingOutbound
	for _, w := range out {
		err := d.opts.Transport.Send(ctx, w.Msg)
		switch {
		case err == nil:
			d.log.Info("a message that was waiting has been sent",
				"to", w.Msg.To, "msg_id", w.Msg.MsgID,
				"waited", time.Since(w.Since).Round(time.Millisecond))
		case errors.Is(err, ErrUndeliverable):
			d.notifySender(ctx, sup, w.Peer, w.Msg, err.Error())
		case time.Since(w.Since) > d.opts.WaitFor:
			d.notifySender(ctx, sup, w.Peer, w.Msg,
				fmt.Sprintf("it waited %s and could still not be sent: %v",
					time.Since(w.Since).Round(time.Second), err))
		default:
			w.Reason = err.Error()
			keepOut = append(keepOut, w)
		}
	}

	d.waitMu.Lock()
	d.inbound = append(keepIn, d.inbound...)
	d.outbound = append(keepOut, d.outbound...)
	d.saveWaitingLocked()
	d.waitMu.Unlock()
}

// giveUpInbound ends the wait of an incoming message and tells its sender.
//
// The notice travels back through the relay like any message, addressed to the
// sender as a member, so it reaches them whether or not they expose a session.
// A notice is never itself the subject of a notice.
func (d *Daemon) giveUpInbound(ctx context.Context, w waitingInbound, reason string) {
	d.log.Error("gave up on a message that was waiting to be delivered",
		"from", w.Msg.From.ID, "to", w.Msg.ToSession, "msg_id", w.Msg.MsgID,
		"waited", time.Since(w.Since).Round(time.Second), "reason", reason)

	if w.Msg.Kind == KindUndeliverable || w.Msg.ReplyTo == "" {
		return
	}

	here := strings.TrimPrefix(w.Msg.ToSession, d.opts.MachineID+":")
	notice := Outbound{
		To:          w.Msg.ReplyTo,
		ToSession:   w.Msg.From.Session,
		Kind:        KindUndeliverable,
		FromSession: here,
		FromMode:    "prompting",
		MsgID:       newMessageID(),
		Text: fmt.Sprintf(
			"claudio could not deliver your message %s to the session %s and gave up after %s. "+
				"Reason: %s. Nobody there read it. Send it again if it still matters.",
			w.Msg.MsgID, here, time.Since(w.Since).Round(time.Second), reason),
	}
	if err := d.opts.Transport.Send(ctx, notice); err != nil {
		d.log.Warn("could not tell the sender that a message was given up on",
			"to", w.Msg.ReplyTo, "msg_id", w.Msg.MsgID, "error", err)
	}
}

// notifySender tells a local session that a message it sent will not arrive.
//
// The notice comes through the peer the session wrote to, so it reads as part
// of that conversation, and says plainly that it comes from the connector on
// this machine rather than from the other side.
func (d *Daemon) notifySender(ctx context.Context, sup *supervisor, peer string, msg Outbound, reason string) {
	d.log.Error("gave up on a message this machine was sending",
		"to", msg.To, "from", msg.FromSession, "msg_id", msg.MsgID, "reason", reason)

	if msg.Kind == KindUndeliverable || msg.FromSession == "" {
		return
	}
	target, err := d.localSession(msg.FromSession)
	if err != nil {
		d.log.Warn("could not tell a local session that its message was not delivered",
			"session", msg.FromSession, "msg_id", msg.MsgID, "error", err)
		return
	}
	endpoint := d.endpointOf(sup, peer)
	if endpoint == "" {
		peer = WorkspacePeerName(d.opts.Workspace)
		endpoint = d.endpointOf(sup, peer)
	}
	if endpoint == "" {
		d.log.Warn("no native peer can carry a notice to a local session",
			"session", msg.FromSession, "msg_id", msg.MsgID)
		return
	}

	frame, err := ccpeer.NewFrame(ccpeer.FrameOptions{
		Text: fmt.Sprintf(
			"claudio, the connector on this machine: your message %s was not delivered and will not be. "+
				"Reason: %s. Nothing reached the other side. Send it again if it still matters.",
			msg.MsgID, reason),
		FromAddress: ccpeer.ReplyAddress(endpoint),
		FromName:    peer,
		FromMode:    "prompting",
	})
	if err != nil {
		d.log.Warn("could not build a notice", "msg_id", msg.MsgID, "error", err)
		return
	}
	if err := d.client.Deliver(ctx, target, frame); err != nil {
		d.log.Warn("could not deliver a notice", "session", msg.FromSession, "msg_id", msg.MsgID, "error", err)
	}
}

// keepVanishedPeers keeps the peer of a session that left the roster for a
// grace period.
//
// Releasing it at once changed its endpoint, and with it the reply address of
// every message it had carried, whenever the relay was away for a few seconds.
// A message written to it meanwhile waits and goes out when the relay is back,
// or is queued by the relay for somebody who stepped away. After the grace the
// peer is released, and a send is refused honestly instead.
func (d *Daemon) keepVanishedPeers(want map[string]string) {
	if d.opts.PeerGrace < 0 {
		return
	}
	now := time.Now()

	d.mu.Lock()
	defer d.mu.Unlock()
	for name, id := range d.peers {
		if id == "" {
			continue
		}
		if _, present := want[name]; present {
			delete(d.vanished, name)
			continue
		}
		v, seen := d.vanished[name]
		if !seen {
			v = vanishedPeer{id: id, since: now}
			d.vanished[name] = v
		}
		if now.Sub(v.since) < d.opts.PeerGrace {
			want[name] = v.id
		} else {
			delete(d.vanished, name)
		}
	}
}

// saveWaitingLocked writes both queues to disk, so a connector that falls over
// while messages wait picks them up again. Called with waitMu held.
func (d *Daemon) saveWaitingLocked() {
	if d.opts.WaitingPath == "" {
		return
	}
	blob, err := json.MarshalIndent(waitingFile{Inbound: d.inbound, Outbound: d.outbound}, "", "  ")
	if err != nil {
		d.log.Warn("could not encode the messages that are waiting", "error", err)
		return
	}
	dir := filepath.Dir(d.opts.WaitingPath)
	f, err := os.CreateTemp(dir, filepath.Base(d.opts.WaitingPath)+".tmp-*")
	if err != nil {
		d.log.Warn("could not save the messages that are waiting", "error", err)
		return
	}
	tmp := f.Name()
	_, werr := f.Write(blob)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp)
		d.log.Warn("could not save the messages that are waiting", "error", errors.Join(werr, cerr))
		return
	}
	if err := os.Rename(tmp, d.opts.WaitingPath); err != nil {
		os.Remove(tmp)
		d.log.Warn("could not save the messages that are waiting", "error", err)
	}
}

// loadWaiting restores what a previous run left waiting.
func (d *Daemon) loadWaiting() {
	if d.opts.WaitingPath == "" {
		return
	}
	raw, err := os.ReadFile(d.opts.WaitingPath)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		d.log.Warn("could not read the messages a previous run left waiting", "error", err)
		return
	}
	var f waitingFile
	if err := json.Unmarshal(raw, &f); err != nil {
		d.log.Warn("could not read the messages a previous run left waiting", "error", err)
		return
	}

	d.waitMu.Lock()
	d.inbound = append(f.Inbound, d.inbound...)
	d.outbound = append(f.Outbound, d.outbound...)
	d.waitMu.Unlock()

	if n := len(f.Inbound) + len(f.Outbound); n > 0 {
		d.log.Info("restored messages a previous run left waiting",
			"incoming", len(f.Inbound), "outgoing", len(f.Outbound))
	}
}
