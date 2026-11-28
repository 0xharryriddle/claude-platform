// Package token signs and verifies the short-lived sandbox identity token:
// base64url(sessionID | expiresUnix | HMAC-SHA256(key, sessionID | expiresUnix)).
package token

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"
)

var (
	ErrBadToken = errors.New("invalid sandbox token")
	ErrExpired  = errors.New("sandbox token expired")
)

func mac(key []byte, msg string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(msg))
	return h.Sum(nil)
}

// Sign issues a token for sessionID valid until exp.
func Sign(key []byte, sessionID string, exp time.Time) string {
	msg := sessionID + "|" + strconv.FormatInt(exp.Unix(), 10)
	raw := msg + "|" + base64.RawURLEncoding.EncodeToString(mac(key, msg))
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// Verify returns the session the token was issued for.
func Verify(key []byte, tok string, now time.Time) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return "", ErrBadToken
	}
	parts := strings.Split(string(raw), "|")
	if len(parts) != 3 {
		return "", ErrBadToken
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(sig, mac(key, parts[0]+"|"+parts[1])) {
		return "", ErrBadToken
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "", ErrBadToken
	}
	if now.Unix() >= exp {
		return "", ErrExpired
	}
	return parts[0], nil
}
