package token

import (
	"errors"
	"testing"
	"time"
)

var key = []byte("0123456789abcdef0123456789abcdef")

func TestTokenRoundTrip(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	tok := Sign(key, "sess-1", now.Add(time.Minute))
	id, err := Verify(key, tok, now)
	if err != nil || id != "sess-1" {
		t.Fatalf("Verify = %q, %v", id, err)
	}
}

func TestTokenRejectsTamperedAndExpired(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	tok := Sign(key, "sess-1", now.Add(time.Minute))
	b := []byte(tok)
	b[len(b)-2] ^= 1
	if _, err := Verify(key, string(b), now); !errors.Is(err, ErrBadToken) {
		t.Fatalf("tampered: %v", err)
	}
	if _, err := Verify(key, tok, now.Add(2*time.Minute)); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired: %v", err)
	}
	if _, err := Verify(key, "garbage", now); !errors.Is(err, ErrBadToken) {
		t.Fatalf("garbage: %v", err)
	}
}

func TestTokenRejectsOtherKey(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	tok := Sign(key, "sess-1", now.Add(time.Minute))
	if _, err := Verify([]byte("another-key-another-key-another!!"), tok, now); !errors.Is(err, ErrBadToken) {
		t.Fatalf("other key: %v", err)
	}
}
