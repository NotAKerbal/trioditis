package trust

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"
)

// Core's bridge grants (ADR 0016, §1 and §7; phase 3 plan, gap 11): a token kind of their own,
// with their own key, `typ` and audience, so no Messages session or step token, and no pass, is
// ever taken for one.
const (
	GrantTyp = "trioditis-messages-bridge+jwt"
	GrantAud = "trioditis:messages:bridge"
	// GrantTTL is the longest a grant lives (exp - iat).
	GrantTTL = 60
	// AmbientTTL is the longest an ambient grant lives (op `ambient`, typing and read state only;
	// phase 3 slice 3b): an absolute cutoff, never renewed by use.
	AmbientTTL = 120
	// OpAmbient is the ambient grant's op.
	OpAmbient = "ambient"
	// Skew is the clock tolerance: an iat at most this far ahead, an exp at most this far behind.
	Skew = 5
)

// Grant is a verified grant's claims this service uses.
type Grant struct {
	Iss string
	Sub string
	Jti string
	Iat int64
	Exp int64
	Rep int64
}

// ErrGrant is a grant refused, for any reason: the reason is never told the caller.
var ErrGrant = errors.New("trust: grant refused")

// ErrGrantExpired is a grant that is Core's and right in every way but its time: past its exp
// (with the skew), or issued ahead of it. It is ErrGrant too; a bridge host logs it apart.
var ErrGrantExpired = fmt.Errorf("%w: out of its time", ErrGrant)

var (
	jtiForm = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)
	// sidForm is Core's `sid`: the sign-in's id under HMAC-SHA-256, cut to 22 base64url characters.
	sidForm = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
)

func decode(s string) ([]byte, error) {
	if strings.ContainsAny(s, "=+/") {
		return nil, errors.New("not unpadded base64url")
	}
	return base64.RawURLEncoding.DecodeString(s)
}

// number reads a whole JSON number. json.Number also takes a string holding one ("3"), which
// isn't a numeric claim, so anything but a bare number is refused first.
func number(raw json.RawMessage) (int64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return 0, false
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&n); err != nil {
		return 0, false
	}
	v, err := n.Int64()
	return v, err == nil
}

func text(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// VerifyGrant checks a bridge grant for op on ctx, by every rule of §1's step-token list with
// the bridge audience: Core's bridge key by `kid` and the ES256 signature over it; the bridge
// `typ`; one audience, the bridge's, as a single string; this deployment's issuer; numeric
// `iat` and `exp`, `exp - iat` at most 60 s (120 s for the ambient grant, its own op), an `iat`
// at most 5 s ahead and an `exp` at most 5 s behind; a subject; a typed `sid` and a whole, nonnegative `gen`; `op` and `ctx` equal to
// the request's; `rep` the current one; and a typed `jti`, which the caller redeems in its write.
// `sid` and `gen` aren't compared with anything here (3a holds no lease to compare them with;
// Core checked both when it issued the grant), but a grant without them isn't one of Core's.
func VerifyGrant(s *State, token, op, ctx string, now time.Time) (*Grant, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(token) > 4096 {
		return nil, ErrGrant
	}
	headerJSON, err := decode(parts[0])
	if err != nil {
		return nil, ErrGrant
	}
	var header map[string]json.RawMessage
	if json.Unmarshal(headerJSON, &header) != nil {
		return nil, ErrGrant
	}
	alg, _ := text(header["alg"])
	typ, _ := text(header["typ"])
	kid, _ := text(header["kid"])
	if _, crit := header["crit"]; crit || alg != "ES256" || typ != GrantTyp {
		return nil, ErrGrant
	}
	key, ok := s.Keys[kid]
	if !ok {
		return nil, ErrGrant
	}
	sig, err := decode(parts[2])
	if err != nil || len(sig) != 64 {
		return nil, ErrGrant
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(key, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return nil, ErrGrant
	}
	payloadJSON, err := decode(parts[1])
	if err != nil {
		return nil, ErrGrant
	}
	var claims map[string]json.RawMessage
	if json.Unmarshal(payloadJSON, &claims) != nil {
		return nil, ErrGrant
	}
	iss, _ := text(claims["iss"])
	aud, audOK := text(claims["aud"])
	sub, _ := text(claims["sub"])
	jti, _ := text(claims["jti"])
	gotOp, _ := text(claims["op"])
	gotCtx, _ := text(claims["ctx"])
	iat, iatOK := number(claims["iat"])
	exp, expOK := number(claims["exp"])
	rep, repOK := number(claims["rep"])
	sid, _ := text(claims["sid"])
	gen, genOK := number(claims["gen"])
	if !sidForm.MatchString(sid) || !genOK || gen < 0 {
		return nil, ErrGrant
	}
	if iss != s.Iss || !audOK || aud != GrantAud || sub == "" || len(sub) > 128 || !jtiForm.MatchString(jti) {
		return nil, ErrGrant
	}
	if gotOp != op || gotCtx != ctx || !repOK || rep != s.Rep {
		return nil, ErrGrant
	}
	unix := now.Unix()
	ttl := int64(GrantTTL)
	if op == OpAmbient {
		ttl = AmbientTTL
	}
	if !iatOK || !expOK || exp <= iat || exp-iat > ttl {
		return nil, ErrGrant
	}
	if iat > unix+Skew || exp+Skew < unix {
		return nil, ErrGrantExpired
	}
	return &Grant{Iss: iss, Sub: sub, Jti: jti, Iat: iat, Exp: exp, Rep: rep}, nil
}
