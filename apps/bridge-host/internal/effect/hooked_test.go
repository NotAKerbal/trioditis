package effect

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridgev2"

	"trioditis.invalid/hooked"
)

// hookedGate is the test module's adapter, as install.go has one per fork.
type hookedGate struct{}

func hookedSite(s hooked.EffectSite) Site { return Site{name: s.Name(), class: Class(s.Class())} }

func (hookedGate) Check(ctx context.Context, site hooked.EffectSite, at hooked.EffectAt) (context.Context, hooked.EffectLease, error) {
	ctx, lease, err := process.Check(ctx, hookedSite(site), At(at))
	if err != nil {
		return ctx, nil, err
	}
	return ctx, lease, nil
}

func (hookedGate) Dial(ctx context.Context, site hooked.EffectSite, at hooked.EffectAt) (context.Context, hooked.EffectDialLease, error) {
	ctx, lease, err := process.Dial(ctx, hookedSite(site), At(at))
	if err != nil {
		return ctx, nil, err
	}
	return ctx, lease, nil
}

func (hookedGate) Transport(table string, base http.RoundTripper) http.RoundTripper {
	return process.Transport(table, base)
}

var installHooked sync.Once

// hookedProcess installs the test module's hook over the process gate (once: a hook can be
// set only once) and configures the gate in legacy mode with an open fence.
func hookedProcess(t *testing.T) *Gate {
	t.Helper()
	if os.Getenv("EFFECT_CHILD") != "" {
		t.Skip("in a child process")
	}
	installHooked.Do(func() {
		hooked.SetEffectGate(hookedGate{})
		installed.Store(true)
	})
	process.Configure(Config{})
	process.Fence = NewFence()
	return process
}

// provider is a fake provider: a socket that answers the handshake (or stays silent) and
// records every line, and an HTTP side for the stream handshake and uploads.
type provider struct {
	ln       net.Listener
	srv      *httptest.Server
	silent   atomic.Bool
	mu       sync.Mutex
	conns    int
	lines    []string
	requests []string
	uploads  int
	// uploadStall, if set, holds an upload after its first bytes.
	uploadStall chan struct{}
	uploadBegan chan struct{}
}

func newProvider(t *testing.T) *provider {
	p := &provider{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p.ln = ln
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			p.conns++
			p.mu.Unlock()
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimSpace(line)
					p.mu.Lock()
					p.lines = append(p.lines, line)
					p.mu.Unlock()
					if line == "HELLO" && !p.silent.Load() {
						_, _ = io.WriteString(conn, "OK\n")
					}
				}
			}()
		}
	}()
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.requests = append(p.requests, r.Method+" "+r.URL.Path)
		stall, began := p.uploadStall, p.uploadBegan
		p.mu.Unlock()
		if r.URL.Path == "/upload" {
			buf := make([]byte, 4)
			_, _ = io.ReadFull(r.Body, buf)
			if stall != nil {
				close(began)
				select {
				case <-stall:
				case <-r.Context().Done():
					return
				}
			}
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				return
			}
			p.mu.Lock()
			p.uploads++
			p.mu.Unlock()
		}
	}))
	t.Cleanup(func() { _ = ln.Close(); p.srv.Close() })
	return p
}

func (p *provider) client() *hooked.Client {
	return &hooked.Client{Addr: p.ln.Addr().String(), HTTPBase: p.srv.URL}
}

func (p *provider) snapshot() (conns int, lines, requests []string, uploads int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conns, append([]string(nil), p.lines...), append([]string(nil), p.requests...), p.uploads
}

func accountCtx() context.Context {
	return WithAccount(context.Background(), Account{UserID: "u1", LoginID: "l1"})
}

func TestHookedModuleThroughTheGate(t *testing.T) {
	g := hookedProcess(t)
	p := newProvider(t)
	c := p.client()
	if err := c.Connect(accountCtx()); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	send := WithPermit(context.Background(), permit("send"))
	if err := c.Send(send, "hi"); err != nil {
		t.Fatal(err)
	}
	// A typing frame under a send's permit, and a send with no permit, are refused by the
	// shared writer.
	if err := c.Typing(send); CodeOf(err) != CodeKind {
		t.Fatalf("typing under a send's permit: %v", err)
	}
	if err := c.Send(context.Background(), "no permit"); CodeOf(err) != CodeNoPermit {
		t.Fatalf("a send with no permit: %v", err)
	}
	if err := c.Ping(accountCtx()); err != nil {
		t.Fatal(err)
	}
	if err := c.Upload(send, strings.NewReader("file")); err != nil {
		t.Fatal(err)
	}
	_, lines, requests, uploads := p.snapshot()
	time.Sleep(50 * time.Millisecond)
	_, lines, requests, uploads = p.snapshot()
	if strings.Join(lines, ",") != "HELLO,SEND hi,PING" || strings.Join(requests, ",") != "GET /stream,POST /upload" || uploads != 1 {
		t.Fatalf("lines %q requests %q uploads %d", lines, requests, uploads)
	}
	_ = g
}

// A dial whose handshake is an HTTP request through the gated transport, stalled between the
// outer dial gate and the inner request and released after a fence starts: the inner gate is
// refused without waiting, the provider sees no request, and the fence lands without waiting
// for the dial's deadline.
func TestFenceDuringAnHTTPHandshake(t *testing.T) {
	g := hookedProcess(t)
	limits(t, 15*time.Second, 10*time.Second, 2*time.Second)
	p := newProvider(t)
	c := p.client()
	stalled, release := make(chan struct{}), make(chan struct{})
	c.BeforeHandshake = func() { close(stalled); <-release }
	dialed := make(chan error, 1)
	go func() { dialed <- c.Connect(accountCtx()) }()
	<-stalled
	landed := make(chan Result, 1)
	go func() { landed <- g.Fence.Start(HostScope) }()
	time.Sleep(100 * time.Millisecond)
	began := time.Now()
	close(release)
	err := <-dialed
	if CodeOf(err) != CodeFenced {
		t.Fatalf("the inner gate: %v", err)
	}
	if time.Since(began) > time.Second {
		t.Fatalf("the inner gate waited %s", time.Since(began))
	}
	res := <-landed
	if res.Took > 2*time.Second || res.Revoked != 0 {
		t.Fatalf("the fence: %+v", res)
	}
	_, lines, requests, _ := p.snapshot()
	if len(requests) != 0 || len(lines) != 0 {
		t.Fatalf("the provider saw %q %q", requests, lines)
	}
}

// A write queued behind a closing fence is refused at once.
func TestAQueuedWriteBehindAClosingFenceIsRefused(t *testing.T) {
	g := hookedProcess(t)
	limits(t, time.Second, 2*time.Second, 200*time.Millisecond)
	p := newProvider(t)
	c := p.client()
	if err := c.Connect(accountCtx()); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// A lease held elsewhere keeps the fence closing.
	_, held, err := g.Check(readCtx(), testRead, queueAt)
	if err != nil {
		t.Fatal(err)
	}
	go g.Fence.Start(HostScope)
	time.Sleep(50 * time.Millisecond)
	began := time.Now()
	if err := c.Send(WithPermit(context.Background(), permit("send")), "late"); CodeOf(err) != CodeFenced {
		t.Fatalf("queued behind a closing fence: %v", err)
	}
	if time.Since(began) > 100*time.Millisecond {
		t.Fatalf("waited %s", time.Since(began))
	}
	held.End()
	time.Sleep(50 * time.Millisecond)
	_, lines, _, _ := p.snapshot()
	if strings.Join(lines, ",") != "HELLO" {
		t.Fatalf("lines %q", lines)
	}
}

// A handshake that never answers: with no fence the dial fails at 15 s and the next try goes
// through the gate; with a fence started mid-handshake it lands within 12 s, the connection is
// closed, nothing is registered, and the next try is refused while fenced.
func TestASilentHandshake(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 27 s")
	}
	g := hookedProcess(t)
	limits(t, 15*time.Second, 10*time.Second, 2*time.Second)
	p := newProvider(t)
	p.silent.Store(true)
	c := p.client()
	began := time.Now()
	err := c.Connect(accountCtx())
	took := time.Since(began)
	if err == nil || took < 15*time.Second-100*time.Millisecond || took > 16*time.Second {
		t.Fatalf("no fence: %v after %s", err, took)
	}
	conns, _, _, _ := p.snapshot()
	if conns != 1 {
		t.Fatalf("conns %d", conns)
	}
	// Again, with a fence started a second into the handshake.
	dialed := make(chan error, 1)
	began = time.Now()
	go func() { dialed <- c.Connect(accountCtx()) }()
	time.Sleep(time.Second)
	res := g.Fence.Start(HostScope)
	if res.Took > 12*time.Second+200*time.Millisecond || res.Revoked != 1 {
		t.Fatalf("the fence: %+v", res)
	}
	err = <-dialed
	if err == nil || time.Since(began) > 13*time.Second+500*time.Millisecond {
		t.Fatalf("the fenced dial: %v after %s", err, time.Since(began))
	}
	if err = c.Connect(accountCtx()); CodeOf(err) != CodeFenced {
		t.Fatalf("a reconnect while fenced: %v", err)
	}
	conns, _, _, _ = p.snapshot()
	if conns != 2 {
		t.Fatalf("conns %d: the fenced reconnect dialled", conns)
	}
	_ = g.Fence.Lift(HostScope)
}

// An upload stalled mid-body when a fence starts is revoked at the drain limit: the request is
// cut off and the send reads unknown (it crossed before the upload).
func TestAnUploadStalledMidBodyIsRevoked(t *testing.T) {
	g := hookedProcess(t)
	limits(t, time.Second, 500*time.Millisecond, 500*time.Millisecond)
	cross := &fakeCrossings{}
	g.Configure(Config{Crossings: cross})
	p := newProvider(t)
	p.uploadStall, p.uploadBegan = make(chan struct{}), make(chan struct{})
	c := p.client()
	pm := permit("send")
	pm.SendID = "s-upload"
	done := make(chan error, 1)
	go func() { done <- c.Upload(WithPermit(context.Background(), pm), strings.NewReader("a large file")) }()
	<-p.uploadBegan
	res := g.Fence.Start(HostScope)
	err := <-done
	if res.Revoked != 1 || err == nil {
		t.Fatalf("result %+v err %v", res, err)
	}
	crossed, _ := cross.Crossed(context.Background(), "u1", "s-upload", "c1")
	if !crossed {
		t.Fatal("the upload ran without its send's crossing record")
	}
	_, _, _, uploads := p.snapshot()
	if uploads != 0 {
		t.Fatal("the provider finished the upload")
	}
	close(p.uploadStall)
	_ = g.Fence.Lift(HostScope)
}

func TestHookClassesMatchTheGates(t *testing.T) {
	pairs := []struct {
		fork, hook uint8
		gate       Class
	}{
		{uint8(bridgev2.EffectRead), uint8(hooked.EffectRead), ClassRead},
		{uint8(bridgev2.EffectAmbient), uint8(hooked.EffectAmbient), ClassAmbient},
		{uint8(bridgev2.EffectAct), uint8(hooked.EffectAct), ClassAct},
		{uint8(bridgev2.EffectLogin), uint8(hooked.EffectLogin), ClassLogin},
		{uint8(bridgev2.EffectInstall), uint8(hooked.EffectInstall), ClassInstall},
		{uint8(bridgev2.EffectCleanup), uint8(hooked.EffectCleanup), ClassCleanup},
		{uint8(bridgev2.EffectRedelivery), uint8(hooked.EffectRedelivery), ClassRedelivery},
	}
	for _, p := range pairs {
		if p.fork != uint8(p.gate) || p.hook != uint8(p.gate) {
			t.Errorf("%v: bridgev2 %d, hooked %d", p.gate, p.fork, p.hook)
		}
	}
}

// With no gate installed, every gated path of the test module refuses with
// ErrEffectGateMissing and its provider receives nothing; SetEffectGate(nil) and a second
// SetEffectGate panic. Run in a child process, whose hook is still unset.
func TestHooksFailClosed(t *testing.T) {
	if os.Getenv("EFFECT_CHILD") == "fail-closed" {
		failClosedChild(t)
		return
	}
	if os.Getenv("EFFECT_CHILD") != "" {
		t.Skip()
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHooksFailClosed$", "-test.v")
	cmd.Env = append(os.Environ(), "EFFECT_CHILD=fail-closed")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: TestHooksFailClosed") {
		t.Fatalf("child: %v\n%s", err, out)
	}
}

func failClosedChild(t *testing.T) {
	if hooked.EffectGateInstalled() {
		t.Fatal("installed in a fresh process")
	}
	p := newProvider(t)
	c := p.client()
	if err := c.Connect(accountCtx()); !errors.Is(err, hooked.ErrEffectGateMissing) {
		t.Fatalf("connect: %v", err)
	}
	if err := c.Upload(WithPermit(context.Background(), permit("send")), strings.NewReader("x")); !errors.Is(err, hooked.ErrEffectGateMissing) {
		t.Fatalf("upload: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	conns, lines, requests, _ := p.snapshot()
	if conns != 0 || len(lines) != 0 || len(requests) != 0 {
		t.Fatalf("the provider received %d %q %q", conns, lines, requests)
	}
	panics := func(f func()) (did bool) {
		defer func() { did = recover() != nil }()
		f()
		return false
	}
	if !panics(func() { hooked.SetEffectGate(nil) }) {
		t.Fatal("SetEffectGate(nil) didn't panic")
	}
	if hooked.EffectGateInstalled() {
		t.Fatal("nil installed")
	}
	hooked.SetEffectGate(hookedGate{})
	if !panics(func() { hooked.SetEffectGate(hookedGate{}) }) {
		t.Fatal("a second SetEffectGate didn't panic")
	}
	if !panics(func() { bridgev2.SetEffectGate(nil) }) {
		t.Fatal("bridgev2's SetEffectGate(nil) didn't panic")
	}
	// The host's own start check: bridgev2's hook not set yet.
	installed.Store(true)
	if err := Verify(); err == nil || !strings.Contains(err.Error(), "bridgev2") {
		t.Fatalf("verify with bridgev2 unset: %v", err)
	}
	installed.Store(false)
	Install()
	if err := Verify(); err != nil {
		t.Fatal(err)
	}
	if !panics(func() { bridgev2.SetEffectGate(bridgev2Gate{}) }) {
		t.Fatal("bridgev2's hook replaced")
	}
}
