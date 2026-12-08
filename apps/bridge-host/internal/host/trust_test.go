package host

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/command"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/protocol"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/seal"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

const coreIss = "https://home.example.test"

// corePerson is a person bound with the trust service: their identity key (IK, what the host
// seals to), their signing key (SK, what signs commands), and their binding's epochs.
type corePerson struct {
	userID, sub string
	ik          seal.KeyPair
	sk          ed25519.PrivateKey
	pin, kv     int64
}

func (p *corePerson) skPublic() string { return command.Encode64(p.sk.Public().(ed25519.PublicKey)) }

// fakeTrust is the trust service's host listener (internal/trust), and the deployment's trust
// files (trust.json, as prepare writes them) with Core's bridge key that signs grants.
type fakeTrust struct {
	srv   *httptest.Server
	dir   string
	down  atomic.Bool
	lock  sync.Mutex
	bound map[string]*corePerson
	reads atomic.Int64
	core  *ecdsa.PrivateKey
	kid   string
	// rep and bridgeEpoch are what the files say; served* what the listener says, normally the same.
	rep, bridgeEpoch             int64
	servedRep, servedBridgeEpoch int64
	// fenced is the trust service's fence for every network (3c).
	fenced atomic.Bool
	// ledger is the provider-state ledger (3c-2): a real trust store, served by the trust
	// service's own routes.
	ledger *trust.Store
	svc    *trust.Service
	// slowLedger makes every ledger write hang past the client's timeout.
	slowLedger atomic.Bool
	// loseAnswer names a ledger route whose writes land and whose answers are withheld.
	loseAnswer atomic.Pointer[string]
}

func newFakeTrust(t *testing.T) *fakeTrust {
	core, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeTrust{bound: make(map[string]*corePerson), dir: t.TempDir(), core: core, kid: "core-bridge-key-1",
		rep: 1, bridgeEpoch: 1, servedRep: 1, servedBridgeEpoch: 1}
	f.writeFiles(t)
	ledgerDir := t.TempDir()
	if err = trust.Init(ledgerDir, trust.Marker{ID: "0123456789abcdef0123456789abcdef", Generation: 1}, zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	if f.ledger, err = trust.Open(ledgerDir, zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.ledger.Close() })
	f.svc = &trust.Service{Store: f.ledger, Log: zerolog.Nop(), Person: func(r *http.Request, userID string) (string, string, error) {
		f.lock.Lock()
		defer f.lock.Unlock()
		p, ok := f.bound[userID]
		if !ok {
			return "", "", trust.ErrUnbound
		}
		return coreIss, p.sub, nil
	}}
	mux := http.NewServeMux()
	ledgerMux := http.NewServeMux()
	f.svc.LedgerRoutes(ledgerMux)
	mux.HandleFunc("/v1/ledger/", func(w http.ResponseWriter, r *http.Request) {
		if f.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if lost := f.loseAnswer.Load(); lost != nil && r.URL.Path == "/v1/ledger/"+*lost {
			// The write lands, and its answer never comes (the client gives up).
			ledgerMux.ServeHTTP(httptest.NewRecorder(), r)
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if f.slowLedger.Load() && r.Method == http.MethodPost {
			// A ledger write that never answers in time (the client gives up at its timeout).
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		ledgerMux.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /v1/bindings/{userId}", func(w http.ResponseWriter, r *http.Request) {
		f.reads.Add(1)
		if f.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		f.lock.Lock()
		p, ok := f.bound[r.PathValue("userId")]
		var b trustproto.HostBinding
		if ok {
			b = trustproto.HostBinding{Iss: coreIss, Sub: p.sub, UserID: p.userID, IK: p.ik.Public.String(), SK: p.skPublic(),
				KV: p.kv, PinEpoch: p.pin, Rep: f.servedRep, BridgeEpoch: f.servedBridgeEpoch,
				Fenced: r.URL.Query().Get("network") != "" && f.fenced.Load()}
		}
		f.lock.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if login := r.URL.Query().Get("login"); login != "" {
			acct, err := f.ledger.AccountState(r.Context(), r.URL.Query().Get("network"), login)
			if err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			b.Account = &acct
		}
		_ = json.NewEncoder(w).Encode(b)
	})
	mux.HandleFunc("GET /v1/fence", func(w http.ResponseWriter, r *http.Request) {
		if f.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"network": r.URL.Query().Get("network"), "fenced": f.fenced.Load()})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// writeFiles writes trust.json as prepare does: the issuer, Core's bridge JWKS, rep, the bridge epoch.
func (f *fakeTrust) writeFiles(t *testing.T) {
	t.Helper()
	pad := func(n []byte) []byte { return append(make([]byte, 32-len(n)), n...) }
	jwk := map[string]string{"kty": "EC", "crv": "P-256", "x": b64(pad(f.core.X.Bytes())), "y": b64(pad(f.core.Y.Bytes())),
		"kid": f.kid, "alg": "ES256", "use": "sig"}
	data, _ := json.Marshal(map[string]any{"format": 1, "iss": coreIss, "keys": []any{jwk}, "rep": f.rep, "bridgeEpoch": f.bridgeEpoch})
	if err := os.WriteFile(filepath.Join(f.dir, "trust.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// bind binds a new person, and returns them.
func (f *fakeTrust) bind(t *testing.T, userID string) *corePerson {
	t.Helper()
	kp, err := seal.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	_, sk, _ := ed25519.GenerateKey(rand.Reader)
	p := &corePerson{userID: userID, sub: "person-" + userID, ik: kp, sk: sk, pin: 1, kv: 1}
	f.lock.Lock()
	f.bound[userID] = p
	f.lock.Unlock()
	return p
}

// grant is a Core bridge grant for p, op and ctx, signed with Core's bridge key; change edits
// its header and claims before signing (a forged one, as a hostile Core could make). It returns
// the grant and its jti.
func (f *fakeTrust) grant(p *corePerson, op, ctx string, change func(h, c map[string]any)) (string, string) {
	now := time.Now().Unix()
	ttl := int64(60)
	if op == command.OpAmbient {
		ttl = 120
	}
	h := map[string]any{"alg": "ES256", "typ": "trioditis-messages-bridge+jwt", "kid": f.kid}
	c := map[string]any{"iss": coreIss, "aud": "trioditis:messages:bridge", "sub": p.sub, "sid": strings.Repeat("s", 22),
		"gen": 0, "rep": f.rep, "op": op, "ctx": ctx, "iat": now, "exp": now + ttl, "jti": b64(randomBytes(16))}
	if change != nil {
		change(h, c)
	}
	hj, _ := json.Marshal(h)
	cj, _ := json.Marshal(c)
	input := b64(hj) + "." + b64(cj)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, f.core, digest[:])
	if err != nil {
		panic(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	jti, _ := c["jti"].(string)
	return input + "." + b64(sig), jti
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

var signedCounter atomic.Int64

// newCommand is a command of p's with the epochs now and a fresh command ID.
func (f *fakeTrust) newCommand(p *corePerson, kind string) command.Command {
	return command.Command{Kind: kind, Version: command.Version, Iss: coreIss, Rep: f.rep, BridgeEpoch: f.bridgeEpoch,
		PinEpoch: p.pin, UserID: p.userID, KV: p.kv, CommandID: fmt.Sprintf("cmd_%016d", signedCounter.Add(1))}
}

// signedOpts change what signed relays: another grant or signature, a sealed payload, the
// canonical bytes themselves, the relayed body around them.
type signedOpts struct {
	grant     string
	sig       string
	sealed    *seal.Envelope
	canonical []byte
	relayed   func(*protocol.Command)
	grantMod  func(h, c map[string]any)
	// ambient is the ambient grant a typing or read command rides.
	ambient string
}

// signed is c as a device sends it: canonical bytes, SK's signature over the digest and a Core
// grant for it, relayed as one payload in a `signed` command.
func (f *fakeTrust) signed(t *testing.T, p *corePerson, c command.Command, o signedOpts) protocol.Command {
	t.Helper()
	canonical := o.canonical
	if canonical == nil {
		var err error
		if canonical, err = command.Encode(&c); err != nil {
			t.Fatal(err)
		}
	}
	digest := command.Digest(canonical)
	sig := o.sig
	if sig == "" {
		sig = command.Sign(p.sk, digest)
	}
	grant := o.grant
	if grant == "" {
		if command.Ambient(c.Kind) {
			grant = o.ambient
		} else {
			grant, _ = f.grant(p, command.Op(c.Kind), command.Encode64(digest), o.grantMod)
		}
	}
	body := map[string]any{"v": 1, "command": command.Encode64(canonical), "sig": sig, "grant": grant}
	if o.sealed != nil {
		body["sealed"] = o.sealed
	}
	data, _ := json.Marshal(body)
	relayed := protocol.Command{CommandID: "outbox-" + c.CommandID, Type: protocol.CommandSigned, UserID: p.userID, Signed: string(data)}
	if o.relayed != nil {
		o.relayed(&relayed)
	}
	return relayed
}

// ambientGrant is p's ambient grant and its jti.
func (f *fakeTrust) ambientGrant(p *corePerson, change func(h, c map[string]any)) (string, string) {
	return f.grant(p, command.OpAmbient, command.AmbientContext(p.userID, p.skPublic(), p.kv), change)
}

func sealedHash(env *seal.Envelope) string {
	keys := make([]command.EnvelopeKey, len(env.Keys))
	for i, k := range env.Keys {
		keys[i] = command.EnvelopeKey{KID: k.KID, SK: k.SK}
	}
	return command.SealedHash(env.V, env.Nonce, env.CT, keys)
}

func withTrust(f *fakeTrust, hold *atomic.Bool) hostOption {
	return func(c *Config) {
		c.TrustURL = f.srv.URL
		c.TrustFiles = f.dir
		c.HoldCommands = hold.Load
	}
}

// coreLogin connects p's test connector account by signed commands (connect, then the login
// input) and returns the opaque login ID.
func (h *harness) coreLogin(f *fakeTrust, p *corePerson, username string) string {
	h.t.Helper()
	connect := f.newCommand(p, command.KindConnect)
	connect.Network = "testnet"
	h.mustCommand(f.signed(h.t, p, connect, signedOpts{}))
	session := connect.CommandID
	step := h.gw.waitFor(h.t, "username step", func(e *protocol.Event) bool {
		return e.Type == protocol.EventLoginStep && e.LoginSessionID == session && e.Step.Type == protocol.StepUserInput
	}).Step
	input := f.newCommand(p, command.KindLoginInput)
	input.Network, input.Session, input.Step = "testnet", session, step.StepID
	env := h.sealForBridge(p.userID, session+"/"+step.StepID, protocol.LoginSubmitPlaintext{Input: map[string]string{"username": username}})
	input.Payload = sealedHash(env)
	h.mustCommand(f.signed(h.t, p, input, signedOpts{sealed: env}))
	complete := h.gw.waitFor(h.t, "login complete", func(e *protocol.Event) bool {
		return e.Type == protocol.EventLoginStep && e.LoginSessionID == session && e.Step.Type == protocol.StepComplete
	})
	return complete.Step.LoginID
}

// Core mode (ADR 0016 of the v2 repository, phase 3 slices 3a and 3b): the host seals only to the
// key a person bound with the trust service, never one the gateway names; it takes only signed
// commands with Core grants, and checks the binding when it admits a command and again just
// before running it.
func TestCoreModeTrust(t *testing.T) {
	trust := newFakeTrust(t)
	// The gateway names a key of its own for the person: a substituted recipient key.
	gw := newFakeGateway(t, "alice")
	var hold atomic.Bool
	h := startHost(t, t.TempDir(), gw, withTrust(trust, &hold))
	defer h.host.Stop()

	// Unbound: nothing is admitted. (A command signed by keys nobody bound.)
	stranger := &corePerson{userID: "alice", sub: "person-alice", pin: 1, kv: 1}
	_, stranger.sk, _ = ed25519.GenerateKey(rand.Reader)
	connect := trust.newCommand(stranger, command.KindConnect)
	connect.Network = "testnet"
	status, body := h.command(trust.signed(t, stranger, connect, signedOpts{}))
	if status != http.StatusForbidden || !strings.Contains(body, protocol.ErrUnbound) {
		t.Fatalf("an unbound person's command: %d %s", status, body)
	}
	alice := trust.bind(t, "alice")

	// The trust service down: refused at admission.
	trust.down.Store(true)
	connect = trust.newCommand(alice, command.KindConnect)
	connect.Network = "testnet"
	status, body = h.command(trust.signed(t, alice, connect, signedOpts{}))
	if status != http.StatusServiceUnavailable || !strings.Contains(body, protocol.ErrTrustUnavailable) {
		t.Fatalf("a command while trust is down: %d %s", status, body)
	}
	trust.down.Store(false)

	// Admitted, then the service stops before the command runs: refused at the last check,
	// never handed to the connector (no login starts).
	hold.Store(true)
	held := trust.newCommand(alice, command.KindConnect)
	held.Network = "testnet"
	h.mustCommand(trust.signed(t, alice, held, signedOpts{}))
	trust.down.Store(true)
	hold.Store(false) // the worker's next pass (at most 5 s) runs it
	ended := h.gw.waitFor(t, "the held login ends", func(e *protocol.Event) bool {
		return e.Type == protocol.EventLoginStep && e.LoginSessionID == held.CommandID
	})
	if ended.Step.Type != protocol.StepError {
		t.Fatalf("the held login's step: %+v", ended.Step)
	}
	if h.net.Calls()["loginStart"] != 0 {
		t.Fatal("the login reached the connector after the last check refused it")
	}
	trust.down.Store(false)

	// A login by signed commands, then an incoming message: sealed to the bound key alone.
	if loginID := h.coreLogin(trust, alice, "alice-fixture"); loginID == "" {
		t.Fatal("no login")
	}
	bound := alice.ik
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
