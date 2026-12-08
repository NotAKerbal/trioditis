package effect

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// limits shortens the lease bounds for one test.
func limits(t *testing.T, handshake, drain, ack time.Duration) {
	t.Helper()
	h, d, a := HandshakeLimit, DrainLimit, AckLimit
	HandshakeLimit, DrainLimit, AckLimit = handshake, drain, ack
	t.Cleanup(func() { HandshakeLimit, DrainLimit, AckLimit = h, d, a })
}

var (
	testRead = Declare("fixture/ping", ClassRead)
	testSend = Declare("fixture/send", ClassAct)
)

func readCtx() context.Context {
	return WithAccount(context.Background(), Account{UserID: "u1", LoginID: "l1"})
}

var queueAt = At{Writer: WriterFixtureQueue, Role: RoleAccount}
var frameAt = At{Writer: WriterFixtureFrame, Role: RoleAccount}

type closeCount struct{ n atomic.Int32 }

func (c *closeCount) Close() error { c.n.Add(1); return nil }

func TestFenceWaitsForALeaseThenLands(t *testing.T) {
	limits(t, time.Second, 2*time.Second, 200*time.Millisecond)
	g := NewGate()
	_, lease, err := g.Check(readCtx(), testRead, queueAt)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan Result, 1)
	go func() { done <- g.Fence.Start(HostScope) }()
	time.Sleep(50 * time.Millisecond)
	// Closing: a new check is refused at once, never queued.
	began := time.Now()
	if _, _, err = g.Check(readCtx(), testRead, queueAt); CodeOf(err) != CodeFenced {
		t.Fatalf("a check while closing: %v", err)
	}
	if time.Since(began) > 20*time.Millisecond {
		t.Fatalf("a check while closing waited %s", time.Since(began))
	}
	select {
	case <-done:
		t.Fatal("the fence landed with a live lease")
	case <-time.After(100 * time.Millisecond):
	}
	lease.End()
	res := <-done
	if res.Drained != 1 || res.Revoked != 0 || res.Stuck {
		t.Fatalf("result %+v", res)
	}
	if state, _ := g.Fence.State(HostScope); state != Fenced {
		t.Fatalf("state %v", state)
	}
	if err = g.Fence.Lift(HostScope); err != nil {
		t.Fatal(err)
	}
	if _, lease, err = g.Check(readCtx(), testRead, queueAt); err != nil {
		t.Fatal(err)
	}
	lease.End()
}

func TestFenceRevokesALeaseAtTheDrainLimit(t *testing.T) {
	limits(t, time.Second, 300*time.Millisecond, 300*time.Millisecond)
	g := NewGate()
	ctx, lease, err := g.Check(readCtx(), testRead, queueAt)
	if err != nil {
		t.Fatal(err)
	}
	conn := &closeCount{}
	lease.Give(conn)
	// The operation notices its revocation (its context) and ends.
	go func() {
		<-ctx.Done()
		lease.End()
	}()
	res := g.Fence.Start(HostScope)
	if res.Revoked != 1 || res.Stuck || conn.n.Load() != 1 {
		t.Fatalf("result %+v, closes %d", res, conn.n.Load())
	}
	if res.Took < 300*time.Millisecond || res.Took > 500*time.Millisecond {
		t.Fatalf("took %s", res.Took)
	}
	if !lease.Revoked() {
		t.Fatal("not revoked")
	}
	// A revoked lease refuses everything after it.
	if _, _, err = g.Check(ctx, testRead, queueAt); CodeOf(err) != CodeRevoked {
		t.Fatalf("a check under a revoked lease: %v", err)
	}
	late := &closeCount{}
	lease.Give(late)
	if late.n.Load() != 1 {
		t.Fatal("something given to a revoked lease wasn't closed")
	}
}

func TestAnOperationThatIgnoresItsRevocationLeavesTheScopeStuck(t *testing.T) {
	limits(t, time.Second, 100*time.Millisecond, 200*time.Millisecond)
	g := NewGate()
	_, lease, err := g.Check(readCtx(), testRead, queueAt)
	if err != nil {
		t.Fatal(err)
	}
	res := g.Fence.Start(HostScope)
	if !res.Stuck || res.Took > 400*time.Millisecond {
		t.Fatalf("result %+v", res)
	}
	if err = g.Fence.Lift(HostScope); !errors.Is(err, ErrStuck) {
		t.Fatalf("lift: %v", err)
	}
	lease.End()
	if err = g.Fence.Lift(HostScope); !errors.Is(err, ErrStuck) {
		t.Fatalf("lift after the end: %v", err)
	}
	if _, _, err = g.Check(readCtx(), testRead, queueAt); CodeOf(err) != CodeFenced {
		t.Fatalf("check while stuck: %v", err)
	}
}

// The bounds themselves: a lease that never ends is revoked at 10 s and the fence lands by
// 12 s.
func TestFenceLandsWithinTwelveSeconds(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 12 s")
	}
	g := NewGate()
	_, lease, err := g.Check(readCtx(), testRead, queueAt)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.End()
	res := g.Fence.Start(HostScope)
	if res.Took < 12*time.Second-50*time.Millisecond || res.Took > 12*time.Second+500*time.Millisecond || !res.Stuck || res.Revoked != 1 {
		t.Fatalf("result %+v", res)
	}
}

func TestRegisteredConnectionsCloseAtTheFenceAndLateRegistrationsClose(t *testing.T) {
	limits(t, time.Second, 200*time.Millisecond, 100*time.Millisecond)
	g := NewGate()
	_, dial, err := g.Dial(readCtx(), Declare("fixture/dial", ClassRead), At{Writer: WriterFixtureDial, Role: RoleAccount})
	if err != nil {
		t.Fatal(err)
	}
	conn := &closeCount{}
	if err = dial.Register(conn); err != nil {
		t.Fatal(err)
	}
	// A dial still in its handshake when the fence starts.
	_, dial2, err := g.Dial(readCtx(), Declare("fixture/dial", ClassRead), At{Writer: WriterFixtureDial, Role: RoleAccount})
	if err != nil {
		t.Fatal(err)
	}
	raw := &closeCount{}
	dial2.Give(raw)
	res := g.Fence.Start(HostScope)
	if conn.n.Load() != 1 {
		t.Fatal("the registered connection wasn't closed")
	}
	if raw.n.Load() != 1 || res.Revoked != 1 {
		t.Fatalf("the raw connection of a dial in its handshake wasn't closed: %+v", res)
	}
	late := &closeCount{}
	if err = dial2.Register(late); !errors.Is(err, ErrRevoked) || late.n.Load() != 1 {
		t.Fatalf("a late registration: %v, closes %d", err, late.n.Load())
	}
}

func TestAccountScopeLeavesOthersOpen(t *testing.T) {
	limits(t, time.Second, 100*time.Millisecond, 100*time.Millisecond)
	g := NewGate()
	other := WithAccount(context.Background(), Account{UserID: "u2", LoginID: "l2"})
	g.Fence.Start(AccountScope("l1"))
	if _, _, err := g.Check(readCtx(), testRead, queueAt); CodeOf(err) != CodeFenced {
		t.Fatalf("the fenced account: %v", err)
	}
	_, lease, err := g.Check(other, testRead, queueAt)
	if err != nil {
		t.Fatalf("another account: %v", err)
	}
	lease.End()
}

// Nested checks (a gated transport under a gated dial) racing fences never deadlock, and a
// joined check is refused once the fence is closing.
func TestNestedChecksRacingFencesNeverDeadlock(t *testing.T) {
	limits(t, time.Second, 20*time.Millisecond, 20*time.Millisecond)
	g := NewGate()
	dialSite := Declare("fixture/dial", ClassRead)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				ctx, outer, err := g.Dial(readCtx(), dialSite, At{Writer: WriterFixtureDial, Role: RoleAccount})
				if err != nil {
					time.Sleep(time.Millisecond)
					continue
				}
				if rand.IntN(2) == 0 {
					time.Sleep(time.Duration(rand.IntN(200)) * time.Microsecond)
				}
				if _, inner, err := g.Check(ctx, testRead, queueAt); err == nil {
					inner.End()
				}
				if rand.IntN(2) == 0 {
					_ = outer.Register(io.NopCloser(nil))
				} else {
					outer.End()
				}
			}
		}()
	}
	deadline := time.After(3 * time.Second)
	rounds := 0
loop:
	for {
		select {
		case <-deadline:
			break loop
		default:
		}
		done := make(chan struct{})
		go func() {
			g.Fence.Start(HostScope)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("a fence didn't land")
		}
		_ = g.Fence.Lift(HostScope)
		rounds++
	}
	close(stop)
	wg.Wait()
	if rounds < 10 {
		t.Fatalf("only %d rounds", rounds)
	}
}
