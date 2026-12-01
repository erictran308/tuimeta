// SPDX-License-Identifier: AGPL-3.0-or-later

// Package keychain keeps the few secrets the helper encrypts what it stores
// with, in the system's own keychain: macOS's Keychain, where they're
// encrypted with the user's login password and stay out of the data folder
// (and so out of its copies and backups). Elsewhere there's none yet, and
// what's stored stays unencrypted, as before.
package keychain

import (
	"context"
	"errors"
	"strings"
	"sync"
)

// Keychain keeps secrets by name. Each call ends with ctx: one waiting on
// the keychain's password dialog is given up with it.
type Keychain interface {
	// Get is the secret kept under name. ErrNotFound means there's none;
	// any other error means the keychain couldn't be asked (locked, or the
	// user refused), and the secret may well still be there.
	Get(ctx context.Context, name string) ([]byte, error)
	// Add keeps a new secret under name, labelled label in the system's
	// keychain app. One already kept under name is never replaced: that's
	// ErrExists.
	Add(ctx context.Context, name, label string, secret []byte) error
	// Delete forgets the secret kept under name; ErrNotFound when there's
	// none.
	Delete(ctx context.Context, name string) error
	// Usable is nil when what Add keeps, Get can find: only then does
	// ErrNotFound mean a secret is gone. With HOME pointing elsewhere, or
	// the default keychain left out of the ones searched, every secret
	// looks gone.
	Usable(ctx context.Context) error
}

var (
	ErrNotFound = errors.New("keychain: no such secret")
	ErrExists   = errors.New("keychain: a secret with that name is kept already")
	// ErrBadName is a name or label the keychain's tool couldn't be given
	// safely (a quote, a backslash or a line break in it).
	ErrBadName = errors.New("keychain: name not allowed")
	// ErrBadSecret is an item kept under the name that isn't a secret this
	// package kept (something else wrote it): no use to anything.
	ErrBadSecret = errors.New("keychain: the item isn't a secret tuimeta kept")
)

// Memory is a keychain that keeps its secrets in memory, for tests. Refuse,
// when set, is what every call answers instead; Unusable is what Usable
// answers.
type Memory struct {
	mu       sync.Mutex
	secrets  map[string][]byte
	Refuse   error
	Unusable error
}

// NewMemory is an empty Memory.
func NewMemory() *Memory { return &Memory{secrets: map[string][]byte{}} }

func (k *Memory) Get(_ context.Context, name string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.Refuse != nil {
		return nil, k.Refuse
	}
	s, ok := k.secrets[name]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), s...), nil
}

func (k *Memory) Add(_ context.Context, name, _ string, secret []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.Refuse != nil {
		return k.Refuse
	}
	if _, ok := k.secrets[name]; ok {
		return ErrExists
	}
	k.secrets[name] = append([]byte(nil), secret...)
	return nil
}

func (k *Memory) Delete(_ context.Context, name string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.Refuse != nil {
		return k.Refuse
	}
	if _, ok := k.secrets[name]; !ok {
		return ErrNotFound
	}
	delete(k.secrets, name)
	return nil
}

func (k *Memory) Usable(context.Context) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.Unusable
}

// keychainPath is the keychain file named on the first line of what the
// security tool prints for one: indented, between double quotes.
func keychainPath(out []byte) string {
	line, _, _ := strings.Cut(string(out), "\n")
	return strings.Trim(strings.TrimSpace(line), `"`)
}

// Names is every name kept (tests).
func (k *Memory) Names() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []string
	for n := range k.secrets {
		out = append(out, n)
	}
	return out
}
