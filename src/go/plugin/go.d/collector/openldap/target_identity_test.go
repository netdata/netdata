// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func TestCollector_TargetIdentity(t *testing.T) {
	ownershipunittest.AssertURLTarget(t, ownershipunittest.Endpoint{
		New:         func() ownershipunittest.Declare { return New().TargetIdentity },
		Config:      Config{},
		Key:         "url",
		Scheme:      "ldap",
		DefaultPort: 389,
		Default:     New().URL,
		Credentials: []string{"username", "password"},
		Unit:        "target:go.d:openldap:a4c673b33123a8a6f74ec11c20ccb1f1",
	})
}

func TestCollector_TargetIdentityLDAPSchemes(t *testing.T) {
	tests := map[string]struct {
		config    string
		wantPort  string
		wantLocal bool
	}{
		"ldaps default port":  {config: "url: ldaps://192.0.2.10\n", wantPort: "636"},
		"ldap default port":   {config: "url: ldap://192.0.2.10\n", wantPort: "389"},
		"ldapi is a socket":   {config: "url: ldapi://%2Fvar%2Frun%2Fslapd%2Fldapi\n", wantLocal: true},
		"ldapi, any case":     {config: "url: LDAPI:///\n", wantLocal: true},
		"explicit ldaps port": {config: "url: ldaps://192.0.2.10:1636\n", wantPort: "1636"},
		"cldap default port":  {config: "url: cldap://192.0.2.10\n", wantPort: "389"},
		"no host":             {config: "url: ldap:///\n", wantLocal: true},
		"no host, ldaps":      {config: "url: ldaps://\n", wantLocal: true},
		"no host, a port":     {config: "url: ldap://:389\n", wantLocal: true},
		"no host, user information a reference": {
			config:    "url: 'ldap://${env+urienc:LDAP_USER}@'\n",
			wantLocal: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			identity, err := ownershipunittest.FromYAML(t, New().TargetIdentity, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, map[string]string{"host": "192.0.2.10", "port": test.wantPort}, identity.Input)
		})
	}
}
