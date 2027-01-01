// SPDX-License-Identifier: GPL-3.0-or-later

package jvmsd

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

func TestWhyNoJob(t *testing.T) {
	const (
		add      = `add the job orders@shop with application "orders", service "shop" and load "startup" or "runtime".`
		off      = "No running job, because the service discovery jvm is off or has wrong settings, which the Netdata log explains. To monitor the application, enable or correct the discovery, or "
		creates  = "Netdata creates the job orders@shop now. This takes a few seconds."
		exists   = "No running job. If the job orders@shop exists, enable or restart it. Otherwise "
		nameGone = `Another application, "a.b" of the service "shop", has the same job name a_b@shop. ` +
			"Rename the JAR or the service of one of them to monitor both."
	)
	orders := java(alice, "orders", time.Hour)
	young := java(alice, "orders", 0)
	dotted, underlined := java(alice, "a.b", 2*time.Hour), java(alice, "a_b", time.Hour)
	var flood []jvm.Process
	for i := range maxPerAccount {
		flood = append(flood, java(alice, fmt.Sprintf("fake%d", i), 2*time.Hour))
	}
	tests := map[string]struct {
		listed []jvm.Process
		app    jvm.Process
		holder jvm.Process
		off    bool
		// after is the time since the last list.
		after time.Duration
		want  string
	}{
		"new target":              {listed: []jvm.Process{orders}, app: orders, after: creation - 1, want: creates},
		"job disabled or removed": {listed: []jvm.Process{orders}, app: orders, after: creation, want: exists + add},
		"not listed yet":          {app: orders, want: exists + add},
		"too young": {
			listed: []jvm.Process{young}, app: orders,
			want: "Netdata creates the job orders@shop when the application has been running for a minute. " +
				"If it ends earlier, " + add,
		},
		"over the limit": {
			listed: append(flood, orders), app: orders,
			want: "No job, because Netdata creates them for at most 100 applications of one account. To monitor the application, " + add,
		},
		"discovery off":                {listed: []jvm.Process{orders}, app: orders, off: true, want: off + add},
		"discovery off and too young":  {listed: []jvm.Process{young}, app: orders, off: true, want: off + add},
		"discovery off and over limit": {listed: append(flood, orders), app: orders, off: true, want: off + add},
		"name of another application":  {listed: []jvm.Process{dotted, underlined}, app: underlined, want: nameGone},
		"name of a running job":        {listed: []jvm.Process{underlined}, app: underlined, holder: dotted, want: nameGone},
		"name of a job, discovery off": {listed: []jvm.Process{underlined}, app: underlined, holder: dotted, off: true, want: nameGone},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			a, c := newTestApplications()
			if !test.off {
				_, leave := a.follow()
				defer leave()
			}
			if test.listed != nil {
				a.Listed(test.listed, nil)
			}
			c.advance(test.after)
			require.Equal(t, test.want, a.WhyNoJob(test.app.Application, test.holder.Application))
		})
	}
}

// A new pipeline creates the jobs of all targets again.
func TestWhyNoJobAfterTheDiscoveryStarts(t *testing.T) {
	a, c := newTestApplications()
	orders := java(alice, "orders", time.Hour)
	a.Listed([]jvm.Process{orders}, nil)
	c.advance(creation)
	_, leave := a.follow()
	defer leave()
	require.Contains(t, a.WhyNoJob(orders.Application, jvm.Application{}), "Netdata creates the job orders@shop now.")
	c.advance(creation)
	require.Contains(t, a.WhyNoJob(orders.Application, jvm.Application{}), "No running job.")
}

func TestJobToAddHasAllFields(t *testing.T) {
	for want, app := range map[string]jvm.Application{
		`job checkout@shop with application "checkout", service "shop" and load "startup" or "runtime".`: {Name: "checkout", Service: "shop"},
		`job checkout@~alice with application "checkout", account "alice" and`:                           {Name: "checkout", Account: "alice"},
		`job a_b@shop_eu with application "a.b", service "shop:eu" and`:                                  {Name: "a.b", Service: "shop:eu"},
		`job checkout@shop_x2dapi with application "checkout", service "shop\x2dapi" and`:                {Name: "checkout", Service: `shop\x2dapi`},
	} {
		assert.Contains(t, addJob(app), want)
	}
	assert.Equal(t, `the account "alice"`, owner(jvm.Application{
		Account: "alice",
	}))
}
