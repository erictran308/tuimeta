// SPDX-License-Identifier: AGPL-3.0-or-later

package keychain

import (
	"context"
	"errors"
	"testing"
)

func TestMemoryKeepsASecretAndNeverReplacesIt(t *testing.T) {
	k := NewMemory()
	if _, err := k.Get(context.Background(), "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty keychain gave %v", err)
	}
	if err := k.Add(context.Background(), "a", "label", []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := k.Add(context.Background(), "a", "label", []byte("two")); !errors.Is(err, ErrExists) {
		t.Fatalf("second add gave %v", err)
	}
	if got, err := k.Get(context.Background(), "a"); err != nil || string(got) != "one" {
		t.Fatalf("got %q, %v", got, err)
	}
	k.Refuse = errors.New("locked")
	if _, err := k.Get(context.Background(), "a"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("a refusing keychain gave %v", err)
	}
}

func TestTheSecurityToolsKeychainPathIsReadFromBetweenItsQuotes(t *testing.T) {
	for out, want := range map[string]string{
		"    \"/Users/someone/Library/Keychains/login.keychain-db\"\n": "/Users/someone/Library/Keychains/login.keychain-db",
		"    \"/a b/c.keychain\"\n    \"/other.keychain\"\n":           "/a b/c.keychain",
		"": "",
	} {
		if got := keychainPath([]byte(out)); got != want {
			t.Errorf("%q gave %q", out, got)
		}
	}
}
