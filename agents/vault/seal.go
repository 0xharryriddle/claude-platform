package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"fmt"
)

// KeyID names the master key a secret was sealed with (for future rotation).
const KeyID = "k1"

// Sealed is an encrypted secret as stored.
type Sealed struct {
	KeyID      string
	Nonce      []byte
	Ciphertext []byte
}

// additional data binds a ciphertext to its org and integration, so a row
// copied to another org cannot be opened there.
func ad(orgID, integration string) []byte { return []byte(orgID + "|" + integration) }

func aead(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts with AES-256-GCM and a random nonce.
func Seal(key []byte, orgID, integration string, plaintext []byte) (nonce, ciphertext []byte, err error) {
	g, err := aead(key)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	return nonce, g.Seal(nil, nonce, plaintext, ad(orgID, integration)), nil
}

// Open decrypts and authenticates.
func Open(key []byte, orgID, integration string, nonce, ciphertext []byte) ([]byte, error) {
	g, err := aead(key)
	if err != nil {
		return nil, err
	}
	return g.Open(nil, nonce, ciphertext, ad(orgID, integration))
}

// LoadKey decodes VAULT_MASTER_KEY (base64 of exactly 32 bytes).
func LoadKey(b64 string) ([]byte, error) {
	k, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("VAULT_MASTER_KEY is not base64: %w", err)
	}
	if len(k) != 32 {
		return nil, fmt.Errorf("VAULT_MASTER_KEY must be 32 bytes, got %d", len(k))
	}
	return k, nil
}
