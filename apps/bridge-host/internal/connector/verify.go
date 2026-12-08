package connector

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/crypto/blake2b"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/command"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/protocol"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/seal"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/store"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustclient"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// The one verifier at admission (ADR 0016 of the v2 repository, §7, phase 3 slice 3b). In core
// mode a bridge host takes nothing but a person's device's signed command with its Core grant,
// relayed by Messages' backend as one opaque payload (protocol.Command.Signed), and refuses by
// default: a kind this host doesn't list, a payload that isn't the kind's schema, a signature
// that isn't the binding's SK over the command's digest, a grant that isn't Core's for that
// digest (or, for typing and read state, the person's ambient grant), an epoch or key version
// that isn't the current one, an account that isn't the person's, a chat that isn't the
// account's or whose incarnation isn't current, a target that isn't in the chat, a sealed
// payload or attachment that isn't the one the command names. The grant's jti is redeemed and
// the command ID reserved with the command's digest in the transaction that stores it. The
// connector call is built from the verified command and the host's own state only: every other
// field of the relayed body (the gateway's notAfter, its command ID, user and login) is dropped.

// signedBody is what Command.Signed holds.
type signedBody struct {
	V       int            `json:"v"`
	Command string         `json:"command"`
	Sig     string         `json:"sig"`
	Grant   string         `json:"grant"`
	Sealed  *seal.Envelope `json:"sealed,omitempty"`
}

// maxSigned bounds the relayed payload: a 64 KiB sealed payload, base64url, and the rest.
const maxSigned = 128 << 10

// hostKinds are the kinds a host runs. Deny by default: a kind the encoding has that no host
// runs yet (login renewal, 3f's) is refused like an unknown one.
var hostKinds = map[string]string{
	command.KindSend:        protocol.CommandSend,
	command.KindEdit:        protocol.CommandEdit,
	command.KindReact:       protocol.CommandReact,
	command.KindUnreact:     protocol.CommandUnreact,
	command.KindRedact:      protocol.CommandRedact,
	command.KindRead:        protocol.CommandMarkRead,
	command.KindTyping:      protocol.CommandTyping,
	command.KindBackfill:    protocol.CommandBackfill,
	command.KindContacts:    protocol.CommandSyncContacts,
	command.KindChatStart:   protocol.CommandStartChat,
	command.KindConnect:     protocol.CommandLoginStart,
	command.KindLoginInput:  protocol.CommandLoginSubmit,
	command.KindLoginCancel: protocol.CommandLoginCancel,
	command.KindDisconnect:  protocol.CommandLogout,
	// The ledger commands (3c-2b): held to the targeting rule at admission and at the last check.
	command.KindLoginCleanup: protocol.CommandLoginCleanup,
	command.KindManualDone:   protocol.CommandManualDone,
}

// refusal is a signed command refused, with the reason logged on the host (a code, never a
// value) and only the status and error code told to the relay.
func refusal(ctx context.Context, status int, code, reason string) error {
	zerolog.Ctx(ctx).Info().Str("reason", reason).Int("status", status).Msg("Signed command refused")
	return &CommandError{Status: status, Code: code, Detail: reason}
}

func (c *Connector) now() time.Time {
	if f := c.clockOverride.Load(); f != nil {
		return (*f)()
	}
	if c.Clock != nil {
		return c.Clock()
	}
	return time.Now()
}

// trustState reads the deployment's trust files (Core's bridge JWKS, the issuer, `rep`, the
// bridge epoch) fresh, and checks the trust service's answer says the same epochs.
func (c *Connector) trustState(ctx context.Context, b *trustproto.HostBinding) (*trust.State, error) {
	state, err := trust.Read(c.TrustFiles)
	if err != nil {
		return nil, refusal(ctx, http.StatusServiceUnavailable, protocol.ErrTrustUnavailable, "trust_files")
	}
	if b.Iss != state.Iss || b.Rep != state.Rep || b.BridgeEpoch != state.BridgeEpoch {
		return nil, refusal(ctx, http.StatusServiceUnavailable, protocol.ErrTrustUnavailable, "trust_disagrees")
	}
	return state, nil
}

func (c *Connector) binding(ctx context.Context, userID string) (*trustproto.HostBinding, error) {
	b, err := c.Trust.Binding(ctx, userID)
	switch {
	case err == nil:
		return b, nil
	case errors.Is(err, trustclient.ErrUnbound):
		return nil, refusal(ctx, http.StatusForbidden, protocol.ErrUnbound, "unbound")
	default:
		return nil, refusal(ctx, http.StatusServiceUnavailable, protocol.ErrTrustUnavailable, "trust_unavailable")
	}
}

// RelayRef is how the host's log names a relayed command: the first 16 characters of the
// base64url SHA-256 of the relay's command ID, never the ID itself, so nothing a relay chose
// reaches the log as it was sent.
func RelayRef(relayedCommandID string) string {
	sum := sha256.Sum256([]byte(relayedCommandID))
	return command.Encode64(sum[:])[:16]
}

// submitSigned is Submit in core mode.
func (c *Connector) submitSigned(ctx context.Context, relayed *protocol.Command) error {
	// The log names the relayed command by RelayRef only (the server's own context names it by the
	// ID the relay sent).
	ctx = c.Log.With().Str("relay_ref", RelayRef(relayed.CommandID)).Logger().WithContext(ctx)
	if relayed.Type != protocol.CommandSigned || relayed.Signed == "" {
		return refusal(ctx, http.StatusForbidden, protocol.ErrInvalidCommand, "unsigned")
	}
	if len(relayed.Signed) > maxSigned {
		return refusal(ctx, http.StatusBadRequest, protocol.ErrInvalidCommand, "envelope")
	}
	var body signedBody
	if err := trust.Strict([]byte(relayed.Signed), &body); err != nil || body.V != 1 {
		return refusal(ctx, http.StatusBadRequest, protocol.ErrInvalidCommand, "envelope")
	}
	canonical, err := command.Decode64(body.Command)
	if err != nil {
		return refusal(ctx, http.StatusBadRequest, protocol.ErrInvalidCommand, "envelope")
	}
	cmd, err := command.Decode(canonical)
	switch {
	case errors.Is(err, command.ErrUnknownKind):
		return refusal(ctx, http.StatusBadRequest, protocol.ErrInvalidCommand, "kind")
	case errors.Is(err, command.ErrExtraField):
		return refusal(ctx, http.StatusBadRequest, protocol.ErrInvalidCommand, "extra_field")
	case err != nil:
		return refusal(ctx, http.StatusBadRequest, protocol.ErrInvalidCommand, "schema")
	}
	runType, listed := hostKinds[cmd.Kind]
	if !listed {
		return refusal(ctx, http.StatusBadRequest, protocol.ErrInvalidCommand, "kind")
	}
	ambient := command.Ambient(cmd.Kind)
	digest := command.Digest(canonical)
	digest64 := command.Encode64(digest)
	ctx = zerolog.Ctx(ctx).With().Str("signed_command_id", cmd.CommandID).Str("kind", cmd.Kind).Logger().WithContext(ctx)

	// A command ID seen before: the same command again is a repeat (the relay delivers at least
	// once), answered as stored and never run again; other contents under it are refused and
	// logged. An ambient command has no outcome a lost answer could cost, so even its repeat is
	// refused: its protection against replay is this, durable across restarts.
	if existing, err := c.Store.CommandDigest(ctx, cmd.CommandID); err == nil {
		switch {
		case ambient:
			return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "replay")
		case existing == digest64:
			zerolog.Ctx(ctx).Debug().Msg("Signed command repeated; already stored")
			return nil
		default:
			zerolog.Ctx(ctx).Warn().Msg("A command ID was used again with other contents; refused")
			return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "conflict")
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}

	b, err := c.binding(ctx, cmd.UserID)
	if err != nil {
		return err
	}
	state, err := c.trustState(ctx, b)
	if err != nil {
		return err
	}
	switch {
	case cmd.Iss != state.Iss:
		return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "iss")
	case cmd.Rep != state.Rep:
		return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "rep")
	case cmd.BridgeEpoch != state.BridgeEpoch:
		return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "bridge_epoch")
	case cmd.PinEpoch != b.PinEpoch:
		return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "pin_epoch")
	case cmd.KV != b.KV:
		return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "kv")
	}
	if !command.VerifySignature(b.SK, digest, body.Sig) {
		return refusal(ctx, http.StatusForbidden, protocol.ErrInvalidCommand, "signature")
	}
	// The grant: Core's, for this command's digest (or the person's ambient grant, whose ctx is
	// their binding's and whose jti the command names), for the binding's person, at the current
	// rep, and not past its exp, with no allowance after it.
	op, want := command.Op(cmd.Kind), digest64
	if ambient {
		want = command.AmbientContext(b.UserID, b.SK, b.KV)
	}
	now := c.now()
	grant, err := trust.VerifyGrant(state, body.Grant, op, want, now)
	if errors.Is(err, trust.ErrGrantExpired) {
		return refusal(ctx, http.StatusForbidden, protocol.ErrExpired, "expired")
	} else if err != nil {
		return refusal(ctx, http.StatusForbidden, protocol.ErrInvalidCommand, "grant")
	}
	switch {
	case grant.Sub != b.Sub:
		return refusal(ctx, http.StatusForbidden, protocol.ErrInvalidCommand, "sub")
	case grantExpired(now, grant.Exp):
		return refusal(ctx, http.StatusForbidden, protocol.ErrExpired, "expired")
	case ambient && cmd.Grant != grant.Jti:
		return refusal(ctx, http.StatusForbidden, protocol.ErrInvalidCommand, "grant")
	}

	run, err := c.connectorCommand(ctx, cmd, runType, &body, b, grant)
	if err != nil {
		return err
	}
	// The host's own state: the account is the person's, the chat the account's and at its
	// current incarnation, every target in the chat.
	if cmd.Chat != "" {
		n, retired, err := c.Store.Incarnation(ctx, cmd.Chat)
		if err != nil {
			return err
		}
		if n == 0 || retired || n != cmd.Incarnation {
			return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "incarnation")
		}
	}
	if err = c.Prepare(ctx, run); err != nil {
		var cmdErr *CommandError
		if errors.As(err, &cmdErr) {
			zerolog.Ctx(ctx).Info().Str("reason", "state").Str("code", cmdErr.Code).Msg("Signed command refused")
		}
		return err
	}
	if cmd.Kind == command.KindSend {
		if err = c.checkAttachments(ctx, run, cmd.Attachments); err != nil {
			return err
		}
	}

	outcome, err := c.Store.AdmitSigned(ctx, run, digest64, grant.Jti, grant.Exp, ambient)
	if err != nil {
		return err
	}
	switch outcome {
	case store.AdmitRepeat:
		return nil
	case store.AdmitConflict:
		zerolog.Ctx(ctx).Warn().Msg("A command ID was used again with other contents; refused")
		return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "conflict")
	case store.AdmitReplay:
		return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "replay")
	}
	c.wakeWorker()
	return nil
}

// connectorCommand is the command the connector runs: built from the verified command, the
// binding and the grant, and nothing the relay sent beside them.
func (c *Connector) connectorCommand(ctx context.Context, cmd *command.Command, runType string, body *signedBody,
	b *trustproto.HostBinding, grant *trust.Grant) (*protocol.Command, error) {
	run := &protocol.Command{
		CommandID: cmd.CommandID, Type: runType, UserID: cmd.UserID, LoginID: cmd.Account, PortalID: cmd.Chat,
		// Nothing runs after the grant's deadline (the relay's notAfter is dropped).
		NotAfter: grant.Exp * 1000,
		Admitted: &protocol.Admission{Kind: cmd.Kind, Iss: b.Iss, Sub: b.Sub, Rep: cmd.Rep, BridgeEpoch: cmd.BridgeEpoch,
			PinEpoch: cmd.PinEpoch, KV: cmd.KV, GrantExp: grant.Exp},
	}
	switch cmd.Kind {
	case command.KindSend, command.KindEdit:
		run.ClientMessageID, run.ReplyTo, run.TargetEventID = cmd.SendID, cmd.ReplyTo, cmd.Target
	case command.KindReact, command.KindUnreact:
		run.TargetEventID, run.Key = cmd.Target, cmd.Key
	case command.KindRedact:
		run.TargetEventID = cmd.Target
	case command.KindRead:
		run.UpToEventID = cmd.UpTo
	case command.KindTyping:
		run.Typing = cmd.Typing
	case command.KindBackfill:
		run.BeforeEventID, run.Limit = cmd.Before, int(cmd.Limit)
	case command.KindChatStart:
		run.RequestID, run.GhostID = cmd.Request, cmd.Ghost
	case command.KindConnect:
		// The connect command's own ID names the login (phase 3 plan, gap 6).
		run.LoginSessionID, run.Network, run.FlowID = cmd.CommandID, cmd.Network, cmd.Flow
	case command.KindLoginInput:
		run.LoginSessionID, run.Network, run.StepID = cmd.Session, cmd.Network, cmd.Step
	case command.KindLoginCancel:
		run.LoginSessionID, run.Network = cmd.Session, cmd.Network
	case command.KindLoginCleanup, command.KindManualDone:
		// The row and revision the command names, and nothing else: the cleanup is built from the
		// row's own stored identifiers and the host's material for it.
		run.Network, run.LedgerRow, run.LedgerRevision = cmd.Network, cmd.Row, cmd.Revision
	}
	if cmd.Network != "" && cmd.Network != c.Network {
		return nil, refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "network")
	}
	// The sealed payload travels beside the command and must be the one it names; a kind that
	// names none takes none.
	if cmd.Payload == "" {
		if body.Sealed != nil {
			return nil, refusal(ctx, http.StatusBadRequest, protocol.ErrInvalidCommand, "extra_field")
		}
		return run, nil
	}
	env := body.Sealed
	if env == nil {
		return nil, refusal(ctx, http.StatusBadRequest, protocol.ErrInvalidCommand, "payload")
	}
	keys := make([]command.EnvelopeKey, len(env.Keys))
	for i, k := range env.Keys {
		keys[i] = command.EnvelopeKey{KID: k.KID, SK: k.SK}
	}
	if command.SealedHash(env.V, env.Nonce, env.CT, keys) != cmd.Payload {
		return nil, refusal(ctx, http.StatusBadRequest, protocol.ErrInvalidCommand, "payload")
	}
	run.Sealed = env
	return run, nil
}

// checkAttachments checks a send's files are the ones it names, in order: the hash of each
// file's ciphertext as the host stores it (the person's own upload) is the command's.
func (c *Connector) checkAttachments(ctx context.Context, run *protocol.Command, hashes []string) error {
	var plain protocol.MessagePlaintext
	if err := c.openOutbound(run, run.UserID, run.ClientMessageID, &plain); err != nil {
		return err
	}
	if len(plain.Attachments) != len(hashes) {
		return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "attachment")
	}
	for i, att := range plain.Attachments {
		if c.Media == nil {
			return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "attachment")
		}
		f, err := c.Media.Open(att.MediaID, run.UserID)
		if err != nil {
			return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "attachment")
		}
		h, _ := blake2b.New256(nil)
		_, err = io.Copy(h, f)
		_ = f.Close()
		if err != nil || command.Encode64(h.Sum(nil)) != hashes[i] {
			return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, "attachment")
		}
	}
	return nil
}

// lastCheck is core mode's check just before a signed command runs: the binding again, the
// trust files' epochs and the binding's pin epoch and key version still the ones it was admitted
// under, and its grant's deadline not passed. Anything else never reaches the connector.
func (c *Connector) lastCheck(ctx context.Context, cmd *protocol.Command) error {
	a := cmd.Admitted
	if a == nil {
		return &CommandError{Status: http.StatusForbidden, Code: protocol.ErrInvalidCommand, Detail: "unsigned"}
	}
	b, err := c.Trust.Binding(ctx, cmd.UserID)
	switch {
	case errors.Is(err, trustclient.ErrUnbound):
		return &CommandError{Status: http.StatusForbidden, Code: protocol.ErrUnbound, Detail: "unbound"}
	case err != nil:
		return &CommandError{Status: http.StatusServiceUnavailable, Code: protocol.ErrTrustUnavailable, Detail: "trust_unavailable"}
	}
	state, err := trust.Read(c.TrustFiles)
	if err != nil || b.Iss != state.Iss || b.Rep != state.Rep || b.BridgeEpoch != state.BridgeEpoch {
		return &CommandError{Status: http.StatusServiceUnavailable, Code: protocol.ErrTrustUnavailable, Detail: "trust_files"}
	}
	if b.Sub != a.Sub || state.Rep != a.Rep || state.BridgeEpoch != a.BridgeEpoch || b.PinEpoch != a.PinEpoch || b.KV != a.KV {
		return &CommandError{Status: http.StatusConflict, Code: protocol.ErrInvalidCommand, Detail: "epoch"}
	}
	if grantExpired(c.now(), a.GrantExp) {
		return &CommandError{Status: http.StatusConflict, Code: protocol.ErrExpired, Detail: "expired"}
	}
	return nil
}

// grantExpired is a grant's exp reached: exp is exclusive (a grant is good only strictly before
// it, RFC 7519 §4.1.4), and a second's fraction past it counts, so a 60 s grant never runs at
// 60.9 s. No skew is allowed after it.
func grantExpired(now time.Time, exp int64) bool {
	return !now.Before(time.Unix(exp, 0))
}

// SetClock replaces the verifier's clock while the host runs (tests; nil goes back to Clock, or
// the time): safe against the gate's and the workers' reads, unlike setting Clock then.
func (c *Connector) SetClock(f func() time.Time) {
	if f == nil {
		c.clockOverride.Store(nil)
		return
	}
	c.clockOverride.Store(&f)
}
