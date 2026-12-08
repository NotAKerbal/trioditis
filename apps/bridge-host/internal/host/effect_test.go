package host

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/blake2b"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/command"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/effect"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/protocol"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/seal"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/store"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/testconnector"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/testconnector/provider"
)

// The effect gate end to end (ADR 0016 of the v2 repository, phase 3 slice 3c): a core-mode host
// on the fixture's connector with the fake provider, every class written over a socket or HTTP
// through the gate.

type gatedHarness struct {
	*harness
	trust   *fakeTrust
	prov    *provider.Provider
	alice   *corePerson
	account string
	chat    coreChat
	offset  *atomic.Int64
	sockets string
	web     string
	hold    *atomic.Bool
}

const aliceLogin = networkid.UserLoginID("alice-net")

func shortWire(t *testing.T) {
	ack, reconnect, ping, presence := testconnector.AckWait, testconnector.ReconnectDelay, testconnector.PingEvery, testconnector.PresenceEvery
	testconnector.AckWait, testconnector.ReconnectDelay = time.Second, 100*time.Millisecond
	testconnector.PingEvery, testconnector.PresenceEvery = 300*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() {
		testconnector.AckWait, testconnector.ReconnectDelay, testconnector.PingEvery, testconnector.PresenceEvery = ack, reconnect, ping, presence
	})
}

func newProviderServer(t *testing.T) (*provider.Provider, string, string) {
	t.Helper()
	prov := provider.New("")
	sock, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	web, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go prov.Serve(ctx, sock, web)
	return prov, sock.Addr().String(), "http://" + web.Addr().String()
}

// gatedHost builds a gated core-mode host on dir with the provider, its clock offset by offset.
func gatedHost(t *testing.T, dir string, gw *fakeGateway, trust *fakeTrust, hold *atomic.Bool, sockets, web string, offset *atomic.Int64) *harness {
	t.Helper()
	h := buildHost(t, dir, gw, withTrust(trust, hold), func(c *Config) {
		c.Gated = true
		c.FencePoll = 50 * time.Millisecond
	})
	h.net.Provider = &testconnector.ProviderConfig{Socket: sockets, HTTP: web}
	h.host.Connector.Clock = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	if err := h.host.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return h
}

func startGated(t *testing.T) *gatedHarness {
	t.Helper()
	shortWire(t)
	trust := newFakeTrust(t)
	gw := newFakeGateway(t, "alice")
	prov, sockets, web := newProviderServer(t)
	var hold atomic.Bool
	var offset atomic.Int64
	h := gatedHost(t, t.TempDir(), gw, trust, &hold, sockets, web, &offset)
	t.Cleanup(h.host.Stop)
	g := &gatedHarness{harness: h, trust: trust, prov: prov, offset: &offset, sockets: sockets, web: web, hold: &hold}
	g.alice = trust.bind(t, "alice")
	g.account = h.coreLogin(trust, g.alice, string(aliceLogin))
	g.waitConnected()
	g.chat = h.chatWith(aliceLogin, g.account, "bob", "m-bob-1")
	return g
}

func (g *gatedHarness) waitConnected() {
	g.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !g.net.Connected(aliceLogin) {
		if time.Now().After(deadline) {
			g.t.Fatal("the account never connected to the provider")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// count is how many records of a type the provider has (for the account's session, or any).
func (g *gatedHarness) count(typ string) int {
	n := 0
	for _, r := range g.prov.Records() {
		if r.Type == typ {
			n++
		}
	}
	return n
}

func (g *gatedHarness) refusals() int64 {
	var n int64
	for _, v := range effect.Process().Refusals() {
		n += v
	}
	return n
}

func waitUntil(t *testing.T, what string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var sendCounter atomic.Int64

func nextSendID() string { return fmt.Sprintf("send_%016d", sendCounter.Add(1)) }

// send is a signed send of text under sendID.
func (g *gatedHarness) send(sendID string, attach bool) protocol.Command {
	c := inChat(g.trust, g.alice, command.KindSend, g.chat)
	c.SendID = sendID
	plain := protocol.MessagePlaintext{Type: "text", Body: "hello " + sendID}
	if attach {
		data := []byte("a file for " + sendID)
		mediaID := "media_" + strings.TrimPrefix(sendID, "send_")
		enc, err := seal.EncryptMedia(data, "alice", mediaID)
		if err != nil {
			g.t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(g.dir, "media", "testnet", mediaID), enc.Ciphertext, 0o600); err != nil {
			g.t.Fatal(err)
		}
		sum := blake2b.Sum256(enc.Ciphertext)
		c.Attachments = []string{command.Encode64(sum[:])}
		plain = protocol.MessagePlaintext{Type: "file", Body: "f.txt",
			Attachments: []protocol.Attachment{{MediaID: mediaID, Mime: "text/plain", Size: len(data), Name: "f.txt", Key: enc.Key, Nonce: enc.Nonce}}}
	}
	env := g.sealForBridge("alice", sendID, plain)
	c.Payload = sealedHash(env)
	return g.trust.signed(g.t, g.alice, c, signedOpts{sealed: env})
}

func statusFor(sendID, status string) func(*protocol.Event) bool {
	return func(e *protocol.Event) bool {
		return e.Type == protocol.EventSendStatus && e.ClientMessageID == sendID && e.Status == status
	}
}

// ownMessage sends a message that goes out, and returns its event ID (a target for an edit or
// a redaction).
func (g *gatedHarness) ownMessage() string {
	g.t.Helper()
	sendID := nextSendID()
	g.mustCommand(g.send(sendID, false))
	st := g.gw.waitFor(g.t, "sent "+sendID, statusFor(sendID, protocol.StatusSent))
	return st.EventID
}

// class is one effect class: the command that makes it, the stall point just before its check,
// and what the provider records for it.
type class struct {
	name, point, record string
	ambient             bool
	login               bool
	issue               func(g *gatedHarness) protocol.Command
}

var loginCounter, typingToggle atomic.Int64

func (g *gatedHarness) classes() []class {
	return []class{
		{name: "send", point: "before-check-send", record: "send", issue: func(g *gatedHarness) protocol.Command { return g.send(nextSendID(), false) }},
		{name: "media upload", point: "before-check-upload", record: "upload", issue: func(g *gatedHarness) protocol.Command { return g.send(nextSendID(), true) }},
		{name: "edit", point: "before-check-edit", record: "edit", issue: func(g *gatedHarness) protocol.Command {
			target := g.ownMessage()
			c := inChat(g.trust, g.alice, command.KindEdit, g.chat)
			c.Target, c.SendID = target, nextSendID()
			env := g.sealForBridge("alice", c.SendID, protocol.MessagePlaintext{Type: "text", Body: "edited"})
			c.Payload = sealedHash(env)
			return g.trust.signed(g.t, g.alice, c, signedOpts{sealed: env})
		}},
		{name: "reaction", point: "before-check-react", record: "react", issue: func(g *gatedHarness) protocol.Command {
			c := inChat(g.trust, g.alice, command.KindReact, g.chat)
			c.Target, c.Key = g.chat.target, fmt.Sprintf("r%d", sendCounter.Add(1))
			return g.trust.signed(g.t, g.alice, c, signedOpts{})
		}},
		{name: "redaction", point: "before-check-redact", record: "redact", issue: func(g *gatedHarness) protocol.Command {
			target := g.ownMessage()
			c := inChat(g.trust, g.alice, command.KindRedact, g.chat)
			c.Target = target
			return g.trust.signed(g.t, g.alice, c, signedOpts{})
		}},
		{name: "read", point: "before-check-read", record: "read", ambient: true, issue: func(g *gatedHarness) protocol.Command {
			c := inChat(g.trust, g.alice, command.KindRead, g.chat)
			c.UpTo = g.chat.target
			grant, jti := g.trust.ambientGrant(g.alice, nil)
			c.Grant = jti
			return g.trust.signed(g.t, g.alice, c, signedOpts{ambient: grant})
		}},
		{name: "typing", point: "before-check-typing", record: "typing", ambient: true, issue: func(g *gatedHarness) protocol.Command {
			c := inChat(g.trust, g.alice, command.KindTyping, g.chat)
			// bridgev2 passes on a change of typing state only, so it alternates.
			c.Typing = typingToggle.Add(1)%2 == 1
			grant, jti := g.trust.ambientGrant(g.alice, nil)
			c.Grant = jti
			return g.trust.signed(g.t, g.alice, c, signedOpts{ambient: grant})
		}},
		{name: "history request", point: "before-check-history", record: "history", issue: func(g *gatedHarness) protocol.Command {
			c := inChat(g.trust, g.alice, command.KindBackfill, g.chat)
			c.Limit = 10
			return g.trust.signed(g.t, g.alice, c, signedOpts{})
		}},
		{name: "contact sync", point: "before-check-contacts", record: "contacts", issue: func(g *gatedHarness) protocol.Command {
			c := g.trust.newCommand(g.alice, command.KindContacts)
			c.Account = g.account
			return g.trust.signed(g.t, g.alice, c, signedOpts{})
		}},
		{name: "login step", point: "before-check-login-step", record: "login-step", login: true},
		{name: "install", point: "before-check-install", record: "", login: true},
		{name: "login dial", point: "before-login-dial", record: "hello-login", login: true},
	}
}

// move is a change made while an effect is stalled before its check, and its undoing.
type move struct {
	name     string
	do, undo func(g *gatedHarness, ambient bool)
	// codes are how a stalled operation may end once released.
	codes map[string]bool
}

var (
	codesEpoch   = map[string]bool{effect.CodeEpoch: true}
	codesUnbound = map[string]bool{effect.CodeUnbound: true}
	// Under a fence the account's socket is closed too, so a write on it ends not connected;
	// a dial, an HTTP request and the install meet the fence at the gate.
	codesFence = map[string]bool{effect.CodeFenced: true, "not_connected": true}
)

func (g *gatedHarness) moves() []move {
	f := g.trust
	return []move{
		{name: "the grant's deadline", codes: map[string]bool{effect.CodeExpired: true}, do: func(g *gatedHarness, ambient bool) {
			if ambient {
				g.offset.Store(int64(121 * time.Second))
			} else {
				g.offset.Store(int64(61 * time.Second))
			}
		}, undo: func(g *gatedHarness, _ bool) { g.offset.Store(0) }},
		{name: "the fence", codes: codesFence, do: func(g *gatedHarness, _ bool) {
			f.fenced.Store(true)
			waitUntil(g.t, "the fence to land", 15*time.Second, func() bool {
				state, _ := effect.Process().Fence.State(effect.HostScope)
				return state == effect.Fenced
			})
		}, undo: func(g *gatedHarness, _ bool) {
			f.fenced.Store(false)
			waitUntil(g.t, "the fence to lift", 5*time.Second, func() bool {
				state, _ := effect.Process().Fence.State(effect.HostScope)
				return state == effect.Open
			})
		}},
		{name: "rep", codes: codesEpoch, do: func(g *gatedHarness, _ bool) {
			f.lock.Lock()
			f.rep, f.servedRep = f.rep+1, f.servedRep+1
			f.lock.Unlock()
			f.writeFiles(g.t)
		}, undo: func(g *gatedHarness, _ bool) {
			f.lock.Lock()
			f.rep, f.servedRep = f.rep-1, f.servedRep-1
			f.lock.Unlock()
			f.writeFiles(g.t)
		}},
		{name: "the bridge epoch", codes: codesEpoch, do: func(g *gatedHarness, _ bool) {
			f.lock.Lock()
			f.bridgeEpoch, f.servedBridgeEpoch = f.bridgeEpoch+1, f.servedBridgeEpoch+1
			f.lock.Unlock()
			f.writeFiles(g.t)
		}, undo: func(g *gatedHarness, _ bool) {
			f.lock.Lock()
			f.bridgeEpoch, f.servedBridgeEpoch = f.bridgeEpoch-1, f.servedBridgeEpoch-1
			f.lock.Unlock()
			f.writeFiles(g.t)
		}},
		{name: "the pin epoch", codes: codesEpoch, do: func(g *gatedHarness, _ bool) {
			f.lock.Lock()
			g.alice.pin++
			f.lock.Unlock()
		}, undo: func(g *gatedHarness, _ bool) {
			f.lock.Lock()
			g.alice.pin--
			f.lock.Unlock()
		}},
		{name: "the binding removed", codes: codesUnbound, do: func(g *gatedHarness, _ bool) {
			f.lock.Lock()
			delete(f.bound, "alice")
			f.lock.Unlock()
		}, undo: func(g *gatedHarness, _ bool) {
			f.lock.Lock()
			f.bound["alice"] = g.alice
			f.lock.Unlock()
		}},
		{name: "the binding replaced", codes: codesEpoch, do: func(g *gatedHarness, _ bool) {
			f.lock.Lock()
			g.alice.sub = "person-alice-replaced"
			f.lock.Unlock()
		}, undo: func(g *gatedHarness, _ bool) {
			f.lock.Lock()
			g.alice.sub = "person-alice"
			f.lock.Unlock()
		}},
	}
}

func (g *gatedHarness) helloLogins() int {
	n := 0
	for _, r := range g.prov.Records() {
		if r.Type == "hello" && r.Role == "login" {
			n++
		}
	}
	return n
}

// startLogin connects a new fixture account up to its stall: a connect (and, past the login
// dial, the username) by signed commands. It returns the login session and the username.
func (g *gatedHarness) startLogin(c class) (string, string) {
	g.t.Helper()
	username := fmt.Sprintf("acct-%d", loginCounter.Add(1))
	connect := g.trust.newCommand(g.alice, command.KindConnect)
	connect.Network = "testnet"
	g.mustCommand(g.trust.signed(g.t, g.alice, connect, signedOpts{}))
	session := connect.CommandID
	if c.point == "before-login-dial" {
		return session, username
	}
	step := g.gw.waitFor(g.t, "username step", func(e *protocol.Event) bool {
		return e.Type == protocol.EventLoginStep && e.LoginSessionID == session && e.Step.Type == protocol.StepUserInput
	}).Step
	input := g.trust.newCommand(g.alice, command.KindLoginInput)
	input.Network, input.Session, input.Step = "testnet", session, step.StepID
	env := g.sealForBridge("alice", session+"/"+step.StepID, protocol.LoginSubmitPlaintext{Input: map[string]string{"username": username}})
	input.Payload = sealedHash(env)
	g.mustCommand(g.trust.signed(g.t, g.alice, input, signedOpts{sealed: env}))
	return session, username
}

// The boundary matrix: for each class, the fixture stalls immediately before its check; one of
// the grant's deadline, the fence, rep, the bridge epoch, the pin epoch or the binding (replaced,
// removed) moves; the stall is released; nothing reaches the provider for that class, and a
// send's outcome is never crossed.
func TestEffectGateBoundaryMatrix(t *testing.T) {
	g := startGated(t)
	stalls := g.net.Stalls()
	for _, c := range g.classes() {
		for _, m := range g.moves() {
			t.Run(c.name+"/"+m.name, func(t *testing.T) {
				g.t = t
				before := g.count(c.record)
				if c.record == "hello-login" {
					before = g.helloLogins()
				}
				refusedBefore := g.refusals()
				notWrittenBefore := g.net.Calls()
				stalls.Hold(c.point)
				var session, sendID string
				if c.login {
					session, _ = g.startLogin(c)
				} else {
					cmd := c.issue(g)
					if strings.HasPrefix(c.name, "send") || c.name == "media upload" {
						sendID = sendIDOf(t, cmd)
					}
					g.mustCommand(cmd)
				}
				waitUntil(t, "the stall at "+c.point, 10*time.Second, func() bool { return stalls.Reached(c.point) > 0 })
				m.do(g, c.ambient)
				stalls.Release(c.point)
				waitUntil(t, "the release", 5*time.Second, func() bool { return stalls.Reached(c.point) == 0 })
				// The stalled operation itself ends unwritten: refused at the gate (its code), or,
				// under a fence, with its connection closed by the fence (not_connected).
				point := strings.TrimPrefix(strings.TrimPrefix(c.point, "before-check-"), "before-")
				var code string
				waitUntil(t, "the operation's end", 15*time.Second, func() bool {
					for k, n := range g.net.Calls() {
						if n > notWrittenBefore[k] && strings.HasPrefix(k, "notWritten:"+point+":") {
							code = strings.TrimPrefix(k, "notWritten:"+point+":")
							return true
						}
					}
					return false
				})
				if want := m.codes; !want[code] {
					t.Fatalf("ended %q, not one of %v", code, want)
				}
				_ = refusedBefore
				time.Sleep(300 * time.Millisecond)
				if sendID != "" {
					st := g.gw.waitFor(t, "the send settled", func(e *protocol.Event) bool {
						return e.Type == protocol.EventSendStatus && e.ClientMessageID == sendID && e.Status != protocol.StatusSubmitted
					})
					if st.Status != protocol.StatusFailed {
						t.Fatalf("a send refused at the gate: %s %s", st.Status, st.Error)
					}
					if out, _ := g.host.Store.GetOutgoing(context.Background(), "alice", sendID); out != nil && out.Crossed {
						t.Fatal("the refused send has a crossing record")
					}
				}
				if c.login {
					g.gw.waitFor(t, "the login ended", func(e *protocol.Event) bool {
						return e.Type == protocol.EventLoginStep && e.LoginSessionID == session && e.Step.Type == protocol.StepError
					})
				}
				time.Sleep(100 * time.Millisecond)
				after := g.count(c.record)
				if c.record == "hello-login" {
					after = g.helloLogins()
				}
				if c.record != "" && after != before {
					t.Fatalf("the provider got %d %s after the move", after-before, c.record)
				}
				m.undo(g, c.ambient)
				g.waitConnected()
			})
		}
	}
	g.t = t
	// And with nothing moved, every class reaches the provider.
	for _, c := range g.classes() {
		if c.login || c.record == "" {
			continue
		}
		before := g.count(c.record)
		g.mustCommand(c.issue(g))
		waitUntil(t, c.name+" at the provider", 10*time.Second, func() bool { return g.count(c.record) > before })
	}
}

func sendIDOf(t *testing.T, relayed protocol.Command) string {
	t.Helper()
	var body struct{ Command string }
	if err := json.Unmarshal([]byte(relayed.Signed), &body); err != nil {
		t.Fatal(err)
	}
	raw, _ := command.Decode64(body.Command)
	c, err := command.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return c.SendID
}

// A write queued before a move and written after it sends nothing; a reconnect stalled just
// before its dial and released after the fence lands dials nothing, and the next try after the
// fence lifts connects.
func TestQueuedWritesAndReconnectsMeetTheGate(t *testing.T) {
	g := startGated(t)
	stalls := g.net.Stalls()
	// Typing queued, held between the queue and the write, the fence moved.
	before := g.count("typing")
	refused := g.refusals()
	stalls.Hold("queue-to-write")
	g.mustCommand(g.classes()[6].issue(g))
	waitUntil(t, "the queued typing", 10*time.Second, func() bool { return stalls.Reached("queue-to-write") > 0 })
	g.trust.lock.Lock()
	g.alice.pin++
	g.trust.lock.Unlock()
	stalls.Release("queue-to-write")
	waitUntil(t, "the refusal", 10*time.Second, func() bool { return g.refusals() > refused })
	time.Sleep(100 * time.Millisecond)
	if g.count("typing") != before {
		t.Fatal("a queued typing frame went out after the move")
	}
	g.trust.lock.Lock()
	g.alice.pin--
	g.trust.lock.Unlock()

	// The reconnect: held before its dial, the fence lands (closing the connection), released.
	connects := g.count("connect")
	stalls.Hold("before-dial")
	g.trust.fenced.Store(true)
	waitUntil(t, "the fence", 15*time.Second, func() bool {
		state, _ := effect.Process().Fence.State(effect.HostScope)
		return state == effect.Fenced
	})
	waitUntil(t, "the reconnect at its stall", 10*time.Second, func() bool { return stalls.Reached("before-dial") > 0 })
	stalls.Release("before-dial")
	time.Sleep(500 * time.Millisecond)
	if g.count("connect") != connects {
		t.Fatalf("a fenced reconnect dialled: %d connections", g.count("connect")-connects)
	}
	g.trust.fenced.Store(false)
	g.waitConnected()
	if g.count("connect") != connects+1 {
		t.Fatalf("after the lift: %d connections", g.count("connect")-connects)
	}
}

// sendId (gap 4): a send that never crossed fails and may go again under its sendId, and then
// sends once; one that crossed is unknown when the provider never answers, and a new command
// with its sendId is refused; concurrent commands with one sendId send once; an effect with no
// permit (the fixture's own presence) is refused while reads pass; a redelivery passes only for
// a send that crossed.
func TestSendIDAndCrossings(t *testing.T) {
	g := startGated(t)
	stalls := g.net.Stalls()

	// Never crossed: stalled before its check past the grant's deadline.
	sendID := nextSendID()
	stalls.Hold("before-check-send")
	g.mustCommand(g.send(sendID, false))
	waitUntil(t, "the stall", 10*time.Second, func() bool { return stalls.Reached("before-check-send") > 0 })
	g.offset.Store(int64(61 * time.Second))
	stalls.Release("before-check-send")
	st := g.gw.waitFor(t, "failed", statusFor(sendID, protocol.StatusFailed))
	if st.Error != protocol.ErrExpired {
		t.Fatalf("code %s", st.Error)
	}
	g.offset.Store(0)
	neverCrossedMsg := g.net.MessageFor(sendID)
	sends := g.count("send")
	g.mustCommand(g.send(sendID, false))
	g.gw.waitFor(t, "sent again under its sendId", statusFor(sendID, protocol.StatusSent))
	if g.count("send") != sends+1 {
		t.Fatalf("%d sends", g.count("send")-sends)
	}
	// Once sent, the sendId is spent.
	g.refused(t, "a sendId that crossed", g.send(sendID, false), http.StatusConflict)

	// Crossed, and the provider never answers: unknown; its sendId is refused after.
	unknownID := nextSendID()
	g.prov.Set("withhold", true)
	g.mustCommand(g.send(unknownID, false))
	g.gw.waitFor(t, "unknown", statusFor(unknownID, protocol.StatusUnknown))
	g.prov.Set("withhold", false)
	g.refused(t, "a sendId whose send is unknown", g.send(unknownID, false), http.StatusConflict)

	// The connection dropped just after the frame: unknown too.
	dropID := nextSendID()
	stalls.Hold("drop-after-frame")
	g.mustCommand(g.send(dropID, false))
	g.gw.waitFor(t, "unknown after a drop", statusFor(dropID, protocol.StatusUnknown))
	stalls.Release("drop-after-frame")
	g.waitConnected()

	// Concurrent commands with one sendId send once.
	sameID := nextSendID()
	sends = g.count("send")
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g.command(g.send(sameID, false))
		}()
	}
	wg.Wait()
	g.gw.waitFor(t, "sent once", statusFor(sameID, protocol.StatusSent))
	time.Sleep(500 * time.Millisecond)
	if n := g.count("send") - sends; n != 1 {
		t.Fatalf("one sendId sent %d times", n)
	}

	// Presence (no permit) refused; pings (reads) pass.
	waitUntil(t, "pings", 5*time.Second, func() bool { return g.count("ping") > 2 })
	if g.count("presence") != 0 || g.net.Calls()["presenceRefused"] == 0 {
		t.Fatalf("presence: %d at the provider, %d refused", g.count("presence"), g.net.Calls()["presenceRefused"])
	}

	// Redelivery: passes for a send that crossed, never for one that didn't.
	sentMsg := g.net.MessageFor(sameID)
	redelivered := g.count("redeliver")
	g.prov.Retry(string(aliceLogin), sentMsg)
	waitUntil(t, "the redelivery", 5*time.Second, func() bool { return g.count("redeliver") == redelivered+1 })
	if neverCrossedMsg == "" {
		t.Fatal("no message ID for the never-crossed attempt")
	}
	refusedBefore := g.refusals()
	g.prov.Retry(string(aliceLogin), neverCrossedMsg)
	waitUntil(t, "the refused redelivery", 5*time.Second, func() bool { return g.refusals() > refusedBefore })
	if g.count("redeliver") != redelivered+1 {
		t.Fatal("a redelivery of a send that never crossed went out")
	}
}

// A worker stopped before the crossing record: the send never ran, and a new command with its
// sendId sends once. Stopped after it: unknown, never sent again by itself, and a new command
// with that sendId is refused.
func TestSendIDAcrossARestart(t *testing.T) {
	shortWire(t)
	trust := newFakeTrust(t)
	gw := newFakeGateway(t, "alice")
	prov, sockets, web := newProviderServer(t)
	var hold atomic.Bool
	var offset atomic.Int64
	dir := t.TempDir()
	h := gatedHost(t, dir, gw, trust, &hold, sockets, web, &offset)
	g := &gatedHarness{harness: h, trust: trust, prov: prov, offset: &offset, hold: &hold}
	g.alice = trust.bind(t, "alice")
	g.account = h.coreLogin(trust, g.alice, string(aliceLogin))
	g.waitConnected()
	g.chat = h.chatWith(aliceLogin, g.account, "bob", "m-bob-1")

	before := nextSendID()
	after := nextSendID()
	stalls := g.net.Stalls()
	stalls.Hold("before-check-send")
	g.mustCommand(g.send(before, false))
	waitUntil(t, "the stall", 10*time.Second, func() bool { return stalls.Reached("before-check-send") > 0 })
	out, err := h.host.Store.GetOutgoing(context.Background(), "alice", before)
	if err != nil || out.Crossed || out.Status != protocol.StatusSubmitted {
		t.Fatalf("before the restart: %+v %v", out, err)
	}
	h.host.Stop()
	stalls.Release("before-check-send")

	h2 := gatedHost(t, dir, gw, trust, &hold, sockets, web, &offset)
	defer h2.host.Stop()
	g.harness = h2
	gw.waitFor(t, "the uncrossed send failed at the restart", statusFor(before, protocol.StatusFailed))
	g.waitConnected()
	sends := g.count("send")
	g.mustCommand(g.send(before, false))
	gw.waitFor(t, "sent once under its sendId", statusFor(before, protocol.StatusSent))
	if g.count("send") != sends+1 {
		t.Fatal("not sent once")
	}

	// Crossed, then the host stops before the answer: unknown after the restart.
	prov.Set("withhold", true)
	g.mustCommand(g.send(after, false))
	waitUntil(t, "the crossing", 10*time.Second, func() bool {
		out, _ := h2.host.Store.GetOutgoing(context.Background(), "alice", after)
		return out != nil && out.Crossed
	})
	h2.host.Stop()
	prov.Set("withhold", false)
	h3 := gatedHost(t, dir, gw, trust, &hold, sockets, web, &offset)
	defer h3.host.Stop()
	g.harness = h3
	gw.waitFor(t, "unknown after the restart", statusFor(after, protocol.StatusUnknown))
	g.waitConnected()
	g.refused(t, "a crossed sendId after the restart", g.send(after, false), http.StatusConflict)
}

// A host whose hook package was left out of effect.Install refuses to start.
func TestAHostWithAHookMissingRefusesToStart(t *testing.T) {
	gw := newFakeGateway(t, "alice")
	h := buildHost(t, t.TempDir(), gw, func(c *Config) {
		c.Hooks = append(effect.Hooks(), effect.Hook{Package: "example.invalid/forgotten", Installed: func() bool { return false }})
	})
	err := h.host.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "example.invalid/forgotten") {
		t.Fatalf("start: %v", err)
	}
}

// A send recorded before attempts existed (no command), still submitted when a gated host
// starts, may have reached the provider: it becomes unknown, never failed as never crossed, and a
// new command with its sendId is refused (3c review repair). The row here is legacy (the upgrade
// to schema 15's mark) but not marked crossed: the start's own rule holds it.
func TestALegacySubmittedSendIsUnknownAtStart(t *testing.T) {
	shortWire(t)
	trust := newFakeTrust(t)
	gw := newFakeGateway(t, "alice")
	prov, sockets, web := newProviderServer(t)
	var hold atomic.Bool
	var offset atomic.Int64
	dir := t.TempDir()
	h := gatedHost(t, dir, gw, trust, &hold, sockets, web, &offset)
	g := &gatedHarness{harness: h, trust: trust, prov: prov, offset: &offset, hold: &hold}
	g.alice = trust.bind(t, "alice")
	g.account = h.coreLogin(trust, g.alice, string(aliceLogin))
	g.waitConnected()
	g.chat = h.chatWith(aliceLogin, g.account, "bob", "m-bob-1")
	legacy := nextSendID()
	if _, err := h.host.Store.DB.Exec(context.Background(),
		`INSERT INTO trioditis_outgoing (user_id, login_id, client_message_id, event_id, status, error, updated_at, command_id, crossed, legacy)
		 VALUES ('alice', $1, $2, '$legacy', 'submitted', '', 1, '', FALSE, TRUE)`, string(aliceLogin), legacy); err != nil {
		t.Fatal(err)
	}
	h.host.Stop()
	h2 := gatedHost(t, dir, gw, trust, &hold, sockets, web, &offset)
	defer h2.host.Stop()
	g.harness = h2
	st := gw.waitFor(t, "the legacy send unknown", func(e *protocol.Event) bool {
		return e.Type == protocol.EventSendStatus && e.ClientMessageID == legacy && e.Status != protocol.StatusSubmitted
	})
	if st.Status != protocol.StatusUnknown {
		t.Fatalf("the legacy send settled %s/%s", st.Status, st.Error)
	}
	g.waitConnected()
	sends := g.count("send")
	g.refused(t, "a legacy sendId", g.send(legacy, false), http.StatusConflict)
	if g.count("send") != sends {
		t.Fatal("a legacy sendId sent again")
	}
}

// A command started and then cut off before it took the sendId from an earlier attempt that
// failed and never crossed (the window between the worker's "started" and RetakeOutgoing) runs
// again at the restart, and sends exactly once (3c review repair).
func TestARetakeCutOffBeforeItTookTheSendRunsOnce(t *testing.T) { retakeCutOff(t, "") }

// The same queue restored from a backup (deploy/trioditis restore): on the original, B may have
// taken the send and sent it since, so after the restore the send is B's, unknown and possibly
// crossed; B doesn't run, and its sendId is refused (3c review repair).
func TestARestoredRetakeIsUnknown(t *testing.T) { retakeCutOff(t, "restore-1") }

func retakeCutOff(t *testing.T, restoreID string) {
	shortWire(t)
	trust := newFakeTrust(t)
	gw := newFakeGateway(t, "alice")
	prov, sockets, web := newProviderServer(t)
	var hold atomic.Bool
	var offset atomic.Int64
	dir := t.TempDir()
	h := gatedHost(t, dir, gw, trust, &hold, sockets, web, &offset)
	g := &gatedHarness{harness: h, trust: trust, prov: prov, offset: &offset, hold: &hold}
	g.alice = trust.bind(t, "alice")
	g.account = h.coreLogin(trust, g.alice, string(aliceLogin))
	g.waitConnected()
	g.chat = h.chatWith(aliceLogin, g.account, "bob", "m-bob-1")

	// A: stalled before its check past its grant: failed, never crossed.
	sendID := nextSendID()
	stalls := g.net.Stalls()
	stalls.Hold("before-check-send")
	g.mustCommand(g.send(sendID, false))
	waitUntil(t, "A at its stall", 10*time.Second, func() bool { return stalls.Reached("before-check-send") > 0 })
	offset.Store(int64(61 * time.Second))
	stalls.Release("before-check-send")
	gw.waitFor(t, "A failed", statusFor(sendID, protocol.StatusFailed))
	offset.Store(0)

	// B: admitted while the worker is held, then left started as a crash would leave it.
	hold.Store(true)
	b := g.send(sendID, false)
	g.mustCommand(b)
	bID := "outbox-"
	var body struct{ Command string }
	_ = json.Unmarshal([]byte(b.Signed), &body)
	raw, _ := command.Decode64(body.Command)
	if c, err := command.Decode(raw); err == nil {
		bID = c.CommandID
	}
	sends := g.count("send")
	h.host.Stop()
	h2 := buildHost(t, dir, gw, withTrust(trust, &hold), func(c *Config) {
		c.Gated = true
		c.FencePoll = 50 * time.Millisecond
		c.RestoreID = restoreID
	})
	h2.net.Provider = &testconnector.ProviderConfig{Socket: sockets, HTTP: web}
	h2.host.Connector.Clock = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	if err := h2.host.Store.SetCommandState(context.Background(), bID, store.CommandStarted); err != nil {
		t.Fatal(err)
	}
	hold.Store(false)
	if err := h2.host.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer h2.host.Stop()
	g.harness = h2
	if restoreID != "" {
		gw.waitFor(t, "the restored B unknown", statusFor(sendID, protocol.StatusUnknown))
		g.waitConnected()
		time.Sleep(1500 * time.Millisecond)
		out, err := h2.host.Store.GetOutgoing(context.Background(), "alice", sendID)
		if err != nil || out.CommandID != bID || out.Status != protocol.StatusUnknown || !out.Crossed || g.count("send") != sends {
			t.Fatalf("the restored row: %+v %v, sends %d", out, err, g.count("send")-sends)
		}
		g.refused(t, "the restored send's sendId", g.send(sendID, false), http.StatusConflict)
		return
	}
	gw.waitFor(t, "B sent after the restart", statusFor(sendID, protocol.StatusSent))
	time.Sleep(1500 * time.Millisecond)
	if n := g.count("send") - sends; n != 1 {
		t.Fatalf("B sent %d times", n)
	}
	out, err := h2.host.Store.GetOutgoing(context.Background(), "alice", sendID)
	if err != nil || out.CommandID != bID || out.Status != protocol.StatusSent || !out.Crossed {
		t.Fatalf("the row: %+v %v", out, err)
	}
}

// An attempt refused at its last check, after an earlier attempt failed and never crossed,
// records its own failure as the send's in the transaction that reports it: a restart between
// that report and the command's completion never runs it (3c review repairs). The state such a
// crash leaves is made here by putting the finished command back to started.
func TestAnAttemptReportedFailedNeverRunsAfterARestart(t *testing.T) {
	shortWire(t)
	trust := newFakeTrust(t)
	gw := newFakeGateway(t, "alice")
	prov, sockets, web := newProviderServer(t)
	var hold atomic.Bool
	var offset atomic.Int64
	dir := t.TempDir()
	h := gatedHost(t, dir, gw, trust, &hold, sockets, web, &offset)
	g := &gatedHarness{harness: h, trust: trust, prov: prov, offset: &offset, hold: &hold}
	g.alice = trust.bind(t, "alice")
	g.account = h.coreLogin(trust, g.alice, string(aliceLogin))
	g.waitConnected()
	g.chat = h.chatWith(aliceLogin, g.account, "bob", "m-bob-1")
	commandOf := func(relayed protocol.Command) string {
		var body struct{ Command string }
		_ = json.Unmarshal([]byte(relayed.Signed), &body)
		raw, _ := command.Decode64(body.Command)
		c, _ := command.Decode(raw)
		return c.CommandID
	}

	// A: failed, never crossed.
	sendID := nextSendID()
	stalls := g.net.Stalls()
	stalls.Hold("before-check-send")
	g.mustCommand(g.send(sendID, false))
	waitUntil(t, "A at its stall", 10*time.Second, func() bool { return stalls.Reached("before-check-send") > 0 })
	offset.Store(int64(61 * time.Second))
	stalls.Release("before-check-send")
	gw.waitFor(t, "A failed", statusFor(sendID, protocol.StatusFailed))
	offset.Store(0)

	// B: admitted, then refused at its last check (the trust service down meanwhile), its run
	// stopped after the failure is reported and before it is finished, as a crash there would.
	hold.Store(true)
	b := g.send(sendID, false)
	g.mustCommand(b)
	bID := commandOf(b)
	interrupted := make(chan struct{})
	h.host.Connector.Interrupt = func(id string) bool {
		if id == bID {
			close(interrupted)
			return true
		}
		return false
	}
	trust.down.Store(true)
	hold.Store(false)
	gw.waitFor(t, "B failed at its last check", func(e *protocol.Event) bool {
		return e.Type == protocol.EventSendStatus && e.ClientMessageID == sendID && e.Error == protocol.ErrTrustUnavailable
	})
	<-interrupted
	trust.down.Store(false)
	out, _ := h.host.Store.GetOutgoing(context.Background(), "alice", sendID)
	if out == nil || out.CommandID != bID || out.Status != protocol.StatusFailed || out.Crossed {
		t.Fatalf("B's failure isn't the row's: %+v", out)
	}
	if started, _ := h.host.Store.StartedCommands(context.Background()); len(started) != 1 {
		t.Fatalf("B isn't left started: %d", len(started))
	}
	sends := g.count("send")
	h.host.Stop()

	// The restart.
	h2 := buildHost(t, dir, gw, withTrust(trust, &hold), func(c *Config) {
		c.Gated = true
		c.FencePoll = 50 * time.Millisecond
	})
	h2.net.Provider = &testconnector.ProviderConfig{Socket: sockets, HTTP: web}
	h2.host.Connector.Clock = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	if err := h2.host.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer h2.host.Stop()
	g.harness = h2
	g.waitConnected()
	time.Sleep(2 * time.Second)
	if g.count("send") != sends {
		t.Fatal("B ran after the restart, after its failure was reported")
	}
	if started, _ := h2.host.Store.StartedCommands(context.Background()); len(started) != 0 {
		t.Fatalf("B still started: %d", len(started))
	}
	// A later attempt still takes the send, and sends once.
	g.mustCommand(g.send(sendID, false))
	gw.waitFor(t, "C sent", statusFor(sendID, protocol.StatusSent))
	time.Sleep(1500 * time.Millisecond)
	if n := g.count("send") - sends; n != 1 {
		t.Fatalf("C sent %d times", n)
	}
}

// A first attempt refused at its last check, before any row existed, failed and never crossed:
// its row names its command, so a new command with the same sendId takes it and sends once
// (3c review repair: such a row used to be written with no command and read as legacy).
func TestAFirstAttemptRefusedAtItsLastCheckCanBeSentAgain(t *testing.T) {
	g := startGated(t)
	sendID := nextSendID()
	g.hold.Store(true)
	g.mustCommand(g.send(sendID, false))
	g.trust.down.Store(true)
	g.hold.Store(false)
	g.gw.waitFor(t, "refused at its last check", func(e *protocol.Event) bool {
		return e.Type == protocol.EventSendStatus && e.ClientMessageID == sendID && e.Error == protocol.ErrTrustUnavailable
	})
	g.trust.down.Store(false)
	out, err := g.host.Store.GetOutgoing(context.Background(), "alice", sendID)
	if err != nil || out.CommandID == "" || out.Legacy || out.Crossed || out.Status != protocol.StatusFailed {
		t.Fatalf("the refused attempt's row: %+v %v", out, err)
	}
	g.waitConnected()
	sends := g.count("send")
	g.mustCommand(g.send(sendID, false))
	g.gw.waitFor(t, "sent under the same sendId", statusFor(sendID, protocol.StatusSent))
	time.Sleep(1500 * time.Millisecond)
	if n := g.count("send") - sends; n != 1 {
		t.Fatalf("sent %d times", n)
	}
}
