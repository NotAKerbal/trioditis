//go:build !race

package host

import (
	"context"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridgev2"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/command"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/protocol"
)

// A stalled attempt never inherits a later attempt's permit, and its late outcome never changes
// the later attempt's (ADR 0016 of the v2 repository, slice 3c, review repair). Attempt A of a
// sendId stalls before its check until bridgev2 has stopped waiting for it, the host has settled
// it failed (never crossed) and released its chat; attempt B, a new command with a fresh grant,
// takes the sendId and stalls at the same point; both are released together, A going first. Only B's content
// reaches the provider, once, under B's command; A's outcome changes nothing. (bridgev2's
// backgrounding of a handler races its own caller under -race, as TestBackgroundedHandlers
// says, so this runs without it.)
func TestAStalledAttemptNeverSendsUnderALaterOne(t *testing.T) {
	g := startGated(t)
	ticks := bridgev2.EventHandlingTimeoutTicks
	bridgev2.EventHandlingTimeoutTicks = 0
	t.Cleanup(func() { bridgev2.EventHandlingTimeoutTicks = ticks })
	g.host.Connector.SendTimeout = 200 * time.Millisecond
	stalls := g.net.Stalls()
	sendID := nextSendID()
	sendWith := func(body string) (protocol.Command, string) {
		c := inChat(g.trust, g.alice, command.KindSend, g.chat)
		c.SendID = sendID
		env := g.sealForBridge("alice", sendID, protocol.MessagePlaintext{Type: "text", Body: body})
		c.Payload = sealedHash(env)
		return g.trust.signed(g.t, g.alice, c, signedOpts{sealed: env}), c.CommandID
	}
	sendsBefore := g.count("send")
	sentBefore := len(g.net.Sent())

	stalls.Hold("before-check-send")
	a, aID := sendWith("old content")
	g.mustCommand(a)
	waitUntil(t, "A at its stall", 10*time.Second, func() bool { return stalls.Reached("before-check-send") == 1 })
	failed := g.gw.waitFor(t, "A settled failed, never crossed", statusFor(sendID, protocol.StatusFailed))
	if failed.Error != protocol.ErrNotConnected {
		t.Fatalf("A settled %s/%s", failed.Status, failed.Error)
	}

	b, bID := sendWith("new content")
	g.mustCommand(b)
	waitUntil(t, "B at the same stall, A still held", 20*time.Second, func() bool { return stalls.Reached("before-check-send") == 2 })
	stalls.Release("before-check-send")

	g.gw.waitFor(t, "B sent", statusFor(sendID, protocol.StatusSent))
	time.Sleep(1500 * time.Millisecond)
	var bodies []string
	for _, s := range g.net.Sent()[sentBefore:] {
		bodies = append(bodies, s.Body)
	}
	if len(bodies) != 1 || bodies[0] != "new content" {
		t.Fatalf("the connector sent %q", bodies)
	}
	var cmds []string
	for _, r := range g.prov.Records() {
		if r.Type == "send" {
			cmds = append(cmds, r.Command)
		}
	}
	if len(cmds) != sendsBefore+1 || cmds[len(cmds)-1] != bID {
		t.Fatalf("the provider got sends under %q; B is %s, A %s", cmds[sendsBefore:], bID, aID)
	}
	// A's late outcome changed nothing: the row is B's, sent and crossed, and the last status
	// reported for the sendId is B's.
	out, err := g.host.Store.GetOutgoing(context.Background(), "alice", sendID)
	if err != nil || out.CommandID != bID || out.Status != protocol.StatusSent || !out.Crossed {
		t.Fatalf("the row: %+v %v", out, err)
	}
	var last *protocol.Event
	for _, e := range g.gw.snapshot() {
		if e.Type == protocol.EventSendStatus && e.ClientMessageID == sendID {
			last = e
		}
	}
	if last == nil || last.Status != protocol.StatusSent {
		t.Fatalf("the last status reported: %+v", last)
	}
	// And A, settled before it ran, had no permit left at the gate.
	if effect := g.net.Calls()["notWritten:send:no_permit"]; effect != 1 {
		t.Fatalf("A ended %v", g.net.Calls())
	}
}
