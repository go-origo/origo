package session

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"fmt"
)

// keyring is the Cipher of Config.Key: AES-256-GCM. The first key seals, all open.
type keyring []cipher.AEAD

// cipherVersion starts every ciphertext, before the nonce.
const cipherVersion = 1

var errDecrypt = errors.New("session: the data can't be decrypted")

func newKeyring(key string, previous []string) (Cipher, error) {
	if key == "" {
		return nil, errors.New("SESSION_KEY is not set: the cookie driver and SESSION_ENCRYPT need it (openssl rand -base64 32)")
	}
	a, err := newAEAD(key)
	if err != nil {
		return nil, fmt.Errorf("SESSION_KEY %w", err)
	}
	ring := keyring{a}
	for i, k := range previous {
		if a, err = newAEAD(k); err != nil {
			return nil, fmt.Errorf("SESSION_PREVIOUS_KEYS[%d] %w", i, err)
		}
		ring = append(ring, a)
	}
	return ring, nil
}

func newAEAD(key string) (cipher.AEAD, error) {
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("must be 32 bytes in standard base64 (openssl rand -base64 32)")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (k keyring) Seal(plaintext, additional []byte) ([]byte, error) {
	return append([]byte{cipherVersion}, k[0].Seal(nil, nil, plaintext, additional)...), nil //nolint:gosec // G407: the AEAD makes the nonce itself
}

func (k keyring) Open(ciphertext, additional []byte) ([]byte, error) {
	if len(ciphertext) == 0 || ciphertext[0] != cipherVersion {
		return nil, errDecrypt
	}
	for _, a := range k {
		if plain, err := a.Open(nil, nil, ciphertext[1:], additional); err == nil {
			return plain, nil
		}
	}
	return nil, errDecrypt
}
