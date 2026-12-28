// SPDX-License-Identifier: GPL-3.0-or-later

package jvm

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseLaunch(t *testing.T) {
	const (
		incomplete   = "Cannot verify complete Java launch"
		instrumented = "Existing instrumentation or OpenTelemetry configuration"
		disallowed   = "JVM launch disallows attachment or agent loading"
	)
	tests := map[string]struct {
		cmdline string
		jar     string
		refusal string
	}{
		"JAR basename": {
			cmdline: "java\x00-jar\x00/private/orders.jar\x00--password=hidden\x00",
			jar:     "orders.jar",
		},
		"application arguments": {
			cmdline: "java\x00-Xmx128m\x00-Dservice.name=ignored\x00-jar\x00/x/pay ment.jar\x00-jar\x00other.jar\x00",
			jar:     "pay ment.jar",
		},

		// The JAR is certain, although the launch is refused.
		"attachment disabled": {cmdline: "java\x00-XX:+DisableAttachMechanism\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: disallowed},
		"loading disabled":    {cmdline: "java\x00-XX:-EnableDynamicAgentLoading\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: disallowed},
		"existing agent":      {cmdline: "java\x00-javaagent:custom.jar\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: instrumented},
		"existing SDK":        {cmdline: "java\x00-Dotel.service.name=other\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: instrumented},
		"first refusal":       {cmdline: "java\x00-javaagent:custom.jar\x00--enable-preview\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: instrumented},
		"unknown option":      {cmdline: "java\x00--add-opens=java.base/java.lang=ALL-UNNAMED\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: unsupportedLaunch},
		"option with a value": {cmdline: "java\x00--add-opens\x00java.base/java.lang=ALL-UNNAMED\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: unsupportedLaunch},
		"unused class path":   {cmdline: "java\x00-cp\x00/x\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: unsupportedLaunch},

		// Another argument than the application names the JAR.
		"class path":            {cmdline: "java\x00-cp\x00/x\x00org.example.Main\x00-jar\x00fake.jar\x00", refusal: unsupportedLaunch},
		"JAR as class path":     {cmdline: "java\x00-cp\x00-jar\x00fake.jar\x00", refusal: unsupportedLaunch},
		"class after refusal":   {cmdline: "java\x00-javaagent:custom.jar\x00org.example.Main\x00-jar\x00fake.jar\x00", refusal: unsupportedLaunch},
		"module":                {cmdline: "java\x00--module\x00service\x00-jar\x00fake.jar\x00", refusal: unsupportedLaunch},
		"module in one word":    {cmdline: "java\x00--module=service\x00-jar\x00fake.jar\x00", refusal: unsupportedLaunch},
		"argument file":         {cmdline: "java\x00@options\x00-jar\x00orders.jar\x00", refusal: unsupportedLaunch},
		"JAR in argument file":  {cmdline: "java\x00-jar\x00@orders.jar\x00", refusal: unsupportedLaunch},
		"missing JAR":           {cmdline: "java\x00-jar\x00", refusal: unsupportedLaunch},
		"JAR without a name":    {cmdline: "java\x00-jar\x00.jar.jar\x00", refusal: unsupportedLaunch},
		"option behind -jar":    {cmdline: "java\x00-jar\x00-Xmx1g\x00orders.jar\x00", refusal: unsupportedLaunch},
		"no arguments":          {cmdline: "java\x00", refusal: unsupportedLaunch},
		"truncated":             {cmdline: "java\x00-jar\x00app.jar", refusal: incomplete},
		"unavailable arguments": {cmdline: "", refusal: incomplete},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			jar, refusal := parseLaunch([]byte(test.cmdline))
			require.Equal(t, [2]string{test.jar, test.refusal}, [2]string{jar, refusal})
		})
	}
}

func TestValidJAR(t *testing.T) {
	longest := strings.Repeat("a", 251) + ".jar"
	for _, name := range []string{"Orders_v1.2-rc.jar", "pay ment.jar", "café.jar", longest} {
		require.True(t, ValidJAR(name), name)
	}
	for _, name := range []string{"", ".jar", "orders", "orders.war", "a\nb.jar", "a\u202eb.jar", "a\xffb.jar", "a" + longest} {
		require.False(t, ValidJAR(name), name)
	}
}
