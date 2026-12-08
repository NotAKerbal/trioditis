package testconnector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"maunium.net/go/mautrix/bridgev2"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/effect"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/fingerprint"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ledgerapi"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// The fixture's cleanup (ADR 0016 of the v2 repository, phase 3 slice 3c-2b), one per entry kind,
// each with a real network's shape: confirmed rollbacks the provider answers (a session, removed by
// the session ID the install kept or, its answer lost, by the login session that made it, as
// WhatsApp's cleanup connects with the identity it saved; a key; a device), a check then manual (a
// secret, as X's Juicebox read), a best-effort removal the provider never confirms (a cookie
// login's client), and manual only (a PIN guess). Each is built from the row's stored identifiers
// and the host's material for it, and every request passes the gate as a cleanup effect.

// CleanupWait bounds one removal's or check's request. A variable so tests can shorten it.
var CleanupWait = 10 * time.Second

var _ ledgerapi.Remover = (*Network)(nil)

// keyMaterial is what a key's or a secret's step keeps before it leaves: its ID (what a cleanup
// names) and the secret.
type keyMaterial struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
}

// RemoveEntry runs one crossed entry's removal or check.
func (n *Network) RemoveEntry(ctx context.Context, row *trustproto.LedgerRow, e trustproto.LedgerEntry, material ledgerapi.Material) ledgerapi.Outcome {
	n.call("cleanup")
	if n.Provider == nil {
		return ledgerapi.Left
	}
	refOf := func(kind string) (string, bool) {
		raw, err := material(kind)
		if err != nil {
			return "", false
		}
		var m keyMaterial
		if json.Unmarshal(raw, &m) != nil || m.ID == "" {
			return "", false
		}
		return m.ID, true
	}
	switch e.Kind {
	case fingerprint.KindFixtureSession:
		body := map[string]string{"kind": "session"}
		if raw, err := material(ledgerapi.SessionMaterial); err == nil && len(raw) > 0 {
			body["ref"] = string(raw)
		} else {
			body["login"] = row.LoginSession // the answer naming it was lost: what this login made
		}
		return n.removal(ctx, body, true)
	case fingerprint.KindFixtureKey:
		id, ok := refOf(fingerprint.KindFixtureKey)
		if !ok {
			return ledgerapi.Left // material a restore lost: the person's
		}
		return n.removal(ctx, map[string]string{"kind": "key", "ref": id}, true)
	case fingerprint.KindFixtureDevice:
		id, ok := refOf(ledgerapi.DeviceMaterial)
		if !ok {
			return ledgerapi.Left
		}
		return n.removal(ctx, map[string]string{"kind": "device", "ref": id}, true)
	case fingerprint.KindFixtureSecret:
		// Check, then manual: never a removal of whatever secret is stored.
		id, ok := refOf(fingerprint.KindFixtureSecret)
		if !ok {
			return ledgerapi.Left
		}
		var answer struct {
			Present *bool `json:"present"`
		}
		if !n.cleanupRequest(ctx, "/check", map[string]string{"kind": "secret", "ref": id}, &answer) || answer.Present == nil || *answer.Present {
			return ledgerapi.Left
		}
		return ledgerapi.Absent
	case "fixture-client":
		// Best effort: sent, never confirmed; the person checks.
		n.cleanupRequest(ctx, "/cleanup", map[string]string{"kind": "client", "login": row.LoginSession}, nil)
		return ledgerapi.Left
	}
	return ledgerapi.Left
}

// removal posts a removal and reads its answer: removed or absent on the provider's word.
func (n *Network) removal(ctx context.Context, body map[string]string, confirmed bool) ledgerapi.Outcome {
	var answer struct {
		Result string `json:"result"`
	}
	if !n.cleanupRequest(ctx, "/cleanup", body, &answer) || !confirmed {
		return ledgerapi.Left
	}
	switch answer.Result {
	case "removed":
		return ledgerapi.Removed
	case "absent":
		return ledgerapi.Absent
	}
	return ledgerapi.Left
}

// cleanupRequest posts one cleanup request through the gate; false when it was refused, failed or
// went unanswered.
func (n *Network) cleanupRequest(ctx context.Context, path string, body map[string]string, out any) bool {
	ctx, cancel := context.WithTimeout(ctx, CleanupWait)
	defer cancel()
	data, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.Provider.HTTP+path, bytes.NewReader(data))
	if err != nil {
		return false
	}
	resp, err := n.httpClient().Do(req)
	if err != nil {
		if errors.Is(err, effect.ErrRefused) || errors.Is(err, effect.ErrGateMissing) {
			n.notWritten(ctx, "cleanup", err)
			n.call("cleanupRefused")
		}
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	if out == nil {
		return true
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(out) == nil
}

// registerDevice registers a device for an installed account, as a transaction of its own: its
// ID made and kept first, its identity named, its answer then saved into the account's metadata
// beside the host's `device` ledger row.
func (n *Network) registerDevice(ctx context.Context, ul *bridgev2.UserLogin) error {
	id := randomHex(16)
	identity, err := fingerprint.Token(n.network(), fingerprint.KindFixtureDevice, id)
	if err != nil {
		return err
	}
	kept, _ := json.Marshal(keyMaterial{ID: id})
	return ledgerapi.RegisterDevice(ctx, ledgerapi.Device{LoginID: string(ul.ID), Kind: fingerprint.KindFixtureDevice,
		Policy: trustproto.PolicyConfirmed, Identity: string(identity), Material: kept,
		Register: func(ctx context.Context) error { return n.postDevice(ctx, loginSession(ctx), id) },
		Save: func(ctx context.Context) error {
			meta, _ := ul.Metadata.(*LoginMeta)
			if meta == nil {
				return errors.New("test connector: no metadata")
			}
			next := *meta
			next.Device = id
			ul.Metadata = &next
			if err := ul.Save(ctx); err != nil {
				ul.Metadata = meta
				return err
			}
			return nil
		}})
}

// postDevice is the registration's request: a login effect of the device's own row.
func (n *Network) postDevice(ctx context.Context, session, id string) error {
	ctx, cancel := context.WithTimeout(ctx, CleanupWait)
	defer cancel()
	data, _ := json.Marshal(map[string]string{"id": id})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.Provider.HTTP+"/device", bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("X-Fixture-Session", session)
	resp, err := n.httpClient().Do(req)
	if err != nil {
		n.notWritten(ctx, "device", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("test connector: the device's registration was refused")
	}
	return nil
}
