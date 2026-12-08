package trust

import (
	"bytes"
	"context"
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
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

const iss = "https://home.example.test"

var b64 = base64.RawURLEncoding

type fixture struct {
	t       *testing.T
	files   string
	data    string
	core    *ecdsa.PrivateKey
	kid     string
	bsk     ed25519.PrivateKey
	svc     *Service
	server  *httptest.Server
	now     time.Time
	counter int
}

func jwk(pub *ecdsa.PublicKey, kid string, extra map[string]string) map[string]string {
	x, y := make([]byte, 32), make([]byte, 32)
	pub.X.FillBytes(x)
	pub.Y.FillBytes(y)
	k := map[string]string{"kty": "EC", "crv": "P-256", "x": b64.EncodeToString(x), "y": b64.EncodeToString(y), "kid": kid, "alg": "ES256", "use": "sig"}
	for name, v := range extra {
		k[name] = v
	}
	return k
}

func (f *fixture) writeTrust(rep int64, keys ...map[string]string) {
	data, _ := json.Marshal(map[string]any{"format": 1, "iss": iss, "keys": keys, "rep": rep, "bridgeEpoch": 1})
	if err := os.WriteFile(filepath.Join(f.files, TrustFile), data, 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) writeMarker(id string, generation int64) {
	data, _ := json.Marshal(map[string]any{"format": 1, "id": id, "generation": generation})
	if err := os.WriteFile(filepath.Join(f.files, MarkerFile), data, 0o644); err != nil {
		f.t.Fatal(err)
	}
}

const markerA = "0123456789abcdef0123456789abcdef"

func newFixture(t *testing.T, initStore bool) *fixture {
	t.Helper()
	f := &fixture{t: t, files: t.TempDir(), data: t.TempDir(), now: time.Now()}
	f.core, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	f.kid = "core-bridge-key-1"
	_, f.bsk, _ = ed25519.GenerateKey(rand.Reader)
	f.writeTrust(3, jwk(&f.core.PublicKey, f.kid, nil))
	f.writeMarker(markerA, 1)
	if initStore {
		if err := Init(f.data, Marker{ID: markerA, Generation: 1}, zerolog.Nop()); err != nil {
			t.Fatal(err)
		}
	}
	store, err := Open(f.data, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f.svc = &Service{Files: f.files, Store: store, BSK: f.bsk, Kid: trustproto.KeyID(f.bsk.Public().(ed25519.PublicKey)),
		Limits: &Limits{PerAddr: Rate{1000, 1000}, Total: Rate{1000, 1000}}, Log: zerolog.Nop(), Now: func() time.Time { return f.now }}
	f.server = httptest.NewServer(f.svc.BindRoutes())
	t.Cleanup(f.server.Close)
	return f
}

// sign makes a compact ES256 JWS with these header and claim changes (nil removes one).
func sign(key *ecdsa.PrivateKey, header, claims map[string]any) string {
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	input := b64.EncodeToString(h) + "." + b64.EncodeToString(c)
	digest := sha256.Sum256([]byte(input))
	r, s, _ := ecdsa.Sign(rand.Reader, key, digest[:])
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + b64.EncodeToString(sig)
}

func (f *fixture) grant(sub, op, ctx string, change func(h, c map[string]any)) string {
	f.counter++
	h := map[string]any{"alg": "ES256", "kid": f.kid, "typ": GrantTyp}
	c := map[string]any{"iss": iss, "aud": GrantAud, "sub": sub, "sid": "sid-000000000000000000", "gen": 0, "rep": 3,
		"op": op, "ctx": ctx, "iat": f.now.Unix(), "exp": f.now.Unix() + 60, "jti": fmt.Sprintf("jti-%016d", f.counter)}
	if change != nil {
		change(h, c)
	}
	for k, v := range h {
		if v == nil {
			delete(h, k)
		}
	}
	for k, v := range c {
		if v == nil {
			delete(c, k)
		}
	}
	return sign(f.core, h, c)
}

type person struct {
	sub  string
	keys trustproto.Keys
	sk   ed25519.PrivateKey
}

func newPerson(sub, userID string) person {
	_, sk, _ := ed25519.GenerateKey(rand.Reader)
	ik := make([]byte, 32)
	_, _ = rand.Read(ik)
	return person{sub: sub, sk: sk, keys: trustproto.Keys{UserID: userID, IK: b64.EncodeToString(ik),
		SK: b64.EncodeToString(sk.Public().(ed25519.PublicKey)), KV: 1}}
}

func nonce() string {
	n := make([]byte, 32)
	_, _ = rand.Read(n)
	return b64.EncodeToString(n)
}

func (f *fixture) post(body any) (int, map[string]any) {
	data, _ := json.Marshal(body)
	res, err := http.Post(f.server.URL+"/v1/bind", "application/json", bytes.NewReader(data))
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func (f *fixture) bindBody(p person, grant string) map[string]any {
	return map[string]any{"type": "bind", "grant": grant, "keys": p.keys, "nonce": nonce(),
		"signature": b64.EncodeToString(ed25519.Sign(p.sk, trustproto.BindMessage(iss, p.sub, p.keys)))}
}

func (f *fixture) bind(p person) (int, map[string]any) {
	return f.post(f.bindBody(p, f.grant(p.sub, "bind", trustproto.BindContext(p.keys), nil)))
}

func TestBindAndReceipt(t *testing.T) {
	f := newFixture(t, true)
	p := newPerson("person-a", "user-a")
	status, out := f.bind(p)
	if status != 200 {
		t.Fatalf("bind: %d %v", status, out)
	}
	n := nonce()
	status, out = f.post(map[string]any{"type": "receipt", "nonce": n, "grant": f.grant(p.sub, "receipt", trustproto.ReceiptContext(n), nil)})
	if status != 200 {
		t.Fatalf("receipt: %d %v", status, out)
	}
	raw, _ := json.Marshal(out["receipt"])
	var r trustproto.Receipt
	_ = json.Unmarshal(raw, &r)
	if !r.Verify(f.bsk.Public().(ed25519.PublicKey)) || r.Nonce != n || r.IK != p.keys.IK || r.Rep != 3 || r.PinEpoch != 1 || r.Kid != f.svc.Kid {
		t.Fatalf("the receipt isn't the binding's: %+v", r)
	}
	// The same keys again with a new grant: the same binding.
	if status, out = f.bind(p); status != 200 {
		t.Fatalf("binding again: %d %v", status, out)
	}
}

func TestGrantRefusals(t *testing.T) {
	f := newFixture(t, true)
	p := newPerson("person-a", "user-a")
	ctx := trustproto.BindContext(p.keys)
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	cases := map[string]string{
		"another op":        f.grant(p.sub, "receipt", ctx, nil),
		"another ctx":       f.grant(p.sub, "bind", trustproto.BindContext(newPerson("x", "y").keys), nil),
		"a step token typ":  f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { h["typ"] = "trioditis-messages-step+jwt" }),
		"no typ":            f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { h["typ"] = nil }),
		"a step audience":   f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["aud"] = "trioditis:messages:step" }),
		"a session aud":     f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["aud"] = "trioditis:messages" }),
		"an audience array": f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["aud"] = []string{GrantAud} }),
		"another iss":       f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["iss"] = "https://other.example.test" }),
		"a stale rep":       f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["rep"] = 2 }),
		"no rep":            f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["rep"] = nil }),
		"a string rep":      f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["rep"] = "3" }),
		"a string exp":      f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["exp"] = fmt.Sprint(f.now.Unix() + 60) }),
		"expired":           f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["iat"] = f.now.Unix() - 70; c["exp"] = f.now.Unix() - 10 }),
		"long-lived":        f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["exp"] = f.now.Unix() + 120 }),
		"iat ahead":         f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["iat"] = f.now.Unix() + 30; c["exp"] = f.now.Unix() + 60 }),
		"no iat":            f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["iat"] = nil }),
		"no jti":            f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["jti"] = nil }),
		"no sid":            f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["sid"] = nil }),
		"a short sid":       f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["sid"] = "sid-short" }),
		"a numeric sid":     f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["sid"] = 1234567890 }),
		"no gen":            f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["gen"] = nil }),
		"a negative gen":    f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["gen"] = -1 }),
		"a fractional gen":  f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["gen"] = 1.5 }),
		"a string gen":      f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { c["gen"] = "0" }),
		"an unknown kid":    f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { h["kid"] = "other" }),
		"alg none":          f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { h["alg"] = "none" }),
		"crit":              f.grant(p.sub, "bind", ctx, func(h, c map[string]any) { h["crit"] = []string{"x"} }),
		"another key": sign(other, map[string]any{"alg": "ES256", "kid": f.kid, "typ": GrantTyp}, map[string]any{
			"iss": iss, "aud": GrantAud, "sub": p.sub, "rep": 3, "op": "bind", "ctx": ctx,
			"iat": f.now.Unix(), "exp": f.now.Unix() + 60, "jti": "jti-forged-0000000000"}),
	}
	for name, grant := range cases {
		if status, out := f.post(f.bindBody(p, grant)); status != 401 || out["error"] != "grant" {
			t.Errorf("%s: %d %v", name, status, out)
		}
	}
	// None of them bound anyone.
	if _, err := f.svc.Store.ForUser(context.Background(), iss, "user-a"); err != ErrUnbound {
		t.Fatalf("a refused grant bound someone: %v", err)
	}
}

func TestBindRefusals(t *testing.T) {
	f := newFixture(t, true)
	p := newPerson("person-a", "user-a")
	ctx := trustproto.BindContext(p.keys)
	// SK's signature by another key.
	body := f.bindBody(p, f.grant(p.sub, "bind", ctx, nil))
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	body["signature"] = b64.EncodeToString(ed25519.Sign(other, trustproto.BindMessage(iss, p.sub, p.keys)))
	if status, out := f.post(body); status != 403 || out["error"] != "signature" {
		t.Fatalf("another key's signature: %d %v", status, out)
	}
	// A replayed grant: once.
	grant := f.grant(p.sub, "bind", ctx, nil)
	if status, _ := f.post(f.bindBody(p, grant)); status != 200 {
		t.Fatal("the first bind failed")
	}
	if status, out := f.post(f.bindBody(p, grant)); status != 409 || out["error"] != "replayed" {
		t.Fatalf("a replayed grant: %d %v", status, out)
	}
	// Other keys for a bound person.
	q := newPerson(p.sub, "user-a")
	if status, out := f.bind(q); status != 403 || out["error"] != "keys_differ" {
		t.Fatalf("other keys: %d %v", status, out)
	}
	// A second userId for the sub.
	r := newPerson(p.sub, "user-b")
	if status, out := f.bind(r); status != 403 || out["error"] != "sub_bound" {
		t.Fatalf("a second userId: %d %v", status, out)
	}
	// A userId bound to another sub.
	s := newPerson("person-b", "user-a")
	if status, out := f.bind(s); status != 403 || out["error"] != "user_taken" {
		t.Fatalf("a taken userId: %d %v", status, out)
	}
	// A receipt for no binding.
	n := nonce()
	if status, out := f.post(map[string]any{"type": "receipt", "nonce": n, "grant": f.grant("nobody", "receipt", trustproto.ReceiptContext(n), nil)}); status != 404 || out["error"] != "unbound" {
		t.Fatalf("an unbound receipt: %d %v", status, out)
	}
	// A receipt grant for another nonce.
	if status, _ := f.post(map[string]any{"type": "receipt", "nonce": nonce(), "grant": f.grant(p.sub, "receipt", trustproto.ReceiptContext(n), nil)}); status != 401 {
		t.Fatal("a receipt grant for another nonce was taken")
	}
	// Extra fields are refused.
	body = f.bindBody(p, f.grant(p.sub, "bind", ctx, nil))
	body["extra"] = 1
	if status, _ := f.post(body); status != 400 {
		t.Fatal("an extra field was taken")
	}
}

func TestConcurrentBindsOneGrant(t *testing.T) {
	f := newFixture(t, true)
	p := newPerson("person-a", "user-a")
	grant := f.grant(p.sub, "bind", trustproto.BindContext(p.keys), nil)
	var wg sync.WaitGroup
	statuses := make(chan int, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, _ := f.post(f.bindBody(p, grant))
			statuses <- status
		}()
	}
	wg.Wait()
	close(statuses)
	ok := 0
	for s := range statuses {
		if s == 200 {
			ok++
		} else if s != 409 {
			t.Errorf("status %d", s)
		}
	}
	if ok != 1 {
		t.Fatalf("%d binds succeeded with one grant", ok)
	}
}

func TestMarker(t *testing.T) {
	// A blank store (storage lost: no store of its own) binds no one for the first time.
	f := newFixture(t, false)
	if status, out := f.bind(newPerson("person-a", "user-a")); status != 403 || out["error"] != "first_bind_refused" {
		t.Fatalf("a blank store: %d %v", status, out)
	}
	// With no marker, nothing binds.
	g := newFixture(t, true)
	_ = os.Remove(filepath.Join(g.files, MarkerFile))
	if status, out := g.bind(newPerson("person-a", "user-a")); status != 403 || out["error"] != "no_marker" {
		t.Fatalf("no marker: %d %v", status, out)
	}
	// A higher generation in the settings, or another ID: refused.
	g.writeMarker(markerA, 2)
	if status, out := g.bind(newPerson("person-a", "user-a")); status != 403 || out["error"] != "first_bind_refused" {
		t.Fatalf("a newer generation: %d %v", status, out)
	}
	g.writeMarker("fedcba9876543210fedcba9876543210", 1)
	if status, out := g.bind(newPerson("person-a", "user-a")); status != 403 || out["error"] != "first_bind_refused" {
		t.Fatalf("another store: %d %v", status, out)
	}
	// Init refuses storage that holds anything.
	if err := Init(g.data, Marker{ID: markerA, Generation: 1}, zerolog.Nop()); err != ErrExists {
		t.Fatalf("init over a store: %v", err)
	}
}

func TestTrustFiles(t *testing.T) {
	f := newFixture(t, true)
	// A private member anywhere refuses the file, and with it every bind.
	f.writeTrust(3, jwk(&f.core.PublicKey, f.kid, map[string]string{"d": "AAAA"}))
	if _, err := Read(f.files); err == nil {
		t.Fatal("a key with d was read")
	}
	if status, out := f.bind(newPerson("person-a", "user-a")); status != 503 {
		t.Fatalf("a private key in the trust file: %d %v", status, out)
	}
	// A member named twice refuses the file too, wherever it is: an earlier `keys` with a
	// private key and a later public one, or a key with `x` (or `d`) twice.
	public, _ := json.Marshal(jwk(&f.core.PublicKey, f.kid, nil))
	private, _ := json.Marshal(jwk(&f.core.PublicKey, f.kid, map[string]string{"d": "AAAA"}))
	inner := strings.TrimSuffix(string(public), "}")
	for name, body := range map[string]string{
		"keys twice": `{"format":1,"iss":"` + iss + `","keys":[` + string(private) + `],"rep":3,"bridgeEpoch":1,"keys":[` + string(public) + `]}`,
		"rep twice":  `{"format":1,"iss":"` + iss + `","keys":[` + string(public) + `],"rep":3,"bridgeEpoch":1,"rep":3}`,
		"x twice":    `{"format":1,"iss":"` + iss + `","keys":[` + inner + `,"x":"` + b64.EncodeToString(make([]byte, 32)) + `"}],"rep":3,"bridgeEpoch":1}`,
		"d twice":    `{"format":1,"iss":"` + iss + `","keys":[` + inner + `,"d":"AAAA","d":"AAAA"}],"rep":3,"bridgeEpoch":1}`,
	} {
		if err := os.WriteFile(filepath.Join(f.files, TrustFile), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Read(f.files); err == nil {
			t.Errorf("%s: read", name)
		}
	}
	// The same members once each, in that shape, is a good file.
	good := `{"format":1,"iss":"` + iss + `","keys":[` + string(public) + `],"rep":3,"bridgeEpoch":1}`
	if err := os.WriteFile(filepath.Join(f.files, TrustFile), []byte(good), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(f.files); err != nil {
		t.Fatalf("a good file: %v", err)
	}
	// The rep moves with the file, at once.
	f.writeTrust(4, jwk(&f.core.PublicKey, f.kid, nil))
	p := newPerson("person-a", "user-a")
	if status, _ := f.bind(p); status != 401 {
		t.Fatal("a grant at rep 3 was taken at rep 4")
	}
}

func TestLimits(t *testing.T) {
	f := newFixture(t, true)
	f.svc.Limits = &Limits{PerAddr: Rate{3, 0.001}, Total: Rate{5, 0.001}}
	codes := []int{}
	for range 4 {
		status, _ := f.post(map[string]any{"type": "receipt", "nonce": nonce(), "grant": "x.y.z"})
		codes = append(codes, status)
	}
	if fmt.Sprint(codes) != "[401 401 401 429]" {
		t.Fatalf("per address: %v", codes)
	}
	// Other addresses (as the edge forwards them) draw on the total.
	codes = codes[:0]
	for i := range 4 {
		req, _ := http.NewRequest("POST", f.server.URL+"/v1/bind", strings.NewReader(`{}`))
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("192.0.2.%d", 10+i))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		codes = append(codes, res.StatusCode)
	}
	if fmt.Sprint(codes) != "[400 400 429 429]" {
		t.Fatalf("in total: %v", codes)
	}
}

func TestHostRead(t *testing.T) {
	f := newFixture(t, true)
	p := newPerson("person-a", "user-a")
	f.bind(p)
	hosts := httptest.NewServer(f.svc.HostRoutes())
	defer hosts.Close()
	res, err := http.Get(hosts.URL + "/v1/bindings/user-a")
	if err != nil {
		t.Fatal(err)
	}
	var b trustproto.HostBinding
	_ = json.NewDecoder(res.Body).Decode(&b)
	res.Body.Close()
	if res.StatusCode != 200 || b.IK != p.keys.IK || b.Rep != 3 || b.Sub != p.sub {
		t.Fatalf("read: %d %+v", res.StatusCode, b)
	}
	res, _ = http.Get(hosts.URL + "/v1/bindings/user-z")
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatalf("an unbound read: %d", res.StatusCode)
	}
	// The bind listener has no host reads, and the host listener no binds.
	res, _ = http.Get(f.server.URL + "/v1/bindings/user-a")
	res.Body.Close()
	if res.StatusCode != 404 && res.StatusCode != 405 {
		t.Fatalf("the bind listener answered a host read: %d", res.StatusCode)
	}
	res, _ = http.Post(hosts.URL+"/v1/bind", "application/json", strings.NewReader("{}"))
	res.Body.Close()
	if res.StatusCode != 404 && res.StatusCode != 405 {
		t.Fatalf("the host listener answered a bind: %d", res.StatusCode)
	}
}
