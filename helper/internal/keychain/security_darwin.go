// SPDX-License-Identifier: AGPL-3.0-or-later

package keychain

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// service is what every secret of tuimeta's is filed under in the Keychain.
const service = "tuimeta"

// tool is macOS's own keychain tool: the helper is pure Go, so it can't
// call the Security framework itself. Items it adds trust only it, so
// reading them back never asks the user anything.
const tool = "/usr/bin/security"

// toolWait bounds a call: a locked keychain may ask for the login password
// in a dialog, which takes a person a while.
const toolWait = 2 * time.Minute

// System is macOS's Keychain: the login keychain, or whichever the user made
// their default.
func System() Keychain { return &security{} }

// security keeps secrets with the security tool, in file (a keychain file;
// "" for the user's default one).
type security struct {
	file string
}

// newSecurity is a Keychain in the keychain file at path (tests).
func newSecurity(path string) *security { return &security{file: path} }

func (k *security) Get(ctx context.Context, name string) ([]byte, error) {
	if !safe(name) {
		return nil, ErrBadName
	}
	args := []string{"find-generic-password", "-s", service, "-a", name, "-w"}
	if k.file != "" {
		args = append(args, k.file)
	}
	out, err := run(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	secret, err := base64.StdEncoding.AppendDecode(nil, bytes.TrimSpace(out))
	clear(out)
	if err != nil {
		return nil, ErrBadSecret
	}
	return secret, nil
}

func (k *security) Add(ctx context.Context, name, label string, secret []byte) error {
	if !safe(name) || !safe(label) {
		return ErrBadName
	}
	// The secret goes on the tool's standard input, as a command of its
	// interactive mode: on its command line any process could read it.
	// Base64 has no quotes or spaces for that command's parser to read. It's
	// written straight into a buffer made its size first, never through a
	// string or a buffer that grows, so the one copy is cleared after.
	head := fmt.Sprintf("add-generic-password -s %s -a \"%s\" -l \"%s\" -w ", service, name, label)
	tail := "\n"
	if k.file != "" {
		tail = fmt.Sprintf(" \"%s\"\n", k.file)
	}
	cmd := make([]byte, 0, len(head)+base64.StdEncoding.EncodedLen(len(secret))+len(tail))
	cmd = append(cmd, head...)
	cmd = base64.StdEncoding.AppendEncode(cmd, secret)
	cmd = append(cmd, tail...)
	defer clear(cmd)
	_, err := run(ctx, cmd, "-i")
	return err
}

func (k *security) Delete(ctx context.Context, name string) error {
	if !safe(name) {
		return ErrBadName
	}
	args := []string{"delete-generic-password", "-s", service, "-a", name}
	if k.file != "" {
		args = append(args, k.file)
	}
	_, err := run(ctx, nil, args...)
	return err
}

// Usable checks that the default keychain, where Add keeps a secret, is
// there and among those Get searches. Neither call reads a secret, so
// neither asks the user anything.
func (k *security) Usable(ctx context.Context) error {
	if k.file != "" {
		_, err := os.Stat(k.file)
		return err
	}
	out, err := run(ctx, nil, "default-keychain", "-d", "user")
	if err != nil {
		return err
	}
	def := keychainPath(out)
	if def == "" {
		return errors.New("keychain: there's no default keychain")
	}
	if _, err := os.Stat(def); err != nil {
		return fmt.Errorf("keychain: the default keychain isn't there: %w", err)
	}
	list, err := run(ctx, nil, "list-keychains", "-d", "user")
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(list)) {
		if p := keychainPath([]byte(line)); p != "" && filepath.Clean(p) == filepath.Clean(def) {
			return nil
		}
	}
	return errors.New("keychain: the default keychain isn't searched")
}

// safe reports whether s can go in a command of the tool's interactive mode
// between double quotes as it is.
func safe(s string) bool {
	return s != "" && !strings.ContainsAny(s, "\"\\\n\r\x00")
}

// run runs the tool with stdin (nil for none) and says what it wrote on its
// standard output. Its environment is only what it needs to find the user's
// keychains; nothing it writes is passed on (its messages name items).
func run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, toolWait)
	defer cancel()
	c := exec.CommandContext(ctx, tool, args...)
	c.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=/usr/bin:/bin"}
	c.Dir = "/"
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	var stdout bytes.Buffer
	c.Stdout = &stdout
	err := c.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return stdout.Bytes(), nil
	case errors.As(err, &exit) && exit.ExitCode() == 44:
		return nil, ErrNotFound // errSecItemNotFound
	case errors.As(err, &exit) && exit.ExitCode() == 45:
		return nil, ErrExists // errSecDuplicateItem
	case errors.As(err, &exit):
		return nil, fmt.Errorf("keychain: the security tool said no (%d)", exit.ExitCode())
	}
	return nil, fmt.Errorf("keychain: the security tool didn't run: %w", err)
}
