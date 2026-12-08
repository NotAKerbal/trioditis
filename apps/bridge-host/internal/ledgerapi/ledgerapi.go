// Package ledgerapi is what a network connector sees of the provider-state ledger (ADR 0016 of the
// v2 repository, phase 3 slice 3c-2b): a cleanup's removal or check of one entry (Remover), and a
// registration after install (Device). It is a leaf: a connector imports it without the ledger's
// own dependencies (the host's database, the trust service's client), so a network's census reaches
// nothing it doesn't. The host's ledger (internal/ledger) implements RegisterDevice and installs it
// once, beside effect.Install.
package ledgerapi

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// Outcome is what one entry's removal or check came to.
type Outcome string

const (
	// Removed: the provider confirmed it removed the thing.
	Removed Outcome = "removed"
	// Absent: the provider (a removal's answer or a check's read) says it isn't there.
	Absent Outcome = "absent"
	// Left: anything else (no answer, a refusal, a best-effort removal the provider doesn't
	// confirm, a manual entry, material a restore lost): the entry stays for a retry or the person.
	Left Outcome = "left"
)

// Material is a row's kept material of a kind, opened (ErrNoMaterial when the host has none).
type Material func(kind string) ([]byte, error)

// ErrNoMaterial is a row with no material of the kind asked for.
var ErrNoMaterial = errors.New("ledger: no material of that kind for the row")

// The kinds material is kept under: an install's own session, and a device registered after it.
const (
	SessionMaterial = "session"
	DeviceMaterial  = "device"
)

// Remover is a network connector's cleanup: one crossed entry's automatic removal or check, by
// the entry's policy, from the row's stored identifiers and the host's material for it, under ctx
// (the cleanup's permit: its every provider-facing write gated as a cleanup effect). It never reads
// anything a command carried.
type Remover interface {
	RemoveEntry(ctx context.Context, row *trustproto.LedgerRow, entry trustproto.LedgerEntry, material Material) Outcome
}

// Device is one registration after install.
type Device struct {
	// LoginID is the account the device is registered for.
	LoginID string
	// Kind and Policy are its ledger entry's; Identity the fingerprint digest of the id the host
	// made before the step; Material what a cleanup of it needs, kept before the step leaves.
	Kind, Policy, Identity string
	Material               []byte
	// Register is the provider-facing registration, under ctx (the login's permit and the
	// identity): its every byte passes the gate as the device's login effect.
	Register func(ctx context.Context) error
	// Save writes the device's id into the account's metadata, inside step 2's transaction.
	Save func(ctx context.Context) error
}

// Devices runs registrations after install (the host's ledger).
type Devices interface {
	RegisterDevice(ctx context.Context, d Device) error
}

type box struct{ d Devices }

var devices atomic.Pointer[box]

// ErrNoLedger is a registration reached with no ledger installed: nothing is registered.
var ErrNoLedger = errors.New("ledgerapi: no ledger installed")

// SetDevices installs the process's ledger, once.
func SetDevices(d Devices) {
	if d == nil || !devices.CompareAndSwap(nil, &box{d: d}) {
		panic("ledgerapi: SetDevices nil or twice")
	}
}

// RegisterDevice runs a registration after install through the process's ledger; with none
// installed it fails closed.
func RegisterDevice(ctx context.Context, d Device) error {
	b := devices.Load()
	if b == nil {
		return ErrNoLedger
	}
	return b.d.RegisterDevice(ctx, d)
}
