// SPDX-License-Identifier: GPL-3.0-or-later

package protocol

import "strings"

// Reasons for not loading the agent. The Java parts report them as a word: the
// Attach client, NetdataAttach.java, in its output, and the launcher, Launcher.java,
// in the name of a thread.
const (
	refusedStack      = "stack"
	refusedConfig     = "config"
	refusedOptions    = "options"
	refusedJDK        = "jdk"
	refusedInstrument = "instrument"
	refusedArchive    = "archive"
	refusedMemory     = "memory"
	refusedBundle     = "bundle"
	// RefusedFailed means that the agent did not start. It can have left something in
	// the JVM, unlike every other reason.
	RefusedFailed = "failed"
)

// refusals explains each reason and what to do about it.
var refusals = map[string]string{
	refusedStack: "Unsupported Spring Boot, Tomcat or HikariCP application. " +
		"The documentation of java.plugin lists the supported versions.",
	refusedConfig: "Existing instrumentation or conflicting telemetry configuration. " +
		"Remove other Java agents, OpenTelemetry settings, a security manager, JAVA_TOOL_OPTIONS and _JAVA_OPTIONS, " +
		"then restart the application.",
	refusedOptions: "The application gets Java options from JDK_JAVA_OPTIONS, which the launch option of Netdata uses, too. " +
		"Put them into the command of the application, in front of -jar, and restart it.",
	refusedJDK: "Unsupported JVM version or vendor. " +
		"Run the application with Java 17, 21 or 25 of Eclipse Temurin or Amazon Corretto.",
	refusedInstrument: "The Java runtime has no module java.instrument, so the application would not start with the launch option. " +
		"Add the module to the runtime and restart the application.",
	refusedArchive: "The application creates a class data archive, or its Java options require one. " +
		"With the agent, it might not start any more. Remove these options and restart the application.",
	refusedMemory: "The agent needs 96 MiB of free memory beside the maximum heap, and the application started with less or with unreadable limits. " +
		"Raise the memory limit or lower the maximum heap, then restart the application.",
	refusedBundle: "The files of java.plugin did not match when the application started, for example during an update. " +
		"Restart the application.",
	RefusedFailed: "The agent did not start. Restart the application. If this repeats, remove the launch option.",
}

// launcherRefusals are the reasons of the launcher.
var launcherRefusals = map[string]struct{}{
	refusedStack:   {},
	refusedConfig:  {},
	refusedOptions: {},
	refusedJDK:     {},
	refusedMemory:  {},
	refusedBundle:  {},
	RefusedFailed:  {},
}

// IsLauncherRefusal reports whether the launcher leaves this word in a thread name.
func IsLauncherRefusal(word string) bool {
	_, ok := launcherRefusals[word]
	return ok
}

// RefusalDetail explains a word of a Java part. It never contains the word itself,
// because an application can control it.
func RefusalDetail(word string) string {
	if detail, ok := refusals[strings.ToLower(word)]; ok {
		return detail
	}
	return "JVM or instrumentation unavailable"
}
