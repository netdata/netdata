// SPDX-License-Identifier: GPL-3.0-or-later

package jvm

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestParseLaunch(t *testing.T) {
	const incomplete = "Cannot verify complete Java launch. Restart the application without changing its process title."
	instrumented := protocol.RefusalDetail(protocol.RefusedConfig)
	launcher := BundledLauncher()
	tests := map[string]struct {
		cmdline        string
		jar            string
		refusal        string
		attachDisabled bool
	}{
		"JAR basename": {
			cmdline: "java\x00-jar\x00/private/orders.jar\x00--password=hidden\x00",
			jar:     "orders.jar",
		},
		"application arguments": {
			cmdline: "java\x00-Xmx128m\x00-Dservice.name=ignored\x00-jar\x00/x/pay ment.jar\x00-jar\x00other.jar\x00",
			jar:     "pay ment.jar",
		},

		"launch option":       {cmdline: "java\x00-javaagent:" + launcher + "\x00-jar\x00orders.jar\x00", jar: "orders.jar"},
		"attachment disabled": {cmdline: "java\x00-XX:+DisableAttachMechanism\x00-jar\x00orders.jar\x00", jar: "orders.jar", attachDisabled: true},
		"loading disabled":    {cmdline: "java\x00-XX:-EnableDynamicAgentLoading\x00-jar\x00orders.jar\x00", jar: "orders.jar", attachDisabled: true},

		// The JAR is certain, although the launch is refused.
		"launcher with options":  {cmdline: "java\x00-javaagent:" + launcher + "=x\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: instrumented},
		"launcher and an agent":  {cmdline: "java\x00-javaagent:" + launcher + "\x00-javaagent:custom.jar\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: instrumented},
		"launcher behind a link": {cmdline: "java\x00-javaagent:/srv" + launcher + "\x00-jar\x00orders.jar\x00", jar: "orders.jar"},
		"similar agent":          {cmdline: "java\x00-javaagent:/srv/my-netdata-java-start.jar\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: instrumented},
		"existing agent":         {cmdline: "java\x00-javaagent:custom.jar\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: instrumented},
		"existing SDK":           {cmdline: "java\x00-Dotel.service.name=other\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: instrumented},
		"first refusal":          {cmdline: "java\x00-javaagent:custom.jar\x00--enable-preview\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: instrumented},
		"unknown option":         {cmdline: "java\x00--add-opens=java.base/java.lang=ALL-UNNAMED\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: unsupportedLaunch},
		"option with a value":    {cmdline: "java\x00--add-opens\x00java.base/java.lang=ALL-UNNAMED\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: unsupportedLaunch},
		"unused class path":      {cmdline: "java\x00-cp\x00/x\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: unsupportedLaunch},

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
			require.Equal(t, launch{
				jar:            test.jar,
				refusal:        test.refusal,
				attachDisabled: test.attachDisabled,
			}, parseLaunch([]byte(test.cmdline)))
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
