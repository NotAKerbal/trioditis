package fingerprint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
)

// The encoding, byte for byte: the tag, a zero byte, then each field framed.
func TestEncoding(t *testing.T) {
	got := Encode("whatsapp", KindWADevice, []byte("15551234567"), []byte("s.whatsapp.net"), []byte{0}, []byte{0, 7})
	want := []byte("trioditis/ledger-fingerprint/v1\x00" +
		"\x00\x00\x00\x08whatsapp" + "\x00\x00\x00\x09wa-device" + "\x00\x00\x00\x0b15551234567" +
		"\x00\x00\x00\x0es.whatsapp.net" + "\x00\x00\x00\x01\x00" + "\x00\x00\x00\x02\x00\x07")
	if !bytes.Equal(got, want) {
		t.Fatalf("encoding:\n%q\n%q", got, want)
	}
	d, err := WADevice("whatsapp", "15551234567", "s.whatsapp.net", 0, 7)
	sum := sha256.Sum256(want)
	if err != nil || string(d) != hex.EncodeToString(sum[:]) || !d.Valid() || len(d.Bytes()) != 32 {
		t.Fatalf("digest: %s %v", d, err)
	}
}

// No digest of one network or kind equals another's, and no two inputs encode alike (the
// framing keeps a value's bytes from running into the next field).
func TestDistinct(t *testing.T) {
	aci := bytes.Repeat([]byte{1}, 16)
	digests := map[Digest]string{}
	add := func(name string, d Digest, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if other, ok := digests[d]; ok {
			t.Fatalf("%s and %s share a digest", name, other)
		}
		digests[d] = name
	}
	d, err := WADevice("whatsapp", "1", "s", 0, 1)
	add("wa", d, err)
	d, err = WADevice("whatsapp", "1s", "", 0, 1)
	if !errors.Is(err, ErrValue) {
		t.Fatal("an empty server")
	}
	d, err = WADevice("whatsapp", "1", "s", 1, 0)
	add("wa agent", d, err)
	d, err = SignalDevice("signal", aci, 1)
	add("signal", d, err)
	d, err = SignalDevice("signal", aci, 2)
	add("signal device 2", d, err)
	d, err = GMPairing("gmessages", aci)
	add("gm", d, err)
	d, err = Token("bluesky", KindBskyRefresh, "tok")
	add("bsky", d, err)
	d, err = Token("slack", KindSlackToken, "tok")
	add("slack", d, err)
	d, err = Token("bluesky", KindSlackToken, "tok")
	add("slack kind on bluesky", d, err)
	d, err = SessionCookies("meta", map[string]string{"c_user": "1", "xs": "2", "datr": "rotates"})
	add("meta", d, err)
	d, err = SessionCookies("meta", map[string]string{"c_user": "12", "xs": ""})
	if !errors.Is(err, ErrMissingCookie) {
		t.Fatalf("a missing cookie: %v", err)
	}
	d, err = SessionCookies("meta", map[string]string{"c_user": "1", "xs": "2 "})
	add("meta, a value not trimmed", d, err)
	d, err = SessionCookies("instagram", map[string]string{"ds_user_id": "1", "sessionid": "2"})
	add("instagram", d, err)
	d, err = SessionCookies("gvoice", map[string]string{"SID": "a", "HSID": "b", "SSID": "c", "APISID": "d", "SAPISID": "e"})
	add("gvoice", d, err)
	d, err = SessionCookies("linkedin", map[string]string{"li_at": "a"})
	add("linkedin", d, err)
	d, err = SessionCookies("twitter", map[string]string{"auth_token": "a", "ct0": "rotates"})
	add("twitter", d, err)
	// Rotating cookies are left out: the digest names the session, not the moment.
	again, _ := SessionCookies("twitter", map[string]string{"auth_token": "a", "ct0": "rotated"})
	if digests[again] != "twitter" {
		t.Fatal("a rotating cookie changed the digest")
	}
	for _, k := range []string{KindFixtureSession, KindFixtureKey, KindFixtureSecret, KindFixtureCookie, KindFixturePIN, KindFixtureDevice} {
		d, err = Token("fixture", k, "v")
		add(k, d, err)
	}
	if _, err = Token("fixture", "nope", "v"); !errors.Is(err, ErrKind) {
		t.Fatal("an unknown kind")
	}
	if _, err = SignalDevice("signal", aci[:15], 1); !errors.Is(err, ErrValue) {
		t.Fatal("a short ACI")
	}
	if _, err = Token("Bad Network", KindSlackToken, "v"); !errors.Is(err, ErrValue) {
		t.Fatal("a network name out of form")
	}
}
