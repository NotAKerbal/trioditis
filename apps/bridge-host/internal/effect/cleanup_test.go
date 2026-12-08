package effect

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// fakeCleanups is the ledger's word on cleanups: crossed rows by (row, command).
type fakeCleanups struct {
	mu      sync.Mutex
	crossed map[string]string // row → the command that crossed it
	reads   int
}

func (c *fakeCleanups) Crossed(ctx context.Context, p *Permit) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	if c.crossed[p.LedgerRow] != p.CommandID || p.CommandID == "" {
		return errors.New("not crossed by this command")
	}
	return nil
}

var (
	testCleanup = Declare("fixture/cleanup", ClassCleanup)
	testLogin   = Declare("fixture/login-step", ClassLogin)
	httpAt      = At{Writer: TableFixtureHTTP}
)

func cleanupPermit(command, row string) *Permit {
	p := permit("loginCleanup")
	p.CommandID, p.LedgerRow, p.Account = command, row, ""
	return p
}

func cleanupGate(t *testing.T) (*Gate, *fakeAuthority, *fakeCleanups, *time.Time) {
	t.Helper()
	g := NewGate()
	auth := &fakeAuthority{state: TrustState{Iss: "iss", Sub: "sub-1", Rep: 3, BridgeEpoch: 1, PinEpoch: 1, KV: 1}}
	cleanups := &fakeCleanups{crossed: map[string]string{"row-1": "clean-1"}}
	clock := now0
	g.Configure(Config{Authority: auth, Crossings: &fakeCrossings{}, Cleanups: cleanups, Now: func() time.Time { return clock }})
	return g, auth, cleanups, &clock
}

// A cleanup's removal passes only under its own permit, whose row its own command crossed into
// cleanup (read under the lease), on its own lease, before its deadline, unfenced; and never with
// no ledger to ask.
func TestACleanupPassesOnlyUnderItsOwnCrossing(t *testing.T) {
	g, auth, cleanups, clock := cleanupGate(t)
	p := cleanupPermit("clean-1", "row-1")
	ctx, lease, err := g.Check(WithPermit(context.Background(), p), testCleanup, httpAt)
	if err != nil {
		t.Fatalf("a crossed cleanup refused: %v", err)
	}
	if cleanups.reads != 1 {
		t.Fatalf("the crossing was read %d times", cleanups.reads)
	}
	// Its own lease it may join (a dial, then a write on it).
	if _, joined, err := g.Check(ctx, testCleanup, httpAt); err != nil {
		t.Fatalf("a cleanup joining its own lease: %v", err)
	} else {
		joined.End()
	}
	lease.End()

	refused := map[string]struct {
		p    *Permit
		code string
	}{
		"another command":               {cleanupPermit("clean-2", "row-1"), CodeLedger},
		"another row":                   {cleanupPermit("clean-1", "row-2"), CodeLedger},
		"no row":                        {cleanupPermit("clean-1", ""), CodeLedger},
		"a login's permit":              {permit("connect"), CodeKind},
		"a disconnect's permit":         {permit("disconnect"), CodeKind},
		"another person's sub":          {func() *Permit { q := cleanupPermit("clean-1", "row-1"); q.Sub = "sub-2"; return q }(), CodeEpoch},
		"admitted under an earlier rep": {func() *Permit { q := cleanupPermit("clean-1", "row-1"); q.Rep = 2; return q }(), CodeEpoch},
	}
	for name, c := range refused {
		if _, _, err := g.Check(WithPermit(context.Background(), c.p), testCleanup, httpAt); CodeOf(err) != c.code {
			t.Errorf("%s: %v (want %s)", name, err, c.code)
		}
	}
	// Past its deadline.
	*clock = time.Unix(p.GrantExp, 0)
	if _, _, err := g.Check(WithPermit(context.Background(), p), testCleanup, httpAt); CodeOf(err) != CodeExpired {
		t.Fatalf("a cleanup past its deadline: %v", err)
	}
	*clock = now0
	// Fenced.
	auth.set(func(s *TrustState) { s.Fenced = true })
	if _, _, err := g.Check(WithPermit(context.Background(), p), testCleanup, httpAt); CodeOf(err) != CodeFenced {
		t.Fatalf("a cleanup while fenced: %v", err)
	}
	auth.set(func(s *TrustState) { s.Fenced = false })
	// No ledger: nothing of a cleanup passes.
	g.Configure(Config{Authority: auth, Crossings: &fakeCrossings{}, Now: func() time.Time { return now0 }})
	if _, _, err := g.Check(WithPermit(context.Background(), p), testCleanup, httpAt); CodeOf(err) != CodeLedger {
		t.Fatalf("a cleanup with no ledger: %v", err)
	}
	g.Configure(Config{Cleanups: cleanups})
	if _, _, err := g.Check(WithPermit(context.Background(), p), testCleanup, httpAt); err != nil {
		t.Fatalf("legacy mode with a ledger: %v", err)
	}
}

// A cleanup never runs under the original login's lease: refused under it live (it isn't its own)
// and revoked.
func TestACleanupNeverRunsUnderALoginsLease(t *testing.T) {
	limits(t, time.Second, 50*time.Millisecond, 50*time.Millisecond)
	g, _, _, _ := cleanupGate(t)
	login := permit("connect")
	login.LoginSession, login.Account = "session-1", ""
	loginCtx, loginLease, err := g.Check(WithPermit(context.Background(), login), testLogin, httpAt)
	if err != nil {
		t.Fatal(err)
	}
	// The cleanup's permit on the login's context: a live lease that isn't its own.
	underLogin := WithPermit(loginCtx, cleanupPermit("clean-1", "row-1"))
	if _, _, err := g.Check(underLogin, testCleanup, httpAt); CodeOf(err) != CodeLease {
		t.Fatalf("a cleanup under a login's live lease: %v", err)
	}
	// The login's lease revoked by a fence: refused as revoked.
	done := make(chan Result, 1)
	go func() { done <- g.Fence.Start(HostScope) }()
	time.Sleep(200 * time.Millisecond)
	if _, _, err := g.Check(underLogin, testCleanup, httpAt); CodeOf(err) != CodeRevoked {
		t.Fatalf("a cleanup under a login's revoked lease: %v", err)
	}
	loginLease.End()
	<-done
	g.Fence.Reset() // the login's lease outlived its acknowledgment: the scope is stuck
	// And on a fresh context of its own it passes.
	if _, l, err := g.Check(WithPermit(context.Background(), cleanupPermit("clean-1", "row-1")), testCleanup, httpAt); err != nil {
		t.Fatalf("a cleanup on its own lease: %v", err)
	} else {
		l.End()
	}
}
