package effect

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeAuthority struct {
	mu    sync.Mutex
	state TrustState
	err   error
	reads int
}

func (a *fakeAuthority) State(ctx context.Context, userID, _, _ string) (*TrustState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reads++
	if a.err != nil {
		return nil, a.err
	}
	s := a.state
	return &s, nil
}

func (a *fakeAuthority) set(f func(*TrustState)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f(&a.state)
}

type fakeCrossings struct {
	mu      sync.Mutex
	crossed map[string]bool
	fail    error
	calls   int
	// during, if set, runs while a record is written (a fence landing meanwhile).
	during func()
}

func (c *fakeCrossings) Cross(ctx context.Context, p *Permit) error {
	if c.during != nil {
		c.during()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.fail != nil {
		return c.fail
	}
	if c.crossed == nil {
		c.crossed = map[string]bool{}
	}
	c.crossed[p.UserID+"/"+p.SendID] = true
	return nil
}

func (c *fakeCrossings) Crossed(ctx context.Context, userID, sendID, commandID string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.crossed[userID+"/"+sendID], nil
}

var now0 = time.Unix(1_900_000_000, 0)

func coreGate(t *testing.T) (*Gate, *fakeAuthority, *fakeCrossings, *time.Time) {
	t.Helper()
	g := NewGate()
	auth := &fakeAuthority{state: TrustState{Iss: "iss", Sub: "sub-1", Rep: 3, BridgeEpoch: 1, PinEpoch: 1, KV: 1}}
	cross := &fakeCrossings{}
	clock := now0
	g.Configure(Config{Authority: auth, Crossings: cross, Now: func() time.Time { return clock }})
	return g, auth, cross, &clock
}

func permit(kind string) *Permit {
	return &Permit{
		CommandID: "c1", Kind: kind, UserID: "u1", Account: "l1", Iss: "iss", Sub: "sub-1",
		Rep: 3, BridgeEpoch: 1, PinEpoch: 1, KV: 1, GrantExp: now0.Unix() + 60,
	}
}

func TestSitesAreCheckedAgainstTheRegistry(t *testing.T) {
	g := NewGate()
	ctx := WithPermit(context.Background(), permit("send"))
	cases := map[string]struct {
		site Site
		at   At
	}{
		"zero site":               {Site{}, frameAt},
		"unregistered":            {Declare("fixture/nope", ClassAct), frameAt},
		"class differs":           {Declare("fixture/send", ClassRead), frameAt},
		"another writer":          {testSend, queueAt},
		"another connection role": {testSend, At{Writer: WriterFixtureFrame, Role: RoleLogin}},
		"no writer named":         {testSend, At{}},
		"no role named":           {testSend, At{Writer: WriterFixtureFrame}},
		"a dial with no role":     {Declare("fixture/dial", ClassRead), At{Writer: WriterFixtureDial}},
	}
	for name, c := range cases {
		if _, _, err := g.Check(ctx, c.site, c.at); CodeOf(err) != CodeSite {
			t.Errorf("%s: %v", name, err)
		}
	}
	_, lease, err := g.Check(ctx, testSend, frameAt)
	if err != nil {
		t.Fatal(err)
	}
	lease.End()
}

func TestPermitsAndKinds(t *testing.T) {
	g := NewGate()
	typing := Declare("fixture/typing", ClassAmbient)
	presence := Declare("fixture/presence", ClassAmbient)
	// No permit: an effect (the fixture's own background presence, an automatic read) is
	// refused.
	if _, _, err := g.Check(readCtx(), presence, queueAt); CodeOf(err) != CodeNoPermit {
		t.Errorf("presence with no permit: %v", err)
	}
	if _, _, err := g.Check(context.Background(), testSend, frameAt); CodeOf(err) != CodeNoPermit {
		t.Errorf("a send with no permit: %v", err)
	}
	// A send's permit covers its frames, never a read mark; typing under a read op is refused.
	if _, _, err := g.Check(WithPermit(context.Background(), permit("send")), Declare("fixture/read", ClassAmbient), queueAt); CodeOf(err) != CodeKind {
		t.Errorf("a read mark under a send's permit: %v", err)
	}
	if _, _, err := g.Check(WithPermit(context.Background(), permit("read")), typing, queueAt); CodeOf(err) != CodeKind {
		t.Errorf("typing under a read op: %v", err)
	}
	if _, _, err := g.Check(WithPermit(context.Background(), permit("react")), testSend, frameAt); CodeOf(err) != CodeKind {
		t.Errorf("a send frame under another command kind: %v", err)
	}
	// A read needs the account's owner.
	if _, _, err := g.Check(context.Background(), testRead, queueAt); CodeOf(err) != CodeNoAccount {
		t.Errorf("a read for no one: %v", err)
	}
	_, lease, err := g.Check(WithPermit(context.Background(), permit("typing")), typing, queueAt)
	if err != nil {
		t.Fatal(err)
	}
	lease.End()
}

func TestCoreModeChecksTheTrustStateEveryTime(t *testing.T) {
	g, auth, _, clock := coreGate(t)
	ctx := WithPermit(context.Background(), permit("send"))
	pass := func(what string) {
		t.Helper()
		_, lease, err := g.Check(ctx, testSend, frameAt)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		lease.End()
	}
	refused := func(what, code string) {
		t.Helper()
		if _, _, err := g.Check(ctx, testSend, frameAt); CodeOf(err) != code {
			t.Fatalf("%s: %v, want %s", what, err, code)
		}
	}
	pass("as admitted")
	moves := map[string]func(*TrustState){
		"rep":          func(s *TrustState) { s.Rep++ },
		"bridge epoch": func(s *TrustState) { s.BridgeEpoch++ },
		"pin epoch":    func(s *TrustState) { s.PinEpoch++ },
		"key version":  func(s *TrustState) { s.KV++ },
		"another sub":  func(s *TrustState) { s.Sub = "sub-2" },
		"another iss":  func(s *TrustState) { s.Iss = "iss-2" },
	}
	for what, move := range moves {
		before := auth.state
		auth.set(move)
		refused(what, CodeEpoch)
		auth.set(func(s *TrustState) { *s = before })
	}
	auth.set(func(s *TrustState) { s.Fenced = true })
	refused("fenced by the trust service", CodeFenced)
	auth.set(func(s *TrustState) { s.Fenced = false })
	auth.err = ErrUnbound
	refused("binding removed", CodeUnbound)
	auth.err = errors.New("down")
	refused("trust service down", CodeTrustUnavailable)
	auth.err = nil
	// The grant's exp is exclusive, to the nanosecond.
	*clock = time.Unix(now0.Unix()+60, 0).Add(-time.Nanosecond)
	pass("a nanosecond before exp")
	*clock = time.Unix(now0.Unix()+60, 0)
	refused("at exp", CodeExpired)
	*clock = now0
	// A permit that wasn't admitted from a signed command.
	ctx = WithPermit(context.Background(), &Permit{Kind: "send", UserID: "u1", GrantExp: now0.Unix() + 60})
	refused("no admission", CodeEpoch)
	reads := auth.reads
	pass2 := WithPermit(context.Background(), permit("send"))
	for i := 0; i < 3; i++ {
		_, lease, _ := g.Check(pass2, testSend, frameAt)
		lease.End()
	}
	if auth.reads != reads+3 {
		t.Fatalf("the trust state was cached: %d reads for 3 checks", auth.reads-reads)
	}
}

func TestASendCrossesBeforeItsFirstEffect(t *testing.T) {
	g, _, cross, _ := coreGate(t)
	p := permit("send")
	p.SendID = "s1"
	ctx := WithPermit(context.Background(), p)
	_, lease, err := g.Check(ctx, testSend, frameAt)
	if err != nil {
		t.Fatal(err)
	}
	lease.End()
	if cross.calls != 1 || !cross.crossed["u1/s1"] {
		t.Fatalf("crossings %+v", cross.crossed)
	}
	cross.fail = errors.New("already settled")
	if _, _, err = g.Check(ctx, testSend, frameAt); CodeOf(err) != CodeCrossing {
		t.Fatalf("a send whose record can't be written: %v", err)
	}
	// A redelivery passes only for a send that crossed.
	redeliver := Declare("fixture/redeliver", ClassRedelivery)
	ok := WithRedelivery(context.Background(), Redelivery{UserID: "u1", SendID: "s1", CommandID: "c1"})
	if _, lease, err = g.Check(ok, redeliver, frameAt); err != nil {
		t.Fatal(err)
	}
	lease.End()
	no := WithRedelivery(context.Background(), Redelivery{UserID: "u1", SendID: "s2"})
	if _, _, err = g.Check(no, redeliver, frameAt); CodeOf(err) != CodeNotCrossed {
		t.Fatalf("a redelivery of a send that never crossed: %v", err)
	}
}

func TestTheTransportClassesEveryRequest(t *testing.T) {
	g, _, _, _ := coreGate(t)
	var hits sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Store(r.Method+" "+r.URL.Path, true)
	}))
	defer srv.Close()
	client := &http.Client{Transport: g.Transport(TableFixtureHTTP, http.DefaultTransport)}
	do := func(ctx context.Context, method, path string) error {
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+path, strings.NewReader("x"))
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	send := WithPermit(context.Background(), permit("send"))
	if err := do(send, http.MethodPost, "/upload"); err != nil {
		t.Fatal(err)
	}
	if err := do(send, http.MethodGet, "/upload"); CodeOf(err) != CodeSite {
		t.Fatalf("a request outside the table: %v", err)
	}
	if err := do(send, http.MethodPost, "/login/username"); CodeOf(err) != CodeKind {
		t.Fatalf("a login step under a send's permit: %v", err)
	}
	// Each login step has its own line (3c-2: each is its own site, state-changing or not); a
	// path the table doesn't list is refused.
	if err := do(WithPermit(context.Background(), permit("connect")), http.MethodPost, "/login/x"); CodeOf(err) != CodeSite {
		t.Fatalf("a login path outside the table: %v", err)
	}
	if _, ok := hits.Load("GET /upload"); ok {
		t.Fatal("a refused request reached the provider")
	}
}

func TestPackageEntryPointsFailClosedBeforeInstall(t *testing.T) {
	was := installed.Load()
	installed.Store(false)
	defer installed.Store(was)
	if _, _, err := Check(readCtx(), testRead, queueAt); !errors.Is(err, ErrGateMissing) {
		t.Fatal(err)
	}
	if _, _, err := Dial(readCtx(), Declare("fixture/dial", ClassRead), At{Writer: WriterFixtureDial, Role: RoleAccount}); !errors.Is(err, ErrGateMissing) {
		t.Fatal(err)
	}
	var hit bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer srv.Close()
	req, _ := http.NewRequestWithContext(WithPermit(context.Background(), permit("send")), http.MethodPost, srv.URL+"/upload", nil)
	if _, err := (&http.Client{Transport: Transport(TableFixtureHTTP, nil)}).Do(req); !errors.Is(err, ErrGateMissing) || hit {
		t.Fatalf("%v, reached %v", err, hit)
	}
	if err := verify(Hooks()); err == nil {
		t.Fatal("verify passed before install")
	}
}

func TestTheCommandKindsAreTheEncodingsOwn(t *testing.T) {
	// The registry names kinds by the strings internal/command uses (checked by the connector's
	// tests against command.Kind*); every one listed is a real kind.
	known := map[string]bool{"send": true, "edit": true, "react": true, "unreact": true, "redact": true, "read": true,
		"typing": true, "backfill": true, "contacts": true, "chatStart": true, "connect": true, "loginInput": true,
		"loginRenew": true, "loginCancel": true, "disconnect": true, "loginCleanup": true}
	for name, e := range registry {
		for _, k := range e.Kinds {
			if !known[k] {
				t.Errorf("%s names kind %q", name, k)
			}
		}
		if e.Class.needsPermit() && len(e.Kinds) == 0 && e.Class != ClassCleanup {
			t.Errorf("%s is an effect no permit covers", name)
		}
	}
}

// A send reached beneath a live lease (a read's, a dial's) joins it, and still writes its
// crossing record before anything leaves (review repair).
func TestASendJoinedToALiveLeaseCrossesFirst(t *testing.T) {
	limits(t, time.Second, 50*time.Millisecond, 50*time.Millisecond)
	g, _, cross, _ := coreGate(t)
	dialSite := Declare("fixture/dial", ClassRead)
	p := permit("send")
	p.SendID = "s-nested"
	dialCtx, dial, err := g.Dial(readCtx(), dialSite, At{Writer: WriterFixtureDial, Role: RoleAccount})
	if err != nil {
		t.Fatal(err)
	}
	defer dial.End()
	nested := WithPermit(dialCtx, p)
	_, joined, err := g.Check(nested, testSend, frameAt)
	if err != nil {
		t.Fatal(err)
	}
	if joined.parent != dial {
		t.Fatal("the send didn't join the dial's lease")
	}
	// Durable before the write: the record is there as the gate returns.
	if crossed, _ := cross.Crossed(context.Background(), "u1", "s-nested", "c1"); !crossed || cross.calls != 1 {
		t.Fatalf("the joined send's record: crossed %v after %d calls", crossed, cross.calls)
	}
	joined.End()
	// A record that can't be written refuses the joined send.
	cross.fail = errors.New("taken")
	if _, _, err = g.Check(nested, testSend, frameAt); CodeOf(err) != CodeCrossing {
		t.Fatalf("a joined send whose record failed: %v", err)
	}
	cross.fail = nil
	// The lease revoked while the record is written: nothing leaves.
	cross.during = func() { g.Fence.StartNow(HostScope) }
	if _, _, err = g.Check(nested, testSend, frameAt); CodeOf(err) != CodeRevoked {
		t.Fatalf("a joined send revoked while crossing: %v", err)
	}
}
