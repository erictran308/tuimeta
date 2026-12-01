// SPDX-License-Identifier: AGPL-3.0-or-later

// Package sealed encrypts what the helper stores on disk with a key the
// keychain keeps: AES-256-GCM, each value with a random nonce of its own and
// bound to where it's stored (its row), so a value moved to another row
// doesn't open there.
package sealed

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
)

// KeySize is a key's length in bytes.
const KeySize = 32

// version is the first byte of every sealed value, so another way of sealing
// can come later.
const version = 1

// ErrOpen is a sealed value that doesn't open with this key and place:
// another key's, moved from another row, or changed.
var ErrOpen = errors.New("sealed: doesn't open")

// Box seals and opens values with one key.
type Box struct {
	aead cipher.AEAD
}

// NewKey is a fresh random key.
func NewKey() []byte {
	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		panic("sealed: no randomness: " + err.Error())
	}
	return key
}

// New is a Box for key. The key isn't kept: the caller may overwrite it.
func New(key []byte) (*Box, error) {
	if len(key) != KeySize {
		return nil, errors.New("sealed: a key is 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// Seal encrypts plain for the place aad names.
func (b *Box) Seal(plain, aad []byte) []byte {
	out := make([]byte, 1+b.aead.NonceSize(), 1+b.aead.NonceSize()+len(plain)+b.aead.Overhead())
	out[0] = version
	if _, err := rand.Read(out[1:]); err != nil {
		panic("sealed: no randomness: " + err.Error())
	}
	return b.aead.Seal(out, out[1:], plain, aad)
}

// Open decrypts a value Seal made for the place aad names.
func (b *Box) Open(value, aad []byte) ([]byte, error) {
	n := b.aead.NonceSize()
	if len(value) < 1+n+b.aead.Overhead() || value[0] != version {
		return nil, ErrOpen
	}
	plain, err := b.aead.Open(nil, value[1:1+n], value[1+n:], aad)
	if err != nil {
		return nil, ErrOpen
	}
	return plain, nil
}
