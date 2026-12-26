// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"path/filepath"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

const unsupportedLaunch = "Requires a direct java -jar launch"

const maxDisplayName = 128

// parseLaunch names the application, or explains why its launch is refused.
// It accepts only direct, unambiguous -jar launches. Arguments after the JAR
// belong to the application, including anything resembling a launcher option.
func parseLaunch(cmdline []byte) (application, refusal string) {
	if len(cmdline) == 0 || cmdline[len(cmdline)-1] != 0 {
		return protocol.UnnamedApplication, "Cannot verify complete Java launch"
	}
	_, rest, _ := strings.Cut(string(cmdline), "\x00")
	for rest != "" {
		var arg string
		arg, rest, _ = strings.Cut(rest, "\x00")
		if arg == "-jar" {
			jar, _, _ := strings.Cut(rest, "\x00")
			return parseJar(jar)
		}
		if refusal := launcherOptionRefusal(arg); refusal != "" {
			return protocol.UnnamedApplication, refusal
		}
	}
	return protocol.UnnamedApplication, unsupportedLaunch
}

func parseJar(path string) (application, refusal string) {
	name := filepath.Base(path)
	if !strings.HasSuffix(name, ".jar") || strings.HasPrefix(path, "@") {
		return protocol.UnnamedApplication, unsupportedLaunch
	}
	return displayName(name), ""
}

func launcherOptionRefusal(option string) string {
	switch {
	case strings.HasPrefix(option, "-javaagent:"),
		strings.HasPrefix(option, "-agentlib:"),
		strings.HasPrefix(option, "-agentpath:"),
		strings.HasPrefix(option, "-Xrun"),
		strings.HasPrefix(strings.ToLower(option), "-dotel."):
		return "Existing instrumentation or OpenTelemetry configuration"
	case option == "-XX:+DisableAttachMechanism", option == "-XX:-EnableDynamicAgentLoading":
		return "JVM launch disallows attachment or agent loading"
	case strings.HasPrefix(option, "-D"), strings.HasPrefix(option, "-X"),
		option == "-server", option == "-ea", option == "-da":
		return ""
	default:
		return unsupportedLaunch
	}
}

// displayName restricts names to a short, unambiguous subset of the properties file grammar.
func displayName(s string) string {
	var b strings.Builder
	for _, c := range s {
		if b.Len() >= maxDisplayName {
			break
		}
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._-", c) {
			b.WriteRune(c)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
