package trustproto

import "slices"

// The provider-state ledger's wire formats (ADR 0016 of the v2 repository, phase 3 slice 3c-2):
// what a bridge host writes to the trust service's ledger routes and reads back. The trust
// service (internal/trust) keeps the rows; these are their shapes.

// Row states.
const (
	LedgerOpen           = "open"
	LedgerCrossed        = "crossed"
	LedgerInstalling     = "installing"
	LedgerInstalled      = "installed"
	LedgerFailed         = "failed"
	LedgerUnknown        = "unknown"
	LedgerCleaned        = "cleaned"
	LedgerSuperseded     = "superseded"
	LedgerReleased       = "released"
	LedgerCleanupCrossed = "cleanup-crossed"
	LedgerAbsent         = "absent"
	LedgerManualDone     = "manual-done"
	// LedgerDisconnecting is a disconnect's durable intent: recorded before the provider is
	// contacted, the account's pointer cleared (so the account acts for no one), settled by what
	// the provider said, or unknown after a crash.
	LedgerDisconnecting = "disconnecting"
)

// Entry states: `live` while its row is open, crossed, installing or installed; `pending` once
// the row is unknown or superseded and the thing may still exist at the provider; then a
// cleanup's states, or `released` (nothing to clean: adopted by a later install, the person's own
// pasted session, the same session reused, or a row that never crossed).
const (
	EntryLive           = "live"
	EntryPending        = "pending"
	EntryReleased       = "released"
	EntryCleanupCrossed = "cleanup-crossed"
	EntryCleaned        = "cleaned"
	EntryAbsent         = "absent"
	EntryManualDone     = "manual-done"
)

// Cleanup policies ("Login transactions at the pins"); `none` is a pasted session's, which a
// cleanup never signs out.
const (
	PolicyConfirmed  = "confirmed"
	PolicyBestEffort = "best-effort"
	PolicyManual     = "manual"
	PolicyNone       = "none"
)

// Origins of an installed session.
const (
	OriginMade   = "made"
	OriginPasted = "pasted"
)

// LedgerError is a ledger write refused, by code (never with a value).
type LedgerError struct{ Code string }

func (e *LedgerError) Error() string { return "trust: ledger: " + e.Code }

// Is matches another LedgerError with the same code.
func (e *LedgerError) Is(target error) bool {
	t, ok := target.(*LedgerError)
	return ok && t.Code == e.Code
}

// EntrySpec is an entry a write adds: its kind, the step that crossed, its policy and its
// identity (a fingerprint digest), if the host learned one.
type EntrySpec struct {
	Kind     string `json:"kind"`
	Step     string `json:"step"`
	Policy   string `json:"policy"`
	Identity string `json:"identity,omitempty"`
}

// LedgerEntry is one thing a row may have left at the provider: the session it installs, or a
// state-changing step that crossed (a key or secret registration, a pairing, a device, a PIN
// guess), with its own kind, policy, state and identity ("" when the identifier came only in a
// lost answer).
type LedgerEntry struct {
	Index    int    `json:"index"`
	Kind     string `json:"kind"`
	Step     string `json:"step"`
	Policy   string `json:"policy"`
	Identity string `json:"identity,omitempty"`
	State    string `json:"state"`
}

// Pointer is an account's pointer: its current installed row ("" for none) and a revision every
// change raises (0 when the account has never had one).
type Pointer struct {
	Row      string `json:"row"`
	Revision int64  `json:"revision"`
}

// LedgerRow is a row as read.
type LedgerRow struct {
	ID           string        `json:"id"`
	Seq          int64         `json:"seq"`
	Generation   int64         `json:"generation"`
	Revision     int64         `json:"revision"`
	Iss          string        `json:"iss"`
	Sub          string        `json:"sub"`
	UserID       string        `json:"userId"`
	Network      string        `json:"network"`
	Kind         string        `json:"kind"`
	LoginSession string        `json:"loginSession"`
	CommandID    string        `json:"commandId"`
	LoginID      string        `json:"loginId,omitempty"`
	State        string        `json:"state"`
	Crossed      bool          `json:"crossed"`
	Step         string        `json:"step,omitempty"`
	Origin       string        `json:"origin,omitempty"`
	Fingerprint  string        `json:"fingerprint,omitempty"`
	Base         Pointer       `json:"base"`
	Tries        int64         `json:"tries"`
	Deadline     int64         `json:"deadline"`
	CreatedAt    int64         `json:"createdAt"`
	UpdatedAt    int64         `json:"updatedAt"`
	Entries      []LedgerEntry `json:"entries"`
	// DisconnectCommand is the command a disconnecting row's disconnect runs under.
	DisconnectCommand string `json:"disconnectCommand,omitempty"`
}

// Keys is a row's reservation keys: its entries' identities, sorted, each once.
func (r *LedgerRow) Keys() []string {
	var keys []string
	for _, e := range r.Entries {
		if e.Identity != "" && !slices.Contains(keys, e.Identity) {
			keys = append(keys, e.Identity)
		}
	}
	slices.Sort(keys)
	return keys
}

// Pending says the row may still have left something at the provider that hasn't been cleaned:
// an entry pending or crossed into cleanup.
func (r *LedgerRow) Pending() bool {
	for _, e := range r.Entries {
		if e.State == EntryPending || e.State == EntryCleanupCrossed {
			return true
		}
	}
	return false
}

// LedgerRequest is every ledger write's body; each route reads the members it needs and refuses
// a request missing one.
type LedgerRequest struct {
	UserID    string     `json:"userId,omitempty"`
	Network   string     `json:"network"`
	Session   string     `json:"session,omitempty"`
	CommandID string     `json:"commandId,omitempty"`
	Deadline  int64      `json:"deadline,omitempty"`
	Cross     *EntrySpec `json:"cross,omitempty"`
	Effect    string     `json:"effect,omitempty"`
	Row       string     `json:"row,omitempty"`
	LoginID   string     `json:"loginId,omitempty"`
	Origin    string     `json:"origin,omitempty"`
	Installed *EntrySpec `json:"installed,omitempty"`
	Base      *Pointer   `json:"base,omitempty"`
	// Outcome is a disconnect's: `cleaned` or `absent`, on the provider's word.
	Outcome string `json:"outcome,omitempty"`
}

// LedgerAnswer is a ledger write's answer: the row as it stands after the write.
type LedgerAnswer struct {
	Row *LedgerRow `json:"row"`
}

// LedgerRowsAnswer is GET /v1/ledger/rows's answer.
type LedgerRowsAnswer struct {
	Rows []*LedgerRow `json:"rows"`
}
