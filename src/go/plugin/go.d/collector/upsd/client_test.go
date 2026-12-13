// SPDX-License-Identifier: GPL-3.0-or-later

package upsd

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testUsername = "s3cr3t-user"
	testPassword = "s3cr3t-password"
)

// fakeSocket replays a canned response per command, or per command verb when the command has none.
type fakeSocket struct {
	responses map[string][]string
}

func (f *fakeSocket) Connect() error    { return nil }
func (f *fakeSocket) Disconnect() error { return nil }

func (f *fakeSocket) Command(command string, process socket.Processor) error {
	command = strings.TrimSuffix(command, "\n")
	lines, ok := f.responses[command]
	if !ok {
		verb, _, _ := strings.Cut(command, " ")
		lines = f.responses[verb]
	}
	for _, line := range lines {
		if more, err := process([]byte(line)); err != nil || !more {
			return err
		}
	}
	return nil
}

func TestUpsdClient_commandErrorsDoNotLeakCredentials(t *testing.T) {
	tests := map[string]struct {
		command        string
		responses      map[string][]string
		wantUpsdError  bool
		wantContains   string
		wantNotContain string
	}{
		"username protocol error is redacted": {
			command: fmt.Sprintf(commandUsername, testUsername),
			responses: map[string][]string{
				"USERNAME": {"ERR ACCESS-DENIED"},
			},
			wantUpsdError:  true,
			wantContains:   "USERNAME",
			wantNotContain: testUsername,
		},
		"password protocol error is redacted": {
			command: fmt.Sprintf(commandPassword, testPassword),
			responses: map[string][]string{
				"PASSWORD": {"ERR ACCESS-DENIED"},
			},
			wantUpsdError:  true,
			wantContains:   "PASSWORD",
			wantNotContain: testPassword,
		},
		"username empty response is redacted": {
			command:        fmt.Sprintf(commandUsername, testUsername),
			responses:      map[string][]string{},
			wantContains:   "USERNAME",
			wantNotContain: testUsername,
		},
		"password empty response is redacted": {
			command:        fmt.Sprintf(commandPassword, testPassword),
			responses:      map[string][]string{},
			wantContains:   "PASSWORD",
			wantNotContain: testPassword,
		},
		"list ups protocol error is unchanged": {
			command: commandListUPS,
			responses: map[string][]string{
				"LIST": {"ERR UNKNOWN-COMMAND"},
			},
			wantUpsdError: true,
			wantContains:  commandListUPS,
		},
		"list var protocol error keeps ups name": {
			command: fmt.Sprintf(commandListVar, "ups1"),
			responses: map[string][]string{
				"LIST": {"ERR VAR-NOT-SUPPORTED"},
			},
			wantUpsdError: true,
			wantContains:  "LIST VAR ups1",
		},
		"list ups empty response is unchanged": {
			command:      commandListUPS,
			responses:    map[string][]string{},
			wantContains: commandListUPS,
		},
		"logout empty response is unchanged": {
			command:      commandLogout,
			responses:    map[string][]string{},
			wantContains: commandLogout,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			client := &upsdClient{
				conn: &fakeSocket{
					responses: tt.responses,
				},
			}

			_, err := client.sendCommand(tt.command)

			require.Error(t, err)
			// An empty response means the peer closed the connection: the
			// caller must drop it, so it must not be an upsd command error.
			assert.Equal(t, tt.wantUpsdError, errors.Is(err, errUpsdCommand))
			assert.Contains(t, err.Error(), tt.wantContains)

			if tt.wantNotContain != "" {
				assert.NotContains(t, err.Error(), tt.wantNotContain)
			}
		})
	}
}

func TestUpsdClient_IncompleteList(t *testing.T) {
	for name, tc := range map[string]struct {
		command string
		lines   []string
	}{
		"truncated inventory": {commandListUPS, []string{"BEGIN LIST UPS"}},
		"truncated readings":  {"LIST VAR lab", []string{"BEGIN LIST VAR lab", "VAR lab ups.load \"35\""}},
		"missing opener":      {commandListUPS, []string{"END LIST UPS"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := upsdClient{
				conn: &fakeSocket{
					responses: map[string][]string{"LIST": tc.lines},
				},
			}
			_, err := c.sendCommand(tc.command)
			require.Error(t, err)
			assert.NotErrorIs(t, err, errUpsdCommand)
		})
	}
}

func TestUpsdClient_upsUnits(t *testing.T) {
	tests := map[string]struct {
		responses map[string][]string
		want      []upsUnit
		wantErr   bool
	}{
		"every listed UPS with its variables": {
			responses: map[string][]string{
				"LIST UPS": {"BEGIN LIST UPS", `UPS rack1 "Rack UPS"`, `UPS lab "Lab UPS"`, "END LIST UPS"},
				"LIST VAR rack1": {
					"BEGIN LIST VAR rack1",
					`VAR rack1 ups.status "OL CHRG"`,
					`VAR rack1 device.model "Smart-UPS 1500"`,
					"END LIST VAR rack1",
				},
				"LIST VAR lab": {"BEGIN LIST VAR lab", `VAR lab battery.charge "100"`, "END LIST VAR lab"},
			},
			want: []upsUnit{
				{
					name: "rack1",
					vars: map[string]string{"ups.status": "OL CHRG", "device.model": "Smart-UPS 1500"},
				},
				{
					name: "lab",
					vars: map[string]string{"battery.charge": "100"},
				},
			},
		},
		"short variable lines are skipped": {
			responses: map[string][]string{
				"LIST UPS":     {"BEGIN LIST UPS", `UPS lab ""`, "END LIST UPS"},
				"LIST VAR lab": {"BEGIN LIST VAR lab", "VAR lab ups.load", `VAR lab ups.load "35"`, "END LIST VAR lab"},
			},
			want: []upsUnit{
				{
					name: "lab",
					vars: map[string]string{"ups.load": "35"},
				},
			},
		},
		"no UPS": {
			responses: map[string][]string{
				"LIST UPS": {"BEGIN LIST UPS", "END LIST UPS"},
			},
			want: nil,
		},
		"invalid UPS entry": {
			responses: map[string][]string{
				"LIST UPS": {"BEGIN LIST UPS", "UPS", "END LIST UPS"},
			},
			wantErr: true,
		},
		"stale UPS fails the listing": {
			responses: map[string][]string{
				"LIST UPS":     {"BEGIN LIST UPS", `UPS lab "Lab UPS"`, "END LIST UPS"},
				"LIST VAR lab": {"ERR DATA-STALE"},
			},
			wantErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client := &upsdClient{
				conn: &fakeSocket{
					responses: test.responses,
				},
			}

			units, err := client.upsUnits()

			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, units)
		})
	}
}
