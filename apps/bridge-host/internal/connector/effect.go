package connector

import (
	"context"
	"errors"
	"sync"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/effect"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ids"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ledger"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/protocol"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/store"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustclient"
)

// The connector's side of the effect gate (ADR 0016 of the v2 repository, phase 3 slice 3c):
// each command's connector work runs under its permit; the gate's Authority is the trust
// service and the trust files, read fresh; its Crossings are the store's crossing records.

// legacyKinds maps a relayed command's type to the signed kind a permit names (a host not in
// core mode, whose commands aren't signed).
var legacyKinds = map[string]string{
	protocol.CommandSend: "send", protocol.CommandEdit: "edit", protocol.CommandReact: "react",
	protocol.CommandUnreact: "unreact", protocol.CommandRedact: "redact", protocol.CommandMarkRead: "read",
	protocol.CommandTyping: "typing", protocol.CommandBackfill: "backfill", protocol.CommandSyncContacts: "contacts",
	protocol.CommandStartChat: "chatStart", protocol.CommandLoginStart: "connect", protocol.CommandLoginSubmit: "loginInput",
	protocol.CommandLoginCancel: "loginCancel", protocol.CommandLogout: "disconnect",
}

// permitFor is the permit a command's connector work runs under: from what it was admitted
// under (core mode), or, for an unsigned command, its type alone (legacy mode checks no
// permit's epochs).
func permitFor(cmd *protocol.Command) *effect.Permit {
	p := &effect.Permit{
		CommandID: cmd.CommandID, UserID: cmd.UserID, Account: cmd.LoginID, LoginSession: cmd.LoginSessionID,
		Kind: legacyKinds[cmd.Type],
	}
	if cmd.Type == protocol.CommandSend || cmd.Type == protocol.CommandEdit {
		p.SendID = cmd.ClientMessageID
	}
	p.LedgerRow = cmd.LedgerRow
	if a := cmd.Admitted; a != nil {
		p.Kind, p.Iss, p.Sub = a.Kind, a.Iss, a.Sub
		p.Rep, p.BridgeEpoch, p.PinEpoch, p.KV, p.GrantExp = a.Rep, a.BridgeEpoch, a.PinEpoch, a.KV, a.GrantExp
	} else if cmd.NotAfter > 0 {
		p.GrantExp = (cmd.NotAfter + 999) / 1000
	}
	return p
}

// accountPermit is a command's permit with the account it acts for as the network's login ID
// (what the account's reads, its fence scope and its ledger rows name), not the opaque one.
func accountPermit(cmd *protocol.Command, t *target) *effect.Permit {
	p := permitFor(cmd)
	if t != nil && t.login != nil {
		p.Account = string(t.login.ID)
	}
	return p
}

// atGate says sends' deadlines and outcomes are decided at the provider boundary: core mode, on
// a network whose every submission point passes the gate. Elsewhere upstream's hand-off margins
// and outcomes stand (gap 3): an ungated network has no point where a later check can run.
func (c *Connector) atGate() bool { return c.Trust != nil && c.Gated }

// ephemeral holds the permits of read marks and typing while bridgev2 handles them: an
// ephemeral event has no ID, so the gate's resolver finds its permit by the event itself.
type ephemeralPermits struct{ m sync.Map } // *event.Event → *effect.Permit

// ResolvePermit is the gate's resolver: the permit of the Matrix event bridgev2's handler
// context carries, if it is one of this connector's commands.
func (c *Connector) ResolvePermit(ctx context.Context) *effect.Permit {
	evt := bridgev2.GetMatrixEventFromContext(ctx)
	if evt == nil {
		return nil
	}
	if raw, ok := c.ephemeral.m.Load(evt); ok {
		return raw.(*effect.Permit)
	}
	if evt.ID == "" {
		return nil
	}
	raw, ok := c.pending.Load(evt.ID)
	if !ok {
		return nil
	}
	pending := raw.(*pendingCommand)
	if c.atGate() {
		// An attempt the host has already settled (failed as never crossed, or given up on)
		// has no permit left: whatever of it still runs is refused (3c review repair).
		pending.lock.Lock()
		done := pending.settled || pending.timedOut
		pending.lock.Unlock()
		if done {
			return nil
		}
	}
	return pending.permit
}

// sendEventID is a send's Matrix event: at the gate, the attempt's own (its command's), so a
// stalled attempt never shares an event, a pending entry or a permit with a later attempt at
// the same sendId; elsewhere upstream's, derived from the client's ID.
func (c *Connector) sendEventID(cmd *protocol.Command) id.EventID {
	if c.atGate() {
		return ids.AttemptEventID(cmd.UserID, cmd.ClientMessageID, cmd.CommandID)
	}
	return ids.OutgoingEventID(cmd.UserID, cmd.ClientMessageID)
}

// queueEphemeral hands bridgev2 a read mark or typing with its permit, for as long as bridgev2
// handles it (synchronously: PortalEventBuffer 0). One it backgrounds loses its permit when
// this returns, and its effect is refused.
func (c *Connector) queueEphemeral(evt *event.Event, p *effect.Permit) {
	c.ephemeral.m.Store(evt, p)
	defer c.ephemeral.m.Delete(evt)
	c.Bridge.QueueMatrixEvent(c.Bridge.BackgroundCtx, evt)
}

// Authority is the gate's source of truth in core mode: the person's binding and the network's
// fence from the trust service in one uncached call, and the trust files, which must agree.
type Authority struct {
	Client  TrustCheck
	Files   string
	Network string
	// HostRow is the ledger row the host's database names for an account, where installs pass
	// the ledger (core mode on a gated network; nil elsewhere): an account's own session is then
	// fenced until both its stores agree (3c-2).
	HostRow func(ctx context.Context, loginID string) (string, error)
}

func (a *Authority) State(ctx context.Context, userID, loginID, commandID string) (*effect.TrustState, error) {
	if a.HostRow == nil {
		loginID = ""
	}
	b, err := a.Client.BindingQuery(ctx, userID, a.Network, loginID)
	switch {
	case errors.Is(err, trustclient.ErrUnbound):
		return nil, effect.ErrUnbound
	case err != nil:
		return nil, effect.ErrTrustUnavailable
	}
	state, err := trust.Read(a.Files)
	if err != nil || b.Iss != state.Iss || b.Rep != state.Rep || b.BridgeEpoch != state.BridgeEpoch {
		return nil, effect.ErrTrustUnavailable
	}
	if loginID != "" {
		// Both stores agree: the host's row names the account pointer's installed row, and no
		// row is installing for the account (the freeze). Anything else acts for no one.
		host, err := a.HostRow(ctx, loginID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil, effect.ErrLedger
		case err != nil:
			return nil, effect.ErrTrustUnavailable
		case b.Account != nil && b.Account.Disconnecting != "":
			// A disconnect is under way: only its own command's effects (its logout) pass, for
			// the row it captured.
			if commandID == "" || b.Account.DisconnectingCommand != commandID || b.Account.Disconnecting != host {
				return nil, effect.ErrLedger
			}
		case b.Account == nil || b.Account.Installing || b.Account.Row == "" || b.Account.Row != host:
			return nil, effect.ErrLedger
		}
	}
	return &effect.TrustState{Iss: state.Iss, Sub: b.Sub, Rep: state.Rep, BridgeEpoch: state.BridgeEpoch,
		PinEpoch: b.PinEpoch, KV: b.KV, Fenced: b.Fenced}, nil
}

// crossings is the gate's Crossings over the store.
type crossings struct{ c *Connector }

func (x crossings) Cross(ctx context.Context, p *effect.Permit) error {
	if !x.c.atGate() {
		// Upstream's outcomes stand; there is nothing for a record to decide.
		return nil
	}
	err := x.c.Store.Cross(ctx, p.UserID, p.SendID, p.CommandID)
	if err != nil && !errors.Is(err, store.ErrAttempt) {
		x.c.Log.Warn().Str("error_type", errorType(err)).Msg("Writing a send's crossing record failed; refused")
	}
	return err
}

func (x crossings) Crossed(ctx context.Context, userID, sendID, commandID string) (bool, error) {
	return x.c.Store.CrossedBy(ctx, userID, sendID, commandID)
}

// GateConfig is the host's policy for the process's gate.
func (c *Connector) GateConfig() effect.Config {
	cfg := effect.Config{Crossings: crossings{c}, Resolve: c.ResolvePermit, Log: c.Log, Now: c.now}
	if c.Trust != nil {
		a := &Authority{Client: c.Trust, Files: c.TrustFiles, Network: c.Network}
		if c.atGate() {
			// The provider-state ledger (3c-2): login effects recorded and crossed, and accounts
			// fenced until both stores agree.
			a.HostRow = func(ctx context.Context, loginID string) (string, error) {
				return c.Store.LedgerRow(ctx, c.Network, loginID, store.LedgerKindAccount)
			}
			cfg.Logins = ledger.Process()
			// A cleanup's effects pass only under its own crossing record, read fresh (3c-2b).
			cfg.Cleanups = ledger.GateCleanups(c.Trust)
		}
		cfg.Authority = a
	}
	return cfg
}

// gateCode is the protocol code for an effect the gate refused before it crossed.
func gateCode(err error) string {
	switch effect.CodeOf(err) {
	case effect.CodeExpired:
		return protocol.ErrExpired
	case "":
		return ""
	default:
		return protocol.ErrNotConnected
	}
}

// grantPast is a core-mode deadline (the grant's exp, as notAfter in milliseconds) reached:
// exclusive, as the gate compares it.
func (c *Connector) grantPast(notAfter int64) bool {
	return notAfter > 0 && !c.now().Before(time.UnixMilli(notAfter))
}

// sendPast is a send's deadline passed before its hand-off: at the gate, the grant's own exp;
// elsewhere upstream's HandoffMargin before it.
func (c *Connector) sendPast(notAfter int64) bool {
	if c.atGate() {
		return c.grantPast(notAfter)
	}
	return pastDeadline(notAfter)
}

// sendIDFree is admission's check of a send's sendId at the gate (gap 4): free, or held by a
// send that never crossed and failed (it may go again), or by this very command. A send that
// crossed (sent, unknown, or a crossing record set) is refused, and so is one still in flight
// under another command: one sendId sends once.
func (c *Connector) sendIDFree(ctx context.Context, cmd *protocol.Command) error {
	existing, err := c.Store.GetOutgoing(ctx, cmd.UserID, cmd.ClientMessageID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return err
	case existing.LegacyAttempt():
		// Recorded before attempts existed: it may have reached the network (review repair).
		return conflict(protocol.ErrInvalidCommand, "the send predates send attempts; a new attempt needs a new sendId")
	case existing.CommandID == cmd.CommandID:
		return nil
	case existing.Crossed || existing.Status == protocol.StatusSent || existing.Status == protocol.StatusUnknown:
		return conflict(protocol.ErrInvalidCommand, "the send may have reached the network; a new attempt needs a new sendId")
	case existing.Status == protocol.StatusSubmitted:
		return conflict(protocol.ErrInvalidCommand, "the send is already under way")
	}
	return nil
}

// recordRetake makes a new attempt at a send that never crossed: its row is this command's,
// submitted again, with its status event.
func (c *Connector) recordRetake(ctx context.Context, o *owner, out *store.Outgoing) error {
	evt := &protocol.Event{
		Type: protocol.EventSendStatus, UserID: o.userID, LoginID: o.loginID,
		ClientMessageID: out.ClientMessageID, Status: out.Status, At: time.Now().UnixMilli(),
	}
	err := c.Store.Txn(ctx, func(ctx context.Context) error {
		if err := c.Store.RetakeOutgoing(ctx, out.UserID, out.ClientMessageID, out.CommandID, out.LoginID, out.EventID); err != nil {
			return err
		}
		return c.Store.Append(ctx, evt)
	})
	if err == nil {
		c.Notify()
		c.logSendStatus(out)
	}
	return err
}

// logSendStatus logs a send's new status by its event ID (a hash), with its code: IDs and codes
// only, never content.
func (c *Connector) logSendStatus(out *store.Outgoing) {
	c.Log.Info().Stringer("event_id", ids.OutgoingEventID(out.UserID, out.ClientMessageID)).
		Str("command_id", out.CommandID).Str("status", out.Status).Str("code", out.Error).Msg("Send status")
}

// recordUncrossed settles a submitted send only if it never crossed, with its status event; it
// returns false, recording nothing, when its crossing record is set.
func (c *Connector) recordUncrossed(ctx context.Context, o *owner, out *store.Outgoing) (bool, error) {
	evt := &protocol.Event{
		Type: protocol.EventSendStatus, UserID: o.userID, LoginID: o.loginID,
		ClientMessageID: out.ClientMessageID, Status: out.Status, Error: out.Error, At: time.Now().UnixMilli(),
	}
	settled := false
	err := c.Store.Txn(ctx, func(ctx context.Context) error {
		ok, err := c.Store.SettleUncrossed(ctx, out.UserID, out.ClientMessageID, out.CommandID, out.Status, out.Error)
		if err != nil || !ok {
			return err
		}
		settled = true
		return c.Store.Append(ctx, evt)
	})
	if err == nil && settled {
		c.Notify()
		c.logSendStatus(out)
	}
	return settled, err
}

// retakable says an attempt at a send failed and never crossed, so a later attempt (another
// command) may take its sendId: at the gate only, and never a send from before attempts existed.
func (c *Connector) retakable(o *store.Outgoing) bool {
	return c.atGate() && !o.LegacyAttempt() && !o.Crossed && o.Status == protocol.StatusFailed
}

// recordRestoredAttempt makes a restored queue's attempt the send's, unknown and possibly crossed
// (SettleRestored), with its status event.
func (c *Connector) recordRestoredAttempt(ctx context.Context, o *owner, cmd *protocol.Command) error {
	evt := &protocol.Event{
		Type: protocol.EventSendStatus, UserID: o.userID, LoginID: o.loginID,
		ClientMessageID: cmd.ClientMessageID, Status: protocol.StatusUnknown, At: time.Now().UnixMilli(),
	}
	err := c.Store.Txn(ctx, func(ctx context.Context) error {
		if err := c.Store.AdoptUnknown(ctx, cmd.UserID, cmd.ClientMessageID, cmd.CommandID); err != nil {
			return err
		}
		return c.Store.Append(ctx, evt)
	})
	if errors.Is(err, store.ErrAttempt) {
		return nil // taken meanwhile: its status stands
	}
	if err == nil {
		c.Notify()
	}
	return err
}

// recordTakenFailure records that an attempt failed before it took the send from an earlier
// attempt that failed and never crossed: the row becomes this attempt's, still failed, with its
// status event, in one transaction. A row taken meanwhile (or no longer retakable) keeps its own
// status.
func (c *Connector) recordTakenFailure(ctx context.Context, o *owner, cmd *protocol.Command, code string) error {
	evt := &protocol.Event{
		Type: protocol.EventSendStatus, UserID: o.userID, LoginID: o.loginID,
		ClientMessageID: cmd.ClientMessageID, Status: protocol.StatusFailed, Error: code, At: time.Now().UnixMilli(),
	}
	err := c.Store.Txn(ctx, func(ctx context.Context) error {
		if err := c.Store.TakeFailed(ctx, cmd.UserID, cmd.ClientMessageID, cmd.CommandID, code); err != nil {
			return err
		}
		return c.Store.Append(ctx, evt)
	})
	if errors.Is(err, store.ErrAttempt) {
		return nil
	}
	if err == nil {
		c.Notify()
		c.logSendStatus(&store.Outgoing{UserID: cmd.UserID, ClientMessageID: cmd.ClientMessageID, CommandID: cmd.CommandID,
			Status: protocol.StatusFailed, Error: code})
	}
	return err
}
