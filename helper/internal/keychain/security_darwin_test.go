// SPDX-License-Identifier: AGPL-3.0-or-later

package keychain

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestSecurityToolKeepsSecretsInAKeychainFile runs macOS's security tool on
// a keychain file of its own, made for the test and deleted after: never the
// user's keychains (making one doesn't add it to their search list). It runs
// only when TM_KEYCHAIN_TEST=1.
func TestSecurityToolKeepsSecretsInAKeychainFile(t *testing.T) {
	if os.Getenv("TM_KEYCHAIN_TEST") != "1" {
		t.Skip("set TM_KEYCHAIN_TEST=1 to run the security tool on a keychain file of the test's own")
	}
	path := filepath.Join(t.TempDir(), "test.keychain-db")
	if out, err := exec.Command(tool, "create-keychain", "-p", "test", path).CombinedOutput(); err != nil {
		t.Fatalf("create-keychain: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command(tool, "delete-keychain", path).Run() })
	if out, err := exec.Command(tool, "unlock-keychain", "-p", "test", path).CombinedOutput(); err != nil {
		t.Fatalf("unlock-keychain: %v %s", err, out)
	}
	k := newSecurity(path)
	if _, err := k.Get(context.Background(), "messenger e2ee 00"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing secret gave %v", err)
	}
	secret := []byte{0, 1, 2, 250, '"', '\n', 0xff}
	// The label the helper uses, apostrophe and all, inside the double quotes.
	if err := k.Add(context.Background(), "messenger e2ee 00", "tuimeta: Messenger's encrypted chats", secret); err != nil {
		t.Fatal(err)
	}
	if err := k.Add(context.Background(), "messenger e2ee 00", "tuimeta test", []byte("other")); !errors.Is(err, ErrExists) {
		t.Fatalf("second add gave %v", err)
	}
	got, err := k.Get(context.Background(), "messenger e2ee 00")
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("got %v, %v", got, err)
	}
	if err := k.Add(context.Background(), `bad"name`, "x", secret); !errors.Is(err, ErrBadName) {
		t.Fatalf("a quote in a name gave %v", err)
	}
	if err := k.Delete(context.Background(), "messenger e2ee 00"); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Get(context.Background(), "messenger e2ee 00"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a deleted secret gave %v", err)
	}
	if err := k.Delete(context.Background(), "messenger e2ee 00"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleting it again gave %v", err)
	}
	// A locked keychain isn't tried: macOS asks for its password in a
	// dialog, on the screen of whoever runs the test.
}
