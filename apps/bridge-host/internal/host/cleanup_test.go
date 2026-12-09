package host

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/command"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/connector"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ledger"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/protocol"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/store"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/testconnector"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
)

// Cleanup as a granted effect on a gated core-mode host (ADR 0016 of the v2 repository, phase 3
// slice 3c-2b): a signed loginCleanup under its own cleanup grant reaches the fake provider once
// per command, settling by the provider's word; its targeting rule at admission and at the last
// check; manual-done; the operator's order; registrations after install; step 2's retry.

// cleanupCmd is the person's signed cleanup (or manual-done) of a row at a revision.
func (g *gatedHarness) cleanupCmd(p *corePerson, kind, row string, revision int64, o signedOpts) protocol.Command {
	c := g.trust.newCommand(p, kind)
	c.Network, c.Row, c.Revision = ledgerNet, row, revision
	return g.trust.signed(g.t, p, c, o)
}

// cleanups counts the provider's cleanup requests (and checks) for a ref, or all with "".
func (g *gatedHarness) cleanups(typ string) int {
	n := 0
	for _, r := range g.prov.Records() {
		if r.Type == typ {
			n++
		}
	}
	return n
}

// supersede reinstalls alice's account, leaving its earlier row superseded and pending, its
// session (whose ID the install kept as the row's material) still live at the provider.
func (g *gatedHarness) supersede() (*trust.LedgerRow, string) {
	g.t.Helper()
	ctx := context.Background()
	first, err := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount)
	if err != nil {
		g.t.Fatal(err)
	}
	old := g.rowByID(first)
	var sid string
	for _, r := range g.prov.Records() {
		if r.Type == "session" && sessionDigest(g.t, r.Ref) == old.Fingerprint {
			sid = r.Ref
		}
	}
	g.login(testconnector.FlowUsername, map[string]string{"username": string(aliceLogin)})
	waitUntil(g.t, "the earlier row superseded", 10*time.Second, func() bool { return g.rowByID(first).State == trust.LedgerSuperseded })
	return g.rowByID(first), sid
}

func cleanupsDone(t *testing.T, before int64) {
	t.Helper()
	waitUntil(t, "the cleanup run", 15*time.Second, func() bool { return connector.CleanupsRun() > before })
}

// A cleanup reaches the provider once per command and settles cleaned on its confirmation; one
// whose answer is withheld stays crossed (pending) and settles on a repeat; one the provider
// refuses stays crossed; after three tries the row is the person's (manual-done).
func TestACleanupSettlesByTheProvidersWord(t *testing.T) {
	shortLedger(t, time.Hour)
	wait := testconnector.CleanupWait
	testconnector.CleanupWait = time.Second
	t.Cleanup(func() { testconnector.CleanupWait = wait })
	g := startGated(t)
	t.Cleanup(ledger.Process().Wait)
	ctx := context.Background()

	// Confirmed.
	old, sid := g.supersede()
	if sid == "" || !g.prov.Holds("session:"+sid) {
		t.Fatal("the superseded row's session isn't live at the provider")
	}
	current, _ := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount)
	before := connector.CleanupsRun()
	g.mustCommand(g.cleanupCmd(g.alice, command.KindLoginCleanup, old.ID, old.Revision, signedOpts{}))
	cleanupsDone(t, before)
	r := g.rowByID(old.ID)
	if r.State != trust.LedgerCleaned || r.Pending() || r.Tries != 1 {
		t.Fatalf("a confirmed cleanup: %+v", r)
	}
	if g.prov.Holds("session:"+sid) || g.cleanups("cleanup") != 1 {
		t.Fatalf("the provider: session held %v, %d cleanups", g.prov.Holds("session:"+sid), g.cleanups("cleanup"))
	}
	// The current install's session is untouched, its row still installed.
	if cur := g.rowByID(current); cur.State != trust.LedgerInstalled {
		t.Fatalf("the current row: %+v", cur)
	}

	// Withheld: crossed, pending; a repeat (a new command at the row's revision now) settles it.
	old2, sid2 := g.supersede()
	g.prov.Set("withhold-cleanup", true)
	before = connector.CleanupsRun()
	g.mustCommand(g.cleanupCmd(g.alice, command.KindLoginCleanup, old2.ID, old2.Revision, signedOpts{}))
	cleanupsDone(t, before)
	g.prov.Set("withhold-cleanup", false)
	r = g.rowByID(old2.ID)
	if r.State != trust.LedgerCleanupCrossed || !r.Pending() || r.Tries != 1 || g.prov.Holds("session:"+sid2) {
		t.Fatalf("a withheld cleanup: %+v (held %v)", r, g.prov.Holds("session:"+sid2))
	}
	before = connector.CleanupsRun()
	g.mustCommand(g.cleanupCmd(g.alice, command.KindLoginCleanup, old2.ID, r.Revision, signedOpts{}))
	cleanupsDone(t, before)
	if r = g.rowByID(old2.ID); r.State != trust.LedgerAbsent || r.Pending() || r.Tries != 2 {
		t.Fatalf("the repeat: %+v", r)
	}

	// Refused by the provider three times: the row falls to the person.
	old3, sid3 := g.supersede()
	g.prov.Set("fail-cleanup", true)
	r = old3
	for try := 1; try <= trust.MaxCleanupTries; try++ {
		before = connector.CleanupsRun()
		g.mustCommand(g.cleanupCmd(g.alice, command.KindLoginCleanup, r.ID, r.Revision, signedOpts{}))
		cleanupsDone(t, before)
		if r = g.rowByID(old3.ID); r.State != trust.LedgerCleanupCrossed || r.Tries != int64(try) {
			t.Fatalf("try %d: %+v", try, r)
		}
	}
	g.prov.Set("fail-cleanup", false)
	if status, _ := g.command(g.cleanupCmd(g.alice, command.KindLoginCleanup, r.ID, r.Revision, signedOpts{})); status != http.StatusConflict {
		t.Fatalf("a fourth try: %d", status)
	}
	if !g.prov.Holds("session:" + sid3) {
		t.Fatal("a refused removal removed the session")
	}
	g.mustCommand(g.cleanupCmd(g.alice, command.KindManualDone, r.ID, r.Revision, signedOpts{}))
	waitUntil(t, "manual-done", 10*time.Second, func() bool { return g.rowByID(old3.ID).State == trust.LedgerManualDone })
	if r = g.rowByID(old3.ID); r.Pending() {
		t.Fatalf("manual-done: %+v", r)
	}
}

// The targeting rule refuses at admission, and nothing reaches the provider: another person's
// row (signed by the signer's own key, under a valid cleanup grant); a stale revision; an
// installed row; a settled row; a row of another network; a superseded row whose fingerprint an
// installed row holds; a manual-only row; a command carrying an identifier of its own; and any
// grant but a cleanup grant. Two concurrent cleanups of one row cross once.
func TestCleanupTargeting(t *testing.T) {
	shortLedger(t, time.Hour)
	g := startGated(t)
	t.Cleanup(ledger.Process().Wait)
	ctx := context.Background()
	bob := g.trust.bind(t, "bob")
	old, _ := g.supersede()
	current, _ := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount)
	installed := g.rowByID(current)
	refuse := func(name string, cmd protocol.Command) {
		t.Helper()
		before := g.cleanups("cleanup")
		if status, body := g.command(cmd); status != http.StatusConflict && status != http.StatusForbidden && status != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, status, body)
		}
		time.Sleep(50 * time.Millisecond)
		if g.cleanups("cleanup") != before {
			t.Fatalf("%s reached the provider", name)
		}
		if r := g.rowByID(old.ID); r.Revision != old.Revision || r.Tries != 0 {
			t.Fatalf("%s changed the row: %+v", name, r)
		}
	}
	refuse("another person's row", g.cleanupCmd(bob, command.KindLoginCleanup, old.ID, old.Revision, signedOpts{}))
	refuse("a stale revision", g.cleanupCmd(g.alice, command.KindLoginCleanup, old.ID, old.Revision-1, signedOpts{}))
	refuse("an installed row", g.cleanupCmd(g.alice, command.KindLoginCleanup, installed.ID, installed.Revision, signedOpts{}))
	refuse("an installed row, manual-done", g.cleanupCmd(g.alice, command.KindManualDone, installed.ID, installed.Revision, signedOpts{}))
	refuse("an unknown row", g.cleanupCmd(g.alice, command.KindLoginCleanup, "0123456789abcdef0123456789abcdef", 1, signedOpts{}))
	// A row of another network, sent to this host.
	e := trust.LoginEffect{Iss: coreIss, Sub: g.alice.sub, UserID: g.alice.userID, Network: "othernet", Session: "other-session-000",
		CommandID: "cmd-other-000000", Deadline: time.Now().Add(time.Minute).UnixMilli(),
		Cross: &trust.EntrySpec{Kind: "fixture-session", Step: "fixture/login-step", Policy: trust.PolicyConfirmed}}
	if _, err := g.trust.ledger.RecordLoginEffect(ctx, e); err != nil {
		t.Fatal(err)
	}
	other, err := g.trust.ledger.SettleLogin(ctx, "othernet", "other-session-000")
	if err != nil {
		t.Fatal(err)
	}
	refuse("a row of another network", g.cleanupCmd(g.alice, command.KindLoginCleanup, other.ID, other.Revision, signedOpts{}))
	// A cleanup grant only: a disconnect's grant for the same digest is refused.
	c := g.trust.newCommand(g.alice, command.KindLoginCleanup)
	c.Network, c.Row, c.Revision = ledgerNet, old.ID, old.Revision
	canonical, _ := command.Encode(&c)
	wrongGrant, _ := g.trust.grant(g.alice, command.KindDisconnect, command.Context(canonical), nil)
	refuse("a disconnect's grant", g.trust.signed(t, g.alice, c, signedOpts{grant: wrongGrant}))
	// A command carrying identifiers of its own: an extra field in otherwise canonical bytes.
	extra := append(append([]byte{}, canonical...), command.Frame([]byte("target"), []byte("$evt:x"))...)
	refuse("an extra field", g.trust.signed(t, g.alice, c, signedOpts{canonical: extra}))
	// Settled rows: cleaned by a cleanup, released by a pasted reinstall.
	settled, _ := g.supersede()
	before := connector.CleanupsRun()
	g.mustCommand(g.cleanupCmd(g.alice, command.KindLoginCleanup, settled.ID, settled.Revision, signedOpts{}))
	cleanupsDone(t, before)
	settled = g.rowByID(settled.ID)
	refuse("a settled row", g.cleanupCmd(g.alice, command.KindLoginCleanup, settled.ID, settled.Revision, signedOpts{}))

	// Two concurrent cleanups of one row cross once: the provider sees one removal.
	two, _ := g.supersede()
	removals := g.cleanups("cleanup")
	before = connector.CleanupsRun()
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		cmd := g.cleanupCmd(g.alice, command.KindLoginCleanup, two.ID, two.Revision, signedOpts{})
		go func() {
			defer wg.Done()
			_, _ = g.command(cmd)
		}()
	}
	wg.Wait()
	waitUntil(t, "both cleanups' runs", 15*time.Second, func() bool { return connector.CleanupsRun() >= before+2 })
	if r := g.rowByID(two.ID); r.Tries != 1 || r.State != trust.LedgerCleaned || g.cleanups("cleanup") != removals+1 {
		t.Fatalf("two concurrent cleanups: %+v, %d removals", r, g.cleanups("cleanup")-removals)
	}
}

// The targeting rule again at the last check, under the row's locks, the row read uncached: a
// cleanup admitted, then its row moved on (manual-done by another command) or the network fenced
// before it runs, is refused there and never crosses.
func TestCleanupTargetingAtTheLastCheck(t *testing.T) {
	shortLedger(t, time.Hour)
	g := startGated(t)
	t.Cleanup(ledger.Process().Wait)
	for _, c := range []struct {
		name string
		move func(r *trust.LedgerRow)
		code string
	}{
		{"the row moved on", func(r *trust.LedgerRow) {
			g.mustCommand(g.cleanupCmd(g.alice, command.KindManualDone, r.ID, r.Revision, signedOpts{}))
			waitUntil(t, "manual-done", 10*time.Second, func() bool { return g.rowByID(r.ID).State == trust.LedgerManualDone })
		}, ledger.RefusedRevision},
		{"fenced", func(*trust.LedgerRow) { g.trust.fenced.Store(true) }, ledger.RefusedFenced},
	} {
		old, _ := g.supersede()
		stalls := g.net.Stalls()
		stalls.Hold("cleanup-before-check")
		before, refusedBefore := connector.CleanupsRun(), connector.LastCheckRefusals(c.code)
		g.mustCommand(g.cleanupCmd(g.alice, command.KindLoginCleanup, old.ID, old.Revision, signedOpts{}))
		waitUntil(t, "the cleanup at its last check", 10*time.Second, func() bool { return stalls.Reached("cleanup-before-check") > 0 })
		removals := g.cleanups("cleanup")
		c.move(old)
		stalls.Release("cleanup-before-check")
		cleanupsDone(t, before)
		g.trust.fenced.Store(false)
		if connector.LastCheckRefusals(c.code) != refusedBefore+1 {
			t.Fatalf("%s: not refused for %s at the last check", c.name, c.code)
		}
		if r := g.rowByID(old.ID); r.Tries != 0 || r.State == trust.LedgerCleanupCrossed || r.CleanupCommand != "" && r.State != trust.LedgerManualDone || g.cleanups("cleanup") != removals {
			t.Fatalf("%s: the row %+v, %d removals", c.name, r, g.cleanups("cleanup")-removals)
		}
	}
}

// A manual-only row (a PIN guess whose answer was lost) refuses a cleanup, costing no try, and
// stays warned until manual-done.
func TestAManualRowWaitsForManualDone(t *testing.T) {
	shortLedger(t, time.Hour)
	g := startGated(t)
	t.Cleanup(ledger.Process().Wait)
	g.prov.Set("withhold-login-pin", true)
	session, step := g.beginLogin(testconnector.FlowPIN)
	g.submit(session, step, map[string]string{"username": "pin-user", "pin": "1234"}, func(h, c map[string]any) {
		c["exp"] = time.Now().Add(2 * time.Second).Unix()
	})
	waitUntil(t, "the PIN login settled", 15*time.Second, func() bool { return g.row(session).State == trust.LedgerUnknown })
	g.prov.Set("withhold-login-pin", false)
	r := g.row(session)
	if status, _ := g.command(g.cleanupCmd(g.alice, command.KindLoginCleanup, r.ID, r.Revision, signedOpts{})); status != http.StatusConflict {
		t.Fatalf("a cleanup of a manual row: %d", status)
	}
	if again := g.row(session); again.Tries != 0 || again.Revision != r.Revision || !again.Pending() {
		t.Fatalf("a refused manual cleanup changed the row: %+v", again)
	}
	g.mustCommand(g.cleanupCmd(g.alice, command.KindManualDone, r.ID, r.Revision, signedOpts{}))
	waitUntil(t, "manual-done", 10*time.Second, func() bool { return g.row(session).State == trust.LedgerManualDone })
	if r = g.row(session); r.Pending() {
		t.Fatalf("manual-done: %+v", r)
	}
}

// The operator's cleanup order (bridge-cleanup): the targeting rule with the person it names,
// then run by the row's host on the reconciler's beat, under a permit of its own.
func TestAnOperatorsCleanupOrder(t *testing.T) {
	shortLedger(t, 300*time.Millisecond)
	g := startGated(t)
	t.Cleanup(ledger.Process().Wait)
	ctx := context.Background()
	old, sid := g.supersede()
	bob := g.trust.bind(t, "bob")
	if _, err := g.trust.ledger.OrderCleanupFor(ctx, coreIss, bob.sub, old.ID, time.Now()); trust.LedgerCode(err) != "owner" {
		t.Fatalf("an order naming the wrong person: %v", err)
	}
	if _, err := g.trust.ledger.OrderCleanupFor(ctx, coreIss, g.alice.sub, old.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the order run", 15*time.Second, func() bool { return g.rowByID(old.ID).State == trust.LedgerCleaned })
	if g.prov.Holds("session:"+sid) || g.cleanups("cleanup") != 1 {
		t.Fatal("the order's removal")
	}
}

// A device registered after install: answered, it is installed beside its account (its host row
// in the same transaction as the account's metadata); its answer withheld, its row settles
// unknown, the account installed without it, and the next connect doesn't register again (the
// gate refuses it); its cleanup removes exactly that device.
func TestRegistrationsAfterInstall(t *testing.T) {
	shortLedger(t, time.Hour)
	wait := testconnector.CleanupWait
	testconnector.CleanupWait = time.Second
	t.Cleanup(func() { testconnector.CleanupWait = wait })
	g := startGated(t)
	t.Cleanup(ledger.Process().Wait)
	ctx := context.Background()

	// Answered.
	g.login(testconnector.FlowDevice, map[string]string{"username": "dev-ok"})
	waitUntil(t, "the device installed", 10*time.Second, func() bool {
		id, err := g.host.Store.LedgerRow(ctx, ledgerNet, "dev-ok", trust.RowKindDevice)
		return err == nil && g.rowByID(id).State == trust.LedgerInstalled
	})
	if p, _ := g.trust.ledger.DevicePointer(ctx, ledgerNet, "dev-ok"); p.Row == "" {
		t.Fatal("no device pointer")
	}
	if g.cleanups("device-register") != 1 {
		t.Fatalf("%d registrations", g.cleanups("device-register"))
	}

	// Withheld.
	g.prov.Set("withhold-device", true)
	session := g.login(testconnector.FlowDevice, map[string]string{"username": "dev-lost"})
	g.prov.Set("withhold-device", false)
	var dev *trust.LedgerRow
	waitUntil(t, "the device row settled", 15*time.Second, func() bool {
		r, err := g.trust.ledger.KindRow(ctx, ledgerNet, trust.RowKindDevice, session)
		dev = r
		return err == nil && r.State == trust.LedgerUnknown
	})
	if !dev.Pending() || g.cleanups("device-register") != 2 {
		t.Fatalf("a lost registration: %+v, %d registrations", dev, g.cleanups("device-register"))
	}
	if _, err := g.host.Store.LedgerRow(ctx, ledgerNet, "dev-lost", trust.RowKindDevice); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a lost registration has a host row")
	}
	// The account is installed and connects; its connect doesn't register again, now or after a
	// restart.
	if acct := g.row(session); acct.State != trust.LedgerInstalled {
		t.Fatalf("the account: %+v", acct)
	}
	g.restart("")
	time.Sleep(time.Second)
	if g.cleanups("device-register") != 2 {
		t.Fatalf("a connect registered again: %d", g.cleanups("device-register"))
	}
	// Its cleanup removes exactly that device.
	held := 0
	for _, r := range g.prov.Records() {
		if r.Type == "device-register" && g.prov.Holds("device:"+r.Ref) {
			held++
		}
	}
	before := connector.CleanupsRun()
	g.mustCommand(g.cleanupCmd(g.alice, command.KindLoginCleanup, dev.ID, dev.Revision, signedOpts{}))
	cleanupsDone(t, before)
	if r := g.rowByID(dev.ID); r.State != trust.LedgerCleaned {
		t.Fatalf("the device's cleanup: %+v", r)
	}
	after := 0
	for _, r := range g.prov.Records() {
		if r.Type == "device-register" && g.prov.Holds("device:"+r.Ref) {
			after++
		}
	}
	if after != held-1 {
		t.Fatalf("devices held: %d, then %d", held, after)
	}
}

// sqlState is a database error with a SQLSTATE, as PostgreSQL's.
type sqlState string

func (s sqlState) Error() string    { return "injected " + string(s) }
func (s sqlState) SQLState() string { return string(s) }

// Step 2's transaction runs again on a serialization failure or deadlock at any of its
// statements, from fresh reads, and ends as without it; forced past its cap it rolls back and the
// install settles as one that never committed.
func TestStep2RetriesASerializationFailure(t *testing.T) {
	shortLedger(t, time.Hour)
	g := startGated(t)
	t.Cleanup(ledger.Process().Wait)
	t.Cleanup(func() { ledger.SetInject(nil) })
	ctx := context.Background()
	n := 0
	for _, point := range []string{"step2-host-row", "step2-material", "step2-user-login"} {
		for _, state := range []string{"40001", "40P01"} {
			n++
			var once sync.Once
			ledger.SetInject(func(_ context.Context, at string) error {
				var err error
				if at == point {
					once.Do(func() { err = sqlState(state) })
				}
				return err
			})
			user := "retry-" + point + "-" + state
			session := g.login(testconnector.FlowUsername, map[string]string{"username": user})
			ledger.SetInject(nil)
			if r := g.row(session); r.State != trust.LedgerInstalled {
				t.Fatalf("%s %s: %+v", point, state, r)
			}
			if !g.hasAccount(user) {
				t.Fatalf("%s %s: no account", point, state)
			}
		}
	}
	if n != 6 {
		t.Fatalf("%d injections", n)
	}
	// Past the cap: rolled back, the row unknown (its session step crossed), no account.
	ledger.SetInject(func(_ context.Context, at string) error {
		if at == "step2-user-login" {
			return sqlState("40001")
		}
		return nil
	})
	session, step := g.beginLogin(testconnector.FlowUsername)
	g.submit(session, step, map[string]string{"username": "retry-capped"}, nil)
	g.loginEnded(session, protocol.StepError)
	ledger.SetInject(nil)
	waitUntil(t, "the capped install settled", 10*time.Second, func() bool { return g.row(session).State == trust.LedgerUnknown })
	if g.hasAccount("retry-capped") {
		t.Fatal("a rolled-back install left an account")
	}
	if _, err := g.host.Store.LedgerRow(ctx, ledgerNet, "retry-capped", store.LedgerKindAccount); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a rolled-back install left a host row")
	}
}

// A cleanup command redelivered after the host's database was restored to before it resumes its
// own crossing (review repair, P2): C crossed the row from N to N+1 and its removal was refused;
// the host database is restored to a copy from before C was admitted, so C's ID is unknown there
// and the relay's redelivery is admitted again in full; the targeting rule recognises the row's own
// crossing by C at N+1, and C goes on: its removal reaches the provider, the row settles cleaned,
// and no second try is spent. Another command at N is refused meanwhile, and C redelivered again
// after its settling (the host restored once more) is refused, nothing reaching the provider.
func TestACleanupResumesAfterAHostDatabaseRestore(t *testing.T) {
	shortLedger(t, time.Hour)
	wait := testconnector.CleanupWait
	testconnector.CleanupWait = time.Second
	t.Cleanup(func() { testconnector.CleanupWait = wait })
	g := startGated(t)
	t.Cleanup(ledger.Process().Wait)
	old, sid := g.supersede()
	snap := g.snapshot() // from before C

	g.prov.Set("fail-cleanup", true)
	c := g.cleanupCmd(g.alice, command.KindLoginCleanup, old.ID, old.Revision, signedOpts{})
	before := connector.CleanupsRun()
	g.mustCommand(c)
	cleanupsDone(t, before)
	crossed := g.rowByID(old.ID)
	if crossed.State != trust.LedgerCleanupCrossed || crossed.Tries != 1 || crossed.Revision != old.Revision+1 ||
		!g.prov.Holds("session:"+sid) {
		t.Fatalf("C's refused removal: %+v (held %v)", crossed, g.prov.Holds("session:"+sid))
	}
	// Another command at the revision C named is refused (C crossed once).
	if status, _ := g.command(g.cleanupCmd(g.alice, command.KindLoginCleanup, old.ID, old.Revision, signedOpts{})); status != http.StatusConflict {
		t.Fatalf("another command at N: %d", status)
	}
	g.prov.Set("fail-cleanup", false)

	// The host's database back to before C; the relay redelivers C.
	g.restart(snap)
	removals := g.cleanups("cleanup")
	before = connector.CleanupsRun()
	if status, body := g.command(c); status != http.StatusAccepted {
		t.Fatalf("C redelivered after the restore: %d %s", status, body)
	}
	cleanupsDone(t, before)
	settled := g.rowByID(old.ID)
	if settled.State != trust.LedgerCleaned || settled.Tries != 1 || settled.CleanupCommand != crossed.CleanupCommand ||
		g.prov.Holds("session:"+sid) || g.cleanups("cleanup") != removals+1 {
		t.Fatalf("C resumed: %+v, %d removals", settled, g.cleanups("cleanup")-removals)
	}

	// Restored once more and redelivered after its settling: refused, nothing at the provider.
	g.restart(snap)
	removals = g.cleanups("cleanup")
	if status, _ := g.command(c); status != http.StatusConflict {
		t.Fatalf("C redelivered after its settling: %d", status)
	}
	time.Sleep(200 * time.Millisecond)
	if r := g.rowByID(old.ID); r.Revision != settled.Revision || g.cleanups("cleanup") != removals {
		t.Fatalf("a settled C changed something: %+v", r)
	}
}

// A signed command can't pose as an operator's order (review repair, P2): the order's ID, which
// bridge-cleanup prints, is a valid signed command ID too. An order crosses a row and its removal is
// refused; the row's owner then signs a cleanup whose command ID is the order's, naming the revision
// the order named: refused at admission (the crossing is the order's, not this command's), nothing
// reaching the provider and no try spent; the row stays the order's.
func TestASignedCommandCantPoseAsAnOrder(t *testing.T) {
	shortLedger(t, 300*time.Millisecond)
	wait := testconnector.CleanupWait
	testconnector.CleanupWait = time.Second
	t.Cleanup(func() { testconnector.CleanupWait = wait })
	g := startGated(t)
	t.Cleanup(ledger.Process().Wait)
	ctx := context.Background()
	old, sid := g.supersede()
	g.prov.Set("fail-cleanup", true)
	o, err := g.trust.ledger.OrderCleanupFor(ctx, coreIss, g.alice.sub, old.ID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the order's crossing", 15*time.Second, func() bool {
		r := g.rowByID(old.ID)
		return r.State == trust.LedgerCleanupCrossed && r.CleanupBy == trust.CleanupByOrder && r.CleanupCommand == o.ID
	})
	time.Sleep(2 * time.Second) // its refused removal answered and settled (nothing settled)
	g.prov.Set("fail-cleanup", false)
	crossed := g.rowByID(old.ID)
	removals := g.cleanups("cleanup")

	posing := g.trust.newCommand(g.alice, command.KindLoginCleanup)
	posing.CommandID, posing.Network, posing.Row, posing.Revision = o.ID, ledgerNet, old.ID, o.Revision
	if status, body := g.command(g.trust.signed(t, g.alice, posing, signedOpts{})); status != http.StatusConflict {
		t.Fatalf("a signed command posing as the order: %d %s", status, body)
	}
	time.Sleep(300 * time.Millisecond)
	r := g.rowByID(old.ID)
	if r.Revision != crossed.Revision || r.Tries != crossed.Tries || r.CleanupBy != trust.CleanupByOrder ||
		g.cleanups("cleanup") != removals || !g.prov.Holds("session:"+sid) {
		t.Fatalf("the posing command changed something: %+v, %d removals", r, g.cleanups("cleanup")-removals)
	}
}
