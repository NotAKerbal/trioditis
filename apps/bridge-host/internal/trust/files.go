// Package trust is the bridge trust service (ADR 0016 of the v2 repository, phase 3 slice 3a,
// gap 1): the binding store, keyed by (iss, sub), on storage no backup reaches; the direct bind
// and receipt endpoint, on a listener only the edge reaches; and binding reads for the bridge
// hosts, on another listener only they reach. Messages' backend reaches neither.
//
// What it trusts comes from deployment files that the v2 install's `project.sh prepare` writes
// (never from Convex): Core's bridge JWKS (public members only), the deployment's issuer, the
// restore epoch `rep`, the bridge epoch, and the trust marker it copies from Messages' settings.
// They're read again on every request, so a change applies at once.
package trust

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
)

// TrustFile is trust.json: the issuer, Core's bridge JWKS, `rep` and the bridge epoch.
const TrustFile = "trust.json"

// MarkerFile is marker.json: the trust marker (gap 15), absent when Messages' settings have none.
const MarkerFile = "marker.json"

// Marker is the trust marker: the store's ID and the generation trust recovery raises.
type Marker struct {
	ID         string `json:"id"`
	Generation int64  `json:"generation"`
}

// State is what the files say now.
type State struct {
	Iss         string
	Keys        map[string]*ecdsa.PublicKey
	Rep         int64
	BridgeEpoch int64
	// Marker is nil when there is none: then nothing binds.
	Marker *Marker
}

// ErrFiles is a trust file missing or not in its one form: everything is refused.
var ErrFiles = errors.New("trust: the deployment's trust files aren't readable")

type trustJSON struct {
	Format      int               `json:"format"`
	Iss         string            `json:"iss"`
	Keys        []json.RawMessage `json:"keys"`
	Rep         int64             `json:"rep"`
	BridgeEpoch int64             `json:"bridgeEpoch"`
}

type markerJSON struct {
	Format     int    `json:"format"`
	ID         string `json:"id"`
	Generation int64  `json:"generation"`
}

var (
	issuer   = regexp.MustCompile(`^https?://[A-Za-z0-9.-]+(:[0-9]{1,5})?$`)
	markerID = regexp.MustCompile(`^[0-9a-f]{32}$`)
	b64Coord = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	keyID    = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)
)

// publicMembers are the only members a key in the trust file may have: a private one (`d`, or
// anything else) refuses the whole file.
var publicMembers = map[string]bool{"kty": true, "crv": true, "x": true, "y": true, "kid": true, "alg": true, "use": true}

// Strict is strict, for the bridge hosts' signed commands (phase 3 slice 3b).
func Strict(data []byte, out any) error { return strict(data, out) }

// strict decodes one JSON value into out: no unknown members, nothing after it, and no member
// named twice in any object at any depth (encoding/json would keep the last one silently, so a
// file could carry a private key in an earlier copy of a member that's checked only as read).
func strict(data []byte, out any) error {
	if err := noDuplicates(data); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

// noDuplicates refuses JSON with a member named twice in one object, at any depth.
func noDuplicates(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	// One frame per open object or array: an object's names so far, and whether its next
	// token is a name; an array's frame has no names.
	type frame struct {
		names  map[string]bool
		atName bool
	}
	var stack []*frame
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		var top *frame
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if top != nil && top.names != nil && top.atName {
			if name, ok := tok.(string); ok {
				if top.names[name] {
					return fmt.Errorf("the member %q is named twice", name)
				}
				top.names[name] = true
				top.atName = false
				continue
			}
		}
		switch tok {
		case json.Delim('{'):
			stack = append(stack, &frame{names: map[string]bool{}, atName: true})
			continue
		case json.Delim('['):
			stack = append(stack, &frame{})
			continue
		case json.Delim('}'), json.Delim(']'):
			stack = stack[:len(stack)-1]
		}
		// A value ended: an enclosing object's next token is a name again.
		if len(stack) > 0 && stack[len(stack)-1].names != nil {
			stack[len(stack)-1].atName = true
		}
	}
}

// ParseKey reads one of Core's public bridge keys: a P-256 ES256 signing JWK with public
// members only.
func ParseKey(raw json.RawMessage) (string, *ecdsa.PublicKey, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		return "", nil, err
	}
	for name := range members {
		if !publicMembers[name] {
			return "", nil, fmt.Errorf("a key has the member %q, which a public key never has", name)
		}
	}
	var k struct{ Kty, Crv, X, Y, Kid, Alg, Use string }
	if err := json.Unmarshal(raw, &k); err != nil {
		return "", nil, err
	}
	if k.Kty != "EC" || k.Crv != "P-256" || k.Alg != "ES256" || k.Use != "sig" ||
		!b64Coord.MatchString(k.X) || !b64Coord.MatchString(k.Y) || !keyID.MatchString(k.Kid) {
		return "", nil, errors.New("a key isn't a P-256 ES256 signing key")
	}
	x, err := decode(k.X)
	if err != nil {
		return "", nil, err
	}
	y, err := decode(k.Y)
	if err != nil {
		return "", nil, err
	}
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
	//nolint:staticcheck // IsOnCurve is the check wanted here: a point off the curve is refused.
	if !pub.Curve.IsOnCurve(pub.X, pub.Y) {
		return "", nil, errors.New("a key's point isn't on P-256")
	}
	return k.Kid, pub, nil
}

// Read reads the trust files in dir.
func Read(dir string) (*State, error) {
	data, err := os.ReadFile(filepath.Join(dir, TrustFile))
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrFiles, TrustFile)
	}
	var t trustJSON
	if err = strict(data, &t); err != nil || t.Format != 1 || !issuer.MatchString(t.Iss) || t.Rep < 1 ||
		t.BridgeEpoch < 1 || len(t.Keys) < 1 || len(t.Keys) > 4 {
		return nil, fmt.Errorf("%w: %s isn't in its form", ErrFiles, TrustFile)
	}
	s := &State{Iss: t.Iss, Rep: t.Rep, BridgeEpoch: t.BridgeEpoch, Keys: make(map[string]*ecdsa.PublicKey, len(t.Keys))}
	for _, raw := range t.Keys {
		kid, pub, err := ParseKey(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrFiles, TrustFile, err)
		}
		s.Keys[kid] = pub
	}
	data, err = os.ReadFile(filepath.Join(dir, MarkerFile))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	} else if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrFiles, MarkerFile)
	}
	var m markerJSON
	if err = strict(data, &m); err != nil || m.Format != 1 || !markerID.MatchString(m.ID) || m.Generation < 1 {
		return nil, fmt.Errorf("%w: %s isn't in its form", ErrFiles, MarkerFile)
	}
	s.Marker = &Marker{ID: m.ID, Generation: m.Generation}
	return s, nil
}
