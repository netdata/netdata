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

// An answer names its cause. What does not have the usual form stays out of the text.
func TestRefusalsNameTheirCause(t *testing.T) {
	const (
		listed = " The documentation of java.plugin lists the supported versions."
		noBoot = "The application has no supported version of Spring Boot." + listed
	)
	for answer, want := range map[string]string{
		"BOOT 3.5.6 3.5.7": "Spring Boot 3.5.6 is not supported. Netdata supports 3.5.7 and later 3.5 releases.",
		"BOOT 2.7.18 3.2 4.2": "Spring Boot 2.7.18 is not supported. " +
			"Netdata supports the versions from 3.2 to 4.2 that the documentation of java.plugin lists.",
		"TOMCAT 11.0.5 11.0.15": "Tomcat 11.0.5 is not supported with this version of Spring Boot. " +
			"Netdata supports 11.0.15 and later 11.0 releases.",
		"HIKARI none": "The application has no HikariCP. " +
			"Netdata supports Spring Boot applications with Spring MVC, Tomcat and HikariCP.",
		"MVC several": "The application contains more than one version of Spring MVC. Netdata supports only applications with one.",

		"boot":                   noBoot,
		"BOOT ":                  noBoot,
		"BOOT 3.5.6":             noBoot,
		"BOOT secret 3.5.7":      noBoot,
		"BOOT 3.5.6 secret":      noBoot,
		"BOOT 3.5.6 3.5.7 4.2":   noBoot,
		"BOOT 3.5\u202e6 3.5.7":  noBoot,
		"BOOT 3.5.6 3.2 4.2 4.3": noBoot,
	} {
		assert.Equal(t, want, protocol.RefusalDetail(answer), answer)
	}

	const (
		limited = "The application limits the memory for its classes"
		classes = "The agent needs some of it, too, so the application could run out of it and end. "
		restart = ", and restart the application."
		both    = limited + ". " + classes + "Set -XX:MaxMetaspaceSize to at least 256m and " +
			"-XX:CompressedClassSpaceSize to at least 64m, or remove them" + restart
	)
	for answer, want := range map[string]string{
		"CLASSES -XX:MaxMetaspaceSize": limited + " with the Java option -XX:MaxMetaspaceSize. " + classes +
			"Set the option to at least 256m, or remove it" + restart,
		"CLASSES -XX:CompressedClassSpaceSize JAVA_TOOL_OPTIONS": limited +
			" with the Java option -XX:CompressedClassSpaceSize, set in JAVA_TOOL_OPTIONS. " + classes +
			"Set the option to at least 64m, or remove it" + restart,
		"classes":                 both,
		"CLASSES -":               both,
		"CLASSES -XX:SecretLimit": both,
	} {
		assert.Equal(t, want, protocol.RefusalDetail(answer), answer)
	}

	for answer, want := range map[string]string{
		"OTHER dd-java-agent.jar":                          "another agent, dd-java-agent.jar. ",
		"OTHER dd-java-agent.jar JAVA_TOOL_OPTIONS":        "another agent, dd-java-agent.jar, set in JAVA_TOOL_OPTIONS. ",
		"OTHER - JAVA_TOOL_OPTIONS":                        "another agent, set in JAVA_TOOL_OPTIONS. ",
		"OTHER -":                                          "another agent. ",
		"other":                                            "another agent. ",
		"DEBUG - _JAVA_OPTIONS":                            "debugger (jdwp), set in _JAVA_OPTIONS. ",
		"OTEL OTEL_SERVICE_NAME":                           "OpenTelemetry setting OTEL_SERVICE_NAME, ",
		"MANAGER - JDK_JAVA_OPTIONS":                       "security manager, set in JDK_JAVA_OPTIONS, ",
		"FLAG --limit-modules":                             "Java option --limit-modules. ",
		"ATTACH -XX:+DisableAttachMechanism _JAVA_OPTIONS": "-XX:+DisableAttachMechanism, set in _JAVA_OPTIONS, ",
		"ARCHIVE -Xshare:dump":                             "Java option -Xshare:dump, which ",
		"ARCHIVE -Xshare:dump JAVA_TOOL_OPTIONS":           "Java option -Xshare:dump, set in JAVA_TOOL_OPTIONS, ",
		"OTHER a;secret JAVA_TOOL_OPTIONS":                 "another agent, set in JAVA_TOOL_OPTIONS. ",
		"OTHER a.jar secret":                               "another agent, a.jar. ",
	} {
		detail := protocol.RefusalDetail(answer)
		assert.Contains(t, detail, want, answer)
		assert.NotContains(t, detail, "secret", answer)
		assert.NotContains(t, detail, "%", answer)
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
