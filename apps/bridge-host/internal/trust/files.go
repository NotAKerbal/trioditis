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

func strict(data []byte, out any) error {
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
