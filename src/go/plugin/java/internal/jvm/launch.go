// SPDX-License-Identifier: GPL-3.0-or-later

package jvm

import (
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

const unsupportedLaunch = "Requires a direct java -jar launch. Start the application with java -jar and the path of the JAR file."

const (
	jarSuffix = ".jar"
	// maxJAR is the longest file name on Linux.
	maxJAR = 255
)

// launch is what the command line of a JVM tells.
type launch struct {
	// jar is the file name of the application, or empty when it is not certain.
	jar string
	// refusal explains why this launch rules out the agent.
	refusal string
	// attachDisabled is set when the agent cannot be loaded later.
	attachDisabled bool
}

// parseLaunch accepts only direct, unambiguous -jar launches. Arguments after the
// JAR belong to the application, including anything resembling a launcher option.
func parseLaunch(cmdline []byte) launch {
	if len(cmdline) == 0 || cmdline[len(cmdline)-1] != 0 {
		return launch{refusal: "Cannot verify complete Java launch. Restart the application without changing its process title."}
	}
	var l launch
	args := strings.Split(string(cmdline[:len(cmdline)-1]), "\x00")
	for i := 1; i < len(args); i++ {
		option := args[i]
		if option == "-jar" {
			if i+1 < len(args) {
				l.jar = jarName(args[i+1])
			}
			if l.jar == "" {
				break
			}
			return l
		}
		if l.refusal == "" {
			l.refusal = optionRefusal(option)
		}
		switch {
		case option == "-XX:+DisableAttachMechanism", option == "-XX:-EnableDynamicAgentLoading":
			l.attachDisabled = true
		case takesValue(option):
			i++
		case !strings.HasPrefix(option, "-"), strings.HasPrefix(option, "--module="):
			// The application starts here, or an argument file has further options.
			return launch{refusal: unsupportedLaunch}
		}
	}
	return launch{refusal: unsupportedLaunch}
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

// optionRefusal has the same rule as refuseOption in Eligibility.java, which checks the
// options of the variables, too. The cases in options.txt are for both.
func optionRefusal(option string) string {
	if isLaunchOption(option) {
		return ""
	}
	if property, ok := strings.CutPrefix(option, "-D"); ok {
		return propertyRefusal(property)
	}
	for _, prefix := range []string{"-javaagent:", "-agentpath:", "-agentlib:", "-Xrun"} {
		if agent, ok := strings.CutPrefix(option, prefix); ok {
			return agentRefusal(prefix, agent)
		}
	}
	limit, size, _ := strings.Cut(option, "=")
	if lowest, ok := protocol.LowestClassLimits[limit]; ok && bytes(size) < lowest<<20 {
		return protocol.ConfigurationDetail(protocol.RefusedClasses, limit, "")
	}
	name := optionName(option)
	switch {
	case strings.HasPrefix(option, "-X"), slices.Contains(harmlessOptions, name):
		return ""
	case !strings.HasPrefix(option, "-"):
		name = "" // It is no option and can be anything.
	}
	return protocol.ConfigurationDetail(protocol.RefusedOption, name, "")
}

func propertyRefusal(property string) string {
	key, value, _ := strings.Cut(property, "=")
	if strings.HasPrefix(strings.NewReplacer("_", ".", "-", ".").Replace(strings.ToLower(key)), "otel.") {
		return protocol.ConfigurationDetail(protocol.RefusedTelemetry, key, "")
	}
	if key == "java.security.manager" && value != "disallow" {
		return protocol.ConfigurationDetail(protocol.RefusedManager, "", "")
	}
	return ""
}

// agentRefusal leaves out what follows the file. It belongs to the agent and can be
// secret.
func agentRefusal(prefix, agent string) string {
	file, _, _ := strings.Cut(agent, "=")
	if prefix == "-Xrun" {
		file, _, _ = strings.Cut(file, ":")
	}
	name := file[strings.LastIndexByte(file, '/')+1:]
	if name == "jdwp" || name == "libjdwp.so" {
		return protocol.ConfigurationDetail(protocol.RefusedDebugger, "", "")
	}
	return protocol.ConfigurationDetail(protocol.RefusedAgent, name, "")
}

// bytes reads the size in an option of the JVM like Memory.java. It returns 0 for a
// size that Netdata does not know.
func bytes(size string) uint64 {
	var shift int
	if last := len(size) - 1; last >= 0 {
		if unit := strings.IndexByte("kmgt", size[last]|0x20); unit >= 0 { // in lower case
			size, shift = size[:last], 10*(unit+1)
		}
	}
	number, err := strconv.ParseUint(size, 10, 64)
	if err != nil || number > math.MaxInt64>>shift {
		return 0
	}
	return number << shift
}

// harmlessOptions change neither the program that runs nor what the agent needs.
var harmlessOptions = []string{
	"-server", "-verbose", "--enable-preview",
	"-ea", "-enableassertions", "-da", "-disableassertions",
	"-esa", "-enablesystemassertions", "-dsa", "-disablesystemassertions",
	"--add-exports", "--add-modules", "--add-opens", "--add-reads", "--enable-native-access",
}

// optionName leaves out the value, which can be private.
func optionName(option string) string {
	if end := strings.IndexAny(option, "=:"); end >= 0 {
		return option[:end]
	}
	return option
}

// isLaunchOption compares only the name of the file, because the path can contain
// links, and it must not make Netdata open a path that an application has chosen. The
// launcher and the helper compare the files.
func isLaunchOption(option string) bool {
	path, ok := strings.CutPrefix(option, "-javaagent:")
	return ok && filepath.Base(path) == filepath.Base(BundledLauncher())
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
