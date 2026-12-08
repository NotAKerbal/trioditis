// Package command is the canonical bridge command (ADR 0016 of the v2 repository, §7, phase 3
// slice 3b): every effect a person's device asks of a bridge host, as one versioned schema per
// kind, encoded deterministically. The digest of the encoding is what the device's signing key
// (SK) signs and what the Core grant's `ctx` names, so the two can't disagree. The TypeScript
// (packages/crypto/src/command.ts) and the v2 shell's port (apps/shell/src/features/messages/
// native/keys/command.ts in the v2 repository) encode the same bytes, checked against
// packages/crypto/testdata/command-vectors.json, which this package's tests write and check.
//
// The encoding is trustproto's framing: each part a 4-byte big-endian length and its bytes. The
// parts are the domain, the kind, the schema version, then each field present as a name and a
// value, names in ascending byte order, each at most once. Every value is a string: UTF-8 text as
// it is, integers in decimal with no sign or leading zero, booleans `true` or `false`, hashes
// unpadded base64url, a list of hashes joined by commas. An optional field that is absent is left
// out (never written empty). Decoding takes exactly the canonical form and nothing else, so a
// command's bytes have one meaning, and a field the kind's schema doesn't list is refused.
package command

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/blake2b"
)

const (
	// Domain is the first part of every command.
	Domain = "trioditis/v1/bridge"
	// SignatureDomain frames what SK signs: the domain and the command's 32-byte digest.
	SignatureDomain = "trioditis/v1/bridge-command"
	// AmbientGrantDomain frames the `ctx` an ambient grant names: the binding's user ID, SK and
	// key version, so a grant is the person's own and lapses with their keys.
	AmbientGrantDomain = "trioditis/v1/bridge-grant/ambient"
	// SealedDomain frames the hash a command names of a sealed payload (an envelope's parts).
	SealedDomain = "trioditis/v1/bridge-sealed"
	// Version is the schema version every kind has now.
	Version = 1
	// MaxBytes bounds a command's encoding.
	MaxBytes = 8 << 10
	// MaxAttachments bounds a send's attachment hashes.
	MaxAttachments = 10
)

// Kinds. Each is its own schema; `read` and `typing` ride the ambient grant, the rest a grant
// of their own whose `op` is the kind.
const (
	KindSend        = "send"
	KindEdit        = "edit"
	KindReact       = "react"
	KindUnreact     = "unreact"
	KindRedact      = "redact"
	KindRead        = "read"
	KindTyping      = "typing"
	KindBackfill    = "backfill"
	KindContacts    = "contacts"
	KindChatStart   = "chatStart"
	KindConnect     = "connect"
	KindLoginInput  = "loginInput"
	KindLoginRenew  = "loginRenew"
	KindLoginCancel = "loginCancel"
	KindDisconnect  = "disconnect"
	// The ledger commands (3c-2b): a cleanup of a provider-state ledger row, and the person's word
	// that they removed what a row warned about themselves. Each names a row's ID and revision and
	// nothing else to act on (the cleanup is built from the row's own stored identifiers and the
	// host's material for it, never from the command), and both ride the `cleanup` grant.
	KindLoginCleanup = "loginCleanup"
	KindManualDone   = "manualDone"
)

// OpAmbient is the ambient grant's `op`.
const OpAmbient = "ambient"

// OpCleanup is the grant `op` both ledger commands need (gap 11: `manualDone`, which changes only
// the ledger, rides the cleanup grant too). No other kind's grant is accepted for them.
const OpCleanup = "cleanup"

// Ledger says a kind is a ledger command, held to the targeting rule (3c-2b).
func Ledger(kind string) bool { return kind == KindLoginCleanup || kind == KindManualDone }

// Errors Decode and Encode end with. Each wraps ErrInvalid.
var (
	ErrInvalid     = errors.New("command: invalid")
	ErrUnknownKind = fmt.Errorf("%w: unknown kind", ErrInvalid)
	ErrExtraField  = fmt.Errorf("%w: a field the kind doesn't have", ErrInvalid)
	ErrSchema      = fmt.Errorf("%w: not the kind's schema", ErrInvalid)
)

type fieldType int

const (
	tInt fieldType = iota
	tID
	tToken
	tUser
	tIss
	tHash
	tHashes
	tKey
	tBool
	tNetwork
	// tRow is a ledger row's ID: 32 lowercase hexadecimal characters.
	tRow
)

type field struct {
	name     string
	typ      fieldType
	optional bool
	// min and max bound an integer (max 0: up to maxInt).
	min, max int64
}

var common = []field{
	{name: "bridgeEpoch", typ: tInt, min: 1},
	{name: "commandId", typ: tToken},
	{name: "iss", typ: tIss},
	{name: "kv", typ: tInt, min: 1},
	{name: "pinEpoch", typ: tInt, min: 1},
	{name: "rep", typ: tInt, min: 1},
	{name: "userId", typ: tUser},
}

var (
	account     = field{name: "account", typ: tID}
	chat        = field{name: "chat", typ: tID}
	incarnation = field{name: "incarnation", typ: tInt, min: 1}
	target      = field{name: "target", typ: tID}
	payload     = field{name: "payload", typ: tHash}
	network     = field{name: "network", typ: tNetwork}
	session     = field{name: "session", typ: tToken}
	inChat      = []field{account, chat, incarnation}
	ledgerRow   = []field{network, {name: "row", typ: tRow}, {name: "revision", typ: tInt, min: 1}}
)

// schemas lists each kind's own fields (the common ones are every kind's).
var schemas = map[string][]field{
	KindSend: append(slices.Clone(inChat),
		field{name: "sendId", typ: tToken}, payload,
		field{name: "replyTo", typ: tID, optional: true},
		field{name: "attachments", typ: tHashes, optional: true}),
	KindEdit:    append(slices.Clone(inChat), target, field{name: "sendId", typ: tToken}, payload),
	KindReact:   append(slices.Clone(inChat), target, field{name: "key", typ: tKey}),
	KindUnreact: append(slices.Clone(inChat), target, field{name: "key", typ: tKey}),
	KindRedact:  append(slices.Clone(inChat), target),
	KindRead:    append(slices.Clone(inChat), field{name: "upTo", typ: tID}, field{name: "grant", typ: tToken}),
	KindTyping:  append(slices.Clone(inChat), field{name: "typing", typ: tBool}, field{name: "grant", typ: tToken}),
	KindBackfill: append(slices.Clone(inChat), field{name: "limit", typ: tInt, min: 1, max: 500},
		field{name: "before", typ: tID, optional: true}),
	KindContacts: {account},
	KindChatStart: {account, field{name: "request", typ: tToken},
		field{name: "ghost", typ: tID, optional: true}, field{name: "payload", typ: tHash, optional: true}},
	KindConnect:     {network, field{name: "flow", typ: tID, optional: true}},
	KindLoginInput:  {network, session, field{name: "step", typ: tID}, payload},
	KindLoginRenew:  {network, session},
	KindLoginCancel: {network, session},
	KindDisconnect:  {account},
	// The ledger commands name a row on a network at a revision, nothing more (3c-2b).
	KindLoginCleanup: ledgerRow,
	KindManualDone:   ledgerRow,
}

// Kinds lists every kind, sorted.
func Kinds() []string {
	out := make([]string, 0, len(schemas))
	for k := range schemas {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Ambient says a kind rides the ambient grant (typing and read state only).
func Ambient(kind string) bool { return kind == KindRead || kind == KindTyping }

// Op is the grant `op` a command of this kind needs.
func Op(kind string) string {
	if Ambient(kind) {
		return OpAmbient
	}
	if Ledger(kind) {
		return OpCleanup
	}
	return kind
}

// Command is a decoded command. Which fields are set depends on Kind; an unset optional string
// is empty, an unset optional integer 0.
type Command struct {
	Kind    string
	Version int64

	Iss         string
	Rep         int64
	BridgeEpoch int64
	PinEpoch    int64
	UserID      string
	KV          int64
	CommandID   string

	Account     string
	Chat        string
	Incarnation int64
	SendID      string
	ReplyTo     string
	Payload     string
	Attachments []string
	Target      string
	Key         string
	UpTo        string
	Grant       string
	Typing      bool
	Limit       int64
	Before      string
	Request     string
	Ghost       string
	Network     string
	Flow        string
	Session     string
	Step        string
	// Row and Revision name a ledger row (the ledger commands').
	Row      string
	Revision int64
}

// values is the command's fields by name, as encoded; an optional field left unset is absent.
func (c *Command) values() map[string]string {
	itoa := func(n int64) string { return strconv.FormatInt(n, 10) }
	v := map[string]string{
		"bridgeEpoch": itoa(c.BridgeEpoch), "commandId": c.CommandID, "iss": c.Iss, "kv": itoa(c.KV),
		"pinEpoch": itoa(c.PinEpoch), "rep": itoa(c.Rep), "userId": c.UserID,
	}
	set := func(name, value string) {
		if value != "" {
			v[name] = value
		}
	}
	set("account", c.Account)
	set("chat", c.Chat)
	if c.Incarnation != 0 {
		v["incarnation"] = itoa(c.Incarnation)
	}
	set("sendId", c.SendID)
	set("replyTo", c.ReplyTo)
	set("payload", c.Payload)
	if len(c.Attachments) > 0 {
		v["attachments"] = strings.Join(c.Attachments, ",")
	}
	set("target", c.Target)
	set("key", c.Key)
	set("upTo", c.UpTo)
	set("grant", c.Grant)
	if c.Kind == KindTyping {
		v["typing"] = strconv.FormatBool(c.Typing)
	}
	if c.Limit != 0 {
		v["limit"] = itoa(c.Limit)
	}
	set("before", c.Before)
	set("request", c.Request)
	set("ghost", c.Ghost)
	set("network", c.Network)
	set("flow", c.Flow)
	set("session", c.Session)
	set("step", c.Step)
	set("row", c.Row)
	if c.Revision != 0 {
		v["revision"] = itoa(c.Revision)
	}
	return v
}

// Encode is the command's canonical bytes. It refuses a command that isn't its kind's schema.
func Encode(c *Command) ([]byte, error) {
	fields, ok := schemas[c.Kind]
	if !ok {
		return nil, ErrUnknownKind
	}
	if c.Version != Version {
		return nil, fmt.Errorf("%w: version", ErrSchema)
	}
	values := c.values()
	allowed := map[string]field{}
	for _, f := range append(slices.Clone(common), fields...) {
		allowed[f.name] = f
	}
	for name := range values {
		if _, ok := allowed[name]; !ok {
			return nil, fmt.Errorf("%w: %s", ErrExtraField, name)
		}
	}
	if err := check(c.Kind, allowed, values); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	slices.Sort(names)
	parts := [][]byte{[]byte(Domain), []byte(c.Kind), []byte(strconv.Itoa(Version))}
	for _, name := range names {
		parts = append(parts, []byte(name), []byte(values[name]))
	}
	out := Frame(parts...)
	if len(out) > MaxBytes {
		return nil, fmt.Errorf("%w: too long", ErrSchema)
	}
	return out, nil
}

// Decode reads a command's canonical bytes, and only those: the domain, a listed kind, its
// schema version, each field of the kind's schema once, in ascending order, with a valid value,
// every required field present and nothing else.
func Decode(data []byte) (*Command, error) {
	if len(data) > MaxBytes {
		return nil, fmt.Errorf("%w: too long", ErrSchema)
	}
	parts, err := unframe(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSchema, err)
	}
	if len(parts) < 3 || string(parts[0]) != Domain {
		return nil, fmt.Errorf("%w: not a command", ErrSchema)
	}
	kind := string(parts[1])
	fields, ok := schemas[kind]
	if !ok {
		return nil, ErrUnknownKind
	}
	if string(parts[2]) != strconv.Itoa(Version) {
		return nil, fmt.Errorf("%w: version", ErrSchema)
	}
	if (len(parts)-3)%2 != 0 {
		return nil, fmt.Errorf("%w: a name without a value", ErrSchema)
	}
	allowed := map[string]field{}
	for _, f := range append(slices.Clone(common), fields...) {
		allowed[f.name] = f
	}
	values := map[string]string{}
	last := ""
	for i := 3; i < len(parts); i += 2 {
		name, value := string(parts[i]), string(parts[i+1])
		if _, ok := allowed[name]; !ok {
			return nil, fmt.Errorf("%w: %q", ErrExtraField, name)
		}
		if i > 3 && name <= last {
			return nil, fmt.Errorf("%w: fields out of order or repeated", ErrSchema)
		}
		last = name
		values[name] = value
	}
	if err := check(kind, allowed, values); err != nil {
		return nil, err
	}
	c := &Command{Kind: kind, Version: Version}
	num := func(name string) int64 {
		n, _ := strconv.ParseInt(values[name], 10, 64)
		return n
	}
	c.Iss, c.UserID, c.CommandID = values["iss"], values["userId"], values["commandId"]
	c.Rep, c.BridgeEpoch, c.PinEpoch, c.KV = num("rep"), num("bridgeEpoch"), num("pinEpoch"), num("kv")
	c.Account, c.Chat, c.Incarnation = values["account"], values["chat"], num("incarnation")
	c.SendID, c.ReplyTo, c.Payload = values["sendId"], values["replyTo"], values["payload"]
	if a := values["attachments"]; a != "" {
		c.Attachments = strings.Split(a, ",")
	}
	c.Target, c.Key, c.UpTo, c.Grant = values["target"], values["key"], values["upTo"], values["grant"]
	c.Typing = values["typing"] == "true"
	c.Limit, c.Before = num("limit"), values["before"]
	c.Request, c.Ghost = values["request"], values["ghost"]
	c.Network, c.Flow, c.Session, c.Step = values["network"], values["flow"], values["session"], values["step"]
	c.Row, c.Revision = values["row"], num("revision")
	return c, nil
}

var (
	intForm     = regexp.MustCompile(`^(0|[1-9][0-9]{0,15})$`)
	tokenForm   = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)
	userForm    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	issForm     = regexp.MustCompile(`^https?://[A-Za-z0-9.-]+(:[0-9]{1,5})?$`)
	hashForm    = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	networkForm = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	// idForm is a bridge-assigned ID (an opaque chat or account ID, an event ID, a step ID):
	// printable ASCII without spaces or commas.
	idForm  = regexp.MustCompile(`^[\x21-\x2b\x2d-\x7e]{1,256}$`)
	rowForm = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// check validates every value against its field, and every required field's presence.
func check(kind string, allowed map[string]field, values map[string]string) error {
	for name, f := range allowed {
		value, present := values[name]
		if !present {
			if !f.optional {
				return fmt.Errorf("%w: %s is required", ErrSchema, name)
			}
			continue
		}
		if !valid(f, value) {
			return fmt.Errorf("%w: %s", ErrSchema, name)
		}
	}
	if kind == KindChatStart && (values["ghost"] == "") == (values["payload"] == "") {
		return fmt.Errorf("%w: a chat start names a contact or a sealed identifier, not both", ErrSchema)
	}
	return nil
}

func valid(f field, value string) bool {
	switch f.typ {
	case tInt:
		if !intForm.MatchString(value) {
			return false
		}
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n < f.min || n > 1<<53-1 || (f.max != 0 && n > f.max) {
			return false
		}
		return true
	case tID:
		return idForm.MatchString(value)
	case tToken:
		return tokenForm.MatchString(value)
	case tUser:
		return userForm.MatchString(value)
	case tIss:
		return issForm.MatchString(value)
	case tHash:
		return hashForm.MatchString(value)
	case tHashes:
		list := strings.Split(value, ",")
		if len(list) > MaxAttachments {
			return false
		}
		for _, h := range list {
			if !hashForm.MatchString(h) {
				return false
			}
		}
		return true
	case tKey:
		// A reaction key: an emoji or a short text, valid UTF-8 with no control characters.
		if value == "" || len(value) > 64 || !utf8.ValidString(value) {
			return false
		}
		for _, r := range value {
			if unicode.IsControl(r) {
				return false
			}
		}
		return true
	case tBool:
		return value == "true" || value == "false"
	case tNetwork:
		return networkForm.MatchString(value)
	case tRow:
		return rowForm.MatchString(value)
	}
	return false
}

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

func unframe(data []byte) ([][]byte, error) {
	var parts [][]byte
	for len(data) > 0 {
		if len(data) < 4 {
			return nil, errors.New("a cut-off length")
		}
		n := binary.BigEndian.Uint32(data)
		data = data[4:]
		if uint64(n) > uint64(len(data)) {
			return nil, errors.New("a part longer than what is left")
		}
		parts = append(parts, data[:n])
		data = data[n:]
	}
	return parts, nil
}

// Encode64 is unpadded base64url.
func Encode64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

var b64url = regexp.MustCompile(`^[A-Za-z0-9_-]*$`)

// Decode64 reads unpadded base64url and nothing else.
func Decode64(s string) ([]byte, error) {
	if !b64url.MatchString(s) {
		return nil, errors.New("command: not unpadded base64url")
	}
	return base64.RawURLEncoding.DecodeString(s)
}

// Digest is BLAKE2b-256 of a command's canonical bytes.
func Digest(canonical []byte) []byte {
	sum := blake2b.Sum256(canonical)
	return sum[:]
}

// Context is the `ctx` a command's own grant names: its digest, base64url.
func Context(canonical []byte) string { return Encode64(Digest(canonical)) }

// SignatureMessage is what SK signs for a command: the signature domain and its digest, framed.
// The key worker signs only this, from a digest (never a command it would have to read).
func SignatureMessage(digest []byte) []byte {
	return Frame([]byte(SignatureDomain), digest)
}

// Sign is SK's signature over a command's digest.
func Sign(sk ed25519.PrivateKey, digest []byte) string {
	return Encode64(ed25519.Sign(sk, SignatureMessage(digest)))
}

// VerifySignature checks SK's signature (base64url) over a digest with SK's public half
// (base64url).
func VerifySignature(skPublic string, digest []byte, signature string) bool {
	pub, err := Decode64(skPublic)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return false
	}
	sig, err := Decode64(signature)
	if err != nil || len(sig) != ed25519.SignatureSize || len(digest) != 32 {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(pub), SignatureMessage(digest), sig)
}

func hash(parts ...string) string {
	b := make([][]byte, len(parts))
	for i, p := range parts {
		b[i] = []byte(p)
	}
	sum := blake2b.Sum256(Frame(b...))
	return Encode64(sum[:])
}

// AmbientContext is the `ctx` of a person's ambient grant: the hash of their binding's user ID,
// SK and key version.
func AmbientContext(userID, sk string, kv int64) string {
	return hash(AmbientGrantDomain, userID, sk, strconv.FormatInt(kv, 10))
}

// EnvelopeKey is one recipient of a sealed envelope (seal.EnvelopeKey's fields).
type EnvelopeKey struct{ KID, SK string }

// SealedHash is the hash a command names of the sealed payload that travels beside it: the
// envelope's version, nonce, ciphertext and each recipient's key ID and sealed key, in order.
func SealedHash(v int, nonce, ct string, keys []EnvelopeKey) string {
	parts := []string{SealedDomain, strconv.Itoa(v), nonce, ct}
	for _, k := range keys {
		parts = append(parts, k.KID, k.SK)
	}
	return hash(parts...)
}

// MediaHash is the hash a send names of an attachment: BLAKE2b-256 of its ciphertext as stored.
func MediaHash(ciphertext []byte) string {
	sum := blake2b.Sum256(ciphertext)
	return Encode64(sum[:])
}
