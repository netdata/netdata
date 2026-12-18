// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package fail2ban

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNDSudoFail2banClient_Arguments(t *testing.T) {
	useFakeNDSudo(t, `printf '%s|' "$@"`)

	for name, tc := range map[string]struct {
		useHostSocket  bool
		wantStatus     string
		wantJailStatus string
	}{
		"Agent on the host": {
			wantStatus:     "fail2ban-client-status|",
			wantJailStatus: "fail2ban-client-status-jail|--jail|sshd|",
		},
		"Agent in a container": {
			useHostSocket:  true,
			wantStatus:     "fail2ban-client-status-socket|",
			wantJailStatus: "fail2ban-client-status-jail-socket|--jail|sshd|",
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := newTestClient()
			client.useHostSocket = tc.useHostSocket

			output, err := client.status()
			require.NoError(t, err)
			assert.Equal(t, tc.wantStatus, string(output))

			output, err = client.jailStatus("sshd")
			require.NoError(t, err)
			assert.Equal(t, tc.wantJailStatus, string(output))
		})
	}
}

func TestNDSudoFail2banClient_JailStatusErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		script       string
		wantNotFound bool
	}{
		"unknown jail": {
			script: `echo "ERROR   NOK: ('sshd',)" >&2
echo "Sorry but the jail 'sshd' does not exist"
exit 255`,
			wantNotFound: true,
		},
		"Fail2ban is not running": {
			script: `echo "ERROR   Failed to access socket path: /var/run/fail2ban/fail2ban.sock. Is fail2ban running?" >&2
exit 255`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			useFakeNDSudo(t, tc.script)

			_, err := newTestClient().jailStatus("sshd")
			if tc.wantNotFound {
				require.ErrorIs(t, err, errJailNotFound)
				return
			}
			require.ErrorContains(t, err, "Is fail2ban running?")
			assert.NotErrorIs(t, err, errJailNotFound)
		})
	}
}

func newTestClient() *ndsudoFail2banClient {
	return &ndsudoFail2banClient{
		timeout: 5 * time.Second,
	}
}

func useFakeNDSudo(t *testing.T, script string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ndsudo")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755))
	t.Cleanup(ndexec.SetRunnerPathsForTests("", path))
}
