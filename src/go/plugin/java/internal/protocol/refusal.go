// SPDX-License-Identifier: GPL-3.0-or-later

package protocol

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
)

// Reasons for not loading the agent. The Java parts report them as a word: the
// Attach client, NetdataAttach.java, in its output, and the launcher, Launcher.java,
// in the name of a thread.
const (
	refusedStack = "stack"
	// RefusedConfig means another agent or a setting that changes what the agent does.
	RefusedConfig     = "config"
	refusedOptions    = "options"
	refusedJDK        = "jdk"
	refusedInstrument = "instrument"
	refusedArchive    = "archive"
	refusedBundle     = "bundle"
	// RefusedHidden means that the application cannot read the bundle. The helper
	// finds that itself.
	RefusedHidden = "hidden"
	// RefusedConfined means that a security module may hide the bundle. The helper
	// finds that itself, too.
	RefusedConfined = "confined"
	// RefusedMeminfo and RefusedLimits mean that the memory of the host and the memory
	// limits cannot be read. The helper finds itself when the application cannot see them.
	RefusedMeminfo = "meminfo"
	RefusedLimits  = "cgroup"
	// RefusedCgroups means that the host has cgroup v1. The helper finds that itself,
	// too.
	RefusedCgroups = "cgroups"
	// refusedPresent means that the launch option has had no effect.
	refusedPresent = "present"
	// RefusedFailed means that the agent did not start. It can have left something in
	// the JVM, unlike every other reason.
	RefusedFailed = "failed"
)

var bundleDir = filepath.Join(buildinfo.StockDataDir, "java")

// refusals explains each reason and what to do about it.
var refusals = map[string]string{
	refusedStack: "Unsupported Spring Boot, Tomcat or HikariCP application. " +
		"The documentation of java.plugin lists the supported versions.",
	RefusedConfig: "Existing instrumentation or conflicting telemetry configuration. " +
		"Remove other Java agents, OpenTelemetry settings, a security manager, JAVA_TOOL_OPTIONS and _JAVA_OPTIONS, " +
		"then restart the application.",
	refusedOptions: "The application gets Java options from JDK_JAVA_OPTIONS, " +
		"which the launch option of Netdata uses, too. Put them into the command of the application, in front of -jar, and restart it.",
	refusedJDK: "Unsupported or unknown JVM version or vendor. " +
		"Run the application with Java 17, 21 or 25 of Eclipse Temurin or Amazon Corretto.",
	refusedInstrument: "The Java runtime has no module java.instrument, " +
		"so the application would not start with the launch option. Add the module to the runtime and restart the application.",
	refusedArchive: "The application creates a class data archive, or its Java options require one. " +
		"With the agent, it might not start any more. Remove these options and restart the application.",
	refusedBundle: "The files of java.plugin did not match when the application started, for example during an update. " +
		"Restart the application.",
	RefusedHidden: "The application cannot read the files in " + bundleDir + ", " +
		"so it might not start with the launch option. " +
		"In a systemd service, options such as InaccessiblePaths= and TemporaryFileSystem= hide them. " +
		"Allow access and restart the application.",
	RefusedConfined: "The application runs in a profile of AppArmor or SELinux. Netdata cannot tell whether the profile " +
		"allows reading the files in " + bundleDir + ". Without that, the application would not start with the launch option. " +
		"Allow it in the profile, then add the launch option as the documentation of java.plugin describes.",
	RefusedCgroups: "The host uses cgroup v1, at least for some resources, " +
		"so the memory limits of the application are unknown. " +
		"Java monitoring needs a host with cgroup v2 only.",
	refusedPresent: "The application has the launch option of Netdata, but no agent yet. " +
		"On a busy host, it can come a minute after the start. " +
		"If not, restart the application. If this repeats, remove the launch option.",
	RefusedFailed: "The agent did not start. Restart the application. If this repeats, remove the launch option.",
}

// memoryFiles are what Memory.java could not read, by its words.
var memoryFiles = map[string]string{
	RefusedMeminfo: "/proc/meminfo",
	RefusedLimits:  "the cgroup of the application",
	"max":          "memory.max of a cgroup",
	"high":         "memory.high of a cgroup",
	"current":      "memory.current of a cgroup",
	"stat":         "memory.stat of a cgroup",
}

// missingMemory has the MiB that are missing below a limit or on the host.
var missingMemory = regexp.MustCompile(`^([mh])([1-9][0-9]{0,5})$`)

// launcherRefusals are the reasons of the launcher, apart from those about memory.
var launcherRefusals = map[string]struct{}{
	refusedStack:   {},
	RefusedConfig:  {},
	refusedOptions: {},
	refusedJDK:     {},
	refusedBundle:  {},
	RefusedFailed:  {},
}

// IsLauncherRefusal reports whether the launcher leaves this word in a thread name.
func IsLauncherRefusal(word string) bool {
	_, ok := launcherRefusals[word]
	return ok || memoryDetail(word) != ""
}

// RefusalDetail explains a word of a Java part. It never contains the word itself,
// because an application can control it.
func RefusalDetail(word string) string {
	word = strings.ToLower(word)
	if detail, ok := refusals[word]; ok {
		return detail
	}
	if detail := memoryDetail(word); detail != "" {
		return detail
	}
	return "Netdata could not examine the JVM, for example because the application has Linux capabilities. " +
		"Remove them, such as AmbientCapabilities= in a systemd service, and restart the application."
}

// memoryDetail explains the words of Memory.java. It is empty for any other word.
func memoryDetail(word string) string {
	if file, ok := memoryFiles[word]; ok {
		return "Netdata does not know whether the agent has enough memory, because " + file + " cannot be read. " +
			"In a systemd service, options such as ProtectControlGroups=private and ProcSubset=pid hide it from the application. " +
			"Remove these options and restart the application, or use load: runtime without the launch option."
	}
	missing := missingMemory.FindStringSubmatch(word)
	switch {
	case missing == nil:
		return ""
	case missing[1] == "m":
		return fmt.Sprintf("With the agent, the application could reach its memory limit and be killed. "+
			"Raise the limit by at least %s MiB, such as MemoryMax= and MemoryHigh= in a systemd service and its slice, "+
			"or lower the maximum heap (-Xmx), then restart the application.", missing[2])
	default:
		return fmt.Sprintf("The host has too little free memory for the application with the agent. "+
			"Free at least %s MiB, then restart the application.", missing[2])
	}
}
