package host

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/command"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/protocol"
)

// coreChat is a person's chat as a device would name it: account, chat, incarnation, and a
// message in it to target.
type coreChat struct {
	account, chat string
	incarnation   int64
	target        string
}

// chatWith has the test connector deliver a message from `from` to p's login, and returns the
// chat it lands in, as the journal named it.
func (h *harness) chatWith(login networkid.UserLoginID, account, from, msgID string) coreChat {
	h.t.Helper()
	if err := h.net.Incoming(login, networkid.PortalID("dm-"+from), networkid.UserID(from), networkid.MessageID(msgID), "hi", time.Now()); err != nil {
		h.t.Fatal(err)
	}
	msg := h.gw.waitFor(h.t, "the message "+msgID, func(e *protocol.Event) bool {
		return e.Type == protocol.EventMessage && e.Sender != nil && e.Sender.GhostID != "" && e.LoginID == account &&
			h.messageIs(e, msgID)
	})
	current, _, err := h.host.Store.Incarnation(context.Background(), msg.PortalID)
	if err != nil {
		h.t.Fatal(err)
	}
	chat := h.gw.waitFor(h.t, "its chat", func(e *protocol.Event) bool {
		return e.Type == protocol.EventChat && e.PortalID == msg.PortalID && !e.Deleted && e.Incarnation == current
	})
	return coreChat{account: account, chat: msg.PortalID, incarnation: chat.Incarnation, target: msg.EventID}
}

// messageIs says the journaled message is the network's msgID (by the order they arrived: the
// test connector's IDs aren't in the journal, so the newest message not seen before is it).
func (h *harness) messageIs(e *protocol.Event, msgID string) bool {
	h.lock.Lock()
	defer h.lock.Unlock()
	if h.seen == nil {
		h.seen = map[string]bool{}
	}
	if h.seen[e.EventID] {
		return false
	}
	h.seen[e.EventID] = true
	return true
}

func inChat(f *fakeTrust, p *corePerson, kind string, c coreChat) command.Command {
	cmd := f.newCommand(p, kind)
	cmd.Account, cmd.Chat, cmd.Incarnation = c.account, c.chat, c.incarnation
	return cmd
}

// refused posts a relayed command and checks it was refused with this status, nothing reaching
// the connector.
func (h *harness) refused(t *testing.T, name string, cmd protocol.Command, status int) {
	t.Helper()
	before := h.net.Calls()
	got, body := h.command(cmd)
	if got != status {
		t.Fatalf("%s: %d %s, not %d", name, got, body, status)
	}
	time.Sleep(50 * time.Millisecond)
	after := h.net.Calls()
	for kind, n := range after {
		// The fixture's own background work (its presence, refused for want of a permit, and its
		// account socket's redials) isn't a command's.
		if n != before[kind] && kind != "fetchMessages" && kind != "presenceRefused" && kind != "dialRefused" {
			t.Fatalf("%s: the connector got a %s call", name, kind)
		}
	}
}

// The one verifier at admission (ADR 0016 of the v2 repository, phase 3 slice 3b): every refusal
// of the row, nothing refused reaching the connector, and the commands it admits built from what
// was signed only.
func TestSignedCommandVerifier(t *testing.T) {
	trust := newFakeTrust(t)
	gw := newFakeGateway(t, "alice", "mallory")
	var hold atomic.Bool
	dir := t.TempDir()
	h := startHost(t, dir, gw, withTrust(trust, &hold))
	alice := trust.bind(t, "alice")
	mallory := trust.bind(t, "mallory")
	account := h.coreLogin(trust, alice, "alice-net")
	malloryAccount := h.coreLogin(trust, mallory, "mallory-net")
	aliceLogin := networkid.UserLoginID("alice-net")
	bob := h.chatWith(aliceLogin, account, "bob", "m-bob-1")
	carol := h.chatWith(aliceLogin, account, "carol", "m-carol-1")
	if bob.incarnation != 1 || carol.incarnation != 1 {
		t.Fatalf("incarnations %d %d", bob.incarnation, carol.incarnation)
	}

	// A good reaction reaches the connector, built from what was signed.
	react := inChat(trust, alice, command.KindReact, bob)
	react.Target, react.Key = bob.target, "👍"
	h.mustCommand(trust.signed(t, alice, react, signedOpts{relayed: func(c *protocol.Command) {
		// A hostile relay's extras: dropped, the gateway's notAfter included.
		c.NotAfter, c.PortalID, c.TargetEventID, c.Key, c.LoginID = 1, carol.chat, carol.target, "💣", malloryAccount
	}}))
	waitCalls(t, h, "reaction", 1)

	reactAgain := func() command.Command {
		c := inChat(trust, alice, command.KindReact, bob)
		c.Target, c.Key = bob.target, "🎉"
		return c
	}
	// Unsigned, and every relayed shape but `signed`.
	h.refused(t, "an unsigned command", protocol.Command{CommandID: "outbox-1", Type: protocol.CommandReact, UserID: "alice",
		LoginID: account, PortalID: bob.chat, TargetEventID: bob.target, Key: "👍"}, http.StatusForbidden)
	h.refused(t, "a signed type with nothing", protocol.Command{CommandID: "outbox-2", Type: protocol.CommandSigned, UserID: "alice"}, http.StatusForbidden)
	// A wrong signature: another key's, and SK's over another command.
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	c := reactAgain()
	raw, _ := command.Encode(&c)
	h.refused(t, "another key's signature", trust.signed(t, alice, c, signedOpts{sig: command.Sign(other, command.Digest(raw))}), http.StatusForbidden)
	c2 := reactAgain()
	raw2, _ := command.Encode(&c2)
	h.refused(t, "SK's signature over another command", trust.signed(t, alice, c, signedOpts{sig: command.Sign(alice.sk, command.Digest(raw2))}), http.StatusForbidden)
	// A grant for another digest; a grant of another op; an ambient grant for a reaction.
	g2, _ := trust.grant(alice, command.KindReact, command.Context(raw2), nil)
	h.refused(t, "a grant for another digest", trust.signed(t, alice, reactAgain(), signedOpts{grant: g2}), http.StatusForbidden)
	h.refused(t, "a grant of another op", trust.signed(t, alice, reactAgain(), signedOpts{grantMod: func(h, c map[string]any) { c["op"] = "send" }}), http.StatusForbidden)
	amb, _ := trust.ambientGrant(alice, nil)
	h.refused(t, "an ambient grant for a reaction", trust.signed(t, alice, reactAgain(), signedOpts{grant: amb}), http.StatusForbidden)
	// A Messages step or session token shape as a grant (Core's own key, another typ/audience).
	h.refused(t, "a step token as a grant", trust.signed(t, alice, reactAgain(), signedOpts{grantMod: func(h, c map[string]any) {
		h["typ"], c["aud"] = "trioditis-messages-step+jwt", "trioditis:messages:step"
	}}), http.StatusForbidden)
	h.refused(t, "a session token as a grant", trust.signed(t, alice, reactAgain(), signedOpts{grantMod: func(h, c map[string]any) {
		h["typ"], c["aud"] = "trioditis-messages+jwt", "trioditis:messages"
	}}), http.StatusForbidden)
	// Expired, and another person's grant.
	h.refused(t, "an expired grant", trust.signed(t, alice, reactAgain(), signedOpts{grantMod: func(h, c map[string]any) {
		now := time.Now().Unix()
		c["iat"], c["exp"] = now-200, now-140
	}}), http.StatusForbidden)
	h.refused(t, "a wrong sub", trust.signed(t, alice, reactAgain(), signedOpts{grantMod: func(h, c map[string]any) { c["sub"] = mallory.sub }}), http.StatusForbidden)
	// Wrong epochs and key version, each.
	for name, change := range map[string]func(*command.Command){
		"rep":          func(c *command.Command) { c.Rep = 2 },
		"bridge epoch": func(c *command.Command) { c.BridgeEpoch = 2 },
		"pin epoch":    func(c *command.Command) { c.PinEpoch = 2 },
		"kv":           func(c *command.Command) { c.KV = 2 },
		"iss":          func(c *command.Command) { c.Iss = "https://other.example.test" },
	} {
		c := reactAgain()
		change(&c)
		h.refused(t, "a wrong "+name, trust.signed(t, alice, c, signedOpts{}), http.StatusConflict)
	}
	// The grant's rep not the files' (a stale grant).
	h.refused(t, "a grant at another rep", trust.signed(t, alice, reactAgain(), signedOpts{grantMod: func(h, c map[string]any) { c["rep"] = 2 }}), http.StatusForbidden)
	// An unknown kind, an extra field, a kind no host runs yet (login renewal).
	good, _ := command.Encode(&c2)
	unknown := strings.Replace(string(good), "react", "reapt", 1)
	h.refused(t, "an unknown kind", trust.signed(t, alice, c2, signedOpts{canonical: []byte(unknown)}), http.StatusBadRequest)
	extra := append(append([]byte{}, good...), command.Frame([]byte("zz"), []byte("1"))...)
	h.refused(t, "an extra field", trust.signed(t, alice, c2, signedOpts{canonical: extra}), http.StatusBadRequest)
	renew := trust.newCommand(alice, command.KindLoginRenew)
	renew.Network, renew.Session = "testnet", "cmd_0000000000000001"
	h.refused(t, "a kind no host runs yet", trust.signed(t, alice, renew, signedOpts{}), http.StatusBadRequest)
	// Another person's account, a chat of another account, a target in another chat, a reply to
	// one, a retired or unknown incarnation.
	c = reactAgain()
	c.Account = malloryAccount
	h.refused(t, "another person's account", trust.signed(t, alice, c, signedOpts{}), http.StatusConflict)
	c = reactAgain()
	c.Target = carol.target
	h.refused(t, "a target in another chat", trust.signed(t, alice, c, signedOpts{}), http.StatusConflict)
	c = reactAgain()
	c.Incarnation = 2
	h.refused(t, "an incarnation the chat doesn't have yet", trust.signed(t, alice, c, signedOpts{}), http.StatusConflict)
	read := inChat(trust, alice, command.KindRead, bob)
	read.UpTo = carol.target
	ambGrant, ambJti := trust.ambientGrant(alice, nil)
	read.Grant = ambJti
	h.refused(t, "a read cursor in another chat", trust.signed(t, alice, read, signedOpts{ambient: ambGrant}), http.StatusConflict)
	// A sealed payload that isn't the one the command names.
	edit := inChat(trust, alice, command.KindEdit, bob)
	edit.Target, edit.SendID = bob.target, "edit_0123456789abcdef"
	env := h.sealForBridge("alice", edit.SendID, protocol.MessagePlaintext{Type: "text", Body: "edited"})
	other2 := h.sealForBridge("alice", edit.SendID, protocol.MessagePlaintext{Type: "text", Body: "swapped"})
	edit.Payload = sealedHash(env)
	h.refused(t, "a substituted sealed payload", trust.signed(t, alice, edit, signedOpts{sealed: other2}), http.StatusBadRequest)
	h.refused(t, "no sealed payload", trust.signed(t, alice, edit, signedOpts{}), http.StatusBadRequest)

	// Replays: the same grant for another command; a command ID used again with other contents.
	first := reactAgain()
	firstRaw, _ := command.Encode(&first)
	grant, _ := trust.grant(alice, command.KindReact, command.Context(firstRaw), nil)
	h.mustCommand(trust.signed(t, alice, first, signedOpts{grant: grant}))
	waitCalls(t, h, "reaction", 2)
	h.refused(t, "a grant redeemed before, with the same command under another ID", trust.signed(t, alice, func() command.Command {
		c := first
		c.CommandID = "cmd_9999999999999999"
		return c
	}(), signedOpts{grant: grant}), http.StatusForbidden) // its digest isn't the grant's
	conflict := first
	conflict.Key = "🙃"
	h.refused(t, "a command ID used again with other contents", trust.signed(t, alice, conflict, signedOpts{}), http.StatusConflict)
	// The same command delivered again (the relay's retry) is answered as stored, and doesn't run again.
	before := h.net.Calls()["reaction"]
	if status, body := h.command(trust.signed(t, alice, first, signedOpts{})); status != http.StatusAccepted {
		t.Fatalf("a repeat: %d %s", status, body)
	}
	time.Sleep(200 * time.Millisecond)
	if h.net.Calls()["reaction"] != before {
		t.Fatal("a repeat ran again")
	}

	// Concurrent duplicates enqueue once.
	dup := reactAgain()
	dup.Key = "🔥"
	payload := trust.signed(t, alice, dup, signedOpts{})
	var wg sync.WaitGroup
	statuses := make([]int, 8)
	for i := range statuses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i], _ = h.command(payload)
		}()
	}
	wg.Wait()
	for _, s := range statuses {
		if s != http.StatusAccepted {
			t.Fatalf("concurrent duplicates: %v", statuses)
		}
	}
	waitCalls(t, h, "reaction", 3)
	time.Sleep(300 * time.Millisecond)
	if n := h.net.Calls()["reaction"]; n != 3 {
		t.Fatalf("concurrent duplicates reached the connector %d times", n-2)
	}

	// The ambient grant: typing and read only, its command naming it, an absolute cutoff, and
	// every command once, even across a restart.
	typing := inChat(trust, alice, command.KindTyping, bob)
	typing.Typing, typing.Grant = true, ambJti
	h.mustCommand(trust.signed(t, alice, typing, signedOpts{ambient: ambGrant}))
	waitCalls(t, h, "typing", 1)
	h.refused(t, "an ambient command again", trust.signed(t, alice, typing, signedOpts{ambient: ambGrant}), http.StatusConflict)
	otherAmb, _ := trust.ambientGrant(alice, nil)
	stale := inChat(trust, alice, command.KindTyping, bob)
	stale.Grant = ambJti
	h.refused(t, "an ambient command naming another grant", trust.signed(t, alice, stale, signedOpts{ambient: otherAmb}), http.StatusForbidden)
	sendGrant, sendJti := trust.grant(alice, command.KindSend, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", nil)
	stale = inChat(trust, alice, command.KindTyping, bob)
	stale.Grant = sendJti
	h.refused(t, "typing under a send grant", trust.signed(t, alice, stale, signedOpts{ambient: sendGrant}), http.StatusForbidden)
	long, longJti := trust.ambientGrant(alice, func(h, c map[string]any) { c["exp"] = c["iat"].(int64) + 121 })
	stale = inChat(trust, alice, command.KindTyping, bob)
	stale.Grant = longJti
	h.refused(t, "an ambient grant longer than 120 s", trust.signed(t, alice, stale, signedOpts{ambient: long}), http.StatusForbidden)
	// 120 s after it was issued, its own commands are refused, however recent the command.
	near, nearJti := trust.ambientGrant(alice, func(h, c map[string]any) {
		now := time.Now().Unix()
		c["iat"], c["exp"] = now-118, now+2
	})
	cut := inChat(trust, alice, command.KindRead, bob)
	cut.UpTo, cut.Grant = bob.target, nearJti
	h.host.Connector.SetClock(func() time.Time { return time.Now().Add(3 * time.Second) })
	h.refused(t, "an ambient command past the grant's 120 s", trust.signed(t, alice, cut, signedOpts{ambient: near}), http.StatusForbidden)
	h.host.Connector.SetClock(nil)
	h.mustCommand(trust.signed(t, alice, cut, signedOpts{ambient: near}))
	waitCalls(t, h, "readReceipt", 1)

	// A grant's exp is exclusive, to the nanosecond: good just before it, refused at it, at
	// admission and at the last check before the connector, ordinary and ambient alike.
	exp := time.Now().Unix() + 30
	at := time.Unix(exp, 0)
	justBefore := at.Add(-time.Nanosecond)
	expiring := func(h, c map[string]any) { c["iat"], c["exp"] = exp-60, exp }
	// Each with a key of its own: the network takes the same reaction again as nothing new.
	keys := []string{"⏰", "⌛", "⏳", "🕰️"}
	reactWith := func() command.Command {
		c := inChat(trust, alice, command.KindReact, bob)
		c.Target, c.Key = bob.target, keys[0]
		keys = keys[1:]
		return c
	}
	h.host.Connector.SetClock(func() time.Time { return at })
	h.refused(t, "an ordinary grant at its exp", trust.signed(t, alice, reactWith(), signedOpts{grantMod: expiring}), http.StatusForbidden)
	reactions := h.net.Calls()["reaction"]
	h.host.Connector.SetClock(func() time.Time { return justBefore })
	h.mustCommand(trust.signed(t, alice, reactWith(), signedOpts{grantMod: expiring}))
	waitCalls(t, h, "reaction", reactions+1)
	ambientExpiring := func(h, c map[string]any) { c["iat"], c["exp"] = exp-100, exp }
	edge, edgeJti := trust.ambientGrant(alice, ambientExpiring)
	atExp := inChat(trust, alice, command.KindRead, bob)
	atExp.UpTo, atExp.Grant = bob.target, edgeJti
	h.host.Connector.SetClock(func() time.Time { return at })
	h.refused(t, "an ambient grant at its exp", trust.signed(t, alice, atExp, signedOpts{ambient: edge}), http.StatusForbidden)
	reads := h.net.Calls()["readReceipt"]
	edge2, edge2Jti := trust.ambientGrant(alice, ambientExpiring)
	read2 := inChat(trust, alice, command.KindRead, bob)
	read2.UpTo, read2.Grant = bob.target, edge2Jti
	h.host.Connector.SetClock(func() time.Time { return justBefore })
	h.mustCommand(trust.signed(t, alice, read2, signedOpts{ambient: edge2}))
	waitCalls(t, h, "readReceipt", reads+1)
	// Admitted a nanosecond before exp, reaching the last check at exp: never run.
	for name, signed := range map[string]func() protocol.Command{
		"ordinary": func() protocol.Command {
			return trust.signed(t, alice, reactWith(), signedOpts{grantMod: expiring})
		},
		"ambient": func() protocol.Command {
			g, jti := trust.ambientGrant(alice, ambientExpiring)
			r := inChat(trust, alice, command.KindRead, bob)
			r.UpTo, r.Grant = bob.target, jti
			return trust.signed(t, alice, r, signedOpts{ambient: g})
		},
	} {
		cmd := signed()
		var calls atomic.Int64
		h.host.Connector.SetClock(func() time.Time {
			if calls.Add(1) == 1 {
				return justBefore
			}
			return at
		})
		counts := h.net.Calls()
		h.mustCommand(cmd)
		time.Sleep(300 * time.Millisecond)
		if calls.Load() < 2 {
			t.Fatalf("%s: the last check didn't run", name)
		}
		for kind, n := range h.net.Calls() {
			if n != counts[kind] && kind != "fetchMessages" {
				t.Fatalf("%s: admitted before exp and run at it: a %s call", name, kind)
			}
		}
	}
	h.host.Connector.SetClock(nil)

	// A chat deleted and made again: the old incarnation is retired.
	if err := h.net.DeleteChat(aliceLogin, "dm-bob"); err != nil {
		t.Fatal(err)
	}
	h.gw.waitFor(t, "the deletion", func(e *protocol.Event) bool {
		return e.Type == protocol.EventChat && e.PortalID == bob.chat && e.Deleted && e.Incarnation == 1
	})
	h.refused(t, "a retired incarnation", trust.signed(t, alice, reactAgain(), signedOpts{}), http.StatusConflict)
	bob2 := h.chatWith(aliceLogin, account, "bob", "m-bob-2")
	if bob2.chat != bob.chat || bob2.incarnation != 2 {
		t.Fatalf("the chat made again: %s %d", bob2.chat, bob2.incarnation)
	}
	c = inChat(trust, alice, command.KindReact, bob2)
	c.Target, c.Key = bob2.target, "👀"
	h.refused(t, "the chat made again, named at its old incarnation", trust.signed(t, alice, func() command.Command {
		old := c
		old.Incarnation = 1
		return old
	}(), signedOpts{}), http.StatusConflict)
	h.mustCommand(trust.signed(t, alice, c, signedOpts{}))

	// A host restart: an ambient command's replay is still refused.
	replay := trust.signed(t, alice, typing, signedOpts{ambient: ambGrant})
	h.host.Stop()
	h = startHost(t, dir, gw, withTrust(trust, &hold))
	defer h.host.Stop()
	h.refused(t, "an ambient command's replay after a restart", replay, http.StatusConflict)

	// The trust service and the files disagreeing on rep: refused (closed).
	trust.lock.Lock()
	trust.servedRep = 2
	trust.lock.Unlock()
	h.refused(t, "the trust service ahead of the files", trust.signed(t, alice, reactAgain(), signedOpts{}), http.StatusServiceUnavailable)
	trust.lock.Lock()
	trust.servedRep = 1
	trust.lock.Unlock()

	// A command admitted, then the binding's pin epoch moves before it runs: refused at its last
	// check, never reaching the connector.
	hold.Store(true)
	moved := inChat(trust, alice, command.KindReact, bob2)
	moved.Target, moved.Key = bob2.target, "⏳"
	h.mustCommand(trust.signed(t, alice, moved, signedOpts{}))
	before = h.net.Calls()["reaction"]
	trust.lock.Lock()
	alice.pin = 2
	trust.lock.Unlock()
	hold.Store(false)
	time.Sleep(6 * time.Second)
	if h.net.Calls()["reaction"] != before {
		t.Fatal("a command admitted under the old pin epoch ran")
	}
}

func waitCalls(t *testing.T, h *harness, kind string, n int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if h.net.Calls()[kind] >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s calls: %d, not %d", kind, h.net.Calls()[kind], n)
}
