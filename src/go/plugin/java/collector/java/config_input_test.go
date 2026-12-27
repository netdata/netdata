// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJavaJobRejectsAmbiguousInput(t *testing.T) {
	validator := Creator(nil).InputValidator
	for name, input := range map[string]string{
		"duplicate opt-in":    "live_instrumentation: false\nlive_instrumentation: true",
		"duplicate include":   "include: '*'\ninclude: orders.jar",
		"ambiguous boolean":   "live_instrumentation: yes",
		"quoted boolean":      "live_instrumentation: 'true'",
		"null boolean":        "live_instrumentation:",
		"tagged boolean":      "live_instrumentation: !!bool true",
		"anchor":              "live_instrumentation: &a true",
		"merge":               "<<: {live_instrumentation: true}",
		"unknown":             "activation: live",
		"name":                "name: second",
		"cadence":             "update_every: 2",
		"fractional cadence":  "update_every: 1.0",
		"null include":        "include:",
		"empty include":       "include: ' '",
		"list include":        "include: ['orders.jar']",
		"numeric include":     "include: 2026",
		"include read as tag": "include: !billing.jar orders.jar",
		"exclusions only":     "include: '!billing.jar'",
		"bare exclusion mark": "include: '! *'",
		"broken glob":         "include: 'orders[.jar'",
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, validator.ValidateJob([]byte(input), "application/yaml"))
			require.Error(t, validator.ValidateFile([]byte("jobs:\n  - "+strings.ReplaceAll(input, "\n", "\n    "))))
		})
	}
	for name, input := range map[string]string{
		"multiple jobs":      "jobs: [{}, {}]",
		"no job":             "jobs: []",
		"empty file":         "",
		"null job":           "jobs: [null]",
		"defaults":           "live_instrumentation: true\njobs: [{}]",
		"duplicate jobs":     "jobs: [{}]\njobs: [{live_instrumentation: true}]",
		"multiple documents": "jobs: [{}]\n---\njobs: [{}]",
	} {
		t.Run(name, func(t *testing.T) { require.Error(t, validator.ValidateFile([]byte(input))) })
	}
	require.Error(t, validator.ValidateJob([]byte("live_instrumentation: true"), "application/json"))
	require.Error(
		t,
		validator.ValidateJob([]byte(`{"live_instrumentation":false,"live_instrumentation":true}`), "application/json"),
	)
	require.NoError(
		t,
		validator.ValidateFile(
			[]byte("jobs: [{name: java, update_every: 1, live_instrumentation: true, include: '!billing*.jar *'}]"),
		),
	)
}
