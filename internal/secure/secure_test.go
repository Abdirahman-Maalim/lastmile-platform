package secure

import (
	"bytes"
	"strings"
	"testing"
)

func testKeys(t *testing.T) *Keys {
	t.Helper()
	k, err := NewKeys(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestEncryptRoundTripAndPurposeBinding(t *testing.T) {
	k := testKeys(t)
	ct, err := k.Encrypt([]byte("+254700000001"), "sim.msisdn")
	if err != nil {
		t.Fatal(err)
	}
	pt, err := k.Decrypt(ct, "sim.msisdn")
	if err != nil || string(pt) != "+254700000001" {
		t.Fatalf("round trip failed: %q %v", pt, err)
	}
	if _, err := k.Decrypt(ct, "plan.trigger_secret"); err == nil {
		t.Fatal("ciphertext opened under the wrong purpose")
	}
	ct[len(ct)-1] ^= 1
	if _, err := k.Decrypt(ct, "sim.msisdn"); err == nil {
		t.Fatal("tampered ciphertext opened")
	}
}

func TestNewKeysRejectsShortKey(t *testing.T) {
	if _, err := NewKeys(make([]byte, 16)); err == nil {
		t.Fatal("expected error for a 16-byte key")
	}
}

func TestTokenRoundTrip(t *testing.T) {
	// Many rounds: an earlier encoding broke on random characters.
	for i := 0; i < 2000; i++ {
		tok, prefix, hash, err := NewToken(KindAPIKey)
		if err != nil {
			t.Fatal(err)
		}
		p, h, err := ParseToken(KindAPIKey, tok)
		if err != nil || p != prefix || !HashesEqual(h, hash) {
			t.Fatalf("parse mismatch for %q: %v", tok, err)
		}
	}
	tok, _, _, _ := NewToken(KindAPIKey)
	if _, _, err := ParseToken(KindProbeToken, tok); err == nil {
		t.Fatal("API key accepted as a probe token")
	}
	upper := "lmk_" + strings.ToUpper(tok[4:])
	for _, bad := range []string{"", "lmk", "lmk_a_b", tok + "x", "lmk__" + tok[13:], upper} {
		if _, _, err := ParseToken(KindAPIKey, bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestLookupHashIsKeyed(t *testing.T) {
	a := testKeys(t)
	b, _ := NewKeys(bytes.Repeat([]byte{8}, 32))
	if bytes.Equal(a.LookupHash("x"), b.LookupHash("x")) {
		t.Fatal("lookup hash does not depend on the key")
	}
	if !bytes.Equal(a.LookupHash("x"), a.LookupHash("x")) {
		t.Fatal("lookup hash is not deterministic")
	}
}
