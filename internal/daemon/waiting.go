package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Danielrp551/claudio/internal/ccpeer"
	"github.com/Danielrp551/claudio/internal/durable"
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
	if d.opts.WaitingPath == "" || d.waitingUntouchable {
		return
	}
	blob, err := json.MarshalIndent(waitingFile{Inbound: d.inbound, Outbound: d.outbound}, "", "  ")
	if err != nil {
		d.log.Warn("could not encode the messages that are waiting", "error", err)
		return
	}
	// Flushed, because these are messages their senders were told were
	// accepted. A folder that could not be flushed afterwards still leaves the
	// file written, which is worth a line in the log and nothing more.
	// A folder that could not be flushed is logged by the hook the command
	// installed, once.
	if err := durable.WriteFile(d.opts.WaitingPath, blob, 0o600); !durable.Written(err) {
		d.log.Warn("could not save the messages that are waiting", "error", err)
	}
}

// leaveWaitingAlone makes this run keep its queue of waiting messages in memory
// only, and says so, because the file on disk holds something this run could
// not read and must not replace.
func (d *Daemon) leaveWaitingAlone(why string) {
	d.waitMu.Lock()
	d.waitingUntouchable = true
	d.waitMu.Unlock()

	d.log.Error("the messages a previous run left waiting are in a file this run cannot use; "+
		"it is left as it is, and this run keeps waiting messages in memory only",
		"path", d.opts.WaitingPath, "reason", why)
	d.noteFile(fmt.Sprintf("the messages a previous run left waiting, at %s: %s. "+
		"The file is left as it is, and until the connector is started again with it readable or moved away, "+
		"messages waiting now are kept in memory only, and saved on the way out in a file of their own",
		d.opts.WaitingPath, strings.TrimSuffix(why, ".")))
}

// keepQueueOfThisRun saves, on the way out, the messages a run kept in memory
// only because the file of waiting messages could not be used. Their senders
// were told they were accepted, so they are not dropped: they go to a new file
// beside the one left alone, which never replaces anything, and the log says
// where and how many. A person, or the next start once the file is readable,
// takes it from there.
func (d *Daemon) keepQueueOfThisRun() {
	d.waitMu.Lock()
	defer d.waitMu.Unlock()
	if !d.waitingUntouchable || len(d.inbound)+len(d.outbound) == 0 {
		return
	}

	n := len(d.inbound) + len(d.outbound)
	path := d.opts.WaitingPath + ".run-" + time.Now().UTC().Format("20060102T150405.000000000Z")
	blob, err := json.MarshalIndent(waitingFile{Inbound: d.inbound, Outbound: d.outbound}, "", "  ")
	if err == nil {
		err = durable.CreateFile(path, blob, 0o600)
	}
	if !durable.Written(err) {
		d.log.Error("messages that were waiting are lost: they were kept in memory only, and saving them on the way out failed",
			"count", n, "error", err)
		return
	}
	d.log.Error("messages that were waiting were kept in memory only this run, and are saved on the way out in a file of their own",
		"count", n, "path", path, "leftAlone", d.opts.WaitingPath)
}

// loadWaiting restores what a previous run left waiting.
func (d *Daemon) loadWaiting() {
	if d.opts.WaitingPath == "" {
		return
	}
	var raw []byte
	err := durable.Retry(func() error {
		var err error
		raw, err = os.ReadFile(d.opts.WaitingPath)
		return err
	})
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		// The file may hold good messages this run cannot read. Writing it
		// later would replace them, so this run leaves it alone.
		d.leaveWaitingAlone("cannot be read: " + err.Error())
		return
	}
	var f waitingFile
	if err := json.Unmarshal(raw, &f); err != nil {
		// Starting with an empty queue is right, but the next save would write
		// over this file, and the messages in it, which their senders were told
		// were accepted, would be gone without a trace. So it is moved aside.
		aside, serr := durable.SetAside(d.opts.WaitingPath, time.Now())
		if serr != nil {
			d.leaveWaitingAlone(durable.Damage(raw) + ", and it could not be set aside: " + serr.Error())
			return
		}
		d.noteSetAside("the messages a previous run left waiting", d.opts.WaitingPath, aside, durable.Damage(raw))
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
