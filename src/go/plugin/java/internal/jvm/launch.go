// SPDX-License-Identifier: GPL-3.0-or-later

package jvm

import (
	"path/filepath"
	"strings"
)

const unsupportedLaunch = "Requires a direct java -jar launch"

const maxDisplayName = 128

// parseLaunch names the application, or explains why its launch is refused.
// It accepts only direct, unambiguous -jar launches. Arguments after the JAR
// belong to the application, including anything resembling a launcher option.
func parseLaunch(cmdline []byte) (application, refusal string) {
	if len(cmdline) == 0 || cmdline[len(cmdline)-1] != 0 {
		return UnnamedApplication, "Cannot verify complete Java launch"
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
			return UnnamedApplication, refusal
		}
	}
	return UnnamedApplication, unsupportedLaunch
}

func parseJar(path string) (application, refusal string) {
	name := filepath.Base(path)
	if !strings.HasSuffix(name, ".jar") || strings.HasPrefix(path, "@") {
		return UnnamedApplication, unsupportedLaunch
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

// ValidName accepts only what Process.Application can contain.
func ValidName(application string) bool {
	return application != "" && application == displayName(application)
}

// displayName restricts names to a short ASCII identifier.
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
