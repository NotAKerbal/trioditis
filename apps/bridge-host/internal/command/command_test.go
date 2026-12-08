package command

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "write packages/crypto/testdata/command-vectors.json")

// The shared vectors: packages/crypto's TypeScript and the v2 shell's port (apps/shell/src/
// features/messages/native/keys/command-vectors.json, a copy) check the same file.
var vectorsPath = filepath.Join("..", "..", "..", "..", "packages", "crypto", "testdata", "command-vectors.json")

type vectorCommand struct {
	Name         string            `json:"name"`
	Fields       map[string]any    `json:"fields"`
	CanonicalHex string            `json:"canonicalHex"`
	Digest       string            `json:"digest"`
	Op           string            `json:"op"`
	Signature    string            `json:"signature"`
	Extra        map[string]string `json:"extra,omitempty"`
}

type vectorRefused struct {
	Name string `json:"name"`
	Hex  string `json:"hex"`
}

type vectors struct {
	Note       string          `json:"note"`
	SKSeed     string          `json:"skSeed"`
	SKPublic   string          `json:"skPublic"`
	Commands   []vectorCommand `json:"commands"`
	Refused    []vectorRefused `json:"refused"`
	Ambient    map[string]any  `json:"ambient"`
	Sealed     map[string]any  `json:"sealed"`
	Media      map[string]any  `json:"media"`
	SigMessage map[string]any  `json:"signatureMessage"`
}

func seed(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func base() Command {
	return Command{
		Version: Version, Iss: "https://home.example.test", Rep: 3, BridgeEpoch: 1, PinEpoch: 2,
		UserID: "k1700000000000000000000000000abc", KV: 2, CommandID: "cmd_0123456789abcdef",
	}
}

func h(b byte) string { return Encode64(seed(b)) }

// examples is one command of every kind (and the optional fields both ways where a kind has any).
func examples() map[string]Command {
	in := func(kind string, f func(*Command)) Command {
		c := base()
		c.Kind = kind
		if kind != KindConnect && kind != KindLoginInput && kind != KindLoginRenew && kind != KindLoginCancel && !Ledger(kind) {
			c.Account = "acct_Zx9"
		}
		f(c2(&c))
		return c
	}
	chatOf := func(c *Command) { c.Chat, c.Incarnation = "portal_AbC-1", 4 }
	return map[string]Command{
		"send": in(KindSend, func(c *Command) {
			chatOf(c)
			c.SendID, c.Payload = "send_0123456789abcd", h(1)
		}),
		"send with reply and attachments": in(KindSend, func(c *Command) {
			chatOf(c)
			c.SendID, c.Payload, c.ReplyTo, c.Attachments = "send_0123456789abce", h(1), "$evt:reply", []string{h(2), h(3)}
		}),
		"edit": in(KindEdit, func(c *Command) {
			chatOf(c)
			c.Target, c.SendID, c.Payload = "$evt:target", "edit_0123456789abcd", h(4)
		}),
		"react":   in(KindReact, func(c *Command) { chatOf(c); c.Target, c.Key = "$evt:target", "👍🏽" }),
		"unreact": in(KindUnreact, func(c *Command) { chatOf(c); c.Target, c.Key = "$evt:target", "👍🏽" }),
		"redact":  in(KindRedact, func(c *Command) { chatOf(c); c.Target = "$evt:target" }),
		"read":    in(KindRead, func(c *Command) { chatOf(c); c.UpTo, c.Grant = "$evt:latest", "grant_0123456789ab" }),
		"typing":  in(KindTyping, func(c *Command) { chatOf(c); c.Typing, c.Grant = true, "grant_0123456789ab" }),
		"typing stopped": in(KindTyping, func(c *Command) {
			chatOf(c)
			c.Grant = "grant_0123456789ab"
		}),
		"backfill": in(KindBackfill, func(c *Command) { chatOf(c); c.Limit, c.Before = 50, "$evt:oldest" }),
		"backfill from the newest": in(KindBackfill, func(c *Command) {
			chatOf(c)
			c.Limit = 1
		}),
		"contacts":              in(KindContacts, func(c *Command) {}),
		"chat start by contact": in(KindChatStart, func(c *Command) { c.Request, c.Ghost = "req_0123456789abcd", "ghost_Q1" }),
		"chat start by identifier": in(KindChatStart, func(c *Command) {
			c.Request, c.Payload = "req_0123456789abce", h(5)
		}),
		"connect":          in(KindConnect, func(c *Command) { c.Network, c.Flow = "whatsapp", "qr" }),
		"connect, no flow": in(KindConnect, func(c *Command) { c.Network = "fixture" }),
		"login input": in(KindLoginInput, func(c *Command) {
			c.Network, c.Session, c.Step, c.Payload = "whatsapp", "cmd_connect0123456", "fi.mau.phone", h(6)
		}),
		"login renewal": in(KindLoginRenew, func(c *Command) { c.Network, c.Session = "whatsapp", "cmd_connect0123456" }),
		"login cancel":  in(KindLoginCancel, func(c *Command) { c.Network, c.Session = "whatsapp", "cmd_connect0123456" }),
		"disconnect":    in(KindDisconnect, func(c *Command) {}),
		"login cleanup": in(KindLoginCleanup, func(c *Command) {
			c.Network, c.Row, c.Revision = "fixture", "0123456789abcdef0123456789abcdef", 7
		}),
		"manual done": in(KindManualDone, func(c *Command) {
			c.Network, c.Row, c.Revision = "whatsapp", "fedcba9876543210fedcba9876543210", 12
		}),
	}
}

func c2(c *Command) *Command { return c }

// fieldsOf is a command's fields as the vectors write them: every value of the encoding, with
// integers and booleans as JSON numbers and booleans, a list of hashes as an array.
func fieldsOf(c *Command) map[string]any {
	out := map[string]any{"kind": c.Kind, "version": c.Version}
	for name, value := range c.values() {
		switch name {
		case "rep", "bridgeEpoch", "pinEpoch", "kv", "incarnation", "limit", "revision":
			n, _ := strconv.ParseInt(value, 10, 64)
			out[name] = n
		case "typing":
			out[name] = value == "true"
		case "attachments":
			out[name] = c.Attachments
		default:
			out[name] = value
		}
	}
	return out
}

func compute(t *testing.T) vectors {
	t.Helper()
	sk := ed25519.NewKeyFromSeed(seed(7))
	v := vectors{
		Note:     "ADR 0016 phase 3 slice 3b: the canonical bridge command, its digest (the grant's ctx) and SK's signature over it; the ambient grant's ctx; the sealed payload's and an attachment's hashes. Written by apps/bridge-host/internal/command (go test -run TestVectors -update); checked there, by packages/crypto and by the v2 shell's port.",
		SKSeed:   Encode64(seed(7)),
		SKPublic: Encode64(sk.Public().(ed25519.PublicKey)),
	}
	ex := examples()
	names := make([]string, 0, len(ex))
	for name := range ex {
		names = append(names, name)
	}
	sortStrings(names)
	for _, name := range names {
		c := ex[name]
		canonical, err := Encode(&c)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		digest := Digest(canonical)
		v.Commands = append(v.Commands, vectorCommand{
			Name: name, Fields: fieldsOf(&c), CanonicalHex: hex.EncodeToString(canonical),
			Digest: Encode64(digest), Op: Op(c.Kind), Signature: Sign(sk, digest),
		})
	}
	send := ex["send"]
	good, _ := Encode(&send)
	parts, _ := unframe(good)
	join := func(p [][]byte) string { return hex.EncodeToString(Frame(p...)) }
	with := func(i int, value string) [][]byte {
		out := make([][]byte, len(parts))
		copy(out, parts)
		out[i] = []byte(value)
		return out
	}
	// Index of a field's value in the send example's parts.
	at := func(name string) int {
		for i := 3; i < len(parts); i += 2 {
			if string(parts[i]) == name {
				return i + 1
			}
		}
		t.Fatalf("no %s", name)
		return 0
	}
	extra := append(append([][]byte{}, parts...), []byte("zzz"), []byte("1"))
	swapped := append([][]byte{}, parts...)
	swapped[3], swapped[5] = swapped[5], swapped[3]
	swapped[4], swapped[6] = swapped[6], swapped[4]
	repeated := append(append([][]byte{}, parts...), parts[len(parts)-2], parts[len(parts)-1])
	missing := append(append([][]byte{}, parts[:3]...), parts[5:]...)
	v.Refused = []vectorRefused{
		{"an unknown kind", join(with(1, "sendLater"))},
		{"another domain", join(with(0, "trioditis/v1/bridge-bind"))},
		{"another version", join(with(2, "2"))},
		{"an extra field", join(extra)},
		{"fields out of order", join(swapped)},
		{"a field twice", join(repeated)},
		{"a required field missing", join(missing)},
		{"a leading zero", join(with(at("rep"), "03"))},
		{"a signed integer", join(with(at("rep"), "+3"))},
		{"an incarnation of 0", join(with(at("incarnation"), "0"))},
		{"a padded hash", join(with(at("payload"), h(1)+"="))},
		{"a cut-off frame", hex.EncodeToString(good[:len(good)-1])},
	}
	v.Ambient = map[string]any{"userId": base().UserID, "sk": v.SKPublic, "kv": int64(2),
		"ctx": AmbientContext(base().UserID, v.SKPublic, 2)}
	keys := []EnvelopeKey{{KID: "kid-one", SK: h(8)}, {KID: "kid-two", SK: h(9)}}
	v.Sealed = map[string]any{"v": 1, "nonce": h(10), "ct": Encode64(bytes.Repeat([]byte("c"), 40)),
		"keys": []map[string]string{{"kid": keys[0].KID, "sk": keys[0].SK}, {"kid": keys[1].KID, "sk": keys[1].SK}},
		"hash": SealedHash(1, h(10), Encode64(bytes.Repeat([]byte("c"), 40)), keys)}
	v.Media = map[string]any{"ciphertextHex": hex.EncodeToString([]byte("ciphertext of a file")),
		"hash": MediaHash([]byte("ciphertext of a file"))}
	v.SigMessage = map[string]any{"digest": Encode64(seed(11)), "hex": hex.EncodeToString(SignatureMessage(seed(11)))}
	return v
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func TestVectors(t *testing.T) {
	got := compute(t)
	data, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	if *update {
		if err = os.WriteFile(vectorsPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, data) {
		t.Fatal("command-vectors.json is out of date: go test ./internal/command -run TestVectors -update")
	}
	for _, c := range got.Commands {
		raw, _ := hex.DecodeString(c.CanonicalHex)
		decoded, err := Decode(raw)
		if err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		again, err := Encode(decoded)
		if err != nil || !bytes.Equal(again, raw) {
			t.Fatalf("%s: decoding and encoding again changed it", c.Name)
		}
		if !VerifySignature(got.SKPublic, Digest(raw), c.Signature) {
			t.Fatalf("%s: signature", c.Name)
		}
	}
	for _, r := range got.Refused {
		raw, _ := hex.DecodeString(r.Hex)
		if _, err := Decode(raw); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s: decoded (%v)", r.Name, err)
		}
	}
}

func TestDecodeKinds(t *testing.T) {
	for name, c := range examples() {
		raw, err := Encode(&c)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := Decode(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Kind != c.Kind || got.CommandID != c.CommandID || got.Chat != c.Chat || got.Incarnation != c.Incarnation ||
			got.Target != c.Target || got.Key != c.Key || got.Typing != c.Typing || len(got.Attachments) != len(c.Attachments) {
			t.Fatalf("%s: decoded as %+v", name, got)
		}
	}
	if _, err := Decode(nil); !errors.Is(err, ErrInvalid) {
		t.Fatal("empty bytes decoded")
	}
}

func TestEncodeRefuses(t *testing.T) {
	ex := examples()
	cases := map[string]func(*Command){
		"an unknown kind":          func(c *Command) { c.Kind = "schedule" },
		"a field of another kind":  func(c *Command) { c.Network = "whatsapp" },
		"no chat":                  func(c *Command) { c.Chat = "" },
		"a chat ID with a space":   func(c *Command) { c.Chat = "a b" },
		"a chat ID with a comma":   func(c *Command) { c.Chat = "a,b" },
		"a short send ID":          func(c *Command) { c.SendID = "short" },
		"an issuer with a path":    func(c *Command) { c.Iss = "https://home.example.test/x" },
		"eleven attachments":       func(c *Command) { c.Attachments = make([]string, 11); fill(c.Attachments, h(2)) },
		"an attachment not a hash": func(c *Command) { c.Attachments = []string{"x"} },
		"no key version":           func(c *Command) { c.KV = 0 },
		"another version":          func(c *Command) { c.Version = 2 },
	}
	for name, change := range cases {
		c := ex["send"]
		change(&c)
		if _, err := Encode(&c); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s: encoded (%v)", name, err)
		}
	}
	c := ex["react"]
	c.Key = "a\x00b"
	if _, err := Encode(&c); err == nil {
		t.Fatal("a reaction key with a control character encoded")
	}
	c = ex["chat start by contact"]
	c.Payload = h(5)
	if _, err := Encode(&c); err == nil {
		t.Fatal("a chat start with both a contact and an identifier encoded")
	}
	c = ex["backfill"]
	c.Limit = 501
	if _, err := Encode(&c); err == nil {
		t.Fatal("a backfill over 500 encoded")
	}
}

func fill(s []string, v string) {
	for i := range s {
		s[i] = v
	}
}

func TestSignature(t *testing.T) {
	sk := ed25519.NewKeyFromSeed(seed(7))
	pub := Encode64(sk.Public().(ed25519.PublicKey))
	c := examples()["send"]
	raw, _ := Encode(&c)
	sig := Sign(sk, Digest(raw))
	if !VerifySignature(pub, Digest(raw), sig) {
		t.Fatal("a good signature refused")
	}
	other := examples()["send with reply and attachments"]
	raw2, _ := Encode(&other)
	if VerifySignature(pub, Digest(raw2), sig) {
		t.Fatal("a signature over another command taken")
	}
	// SK's signature over the bare digest (no domain) isn't a command signature.
	bare := Encode64(ed25519.Sign(sk, Digest(raw)))
	if VerifySignature(pub, Digest(raw), bare) {
		t.Fatal("a signature without the domain taken")
	}
	if VerifySignature(Encode64(seed(1)), Digest(raw), sig) || VerifySignature(pub, Digest(raw)[:31], sig) {
		t.Fatal("a signature under another key, or over a short digest, taken")
	}
	if Op(KindTyping) != OpAmbient || Op(KindRead) != OpAmbient || Op(KindSend) != KindSend || Ambient(KindReact) {
		t.Fatal("ops")
	}
	if len(Kinds()) != 17 {
		t.Fatalf("kinds: %v", Kinds())
	}
}

// The ledger commands (3c-2b) name a row and its revision on a network and nothing else: a row ID
// that isn't 32 lowercase hexadecimal characters, a revision below 1, and any field of another
// kind (an account, a session, a payload: identifiers a command might smuggle in) are refused,
// and both ride the cleanup grant, never their own kind's.
func TestLedgerCommands(t *testing.T) {
	ex := examples()
	for _, name := range []string{"login cleanup", "manual done"} {
		good := ex[name]
		if Op(good.Kind) != OpCleanup || !Ledger(good.Kind) {
			t.Fatalf("%s: op %q", name, Op(good.Kind))
		}
		cases := map[string]func(*Command){
			"an uppercase row":        func(c *Command) { c.Row = strings.ToUpper(c.Row) },
			"a short row":             func(c *Command) { c.Row = c.Row[:31] },
			"no row":                  func(c *Command) { c.Row = "" },
			"a revision of 0":         func(c *Command) { c.Revision = 0 },
			"no network":              func(c *Command) { c.Network = "" },
			"an account":              func(c *Command) { c.Account = "acct_Zx9" },
			"a session":               func(c *Command) { c.Session = "cmd_connect0123456" },
			"a payload (its own ids)": func(c *Command) { c.Payload = h(1) },
		}
		for what, change := range cases {
			c := good
			change(&c)
			if _, err := Encode(&c); !errors.Is(err, ErrInvalid) {
				t.Fatalf("%s, %s: encoded (%v)", name, what, err)
			}
		}
		raw, err := Encode(&good)
		if err != nil {
			t.Fatal(err)
		}
		// An extra field appended to otherwise canonical bytes is refused on decode too.
		parts, _ := unframe(raw)
		extra := Frame(append(parts, []byte("target"), []byte("$evt:x"))...)
		if _, err := Decode(extra); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s with an extra field decoded (%v)", name, err)
		}
		got, err := Decode(raw)
		if err != nil || got.Row != good.Row || got.Revision != good.Revision || got.Network != good.Network {
			t.Fatalf("%s: decoded as %+v (%v)", name, got, err)
		}
	}
}
