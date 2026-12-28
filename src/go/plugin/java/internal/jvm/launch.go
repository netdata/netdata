// SPDX-License-Identifier: GPL-3.0-or-later

package jvm

import (
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const unsupportedLaunch = "Requires a direct java -jar launch"

const (
	jarSuffix = ".jar"
	// maxJAR is the longest file name on Linux.
	maxJAR = 255
)

// parseLaunch returns the file name of the application JAR, if the command line
// tells it for certain, and explains why the launch is refused. It accepts only
// direct, unambiguous -jar launches. Arguments after the JAR belong to the
// application, including anything resembling a launcher option.
func parseLaunch(cmdline []byte) (jar, refusal string) {
	if len(cmdline) == 0 || cmdline[len(cmdline)-1] != 0 {
		return "", "Cannot verify complete Java launch"
	}
	args := strings.Split(string(cmdline[:len(cmdline)-1]), "\x00")
	for i := 1; i < len(args); i++ {
		option := args[i]
		if option == "-jar" {
			if i+1 < len(args) {
				jar = jarName(args[i+1])
			}
			if jar == "" {
				return "", unsupportedLaunch
			}
			return jar, refusal
		}
		if refusal == "" {
			refusal = launcherOptionRefusal(option)
		}
		switch {
		case takesValue(option):
			i++
		case !strings.HasPrefix(option, "-"), strings.HasPrefix(option, "--module="):
			// The application starts here, or an argument file has further options.
			return "", unsupportedLaunch
		}
	}
	return "", unsupportedLaunch
}

// jarName returns an empty string for a path that is not a usable JAR.
func jarName(path string) string {
	name := filepath.Base(path)
	if strings.HasPrefix(path, "@") || !ValidJAR(name) || applicationName(name) == "" {
		return ""
	}
	return name
}

// ValidJAR accepts only what Process.JAR can contain. The name is shown to users.
func ValidJAR(name string) bool {
	return len(name) > len(jarSuffix) && len(name) <= maxJAR && strings.HasSuffix(name, jarSuffix) &&
		utf8.ValidString(name) && !strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) })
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

// takesValue reports whether the Java launcher takes the next argument as the
// value of this option. -m and --module are not here, because the application
// starts with their value.
func takesValue(option string) bool {
	switch option {
	case "-cp", "-classpath", "--class-path", "-p", "--module-path", "--upgrade-module-path",
		"--add-modules", "--limit-modules", "--add-exports", "--add-opens", "--add-reads", "--patch-module",
		"--enable-native-access":
		return true
	default:
		return false
	}
}
