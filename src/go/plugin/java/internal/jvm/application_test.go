// SPDX-License-Identifier: GPL-3.0-or-later

package jvm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

func TestWithoutVersion(t *testing.T) {
	tests := map[string]struct {
		want  string
		names []string
	}{
		"no version": {
			want:  "orders",
			names: []string{"orders"},
		},
		"release numbers": {
			want: "orders",
			names: []string{
				"orders-1", "orders-17", "orders-1.4", "orders-1.4.2.1", "orders-v2.1.0", "orders-2026.12.27",
				"orders-20261227",
			},
		},
		"Maven and Gradle": {
			want: "orders",
			names: []string{
				"orders-0.0.1-SNAPSHOT", "orders-1-SNAPSHOT", "orders-1.0.0.RELEASE", "orders-1.0.0.Final",
				"orders-2.0.0.M3", "orders-2.0.0-M3", "orders-1.0.0.BUILD-SNAPSHOT", "orders-1.0-20261227.101500-7",
				"orders-1.4.0-rc.1", "orders-1.4.0-RC2", "orders-1.4.0-beta", "orders-1.4.0-alpha.12",
			},
		},
		"builds and commits": {
			want: "orders",
			names: []string{
				"orders-2026.12.27-3f2a9c1", "orders-1.4-512", "orders-1.4-build.512", "orders-1.4.0-12-g3f2a9c1",
				"orders-7-3f2a9c1", "orders-1.4.0-SNAPSHOT-3f2a9c1d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b",
			},
		},
		"archives with all libraries": {
			want:  "orders",
			names: []string{"orders-1.4-exec", "orders-1.4-boot", "orders-1.4.0-SNAPSHOT-all"},
		},

		// Public projects.
		"spring-petclinic":           {want: "spring-petclinic", names: []string{"spring-petclinic-3.3.0-SNAPSHOT"}},
		"zipkin":                     {want: "zipkin-server", names: []string{"zipkin-server-2.24.3-exec"}},
		"kafka-ui":                   {want: "kafka-ui-api", names: []string{"kafka-ui-api-v0.7.1"}},
		"H2":                         {want: "h2", names: []string{"h2-2.2.224"}},
		"Paper":                      {want: "paper", names: []string{"paper-1.20.4-450"}},
		"Scala version in the name":  {want: "kafka_2.13", names: []string{"kafka_2.13-3.7.0"}},
		"version of another product": {want: "log4j-1.2-api", names: []string{"log4j-1.2-api-2.17.0"}},

		"number in the name": {want: "orders-1", names: []string{"orders-1-2.0"}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			for _, jar := range test.names {
				assert.Equal(t, test.want, withoutVersion(jar), jar)
			}
		})
	}
}

func TestWithoutVersionKeepsDoubtfulNames(t *testing.T) {
	for _, name := range []string{
		"orders-8080", "orders-50051", // ports
		"orders-v1", "orders-v2", // versions of an interface that run side by side
		"orders-3f2a9c1", // a commit without a version
		"orders-1.4-server", "orders-1.4-worker", "orders-1.4-prod", "orders-1.4-defaced", "orders-1.4-1a",
		"orders-1-2", "orders-2026-12-27", "orders-1-8080",
		"orders1.4", "orders_1.4", "orders.1.4", "minecraft_server.1.20.4",
		"orders-1.4-", "orders-", "-1.4", "1.4", "-", "",
		"trino-cli-443-executable", "selenium-java", "app",
	} {
		assert.Equal(t, name, withoutVersion(name))
	}
}

func TestJobName(t *testing.T) {
	tests := map[string]struct {
		app  Application
		want string
	}{
		"service":           {app: Application{Name: "orders", Service: "shop-api"}, want: "orders@shop-api"},
		"account":           {app: Application{Name: "orders", Account: "deploy"}, want: "orders@~deploy"},
		"unknown JAR":       {app: Application{Service: "orders"}, want: ""},
		"refused in names":  {app: Application{Name: "a.b c", Service: `d:e\x2df`}, want: "a_b_c@d_e_x2df"},
		"separators":        {app: Application{Name: "a@~b", Service: "~deploy"}, want: "a__b@_deploy"},
		"changed in charts": {app: Application{Name: "a+b%c", Account: "d$"}, want: "a_b_c@~d_"},
		"other letters":     {app: Application{Name: "café", Service: "naïve"}, want: "café@naïve"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got := test.app.JobName()
			require.Equal(t, test.want, got)
			if got == "" {
				return
			}
			require.NoError(t, dyncfg.JobNameRuleStrict(got))
			job := confgroup.Config{"name": got}
			job.ApplyDefaults(confgroup.Default{})
			require.Equal(t, got, job.Name(), "a job in a file keeps this name")
		})
	}
}
