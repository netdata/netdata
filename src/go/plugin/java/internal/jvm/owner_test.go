// SPDX-License-Identifier: GPL-3.0-or-later

package jvm

import (
	"cmp"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseUnit(t *testing.T) {
	tests := map[string]struct {
		cgroups string
		want    string
		// file is the unit file if it has another name.
		file    string
		service string
	}{
		"service":  {cgroups: "0::/system.slice/orders.service\n", want: "orders.service", service: "orders"},
		"instance": {cgroups: "0::/system.slice/system-orders.slice/orders@2.service\n", want: "orders@2.service", file: "orders@.service", service: "orders"},
		"template with an instance like a template": {cgroups: "0::/x.slice/orders@a@b.service\n", want: "orders@a@b.service", file: "orders@.service", service: "orders"},
		"own slice":             {cgroups: "0::/shop.slice/shop-api.slice/orders.service\n", want: "orders.service", service: "orders"},
		"escaped name":          {cgroups: "0::/system.slice/orders\\x2deu:1.service\n", want: `orders\x2deu:1.service`, service: `orders\x2deu:1`},
		"name of a kernel file": {cgroups: "0::/system.slice/_memory.service\n", want: "memory.service", service: "memory"},
		"name with underscore":  {cgroups: "0::/system.slice/__orders.service\n", want: "_orders.service", service: "_orders"},
		"cgroup of the account": {cgroups: "0::/system.slice/orders.service/billing.service/x\n", want: "orders.service", service: "orders"},
		"hybrid hierarchies":    {cgroups: "4:memory:/system.slice/x.service\n0::/system.slice/orders.service\n", want: "orders.service", service: "orders"},

		"only old hierarchies":  {cgroups: "4:memory:/system.slice/orders.service\n"},
		"login session":         {cgroups: "0::/user.slice/user-1001.slice/session-3.scope\n"},
		"service of an account": {cgroups: "0::/user.slice/user-1001.slice/user@1001.service/app.slice/orders.service\n"},
		"scope":                 {cgroups: "0::/system.slice/docker-3f2a9c1.scope\n"},
		"root group":            {cgroups: "0::/\n"},
		"similar name":          {cgroups: "0::/system.slice/orders.service.d\n"},
		"empty":                 {},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			unit := parseUnit(test.cgroups)
			require.Equal(t, test.want, unit)
			require.Equal(t, cmp.Or(test.file, test.want), unitFile(unit))
			require.Equal(t, test.service, serviceName(unitFile(unit)))
		})
	}
}

func TestParseAccounts(t *testing.T) {
	got := parseAccounts("root:x:0:0:root:/root:/bin/bash\n" +
		"deploy:x:1001:1001::/home/deploy:/bin/sh\n" +
		"alias:x:1001:1001::/home/deploy:/bin/sh\n" +
		"1001:x:1002:1002::/home/x:/bin/sh\n" +
		"broken\n+::::::\n:x:1003:1003::/:/bin/sh\n")
	require.Equal(t, "root", got[0])
	require.Equal(t, "deploy", got[1001], "the first name counts")
	require.Empty(t, got[1002], "not a name that looks like the UID of another account")
	require.Empty(t, got[1003])
}
