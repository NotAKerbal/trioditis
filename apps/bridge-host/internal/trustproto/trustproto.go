// Package trustproto is the bridge trust root's wire formats (ADR 0016 of the v2 repository,
// phase 3 slice 3a): what a person's device signs to bind its keys to the bridge, the hash a
// Core bridge grant names as its `ctx`, the receipt the trust service signs with BSK, and BSK's
// key ID. The shell's port (apps/shell/src/features/messages/native/bridge in the v2 repository)
// checks the same bytes against packages/crypto/testdata/bridge-trust-vectors.json, which this
// package's tests write and check.
//
// Every message is framed: each part a 4-byte big-endian length and its bytes (strings as
// UTF-8, integers in decimal), the first part a domain string, so no message of one kind is
// ever a message of another. Hashes are BLAKE2b-256, unkeyed (libsodium's crypto_generichash
// with no key); signatures are Ed25519; base64url is unpadded.
package trustproto

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"regexp"
	"strconv"

	"golang.org/x/crypto/blake2b"
)

const (
	// BindDomain frames what SK signs to bind the person's keys.
	BindDomain = "trioditis/v1/bridge-bind"
	// ReceiptDomain frames what BSK signs in a receipt.
	ReceiptDomain = "trioditis/v1/bridge-receipt"
	// BindGrantDomain and ReceiptGrantDomain frame the hashes Core's bridge grants name as ctx.
	BindGrantDomain    = "trioditis/v1/bridge-grant/bind"
	ReceiptGrantDomain = "trioditis/v1/bridge-grant/receipt"
)

// Encode is unpadded base64url.
func Encode(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// Decode reads unpadded base64url, refusing anything else (padding, another alphabet).
func Decode(s string) ([]byte, error) {
	if !b64url.MatchString(s) {
		return nil, errors.New("trustproto: not unpadded base64url")
	}
	return base64.RawURLEncoding.DecodeString(s)
}

var b64url = regexp.MustCompile(`^[A-Za-z0-9_-]*$`)

// Frame is each part as a 4-byte big-endian length and its bytes.
func Frame(parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += 4 + len(p)
	}
	out := make([]byte, 0, n)
	for _, p := range parts {
		out = binary.BigEndian.AppendUint32(out, uint32(len(p)))
		out = append(out, p...)
	}
	return out
}

func strs(values ...string) [][]byte {
	out := make([][]byte, len(values))
	for i, v := range values {
		out[i] = []byte(v)
	}
	return out
}

func hash(parts ...string) string {
	sum := blake2b.Sum256(Frame(strs(parts...)...))
	return Encode(sum[:])
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// Keys is what a binding pins: the person's Messages user ID, the public halves of their
// identity key (IK, X25519) and signing key (SK, Ed25519), base64url, and the identity version.
type Keys struct {
	UserID string `json:"userId"`
	IK     string `json:"ik"`
	SK     string `json:"sk"`
	KV     int64  `json:"kv"`
}

// BindContext is the `ctx` a `bind` bridge grant names: the hash of the keys bound.
func BindContext(k Keys) string {
	return hash(BindGrantDomain, k.UserID, k.IK, k.SK, itoa(k.KV))
}

// BindMessage is what SK signs to bind these keys for (iss, sub).
func BindMessage(iss, sub string, k Keys) []byte {
	return Frame(strs(BindDomain, iss, sub, k.UserID, k.IK, k.SK, itoa(k.KV))...)
}

// ReceiptContext is the `ctx` a `receipt` bridge grant names: the hash of the client's nonce.
func ReceiptContext(nonce string) string { return hash(ReceiptGrantDomain, nonce) }

// Receipt is the trust service's word on a binding, for one client nonce: signed by BSK (Kid)
// over the binding, the epochs it holds now and the nonce.
type Receipt struct {
	Kid         string `json:"kid"`
	Iss         string `json:"iss"`
	Sub         string `json:"sub"`
	UserID      string `json:"userId"`
	IK          string `json:"ik"`
	SK          string `json:"sk"`
	KV          int64  `json:"kv"`
	PinEpoch    int64  `json:"pinEpoch"`
	Rep         int64  `json:"rep"`
	BridgeEpoch int64  `json:"bridgeEpoch"`
	Nonce       string `json:"nonce"`
	Sig         string `json:"sig,omitempty"`
}

// Message is what BSK signs: every field but the signature.
func (r *Receipt) Message() []byte {
	return Frame(strs(ReceiptDomain, r.Kid, r.Iss, r.Sub, r.UserID, r.IK, r.SK, itoa(r.KV),
		itoa(r.PinEpoch), itoa(r.Rep), itoa(r.BridgeEpoch), r.Nonce)...)
}

// Sign fills in the signature with key, whose ID must be r.Kid.
func (r *Receipt) Sign(key ed25519.PrivateKey) {
	r.Sig = Encode(ed25519.Sign(key, r.Message()))
}

// Verify checks the signature with pub.
func (r *Receipt) Verify(pub ed25519.PublicKey) bool {
	sig, err := Decode(r.Sig)
	return err == nil && len(sig) == ed25519.SignatureSize && len(pub) == ed25519.PublicKeySize &&
		ed25519.Verify(pub, r.Message(), sig)
}

// VerifyBind checks SK's signature over the bind message.
func VerifyBind(iss, sub string, k Keys, signature string) bool {
	pub, err := Decode(k.SK)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return false
	}
	sig, err := Decode(signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(pub), BindMessage(iss, sub, k), sig)
}

// KeyID is an Ed25519 public key's JWK thumbprint (RFC 7638: SHA-256 of
// {"crv":"Ed25519","kty":"OKP","x":"<x>"}), base64url: the `kid` every BSK signature names.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256([]byte(`{"crv":"Ed25519","kty":"OKP","x":"` + Encode(pub) + `"}`))
	return Encode(sum[:])
}

// ParseSigningKey reads BSK from its seed (32 bytes, base64url) and checks it against the
// public key given beside it (base64url), when there is one.
func ParseSigningKey(seed, public string) (ed25519.PrivateKey, error) {
	raw, err := Decode(seed)
	if err != nil || len(raw) != ed25519.SeedSize {
		return nil, errors.New("trustproto: a signing key is 32 bytes of base64url")
	}
	key := ed25519.NewKeyFromSeed(raw)
	if public != "" && Encode(key.Public().(ed25519.PublicKey)) != public {
		return nil, errors.New("trustproto: the signing key's public half isn't the one given")
	}
	return key, nil
}

// ValidKeys checks a binding's keys have their shapes: a user ID of at most 128 printable ASCII
// characters, IK and SK each 32 bytes of base64url, and a version from 1.
func ValidKeys(k Keys) bool {
	if !userID.MatchString(k.UserID) || k.KV < 1 || k.KV > 1<<31 {
		return false
	}
	for _, key := range []string{k.IK, k.SK} {
		raw, err := Decode(key)
		if err != nil || len(raw) != 32 {
			return false
		}
	}
	return true
}

var userID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// ValidUserID is a Messages user ID's shape.
func ValidUserID(id string) bool { return userID.MatchString(id) }

// ValidNonce is a client nonce: 32 bytes of base64url.
func ValidNonce(nonce string) bool {
	raw, err := Decode(nonce)
	return err == nil && len(raw) == 32
}

// HostBinding is what a bridge host reads from the trust service's host listener: the person's
// binding (the identity key it seals to) and the epochs the service holds now.
type HostBinding struct {
	Iss         string `json:"iss"`
	Sub         string `json:"sub"`
	UserID      string `json:"userId"`
	IK          string `json:"ik"`
	SK          string `json:"sk"`
	KV          int64  `json:"kv"`
	PinEpoch    int64  `json:"pinEpoch"`
	Rep         int64  `json:"rep"`
	BridgeEpoch int64  `json:"bridgeEpoch"`
	// Fenced is the trust service's fence for the network the read named (the effect gate's
	// reads, 3c); false when the read named none.
	Fenced bool `json:"fenced,omitempty"`
	// Account is the provider-state ledger's word on the account the read named (3c-2): its
	// pointer (the row installed for it now, "" for none) and whether a row is installing for it.
	Account *AccountLedger `json:"account,omitempty"`
	// Login is the ledger row of the login session the read named, if it has one (3c-2).
	Login *LoginLedger `json:"login,omitempty"`
}

// AccountLedger is an account's pointer and its freeze, as the gate reads them.
type AccountLedger struct {
	Row        string `json:"row"`
	Revision   int64  `json:"revision"`
	Installing bool   `json:"installing,omitempty"`
	// Disconnecting is a disconnect under way for the account (its row and command): only that
	// command's own logout passes the gate for it.
	Disconnecting        string `json:"disconnecting,omitempty"`
	DisconnectingCommand string `json:"disconnectingCommand,omitempty"`
}

// LoginLedger is a login session's ledger row and its state.
type LoginLedger struct {
	Row   string `json:"row"`
	State string `json:"state"`
}
