// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLiteralHost(t *testing.T) {
	tests := map[string]struct {
		host string
		want bool
	}{
		"IPv4 address":          {host: "192.0.2.10", want: true},
		"IPv6 address":          {host: "2001:db8::10", want: true},
		"IPv6 address, zone":    {host: "fe80::1%eth0", want: true},
		"host name":             {host: "router-1.example", want: true},
		"host name, upper case": {host: "Router_1.Example.", want: true},
		"empty":                 {host: "", want: false},
		"env reference":         {host: "${env:ROUTER_ADDRESS}", want: false},
		"store reference":       {host: "${store:vault:routers:address}", want: false},
		"host and port":         {host: "router.example:161", want: false},
		"bracketed IPv6":        {host: "[2001:db8::10]", want: false},
		"surrounding space":     {host: " router.example", want: false},
		"non-ASCII letter":      {host: "routér.example", want: false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, LiteralHost(test.host))
		})
	}
}
