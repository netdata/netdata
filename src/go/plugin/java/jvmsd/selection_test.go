// SPDX-License-Identifier: GPL-3.0-or-later

package jvmsd

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

func TestSelection(t *testing.T) {
	applications := []string{"orders", "orders-api", "billing", "billing-test", "ledger", "two words"}
	tests := map[string]struct {
		config config
		// want has the applications that get the load of the settings.
		want []string
		// wantTest is a part of the reason why Test fails.
		wantTest string
	}{
		"all": {
			config: config{
				Load:    "runtime",
				Include: new("*"),
			},
			want: applications,
		},
		"all except some": {
			config: config{
				Load:    "runtime",
				Include: new("!billing* !ledger *"),
			},
			want: []string{"orders", "orders-api", "two words"},
		},
		"only some": {
			config: config{
				Load:    "startup",
				Include: new("ledger orders*"),
			},
			want: []string{"orders", "orders-api", "ledger"},
		},
		"an exception in a group": {
			config: config{
				Load:    "runtime",
				Include: new("\tbilling-test  !billing* * "),
			},
			want: []string{"orders", "orders-api", "billing-test", "ledger", "two words"},
		},
		"none of the others": {
			config: config{
				Load:    "runtime",
				Include: new("orders !*"),
			},
			want: []string{"orders"},
		},
		"never": {
			config: config{
				Load:    "never",
				Include: new("*"),
			},
			want: applications,
		},
		"a space in a name": {
			config: config{
				Load:    "runtime",
				Include: new("two?words"),
			},
			want: []string{"two words"},
		},
		"upper case in an exclusion": {
			config: config{
				Load:    "runtime",
				Include: new("!Ledger *"),
			},
			want:     applications,
			wantTest: "no running application matches pattern 1 of include. ",
		},
		"more than one unknown name": {
			config: config{
				Load:    "runtime",
				Include: new("!ledgr, orders !biling* !shop *"),
			},
			want:     applications,
			wantTest: "no running application matches patterns 1, 3 and 4 of include. ",
		},
		"exception after its group": {
			config: config{
				Load:    "runtime",
				Include: new("bill* !billing-test"),
			},
			want:     []string{"billing", "billing-test"},
			wantTest: "an earlier pattern already decides the opposite for every application that matches pattern 2 of include. ",
		},
		"exception that is in part too late": {
			config: config{
				Load:    "runtime",
				Include: new("billing-test !billing* *"),
			},
			want: []string{"orders", "orders-api", "billing-test", "ledger", "two words"},
		},
		"pattern that repeats another": {
			config: config{
				Load:    "runtime",
				Include: new("orders* orders-api"),
			},
			want: []string{"orders", "orders-api"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(test.config)
			require.NoError(t, err)
			s, err := newSelection(raw)
			require.NoError(t, err)
			for _, application := range applications {
				want := "never"
				if slices.Contains(test.want, application) {
					want = string(test.config.Load)
				}
				assert.Equal(t, want, s.loadOf(application), application)
			}
			err = s.test(applications)
			if test.wantTest == "" {
				require.NoError(t, err)
				return
			}
			requirePublic(t, err, test.wantTest)
		})
	}
}

func TestRefusedSettings(t *testing.T) {
	tests := map[string]struct {
		config config
		want   string
	}{
		"unknown load": {
			config: config{
				Load:    "runtim",
				Include: new("*"),
			},
			want: `load must be "never", "startup" or "runtime"`,
		},
		"no pattern": {
			config: config{
				Load: "runtime",
			},
			want: "include is empty, ",
		},
		"only spaces": {
			config: config{
				Load:    "runtime",
				Include: new(" \t"),
			},
			want: "include is empty, ",
		},
		"open bracket": {
			config: config{
				Load:    "runtime",
				Include: new("orders !bill[ing *"),
			},
			want: "pattern 2 of include has a syntax error",
		},
		"exclusion without a name": {
			config: config{
				Load:    "runtime",
				Include: new("! billing *"),
			},
			want: "pattern 1 of include has a syntax error",
		},
		"only exclusions": {
			config: config{
				Load:    "runtime",
				Include: new("!billing* !ledger"),
			},
			want: "include only excludes applications, ",
		},
		"exclusion after all": {
			config: config{
				Load:    "runtime",
				Include: new("* !billing"),
			},
			want: "pattern 1 of include matches every application, ",
		},
		"another way to write all": {
			config: config{
				Load:    "runtime",
				Include: new("orders ** !billing"),
			},
			want: "pattern 2 of include matches every application, ",
		},
		"pattern after all exclusions": {
			config: config{
				Load:    "runtime",
				Include: new("!* orders"),
			},
			want: "pattern 1 of include matches every application, ",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(test.config)
			require.NoError(t, err)
			_, err = newSelection(raw)
			requirePublic(t, err, test.want)
		})
	}
}

// A file can have more or other settings than the form.
func TestSettingsInAFile(t *testing.T) {
	for _, settings := range []string{`{}`, `null`, `{"load": null}`, `{"load": ""}`} {
		s, err := newSelection([]byte(settings))
		require.NoError(t, err, settings)
		assert.Equal(t, "never", s.loadOf("orders"), settings)
		assert.NoError(t, s.test(nil), settings)
	}
	for _, settings := range []string{
		`{"load": "runtime", "exclude": "billing"}`,
		`{"load": "runtime", "include": ["orders"]}`,
		`{"load": 1}`,
		`[]`,
	} {
		_, err := newSelection([]byte(settings))
		requirePublic(t, err, "the only settings of the discovery are load and include, ")
	}
	// In YAML, this is include: without a value, or with a comment in its place.
	_, err := newSelection([]byte(`{"load": "runtime", "include": null}`))
	requirePublic(t, err, "include is empty, use * for all applications")
}

// requirePublic requires a reason that the user sees and that has none of the settings.
func requirePublic(t *testing.T, err error, want string) {
	t.Helper()
	message, ok := dyncfg.PublicMessage(err)
	require.True(t, ok, "%v", err)
	require.Contains(t, message, want)
	require.NotRegexp(t, "bill|ledg|orders|runtim$", message)
}
