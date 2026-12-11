// SPDX-License-Identifier: GPL-3.0-or-later

package netipcenv

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// testUUID is 00112233-4455-6677-8899-aabbccddeeff; testToken is its token as
// computed by XXH3_64bits of the in-tree C xxHash library.
var testUUID = [16]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}

const testToken = 0xc56cde21e711bf96

func TestTokenMatchesCHelper(t *testing.T) {
	tests := map[string]struct {
		id   [16]byte
		want uint64
	}{
		"test uuid": {id: testUUID, want: testToken},
		"zero uuid": {want: 0xd0a66a65c7528968},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := tokenFromID(tc.id); got != tc.want {
				t.Fatalf("token = %#x, want %#x", got, tc.want)
			}
		})
	}
}

func TestParseUUID(t *testing.T) {
	tests := map[string]struct {
		in     string
		wantOK bool
	}{
		"hyphenated":             {in: "00112233-4455-6677-8899-aabbccddeeff", wantOK: true},
		"compact":                {in: "00112233445566778899aabbccddeeff", wantOK: true},
		"upper case":             {in: "00112233-4455-6677-8899-AABBCCDDEEFF", wantOK: true},
		"hyphens anywhere":       {in: "0011-2233-4455-6677-8899aabbccddeeff", wantOK: true},
		"trailing input ignored": {in: "00112233445566778899aabbccddeeff-xyz", wantOK: true},
		"empty":                  {in: ""},
		"too short":              {in: "00112233-4455-6677-8899-aabbccddee"},
		"odd digit count":        {in: "00112233-4455-6677-8899-aabbccddeef"},
		"one hyphen":             {in: "00112233-445566778899aabbccddeeff"},
		"five hyphens":           {in: "0011-2233-4455-6677-8899-aabbccddeeff"},
		"double hyphen":          {in: "00112233--4455-6677-8899aabbccddeeff"},
		"hyphen inside a pair":   {in: "0-0112233-4455-6677-8899aabbccddeeff"},
		"not hex":                {in: "0011223g-4455-6677-8899-aabbccddeeff"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			id, ok := parseUUID(tc.in)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if ok && id != testUUID {
				t.Fatalf("id = %x, want %x", id, testUUID)
			}
		})
	}
}

func TestAuthToken(t *testing.T) {
	tests := map[string]struct {
		netdataID string
		systemdID string
		want      uint64
		wantErr   error
	}{
		"netdata invocation id":       {netdataID: "00112233445566778899aabbccddeeff", want: testToken},
		"systemd invocation id":       {systemdID: "00112233-4455-6677-8899-aabbccddeeff", want: testToken},
		"netdata id wins":             {netdataID: "00112233445566778899aabbccddeeff", systemdID: "ffeeddccbbaa99887766554433221100", want: testToken},
		"invalid netdata id skipped":  {netdataID: "not-a-uuid", systemdID: "00112233445566778899aabbccddeeff", want: testToken},
		"no invocation id":            {wantErr: ErrNoInvocationID},
		"only invalid invocation ids": {netdataID: "x", systemdID: "y", wantErr: ErrNoInvocationID},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv(envInvocationID, tc.netdataID)
			t.Setenv(envSystemdInvocation, tc.systemdID)
			got, err := AuthToken()
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("token = %#x, want %#x", got, tc.want)
			}
		})
	}
}

func TestRunDir(t *testing.T) {
	t.Run("environment wins verbatim", func(t *testing.T) {
		const dir = "/does/not/exist/but/is/used/as/is/"
		t.Setenv(envRunDir, dir)
		if got := RunDir(); got != dir {
			t.Fatalf("RunDir() = %q, want %q", got, dir)
		}
	})
	t.Run("detected without the environment", func(t *testing.T) {
		t.Setenv(envRunDir, "")
		got := RunDir()
		want := fallbackRunDir
		if runtime.GOOS != "windows" {
			for _, dir := range runDirCandidates(runtime.GOOS) {
				if isReadableDir(dir) {
					want = dir
					break
				}
			}
		}
		if got != want {
			t.Fatalf("RunDir() = %q, want %q", got, want)
		}
	})
}

func TestIsReadableDir(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tests := map[string]struct {
		path string
		want bool
	}{
		"directory": {path: dir, want: true},
		"file":      {path: file},
		"missing":   {path: filepath.Join(dir, "missing")},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := isReadableDir(tc.path); got != tc.want {
				t.Fatalf("isReadableDir(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}
