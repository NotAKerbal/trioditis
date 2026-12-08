// Package fingerprint is the provider-state ledger's canonical fingerprints (ADR 0016 of the v2
// repository, phase 3 slice 3c-2, "Fingerprints, canonically"): a session's or an effect's
// identity, stored and compared only as SHA-256 of one encoding, so a digest of one network or
// kind never equals another's and no two inputs encode alike.
//
// The encoding is the ASCII tag `trioditis/ledger-fingerprint/v1` and a zero byte, then fields,
// each a 4-byte big-endian length and its bytes: the network's name, the kind, and the kind's
// values in a fixed order. Values are taken exactly as the provider gave them (no decoding,
// trimming or case change).
package fingerprint

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
)

// Tag starts every encoding.
const Tag = "trioditis/ledger-fingerprint/v1"

// Kinds.
const (
	// KindWADevice is a WhatsApp linked device: the device JID's User and Server as UTF-8, its
	// agent as one byte and its device as two bytes big-endian.
	KindWADevice = "wa-device"
	// KindSignalDevice is a Signal linked device: the ACI's 16 bytes and the device ID as four
	// bytes big-endian.
	KindSignalDevice = "signal-device"
	// KindGMPairing is a Google Messages pairing: the pairing ID's 16 bytes.
	KindGMPairing = "gm-pairing"
	// KindBskyRefresh is a Bluesky session's refresh token, exactly as received.
	KindBskyRefresh = "bsky-refresh"
	// KindSlackToken is a Slack `xoxc-` token, exactly as received.
	KindSlackToken = "slack-token"
	// KindCookies is a network's session cookies, in the network's order (Cookies), each its name
	// then its value exactly as the provider set it.
	KindCookies = "cookies"
	// The fixture network's kinds (internal/testconnector): a session the fake provider made, a
	// key and a secret registered, a pasted cookie, and a PIN guess.
	KindFixtureSession = "fixture-session"
	KindFixtureKey     = "fixture-key"
	KindFixtureSecret  = "fixture-secret"
	KindFixtureCookie  = "fixture-cookie"
	KindFixturePIN     = "fixture-pin"
	// KindFixtureDevice is a device the fixture registers after an install (3c-2b), as Meta's
	// encrypted-chat device.
	KindFixtureDevice = "fixture-device"
)

// Cookies lists, per network, the session cookies a `cookies` fingerprint names, in order.
// Cookies that rotate within a session or outlive it (datr, csrftoken, JSESSIONID, ct0) are left
// out, so the digest names the session, not the moment.
var Cookies = map[string][]string{
	"meta":      {"c_user", "xs"},
	"instagram": {"ds_user_id", "sessionid"},
	"gvoice":    {"SID", "HSID", "SSID", "APISID", "SAPISID"},
	"linkedin":  {"li_at"},
	"twitter":   {"auth_token"},
}

// Errors an encoding is refused with.
var (
	ErrKind          = errors.New("fingerprint: unknown kind")
	ErrValue         = errors.New("fingerprint: a value isn't in its kind's form")
	ErrMissingCookie = errors.New("fingerprint: a named session cookie is missing")
)

var networkForm = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// Digest is a fingerprint: SHA-256 of an encoding, as 64 lowercase hex characters.
type Digest string

var digestForm = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Valid says d is a digest's form.
func (d Digest) Valid() bool { return digestForm.MatchString(string(d)) }

// Bytes is the digest's 32 bytes (nil if it isn't valid).
func (d Digest) Bytes() []byte {
	if !d.Valid() {
		return nil
	}
	b, _ := hex.DecodeString(string(d))
	return b
}

func frame(out []byte, field []byte) []byte {
	out = binary.BigEndian.AppendUint32(out, uint32(len(field)))
	return append(out, field...)
}

// Encode is a fingerprint's encoding: the tag, a zero byte, the network, the kind and values.
func Encode(network, kind string, values ...[]byte) []byte {
	out := append([]byte(Tag), 0)
	out = frame(out, []byte(network))
	out = frame(out, []byte(kind))
	for _, v := range values {
		out = frame(out, v)
	}
	return out
}

func digest(network, kind string, values ...[]byte) (Digest, error) {
	if !networkForm.MatchString(network) {
		return "", fmt.Errorf("%w: network", ErrValue)
	}
	sum := sha256.Sum256(Encode(network, kind, values...))
	return Digest(hex.EncodeToString(sum[:])), nil
}

// WADevice is a WhatsApp device JID's fingerprint.
func WADevice(network, user, server string, agent uint8, device uint16) (Digest, error) {
	if user == "" || server == "" {
		return "", ErrValue
	}
	return digest(network, KindWADevice, []byte(user), []byte(server), []byte{agent},
		binary.BigEndian.AppendUint16(nil, device))
}

// SignalDevice is a Signal device's fingerprint: its ACI (16 bytes) and device ID.
func SignalDevice(network string, aci []byte, device uint32) (Digest, error) {
	if len(aci) != 16 {
		return "", ErrValue
	}
	return digest(network, KindSignalDevice, aci, binary.BigEndian.AppendUint32(nil, device))
}

// GMPairing is a Google Messages pairing's fingerprint: its pairing ID (16 bytes).
func GMPairing(network string, pairingID []byte) (Digest, error) {
	if len(pairingID) != 16 {
		return "", ErrValue
	}
	return digest(network, KindGMPairing, pairingID)
}

// Token is a token's fingerprint (bsky-refresh, slack-token, and the fixture's own kinds that
// name one value), exactly as received.
func Token(network, kind, token string) (Digest, error) {
	switch kind {
	case KindBskyRefresh, KindSlackToken, KindFixtureSession, KindFixtureKey, KindFixtureSecret,
		KindFixtureCookie, KindFixturePIN, KindFixtureDevice:
	default:
		return "", ErrKind
	}
	if token == "" {
		return "", ErrValue
	}
	return digest(network, kind, []byte(token))
}

// SessionCookies is a cookie session's fingerprint: the network's named cookies in its order,
// each its name and its value as the provider set it. A named cookie missing (or empty) fails
// before install.
func SessionCookies(network string, jar map[string]string) (Digest, error) {
	names, ok := Cookies[network]
	if !ok {
		return "", ErrKind
	}
	values := make([][]byte, 0, 2*len(names))
	for _, name := range names {
		v := jar[name]
		if v == "" {
			return "", fmt.Errorf("%w: %s", ErrMissingCookie, name)
		}
		values = append(values, []byte(name), []byte(v))
	}
	return digest(network, KindCookies, values...)
}
