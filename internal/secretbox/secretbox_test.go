package secretbox

import (
	"bytes"
	"errors"
	"testing"
)

func key(b byte) []byte { return bytes.Repeat([]byte{b}, KeySize) }

func TestRoundTrip(t *testing.T) {
	box, err := New(key(1))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := box.Seal([]byte("secret-key"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("secret-key")) {
		t.Fatal("plaintext visible in the sealed value")
	}
	got, err := box.Open(sealed)
	if err != nil || string(got) != "secret-key" {
		t.Fatalf("Open = %q, %v", got, err)
	}
	again, _ := box.Seal([]byte("secret-key"))
	if bytes.Equal(sealed, again) {
		t.Fatal("two seals of one value are identical: the nonce is reused")
	}
}

func TestWrongKeyAndTampering(t *testing.T) {
	a, _ := New(key(1))
	b, _ := New(key(2))
	sealed, _ := a.Seal([]byte("x"))
	if _, err := b.Open(sealed); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("wrong key: %v", err)
	}
	sealed[len(sealed)-1] ^= 1
	if _, err := a.Open(sealed); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("tampered: %v", err)
	}
	if _, err := a.Open([]byte{1, 2, 3}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("short: %v", err)
	}
}

func TestKeySize(t *testing.T) {
	if _, err := New(make([]byte, 16)); err == nil {
		t.Fatal("a 16-byte key must be refused")
	}
}
