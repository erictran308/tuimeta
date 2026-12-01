// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !darwin

package keychain

// System is the system's keychain, which tuimeta uses only on macOS so far:
// elsewhere there's none, and what's stored stays as it was, unencrypted.
func System() Keychain { return nil }
