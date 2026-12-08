package trustproto

import (
	"crypto/ed25519"
	"encoding/json"
	"strconv"

	"golang.org/x/crypto/blake2b"
)

// The ledger's word to the person (ADR 0016 of the v2 repository, phase 3 slice 3c-2b): pending
// rows reach the person without Messages' backend, which may drop every warning, status event
// and cleanup command. The receipt the shell checks at every open carries a bounded summary of
// the person's pending rows, and the rest come in pages on the same direct route. Both are signed
// by BSK (until 3p's TSK) over the client's nonce and the exact bytes of their body, which travels
// as a JSON string, so the client checks the signature before it parses anything.

const (
	// LedgerSummaryDomain frames what BSK signs for a receipt's ledger summary.
	LedgerSummaryDomain = "trioditis/v1/bridge-ledger"
	// LedgerPageDomain frames what BSK signs for a page.
	LedgerPageDomain = "trioditis/v1/bridge-ledger-page"
	// LedgerTokenDomain frames what a page token's MAC covers.
	LedgerTokenDomain = "trioditis/v1/bridge-ledger-token"
	// ledgerTokenKeyDomain derives the page tokens' MAC key from BSK's seed.
	ledgerTokenKeyDomain = "trioditis/v1/bridge-ledger-token-key"

	// MaxAnswer bounds a receipt's or a page's answer: the trust service drops listed rows to fit
	// (never counts), and the shell refuses a longer answer before parsing it.
	MaxAnswer = 16 << 10
	// SummaryRows is how many pending rows a receipt lists; PageRows how many a page does.
	SummaryRows = 16
	PageRows    = 32
	// MaxSummaryRow bounds one listed row's JSON: its pending entries are cut to fit (more set).
	MaxSummaryRow = 256
	// PageTokenTTL is how long a page token is good for, in seconds.
	PageTokenTTL = 60
)

// SummaryEntry is one pending entry of a listed row: the step that crossed and its cleanup
// policy (codes the shell's per-network table renders; never an identifier).
type SummaryEntry struct {
	Step   string `json:"step"`
	Policy string `json:"policy"`
}

// SummaryRow is a pending row as the person sees it: no provider identifier, phone number, handle
// or free text, at most MaxSummaryRow bytes of JSON.
type SummaryRow struct {
	ID       string `json:"id"`
	Seq      int64  `json:"seq"`
	Revision int64  `json:"revision"`
	Network  string `json:"network"`
	State    string `json:"state"`
	// TriesLeft is how many more cleanups the row takes before it falls to the person.
	TriesLeft int64          `json:"triesLeft"`
	Entries   []SummaryEntry `json:"entries"`
	// More says pending entries were left out to keep the row within its bound.
	More bool `json:"more,omitempty"`
}

// SummaryCount is how many of the person's rows are pending on a network in a state.
type SummaryCount struct {
	Network string `json:"network"`
	State   string `json:"state"`
	N       int64  `json:"n"`
}

// LedgerSummary is a receipt's summary of the person's pending rows.
type LedgerSummary struct {
	V        int    `json:"v"`
	Iss      string `json:"iss"`
	Sub      string `json:"sub"`
	Nonce    string `json:"nonce"`
	Snapshot int64  `json:"snapshot"`
	// Token is the page token for this snapshot and nonce (valid PageTokenTTL seconds).
	Token  string         `json:"token"`
	Counts []SummaryCount `json:"counts"`
	// TrustLoss is the networks with a trust-loss warning (3d's; none until it is built).
	TrustLoss []string `json:"trustLoss"`
	// Pending is how many rows are pending in all; Rows the first of them, in the order made.
	Pending int64        `json:"pending"`
	Rows    []SummaryRow `json:"rows"`
}

// PageCursor names the last row a page listed: its creation sequence and ID, under a snapshot.
type PageCursor struct {
	Snapshot int64  `json:"snapshot"`
	Seq      int64  `json:"seq"`
	ID       string `json:"id"`
}

// LedgerPage is a page of the person's rows made at or before the snapshot and pending when the
// page is read, after the cursor.
type LedgerPage struct {
	V        int          `json:"v"`
	Iss      string       `json:"iss"`
	Sub      string       `json:"sub"`
	Nonce    string       `json:"nonce"`
	Snapshot int64        `json:"snapshot"`
	Cursor   *PageCursor  `json:"cursor"`
	Rows     []SummaryRow `json:"rows"`
	// Next is the cursor of the next page, nil when this is the last.
	Next *PageCursor `json:"next"`
}

// Signed is a signed body as it travels: the body's exact bytes as a JSON string, BSK's kid and
// its signature over the domain, the kid, the nonce and the body.
type Signed struct {
	Kid  string `json:"kid"`
	Body string `json:"body"`
	Sig  string `json:"sig"`
}

// SignedMessage is what BSK signs for a body under domain.
func SignedMessage(domain, kid, nonce, body string) []byte {
	return Frame(strs(domain, kid, nonce, body)...)
}

// SignBody signs body (a summary's or a page's JSON) for nonce.
func SignBody(key ed25519.PrivateKey, kid, domain, nonce string, body []byte) Signed {
	sig := ed25519.Sign(key, SignedMessage(domain, kid, nonce, string(body)))
	return Signed{Kid: kid, Body: string(body), Sig: Encode(sig)}
}

// VerifyBody checks a signed body with pub under domain, for nonce.
func VerifyBody(pub ed25519.PublicKey, domain, nonce string, s Signed) bool {
	sig, err := Decode(s.Sig)
	return err == nil && len(sig) == ed25519.SignatureSize && len(pub) == ed25519.PublicKeySize &&
		ed25519.Verify(pub, SignedMessage(domain, s.Kid, nonce, s.Body), sig)
}

// RowJSON is a listed row's JSON, its pending entries cut until it fits MaxSummaryRow bytes.
func RowJSON(r SummaryRow) (SummaryRow, []byte) {
	for {
		data, _ := json.Marshal(r)
		if len(data) <= MaxSummaryRow || len(r.Entries) == 0 {
			return r, data
		}
		r.Entries, r.More = r.Entries[:len(r.Entries)-1], true
	}
}

// pageKey is the page tokens' MAC key, derived from BSK's seed (no other key the service holds).
func pageKey(bsk ed25519.PrivateKey) []byte {
	h, _ := blake2b.New256(bsk.Seed())
	h.Write([]byte(ledgerTokenKeyDomain))
	return h.Sum(nil)
}

func tokenMAC(bsk ed25519.PrivateKey, iss, sub string, snapshot int64, nonce string, exp int64) string {
	h, _ := blake2b.New256(pageKey(bsk))
	h.Write(Frame(strs(LedgerTokenDomain, iss, sub, itoa(snapshot), nonce, itoa(exp))...))
	return Encode(h.Sum(nil))
}

// PageToken is the trust service's MAC over (iss, sub), the snapshot and the nonce, good until
// exp (Unix seconds): `<snapshot>.<exp>.<mac>`.
func PageToken(bsk ed25519.PrivateKey, iss, sub string, snapshot int64, nonce string, exp int64) string {
	return itoa(snapshot) + "." + itoa(exp) + "." + tokenMAC(bsk, iss, sub, snapshot, nonce, exp)
}

// CheckPageToken reads a page token for (iss, sub) and nonce at now (Unix seconds): its snapshot,
// or false for one that isn't this service's for them and that nonce, or has expired.
func CheckPageToken(bsk ed25519.PrivateKey, token, iss, sub, nonce string, now int64) (int64, bool) {
	parts := splitDots(token)
	if len(parts) != 3 {
		return 0, false
	}
	snapshot, err1 := strconv.ParseInt(parts[0], 10, 64)
	exp, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || snapshot < 0 || itoa(snapshot) != parts[0] || itoa(exp) != parts[1] {
		return 0, false
	}
	want := tokenMAC(bsk, iss, sub, snapshot, nonce, exp)
	if len(want) != len(parts[2]) || !constantEqual(want, parts[2]) || now >= exp {
		return 0, false
	}
	return snapshot, true
}

func splitDots(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '.' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

func constantEqual(a, b string) bool {
	var d byte
	for i := 0; i < len(a); i++ {
		d |= a[i] ^ b[i]
	}
	return d == 0
}
