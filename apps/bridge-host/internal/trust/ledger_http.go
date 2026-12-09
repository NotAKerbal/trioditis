package trust

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"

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
	// Cleanup as a granted effect (3c-2b): a ledger command's row read uncached (the targeting
	// rule's), a cleanup's crossing and its settling, manual-done, and the operator's orders.
	mux.HandleFunc("GET /v1/ledger/row", s.handleLedgerRow)
	mux.HandleFunc("GET /v1/ledger/orders", s.handleOrders)
	mux.HandleFunc("POST /v1/ledger/cleanup-cross", s.ledgerHandler(s.handleCleanupCross))
	mux.HandleFunc("POST /v1/ledger/cleanup-settle", s.ledgerHandler(s.handleCleanupSettle))
	mux.HandleFunc("POST /v1/ledger/manual-done", s.ledgerHandler(s.handleManualDone))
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
		CommandID: req.CommandID, Deadline: req.Deadline, Cross: req.Cross, Effect: req.Effect, Kind: req.Kind}, nil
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
	return s.Store.SettleKind(r.Context(), req.Network, rowKind(req.Kind), req.Session)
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

func (s *Service) handleCleanupCross(r *http.Request, req *LedgerRequest) (*LedgerRow, error) {
	return s.Store.CrossCleanup(r.Context(), CleanupCross{Network: req.Network, Row: req.Row, Revision: req.Revision,
		Command: req.CommandID, Iss: req.Iss, Sub: req.Sub, Order: req.Order})
}

func (s *Service) handleCleanupSettle(r *http.Request, req *LedgerRequest) (*LedgerRow, error) {
	results := make(map[int]string, len(req.Results))
	for k, v := range req.Results {
		idx, err := strconv.Atoi(k)
		if err != nil || strconv.Itoa(idx) != k {
			return nil, ErrLedgerBadRequest
		}
		results[idx] = v
	}
	by := CleanupBySigned
	if req.Order != "" {
		if req.Order != req.CommandID {
			return nil, ErrLedgerBadRequest
		}
		by = CleanupByOrder
	}
	return s.Store.SettleCleanup(r.Context(), req.Network, req.Row, req.CommandID, by, results)
}

func (s *Service) handleManualDone(r *http.Request, req *LedgerRequest) (*LedgerRow, error) {
	return s.Store.ManualDone(r.Context(), ManualReq{Network: req.Network, Row: req.Row, Revision: req.Revision,
		Command: req.CommandID, Iss: req.Iss, Sub: req.Sub})
}

// handleLedgerRow is one row read uncached, with the trust generation now, for a ledger command's
// targeting rule (at admission and at the last check). A row of another network is not found.
func (s *Service) handleLedgerRow(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	network, id := q.Get("network"), q.Get("id")
	if !fenceScope.MatchString(network) || network == AllNetworks || !rowID(id) {
		refuse(w, http.StatusBadRequest, "bad_request")
		return
	}
	row, err := s.Store.LedgerRowByID(r.Context(), id)
	if err == nil && row.Network != network {
		err = ErrLedgerNotFound
	}
	var gen int64
	reserved := false
	if err == nil {
		gen, err = s.Store.Generation(r.Context())
	}
	if err == nil {
		reserved, err = s.Store.Reserved(r.Context(), row)
	}
	if err != nil {
		s.ledgerRefusal(w, r.URL.Path, err)
		return
	}
	answer(w, http.StatusOK, trustproto.LedgerRowAnswer{Row: row, Generation: gen, Reserved: reserved})
}

// handleOrders lists a network's operator cleanup orders no host has taken.
func (s *Service) handleOrders(w http.ResponseWriter, r *http.Request) {
	network := r.URL.Query().Get("network")
	if !fenceScope.MatchString(network) || network == AllNetworks {
		refuse(w, http.StatusBadRequest, "bad_request")
		return
	}
	orders, err := s.Store.Orders(r.Context(), network, s.now())
	if err != nil {
		s.ledgerRefusal(w, r.URL.Path, err)
		return
	}
	out := trustproto.OrdersAnswer{Orders: []trustproto.Order{}}
	for _, o := range orders {
		out.Orders = append(out.Orders, o)
	}
	answer(w, http.StatusOK, out)
}
