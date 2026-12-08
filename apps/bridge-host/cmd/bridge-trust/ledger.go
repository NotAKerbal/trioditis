package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/rs/zerolog"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
)

// The operator's ledger commands (ADR 0016 of the v2 repository, phase 3 slice 3c-2b).

// pendingRow is a pending row as the operator's listing shows it: the person by their Messages
// user ID, never a credential or a provider identifier.
type pendingRow struct {
	Row       string   `json:"row"`
	Revision  int64    `json:"revision"`
	Person    string   `json:"person"`
	Network   string   `json:"network"`
	Kind      string   `json:"kind"`
	State     string   `json:"state"`
	Step      string   `json:"step,omitempty"`
	AgeS      int64    `json:"ageSeconds"`
	Policies  []string `json:"policies"`
	TriesLeft int64    `json:"triesLeft"`
	Stuck     bool     `json:"stuck,omitempty"`
}

// ledgerStatus is project.sh status's bridgeLedger: how many rows are pending, the oldest's age,
// how many have been pending over OverdueAfter (Admin › Apps' alert), and installs stuck past
// their deadline.
type ledgerStatus struct {
	Pending       int   `json:"pending"`
	OldestS       int64 `json:"oldestSeconds"`
	Overdue       int   `json:"overdue"`
	StuckInstalls int   `json:"stuckInstalls"`
}

// OverdueAfter is how long a row is pending before the operator is alerted.
const OverdueAfter = 15 * time.Minute

// stuck is an install whose row is still installing past its login's deadline: the reconciler or
// step 3's retries haven't finished it (3c-3 marks such rows and adds bridge-install resolve).
func stuck(r *trust.LedgerRow, now time.Time) bool {
	return r.State == trust.LedgerInstalling && r.Deadline < now.UnixMilli()
}

func ledgerReport(dataDir string, log zerolog.Logger, what string, now time.Time) error {
	store, err := trust.OpenReadOnly(dataDir, log.With().Str("db_section", "trust").Logger())
	if err != nil {
		return fmt.Errorf("opening the binding store: %w", err)
	}
	defer store.Close()
	rows, err := store.AllPending(context.Background(), now.UnixMilli())
	if err != nil {
		return err
	}
	if what == "status" {
		out := ledgerStatus{Pending: len(rows)}
		for _, r := range rows {
			since := r.PendingSince
			if since == 0 {
				since = r.UpdatedAt
			}
			age := now.Sub(time.UnixMilli(since))
			out.OldestS = max(out.OldestS, int64(age/time.Second))
			if age > OverdueAfter {
				out.Overdue++
			}
			if stuck(r, now) {
				out.StuckInstalls++
			}
		}
		return json.NewEncoder(os.Stdout).Encode(out)
	}
	out := []pendingRow{}
	for _, r := range rows {
		since := r.PendingSince
		if since == 0 {
			since = r.UpdatedAt
		}
		p := pendingRow{Row: r.ID, Revision: r.Revision, Person: r.UserID, Network: r.Network, Kind: r.Kind, State: r.State,
			Step: r.Step, AgeS: int64(now.Sub(time.UnixMilli(since)) / time.Second), Policies: []string{},
			TriesLeft: max(0, trust.MaxCleanupTries-r.Tries), Stuck: stuck(r, now)}
		for _, e := range r.Entries {
			if e.State == trust.EntryPending || e.State == trust.EntryCleanupCrossed || stuck(r, now) {
				p.Policies = append(p.Policies, e.Policy)
			}
		}
		out = append(out, p)
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}

// ledgerCleanup is the operator's cleanup order: the row's host takes it within trust.OrderTTL and
// runs the cleanup under its own permit and lease, as it would a person's signed one.
func ledgerCleanup(dataDir string, log zerolog.Logger, userID, row string) error {
	state, err := trust.Read(env("TRUST_FILES_DIR", "/trust"))
	if err != nil {
		return errors.New("the trust files aren't readable")
	}
	store, err := trust.Open(dataDir, log.With().Str("db_section", "trust").Logger())
	if err != nil {
		return fmt.Errorf("opening the binding store: %w", err)
	}
	defer store.Close()
	order, err := store.OrderCleanup(context.Background(), state.Iss, userID, row, time.Now())
	if err != nil {
		if code := trust.LedgerCode(err); code != "" {
			return fmt.Errorf("refused: %s", code)
		}
		if errors.Is(err, trust.ErrUnbound) {
			return errors.New("refused: that person has no binding")
		}
		return err
	}
	log.Info().Str("order", order.ID).Str("row", order.Row).Str("network", order.Network).Msg("Cleanup ordered; the row's bridge host runs it")
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"order": order.ID, "row": order.Row, "network": order.Network,
		"expiresAt": order.ExpiresAt})
}
