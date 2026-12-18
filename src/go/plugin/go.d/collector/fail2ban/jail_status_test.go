// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package fail2ban

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseJailNames(t *testing.T) {
	for name, tc := range map[string]struct {
		output  string
		want    []string
		wantErr string
	}{
		"several jails": {
			output: string(dataStatus),
			want:   []string{"sshd", "dovecot"},
		},
		"one jail": {
			output: "Status\n|- Number of jail:\t1\n`- Jail list:\tsshd\n",
			want:   []string{"sshd"},
		},
		"names with spaces and commas": {
			output: "Status\n|- Number of jail:\t4\n`- Jail list:\t pad , a,b, my jail, sshd\n",
			want:   []string{" pad ", "a,b", "my jail", "sshd"},
		},
		"no jails": {
			output:  "Status\n|- Number of jail:\t0\n`- Jail list:\t\n",
			wantErr: "no active jails",
		},
		"no output": {
			wantErr: `no "Jail list" in the fail2ban-client output`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseJailNames([]byte(tc.output))
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestParseJailStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		output  string
		want    jailStatus
		wantErr string
	}{
		"complete status": {
			output: string(dataJailStatus),
			want: jailStatus{
				name:   "sshd",
				failed: 10,
				banned: 30,
			},
		},
		"no failed count": {
			output:  "Currently banned:\t1",
			wantErr: `no "Currently failed" in the fail2ban-client output`,
		},
		"no banned count": {
			output:  "Currently failed:\t1",
			wantErr: `no "Currently banned" in the fail2ban-client output`,
		},
		"count is not a number": {
			output:  "Currently failed:\tN/A\nCurrently banned:\t1",
			wantErr: `parse "Currently failed": strconv.ParseInt: parsing "N/A": invalid syntax`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseJailStatus("sshd", []byte(tc.output))
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
