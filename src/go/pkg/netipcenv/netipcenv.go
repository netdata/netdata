// SPDX-License-Identifier: GPL-3.0-or-later

// Package netipcenv derives the netipc endpoint settings that every process
// of one Netdata Agent run shares: the run directory, which namespaces the
// endpoints, and the auth token, which every session handshake carries.
//
// It mirrors the C helpers (os_run_dir() and netipc_auth_token()), so a Go
// process and a C process of the same run reach the same endpoints with the
// same token.
package netipcenv

import (
	"errors"
	"os"
	"runtime"

	"github.com/zeebo/xxh3"
)

const (
	envRunDir             = "NETDATA_RUN_DIR"
	envInvocationID       = "NETDATA_INVOCATION_ID"
	envSystemdInvocation  = "INVOCATION_ID"
	fallbackRunDir        = "/tmp/netdata"
	invocationIDByteCount = 16
)

// ErrNoInvocationID means neither NETDATA_INVOCATION_ID nor INVOCATION_ID
// holds a valid UUID. The C helper generates a random ID in that case and
// exports it to its children; a Go process does not, because a random token
// never matches the token of any other process.
var ErrNoInvocationID = errors.New("netipcenv: no invocation ID in NETDATA_INVOCATION_ID or INVOCATION_ID")

// RunDir returns the Agent run directory.
//
// The Agent resolves the directory before it starts plugins and exports it
// as NETDATA_RUN_DIR, so a plugin normally gets that value. It is returned
// verbatim: Windows pipe names hash the run directory string, so both sides
// must use the same string. Without the variable, RunDir checks the same
// candidates as the C helper, without creating any directory.
func RunDir() string {
	if dir := os.Getenv(envRunDir); dir != "" {
		return dir
	}
	if runtime.GOOS == "windows" {
		return fallbackRunDir
	}
	for _, dir := range runDirCandidates(runtime.GOOS) {
		if isReadableDir(dir) {
			return dir
		}
	}
	return fallbackRunDir
}

func runDirCandidates(goos string) []string {
	switch goos {
	case "linux":
		return []string{"/run/netdata", "/var/run/netdata"}
	case "darwin":
		return []string{"/private/var/run/netdata", "/var/run/netdata"}
	case "freebsd":
		return []string{"/var/run/netdata"}
	default:
		return nil
	}
}

func isReadableDir(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	return err == nil && info.IsDir()
}

// AuthToken returns the netipc auth token of this Agent run: XXH3-64 of the
// 16 raw bytes of the invocation ID.
func AuthToken() (uint64, error) {
	id, err := InvocationID()
	if err != nil {
		return 0, err
	}
	return tokenFromID(id), nil
}

func tokenFromID(id [invocationIDByteCount]byte) uint64 {
	return xxh3.Hash(id[:])
}

// InvocationID returns the invocation ID of this Agent run, from
// NETDATA_INVOCATION_ID, then INVOCATION_ID (set by systemd).
func InvocationID() ([invocationIDByteCount]byte, error) {
	for _, name := range []string{envInvocationID, envSystemdInvocation} {
		if id, ok := parseUUID(os.Getenv(name)); ok {
			return id, nil
		}
	}
	return [invocationIDByteCount]byte{}, ErrNoInvocationID
}

// parseUUID accepts what the C uuid_parse_flexi() accepts: 32 hex digits
// with either no hyphens or exactly four, anywhere between digit pairs.
// Input after the 32nd digit is ignored.
func parseUUID(s string) ([invocationIDByteCount]byte, bool) {
	var id [invocationIDByteCount]byte
	hyphens, n, i := 0, 0, 0
	for i < len(s) && n < invocationIDByteCount {
		if s[i] == '-' {
			hyphens++
			if hyphens > 4 {
				return id, false
			}
			i++
			if i == len(s) {
				return id, false
			}
		}
		if i+1 >= len(s) {
			return id, false
		}
		hi, okHi := hexValue(s[i])
		lo, okLo := hexValue(s[i+1])
		if !okHi || !okLo {
			return id, false
		}
		id[n] = hi<<4 | lo
		n++
		i += 2
	}
	if n < invocationIDByteCount || (hyphens != 0 && hyphens != 4) {
		return id, false
	}
	return id, true
}

func hexValue(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}
