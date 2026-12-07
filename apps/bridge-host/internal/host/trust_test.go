package host

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/protocol"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/seal"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// fakeTrust is the trust service's host listener (internal/trust): bindings by user ID.
type fakeTrust struct {
	srv   *httptest.Server
	down  atomic.Bool
	lock  sync.Mutex
	bound map[string]seal.KeyPair
	reads atomic.Int64
}

func newFakeTrust(t *testing.T) *fakeTrust {
	f := &fakeTrust{bound: make(map[string]seal.KeyPair)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/bindings/{userId}", func(w http.ResponseWriter, r *http.Request) {
		f.reads.Add(1)
		if f.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		f.lock.Lock()
		kp, ok := f.bound[r.PathValue("userId")]
		f.lock.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(trustproto.HostBinding{Iss: "https://home.example.test", Sub: "person",
			UserID: r.PathValue("userId"), IK: kp.Public.String(), SK: kp.Public.String(), KV: 1, PinEpoch: 1, Rep: 1, BridgeEpoch: 1})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTrust) bind(t *testing.T, userID string) seal.KeyPair {
	kp, err := seal.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	f.lock.Lock()
	f.bound[userID] = kp
	f.lock.Unlock()
	return kp
}

func withTrust(f *fakeTrust, hold *atomic.Bool) hostOption {
	return func(c *Config) {
		c.TrustURL = f.srv.URL
		c.HoldCommands = hold.Load
	}
}

// Core mode (ADR 0016 of the v2 repository, phase 3 slice 3a): the host seals only to the key
// a person bound with the trust service, never one the gateway names, and checks the binding
// when it admits a command and again just before running it.
func TestCoreModeTrust(t *testing.T) {
	trust := newFakeTrust(t)
	// The gateway names a key of its own for the person: a substituted recipient key.
	gw := newFakeGateway(t, "alice")
	var hold atomic.Bool
	h := startHost(t, t.TempDir(), gw, withTrust(trust, &hold))
	defer h.host.Stop()

	// Unbound: nothing is admitted.
	status, body := h.command(protocol.Command{CommandID: nextCommandID(), Type: protocol.CommandLoginStart, UserID: "alice",
		LoginSessionID: "s-unbound", Network: "testnet"})
	if status != http.StatusForbidden || !strings.Contains(body, protocol.ErrUnbound) {
		t.Fatalf("an unbound person's command: %d %s", status, body)
	}
	bound := trust.bind(t, "alice")

	// The trust service down: refused at admission.
	trust.down.Store(true)
	status, body = h.command(protocol.Command{CommandID: nextCommandID(), Type: protocol.CommandLoginStart, UserID: "alice",
		LoginSessionID: "s-down", Network: "testnet"})
	if status != http.StatusServiceUnavailable || !strings.Contains(body, protocol.ErrTrustUnavailable) {
		t.Fatalf("a command while trust is down: %d %s", status, body)
	}
	trust.down.Store(false)

	// Admitted, then the service stops before the command runs: refused at the last check,
	// never handed to the connector (no login starts).
	hold.Store(true)
	h.mustCommand(protocol.Command{CommandID: nextCommandID(), Type: protocol.CommandLoginStart, UserID: "alice",
		LoginSessionID: "s-held", Network: "testnet"})
	trust.down.Store(true)
	hold.Store(false) // the worker's next pass (at most 5 s) runs it
	ended := h.gw.waitFor(t, "the held login ends", func(e *protocol.Event) bool {
		return e.Type == protocol.EventLoginStep && e.LoginSessionID == "s-held"
	})
	if ended.Step.Type != protocol.StepError {
		t.Fatalf("the held login's step: %+v", ended.Step)
	}
	if n := h.gw.count(func(e *protocol.Event) bool {
		return e.Type == protocol.EventLoginStep && e.LoginSessionID == "s-held" && e.Step.Type != protocol.StepError
	}); n != 0 {
		t.Fatal("the login reached the connector after the last check refused it")
	}
	trust.down.Store(false)

	// A login, then an incoming message: sealed to the bound key alone.
	loginID := h.login("alice", "alice-fixture")
	_ = loginID
	logins := h.net.Bridge.GetAllCachedUserLogins()
	if len(logins) != 1 {
		t.Fatalf("%d logins", len(logins))
	}
	if err := h.net.Incoming(logins[0].ID, "dm-bob", "bob", "m-1", "hello", time.Now()); err != nil {
		t.Fatal(err)
	}
	evt := h.gw.waitFor(t, "the message", func(e *protocol.Event) bool { return e.Type == protocol.EventMessage })
	if len(evt.Sealed.Keys) != 1 || evt.Sealed.Keys[0].KID != bound.Public.KeyID() {
		t.Fatalf("sealed to %+v, not only the bound key", evt.Sealed.Keys)
	}
	var plain protocol.MessagePlaintext
	if err := seal.OpenJSON(evt.Sealed, bound, seal.Context{Kind: seal.KindMessage, OwnerUserID: "alice", ObjectID: evt.EventID}, &plain); err != nil || plain.Body != "hello" {
		t.Fatalf("the bound key doesn't open it: %v", err)
	}
	if err := seal.OpenJSON(evt.Sealed, gw.keys["alice"], seal.Context{Kind: seal.KindMessage, OwnerUserID: "alice", ObjectID: evt.EventID}, &plain); err == nil {
		t.Fatal("the gateway's substituted key opens it")
	}

	// The service down while a message arrives: it isn't sealed to anything (the network's
	// delivery fails, so the network keeps it), and once the service is back the redelivery is
	// journaled, sealed to the bound key.
	before := h.gw.count(func(e *protocol.Event) bool { return e.Type == protocol.EventMessage })
	trust.down.Store(true)
	if err := h.net.Incoming(logins[0].ID, "dm-bob", "bob", "m-2", "while down", time.Now()); err == nil {
		t.Fatal("a message was taken while the trust service was down")
	}
	time.Sleep(300 * time.Millisecond)
	if n := h.gw.count(func(e *protocol.Event) bool { return e.Type == protocol.EventMessage }); n != before {
		t.Fatalf("%d messages journaled while trust was down", n-before)
	}
	trust.down.Store(false)
	if err := h.net.Incoming(logins[0].ID, "dm-bob", "bob", "m-2", "while down", time.Now()); err != nil {
		t.Fatalf("the redelivery: %v", err)
	}
	again := h.gw.waitFor(t, "the redelivered message", func(e *protocol.Event) bool {
		return e.Type == protocol.EventMessage && e.EventID != evt.EventID
	})
	if len(again.Sealed.Keys) != 1 || again.Sealed.Keys[0].KID != bound.Public.KeyID() {
		t.Fatalf("the redelivery is sealed to %+v", again.Sealed.Keys)
	}
}
