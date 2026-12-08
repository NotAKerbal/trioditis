package trust

import (
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// The ledger's routes on the host listener (3c-2): a bridge host's writes for its own network's
// logins and installs, and its reads. Until per-host tokens (3c-4) the network a request names is
// the host's own claim; the listener is on the network only the trust service and the hosts join.

// LedgerRoutes adds the ledger's routes to a host-listener mux.
func (s *Service) LedgerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/ledger/login-effect", s.ledgerHandler(s.handleLoginEffect))
	mux.HandleFunc("POST /v1/ledger/login-settle", s.ledgerHandler(s.handleLoginSettle))
	mux.HandleFunc("POST /v1/ledger/install-begin", s.ledgerHandler(s.handleInstallBegin))
	mux.HandleFunc("POST /v1/ledger/install-finish", s.ledgerHandler(s.handleInstallFinish))
	mux.HandleFunc("POST /v1/ledger/install-abort", s.ledgerHandler(s.handleInstallAbort))
	mux.HandleFunc("POST /v1/ledger/lose", s.ledgerHandler(s.handleLose))
	mux.HandleFunc("POST /v1/ledger/disconnect-begin", s.ledgerHandler(s.handleDisconnectBegin))
	mux.HandleFunc("POST /v1/ledger/disconnect-settle", s.ledgerHandler(s.handleDisconnectSettle))
	mux.HandleFunc("GET /v1/ledger/rows", s.handleLedgerRows)
}

// The routes' bodies and answers (trustproto's).
type (
	LedgerRequest    = trustproto.LedgerRequest
	LedgerAnswer     = trustproto.LedgerAnswer
	LedgerRowsAnswer = trustproto.LedgerRowsAnswer
)

func (s *Service) ledgerHandler(fn func(r *http.Request, req *LedgerRequest) (*LedgerRow, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
		if err != nil {
			refuse(w, http.StatusRequestEntityTooLarge, "too_large")
			return
		}
		var req LedgerRequest
		if strict(body, &req) != nil || !fenceScope.MatchString(req.Network) || req.Network == AllNetworks {
			refuse(w, http.StatusBadRequest, "bad_request")
			return
		}
		row, err := fn(r, &req)
		if err != nil {
			s.ledgerRefusal(w, r.URL.Path, err)
			return
		}
		answer(w, http.StatusOK, LedgerAnswer{Row: row})
	}
}

func (s *Service) ledgerRefusal(w http.ResponseWriter, route string, err error) {
	code := LedgerCode(err)
	switch {
	case errors.Is(err, ErrUnbound):
		refuse(w, http.StatusNotFound, "unbound")
	case errors.Is(err, ErrFiles):
		refuse(w, http.StatusServiceUnavailable, "unavailable")
	case code == "not_found":
		refuse(w, http.StatusNotFound, code)
	case code == "bad_request":
		refuse(w, http.StatusBadRequest, code)
	case code != "":
		s.Log.Info().Str("route", route).Str("code", code).Msg("Ledger write refused")
		refuse(w, http.StatusConflict, code)
	default:
		s.Log.Error().Str("error_type", errorType(err)).Str("route", route).Msg("The ledger store failed")
		refuse(w, http.StatusServiceUnavailable, "unavailable")
	}
}

// person is the bound person a ledger write names by user ID: the row records their (iss, sub).
func (s *Service) person(r *http.Request, userID string) (string, string, error) {
	if s.Person != nil {
		return s.Person(r, userID)
	}
	state, err := Read(s.Files)
	if err != nil {
		return "", "", err
	}
	if !trustproto.ValidUserID(userID) {
		return "", "", ErrLedgerBadRequest
	}
	b, err := s.Store.ForUser(r.Context(), state.Iss, userID)
	if err != nil {
		return "", "", err
	}
	return b.Iss, b.Sub, nil
}

func (s *Service) effectOf(r *http.Request, req *LedgerRequest) (LoginEffect, error) {
	iss, sub, err := s.person(r, req.UserID)
	if err != nil {
		return LoginEffect{}, err
	}
	return LoginEffect{Iss: iss, Sub: sub, UserID: req.UserID, Network: req.Network, Session: req.Session,
		CommandID: req.CommandID, Deadline: req.Deadline, Cross: req.Cross, Effect: req.Effect}, nil
}

func (s *Service) handleLoginEffect(r *http.Request, req *LedgerRequest) (*LedgerRow, error) {
	e, err := s.effectOf(r, req)
	if err != nil {
		return nil, err
	}
	return s.Store.RecordLoginEffect(r.Context(), e)
}

func (s *Service) handleLoginSettle(r *http.Request, req *LedgerRequest) (*LedgerRow, error) {
	if !tokenish(req.Session, 128) {
		return nil, ErrLedgerBadRequest
	}
	return s.Store.SettleLogin(r.Context(), req.Network, req.Session)
}

func (s *Service) handleInstallBegin(r *http.Request, req *LedgerRequest) (*LedgerRow, error) {
	if req.Installed == nil {
		return nil, ErrLedgerBadRequest
	}
	e, err := s.effectOf(r, req)
	if err != nil {
		return nil, err
	}
	return s.Store.BeginInstall(r.Context(), Begin{LoginEffect: e, LoginID: req.LoginID, Origin: req.Origin, Session: *req.Installed})
}

func (s *Service) handleInstallFinish(r *http.Request, req *LedgerRequest) (*LedgerRow, error) {
	if req.Base == nil || !rowID(req.Row) {
		return nil, ErrLedgerBadRequest
	}
	return s.Store.FinishInstall(r.Context(), req.Network, req.Row, req.LoginID, *req.Base)
}

func (s *Service) handleInstallAbort(r *http.Request, req *LedgerRequest) (*LedgerRow, error) {
	if !rowID(req.Row) {
		return nil, ErrLedgerBadRequest
	}
	return s.Store.AbortInstall(r.Context(), req.Network, req.Row)
}

func (s *Service) handleLose(r *http.Request, req *LedgerRequest) (*LedgerRow, error) {
	if !rowID(req.Row) {
		return nil, ErrLedgerBadRequest
	}
	return s.Store.LoseAccount(r.Context(), req.Network, req.Row)
}

func (s *Service) handleDisconnectBegin(r *http.Request, req *LedgerRequest) (*LedgerRow, error) {
	if !rowID(req.Row) {
		return nil, ErrLedgerBadRequest
	}
	return s.Store.BeginDisconnect(r.Context(), req.Network, req.Row, req.LoginID, req.CommandID)
}

func (s *Service) handleDisconnectSettle(r *http.Request, req *LedgerRequest) (*LedgerRow, error) {
	if !rowID(req.Row) {
		return nil, ErrLedgerBadRequest
	}
	return s.Store.SettleDisconnect(r.Context(), req.Network, req.Row, req.Outcome)
}

func (s *Service) handleLedgerRows(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	network := q.Get("network")
	if !fenceScope.MatchString(network) || network == AllNetworks {
		refuse(w, http.StatusBadRequest, "bad_request")
		return
	}
	states := q["state"]
	for _, st := range states {
		if !slices.Contains(rowStates, st) {
			refuse(w, http.StatusBadRequest, "bad_request")
			return
		}
	}
	var rows []*LedgerRow
	var err error
	if login := q.Get("login"); login != "" {
		if !tokenish(login, 256) {
			refuse(w, http.StatusBadRequest, "bad_request")
			return
		}
		rows, err = s.Store.LedgerRowsFor(r.Context(), network, login, states...)
	} else {
		rows, err = s.Store.LedgerRows(r.Context(), network, states...)
	}
	if err != nil {
		s.ledgerRefusal(w, r.URL.Path, err)
		return
	}
	if rows == nil {
		rows = []*LedgerRow{}
	}
	answer(w, http.StatusOK, LedgerRowsAnswer{Rows: rows})
}

var rowStates = []string{LedgerOpen, LedgerCrossed, LedgerInstalling, LedgerInstalled, LedgerFailed, LedgerUnknown,
	LedgerCleaned, LedgerSuperseded, LedgerReleased, LedgerCleanupCrossed, LedgerAbsent, LedgerManualDone, LedgerDisconnecting}

func rowID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
