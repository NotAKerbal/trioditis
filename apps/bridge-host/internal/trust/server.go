package trust

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// Service answers the two listeners.
type Service struct {
	Files string // the trust files' folder
	Store *Store
	// BSK, its public half and kid: receipts are its signatures.
	BSK    ed25519.PrivateKey
	Kid    string
	Limits *Limits
	Log    zerolog.Logger
	Now    func() time.Time
	// Person, if set, finds a ledger write's person by user ID in place of the binding store
	// (tests whose bindings live elsewhere).
	Person func(r *http.Request, userID string) (iss, sub string, err error)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// MaxBody is the bind route's limit (the edge's is the same, ADR 0016, §4).
const MaxBody = 16 << 10

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func refuse(w http.ResponseWriter, status int, code string) {
	answer(w, status, map[string]string{"error": code})
}

// BindRoutes is the bind listener's: POST /v1/bind, for binds and receipts, straight from the
// edge (never Messages' backend or gateway).
func (s *Service) BindRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/bind", s.handleBind)
	return mux
}

// HostRoutes is the host-read listener's: a person's binding by user ID, and health.
func (s *Service) HostRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/bindings/{userId}", s.handleRead)
	mux.HandleFunc("GET /v1/fence", s.handleFence)
	s.LedgerRoutes(mux)
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		if _, err := Read(s.Files); err != nil {
			refuse(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

type bindRequest struct {
	Type      string           `json:"type"`
	Grant     string           `json:"grant"`
	Keys      *trustproto.Keys `json:"keys,omitempty"`
	Signature string           `json:"signature,omitempty"`
	Nonce     string           `json:"nonce"`
	// A page of the person's pending ledger rows (3c-2b): the receipt's page token, the person it
	// was for, and the last page's cursor (none for the first page).
	Token  string                 `json:"token,omitempty"`
	Sub    string                 `json:"sub,omitempty"`
	Cursor *trustproto.PageCursor `json:"cursor,omitempty"`
}

// client is the address the limits count: the one the edge appended to X-Forwarded-For (it sets
// the header again from the connection; only the edge reaches this listener), else the peer.
func client(r *http.Request) string {
	if forwarded := r.Header.Values("X-Forwarded-For"); len(forwarded) > 0 {
		last := forwarded[len(forwarded)-1]
		parts := strings.Split(last, ",")
		if addr, err := netip.ParseAddr(strings.TrimSpace(parts[len(parts)-1])); err == nil {
			return addr.String()
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func (s *Service) handleBind(w http.ResponseWriter, r *http.Request) {
	// Counted first, before anything is read or checked: an unauthenticated request costs a
	// token from its address's bucket and the total.
	if !s.Limits.Take(client(r), s.now()) {
		w.Header().Set("Retry-After", "10")
		refuse(w, http.StatusTooManyRequests, "limited")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		refuse(w, http.StatusRequestEntityTooLarge, "too_large")
		return
	}
	var req bindRequest
	if strict(body, &req) != nil || !trustproto.ValidNonce(req.Nonce) {
		refuse(w, http.StatusBadRequest, "bad_request")
		return
	}
	state, err := Read(s.Files)
	if err != nil {
		s.Log.Error().Msg("The trust files aren't readable; refusing binds and receipts")
		refuse(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	ctx := r.Context()
	var binding *Binding
	if req.Type == "page" {
		s.handlePage(w, r, state, &req)
		return
	}
	if req.Token != "" || req.Sub != "" || req.Cursor != nil {
		refuse(w, http.StatusBadRequest, "bad_request")
		return
	}
	switch req.Type {
	case "bind":
		if req.Keys == nil || !trustproto.ValidKeys(*req.Keys) {
			refuse(w, http.StatusBadRequest, "bad_request")
			return
		}
		grant, err := VerifyGrant(state, req.Grant, "bind", trustproto.BindContext(*req.Keys), s.now())
		if err != nil {
			refuse(w, http.StatusUnauthorized, "grant")
			return
		}
		// Possession: SK's signature over the framed bind message, for this deployment and
		// this person.
		if !trustproto.VerifyBind(state.Iss, grant.Sub, *req.Keys, req.Signature) {
			refuse(w, http.StatusForbidden, "signature")
			return
		}
		binding, err = s.Store.Bind(ctx, state.Iss, grant, *req.Keys, state.Marker)
		if err != nil {
			s.storeRefusal(w, "bind", err)
			return
		}
		s.Log.Info().Msg("Bind answered")
	case "receipt":
		if req.Keys != nil || req.Signature != "" {
			refuse(w, http.StatusBadRequest, "bad_request")
			return
		}
		grant, err := VerifyGrant(state, req.Grant, "receipt", trustproto.ReceiptContext(req.Nonce), s.now())
		if err != nil {
			refuse(w, http.StatusUnauthorized, "grant")
			return
		}
		binding, err = s.Store.Receipt(ctx, state.Iss, grant)
		if err != nil {
			s.storeRefusal(w, "receipt", err)
			return
		}
	default:
		refuse(w, http.StatusBadRequest, "bad_request")
		return
	}
	receipt := trustproto.Receipt{
		Kid: s.Kid, Iss: binding.Iss, Sub: binding.Sub, UserID: binding.UserID, IK: binding.IK, SK: binding.SK,
		KV: binding.KV, PinEpoch: binding.PinEpoch, Rep: state.Rep, BridgeEpoch: state.BridgeEpoch, Nonce: req.Nonce,
	}
	receipt.Sign(s.BSK)
	// The receipt carries, under BSK's signature over the same nonce, a bounded summary of the
	// person's pending ledger rows (3c-2b): they reach the person without Messages' backend.
	ledger, err := s.ledgerSummary(ctx, binding.Iss, binding.Sub, req.Nonce, receipt)
	if err != nil {
		s.Log.Error().Str("error_type", errorType(err)).Msg("The ledger couldn't be read for a receipt")
		refuse(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	answer(w, http.StatusOK, map[string]any{"receipt": receipt, "ledger": ledger})
}

// storeRefusal answers a refused bind or receipt with its code alone.
func (s *Service) storeRefusal(w http.ResponseWriter, what string, err error) {
	code, status := outcomeOf(err), http.StatusForbidden
	switch {
	case errors.Is(err, ErrReplayed):
		status = http.StatusConflict
	case errors.Is(err, ErrUnbound):
		code, status = "unbound", http.StatusNotFound
	case code == "failed":
		s.Log.Error().Str("error_type", errorType(err)).Str("what", what).Msg("The binding store failed")
		code, status = "unavailable", http.StatusServiceUnavailable
	}
	s.Log.Info().Str("what", what).Str("code", code).Msg("Refused")
	refuse(w, status, code)
}

// errorType names an error's type, never its text (which could hold a value).
func errorType(err error) string {
	for next := errors.Unwrap(err); next != nil; next = errors.Unwrap(err) {
		err = next
	}
	return fmt.Sprintf("%T", err)
}

func (s *Service) handleRead(w http.ResponseWriter, r *http.Request) {
	userID := r.PathValue("userId")
	state, err := Read(s.Files)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if !trustproto.ValidUserID(userID) {
		refuse(w, http.StatusBadRequest, "bad_request")
		return
	}
	b, err := s.Store.ForUser(r.Context(), state.Iss, userID)
	if errors.Is(err, ErrUnbound) {
		refuse(w, http.StatusNotFound, "unbound")
		return
	} else if err != nil {
		refuse(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	// The effect gate's read names its network: the answer then says whether it is fenced, in
	// the same uncached call (3c).
	fenced := false
	if network := r.URL.Query().Get("network"); network != "" {
		if !fenceScope.MatchString(network) || network == AllNetworks {
			refuse(w, http.StatusBadRequest, "bad_request")
			return
		}
		if fenced, err = s.Store.Fenced(r.Context(), network); err != nil {
			refuse(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
	}
	out := trustproto.HostBinding{Iss: b.Iss, Sub: b.Sub, UserID: b.UserID, IK: b.IK, SK: b.SK, KV: b.KV,
		PinEpoch: b.PinEpoch, Rep: state.Rep, BridgeEpoch: state.BridgeEpoch, Fenced: fenced}
	// The gate's read for an account's own session also names the account: the answer carries its
	// pointer and whether a row is installing for it, in the same uncached call (3c-2); a login's
	// effect names its login session, and the answer carries its row's state.
	q := r.URL.Query()
	if login, session := q.Get("login"), q.Get("session"); login != "" || session != "" {
		network := q.Get("network")
		if network == "" || (login != "" && !tokenish(login, 256)) || (session != "" && !tokenish(session, 128)) {
			refuse(w, http.StatusBadRequest, "bad_request")
			return
		}
		if login != "" {
			acct, err := s.Store.AccountState(r.Context(), network, login)
			if err != nil {
				refuse(w, http.StatusServiceUnavailable, "unavailable")
				return
			}
			out.Account = &acct
		}
		if session != "" {
			row, err := s.Store.LoginRow(r.Context(), network, session)
			switch {
			case errors.Is(err, ErrLedgerNotFound):
			case err != nil:
				refuse(w, http.StatusServiceUnavailable, "unavailable")
				return
			case row.Iss != b.Iss || row.Sub != b.Sub:
				// Another person's login session: as far as this person can tell, settled.
				out.Login = &trustproto.LoginLedger{Row: row.ID, State: LedgerFailed}
			default:
				out.Login = &trustproto.LoginLedger{Row: row.ID, State: row.State}
			}
		}
	}
	answer(w, http.StatusOK, out)
}

// Limits caps unauthenticated requests per address and in total (token buckets), before any
// signature is checked.
type Limits struct {
	PerAddr, Total Rate
	lock           sync.Mutex
	total          bucket
	addrs          map[string]*bucket
}

// Rate is a bucket's size and its refill, tokens a second.
type Rate struct {
	Burst     float64
	PerSecond float64
}

type bucket struct {
	tokens float64
	at     time.Time
}

func (b *bucket) take(rate Rate, now time.Time) bool {
	if b.at.IsZero() {
		b.tokens, b.at = rate.Burst, now
	}
	b.tokens = min(rate.Burst, b.tokens+now.Sub(b.at).Seconds()*rate.PerSecond)
	b.at = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Take spends a token of addr's and one of the total, or neither.
func (l *Limits) Take(addr string, now time.Time) bool {
	l.lock.Lock()
	defer l.lock.Unlock()
	if l.addrs == nil {
		l.addrs = make(map[string]*bucket)
	}
	b := l.addrs[addr]
	if b == nil {
		// At most 4096 addresses are remembered: past that, the oldest-filled ones are dropped
		// (a dropped address starts again with a full bucket, which the total still caps).
		if len(l.addrs) >= 4096 {
			for k, v := range l.addrs {
				if now.Sub(v.at) > time.Minute {
					delete(l.addrs, k)
				}
			}
		}
		b = &bucket{}
		l.addrs[addr] = b
	}
	probe := *b
	if !probe.take(l.PerAddr, now) {
		*b = probe
		return false
	}
	if !l.total.take(l.Total, now) {
		return false
	}
	*b = probe
	return true
}

// Serve runs handler on addr until ctx ends.
func Serve(ctx context.Context, addr string, handler http.Handler, log zerolog.Logger) (string, func() error, error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(listener) }()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	return listener.Addr().String(), func() error {
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}, nil
}
