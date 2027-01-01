// SPDX-License-Identifier: GPL-3.0-or-later

package jvm

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestParseLaunch(t *testing.T) {
	const incomplete = "Cannot verify complete Java launch. Restart the application without changing its process title."
	custom := protocol.RefusalDetail("other custom.jar")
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
		"launcher with options":  {cmdline: "java\x00-javaagent:" + launcher + "=x\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: protocol.RefusalDetail("other netdata-java-start.jar")},
		"launcher and an agent":  {cmdline: "java\x00-javaagent:" + launcher + "\x00-javaagent:custom.jar\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: custom},
		"launcher behind a link": {cmdline: "java\x00-javaagent:/srv" + launcher + "\x00-jar\x00orders.jar\x00", jar: "orders.jar"},
		"existing agent":         {cmdline: "java\x00-javaagent:custom.jar\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: custom},
		"low limit for classes": {
			cmdline: "java\x00-XX:MaxMetaspaceSize=64m\x00-XX:MaxMetaspaceSize=1g\x00-jar\x00orders.jar\x00", jar: "orders.jar",
			refusal: protocol.RefusalDetail("classes -XX:MaxMetaspaceSize"),
		},
		"first refusal": {cmdline: "java\x00-javaagent:custom.jar\x00--limit-modules\x00x\x00-jar\x00orders.jar\x00", jar: "orders.jar", refusal: custom},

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

// The Java parts have the same rule for the options of variables and read the same
// cases. Whatever contains "secret" is a value.
func TestOptions(t *testing.T) {
	cases, err := os.ReadFile("../../../../../collectors/java.plugin/tests/options.txt")
	require.NoError(t, err)
	var tested int
	for line := range strings.Lines(string(cases)) {
		answer, option, ok := strings.Cut(strings.TrimSuffix(line, "\n"), " | ")
		if !ok {
			continue
		}
		tested++
		t.Run(option, func(t *testing.T) {
			got := optionRefusal(option)
			if answer == "ok" {
				require.Empty(t, got)
				return
			}
			require.Equal(t, protocol.RefusalDetail(answer), got)
			require.NotContains(t, strings.ToLower(got), "secret")
		})
	}
	require.NotZero(t, tested)
}

// Some options can have their value in the next word.
func TestOptionsWithValue(t *testing.T) {
	for options, want := range map[string]string{
		"--add-opens\x00java.base/java.lang=ALL-UNNAMED":      "",
		"--add-exports\x00java.base/sun.nio.ch=ALL-UNNAMED":   "",
		"--add-reads\x00java.base=ALL-UNNAMED":                "",
		"--add-modules\x00ALL-SYSTEM":                         "",
		"--enable-native-access\x00ALL-UNNAMED":               "",
		"--limit-modules\x00secret":                           "flag --limit-modules",
		"-\u202esecret":                                       "flag",
		"-cp\x00/secret":                                      "flag -cp",
		"--add-modules\x00ALL-SYSTEM\x00-javaagent:other.jar": "other other.jar",
	} {
		t.Run(options, func(t *testing.T) {
			l := launch{jar: "orders.jar"}
			if want != "" {
				l.refusal = protocol.RefusalDetail(want)
			}
			require.Equal(t, l, parseLaunch([]byte("java\x00"+options+"\x00-jar\x00/srv/orders.jar\x00")))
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
