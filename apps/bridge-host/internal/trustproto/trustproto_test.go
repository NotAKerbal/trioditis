package trustproto

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
)

var update = flag.Bool("update", false, "write packages/crypto/testdata/bridge-trust-vectors.json")

// The shared vectors: the shell's port checks the same file (v2 repository,
// apps/shell/src/features/messages/native/keys/bridge-vectors.json, a copy).
var vectorsPath = filepath.Join("..", "..", "..", "..", "packages", "crypto", "testdata", "bridge-trust-vectors.json")

type vectors struct {
	Note    string `json:"note"`
	Iss     string `json:"iss"`
	Sub     string `json:"sub"`
	Keys    Keys   `json:"keys"`
	SKSeed  string `json:"skSeed"`
	BSKSeed string `json:"bskSeed"`
	Nonce   string `json:"nonce"`

	BindContext    string  `json:"bindContext"`
	BindMessageHex string  `json:"bindMessageHex"`
	BindSignature  string  `json:"bindSignature"`
	ReceiptContext string  `json:"receiptContext"`
	BSKPublic      string  `json:"bskPublic"`
	Kid            string  `json:"kid"`
	Receipt        Receipt `json:"receipt"`
	ReceiptMsgHex  string  `json:"receiptMessageHex"`
}

func seed(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func compute(t *testing.T) vectors {
	t.Helper()
	sk := ed25519.NewKeyFromSeed(seed(7))
	bsk := ed25519.NewKeyFromSeed(seed(9))
	// IK is any 32 bytes for the formats (an X25519 public key in use).
	v := vectors{
		Note:    "ADR 0016 phase 3 slice 3a: the bind message, grant contexts and receipt. Written by apps/bridge-host/internal/trustproto (go test -run TestVectors -update); checked there and by the v2 shell's port.",
		Iss:     "https://home.example.test",
		Sub:     "j57a1b2c3d4e5f60718293a4b5c6d7e8f",
		Keys:    Keys{UserID: "k1700000000000000000000000000abc", IK: Encode(seed(3)), SK: Encode(sk.Public().(ed25519.PublicKey)), KV: 2},
		SKSeed:  Encode(seed(7)),
		BSKSeed: Encode(seed(9)),
		Nonce:   Encode(seed(5)),
	}
	v.BindContext = BindContext(v.Keys)
	msg := BindMessage(v.Iss, v.Sub, v.Keys)
	v.BindMessageHex = hex.EncodeToString(msg)
	v.BindSignature = Encode(ed25519.Sign(sk, msg))
	v.ReceiptContext = ReceiptContext(v.Nonce)
	v.BSKPublic = Encode(bsk.Public().(ed25519.PublicKey))
	v.Kid = KeyID(bsk.Public().(ed25519.PublicKey))
	v.Receipt = Receipt{Kid: v.Kid, Iss: v.Iss, Sub: v.Sub, UserID: v.Keys.UserID, IK: v.Keys.IK, SK: v.Keys.SK,
		KV: v.Keys.KV, PinEpoch: 1, Rep: 3, BridgeEpoch: 1, Nonce: v.Nonce}
	v.ReceiptMsgHex = hex.EncodeToString(v.Receipt.Message())
	v.Receipt.Sign(bsk)
	return v
}

func TestVectors(t *testing.T) {
	got := compute(t)
	if *update {
		data, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(vectorsPath, append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var want vectors
	if err = json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	if want != got {
		t.Fatalf("the vectors changed:\n got %+v\nwant %+v", got, want)
	}
	if !VerifyBind(want.Iss, want.Sub, want.Keys, want.BindSignature) {
		t.Fatal("the bind signature doesn't verify")
	}
	bsk, err := ParseSigningKey(want.BSKSeed, want.BSKPublic)
	if err != nil {
		t.Fatal(err)
	}
	if !want.Receipt.Verify(bsk.Public().(ed25519.PublicKey)) {
		t.Fatal("the receipt doesn't verify")
	}
}

func TestRefusals(t *testing.T) {
	v := compute(t)
	// Another sub, another key version, a signature by another key: none verifies.
	if VerifyBind(v.Iss, "someone-else", v.Keys, v.BindSignature) {
		t.Fatal("a bind signature verified for another sub")
	}
	k := v.Keys
	k.KV++
	if VerifyBind(v.Iss, v.Sub, k, v.BindSignature) {
		t.Fatal("a bind signature verified for another key version")
	}
	other := ed25519.NewKeyFromSeed(seed(8))
	forged := Encode(ed25519.Sign(other, BindMessage(v.Iss, v.Sub, v.Keys)))
	if VerifyBind(v.Iss, v.Sub, v.Keys, forged) {
		t.Fatal("a bind signed by another key verified")
	}
	bsk, _ := ParseSigningKey(v.BSKSeed, "")
	for name, change := range map[string]func(r *Receipt){
		"nonce":       func(r *Receipt) { r.Nonce = Encode(seed(6)) },
		"epoch":       func(r *Receipt) { r.BridgeEpoch++ },
		"pin epoch":   func(r *Receipt) { r.PinEpoch++ },
		"rep":         func(r *Receipt) { r.Rep++ },
		"identity":    func(r *Receipt) { r.IK = Encode(seed(4)) },
		"kid":         func(r *Receipt) { r.Kid = "x" },
		"user":        func(r *Receipt) { r.UserID = "someone" },
		"key version": func(r *Receipt) { r.KV++ },
	} {
		r := v.Receipt
		change(&r)
		if r.Verify(bsk.Public().(ed25519.PublicKey)) {
			t.Fatalf("a receipt with another %s verified", name)
		}
	}
	if _, err := ParseSigningKey(v.BSKSeed, v.Keys.SK); err == nil {
		t.Fatal("a signing key took a public half that isn't its own")
	}
	// Framing keeps parts apart: ("ab","c") isn't ("a","bc").
	if bytes.Equal(Frame([]byte("ab"), []byte("c")), Frame([]byte("a"), []byte("bc"))) {
		t.Fatal("framing ran parts together")
	}
	if !ValidKeys(v.Keys) || ValidKeys(Keys{UserID: v.Keys.UserID, IK: "short", SK: v.Keys.SK, KV: 1}) ||
		ValidKeys(Keys{UserID: "a b", IK: v.Keys.IK, SK: v.Keys.SK, KV: 1}) || ValidKeys(Keys{UserID: "a", IK: v.Keys.IK, SK: v.Keys.SK}) {
		t.Fatal("ValidKeys is wrong")
	}
	if !ValidNonce(v.Nonce) || ValidNonce("abc") || ValidNonce(v.Nonce+"=") {
		t.Fatal("ValidNonce is wrong")
	}
}
