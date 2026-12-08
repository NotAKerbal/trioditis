package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/command"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/effect"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/fingerprint"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ids"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ledger"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/protocol"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/store"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/testconnector"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
)

// The provider-state ledger on a gated core-mode host (ADR 0016 of the v2 repository, phase 3
// slice 3c-2): login transactions, the install commit across two stores, replacement, the
// reconciler and adoption, through the fixture's login styles and its fake provider.

const ledgerNet = "testnet"

// shortLedger shortens the fence's drain and the ledger's slow retries for a test.
func shortLedger(t *testing.T, retryEvery time.Duration) {
	drain, retry := effect.DrainLimit, ledger.RetryEvery
	effect.DrainLimit, ledger.RetryEvery = 300*time.Millisecond, retryEvery
	t.Cleanup(func() { effect.DrainLimit, ledger.RetryEvery = drain, retry })
}

// beginLogin sends a connect for flow and waits for its input step.
func (g *gatedHarness) beginLogin(flow string) (string, string) {
	g.t.Helper()
	connect := g.trust.newCommand(g.alice, command.KindConnect)
	connect.Network, connect.Flow = ledgerNet, flow
	g.mustCommand(g.trust.signed(g.t, g.alice, connect, signedOpts{}))
	session := connect.CommandID
	step := g.gw.waitFor(g.t, "the login's input step", func(e *protocol.Event) bool {
		return e.Type == protocol.EventLoginStep && e.LoginSessionID == session && e.Step.Type == protocol.StepUserInput
	}).Step
	return session, step.StepID
}

// submit answers a login's input step; grantMod edits its grant (a short deadline).
func (g *gatedHarness) submit(session, stepID string, input map[string]string, grantMod func(h, c map[string]any)) {
	g.t.Helper()
	cmd := g.trust.newCommand(g.alice, command.KindLoginInput)
	cmd.Network, cmd.Session, cmd.Step = ledgerNet, session, stepID
	env := g.sealForBridge("alice", session+"/"+stepID, protocol.LoginSubmitPlaintext{Input: input})
	cmd.Payload = sealedHash(env)
	g.mustCommand(g.trust.signed(g.t, g.alice, cmd, signedOpts{sealed: env, grantMod: grantMod}))
}

func (g *gatedHarness) loginEnded(session string, typ string) *protocol.LoginStep {
	g.t.Helper()
	return g.gw.waitFor(g.t, "the login's end", func(e *protocol.Event) bool {
		return e.Type == protocol.EventLoginStep && e.LoginSessionID == session && e.Step.Type == typ
	}).Step
}

// login runs a login to its install and returns its session.
func (g *gatedHarness) login(flow string, input map[string]string) string {
	g.t.Helper()
	session, step := g.beginLogin(flow)
	g.submit(session, step, input, nil)
	g.loginEnded(session, protocol.StepComplete)
	return session
}

func (g *gatedHarness) row(session string) *trust.LedgerRow {
	g.t.Helper()
	r, err := g.trust.ledger.LoginRow(context.Background(), ledgerNet, session)
	if err != nil {
		g.t.Fatalf("the login's ledger row: %v", err)
	}
	return r
}

func (g *gatedHarness) rowByID(id string) *trust.LedgerRow {
	g.t.Helper()
	r, err := g.trust.ledger.LedgerRowByID(context.Background(), id)
	if err != nil {
		g.t.Fatal(err)
	}
	return r
}

// steps lists the login steps the provider received for a session, in order.
func (g *gatedHarness) steps(session string) []string {
	var out []string
	for _, r := range g.prov.Records() {
		if r.Type == "login-step" && r.Session == session {
			out = append(out, r.ID)
		}
	}
	return out
}

// hasAccount says the host holds an account for loginID, in user_login or its ledger host row.
func (g *gatedHarness) hasAccount(loginID string) bool {
	ctx := context.Background()
	if _, err := g.host.Store.LedgerRow(ctx, ledgerNet, loginID, store.LedgerKindAccount); err == nil {
		return true
	}
	ul, err := g.host.Bridge.DB.UserLogin.GetByID(ctx, networkid.UserLoginID(loginID))
	return err == nil && ul != nil
}

// snapshot copies the host's database (a backup's, as a restore brings it back).
func (g *gatedHarness) snapshot() string {
	g.t.Helper()
	path := filepath.Join(g.t.TempDir(), "snapshot.db")
	if _, err := g.host.DB.Exec(context.Background(), `VACUUM INTO '`+path+`'`); err != nil {
		g.t.Fatal(err)
	}
	return path
}

// restart stops the host and starts another on the same folder; with restore, its database is
// first replaced by a snapshot.
func (g *gatedHarness) restart(restore string) {
	g.t.Helper()
	dir := g.harness.dir
	g.host.Stop()
	if restore != "" {
		db := filepath.Join(dir, ledgerNet+".db")
		for _, suffix := range []string{"-wal", "-shm"} {
			_ = os.Remove(db + suffix)
		}
		data, err := os.ReadFile(restore)
		if err != nil {
			g.t.Fatal(err)
		}
		// A new file renamed into place, as a restore lays down its own: a handle the stopped
		// host still held on the old file can't checkpoint into it.
		if err = os.WriteFile(db+".restore", data, 0o600); err != nil {
			g.t.Fatal(err)
		}
		if err = os.Rename(db+".restore", db); err != nil {
			g.t.Fatal(err)
		}
	}
	g.harness = gatedHost(g.t, dir, g.gw, g.trust, g.hold, g.sockets, g.web, g.offset)
	g.t.Cleanup(g.host.Stop)
}

// crash ends the host as a crash would at the point its work is held: the trust service stops
// answering first, so nothing the old process does afterwards lands there, and its slow retries
// (RetryEvery) never come round in the test; then a new host starts on the same database.
func (g *gatedHarness) crash() {
	g.t.Helper()
	g.trust.down.Store(true)
	dir := g.harness.dir
	g.host.Stop()
	// The old process's quick retries run out against the stopped service.
	time.Sleep(2 * time.Second)
	g.trust.down.Store(false)
	g.harness = gatedHost(g.t, dir, g.gw, g.trust, g.hold, g.sockets, g.web, g.offset)
	g.t.Cleanup(g.host.Stop)
}

// A login transaction is one effect: once its first state-changing byte may have left, whatever
// ends it short of an install (the fence revoking its lease, its deadline, a crash) settles it
// unknown, durably. No retry or later step of it reaches the provider, nothing is installed, and
// the row survives a restart and a restore of the host's database. Each of the fixture's login
// styles, the provider taking the state-changing step and withholding its answer.
func TestLoginTransactionsArePoisoned(t *testing.T) {
	styles := []struct {
		flow, withheld string
		input          map[string]string
		// steps is what the provider holds for the session once it ends; entries the row's
		// entry kinds.
		steps   []string
		entries []string
	}{
		{testconnector.FlowUsername, "username", map[string]string{"username": "u-%d"}, []string{"username"}, []string{"fixture-session"}},
		{testconnector.FlowCookies, "cookies", map[string]string{"cookie": "c%d:secret"}, []string{"cookies"}, []string{"fixture-client"}},
		{testconnector.FlowKeys, "secret", map[string]string{"username": "k-%d"}, []string{"key", "secret"}, []string{"fixture-key", "fixture-secret"}},
		{testconnector.FlowPIN, "pin", map[string]string{"username": "p-%d", "pin": "1234"}, []string{"pin"}, []string{"fixture-pin"}},
	}
	endings := []string{"fence", "deadline", "crash"}
	n := 0
	for _, st := range styles {
		for _, ending := range endings {
			t.Run(st.flow+"/"+ending, func(t *testing.T) {
				shortLedger(t, time.Hour)
				g := startGated(t)
				g.t = t
				n++
				input := map[string]string{}
				for k, v := range st.input {
					input[k] = v
					if k != "pin" {
						input[k] = fmt.Sprintf(v, n)
					}
				}
				loginID := input["username"]
				if loginID == "" {
					loginID = fmt.Sprintf("c%d", n)
				}
				before := g.snapshot()
				g.prov.Set("withhold-login-"+st.withheld, true)
				session, step := g.beginLogin(st.flow)
				var mod func(h, c map[string]any)
				if ending == "deadline" {
					mod = func(_, c map[string]any) { c["exp"] = c["iat"].(int64) + 3 }
				}
				g.submit(session, step, input, mod)
				waitUntil(t, "the withheld step at the provider", 10*time.Second, func() bool {
					s := g.steps(session)
					return len(s) > 0 && s[len(s)-1] == st.withheld
				})
				if r := g.row(session); r.State != trust.LedgerCrossed {
					t.Fatalf("while the answer is withheld the row is %s", r.State)
				}
				switch ending {
				case "fence":
					g.trust.fenced.Store(true)
					g.loginEnded(session, protocol.StepError)
					g.trust.fenced.Store(false)
				case "deadline":
					g.loginEnded(session, protocol.StepError)
				case "crash":
					g.crash()
				}
				g.prov.Set("withhold-login-"+st.withheld, false)
				waitUntil(t, "the row settled", 10*time.Second, func() bool { return g.row(session).State != trust.LedgerCrossed })
				r := g.row(session)
				if r.State != trust.LedgerUnknown || !r.Pending() || len(r.Entries) != len(st.entries) {
					t.Fatalf("the poisoned login's row: %+v", r)
				}
				for i, kind := range st.entries {
					if r.Entries[i].Kind != kind || r.Entries[i].State != trust.EntryPending {
						t.Fatalf("entry %d: %+v", i, r.Entries[i])
					}
				}
				if st.flow == testconnector.FlowKeys {
					// The key and the secret were named before their steps left, and their material
					// kept.
					if r.Entries[0].Identity == "" || r.Entries[1].Identity == "" {
						t.Fatalf("an identity saved before its step wasn't kept: %+v", r.Entries)
					}
					kinds, _ := g.host.Store.LedgerMaterialKinds(context.Background(), r.ID)
					if fmt.Sprint(kinds) != "[fixture-key fixture-secret]" {
						t.Fatalf("material kept: %v", kinds)
					}
				}
				// Nothing more of the login reaches the provider, and nothing is installed.
				time.Sleep(time.Second)
				if got := g.steps(session); fmt.Sprint(got) != fmt.Sprint(st.steps) {
					t.Fatalf("the provider holds %v for the login, want %v", got, st.steps)
				}
				if g.hasAccount(loginID) {
					t.Fatal("a poisoned login installed an account")
				}
				// The row survives a restart, and a restore of the host's database from before
				// the login.
				g.restart("")
				g.restart(before)
				if again := g.row(session); again.State != trust.LedgerUnknown || again.Revision != r.Revision {
					t.Fatalf("after a restart and a restore: %+v", again)
				}
				if g.hasAccount(loginID) {
					t.Fatal("an account after the restore")
				}
				// And the same login session never goes on: a later effect of it is refused.
				p := &effect.Permit{UserID: "alice", LoginSession: session, CommandID: "cmd_later_effect_000", GrantExp: time.Now().Add(time.Minute).Unix()}
				if err := ledger.Process().Effect(context.Background(), p, effect.Declare("fixture/login-step", effect.ClassLogin), nil, ""); trust.LedgerCode(err) != "state" {
					t.Fatalf("a later effect of the poisoned login: %v", err)
				}
			})
		}
	}
}

// A login revoked before its first state-changing byte left, even after its dial, fails, and a
// new login goes ahead.
func TestALoginRevokedBeforeItCrossedFails(t *testing.T) {
	shortLedger(t, time.Hour)
	g := startGated(t)
	stalls := g.net.Stalls()
	stalls.Hold("before-check-login-step")
	session, step := g.beginLogin(testconnector.FlowUsername)
	g.submit(session, step, map[string]string{"username": "revoked"}, nil)
	waitUntil(t, "the stall", 10*time.Second, func() bool { return stalls.Reached("before-check-login-step") > 0 })
	if r := g.row(session); r.State != trust.LedgerOpen {
		t.Fatalf("after the login's dial: %+v", r)
	}
	g.trust.fenced.Store(true)
	waitUntil(t, "the fence", 5*time.Second, func() bool { s, _ := effect.Process().Fence.State(effect.HostScope); return s == effect.Fenced })
	stalls.Release("before-check-login-step")
	g.loginEnded(session, protocol.StepError)
	waitUntil(t, "the row settled", 5*time.Second, func() bool { return g.row(session).State != trust.LedgerOpen })
	if r := g.row(session); r.State != trust.LedgerFailed || len(r.Entries) != 0 {
		t.Fatalf("a login that never crossed: %+v", r)
	}
	if len(g.steps(session)) != 0 {
		t.Fatal("the refused step reached the provider")
	}
	g.trust.fenced.Store(false)
	waitUntil(t, "the lift", 5*time.Second, func() bool { s, _ := effect.Process().Fence.State(effect.HostScope); return s == effect.Open })
	again := g.login(testconnector.FlowUsername, map[string]string{"username": "revoked"})
	if r := g.row(again); r.State != trust.LedgerInstalled || r.LoginID != "revoked" {
		t.Fatalf("the next login: %+v", r)
	}
}

// The install commit: the host killed just before and just after each of its three writes. After
// a restart the reconciler leaves the two stores agreeing and removes nothing wrongly.
func TestInstallCommitAcrossACrash(t *testing.T) {
	cases := []struct {
		point string
		// want is the row's state after the restart; account whether the host then holds it.
		want    string
		account bool
	}{
		{"ledger-before-begin", trust.LedgerUnknown, false},
		{"ledger-after-begin", trust.LedgerUnknown, false},
		{"ledger-before-commit", trust.LedgerUnknown, false},
		{"ledger-after-commit", trust.LedgerInstalled, true},
		{"ledger-after-finish", trust.LedgerInstalled, true},
	}
	for i, c := range cases {
		t.Run(c.point, func(t *testing.T) {
			shortLedger(t, time.Hour)
			g := startGated(t)
			loginID := fmt.Sprintf("crash-%d", i)
			stalls := g.net.Stalls()
			stalls.Hold(c.point)
			session, step := g.beginLogin(testconnector.FlowUsername)
			g.submit(session, step, map[string]string{"username": loginID}, nil)
			waitUntil(t, "the stall", 10*time.Second, func() bool { return stalls.Reached(c.point) > 0 })
			hellos := g.accountHellos(loginID)
			g.abandon()
			waitUntil(t, "the reconciler", 10*time.Second, func() bool { return g.row(session).State == c.want })
			r := g.row(session)
			if g.hasAccount(loginID) != c.account {
				t.Fatalf("after the restart the host %s the account; the row is %+v", map[bool]string{true: "holds", false: "doesn't hold"}[!c.account], r)
			}
			ptr, installing, _ := g.trust.ledger.AccountPointer(context.Background(), ledgerNet, loginID)
			if installing || (c.account && ptr.Row != r.ID) || (!c.account && ptr.Row != "") {
				t.Fatalf("the pointer: %+v installing=%v; the row %+v", ptr, installing, r)
			}
			if c.account {
				waitUntil(t, "the account connected", 10*time.Second, func() bool { return g.accountHellos(loginID) > hellos })
			} else {
				time.Sleep(500 * time.Millisecond)
				if g.accountHellos(loginID) != hellos {
					t.Fatal("an account the ledger doesn't hold connected")
				}
			}
		})
	}
}

// abandon ends the host as a crash would at the point its work is held: that work never goes on
// (the fixture's ledger stalls hold through the end of their context, and the old process is
// only told to stop, never waited for), and a new host starts on a copy of what its database had
// committed (a transaction still open isn't in it).
func (g *gatedHarness) abandon() {
	g.t.Helper()
	snap := g.snapshot()
	old := g.harness
	dir := g.t.TempDir()
	data, err := os.ReadFile(snap)
	if err != nil {
		g.t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, ledgerNet+".db"), data, 0o600); err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() {
		// Told to stop, never waited for: one stalled inside an install may never stop.
		if old.host.stopping.CompareAndSwap(false, true) {
			go old.host.stop()
		}
	})
	g.harness = gatedHost(g.t, dir, g.gw, g.trust, g.hold, g.sockets, g.web, g.offset)
	g.t.Cleanup(g.host.Stop)
}

// accountHellos counts an account's connections to the provider.
func (g *gatedHarness) accountHellos(loginID string) int {
	n := 0
	for _, r := range g.prov.Records() {
		if r.Type == "hello" && r.Role == "account" && r.Session == loginID {
			n++
		}
	}
	return n
}

// The trust service stopped between the install's writes: step 3 waits for it, retried, and the
// account makes no dial until both stores agree.
func TestInstallWaitsForTheTrustServiceBetweenItsWrites(t *testing.T) {
	shortLedger(t, 300*time.Millisecond)
	g := startGated(t)
	stalls := g.net.Stalls()
	stalls.Hold("ledger-after-commit")
	session, step := g.beginLogin(testconnector.FlowUsername)
	g.submit(session, step, map[string]string{"username": "between"}, nil)
	waitUntil(t, "the stall", 10*time.Second, func() bool { return stalls.Reached("ledger-after-commit") > 0 })
	g.trust.down.Store(true)
	stalls.Release("ledger-after-commit")
	time.Sleep(2 * time.Second)
	if g.accountHellos("between") != 0 {
		t.Fatal("the account connected while its stores disagreed")
	}
	g.trust.down.Store(false)
	waitUntil(t, "step 3 landed", 10*time.Second, func() bool { return g.row(session).State == trust.LedgerInstalled })
	waitUntil(t, "the account connected", 10*time.Second, func() bool { return g.accountHellos("between") > 0 })
}

// Replacement: a reinstall of an account supersedes the row of the session it made (pending, to
// be cleaned) or releases one the person pasted; while it installs, the account acts for no one.
func TestReplacementAndTheFreeze(t *testing.T) {
	shortLedger(t, time.Hour)
	g := startGated(t)
	ctx := context.Background()
	first, err := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount)
	if err != nil {
		t.Fatal(err)
	}
	if r := g.rowByID(first); r.State != trust.LedgerInstalled || r.Origin != trust.OriginMade {
		t.Fatalf("the first install: %+v", r)
	}
	// Held between step 1 and step 2: the account is frozen (its keep-alives refused).
	stalls := g.net.Stalls()
	stalls.Hold("ledger-after-begin")
	session, step := g.beginLogin(testconnector.FlowUsername)
	g.submit(session, step, map[string]string{"username": string(aliceLogin)}, nil)
	waitUntil(t, "the stall", 10*time.Second, func() bool { return stalls.Reached("ledger-after-begin") > 0 })
	time.Sleep(400 * time.Millisecond)
	pings := g.count("ping")
	time.Sleep(time.Second)
	if g.count("ping") != pings {
		t.Fatal("a frozen account's keep-alives reached the provider")
	}
	stalls.Release("ledger-after-begin")
	g.loginEnded(session, protocol.StepComplete)
	second := g.row(session)
	if second.State != trust.LedgerInstalled || second.Base.Row != first {
		t.Fatalf("the reinstall: %+v", second)
	}
	if old := g.rowByID(first); old.State != trust.LedgerSuperseded || !old.Pending() {
		t.Fatalf("the replaced row: %+v", old)
	}
	if row, _ := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount); row != second.ID {
		t.Fatalf("the host row names %s", row)
	}
	waitUntil(t, "keep-alives again", 5*time.Second, func() bool { return g.count("ping") > pings })
	// A pasted session replaced by the same cookie: released, never cleaned.
	pasted := g.login(testconnector.FlowCookies, map[string]string{"cookie": "carol:secret"})
	again := g.login(testconnector.FlowCookies, map[string]string{"cookie": "carol:secret"})
	if r := g.row(pasted); r.State != trust.LedgerReleased || r.Pending() || r.Origin != trust.OriginPasted {
		t.Fatalf("the pasted row replaced: %+v", r)
	}
	if r := g.row(again); r.State != trust.LedgerInstalled {
		t.Fatalf("the second pasted install: %+v", r)
	}
	// Disconnected: the row cleaned, the pointer cleared, the host row gone.
	logout := g.trust.newCommand(g.alice, command.KindDisconnect)
	logout.Account = g.account
	g.mustCommand(g.trust.signed(t, g.alice, logout, signedOpts{}))
	waitUntil(t, "the row cleaned", 10*time.Second, func() bool { return g.rowByID(second.ID).State == trust.LedgerCleaned })
	if ptr, _, _ := g.trust.ledger.AccountPointer(ctx, ledgerNet, string(aliceLogin)); ptr.Row != "" {
		t.Fatalf("the pointer after a disconnect: %+v", ptr)
	}
	// The host row goes once the row's settling has landed.
	waitUntil(t, "the host row gone after a disconnect", 5*time.Second, func() bool {
		_, err := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount)
		return errors.Is(err, store.ErrNotFound)
	})
}

// A host database restored from before a reinstall: the restored account (its row superseded) is
// deleted locally with no remote logout, the newer row, installed with no host account, goes
// unknown, and the superseded row stays pending: nothing is stranded.
func TestARestoreFromBeforeAReinstall(t *testing.T) {
	shortLedger(t, time.Hour)
	g := startGated(t)
	ctx := context.Background()
	first, _ := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount)
	backup := g.snapshot()
	second := g.row(g.login(testconnector.FlowUsername, map[string]string{"username": string(aliceLogin)}))
	g.restart(backup)
	waitUntil(t, "the reconciler", 10*time.Second, func() bool { return g.rowByID(second.ID).State == trust.LedgerUnknown })
	if g.hasAccount(string(aliceLogin)) {
		t.Fatal("the restored account wasn't deleted locally")
	}
	if g.net.Calls()["logoutRemote"] != 0 {
		t.Fatal("a stale account was logged out at the provider")
	}
	if old := g.rowByID(first); old.State != trust.LedgerSuperseded || !old.Pending() {
		t.Fatalf("the superseded row after the restore: %+v", old)
	}
	if r := g.rowByID(second.ID); !r.Pending() {
		t.Fatalf("the newer row after the restore: %+v", r)
	}
	if ptr, _, _ := g.trust.ledger.AccountPointer(ctx, ledgerNet, string(aliceLogin)); ptr.Row != "" {
		t.Fatalf("the pointer after the restore: %+v", ptr)
	}
	hellos := g.accountHellos(string(aliceLogin))
	time.Sleep(500 * time.Millisecond)
	if g.accountHellos(string(aliceLogin)) != hellos {
		t.Fatal("the restored account connected")
	}
	// The person connects again: a new install, from no base. (The restored journal is behind
	// what the gateway acknowledged, so this reads the ledger and the provider, not the events;
	// the fixture's step ID is fixed.)
	connect := g.trust.newCommand(g.alice, command.KindConnect)
	connect.Network = ledgerNet
	g.mustCommand(g.trust.signed(t, g.alice, connect, signedOpts{}))
	waitUntil(t, "the new login's row", 10*time.Second, func() bool {
		_, err := g.trust.ledger.LoginRow(ctx, ledgerNet, connect.CommandID)
		return err == nil
	})
	g.submit(connect.CommandID, "testnet.username", map[string]string{"username": string(aliceLogin)}, nil)
	waitUntil(t, "connected again", 10*time.Second, func() bool { return g.row(connect.CommandID).State == trust.LedgerInstalled })
	if third := g.row(connect.CommandID); third.Base.Row != "" {
		t.Fatalf("connecting again: %+v", third)
	}
	waitUntil(t, "the account connected", 10*time.Second, func() bool { return g.accountHellos(string(aliceLogin)) > hellos })
}

// Adoption is effect-specific: a later login of the account registers the same key, and its
// install adopts only that entry of the earlier, poisoned row; the secret it lost keeps its
// warning.
func TestAdoptionOfAnEarlierLoginsKey(t *testing.T) {
	shortLedger(t, time.Hour)
	g := startGated(t)
	g.prov.Set("withhold-login-secret", true)
	session, step := g.beginLogin(testconnector.FlowKeys)
	g.submit(session, step, map[string]string{"username": "dora"}, func(_, c map[string]any) { c["exp"] = c["iat"].(int64) + 3 })
	g.loginEnded(session, protocol.StepError)
	g.prov.Set("withhold-login-secret", false)
	waitUntil(t, "the row settled", 5*time.Second, func() bool { return g.row(session).State == trust.LedgerUnknown })
	later := g.row(g.login(testconnector.FlowKeys, map[string]string{"username": "dora"}))
	earlier := g.row(session)
	if later.State != trust.LedgerInstalled || earlier.State != trust.LedgerUnknown {
		t.Fatalf("after the later login: %+v / %+v", later, earlier)
	}
	if earlier.Entries[0].Kind != "fixture-key" || earlier.Entries[0].State != trust.EntryReleased ||
		earlier.Entries[1].Kind != "fixture-secret" || earlier.Entries[1].State != trust.EntryPending {
		t.Fatalf("adoption of the key alone: %+v", earlier.Entries)
	}
	if later.Entries[0].Identity != earlier.Entries[0].Identity {
		t.Fatal("the later login registered another key")
	}
}

// A login's step and its install, each held before its check until past its own grant's exp, are
// refused there as expired (the login effect's lease has the deadline, never the step's own
// context, so the check still runs and says why), and nothing reaches the provider.
func TestALoginHeldPastItsDeadlineIsRefusedAsExpired(t *testing.T) {
	shortLedger(t, time.Hour)
	g := startGated(t)
	short := func(_, c map[string]any) { c["exp"] = c["iat"].(int64) + 2 }
	for _, c := range []struct{ point, written string }{
		{"before-check-login-step", "notWritten:login-step:expired"},
		{"before-check-install", "notWritten:install:expired"},
	} {
		stalls := g.net.Stalls()
		stalls.Hold(c.point)
		session, step := g.beginLogin(testconnector.FlowUsername)
		before := g.net.Calls()[c.written]
		g.submit(session, step, map[string]string{"username": "late-" + c.point}, short)
		waitUntil(t, "the stall", 10*time.Second, func() bool { return stalls.Reached(c.point) > 0 })
		time.Sleep(3500 * time.Millisecond)
		stalls.Release(c.point)
		g.loginEnded(session, protocol.StepError)
		waitUntil(t, "the refusal "+c.written, 5*time.Second, func() bool { return g.net.Calls()[c.written] > before })
		if g.hasAccount("late-" + c.point) {
			t.Fatalf("%s: an account installed past its deadline", c.point)
		}
	}
}

// providerSession is the session the fake provider made for a login session.
func (g *gatedHarness) providerSession(session string) string {
	for _, r := range g.prov.Records() {
		if r.Type == "session" && r.Session == session {
			return r.Ref
		}
	}
	return ""
}

// removedAt says the fake provider removed a session.
func (g *gatedHarness) removedAt(sid string) bool {
	for _, r := range g.prov.Records() {
		if r.Type == "session-removed" && r.Ref == sid {
			return true
		}
	}
	return false
}

func sessionDigest(t *testing.T, sid string) string {
	t.Helper()
	d, err := fingerprint.Token(ledgerNet, fingerprint.KindFixtureSession, sid)
	if err != nil {
		t.Fatal(err)
	}
	return string(d)
}

// holdAnInstallRetrying installs loginID with its step 3 failing (the trust service stopped), so
// the install retries in the background, holding the account's locks and no lease, held at
// ledger-retry-finish. It returns the install's login session.
func (g *gatedHarness) holdAnInstallRetrying(loginID string) string {
	g.t.Helper()
	stalls := g.net.Stalls()
	stalls.Hold("ledger-before-finish")
	stalls.Hold("ledger-retry-finish")
	session, step := g.beginLogin(testconnector.FlowUsername)
	g.submit(session, step, map[string]string{"username": loginID}, nil)
	waitUntil(g.t, "the first install at step 3", 10*time.Second, func() bool { return stalls.Reached("ledger-before-finish") > 0 })
	g.trust.down.Store(true)
	stalls.Release("ledger-before-finish")
	waitUntil(g.t, "the first install retrying", 10*time.Second, func() bool { return stalls.Reached("ledger-retry-finish") > 0 })
	g.trust.down.Store(false)
	g.loginEnded(session, protocol.StepComplete)
	return session
}

// An install that waits for its account's lock holds no lease while it waits (review repair,
// P1): its grant's deadline ends the wait, and a fence lands at once and normally; when the
// install holding the lock lets it go, the waiting one writes nothing (no step 1, no host
// transaction).
func TestAnInstallWaitingForItsAccountsLockHoldsNoLease(t *testing.T) {
	for _, ending := range []string{"expired", "fenced"} {
		t.Run(ending, func(t *testing.T) {
			shortLedger(t, 200*time.Millisecond)
			g := startGated(t)
			g.t = t
			loginID := "contended-" + ending
			first := g.holdAnInstallRetrying(loginID)
			var mod func(h, c map[string]any)
			if ending == "expired" {
				mod = func(_, c map[string]any) { c["exp"] = c["iat"].(int64) + 3 }
			}
			second, step := g.beginLogin(testconnector.FlowUsername)
			g.submit(second, step, map[string]string{"username": loginID}, mod)
			waitUntil(t, "the second login at its install", 10*time.Second, func() bool { return g.row(second).State == trust.LedgerCrossed })
			time.Sleep(500 * time.Millisecond)
			if ending == "fenced" {
				g.trust.fenced.Store(true)
				waitUntil(t, "the fence", 5*time.Second, func() bool { s, _ := effect.Process().Fence.State(effect.HostScope); return s == effect.Fenced })
				time.Sleep(effect.AckLimit + time.Second)
				if _, stuck := effect.Process().Fence.State(effect.HostScope); stuck {
					t.Fatal("a fence over an install waiting for its account's lock left the scope stuck")
				}
			} else {
				time.Sleep(4 * time.Second)
			}
			g.net.Stalls().Release("ledger-retry-finish")
			waitUntil(t, "the first install's step 3", 10*time.Second, func() bool { return g.row(first).State == trust.LedgerInstalled })
			g.loginEnded(second, protocol.StepError)
			time.Sleep(500 * time.Millisecond)
			if r := g.row(second); r.LoginID != "" || r.State == trust.LedgerInstalling || r.State == trust.LedgerInstalled {
				t.Fatalf("the waiting install began after the lock: %+v", r)
			}
			if row, _ := g.host.Store.LedgerRow(context.Background(), ledgerNet, loginID, store.LedgerKindAccount); row != g.row(first).ID {
				t.Fatalf("the host row names %s, not the first install's row", row)
			}
			if ending == "fenced" {
				g.trust.fenced.Store(false)
			}
		})
	}
}

// A disconnect settles the row whose session it logged out by the provider's own word (review
// repair, P1): cleaned only when the provider removed the session; when it refused, or its answer
// never came, the row is unknown and pending (the session may still be live), the pointer and
// the host row cleared either way.
func TestADisconnectSettlesByTheProvidersWord(t *testing.T) {
	cases := []struct {
		name, sw string
		want     string
		removed  bool
	}{
		{"removed", "", trust.LedgerCleaned, true},
		{"refused", "fail-logout", trust.LedgerUnknown, false},
		{"withheld", "withhold-logout", trust.LedgerUnknown, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			shortLedger(t, time.Hour)
			wait := testconnector.LogoutWait
			testconnector.LogoutWait = time.Second
			t.Cleanup(func() { testconnector.LogoutWait = wait })
			g := startGated(t)
			g.t = t
			ctx := context.Background()
			rowID, _ := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount)
			row := g.rowByID(rowID)
			var sid string
			for _, r := range g.prov.Records() {
				if r.Type == "session" && sessionDigest(t, r.Ref) == row.Fingerprint {
					sid = r.Ref
				}
			}
			if sid == "" {
				t.Fatal("no provider session for the account's row")
			}
			if c.sw != "" {
				g.prov.Set(c.sw, true)
			}
			logout := g.trust.newCommand(g.alice, command.KindDisconnect)
			logout.Account = g.account
			g.mustCommand(g.trust.signed(t, g.alice, logout, signedOpts{}))
			waitUntil(t, "the row settled", 10*time.Second, func() bool {
				st := g.rowByID(rowID).State
				return st != trust.LedgerInstalled && st != trust.LedgerDisconnecting
			})
			if c.sw != "" {
				g.prov.Set(c.sw, false)
			}
			r := g.rowByID(rowID)
			if r.State != c.want || (c.want == trust.LedgerUnknown) != r.Pending() {
				t.Fatalf("after the disconnect: %+v", r)
			}
			if g.removedAt(sid) != c.removed {
				t.Fatalf("the provider removed the session: %v, want %v", g.removedAt(sid), c.removed)
			}
			if ptr, _, _ := g.trust.ledger.AccountPointer(ctx, ledgerNet, string(aliceLogin)); ptr.Row != "" {
				t.Fatalf("the pointer: %+v", ptr)
			}
			waitUntil(t, "the host row gone", 5*time.Second, func() bool {
				_, err := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount)
				return errors.Is(err, store.ErrNotFound)
			})
		})
	}
}

// A disconnect racing a reinstall of the account (review repair, P1): it waits for the
// reinstall's lock, then logs out and settles the row it captured, the reinstall's own; the
// session it removed at the provider is exactly that row's, and the replaced row stays
// superseded and pending (its session never logged out).
func TestADisconnectRacingAReinstall(t *testing.T) {
	shortLedger(t, time.Hour)
	g := startGated(t)
	ctx := context.Background()
	first, _ := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount)
	stalls := g.net.Stalls()
	stalls.Hold("ledger-before-finish")
	session, step := g.beginLogin(testconnector.FlowUsername)
	g.submit(session, step, map[string]string{"username": string(aliceLogin)}, nil)
	waitUntil(t, "the reinstall at step 3", 10*time.Second, func() bool { return stalls.Reached("ledger-before-finish") > 0 })
	logout := g.trust.newCommand(g.alice, command.KindDisconnect)
	logout.Account = g.account
	g.mustCommand(g.trust.signed(t, g.alice, logout, signedOpts{}))
	time.Sleep(time.Second)
	if g.net.Calls()["logoutRemote"] != 0 {
		t.Fatal("the disconnect logged out while a reinstall of the account held its lock")
	}
	stalls.Release("ledger-before-finish")
	second := g.row(session)
	waitUntil(t, "the disconnect settled", 15*time.Second, func() bool {
		r := g.rowByID(second.ID)
		return r.State == trust.LedgerCleaned || r.State == trust.LedgerUnknown
	})
	r2, r1 := g.rowByID(second.ID), g.rowByID(first)
	if r2.State != trust.LedgerCleaned || !g.removedAt(g.providerSession(session)) || sessionDigest(t, g.providerSession(session)) != r2.Fingerprint {
		t.Fatalf("the disconnect settled %+v, removing %v", r2, g.removedAt(g.providerSession(session)))
	}
	if r1.State != trust.LedgerSuperseded || !r1.Pending() {
		t.Fatalf("the replaced row: %+v", r1)
	}
	for _, rec := range g.prov.Records() {
		if rec.Type == "session-removed" && sessionDigest(t, rec.Ref) == r1.Fingerprint {
			t.Fatal("the replaced row's session was logged out")
		}
	}
}

// An install's lease ending inside step 2 (its grant's deadline, or a fence's revocation), after
// the host row is written and before user_login, rolls the whole transaction back: neither row
// commits, the ledger row settles as an install that never committed, and step 3 never runs
// (recheck repair, P1).
func TestStep2RollsBackWhenItsLeaseEnds(t *testing.T) {
	for _, ending := range []string{"expired", "fenced"} {
		t.Run(ending, func(t *testing.T) {
			shortLedger(t, time.Hour)
			g := startGated(t)
			g.t = t
			ctx := context.Background()
			loginID := "step2-" + ending
			stalls := g.net.Stalls()
			stalls.Hold("ledger-after-host-row")
			var mod func(h, c map[string]any)
			if ending == "expired" {
				mod = func(_, c map[string]any) { c["exp"] = c["iat"].(int64) + 3 }
			}
			session, step := g.beginLogin(testconnector.FlowUsername)
			g.submit(session, step, map[string]string{"username": loginID}, mod)
			waitUntil(t, "step 2 held after the host row", 10*time.Second, func() bool { return stalls.Reached("ledger-after-host-row") > 0 })
			if ending == "expired" {
				time.Sleep(3500 * time.Millisecond)
			} else {
				g.trust.fenced.Store(true)
				time.Sleep(effect.DrainLimit + 700*time.Millisecond) // drained, then revoked
			}
			stalls.Release("ledger-after-host-row")
			g.loginEnded(session, protocol.StepError)
			waitUntil(t, "the row settled", 5*time.Second, func() bool { return g.row(session).State != trust.LedgerInstalling })
			if r := g.row(session); r.State != trust.LedgerUnknown {
				t.Fatalf("the install's row: %+v", r)
			}
			if _, err := g.host.Store.LedgerRow(ctx, ledgerNet, loginID, store.LedgerKindAccount); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("the host row committed: %v", err)
			}
			if ul, _ := g.host.Bridge.DB.UserLogin.GetByID(ctx, networkid.UserLoginID(loginID)); ul != nil {
				t.Fatal("user_login committed")
			}
			if ptr, _, _ := g.trust.ledger.AccountPointer(ctx, ledgerNet, loginID); ptr.Row != "" {
				t.Fatalf("the pointer: %+v", ptr)
			}
			if ending == "fenced" {
				waitUntil(t, "the fence", 5*time.Second, func() bool { s, _ := effect.Process().Fence.State(effect.HostScope); return s == effect.Fenced })
				if _, stuck := effect.Process().Fence.State(effect.HostScope); stuck {
					t.Fatal("the fence left the scope stuck")
				}
				g.trust.fenced.Store(false)
			}
		})
	}
}

// A disconnect whose settling runs out of its quick retries (the trust service lost just after
// the provider refused the logout) is settled without a restart once the trust service is back:
// the reconciler runs for as long as the host does (recheck repair, P1).
func TestADisconnectsSettlingIsFinishedWithoutARestart(t *testing.T) {
	shortLedger(t, 300*time.Millisecond)
	g := startGated(t)
	ctx := context.Background()
	rowID, _ := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount)
	stalls := g.net.Stalls()
	stalls.Hold("ledger-before-disconnect-settle")
	g.prov.Set("fail-logout", true)
	logout := g.trust.newCommand(g.alice, command.KindDisconnect)
	logout.Account = g.account
	g.mustCommand(g.trust.signed(t, g.alice, logout, signedOpts{}))
	waitUntil(t, "the refused logout", 10*time.Second, func() bool { return stalls.Reached("ledger-before-disconnect-settle") > 0 })
	g.prov.Set("fail-logout", false)
	g.trust.down.Store(true)
	stalls.Release("ledger-before-disconnect-settle")
	time.Sleep(3 * time.Second) // the settling's quick retries run out
	if r := g.rowByID(rowID); r.State != trust.LedgerInstalled && r.State != "disconnecting" {
		t.Fatalf("settled while the trust service was down: %+v", r)
	}
	hellos := g.accountHellos(string(aliceLogin))
	g.trust.down.Store(false)
	waitUntil(t, "settled without a restart", 10*time.Second, func() bool { return g.rowByID(rowID).State == trust.LedgerUnknown })
	if r := g.rowByID(rowID); !r.Pending() {
		t.Fatalf("the refused disconnect's row: %+v", r)
	}
	waitUntil(t, "the host row gone", 5*time.Second, func() bool {
		_, err := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount)
		return errors.Is(err, store.ErrNotFound)
	})
	if ptr, _, _ := g.trust.ledger.AccountPointer(ctx, ledgerNet, string(aliceLogin)); ptr.Row != "" {
		t.Fatalf("the pointer: %+v", ptr)
	}
	time.Sleep(time.Second)
	if g.accountHellos(string(aliceLogin)) != hellos {
		t.Fatal("the disconnected account connected again")
	}
}

// A disconnect records its intent before the provider is contacted, and a crash anywhere after
// that never leaves the account installed or reconnects it: after the restart the reconciler
// deletes the local account and settles the row unknown, pending (recheck repair, P1).
func TestADisconnectCrashedPartWayNeverReconnects(t *testing.T) {
	cases := []struct {
		point, sw string
		// request: the logout reached the provider; removed: the provider removed the session.
		request, removed bool
	}{
		{"ledger-before-logout", "", false, false},
		{"ledger-after-logout", "", true, true},
		{"ledger-after-logout", "fail-logout", true, false},
		{"ledger-before-disconnect-settle", "", true, true},
	}
	for _, c := range cases {
		t.Run(c.point+"/"+map[bool]string{true: "removed", false: "kept"}[c.removed], func(t *testing.T) {
			shortLedger(t, time.Hour)
			g := startGated(t)
			g.t = t
			ctx := context.Background()
			rowID, _ := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount)
			row := g.rowByID(rowID)
			var sid string
			for _, r := range g.prov.Records() {
				if r.Type == "session" && sessionDigest(t, r.Ref) == row.Fingerprint {
					sid = r.Ref
				}
			}
			stalls := g.net.Stalls()
			stalls.Hold(c.point)
			if c.sw != "" {
				g.prov.Set(c.sw, true)
			}
			logout := g.trust.newCommand(g.alice, command.KindDisconnect)
			logout.Account = g.account
			g.mustCommand(g.trust.signed(t, g.alice, logout, signedOpts{}))
			waitUntil(t, "the disconnect held", 10*time.Second, func() bool { return stalls.Reached(c.point) > 0 })
			if r := g.rowByID(rowID); r.State != trust.LedgerDisconnecting {
				t.Fatalf("the intent before the crash: %+v", r)
			}
			if c.sw != "" {
				g.prov.Set(c.sw, false)
			}
			logouts := 0
			for _, r := range g.prov.Records() {
				if r.Type == "logout" && r.Ref == sid {
					logouts++
				}
			}
			if (logouts > 0) != c.request {
				t.Fatalf("the provider got %d logouts", logouts)
			}
			hellos := g.accountHellos(string(aliceLogin))
			g.abandon()
			waitUntil(t, "the reconciler", 10*time.Second, func() bool { return g.rowByID(rowID).State == trust.LedgerUnknown })
			if r := g.rowByID(rowID); !r.Pending() {
				t.Fatalf("after the restart: %+v", r)
			}
			if g.hasAccount(string(aliceLogin)) {
				t.Fatal("the account is still on the host")
			}
			if ptr, _, _ := g.trust.ledger.AccountPointer(ctx, ledgerNet, string(aliceLogin)); ptr.Row != "" {
				t.Fatalf("the pointer: %+v", ptr)
			}
			if g.removedAt(sid) != c.removed {
				t.Fatalf("removed at the provider: %v", g.removedAt(sid))
			}
			time.Sleep(time.Second)
			if g.accountHellos(string(aliceLogin)) != hellos {
				t.Fatal("the disconnected account reconnected")
			}
		})
	}
}

// A disconnect racing another person's install of the same account, which replaces it (bridgev2's
// DeleteOnConflict) while the disconnect waits for the account's lock, leaves the replacement
// untouched: its session isn't logged out, its account and row stay installed; the former owner's
// row is superseded and pending (recheck repair, P1).
func TestADisconnectRacingAnotherPersonsReplacement(t *testing.T) {
	shortLedger(t, time.Hour)
	g := startGated(t)
	ctx := context.Background()
	g.net.ReplaceOtherOwners.Store(true)
	first, _ := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount)
	bob := g.trust.bind(t, "bob")
	stalls := g.net.Stalls()
	stalls.Hold("ledger-after-begin")
	connect := g.trust.newCommand(bob, command.KindConnect)
	connect.Network = ledgerNet
	g.mustCommand(g.trust.signed(t, bob, connect, signedOpts{}))
	session := connect.CommandID
	waitUntil(t, "bob's login at its input", 10*time.Second, func() bool {
		_, err := g.trust.ledger.LoginRow(ctx, ledgerNet, session)
		return err == nil
	})
	input := g.trust.newCommand(bob, command.KindLoginInput)
	input.Network, input.Session, input.Step = ledgerNet, session, "testnet.username"
	env := g.sealForBridge("bob", session+"/testnet.username", protocol.LoginSubmitPlaintext{Input: map[string]string{"username": string(aliceLogin)}})
	input.Payload = sealedHash(env)
	g.mustCommand(g.trust.signed(t, bob, input, signedOpts{sealed: env}))
	waitUntil(t, "bob's install held after step 1", 10*time.Second, func() bool { return stalls.Reached("ledger-after-begin") > 0 })
	// Alice's disconnect of the account, admitted while it is still hers, waits for the lock.
	logout := g.trust.newCommand(g.alice, command.KindDisconnect)
	logout.Account = g.account
	g.mustCommand(g.trust.signed(t, g.alice, logout, signedOpts{}))
	time.Sleep(time.Second)
	stalls.Release("ledger-after-begin")
	waitUntil(t, "bob's install", 10*time.Second, func() bool { return g.row(session).State == trust.LedgerInstalled })
	waitUntil(t, "alice's disconnect giving up on the replaced account", 10*time.Second, func() bool {
		return ledger.Process().StaleDisconnects() > 0
	})
	bobs := g.row(session)
	if bobs.State != trust.LedgerInstalled || bobs.Sub != bob.sub {
		t.Fatalf("bob's row after the race: %+v", bobs)
	}
	if row, _ := g.host.Store.LedgerRow(ctx, ledgerNet, string(aliceLogin), store.LedgerKindAccount); row != bobs.ID {
		t.Fatalf("the host row names %s", row)
	}
	if ptr, _, _ := g.trust.ledger.AccountPointer(ctx, ledgerNet, string(aliceLogin)); ptr.Row != bobs.ID {
		t.Fatalf("the pointer: %+v", ptr)
	}
	ul, _ := g.host.Bridge.DB.UserLogin.GetByID(ctx, aliceLogin)
	if ul == nil || ul.UserMXID != ids.UserMXID("bob") {
		t.Fatalf("the account after the race: %+v", ul)
	}
	sid := g.providerSession(session)
	for _, r := range g.prov.Records() {
		if r.Type == "logout" && r.Ref == sid {
			t.Fatal("the stale disconnect logged out the replacement's session")
		}
	}
	if old := g.rowByID(first); old.State != trust.LedgerSuperseded || !old.Pending() {
		t.Fatalf("alice's row: %+v", old)
	}
}

// An install's lease ends once its steps 1 and 2 are over, before step 3 or an abort settles on
// the trust service: a fence while that settling retries against a trust service that doesn't
// answer lands and acknowledges, never stuck; and once the service answers again the settling
// finishes (recheck #2 repair, P2). Step 1's request that lands and whose answer is lost, cut off
// by the fence, leaves a row installing that the reconciler settles as an install that never
// committed: no host account, no pointer, never installed.
func TestAFenceDuringAnInstallsSettlingIsNeverStuck(t *testing.T) {
	for _, settling := range []string{"finish", "abort", "step 1"} {
		t.Run(settling, func(t *testing.T) {
			// The settling's slow retries (and the reconciler) every 500 ms, so each case ends
			// with its work done, well inside the test.
			shortLedger(t, 500*time.Millisecond)
			g := startGated(t)
			g.t = t
			ctx := context.Background()
			loginID := "settling-" + strings.ReplaceAll(settling, " ", "")
			stalls := g.net.Stalls()
			point := "ledger-before-finish"
			var mod func(h, c map[string]any)
			switch settling {
			case "step 1":
				point = "ledger-before-begin"
			case "abort":
				// Step 2 held past the grant's deadline rolls back, and the install aborts.
				point = "ledger-after-host-row"
				mod = func(_, c map[string]any) { c["exp"] = c["iat"].(int64) + 3 }
			}
			stalls.Hold(point)
			session, step := g.beginLogin(testconnector.FlowUsername)
			g.submit(session, step, map[string]string{"username": loginID}, mod)
			waitUntil(t, "the install held", 10*time.Second, func() bool { return stalls.Reached(point) > 0 })
			if settling == "abort" {
				time.Sleep(3500 * time.Millisecond)
			}
			if settling == "step 1" {
				route := "install-begin"
				g.trust.loseAnswer.Store(&route)
			} else {
				g.trust.slowLedger.Store(true)
			}
			stalls.Release(point)
			if settling == "step 1" {
				// Step 1 landed; its answer is withheld.
				waitUntil(t, "step 1 landed", 10*time.Second, func() bool { return g.row(session).State == trust.LedgerInstalling })
			} else {
				time.Sleep(500 * time.Millisecond) // the settling is retrying
			}
			g.trust.fenced.Store(true)
			waitUntil(t, "the fence", 5*time.Second, func() bool { s, _ := effect.Process().Fence.State(effect.HostScope); return s == effect.Fenced })
			time.Sleep(effect.AckLimit + time.Second)
			if _, stuck := effect.Process().Fence.State(effect.HostScope); stuck {
				t.Fatal("a fence during an install's settling left the scope stuck")
			}
			g.trust.slowLedger.Store(false)
			g.trust.loseAnswer.Store(nil)
			g.trust.fenced.Store(false)
			switch settling {
			case "finish":
				waitUntil(t, "step 3 landed", 30*time.Second, func() bool { return g.row(session).State == trust.LedgerInstalled })
				g.loginEnded(session, protocol.StepComplete)
			default:
				waitUntil(t, "the install settled as one that never committed", 30*time.Second, func() bool {
					st := g.row(session).State
					return st == trust.LedgerUnknown || st == trust.LedgerFailed
				})
				g.loginEnded(session, protocol.StepError)
				if g.hasAccount(loginID) {
					t.Fatal("an install that never committed left a host account")
				}
				if ptr, _, _ := g.trust.ledger.AccountPointer(ctx, ledgerNet, loginID); ptr.Row != "" {
					t.Fatalf("the pointer: %+v", ptr)
				}
				rows, _ := g.trust.ledger.LedgerRowsFor(ctx, ledgerNet, loginID)
				for _, r := range rows {
					if r.State == trust.LedgerInstalled || r.State == trust.LedgerInstalling {
						t.Fatalf("a row of the account %s: %+v", r.State, r)
					}
				}
			}
			// The settling's background retries are done before the host stops and the subtest's
			// cleanup restores the timings and closes the trust store.
			done := make(chan struct{})
			go func() { ledger.Process().Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("the ledger's background work didn't finish")
			}
			g.host.Stop()
		})
	}
}
