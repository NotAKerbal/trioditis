package testconnector

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/effect"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ids"
)

// The fixture network's wire (ADR 0016 of the v2 repository, phase 3 slice 3c): with a provider
// configured (ProviderConfig, the fake provider of ./provider), every class leaves through the
// effect gate at its own submission point, as a real network's would: the account's socket is
// dialled (and redialled by a reconnect loop) through effect.Dial, its handshake inside the
// dial's lease; sends, edits, reactions, redactions, history and contact-sync requests are
// frames written directly, each checked immediately before its write; read marks, typing,
// keep-alives and the fixture's own background presence go through one queued writer, checked
// after dequeuing; an attachment is uploaded and a login step posted over HTTP through the
// gated transport; a login dials its own socket; the install is bridgev2's. With no provider,
// the same checks run and nothing is written (the bridge host's older tests).
//
// Stall switches (Stalls) hold an operation at a point until released: just before each
// class's check ("before-check-<class>"), between the queue and the write ("queue-to-write"),
// just before a dial ("before-dial", "before-login-dial"); "drop-after-frame" closes the
// connection just after a frame is written.

// The fixture's sites (internal/effect/sites.go has their entries).
var (
	siteDial      = effect.Declare("fixture/dial", effect.ClassRead)
	siteLoginDial = effect.Declare("fixture/login-dial", effect.ClassLogin)
	siteSend      = effect.Declare("fixture/send", effect.ClassAct)
	siteEdit      = effect.Declare("fixture/edit", effect.ClassAct)
	siteReact     = effect.Declare("fixture/react", effect.ClassAct)
	siteRedact    = effect.Declare("fixture/redact", effect.ClassAct)
	siteHistory   = effect.Declare("fixture/history", effect.ClassAct)
	siteContacts  = effect.Declare("fixture/contacts", effect.ClassAct)
	siteRead      = effect.Declare("fixture/read", effect.ClassAmbient)
	siteTyping    = effect.Declare("fixture/typing", effect.ClassAmbient)
	sitePresence  = effect.Declare("fixture/presence", effect.ClassAmbient)
	sitePing      = effect.Declare("fixture/ping", effect.ClassRead)
	siteRedeliver = effect.Declare("fixture/redeliver", effect.ClassRedelivery)
)

var (
	frameAt     = effect.At{Writer: effect.WriterFixtureFrame, Role: effect.RoleAccount}
	queueAt     = effect.At{Writer: effect.WriterFixtureQueue, Role: effect.RoleAccount}
	accountDial = effect.At{Writer: effect.WriterFixtureDial, Role: effect.RoleAccount}
	loginDial   = effect.At{Writer: effect.WriterFixtureDial, Role: effect.RoleLogin}
)

// ProviderConfig is where the fake provider is.
type ProviderConfig struct {
	// Socket is its socket's address (host:port); HTTP its HTTP base (http://host:port).
	Socket string
	HTTP   string
}

// Timings of the wire. Variables so tests can shorten them.
var (
	AckWait        = 5 * time.Second
	ReconnectDelay = time.Second
	PingEvery      = 10 * time.Second
	PresenceEvery  = 10 * time.Second
)

// errAmbiguous is an act whose frame may have reached the provider, with no answer.
var errAmbiguous = errors.New("test connector: no answer from the provider after the frame went out")

// errNotConnected is an act with no connection to write on.
var errNotConnected = errors.New("test connector: not connected to the provider")

// Stalls holds operations at named points: in memory (Hold, Release) or, with Dir set, while
// <Dir>/stall/<point> exists; an operation held there shows as <Dir>/stalled/<point>.
type Stalls struct {
	Dir string

	mu      sync.Mutex
	held    map[string]bool
	reached map[string]int
}

func (s *Stalls) isHeld(point string) bool {
	s.mu.Lock()
	held := s.held[point]
	s.mu.Unlock()
	if held || s.Dir == "" {
		return held
	}
	_, err := os.Stat(filepath.Join(s.Dir, "stall", point))
	return err == nil
}

// Hold holds the point.
func (s *Stalls) Hold(point string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held == nil {
		s.held = map[string]bool{}
	}
	s.held[point] = true
}

// Release lets operations held at the point go on.
func (s *Stalls) Release(point string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.held, point)
}

// Reached is how many operations are held at the point now.
func (s *Stalls) Reached(point string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reached[point]
}

// wait holds the caller at point while it is held (or until ctx ends).
func (s *Stalls) wait(ctx context.Context, point string) {
	if s == nil || !s.isHeld(point) {
		return
	}
	s.mu.Lock()
	if s.reached == nil {
		s.reached = map[string]int{}
	}
	// Held operations go on in the order they arrived, each 100 ms after the one before, so a
	// check can say which of two held at one point reaches the gate first.
	pos := s.reached[point]
	s.reached[point]++
	s.mu.Unlock()
	marker := ""
	if s.Dir != "" {
		_ = os.MkdirAll(filepath.Join(s.Dir, "stalled"), 0o755)
		marker = filepath.Join(s.Dir, "stalled", point)
		_ = os.WriteFile(marker, nil, 0o644)
	}
	for s.isHeld(point) && ctx.Err() == nil {
		time.Sleep(25 * time.Millisecond)
	}
	if pos > 0 {
		time.Sleep(time.Duration(pos) * 100 * time.Millisecond)
	}
	s.mu.Lock()
	s.reached[point]--
	left := s.reached[point]
	s.mu.Unlock()
	if marker != "" && left == 0 {
		_ = os.Remove(marker)
	}
}

func newRef() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// account is the account a login acts for.
func account(login *bridgev2.UserLogin) effect.Account {
	userID, _ := ids.ParseUserMXID(login.UserMXID)
	return effect.Account{UserID: userID, LoginID: string(login.ID)}
}

// wire is one login's connection to the provider.
type wire struct {
	n       *Network
	login   *bridgev2.UserLogin
	account effect.Account

	mu    sync.Mutex
	conn  net.Conn
	acks  map[string]chan string
	queue chan *queued
}

type queued struct {
	ctx   context.Context
	site  effect.Site
	frame map[string]any
	done  chan error
}

// run keeps the login connected until ctx ends: each dial (and every redial) through the gate.
func (w *wire) run(ctx context.Context) {
	bg := make(chan struct{})
	go func() {
		defer close(bg)
		w.background(ctx)
	}()
	defer func() { <-bg }()
	for ctx.Err() == nil {
		conn, err := w.dial(ctx)
		if err != nil {
			w.n.call("dialRefused")
			if code := effect.CodeOf(err); code != "" {
				w.login.Log.Debug().Str("code", code).Msg("Test connector: the dial was refused")
			}
		} else {
			w.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
			w.serve(ctx, conn)
			if ctx.Err() == nil {
				w.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateTransientDisconnect})
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(ReconnectDelay):
		}
	}
}

// dial opens the account's socket: the gate, the TCP connect, the hello and welcome inside the
// dial's lease, the connection registered with the fence as it ends.
func (w *wire) dial(ctx context.Context) (net.Conn, error) {
	w.n.stalls.wait(ctx, "before-dial")
	return dialProvider(effect.WithAccount(ctx, w.account), w.n.Provider.Socket, siteDial, accountDial, w.account.LoginID, "account")
}

func dialProvider(ctx context.Context, addr string, site effect.Site, at effect.At, session, role string) (net.Conn, error) {
	dialCtx, lease, err := effect.Dial(ctx, site, at)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "tcp", addr)
	if err != nil {
		lease.End()
		return nil, err
	}
	lease.Give(conn)
	fail := func(err error) (net.Conn, error) {
		_ = conn.Close()
		lease.End()
		return nil, err
	}
	if deadline, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(dialCtx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	hello, _ := json.Marshal(map[string]string{"t": "hello", "session": session, "role": role})
	_, err = conn.Write(append(hello, '\n'))
	var line []byte
	if err == nil {
		line, err = bufio.NewReader(conn).ReadBytes('\n')
	}
	stop()
	if err == nil && !bytes.Contains(line, []byte(`"welcome"`)) {
		err = errors.New("test connector: the provider refused the handshake")
	}
	if err != nil {
		return fail(err)
	}
	_ = conn.SetDeadline(time.Time{})
	if err = lease.Register(conn); err != nil {
		return nil, err
	}
	return conn, nil
}

// serve reads the connection and runs its writer until it closes.
func (w *wire) serve(ctx context.Context, conn net.Conn) {
	queue := make(chan *queued, 64)
	w.mu.Lock()
	w.conn, w.queue = conn, queue
	w.mu.Unlock()
	stopWriter := make(chan struct{})
	go w.writer(conn, queue, stopWriter)
	closeOnCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			break
		}
		var msg struct{ T, Ref, ID string }
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		switch msg.T {
		case "ack":
			w.mu.Lock()
			ch := w.acks[msg.Ref]
			delete(w.acks, msg.Ref)
			w.mu.Unlock()
			if ch != nil {
				ch <- msg.ID
			}
		case "retry":
			go w.redeliver(ctx, msg.ID)
		}
	}
	closeOnCancel()
	_ = conn.Close()
	effect.Process().Fence.Unregister(conn)
	w.mu.Lock()
	if w.conn == conn {
		w.conn, w.queue = nil, nil
	}
	for ref, ch := range w.acks {
		close(ch)
		delete(w.acks, ref)
	}
	w.mu.Unlock()
	close(stopWriter)
}

// writer is the shared writer for read marks, typing, keep-alives and presence: each item is
// checked just before its bytes go, never where it was queued.
func (w *wire) writer(conn net.Conn, queue chan *queued, stop chan struct{}) {
	for {
		var it *queued
		select {
		case <-stop:
			return
		case it = <-queue:
		}
		w.n.stalls.wait(it.ctx, "queue-to-write")
		_, lease, err := effect.Check(it.ctx, it.site, queueAt)
		if err != nil {
			it.done <- err
			continue
		}
		lease.Give(conn)
		data, _ := json.Marshal(it.frame)
		_, err = conn.Write(append(data, '\n'))
		lease.End()
		it.done <- err
	}
}

func (w *wire) current() (net.Conn, chan *queued) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.conn, w.queue
}

// enqueue hands a frame to the queued writer and waits for its write.
func (w *wire) enqueue(ctx context.Context, site effect.Site, frame map[string]any) error {
	_, queue := w.current()
	if queue == nil {
		return errNotConnected
	}
	it := &queued{ctx: ctx, site: site, frame: frame, done: make(chan error, 1)}
	select {
	case queue <- it:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-it.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// act writes a frame directly and waits for the provider's acknowledgment: the check
// immediately before the write, its lease covering the write alone. It returns the provider's
// ID for what it took.
func (w *wire) act(ctx context.Context, site effect.Site, frame map[string]any) (string, error) {
	conn, _ := w.current()
	if conn == nil {
		return "", errNotConnected
	}
	ref := newRef()
	frame["ref"] = ref
	frame["session"] = w.account.LoginID
	// The command the act runs under: provider work is bound to it, and the provider records it.
	if p := effect.Resolve(ctx); p != nil {
		frame["cmd"] = p.CommandID
	}
	_, lease, err := effect.Check(ctx, site, frameAt)
	if err != nil {
		return "", err
	}
	lease.Give(conn)
	ack := make(chan string, 1)
	w.mu.Lock()
	if w.acks == nil {
		w.acks = map[string]chan string{}
	}
	w.acks[ref] = ack
	w.mu.Unlock()
	data, _ := json.Marshal(frame)
	_, err = conn.Write(append(data, '\n'))
	lease.End()
	if w.n.stalls.isHeld("drop-after-frame") {
		_ = conn.Close()
	}
	if err != nil {
		return "", fmt.Errorf("%w: %T", errAmbiguous, err)
	}
	select {
	case id, ok := <-ack:
		if !ok {
			return "", errAmbiguous
		}
		return id, nil
	case <-time.After(AckWait):
		w.mu.Lock()
		delete(w.acks, ref)
		w.mu.Unlock()
		return "", errAmbiguous
	case <-ctx.Done():
		return "", errAmbiguous
	}
}

// redeliver answers a retry receipt: the same message again, only if it crossed.
func (w *wire) redeliver(ctx context.Context, msgID string) {
	w.n.lock.Lock()
	sent, ok := w.n.sends[msgID]
	w.n.lock.Unlock()
	if !ok {
		w.n.call("redeliverUnknown")
		return
	}
	ctx = effect.WithRedelivery(ctx, effect.Redelivery{UserID: sent.userID, SendID: sent.sendID, CommandID: sent.commandID})
	if _, err := w.act(ctx, siteRedeliver, map[string]any{"t": "redeliver", "id": msgID}); err != nil {
		w.n.call("redeliverRefused")
		return
	}
	w.n.call("redelivered")
}

// background keeps the session alive (pings, reads) and sends the fixture's own presence,
// which runs under no command and so is refused by the gate.
func (w *wire) background(ctx context.Context) {
	ping := time.NewTicker(PingEvery)
	presence := time.NewTicker(PresenceEvery)
	defer ping.Stop()
	defer presence.Stop()
	acct := effect.WithAccount(ctx, w.account)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ping.C:
			_ = w.enqueue(acct, sitePing, map[string]any{"t": "ping"})
		case <-presence.C:
			if err := w.enqueue(acct, sitePresence, map[string]any{"t": "presence"}); errors.Is(err, effect.ErrRefused) {
				w.n.call("presenceRefused")
			}
		}
	}
}

// upload sends an attachment over HTTP, through the gated transport.
func (n *Network) upload(ctx context.Context, session string, data []byte) error {
	if n.Provider == nil {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.Provider.HTTP+"/upload", bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("X-Fixture-Session", session)
	req.Header.Set("X-Fixture-Ref", newRef())
	resp, err := n.httpClient().Do(req)
	if err != nil {
		if errors.Is(err, effect.ErrRefused) || errors.Is(err, effect.ErrGateMissing) {
			return err
		}
		return fmt.Errorf("%w: %T", errAmbiguous, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errAmbiguous
	}
	return nil
}

// loginStep posts a login step over HTTP, through the gated transport, and returns the
// provider's answer (a step that makes a session names it).
func (n *Network) loginStep(ctx context.Context, session, step string, body map[string]string) (map[string]string, error) {
	if n.Provider == nil {
		return nil, nil
	}
	data, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.Provider.HTTP+"/login/"+step, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Fixture-Session", session)
	resp, err := n.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("test connector: the login step was refused (%d)", resp.StatusCode)
	}
	var answer map[string]string
	if err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&answer); err != nil {
		return nil, fmt.Errorf("%w: %T", errAmbiguous, err)
	}
	return answer, nil
}

func (n *Network) httpClient() *http.Client {
	n.httpOnce.Do(func() {
		n.http = &http.Client{Transport: effect.Transport(effect.TableFixtureHTTP, nil), Timeout: 30 * time.Second}
	})
	return n.http
}

// notWritten logs an act the connector didn't write, with why (the gate's code, or that there was
// no connection to write on) and the command it ran under: the check stack's record of what each
// stalled command came to. IDs and codes only.
func (n *Network) notWritten(ctx context.Context, point string, err error) {
	if err == nil || n.Bridge == nil {
		return
	}
	code := effect.CodeOf(err)
	switch {
	case code != "":
	case errors.Is(err, errNotConnected):
		code = "not_connected"
	case errors.Is(err, errAmbiguous):
		code = "ambiguous"
	case errors.Is(err, effect.ErrGateMissing):
		code = "gate_missing"
	default:
		code = "error"
	}
	n.call("notWritten:" + point + ":" + code)
	evt := n.Bridge.Log.Info().Str("point", point).Str("code", code)
	if p := effect.Resolve(ctx); p != nil {
		evt = evt.Str("command_id", p.CommandID)
	}
	evt.Msg("Fixture: not written")
}

// submit is one act of a client: held at its stall point, then written through the gate, or,
// with no provider, only checked.
func (c *Client) submit(ctx context.Context, point string, site effect.Site, frame map[string]any) (id string, err error) {
	defer func() { c.n.notWritten(ctx, point, err) }()
	c.n.stalls.wait(ctx, "before-check-"+point)
	if c.wire == nil {
		_, lease, err := effect.Check(ctx, site, frameAt)
		if err != nil {
			return "", err
		}
		lease.End()
		return "", nil
	}
	return c.wire.act(ctx, site, frame)
}

// submitQueued is a queued act (read marks, typing).
func (c *Client) submitQueued(ctx context.Context, point string, site effect.Site, frame map[string]any) (err error) {
	defer func() { c.n.notWritten(ctx, point, err) }()
	c.n.stalls.wait(ctx, "before-check-"+point)
	if c.wire == nil {
		_, lease, err := effect.Check(ctx, site, queueAt)
		if err != nil {
			return err
		}
		lease.End()
		return nil
	}
	return c.wire.enqueue(ctx, site, frame)
}

// Connected says whether a login's socket to the provider is up.
func (n *Network) Connected(loginID networkid.UserLoginID) bool {
	ul := n.Bridge.GetCachedUserLoginByID(loginID)
	if ul == nil {
		return false
	}
	c, ok := ul.Client.(*Client)
	if !ok || c.wire == nil {
		return false
	}
	conn, _ := c.wire.current()
	return conn != nil
}

// MessageFor is the message ID the connector gave a send, by its sendId.
func (n *Network) MessageFor(sendID string) string {
	n.lock.Lock()
	defer n.lock.Unlock()
	for msgID, by := range n.sends {
		if by.sendID == sendID {
			return msgID
		}
	}
	return ""
}
