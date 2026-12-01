// SPDX-License-Identifier: AGPL-3.0-or-later

package sealed

import (
	"bytes"
	"errors"
	"testing"
)

func TestAValueOpensOnlyWithItsKeyAndPlace(t *testing.T) {
	b, err := New(NewKey())
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("my bank PIN is 4321")
	v := b.Seal(plain, []byte("row 1"))
	if bytes.Contains(v, plain) {
		t.Fatal("the sealed value holds the text")
	}
	if got, err := b.Open(v, []byte("row 1")); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := b.Open(v, []byte("row 2")); !errors.Is(err, ErrOpen) {
		t.Errorf("another row opened it: %v", err)
	}
	other, _ := New(NewKey())
	if _, err := other.Open(v, []byte("row 1")); !errors.Is(err, ErrOpen) {
		t.Errorf("another key opened it: %v", err)
	}
	changed := append([]byte(nil), v...)
	changed[len(changed)-1] ^= 1
	if _, err := b.Open(changed, []byte("row 1")); !errors.Is(err, ErrOpen) {
		t.Errorf("a changed value opened: %v", err)
	}
	if _, err := b.Open(plain, nil); !errors.Is(err, ErrOpen) {
		t.Errorf("a value never sealed opened: %v", err)
	}
	if bytes.Equal(b.Seal(plain, nil), b.Seal(plain, nil)) {
		t.Error("the same text sealed twice came out the same")
	}
}

func TestAKeyMustBe32Bytes(t *testing.T) {
	if _, err := New(make([]byte, 16)); err == nil {
		t.Error("a 16-byte key was taken")
	}
}
