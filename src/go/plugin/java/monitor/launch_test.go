// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestParseLaunch(t *testing.T) {
	const (
		incomplete   = "Cannot verify complete Java launch"
		instrumented = "Existing instrumentation or OpenTelemetry configuration"
		disallowed   = "JVM launch disallows attachment or agent loading"
	)
	tests := map[string]struct {
		cmdline     string
		application string
		refusal     string
	}{
		"JAR basename": {
			cmdline:     "java\x00-jar\x00/private/orders.jar\x00--password=hidden\x00",
			application: "orders.jar",
		},
		"application arguments": {
			cmdline:     "java\x00-Xmx128m\x00-Dservice.name=ignored\x00-jar\x00/x/pay ment.jar\x00--spring.application.name=ignored\x00",
			application: "pay_ment.jar",
		},
		"class path":            {cmdline: "java\x00-cp\x00/x\x00org.example.Main\x00-jar\x00fake.jar\x00", refusal: unsupportedLaunch},
		"module":                {cmdline: "java\x00--module\x00service\x00-jar\x00fake.jar\x00", refusal: unsupportedLaunch},
		"argument file":         {cmdline: "java\x00@options\x00-jar\x00orders.jar\x00", refusal: unsupportedLaunch},
		"JAR in argument file":  {cmdline: "java\x00-jar\x00@orders.jar\x00", refusal: unsupportedLaunch},
		"missing JAR":           {cmdline: "java\x00-jar\x00", refusal: unsupportedLaunch},
		"no arguments":          {cmdline: "java\x00", refusal: unsupportedLaunch},
		"attachment disabled":   {cmdline: "java\x00-XX:+DisableAttachMechanism\x00-jar\x00orders.jar\x00", refusal: disallowed},
		"loading disabled":      {cmdline: "java\x00-XX:-EnableDynamicAgentLoading\x00-jar\x00orders.jar\x00", refusal: disallowed},
		"existing agent":        {cmdline: "java\x00-javaagent:custom.jar\x00-jar\x00orders.jar\x00", refusal: instrumented},
		"existing SDK":          {cmdline: "java\x00-Dotel.service.name=other\x00-jar\x00orders.jar\x00", refusal: instrumented},
		"truncated":             {cmdline: "java\x00-jar\x00app.jar", refusal: incomplete},
		"unavailable arguments": {cmdline: "", refusal: incomplete},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if test.refusal != "" {
				test.application = protocol.UnnamedApplication
			}
			application, refusal := parseLaunch([]byte(test.cmdline))
			require.Equal(t, [2]string{test.application, test.refusal}, [2]string{application, refusal})
		})
	}
}

func TestDisplayName(t *testing.T) {
	tests := map[string]struct {
		name string
		want string
	}{
		"allowed characters": {name: "Orders_v1.2-rc.jar", want: "Orders_v1.2-rc.jar"},
		"property injection": {name: "a=b\nc\\d é", want: "a_b_c_d__"},
		"too long":           {name: strings.Repeat("a", 200), want: strings.Repeat("a", 128)},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, test.want, displayName(test.name))
		})
	}
}
