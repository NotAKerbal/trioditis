// Package trustclient is a bridge host's side of the trust service (ADR 0016 of the v2
// repository, phase 3 slice 3a): in core mode (Messages signed in by a v2 Core) the host reads a
// person's binding from the trust service's host listener, never from the gateway or Convex, and
// keeps nothing of it. It seals only to the bound identity key, and checks the binding when it
// admits a command and again just before running it; when the service doesn't answer, it
// refuses.
package trustclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/keys"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/protocol"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// Errors a read ends with.
var (
	// ErrUnavailable is the trust service not answering, or answering with anything but a binding
	// or "unbound": the host refuses, and holds what it can't seal.
	ErrUnavailable = errors.New("trustclient: the trust service didn't answer")
	// ErrUnbound is a person with no binding: nothing is bridged for them.
	ErrUnbound = errors.New("trustclient: the person has no binding")
)

// Timeout bounds each read.
const Timeout = 3 * time.Second

// Client reads bindings from the trust service's host listener at URL.
type Client struct {
	URL  string
	HTTP *http.Client
}

// New is a client for the host listener at baseURL (http://<name>:<port>).
func New(baseURL string) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("trustclient: TRIODITIS_TRUST_URL is http(s)://<host>:<port>")
	}
	// No redirect is followed: the address comes from the host's settings alone.
	return &Client{URL: u.Scheme + "://" + u.Host, HTTP: &http.Client{Timeout: Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Binding reads a person's binding, fresh every time.
func (c *Client) Binding(ctx context.Context, userID string) (*trustproto.HostBinding, error) {
	return c.BindingFor(ctx, userID, "")
}

// BindingFor reads a person's binding and, in the same call, whether network is fenced (the
// effect gate's read, 3c).
func (c *Client) BindingFor(ctx context.Context, userID, network string) (*trustproto.HostBinding, error) {
	return c.BindingQuery(ctx, userID, network, "")
}

// BindingQuery is BindingFor that also names an account (its login ID): the answer then carries
// the account's ledger pointer and whether a row is installing for it (the gate's read for an
// account's own session, 3c-2).
func (c *Client) BindingQuery(ctx context.Context, userID, network, loginID string) (*trustproto.HostBinding, error) {
	if !trustproto.ValidUserID(userID) {
		return nil, ErrUnbound
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	target := c.URL + "/v1/bindings/" + url.PathEscape(userID)
	if network != "" {
		q := url.Values{"network": {network}}
		if loginID != "" {
			q.Set("login", loginID)
		}
		target += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %T", ErrUnavailable, err)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
		var b trustproto.HostBinding
		if err = json.NewDecoder(http.MaxBytesReader(nil, res.Body, 16<<10)).Decode(&b); err != nil || b.UserID != userID {
			return nil, ErrUnavailable
		}
		if _, err = trustproto.Decode(b.IK); err != nil {
			return nil, ErrUnavailable
		}
		if loginID != "" && b.Account == nil {
			return nil, ErrUnavailable
		}
		return &b, nil
	case http.StatusNotFound:
		return nil, ErrUnbound
	default:
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, res.StatusCode)
	}
}

// FetchKeys is keys.Fetcher: the bound identity key and nothing else (no agent-access key in
// core mode, gap 14). An unbound person has no key to seal to.
func (c *Client) FetchKeys(ctx context.Context, userID string) (*protocol.RecipientKeys, error) {
	b, err := c.Binding(ctx, userID)
	if errors.Is(err, ErrUnbound) {
		return nil, keys.ErrNoIdentityKey
	} else if err != nil {
		return nil, err
	}
	return &protocol.RecipientKeys{Identity: protocol.RecipientKey{PublicKey: b.IK}}, nil
}

// Check is the host's binding check at admission and at the last check before a command runs.
func (c *Client) Check(ctx context.Context, userID string) error {
	_, err := c.Binding(ctx, userID)
	return err
}

// Fenced reads whether the trust service fences network (the host's fence watcher, 3c).
func (c *Client) Fenced(ctx context.Context, network string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/v1/fence?network="+url.QueryEscape(network), nil)
	if err != nil {
		return false, err
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return false, fmt.Errorf("%w: %T", ErrUnavailable, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("%w: status %d", ErrUnavailable, res.StatusCode)
	}
	var answer struct {
		Network string `json:"network"`
		Fenced  bool   `json:"fenced"`
	}
	if err = json.NewDecoder(http.MaxBytesReader(nil, res.Body, 4<<10)).Decode(&answer); err != nil || answer.Network != network {
		return false, ErrUnavailable
	}
	return answer.Fenced, nil
}

// Ledger writes a ledger route (POST /v1/ledger/<route>) and returns the row as it stands after
// the write. A refusal is a *trustproto.LedgerError with its code; a service that didn't answer is
// ErrUnavailable.
func (c *Client) Ledger(ctx context.Context, route string, req trustproto.LedgerRequest) (*trustproto.LedgerRow, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/v1/ledger/"+route, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	res, err := c.HTTP.Do(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %T", ErrUnavailable, err)
	}
	defer res.Body.Close()
	limited := http.MaxBytesReader(nil, res.Body, 64<<10)
	switch res.StatusCode {
	case http.StatusOK:
		var answer trustproto.LedgerAnswer
		if err = json.NewDecoder(limited).Decode(&answer); err != nil || answer.Row == nil {
			return nil, ErrUnavailable
		}
		return answer.Row, nil
	case http.StatusConflict, http.StatusNotFound, http.StatusBadRequest:
		var refusal struct {
			Error string `json:"error"`
		}
		if err = json.NewDecoder(limited).Decode(&refusal); err != nil || refusal.Error == "" {
			return nil, fmt.Errorf("%w: status %d", ErrUnavailable, res.StatusCode)
		}
		if refusal.Error == "unbound" {
			return nil, ErrUnbound
		}
		return nil, &trustproto.LedgerError{Code: refusal.Error}
	default:
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, res.StatusCode)
	}
}

// LedgerRows reads a network's rows in the given states.
func (c *Client) LedgerRows(ctx context.Context, network string, states ...string) ([]*trustproto.LedgerRow, error) {
	return c.LedgerRowsFor(ctx, network, "", states...)
}

// LedgerRowsFor reads one account's rows (by login ID; every account's if empty) in the given
// states.
func (c *Client) LedgerRowsFor(ctx context.Context, network, loginID string, states ...string) ([]*trustproto.LedgerRow, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	q := url.Values{"network": {network}}
	if loginID != "" {
		q.Set("login", loginID)
	}
	for _, st := range states {
		q.Add("state", st)
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/v1/ledger/rows?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	res, err := c.HTTP.Do(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %T", ErrUnavailable, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, res.StatusCode)
	}
	var answer trustproto.LedgerRowsAnswer
	if err = json.NewDecoder(http.MaxBytesReader(nil, res.Body, 8<<20)).Decode(&answer); err != nil {
		return nil, ErrUnavailable
	}
	return answer.Rows, nil
}

// ErrNoRow is a ledger row the trust service doesn't have on the network named (3c-2b).
var ErrNoRow = errors.New("trustclient: no such ledger row on this network")

// LedgerRow reads one row on a network, uncached, with the trust generation now (3c-2b: a ledger
// command's targeting rule, at admission and at the last check).
// It also says whether a row holding one of its keys is installing or installed (reserved).
func (c *Client) LedgerRow(ctx context.Context, network, id string) (*trustproto.LedgerRow, int64, bool, error) {
	var answer trustproto.LedgerRowAnswer
	status, err := c.getJSON(ctx, "/v1/ledger/row?"+url.Values{"network": {network}, "id": {id}}.Encode(), &answer)
	switch {
	case err != nil:
		return nil, 0, false, err
	case status == http.StatusNotFound || status == http.StatusBadRequest:
		return nil, 0, false, ErrNoRow
	case status != http.StatusOK || answer.Row == nil:
		return nil, 0, false, fmt.Errorf("%w: status %d", ErrUnavailable, status)
	}
	return answer.Row, answer.Generation, answer.Reserved, nil
}

// Orders lists a network's operator cleanup orders no host has taken (3c-2b).
func (c *Client) Orders(ctx context.Context, network string) ([]trustproto.Order, error) {
	var answer trustproto.OrdersAnswer
	status, err := c.getJSON(ctx, "/v1/ledger/orders?"+url.Values{"network": {network}}.Encode(), &answer)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, status)
	}
	return answer.Orders, nil
}

// getJSON reads a host-listener route into out, on a 200; any other status is returned as it is
// (its body unread), and a request that fails is ErrUnavailable.
func (c *Client) getJSON(ctx context.Context, path string, out any) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+path, nil)
	if err != nil {
		return 0, err
	}
	res, err := c.HTTP.Do(r)
	if err != nil {
		return 0, fmt.Errorf("%w: %T", ErrUnavailable, err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK {
		if err = json.NewDecoder(http.MaxBytesReader(nil, res.Body, 1<<20)).Decode(out); err != nil {
			return 0, ErrUnavailable
		}
	}
	return res.StatusCode, nil
}
