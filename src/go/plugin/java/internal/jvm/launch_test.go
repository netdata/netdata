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
		"first refusal":          {cmdline: "java\x00-javaagent:custom.jar\x00--limit-modules\x00x\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: instrumented},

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

// A real JVM starts the application with each of these.
func TestHarmlessOptions(t *testing.T) {
	for _, options := range []string{
		"-server", "-verbose", "-verbose:gc", "--enable-preview",
		"-ea", "-ea:org.example...", "-enableassertions:org.example.Main", "-da", "-da:org.example...", "-disableassertions",
		"-esa", "-enablesystemassertions", "-dsa", "-disablesystemassertions",
		"--add-opens=java.base/java.lang=ALL-UNNAMED", "--add-opens\x00java.base/java.lang=ALL-UNNAMED",
		"--add-exports=java.base/sun.nio.ch=ALL-UNNAMED", "--add-exports\x00java.base/sun.nio.ch=ALL-UNNAMED",
		"--add-reads=java.base=ALL-UNNAMED", "--add-reads\x00java.base=ALL-UNNAMED",
		"--add-modules=ALL-SYSTEM", "--add-modules\x00ALL-SYSTEM",
		"--enable-native-access=ALL-UNNAMED", "--enable-native-access\x00ALL-UNNAMED",
	} {
		t.Run(options, func(t *testing.T) {
			require.Equal(t, launch{jar: "orders.jar"}, parseLaunch([]byte("java\x00"+options+"\x00-jar\x00/srv/orders.jar\x00")))
		})
	}
}

// The value of an option can be private, and its name must not carry anything else.
func TestRefusedOptionsAreNamed(t *testing.T) {
	for options, want := range map[string]string{
		"--limit-modules=secret":      "--limit-modules",
		"--limit-modules\x00secret":   "--limit-modules",
		"-cp\x00/secret":              "-cp",
		"-splash:secret":              "-splash",
		"--new-option":                "--new-option",
		"-secret option":              "that Netdata does not know",
		"--=secret":                   "that Netdata does not know",
		"-\u202esecret":               "that Netdata does not know",
		"-" + strings.Repeat("a", 50): "that Netdata does not know",
	} {
		t.Run(options, func(t *testing.T) {
			got := parseLaunch([]byte("java\x00" + options + "\x00-jar\x00/srv/orders.jar\x00"))
			require.Equal(t, "orders.jar", got.jar)
			require.Contains(t, got.refusal, " "+want)
			require.NotContains(t, got.refusal, "secret")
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
