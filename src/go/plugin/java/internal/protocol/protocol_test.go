// SPDX-License-Identifier: GPL-3.0-or-later

package protocol_test

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

const javaSources = "../../../../../collectors/java.plugin/"

// The JVMs of this host use the settings and the extension for as long as they run.
func TestJavaSourcesMatchProtocol(t *testing.T) {
	settings, err := os.ReadFile(javaSources + "opentelemetry-javaagent.properties.in")
	require.NoError(t, err)
	assert.Contains(t, strings.Split(string(settings), "\n"),
		fmt.Sprintf("otel.exporter.otlp.metrics.endpoint=http://%s:%d%s", protocol.ReceiverHost, protocol.ReceiverPort, protocol.MetricsPath))

	identity, err := os.ReadFile(javaSources + "extension/src/main/java/org/netdata/javaagent/ProcessIdentity.java")
	require.NoError(t, err)
	assert.Contains(t, string(identity), fmt.Sprintf("HEADER = %q;", protocol.ProcessHeader))
	assert.Contains(t, string(identity), fmt.Sprintf("THREAD = %q;", jvm.AgentThread))
}

func TestValidOutcome(t *testing.T) {
	for command, want := range map[string][]string{
		protocol.AttachCommand: {protocol.Attached, protocol.Blocked, protocol.Unknown},
		protocol.CheckCommand:  {protocol.Blocked, protocol.Ready, protocol.Unknown},
	} {
		var valid []string
		for _, status := range []string{protocol.Attached, protocol.Blocked, protocol.Ready, protocol.Unknown, "", "Queued"} {
			if protocol.ValidOutcome(command, status) {
				valid = append(valid, status)
			}
		}
		assert.Equal(t, want, valid, command)
	}
}

// Every reason of the Java parts has a text.
func TestJavaRefusalsAreExplained(t *testing.T) {
	unknown := protocol.RefusalDetail("something of the application")
	constant := regexp.MustCompile(`static final String \w+ = "([A-Z]+)";`)
	for file, launcher := range map[string]bool{
		"launcher/org/netdata/start/Eligibility.java": true,
		"launcher/org/netdata/start/Launcher.java":    true,
		"launcher/org/netdata/start/Memory.java":      true,
		"NetdataAttach.java":                          false,
	} {
		source, err := os.ReadFile(javaSources + file)
		require.NoError(t, err)
		words := constant.FindAllStringSubmatch(string(source), -1)
		require.NotEmpty(t, words, file)
		for _, match := range words {
			word := match[1]
			switch word {
			case "READY", "BLOCKED":
				assert.Equal(t, unknown, protocol.RefusalDetail(word), "not a reason")
				continue
			}
			assert.NotEqual(t, unknown, protocol.RefusalDetail(word), word)
			assert.Equal(t, launcher, protocol.IsLauncherRefusal(strings.ToLower(word)), word)
			if launcher {
				assert.LessOrEqual(t, len("netdata-"+word), 15, "a longer thread name is cut")
			}
		}
	}
}

// The amount comes from the JVM, so nothing else of its word may get into the text.
func TestMissingMemory(t *testing.T) {
	unknown := protocol.RefusalDetail("something of the application")
	for word, want := range map[string]string{
		"M1":       " 1 MiB",
		"H1":       " 1 MiB",
		"m999999":  " 999999 MiB",
		"h999999":  " 999999 MiB",
		"m0":       "",
		"m01":      "",
		"m1000000": "",
		"m":        "",
		"m-1":      "",
		"m1x":      "",
		"m1\n":     "",
		"x1":       "",
	} {
		detail := protocol.RefusalDetail(word)
		if want == "" {
			assert.Equal(t, unknown, detail, word)
		} else {
			assert.Contains(t, detail, want, word)
		}
		assert.Equal(t, want != "", protocol.IsLauncherRefusal(strings.ToLower(word)), word)
	}
	assert.NotEqual(t, protocol.RefusalDetail("m1"), protocol.RefusalDetail("h1"))
}
